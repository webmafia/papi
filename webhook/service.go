package webhook

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"math"
	mathrand "math/rand/v2"
	"sync"
	"time"

	"github.com/webmafia/papi"
)

// ServiceOptions configures the project's shared delivery service.
type ServiceOptions struct {
	Queue         Queue
	Destinations  Destinations
	Workers       int           // Defaults to 1.
	Timeout       time.Duration // Per HTTP attempt and storage operation; defaults to 10 seconds.
	MaxAttempts   int           // Includes the initial attempt; defaults to 5.
	RetryDelay    time.Duration // Initial backoff; defaults to 1 second.
	LeaseDuration time.Duration // Renewed while processing; defaults to 1 minute.
	PollInterval  time.Duration // Idle/error polling interval; defaults to 100 milliseconds.
	OnError       func(error)   // Optional storage/worker error observer; may be called concurrently.
}

type definition struct {
	name   string
	encode func(io.Writer, any) error
	send   func(papi.WebhookDestination, []byte, time.Duration) error
}

// Service owns one worker pool for all event definitions. Register definitions at
// startup, before Start. Queue storage and subscriptions belong to the application.
type Service struct {
	api         *papi.API
	options     ServiceOptions
	definitions map[string]definition
	mu          sync.Mutex
	started     bool
	closed      bool
	stop        context.Context
	cancel      context.CancelFunc
	wg          sync.WaitGroup
	done        chan struct{}
	publishers  sync.Pool
}

