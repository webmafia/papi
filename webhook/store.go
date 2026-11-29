package webhook

import (
	"context"
	"errors"
	"time"

	"github.com/webmafia/papi"
)

var (
	ErrNoDelivery = errors.New("no webhook delivery is ready")
	ErrLeaseLost  = errors.New("webhook delivery lease lost")
)

type State string

const (
	Pending  State = "pending"
	Complete State = "complete"
	Failed   State = "failed"
)

// Delivery is one claimed notification. ID is stable across retries; ClaimToken
// changes on every claim. Payload is already encoded JSON and remains unchanged.
type Delivery struct {
	ID          string
	ClaimToken  string
	Name        string
	Destination papi.WebhookDestination
	Payload     []byte
	Attempts    int
}

// DeliveryResult describes how to finish a claim. Pending schedules a retry at
// NextAttempt. Complete and Failed are terminal. LastError is for inspection.
type DeliveryResult struct {
	State       State
	NextAttempt time.Time
	LastError   string
}

// Store owns subscriptions and persistent deliveries. Implementations must be
// concurrency-safe, honor contexts, and commit their transactions before returning.
// Input data is borrowed only for a call; persist or copy it before returning.
type Store interface {
	// Enqueue atomically resolves subscriptions and queues one delivery per
	// destination. The immutable payload can be stored once and referenced by
	// multiple deliveries. An empty subscriber set succeeds without queueing work.
	Enqueue(ctx context.Context, name string, payload []byte) error
	// Claim atomically selects one ready delivery, assigns a new claim token and
	// lease, and increments Attempts before filling out. Return ErrNoDelivery if
	// none is ready. Reuse out.Payload capacity where possible; output records and
	// bytes belong to that output record and must remain valid until that same
	// record is reused for Claim. Other claims must not overwrite its storage.
	Claim(ctx context.Context, leaseDuration time.Duration, out *Delivery) error
	// Finish atomically checks the claim token and unexpired lease, persists the
	// result, and releases the claim. Return ErrLeaseLost for stale ownership.
	// Update only the outcome and schedule, not the payload or attempt counter.
	// Terminal deliveries are excluded from future claims and retained for inspection.
	Finish(ctx context.Context, delivery *Delivery, result *DeliveryResult) error
}
