package webhook

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"sync"
	"testing"
	"time"

	"github.com/webmafia/papi"
	"github.com/webmafia/papi/registry"
)

// A test-only storage adapter exercises the lease protocol; production storage is provided by callers.
type memoryQueue struct {
	mu            sync.Mutex
	jobs          map[string]Job
	leases        map[string]Lease
	expiry        map[string]time.Time
	serial        int
	renewErr      error
	renewed       chan struct{}
	saveErr       error
	fullSaves     int
	progressSaves int
}

func newMemoryQueue() *memoryQueue {
	return &memoryQueue{jobs: make(map[string]Job), leases: make(map[string]Lease), expiry: make(map[string]time.Time)}
}

func copyJob(job Job) Job {
	job.Payload = append([]byte(nil), job.Payload...)
	job.Deliveries = append([]Delivery(nil), job.Deliveries...)
	return job
}

func (q *memoryQueue) Enqueue(ctx context.Context, job *Job) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	q.jobs[job.ID] = copyJob(*job)
	return nil
}

func (q *memoryQueue) Claim(ctx context.Context, duration time.Duration, out *Job, outLease *Lease) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	for id, job := range q.jobs {
		if job.State == Pending && !time.Now().Before(job.NextAttempt) && !time.Now().Before(q.expiry[id]) {
			q.serial++
			lease := Lease{JobID: id, Token: fmt.Sprint(q.serial)}
			q.leases[id], q.expiry[id] = lease, time.Now().Add(duration)
			payload, deliveries := out.Payload[:0], out.Deliveries[:0]
			*out = job
			out.Payload = append(payload, job.Payload...)
			out.Deliveries = append(deliveries, job.Deliveries...)
			*outLease = lease
			return nil
		}
	}
	return ErrNoJob
}

func claim(ctx context.Context, q Queue, duration time.Duration) (Job, Lease, error) {
	var job Job
	var lease Lease
	err := q.Claim(ctx, duration, &job, &lease)
	return job, lease, err
}

func (q *memoryQueue) owned(ctx context.Context, lease Lease) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if q.leases[lease.JobID] != lease || !time.Now().Before(q.expiry[lease.JobID]) {
		return ErrLeaseLost
	}
	return nil
}

func (q *memoryQueue) Save(ctx context.Context, lease Lease, job *Job) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if err := q.owned(ctx, lease); err != nil {
		return err
	}
	if q.saveErr != nil {
		return q.saveErr
	}
	q.jobs[job.ID] = copyJob(*job)
	q.fullSaves++
	return nil
}

func (q *memoryQueue) SaveDelivery(ctx context.Context, lease Lease, index int, delivery *Delivery) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if err := q.owned(ctx, lease); err != nil {
		return err
	}
	if q.saveErr != nil {
		return q.saveErr
	}
	q.jobs[lease.JobID].Deliveries[index] = *delivery
	q.progressSaves++
	return nil
}

func (q *memoryQueue) Renew(ctx context.Context, lease Lease, duration time.Duration) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.renewed != nil {
		close(q.renewed)
		q.renewed = nil
	}
	if q.renewErr != nil {
		delete(q.leases, lease.JobID)
		delete(q.expiry, lease.JobID)
		return q.renewErr
	}
	if err := q.owned(ctx, lease); err != nil {
		return err
	}
	q.expiry[lease.JobID] = time.Now().Add(duration)
	return nil
}

func (q *memoryQueue) Release(ctx context.Context, lease Lease, job *Job) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if err := q.owned(ctx, lease); err != nil {
		return err
	}
	q.jobs[job.ID] = copyJob(*job)
	delete(q.leases, job.ID)
	delete(q.expiry, job.ID)
	return nil
}

func (q *memoryQueue) snapshot() Job {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, job := range q.jobs {
		return copyJob(job)
	}
	return Job{}
}

func (q *memoryQueue) ready() {
	q.mu.Lock()
	defer q.mu.Unlock()
	for id, job := range q.jobs {
		job.NextAttempt = time.Time{}
		for i := range job.Deliveries {
			job.Deliveries[i].NextAttempt = time.Time{}
		}
		q.jobs[id] = job
	}
}

type destinationsFunc func(context.Context, string) ([]papi.WebhookDestination, error)

func (f destinationsFunc) List(ctx context.Context, name string) iter.Seq2[*papi.WebhookDestination, error] {
	return func(yield func(*papi.WebhookDestination, error) bool) {
		destinations, err := f(ctx, name)
		if err != nil {
			yield(nil, err)
			return
		}
		var destination papi.WebhookDestination
		for _, value := range destinations {
			destination = value
			if !yield(&destination, nil) {
				return
			}
		}
	}
}

