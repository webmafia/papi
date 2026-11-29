package webhook

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/webmafia/papi"
	"github.com/webmafia/papi/registry"
)

type observedStore struct {
	Store
	calls  chan error
	active atomic.Int32
	max    atomic.Int32
}

func (store *observedStore) Claim(ctx context.Context, duration time.Duration, out *Delivery) error {
	active := store.active.Add(1)
	for previous := store.max.Load(); active > previous; previous = store.max.Load() {
		if store.max.CompareAndSwap(previous, active) {
			break
		}
	}
	err := store.Store.Claim(ctx, duration, out)
	store.active.Add(-1)
	select {
	case store.calls <- err:
	default:
	}
	return err
}

func awaitClaim(t *testing.T, store *observedStore) error {
	t.Helper()
	select {
	case err := <-store.calls:
		return err
	case <-time.After(time.Second):
		t.Fatal("dispatcher did not claim")
		return nil
	}
}

func noClaim(t *testing.T, store *observedStore) {
	t.Helper()
	select {
	case err := <-store.calls:
		t.Fatalf("unexpected store poll: %v", err)
	case <-time.After(25 * time.Millisecond):
	}
}

func TestSinglePollerAndPublishWake(t *testing.T) {
	memory := newMemoryStore()
	store := &observedStore{Store: memory, calls: make(chan error, 16)}
	api, err := papi.NewAPI(registry.NewRegistry())
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(api, ServiceOptions{Store: store, Workers: 8})
	if err != nil {
		t.Fatal(err)
	}
	if service.options.PollInterval != time.Minute {
		t.Fatal("recovery polling must default to one minute")
	}
	if err := NewWebhook(service, event{}, papi.WebhookOptions{Name: "event"}); err != nil {
		t.Fatal(err)
	}
	if err := service.Start(); err != nil {
		t.Fatal(err)
	}
	defer service.Close(context.Background())
	if err := awaitClaim(t, store); !errors.Is(err, ErrNoDelivery) {
		t.Fatalf("startup poll failed: %v", err)
	}
	noClaim(t, store) // Eight idle workers still produce only one startup poll.
	if err := service.Publish(context.Background(), "event", &event{}); err != nil {
		t.Fatal(err)
	}
	if err := awaitClaim(t, store); !errors.Is(err, ErrNoDelivery) {
		t.Fatalf("publish did not wake the poller: %v", err)
	}
	noClaim(t, store)
	memory.mu.Lock()
	memory.enqueueErr = errors.New("storage unavailable")
	memory.mu.Unlock()
	if err := service.Publish(context.Background(), "event", &event{}); err == nil {
		t.Fatal("failed enqueue accepted")
	}
	noClaim(t, store) // A failed enqueue must not wake the dispatcher.
	if store.max.Load() != 1 {
		t.Fatal("more than one poller called Claim")
	}
}

func TestPollerBackpressureAndStartupRecovery(t *testing.T) {
	memory := newMemoryStore()
	memory.destinations["event"] = []papi.WebhookDestination{{URL: "a"}, {URL: "b"}, {URL: "c"}, {URL: "d"}}
	// Simulate deliveries left by a previous instance, with no Publish wakeup.
	if err := memory.Enqueue(context.Background(), "event", []byte(`{"ids":[]}`)); err != nil {
		t.Fatal(err)
	}
	store := &observedStore{Store: memory, calls: make(chan error, 16)}
	service := testService(t, store)
	service.options.Workers, service.options.PollInterval = 2, time.Hour
	release := make(chan struct{})
	var once sync.Once
	defer func() { once.Do(func() { close(release) }); service.Close(context.Background()) }()
	done := make(chan struct{}, 4)
	def := service.definitions["event"]
	def.send = func(papi.WebhookDestination, []byte, time.Duration) error {
		done <- struct{}{}
		<-release
		return nil
	}
	service.definitions["event"] = def
	if err := service.Start(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := awaitClaim(t, store); err != nil {
			t.Fatal(err)
		}
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("claimed delivery was not delegated")
		}
	}
	noClaim(t, store) // Do not lease another delivery while both workers are busy.
	once.Do(func() { close(release) })
	for i := 0; i < 2; i++ {
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("dispatcher did not continue draining without another publish")
		}
	}
	if err := service.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if store.max.Load() != 1 {
		t.Fatal("claims ran concurrently")
	}
	for _, entry := range memory.snapshot() {
		if entry.result.State != Complete || entry.delivery.Attempts != 1 {
			t.Fatal("dispatcher duplicated or lost work")
		}
	}
}

type pausedClaimStore struct {
	Store
	first   atomic.Bool
	started chan struct{}
	resume  chan struct{}
}

