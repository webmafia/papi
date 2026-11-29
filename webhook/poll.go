package webhook

import (
	"container/heap"
	"context"
	"errors"
	"time"
)

type deliveryWork struct {
	delivery Delivery
	result   DeliveryResult
	err      error
}

// poll is the sole caller of Store.Claim. Only idle worker slots can receive
// claims, so leased deliveries never accumulate in a queue behind busy workers.
func (service *Service) poll(jobs chan<- *deliveryWork, completed <-chan *deliveryWork) {
	defer service.wg.Done()
	defer close(jobs)
	slots := make([]deliveryWork, service.options.Workers)
	free := make([]*deliveryWork, 0, len(slots))
	for i := range slots {
		free = append(free, &slots[i])
	}
	recovery := time.NewTimer(service.options.PollInterval)
	recovery.Stop()
	defer recovery.Stop()
	retryTimer := time.NewTimer(time.Hour)
	retryTimer.Stop()
	defer retryTimer.Stop()
	var retries retryTimes
	var retry <-chan time.Time
	armRetry := func() {
		retryTimer.Stop()
		retry = nil
		if len(retries) > 0 {
			retryTimer.Reset(max(0, time.Until(retries[0])))
			retry = retryTimer.C
		}
	}
	draining := true // Discover persisted work immediately on startup.
	for {
		if service.stop.Err() != nil {
			return
		}
		// Consume pre-start/overlapping publishes before the next claim so an
		// already-drained notification does not cause an extra empty poll.
		select {
		case <-service.wake:
			draining = true
		default:
		}
		if draining {
			recovery.Stop()
		}
		if draining && len(free) > 0 {
			work := free[len(free)-1]
			free = free[:len(free)-1]
			work.delivery = Delivery{Payload: work.delivery.Payload[:0]}
			work.result, work.err = DeliveryResult{}, nil
			ctx, cancel := context.WithTimeout(service.stop, service.options.Timeout)
			err := service.options.Store.Claim(ctx, service.leaseDuration, &work.delivery)
			cancel()
			if err != nil {
				free = append(free, work)
				draining = false
				recovery.Reset(service.options.PollInterval)
				if !errors.Is(err, ErrNoDelivery) && service.stop.Err() == nil {
					service.report(err)
				}
			} else {
				select {
				case jobs <- work:
				case <-service.stop.Done():
					// Release a claim acquired concurrently with shutdown.
					service.process(&work.delivery, &work.result)
					return
				}
				continue
			}
		}
		select {
		case <-service.stop.Done():
			return
		case <-service.wake:
			draining = true
		case <-recovery.C:
			draining = true
		case <-retry:
			now := time.Now()
			for len(retries) > 0 && !retries[0].After(now) {
				heap.Pop(&retries)
			}
			armRetry()
			draining = true
		case work := <-completed:
			if work.err == nil && work.result.State == Pending && !work.result.NextAttempt.IsZero() {
				heap.Push(&retries, work.result.NextAttempt)
				armRetry()
			}
			free = append(free, work)
		}
	}
}

// Deadlines are only wakeups; durable retry state stays in Store. Multiple
// deadlines must be retained so an earlier retry cannot hide a later one.
type retryTimes []time.Time

func (times retryTimes) Len() int           { return len(times) }
func (times retryTimes) Less(i, j int) bool { return times[i].Before(times[j]) }
func (times retryTimes) Swap(i, j int)      { times[i], times[j] = times[j], times[i] }
func (times *retryTimes) Push(value any)    { *times = append(*times, value.(time.Time)) }
func (times *retryTimes) Pop() any {
	last := len(*times) - 1
	value := (*times)[last]
	*times = (*times)[:last]
	return value
}
