package webhook

import (
	"bytes"
	"context"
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
	Store        Store
	Workers      int           // Defaults to 1.
	Timeout      time.Duration // Per claim, HTTP attempt, and finish; defaults to 10 seconds.
	MaxAttempts  int           // Includes the initial attempt; defaults to 5.
	RetryDelay   time.Duration // Initial backoff; defaults to 1 second.
	PollInterval time.Duration // Recovery delay after draining stops; defaults to 1 minute.
	OnError      func(error)   // Optional storage/worker error observer; may be called concurrently.
}

type definition struct {
	name   string
	encode func(io.Writer, any) error
	send   func(papi.WebhookDestination, []byte, time.Duration) error
}

// Service owns one worker pool for all event definitions. Register definitions at
// startup, before Start. Storage and subscription fan-out belong to the application.
type Service struct {
	api           *papi.API
	options       ServiceOptions
	definitions   map[string]definition
	mu            sync.Mutex
	started       bool
	closed        bool
	stop          context.Context
	cancel        context.CancelFunc
	wg            sync.WaitGroup
	done          chan struct{}
	publishers    sync.Pool
	leaseDuration time.Duration
	wake          chan struct{}
}

func NewService(api *papi.API, options ServiceOptions) (*Service, error) {
	if api == nil || options.Store == nil {
		return nil, fmt.Errorf("webhook service requires an API and store")
	}
	if options.Workers < 0 || options.Timeout < 0 || options.MaxAttempts < 0 || options.RetryDelay < 0 || options.PollInterval < 0 {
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
	// A lease covers the claim, HTTP attempt, and final storage update, plus a margin.
	if options.Timeout > (time.Duration(1<<63-1)-time.Second)/3 {
		return nil, fmt.Errorf("webhook timeout is too large")
	}
	if options.PollInterval == 0 {
		options.PollInterval = time.Minute
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Service{
		api: api, options: options, definitions: make(map[string]definition),
		stop: ctx, cancel: cancel, done: make(chan struct{}),
		publishers:    sync.Pool{New: func() any { return new(bytes.Buffer) }},
		leaseDuration: 3*options.Timeout + time.Second,
		wake:          make(chan struct{}, 1),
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

// Publish persists owned JSON bytes and wakes the dispatcher after enqueueing.
// The caller's context only controls enqueueing.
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
	buffer := service.publishers.Get().(*bytes.Buffer)
	defer func() {
		buffer.Reset()
		service.publishers.Put(buffer)
	}()
	if err := def.encode(buffer, payload); err != nil {
		return err
	}
	if err := service.options.Store.Enqueue(ctx, def.name, buffer.Bytes()); err != nil {
		return err
	}
	service.Signal()
	return nil
}

// Signal wakes the dispatcher to check for ready deliveries. Call it after
// committing deliveries through application-owned storage. It does not enqueue
// data or wait for delivery; concurrent notifications are nonblocking and coalesced.
// Startup and recovery checks discover committed work even if Signal is missed.
func (service *Service) Signal() {
	select {
	case service.wake <- struct{}{}:
	default:
	}
}

// Start launches the shared workers. Definitions cannot be added afterward.
func (service *Service) Start() error {
	service.mu.Lock()
	defer service.mu.Unlock()
	if service.closed || service.started {
		return fmt.Errorf("webhook service is already started or closed")
	}
	service.started = true
	jobs := make(chan *deliveryWork)
	completed := make(chan *deliveryWork, service.options.Workers)
	for i := 0; i < service.options.Workers; i++ {
		service.wg.Add(1)
		go service.worker(jobs, completed)
	}
	service.wg.Add(1)
	go service.poll(jobs, completed)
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

func (service *Service) worker(jobs <-chan *deliveryWork, completed chan<- *deliveryWork) {
	defer service.wg.Done()
	for work := range jobs {
		work.err = service.process(&work.delivery, &work.result)
		if work.err != nil && service.stop.Err() == nil {
			service.report(work.err)
		}
		completed <- work
	}
}

func (service *Service) process(delivery *Delivery, result *DeliveryResult) error {
	if delivery.ID == "" || delivery.ClaimToken == "" || delivery.Attempts < 1 {
		return fmt.Errorf("invalid webhook store claim")
	}
	*result = DeliveryResult{State: Complete}
	def, exists := service.definitions[delivery.Name]
	switch {
	case service.stop.Err() != nil:
		// A claim acquired concurrently with shutdown must be released without sending.
		result.State = Pending
	case !exists:
		result.State, result.LastError = Failed, "webhook definition is not registered"
	case delivery.Attempts > service.options.MaxAttempts:
		result.State, result.LastError = Failed, "maximum delivery attempts reached"
	default:
		if err := def.send(delivery.Destination, delivery.Payload, service.options.Timeout); err != nil {
			result.State, result.LastError = Failed, err.Error()
			retry, after := retryable(err)
			if retry && delivery.Attempts < service.options.MaxAttempts {
				result.State = Pending
				result.NextAttempt = time.Now().Add(max(after, service.retryDelay(delivery.Attempts)))
			}
		}
	}
	// Finishing an acquired claim is independent of shutdown cancellation.
	ctx, cancel := context.WithTimeout(context.Background(), service.options.Timeout)
	defer cancel()
	return service.options.Store.Finish(ctx, delivery, result)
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
