package webhook

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/webmafia/papi"
	"github.com/webmafia/papi/registry"
)

// A test-only adapter; production storage and subscription lookup belong to callers.
type storedDelivery struct {
	delivery Delivery
	result   DeliveryResult
	expires  time.Time
}

type memoryStore struct {
	mu           sync.Mutex
	entries      map[string]*storedDelivery
	destinations map[string][]papi.WebhookDestination
	serial       int
	enqueueErr   error
	finishErr    error
}

func newMemoryStore() *memoryStore {
	return &memoryStore{entries: make(map[string]*storedDelivery), destinations: make(map[string][]papi.WebhookDestination)}
}

func (store *memoryStore) Enqueue(ctx context.Context, name string, payload []byte) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if store.enqueueErr != nil {
		return store.enqueueErr
	}
	// Copy once, as a database adapter could store one shared event payload.
	body := append([]byte(nil), payload...)
	for _, destination := range store.destinations[name] {
		store.serial++
		id := fmt.Sprint(store.serial)
		store.entries[id] = &storedDelivery{
			delivery: Delivery{ID: id, Name: name, Destination: destination, Payload: body},
			result:   DeliveryResult{State: Pending},
		}
	}
	return nil
}

func (store *memoryStore) Claim(ctx context.Context, duration time.Duration, out *Delivery) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, entry := range store.entries {
		if entry.result.State != Pending || time.Now().Before(entry.result.NextAttempt) || time.Now().Before(entry.expires) {
			continue
		}
		store.serial++
		entry.delivery.ClaimToken = fmt.Sprint(store.serial)
		entry.delivery.Attempts++
		entry.expires = time.Now().Add(duration)
		payload := out.Payload[:0]
		*out = entry.delivery
		out.Payload = append(payload, entry.delivery.Payload...)
		return nil
	}
	return ErrNoDelivery
}

func (store *memoryStore) Finish(ctx context.Context, delivery *Delivery, result *DeliveryResult) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	entry := store.entries[delivery.ID]
	if entry == nil || entry.delivery.ClaimToken != delivery.ClaimToken || !time.Now().Before(entry.expires) {
		return ErrLeaseLost
	}
	if store.finishErr != nil {
		return store.finishErr
	}
	entry.result = *result
	entry.delivery.ClaimToken = ""
	entry.expires = time.Time{}
	return nil
}

func (store *memoryStore) snapshot() map[string]storedDelivery {
	store.mu.Lock()
	defer store.mu.Unlock()
	entries := make(map[string]storedDelivery, len(store.entries))
	for id, entry := range store.entries {
		copy := *entry
		copy.delivery.Payload = append([]byte(nil), entry.delivery.Payload...)
		entries[id] = copy
	}
	return entries
}

func (store *memoryStore) ready() {
	store.mu.Lock()
	defer store.mu.Unlock()
	for _, entry := range store.entries {
		entry.result.NextAttempt = time.Time{}
		entry.expires = time.Time{}
	}
}

type event struct {
	IDs []string `json:"ids"`
}