type event struct {
	IDs []string `json:"ids"`
}

func testService(t *testing.T, q Queue, lookup Destinations) *Service {
	t.Helper()
	api, err := papi.NewAPI(registry.NewRegistry())
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewService(api, ServiceOptions{Queue: q, Destinations: lookup, PollInterval: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if err := NewWebhook(s, event{}, papi.WebhookOptions{Name: "event"}); err != nil {
		t.Fatal(err)
	}
	return s
}

func processJob(s *Service, job Job, lease Lease) error {
	w := newWorker(s)
	defer w.close()
	w.job, w.lease = job, lease
	return w.process()
}

func processNext(t *testing.T, s *Service) {
	t.Helper()
	job, lease, err := claim(context.Background(), s.options.Queue, s.options.LeaseDuration)
	if err != nil {
		t.Fatal(err)
	}
	if err := processJob(s, job, lease); err != nil {
		t.Fatal(err)
	}
}

func TestServiceRetriesAndRestart(t *testing.T) {
	q := newMemoryQueue()
	lookups := 0
	s := testService(t, q, destinationsFunc(func(context.Context, string) ([]papi.WebhookDestination, error) {
		lookups++
		return []papi.WebhookDestination{{URL: "a"}, {URL: "b"}, {URL: "c"}}, nil
	}))
	payload := event{IDs: []string{"original"}}
	if err := s.Publish(context.Background(), "event", &payload); err != nil {
		t.Fatal(err)
	}
	payload.IDs[0] = "changed"
	if err := s.Publish(context.Background(), "unknown", payload); err == nil {
		t.Fatal("unknown event accepted")
	}
	if err := s.Publish(context.Background(), "event", "wrong type"); err == nil {
		t.Fatal("wrong payload type accepted")
	}
	calls := make(map[string]int)
	send := func(destination papi.WebhookDestination, body []byte, timeout time.Duration) error {
		calls[destination.URL]++
		if string(body) != `{"ids":["original"]}` || timeout != s.options.Timeout {
			t.Errorf("incorrect persistent delivery: %s", body)
		}
		switch destination.URL {
		case "b":
			if calls["b"] == 1 {
				return &papi.WebhookStatusError{StatusCode: 429, RetryAfter: time.Hour}
			}
		case "c":
			return &papi.WebhookStatusError{StatusCode: 401}
		}
		return nil
	}
	def := s.definitions["event"]
	def.send = send
	s.definitions["event"] = def
	processNext(t, s)
	job := q.snapshot()
	if job.State != Pending || !job.Resolved || job.Deliveries[0].State != Complete || job.Deliveries[2].State != Failed {
		t.Fatalf("incorrect destination progress: %+v", job)
	}
	if time.Until(job.NextAttempt) < 59*time.Minute {
		t.Fatal("Retry-After was not honored")
	}
	if _, _, err := claim(context.Background(), q, time.Minute); !errors.Is(err, ErrNoJob) {
		t.Fatal("delayed retry was claimed early")
	}
	// Recreate the service against the same persisted jobs. Do not look up a new snapshot.
	restarted := testService(t, q, destinationsFunc(func(context.Context, string) ([]papi.WebhookDestination, error) {
		t.Error("destinations were resolved again after restart")
		return nil, errors.New("lookup must not run")
	}))
	def = restarted.definitions["event"]
	def.send = send
	restarted.definitions["event"] = def
	q.ready()
	processNext(t, restarted)
	if job = q.snapshot(); job.State != Failed || job.Deliveries[1].State != Complete || job.Deliveries[1].Attempts != 2 {
		t.Fatalf("incorrect terminal result: %+v", job)
	}
	if q.fullSaves != 1 || q.progressSaves != 8 {
		t.Fatalf("delivery progress rewrote snapshots: full=%d, progress=%d", q.fullSaves, q.progressSaves)
	}
	if calls["a"] != 1 || calls["b"] != 2 || calls["c"] != 1 || lookups != 1 {
		t.Fatalf("successful/permanent deliveries were retried: %v", calls)
	}
}

type destinationSequence iter.Seq2[*papi.WebhookDestination, error]

func (sequence destinationSequence) List(context.Context, string) iter.Seq2[*papi.WebhookDestination, error] {
	return iter.Seq2[*papi.WebhookDestination, error](sequence)
}

func TestServiceDiscardsPartialDestinationSequence(t *testing.T) {
	q := newMemoryQueue()
	s := testService(t, q, destinationSequence(func(yield func(*papi.WebhookDestination, error) bool) {
		var destination = papi.WebhookDestination{URL: "first"}
		if !yield(&destination, nil) {
			return
		}
		yield(nil, errors.New("cursor failed halfway"))
	}))
	if err := s.Publish(context.Background(), "event", &event{}); err != nil {
		t.Fatal(err)
	}
	processNext(t, s)
	job := q.snapshot()
	if job.Resolved || len(job.Deliveries) != 0 || job.State != Pending || job.LookupAttempts != 1 {
		t.Fatalf("partial snapshot was retained: %+v", job)
	}
}

func TestWorkerReusesClaimStorage(t *testing.T) {
	q := newMemoryQueue()
	s := testService(t, q, destinationsFunc(func(context.Context, string) ([]papi.WebhookDestination, error) {
		return []papi.WebhookDestination{{URL: "destination"}}, nil
	}))
	def := s.definitions["event"]
	def.send = func(papi.WebhookDestination, []byte, time.Duration) error { return nil }
	s.definitions["event"] = def
	for i := 0; i < 2; i++ {
		if err := s.Publish(context.Background(), "event", &event{IDs: []string{"event"}}); err != nil {
			t.Fatal(err)
		}
	}
	w := newWorker(s)
	defer w.close()
	payload := make([]byte, 128)
	deliveries := make([]Delivery, 4)
	w.job.Payload, w.job.Deliveries = payload[:0], deliveries[:0]
	for i := 0; i < 2; i++ {
		if err := q.Claim(context.Background(), time.Minute, &w.job, &w.lease); err != nil {
			t.Fatal(err)
		}
		if err := w.process(); err != nil {
			t.Fatal(err)
		}
		if &w.job.Payload[0] != &payload[0] || &w.job.Deliveries[0] != &deliveries[0] {
			t.Fatal("claim or destination lookup discarded reusable worker storage")
		}
	}
}

type discardQueue struct{ Queue }

func (discardQueue) Enqueue(context.Context, *Job) error { return nil }

func BenchmarkPublishPointer(b *testing.B) {
	type payload struct {
		ID      string     `json:"id"`
		Padding [8192]byte `json:"-"`
	}
	api, err := papi.NewAPI(registry.NewRegistry())
	if err != nil {
		b.Fatal(err)
	}
	s, err := NewService(api, ServiceOptions{
		Queue: discardQueue{},
		Destinations: destinationsFunc(func(context.Context, string) ([]papi.WebhookDestination, error) {
			return nil, nil
		}),
	})
	if err != nil {
		b.Fatal(err)
	}
	if err := NewWebhook(s, payload{}, papi.WebhookOptions{Name: "benchmark"}); err != nil {
		b.Fatal(err)
	}
	value := payload{ID: "event"}
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := s.Publish(ctx, "benchmark", &value); err != nil {
			b.Fatal(err)
		}
	}
}

func TestServiceLookupFailure(t *testing.T) {
	q := newMemoryQueue()
	lookups := 0
	s := testService(t, q, destinationsFunc(func(context.Context, string) ([]papi.WebhookDestination, error) {
		lookups++
		if lookups == 1 {
			return nil, errors.New("database unavailable")
		}
		return nil, nil
	}))
	if err := s.Publish(context.Background(), "event", event{}); err != nil {
		t.Fatal(err)
	}
	processNext(t, s)
	if job := q.snapshot(); job.Resolved || job.State != Pending || job.LookupAttempts != 1 {
		t.Fatalf("lookup failure lost work: %+v", job)
	}
	q.ready()
	processNext(t, s)
	if job := q.snapshot(); !job.Resolved || job.State != Complete || len(job.Deliveries) != 0 {
		t.Fatalf("empty destination list was not completed: %+v", job)
	}
}

func TestServiceLeaseLoss(t *testing.T) {
	q := newMemoryQueue()
	renewed := make(chan struct{})
	q.renewed, q.renewErr = renewed, ErrLeaseLost
	s := testService(t, q, destinationsFunc(func(context.Context, string) ([]papi.WebhookDestination, error) {
		return []papi.WebhookDestination{{URL: "a"}}, nil
	}))
	s.options.LeaseDuration = 30 * time.Millisecond
	def := s.definitions["event"]
	def.send = func(papi.WebhookDestination, []byte, time.Duration) error {
		<-renewed
		return nil
	}
	s.definitions["event"] = def
	if err := s.Publish(context.Background(), "event", event{}); err != nil {
		t.Fatal(err)
	}
	job, lease, err := claim(context.Background(), q, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := processJob(s, job, lease); err == nil {
		t.Fatal("lease loss was ignored")
	}
	if q.snapshot().Deliveries[0].State != Pending {
		t.Fatal("progress was committed after losing the lease")
	}
}

func TestServiceShutdown(t *testing.T) {
	q := newMemoryQueue()
	s := testService(t, q, destinationsFunc(func(context.Context, string) ([]papi.WebhookDestination, error) {
		return []papi.WebhookDestination{{URL: "a"}, {URL: "b"}}, nil
	}))
	started, finish := make(chan struct{}), make(chan struct{})
	def := s.definitions["event"]
	def.send = func(destination papi.WebhookDestination, _ []byte, _ time.Duration) error {
		if destination.URL != "a" {
			t.Error("new delivery started during shutdown")
		}
		close(started)
		<-finish
		return nil
	}
	s.definitions["event"] = def
	if err := s.Publish(context.Background(), "event", event{}); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("worker did not start")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if err := s.Close(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Close did not respect the wait deadline: %v", err)
	}
	if err := s.Publish(context.Background(), "event", event{}); err == nil {
		t.Fatal("closed service accepted work")
	}
	close(finish)
	if err := s.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	job := q.snapshot()
	if job.State != Pending || job.Deliveries[0].State != Complete || job.Deliveries[1].Attempts != 0 {
		t.Fatalf("shutdown lost pending work: %+v", job)
	}
}

func TestRetryClassification(t *testing.T) {
	for _, tc := range []struct {
		err   error
		retry bool
	}{
		{papi.ErrMissingWebhookToken, false},
		{fmt.Errorf("wrapped: %w", papi.ErrInvalidWebhookDestination), false},
		{&papi.WebhookStatusError{StatusCode: 302}, false},
		{&papi.WebhookStatusError{StatusCode: 429}, true},
		{&papi.WebhookStatusError{StatusCode: 503}, true},
		{errors.New("network failure"), true},
	} {
		if retry, _ := retryable(tc.err); retry != tc.retry {
			t.Errorf("retryable(%v) = %v", tc.err, retry)
		}
	}
	q := newMemoryQueue()
	s := testService(t, q, destinationsFunc(func(context.Context, string) ([]papi.WebhookDestination, error) { return nil, nil }))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.Publish(ctx, "event", event{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("enqueue context ignored: %v", err)
	}
	if q.snapshot().ID != "" {
		t.Fatal("canceled enqueue persisted a job")
	}
}

func TestServiceCheckpointAndAttemptLimit(t *testing.T) {
	q := newMemoryQueue()
	s := testService(t, q, destinationsFunc(func(context.Context, string) ([]papi.WebhookDestination, error) {
		return []papi.WebhookDestination{{URL: "a"}}, nil
	}))
	s.options.MaxAttempts = 1
	calls := 0
	def := s.definitions["event"]
	def.send = func(papi.WebhookDestination, []byte, time.Duration) error {
		calls++
		return errors.New("network error")
	}
	s.definitions["event"] = def
	if err := s.Publish(context.Background(), "event", event{}); err != nil {
		t.Fatal(err)
	}
	job, lease, err := claim(context.Background(), q, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	q.saveErr = errors.New("checkpoint unavailable")
	if err := processJob(s, job, lease); err == nil || calls != 0 {
		t.Fatal("HTTP delivery proceeded without a durable snapshot")
	}
	q.saveErr = nil
	if err := processJob(s, job, lease); err != nil {
		t.Fatal(err)
	}
	if result := q.snapshot(); result.State != Failed || result.Deliveries[0].Attempts != 1 || calls != 1 {
		t.Fatalf("attempt limit not enforced: %+v", result)
	}
}

func TestServiceImmediateDestinationIsNotDelayed(t *testing.T) {
	q := newMemoryQueue()
	s := testService(t, q, destinationsFunc(func(context.Context, string) ([]papi.WebhookDestination, error) { return nil, nil }))
	// Shutdown leaves both destinations pending; the ready one must remain immediately claimable.
	s.cancel()
	if err := q.Enqueue(context.Background(), &Job{
		ID: "job", Name: "event", State: Pending, Resolved: true,
		Deliveries: []Delivery{
			{State: Pending},
			{State: Pending, NextAttempt: time.Now().Add(time.Hour)},
		},
	}); err != nil {
		t.Fatal(err)
	}
	processNext(t, s)
	if !q.snapshot().NextAttempt.IsZero() {
		t.Fatal("a future retry delayed an immediately ready destination")
	}
}