func (store *pausedClaimStore) Claim(ctx context.Context, duration time.Duration, out *Delivery) error {
	if store.first.CompareAndSwap(false, true) {
		close(store.started)
		select {
		case <-store.resume:
			return ErrNoDelivery // The initial query saw no rows before enqueue committed.
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return store.Store.Claim(ctx, duration, out)
}

func TestPublishWakeDuringClaim(t *testing.T) {
	memory := newMemoryStore()
	memory.destinations["event"] = []papi.WebhookDestination{{URL: "a"}}
	store := &pausedClaimStore{Store: memory, started: make(chan struct{}), resume: make(chan struct{})}
	service := testService(t, store)
	service.options.PollInterval = time.Hour
	delivered := make(chan struct{}, 1)
	def := service.definitions["event"]
	def.send = func(papi.WebhookDestination, []byte, time.Duration) error { delivered <- struct{}{}; return nil }
	service.definitions["event"] = def
	if err := service.Start(); err != nil {
		t.Fatal(err)
	}
	defer service.Close(context.Background())
	select {
	case <-store.started:
	case <-time.After(time.Second):
		t.Fatal("startup claim did not run")
	}
	if err := service.Publish(context.Background(), "event", &event{}); err != nil {
		t.Fatal(err)
	}
	close(store.resume)
	select {
	case <-delivered:
	case <-time.After(time.Second):
		t.Fatal("publish wakeup was lost during an empty claim")
	}
}

func TestSignalCommittedDeliveries(t *testing.T) {
	memory := newMemoryStore()
	memory.destinations["event"] = []papi.WebhookDestination{{URL: "a"}}
	store := &pausedClaimStore{Store: memory, started: make(chan struct{}), resume: make(chan struct{})}
	service := testService(t, store)
	service.options.PollInterval = time.Hour
	delivered := make(chan struct{}, 1)
	def := service.definitions["event"]
	def.send = func(papi.WebhookDestination, []byte, time.Duration) error { delivered <- struct{}{}; return nil }
	service.definitions["event"] = def
	if err := service.Start(); err != nil {
		t.Fatal(err)
	}
	defer service.Close(context.Background())
	select {
	case <-store.started:
	case <-time.After(time.Second):
		t.Fatal("startup claim did not run")
	}
	// Commit through application-owned storage without calling Publish.
	if err := memory.Enqueue(context.Background(), "event", []byte(`{"ids":[]}`)); err != nil {
		t.Fatal(err)
	}
	// The dispatcher is blocked in Claim: repeated concurrent signals must not block.
	var callers sync.WaitGroup
	for i := 0; i < 100; i++ {
		callers.Add(1)
		go func() { defer callers.Done(); service.Signal() }()
	}
	signaled := make(chan struct{})
	go func() { callers.Wait(); close(signaled) }()
	select {
	case <-signaled:
	case <-time.After(time.Second):
		t.Fatal("concurrent signals blocked")
	}
	close(store.resume)
	select {
	case <-delivered:
	case <-time.After(time.Second):
		t.Fatal("signal did not dispatch committed delivery")
	}
}

func TestPollerRetryDeadlines(t *testing.T) {
	memory := newMemoryStore()
	memory.destinations["event"] = []papi.WebhookDestination{{URL: "a"}, {URL: "b"}}
	service := testService(t, memory)
	service.options.Workers, service.options.PollInterval, service.options.RetryDelay = 2, time.Hour, time.Millisecond
	var mu sync.Mutex
	attempts := make(map[string]int)
	delivered := make(chan string, 2)
	def := service.definitions["event"]
	def.send = func(destination papi.WebhookDestination, _ []byte, _ time.Duration) error {
		mu.Lock()
		defer mu.Unlock()
		attempts[destination.URL]++
		if attempts[destination.URL] == 1 {
			after := 40 * time.Millisecond
			if destination.URL == "b" {
				after = 150 * time.Millisecond
			}
			return &papi.WebhookStatusError{StatusCode: 429, RetryAfter: after}
		}
		delivered <- destination.URL
		return nil
	}
	service.definitions["event"] = def
	if err := service.Publish(context.Background(), "event", &event{}); err != nil {
		t.Fatal(err)
	}
	if err := service.Start(); err != nil {
		t.Fatal(err)
	}
	defer service.Close(context.Background())
	for i := 0; i < 2; i++ {
		select {
		case <-delivered:
		case <-time.After(time.Second):
			t.Fatal("retry waited for the recovery poll or a deadline was lost")
		}
	}
}

func TestRecoveryTimerResetsAfterPublish(t *testing.T) {
	store := &observedStore{Store: newMemoryStore(), calls: make(chan error, 16)}
	service := testService(t, store)
	service.options.PollInterval = 200 * time.Millisecond
	if err := service.Start(); err != nil {
		t.Fatal(err)
	}
	defer service.Close(context.Background())
	if err := awaitClaim(t, store); !errors.Is(err, ErrNoDelivery) {
		t.Fatal(err)
	}
	time.Sleep(125 * time.Millisecond)
	if err := service.Publish(context.Background(), "event", &event{}); err != nil {
		t.Fatal(err)
	}
	if err := awaitClaim(t, store); !errors.Is(err, ErrNoDelivery) {
		t.Fatal(err)
	}
	select {
	case err := <-store.calls:
		t.Fatalf("recovery timer was not postponed after draining: %v", err)
	case <-time.After(125 * time.Millisecond):
	}
	if err := awaitClaim(t, store); !errors.Is(err, ErrNoDelivery) {
		t.Fatalf("recovery timer did not resume: %v", err)
	}
}

func TestRecoveryPoll(t *testing.T) {
	memory := newMemoryStore()
	memory.destinations["event"] = []papi.WebhookDestination{{URL: "a"}}
	store := &observedStore{Store: memory, calls: make(chan error, 16)}
	service := testService(t, store)
	service.options.PollInterval = 30 * time.Millisecond
	delivered := make(chan struct{}, 1)
	def := service.definitions["event"]
	def.send = func(papi.WebhookDestination, []byte, time.Duration) error { delivered <- struct{}{}; return nil }
	service.definitions["event"] = def
	if err := service.Start(); err != nil {
		t.Fatal(err)
	}
	defer service.Close(context.Background())
	if err := awaitClaim(t, store); !errors.Is(err, ErrNoDelivery) {
		t.Fatal(err)
	}
	// A separate storage writer has no local Publish notification.
	if err := memory.Enqueue(context.Background(), "event", []byte(`{"ids":[]}`)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-delivered:
	case <-time.After(time.Second):
		t.Fatal("periodic recovery did not discover externally queued work")
	}
}