func testService(t *testing.T, store Store) *Service {
	t.Helper()
	api, err := papi.NewAPI(registry.NewRegistry())
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(api, ServiceOptions{Store: store, PollInterval: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if err := NewWebhook(service, event{}, papi.WebhookOptions{Name: "event"}); err != nil {
		t.Fatal(err)
	}
	return service
}

func processNext(t *testing.T, service *Service) Delivery {
	t.Helper()
	var delivery Delivery
	if err := service.options.Store.Claim(context.Background(), service.leaseDuration, &delivery); err != nil {
		t.Fatal(err)
	}
	var result DeliveryResult
	if err := service.process(&delivery, &result); err != nil {
		t.Fatal(err)
	}
	return delivery
}

func TestServiceRetriesAndRestart(t *testing.T) {
	store := newMemoryStore()
	store.destinations["event"] = []papi.WebhookDestination{{URL: "a"}, {URL: "b"}, {URL: "c"}}
	service := testService(t, store)
	payload := event{IDs: []string{"original"}}
	if err := service.Publish(context.Background(), "event", &payload); err != nil {
		t.Fatal(err)
	}
	payload.IDs[0] = "changed"
	// Subscribers are selected atomically during enqueue, not when a worker runs.
	store.destinations["event"] = []papi.WebhookDestination{{URL: "new"}}
	calls := make(map[string]int)
	send := func(destination papi.WebhookDestination, body []byte, timeout time.Duration) error {
		calls[destination.URL]++
		if string(body) != `{"ids":["original"]}` || timeout != service.options.Timeout {
			t.Errorf("incorrect persistent payload: %s", body)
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
	def := service.definitions["event"]
	def.send = send
	service.definitions["event"] = def
	for i := 0; i < 3; i++ {
		processNext(t, service)
	}
	retryID := ""
	for id, entry := range store.snapshot() {
		switch entry.delivery.Destination.URL {
		case "a":
			if entry.result.State != Complete {
				t.Fatal("successful destination not completed")
			}
		case "b":
			retryID = id
			if entry.result.State != Pending || time.Until(entry.result.NextAttempt) < 59*time.Minute {
				t.Fatal("Retry-After not honored")
			}
		case "c":
			if entry.result.State != Failed {
				t.Fatal("permanent failure was retried")
			}
		}
	}
	var delivery Delivery
	if err := store.Claim(context.Background(), time.Minute, &delivery); !errors.Is(err, ErrNoDelivery) {
		t.Fatal("retry claimed early")
	}
	restarted := testService(t, store)
	def = restarted.definitions["event"]
	def.send = send
	restarted.definitions["event"] = def
	store.ready()
	retried := processNext(t, restarted)
	if retried.ID != retryID || retried.Attempts != 2 {
		t.Fatal("retry identity or attempt count changed")
	}
	if store.snapshot()[retryID].result.State != Complete {
		t.Fatal("retry did not complete")
	}
	if calls["a"] != 1 || calls["b"] != 2 || calls["c"] != 1 || calls["new"] != 0 {
		t.Fatalf("unexpected fan-out or retries: %v", calls)
	}
}

func TestServicePublishFailures(t *testing.T) {
	store := newMemoryStore()
	service := testService(t, store)
	if err := service.Publish(context.Background(), "unknown", &event{}); err == nil {
		t.Fatal("unknown event accepted")
	}
	if err := service.Publish(context.Background(), "event", "wrong type"); err == nil {
		t.Fatal("wrong payload type accepted")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := service.Publish(ctx, "event", &event{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("enqueue context ignored: %v", err)
	}
	store.enqueueErr = errors.New("storage unavailable")
	if err := service.Publish(context.Background(), "event", &event{}); !errors.Is(err, store.enqueueErr) {
		t.Fatalf("enqueue error ignored: %v", err)
	}
	store.enqueueErr = nil
	if err := service.Publish(context.Background(), "event", &event{}); err != nil {
		t.Fatal(err)
	}
	if len(store.snapshot()) != 0 {
		t.Fatal("empty subscription set queued deliveries")
	}
}

func TestServiceAttemptsAndStaleClaims(t *testing.T) {
	store := newMemoryStore()
	store.destinations["event"] = []papi.WebhookDestination{{URL: "a"}}
	service := testService(t, store)
	if err := service.Publish(context.Background(), "event", &event{}); err != nil {
		t.Fatal(err)
	}
	var first, second Delivery
	if err := store.Claim(context.Background(), service.leaseDuration, &first); err != nil {
		t.Fatal(err)
	}
	store.ready() // Simulate expiry after the first worker crashes.
	if err := store.Claim(context.Background(), service.leaseDuration, &second); err != nil {
		t.Fatal(err)
	}
	if first.ID != second.ID || first.ClaimToken == second.ClaimToken || second.Attempts != 2 {
		t.Fatal("claim identity or persistent attempts incorrect")
	}
	if err := store.Finish(context.Background(), &first, &DeliveryResult{State: Complete}); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("stale completion accepted: %v", err)
	}
	def := service.definitions["event"]
	def.send = func(papi.WebhookDestination, []byte, time.Duration) error { return nil }
	service.definitions["event"] = def
	var result DeliveryResult
	if err := service.process(&second, &result); err != nil {
		t.Fatal(err)
	}
	if store.snapshot()[second.ID].result.State != Complete {
		t.Fatal("current claim did not complete")
	}
}

func TestServiceAttemptLimit(t *testing.T) {
	store := newMemoryStore()
	store.destinations["event"] = []papi.WebhookDestination{{URL: "a"}}
	service := testService(t, store)
	service.options.MaxAttempts = 1
	calls := 0
	def := service.definitions["event"]
	def.send = func(papi.WebhookDestination, []byte, time.Duration) error {
		calls++
		return errors.New("network error")
	}
	service.definitions["event"] = def
	if err := service.Publish(context.Background(), "event", &event{}); err != nil {
		t.Fatal(err)
	}
	processNext(t, service)
	// A crash after the final claim must not reset the persistent attempt limit.
	if err := service.Publish(context.Background(), "event", &event{}); err != nil {
		t.Fatal(err)
	}
	var crashed Delivery
	if err := store.Claim(context.Background(), service.leaseDuration, &crashed); err != nil {
		t.Fatal(err)
	}
	store.ready()
	delivery := processNext(t, service)
	if delivery.Attempts != 2 || calls != 1 {
		t.Fatal("attempt limit not enforced after crash")
	}
	for _, entry := range store.snapshot() {
		if entry.result.State != Failed {
			t.Fatal("exhausted delivery not retained as failed")
		}
	}
}

func TestServiceFinishFailure(t *testing.T) {
	store := newMemoryStore()
	store.destinations["event"] = []papi.WebhookDestination{{URL: "a"}}
	service := testService(t, store)
	def := service.definitions["event"]
	def.send = func(papi.WebhookDestination, []byte, time.Duration) error { return nil }
	service.definitions["event"] = def
	if err := service.Publish(context.Background(), "event", &event{}); err != nil {
		t.Fatal(err)
	}
	var delivery Delivery
	if err := store.Claim(context.Background(), service.leaseDuration, &delivery); err != nil {
		t.Fatal(err)
	}
	store.finishErr = errors.New("storage unavailable")
	var result DeliveryResult
	if err := service.process(&delivery, &result); !errors.Is(err, store.finishErr) {
		t.Fatalf("Finish error ignored: %v", err)
	}
	if store.snapshot()[delivery.ID].result.State != Pending {
		t.Fatal("failed completion lost pending work")
	}
	store.finishErr = nil
	store.ready()
	processNext(t, service)
	if store.snapshot()[delivery.ID].result.State != Complete {
		t.Fatal("failed completion could not be recovered")
	}
}

func TestServiceShutdown(t *testing.T) {
	store := newMemoryStore()
	store.destinations["event"] = []papi.WebhookDestination{{URL: "a"}, {URL: "b"}}
	service := testService(t, store)
	started, finish := make(chan struct{}), make(chan struct{})
	def := service.definitions["event"]
	def.send = func(papi.WebhookDestination, []byte, time.Duration) error { close(started); <-finish; return nil }
	service.definitions["event"] = def
	if err := service.Publish(context.Background(), "event", &event{}); err != nil {
		t.Fatal(err)
	}
	if err := service.Start(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("worker did not start")
	}
	if err := NewWebhook(service, event{}, papi.WebhookOptions{Name: "late"}); err == nil {
		t.Fatal("definition registered after Start")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if err := service.Close(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Close ignored deadline: %v", err)
	}
	if err := service.Publish(context.Background(), "event", &event{}); err == nil {
		t.Fatal("closed service accepted work")
	}
	close(finish)
	if err := service.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	complete, pending := 0, 0
	for _, entry := range store.snapshot() {
		switch entry.result.State {
		case Complete:
			complete++
		case Pending:
			pending++
			if entry.delivery.Attempts != 0 {
				t.Fatal("worker claimed additional work during shutdown")
			}
		}
	}
	if complete != 1 || pending != 1 {
		t.Fatal("shutdown lost delivery progress")
	}
}

func TestServiceReleasesClaimDuringShutdown(t *testing.T) {
	store := newMemoryStore()
	store.destinations["event"] = []papi.WebhookDestination{{URL: "a"}}
	service := testService(t, store)
	if err := service.Publish(context.Background(), "event", &event{}); err != nil {
		t.Fatal(err)
	}
	var delivery Delivery
	if err := store.Claim(context.Background(), service.leaseDuration, &delivery); err != nil {
		t.Fatal(err)
	}
	service.cancel()
	var result DeliveryResult
	if err := service.process(&delivery, &result); err != nil {
		t.Fatal(err)
	}
	entry := store.snapshot()[delivery.ID]
	if entry.result.State != Pending || !entry.expires.IsZero() {
		t.Fatal("claim acquired during shutdown was not released")
	}
}

func TestServiceReusesClaimStorage(t *testing.T) {
	store := newMemoryStore()
	store.destinations["event"] = []papi.WebhookDestination{{URL: "a"}, {URL: "b"}}
	service := testService(t, store)
	def := service.definitions["event"]
	def.send = func(papi.WebhookDestination, []byte, time.Duration) error { return nil }
	service.definitions["event"] = def
	if err := service.Publish(context.Background(), "event", &event{IDs: []string{"event"}}); err != nil {
		t.Fatal(err)
	}
	payload := make([]byte, 128)
	delivery := Delivery{Payload: payload[:0]}
	var result DeliveryResult
	for i := 0; i < 2; i++ {
		if err := store.Claim(context.Background(), service.leaseDuration, &delivery); err != nil {
			t.Fatal(err)
		}
		if &delivery.Payload[0] != &payload[0] {
			t.Fatal("claim discarded reusable payload buffer")
		}
		if err := service.process(&delivery, &result); err != nil {
			t.Fatal(err)
		}
	}
}

func TestServiceSharedWorkers(t *testing.T) {
	store := newMemoryStore()
	for i := 0; i < 32; i++ {
		store.destinations["event"] = append(store.destinations["event"], papi.WebhookDestination{URL: fmt.Sprint(i)})
	}
	service := testService(t, store)
	service.options.Workers = 4
	var mu sync.Mutex
	calls := make(map[string]int)
	done := make(chan struct{})
	def := service.definitions["event"]
	def.send = func(destination papi.WebhookDestination, _ []byte, _ time.Duration) error {
		mu.Lock()
		defer mu.Unlock()
		calls[destination.URL]++
		if len(calls) == 32 {
			close(done)
		}
		return nil
	}
	service.definitions["event"] = def
	if err := service.Publish(context.Background(), "event", &event{}); err != nil {
		t.Fatal(err)
	}
	if err := service.Start(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("workers did not drain deliveries")
	}
	if err := service.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, entry := range store.snapshot() {
		if entry.result.State != Complete || entry.delivery.Attempts != 1 || calls[entry.delivery.Destination.URL] != 1 {
			t.Fatal("concurrent workers duplicated or lost a delivery")
		}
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
}

type discardStore struct{ Store }

func (discardStore) Enqueue(context.Context, string, []byte) error { return nil }

func BenchmarkPublishPointer(b *testing.B) {
	type payload struct {
		ID      string     `json:"id"`
		Padding [8192]byte `json:"-"`
	}
	api, err := papi.NewAPI(registry.NewRegistry())
	if err != nil {
		b.Fatal(err)
	}
	service, err := NewService(api, ServiceOptions{Store: discardStore{}})
	if err != nil {
		b.Fatal(err)
	}
	if err := NewWebhook(service, payload{}, papi.WebhookOptions{Name: "benchmark"}); err != nil {
		b.Fatal(err)
	}
	value := payload{ID: "event"}
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := service.Publish(ctx, "benchmark", &value); err != nil {
			b.Fatal(err)
		}
	}
}
