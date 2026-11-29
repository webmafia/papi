package webhook

import (
	"context"
	"errors"
	"iter"
	"time"

	"github.com/webmafia/papi"
)

var (
	ErrNoJob     = errors.New("no webhook job is ready")
	ErrLeaseLost = errors.New("webhook job lease lost")
)

type State string

const (
	Pending  State = "pending"
	Complete State = "complete"
	Failed   State = "failed"
)

// Delivery records one subscriber's progress. Destination contains credentials.
type Delivery struct {
	Destination papi.WebhookDestination
	Attempts    int
	NextAttempt time.Time
	State       State
	LastError   string
}

// Job is the persistent event and destination snapshot. Queue methods borrow
// input records only for the call; storage must persist or copy their contents.
type Job struct {
	ID             string
	Name           string
	Payload        []byte
	Resolved       bool
	Deliveries     []Delivery
	LookupAttempts int
	NextAttempt    time.Time
	State          State
	LastError      string
}

// Lease identifies a claim. Token must change on every claim, including after expiry.
type Lease struct {
	JobID string
	Token string
}

// Queue is implemented by the application's persistent storage. All methods must
// honor context cancellation and be safe for concurrent workers and processes.
// Save, Renew and Release must atomically reject expired or superseded leases with
// ErrLeaseLost. Terminal jobs are retained for inspection and never claimed again.
type Queue interface {
	Enqueue(context.Context, *Job) error
	// Claim atomically leases a pending job whose NextAttempt has arrived and
	// whose previous lease is absent or expired. Return ErrNoJob if none is ready.
	// Fill the caller's records, reusing their Payload and Deliveries capacity where possible.
	Claim(context.Context, time.Duration, *Job, *Lease) error
	// Save checkpoints a job without releasing or extending its lease.
	Save(context.Context, Lease, *Job) error
	// SaveDelivery updates only one destination's progress, not the event payload
	// or entire destination snapshot. It must enforce the same lease ownership checks.
	SaveDelivery(context.Context, Lease, int, *Delivery) error
	// Renew extends a still-owned lease by the provided duration.
	Renew(context.Context, Lease, time.Duration) error
	// Release atomically saves the final progress and releases the claim.
	Release(context.Context, Lease, *Job) error
}

// Destinations looks up the subscribers to an event. An empty successful result
// means no subscribers; lookup failures must be yielded as errors instead.
// A destination pointer may be reused after yield returns. Its strings must remain immutable.
type Destinations interface {
	List(context.Context, string) iter.Seq2[*papi.WebhookDestination, error]
}