func NewService(api *papi.API, options ServiceOptions) (*Service, error) {
	if api == nil || options.Queue == nil || options.Destinations == nil {
		return nil, fmt.Errorf("webhook service requires an API, queue and destination lookup")
	}
	if options.Workers < 0 || options.Timeout < 0 || options.MaxAttempts < 0 || options.RetryDelay < 0 || options.PollInterval < 0 || options.LeaseDuration < 0 {
		return nil, fmt.Errorf("webhook service options must not be negative")
	}
	if options.Workers == 0 {
		options.Workers = 1
	}
	if options.Timeout == 0 {
		options.Timeout = 10 * time.Second
	}
	if options.MaxAttempts == 0 {
		options.MaxAttempts = 5
	}
	if options.RetryDelay == 0 {
		options.RetryDelay = time.Second
	}
	if options.LeaseDuration == 0 {
		options.LeaseDuration = time.Minute
	}
	if options.LeaseDuration < 3*time.Millisecond {
		return nil, fmt.Errorf("webhook lease duration must be at least 3 milliseconds")
	}
	if options.PollInterval == 0 {
		options.PollInterval = 100 * time.Millisecond
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Service{
		api: api, options: options, definitions: make(map[string]definition),
		stop: ctx, cancel: cancel, done: make(chan struct{}),
		publishers: sync.Pool{New: func() any { return new(publishBuffer) }},
	}, nil
}

// NewWebhook wraps papi.NewWebhook and retains its typed encoder in the shared service.
// The sample supplies T for inference; its value is not published.
func NewWebhook[T any](service *Service, sample T, options papi.WebhookOptions) error {
	service.mu.Lock()
	defer service.mu.Unlock()
	if service.started || service.closed {
		return fmt.Errorf("webhook definitions must be registered before starting the service")
	}
	if _, exists := service.definitions[options.Name]; exists {
		return fmt.Errorf("duplicate webhook: %s", options.Name)
	}
	hook, err := papi.NewWebhook[T](service.api, options)
	if err != nil {
		return err
	}
	service.definitions[options.Name] = definition{
		name: options.Name,
		encode: func(dst io.Writer, payload any) error {
			if value, ok := payload.(*T); ok {
				return hook.Encode(dst, value)
			}
			value, ok := payload.(T)
			if !ok {
				return fmt.Errorf("incorrect payload type for webhook %q", options.Name)
			}
			return hook.Encode(dst, &value)
		},
		send: hook.SendJSON,
	}
	return nil
}

// Publish persists owned JSON bytes. The caller's context only controls enqueueing.
func (service *Service) Publish(ctx context.Context, name string, payload any) error {
	service.mu.Lock()
	if service.closed {
		service.mu.Unlock()
		return fmt.Errorf("webhook service is closed")
	}
	def, exists := service.definitions[name]
	if !exists {
		service.mu.Unlock()
		return fmt.Errorf("unknown webhook: %s", name)
	}
	service.wg.Add(1)
	service.mu.Unlock()
	defer service.wg.Done()
	buffer := service.publishers.Get().(*publishBuffer)
	defer func() {
		buffer.Reset()
		buffer.job = Job{}
		service.publishers.Put(buffer)
	}()
	if err := def.encode(&buffer.Buffer, payload); err != nil {
		return err
	}
	buffer.job = Job{ID: rand.Text(), Name: def.name, Payload: buffer.Bytes(), State: Pending}
	return service.options.Queue.Enqueue(ctx, &buffer.job)
}

// Start launches the shared workers. Definitions cannot be added afterward.
func (service *Service) Start() error {
	service.mu.Lock()
	defer service.mu.Unlock()
	if service.closed || service.started {
		return fmt.Errorf("webhook service is already started or closed")
	}
	service.started = true
	for i := 0; i < service.options.Workers; i++ {
		service.wg.Add(1)
		go service.worker()
	}
	return nil
}

// Close stops admission and claims, then waits for active work. It does not cancel
// in-flight HTTP deliveries; ctx bounds the caller's wait, not the HTTP request.
func (service *Service) Close(ctx context.Context) error {
	service.mu.Lock()
	if !service.closed {
		service.closed = true
		service.cancel()
		go func() {
			service.wg.Wait()
			close(service.done)
		}()
	}
	service.mu.Unlock()
	select {
	case <-service.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type publishBuffer struct {
	bytes.Buffer
	job Job
}

// One reusable set of buffers, idle timer and heartbeat goroutine per worker.
// Per-operation timeout contexts remain necessary to bound backend calls.
type worker struct {
	service       *Service
	job           Job
	lease         Lease
	idle          *time.Timer
	watch         chan leaseWatch
	watched       chan struct{}
	heartbeatDone chan struct{}
}

type leaseWatch struct {
	ctx    context.Context
	cancel context.CancelFunc
	lease  Lease
}

func newWorker(service *Service) *worker {
	w := &worker{
		service: service, idle: time.NewTimer(time.Hour), watch: make(chan leaseWatch),
		watched: make(chan struct{}), heartbeatDone: make(chan struct{}),
	}
	w.idle.Stop()
	go w.heartbeat()
	return w
}

func (w *worker) close() {
	w.idle.Stop()
	close(w.watch)
	<-w.heartbeatDone
}

func (w *worker) setWatch(watch leaseWatch) {
	w.watch <- watch
	<-w.watched
}

func (w *worker) heartbeat() {
	defer close(w.heartbeatDone)
	ticker := time.NewTicker(w.service.options.LeaseDuration / 3)
	ticker.Stop()
	defer ticker.Stop()
	var active leaseWatch
	for {
		select {
		case watch, ok := <-w.watch:
			if !ok {
				return
			}
			active = watch
			if active.cancel == nil {
				ticker.Stop()
			} else {
				ticker.Reset(w.service.options.LeaseDuration / 3)
			}
			w.watched <- struct{}{}
		case <-ticker.C:
			if active.cancel == nil {
				continue
			}
			ctx, cancel := context.WithTimeout(active.ctx, min(w.service.options.Timeout, w.service.options.LeaseDuration/3))
			err := w.service.options.Queue.Renew(ctx, active.lease, w.service.options.LeaseDuration)
			cancel()
			if err != nil {
				if active.ctx.Err() == nil {
					active.cancel()
					w.service.report(err)
				}
				ticker.Stop()
			}
		}
	}
}

func (service *Service) worker() {
	defer service.wg.Done()
	w := newWorker(service)
	defer w.close()
	for service.stop.Err() == nil {
		payload, deliveries := w.job.Payload[:0], w.job.Deliveries[:0]
		clear(w.job.Deliveries)
		w.job = Job{Payload: payload, Deliveries: deliveries}
		w.lease = Lease{}
		ctx, cancel := context.WithTimeout(service.stop, service.options.Timeout)
		err := service.options.Queue.Claim(ctx, service.options.LeaseDuration, &w.job, &w.lease)
		cancel()
		if err == nil {
			err = w.process()
		}
		if err == nil {
			continue
		}
		if !errors.Is(err, ErrNoJob) && service.stop.Err() == nil {
			service.report(err)
		}
		w.idle.Reset(service.options.PollInterval)
		select {
		case <-w.idle.C:
		case <-service.stop.Done():
		}
		w.idle.Stop()
	}
}

func (w *worker) checkpoint(ctx context.Context, index int, release bool) error {
	storeCtx, cancel := context.WithTimeout(ctx, w.service.options.Timeout)
	defer cancel()
	if release {
		return w.service.options.Queue.Release(storeCtx, w.lease, &w.job)
	}
	if index >= 0 {
		return w.service.options.Queue.SaveDelivery(storeCtx, w.lease, index, &w.job.Deliveries[index])
	}
	return w.service.options.Queue.Save(storeCtx, w.lease, &w.job)
}

func (w *worker) process() error {
	service, job, lease := w.service, &w.job, w.lease
	if job.ID != lease.JobID || lease.Token == "" {
		return fmt.Errorf("invalid webhook queue claim")
	}
	ctx, cancel := context.WithCancel(context.Background())
	w.setWatch(leaseWatch{ctx: ctx, cancel: cancel, lease: lease})
	defer func() { cancel(); w.setWatch(leaseWatch{}) }()
	def, exists := service.definitions[job.Name]
	if !exists {
		job.State, job.LastError = Failed, "webhook definition is not registered"
		return w.checkpoint(ctx, -1, true)
	}
	if !job.Resolved {
		lookupCtx, lookupCancel := context.WithTimeout(ctx, service.options.Timeout)
		job.Deliveries = job.Deliveries[:0]
		var lookupErr error
		for destination, err := range service.options.Destinations.List(lookupCtx, job.Name) {
			if err != nil {
				lookupErr = err
				break
			}
			if destination == nil {
				lookupErr = fmt.Errorf("nil webhook destination")
				break
			}
			job.Deliveries = append(job.Deliveries, Delivery{Destination: *destination, State: Pending})
		}
		if lookupErr == nil {
			lookupErr = lookupCtx.Err()
		}
		lookupCancel()
		if lookupErr != nil {
			// Never persist or deliver a partial destination snapshot.
			clear(job.Deliveries)
			job.Deliveries = job.Deliveries[:0]
			job.LookupAttempts++
			job.LastError = lookupErr.Error()
			job.NextAttempt = time.Now().Add(service.retryDelay(job.LookupAttempts))
			if job.LookupAttempts >= service.options.MaxAttempts {
				job.State = Failed
			}
			return w.checkpoint(ctx, -1, true)
		}
		job.Resolved = true
		job.LastError = ""
		if err := w.checkpoint(ctx, -1, false); err != nil {
			return err
		}
	}
	for i := range job.Deliveries {
		delivery := &job.Deliveries[i]
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if service.stop.Err() != nil {
			break
		}
		if delivery.State != Pending || time.Now().Before(delivery.NextAttempt) {
			continue
		}
		if delivery.Attempts >= service.options.MaxAttempts {
			delivery.State = Failed
			if delivery.LastError == "" {
				delivery.LastError = "maximum delivery attempts reached"
			}
			continue
		}
		delivery.Attempts++
		// Persist the attempt before HTTP so a crash cannot reset the attempt limit.
		if err := w.checkpoint(ctx, i, false); err != nil {
			return err
		}
		err := def.send(delivery.Destination, job.Payload, service.options.Timeout)
		if err == nil {
			delivery.State, delivery.LastError = Complete, ""
		} else {
			delivery.LastError = err.Error()
			retry, after := retryable(err)
			if retry && delivery.Attempts < service.options.MaxAttempts {
				delivery.NextAttempt = time.Now().Add(max(after, service.retryDelay(delivery.Attempts)))
			} else {
				delivery.State = Failed
			}
		}
		if err := w.checkpoint(ctx, i, false); err != nil {
			return err
		}
	}
	job.State, job.NextAttempt = Complete, time.Time{}
	for _, delivery := range job.Deliveries {
		if delivery.State == Failed && job.State != Pending {
			job.State = Failed
		}
		if delivery.State == Pending {
			if job.State != Pending || delivery.NextAttempt.Before(job.NextAttempt) {
				job.NextAttempt = delivery.NextAttempt
			}
			job.State = Pending
		}
	}
	return w.checkpoint(ctx, -1, true)
}

func retryable(err error) (bool, time.Duration) {
	if errors.Is(err, papi.ErrInvalidWebhookDestination) || errors.Is(err, papi.ErrMissingWebhookToken) {
		return false, 0
	}
	var status *papi.WebhookStatusError
	if errors.As(err, &status) {
		return status.StatusCode == 429 || status.StatusCode >= 500 && status.StatusCode <= 599, status.RetryAfter
	}
	return true, 0
}

func (service *Service) retryDelay(attempt int) time.Duration {
	// Cap exponential backoff before converting to Duration to avoid overflow.
	delay := math.Ldexp(float64(service.options.RetryDelay), min(attempt-1, 30))
	delay *= 0.5 + mathrand.Float64()
	return time.Duration(min(delay, float64(24*time.Hour)))
}

func (service *Service) report(err error) {
	if service.options.OnError != nil {
		service.options.OnError(err)
	}
}
