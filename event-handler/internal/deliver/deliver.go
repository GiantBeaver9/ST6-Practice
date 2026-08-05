// Package deliver implements the event-handler's delivery engine: the pool of
// workers that drive the round-robin Scheduler over the array-of-queues, filter
// each head event against the local config snapshot (late filtering, D-009),
// and POST active events to their receiver with bounded-backoff retries
// (CONTRACT.md §B.3; DECISIONS D-004, D-005, D-009, D-012, P-001).
//
// Concurrency model (D-004, D-012): each worker repeatedly performs one
// round-robin pass via queue.Scheduler.RunOnce. The Scheduler TryLocks each
// queue, so at most one worker ever touches a given queue — a locked queue is
// skipped, never stolen. A worker processes exactly ONE head item per locked,
// non-empty queue and then moves on (no draining a single queue). When a full
// pass makes no forward progress the worker idles briefly instead of
// busy-spinning. This is what keeps a single hung receiver from starving the
// other customers' deliveries (P-001 scope correction / fairness).
package deliver

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/giantbeaver9/st6-practice/event-handler/internal/config"
	"github.com/giantbeaver9/st6-practice/event-handler/internal/model"
	"github.com/giantbeaver9/st6-practice/event-handler/internal/queue"
	"github.com/giantbeaver9/st6-practice/event-handler/internal/store"
)

const (
	// maxAttempts is the total number of delivery attempts before an endpoint
	// is auto-suspended (D-005: max 5 attempts, keep the item, no loss).
	maxAttempts = 5

	// snippetMax bounds how much of the receiver's response body we retain per
	// attempt for traceability (~first 512 bytes, CONTRACT.md §B.3).
	snippetMax = 512

	// defaultWorkers matches EH_WORKERS's default (CONTRACT.md §B.4).
	defaultWorkers = 5

	// defaultIdleInterval is how long a worker parks after a pass that made no
	// forward progress, to avoid a busy-spin while queues are empty or paused.
	defaultIdleInterval = 20 * time.Millisecond
)

// defaultBackoff is the production retry schedule (D-005 / EH_BACKOFF default):
// the sleeps inserted between the 5 attempts. Tests inject a fast schedule.
var defaultBackoff = []time.Duration{
	3 * time.Second,
	10 * time.Second,
	30 * time.Second,
	1 * time.Minute,
	2 * time.Minute,
}

// Disabler is the auto-disable seam invoked after the final failed attempt. The
// production implementation is *config.Client (its Disable POSTs the remote
// customer-service disable endpoint and marks the local snapshot deliver=false).
// It is an interface so tests can substitute a fast, observable fake.
type Disabler interface {
	Disable(ctx context.Context, customerID, eventType, reason string) error
}

// sleepFunc parks for d honouring ctx. It reports true if the full duration
// elapsed and false if ctx was cancelled first. A non-positive d returns
// immediately (true unless ctx is already done).
type sleepFunc func(ctx context.Context, d time.Duration) bool

// Dispatcher owns the worker pool that delivers events. Construct it with New.
type Dispatcher struct {
	sched    *queue.Scheduler
	store    store.Store
	snap     *config.Snapshot
	disabler Disabler
	httpc    *http.Client
	backoff  []time.Duration
	workers  int

	// injectable seams (kept fast/deterministic in tests)
	sleep sleepFunc
	idle  time.Duration
	now   func() time.Time
}

// Option customises a Dispatcher at construction (chiefly for tests).
type Option func(*Dispatcher)

// WithSleep overrides the backoff sleep function so tests need not wait real
// durations.
func WithSleep(fn sleepFunc) Option { return func(d *Dispatcher) { d.sleep = fn } }

// WithIdleInterval overrides how long a worker parks after an idle pass.
func WithIdleInterval(interval time.Duration) Option {
	return func(d *Dispatcher) { d.idle = interval }
}

// WithClock overrides the wall clock used to timestamp attempts.
func WithClock(now func() time.Time) Option { return func(d *Dispatcher) { d.now = now } }

// New builds a Dispatcher driving router with the given store, config snapshot
// (for late filtering + local auto-disable), disabler (remote auto-disable),
// HTTP client, backoff schedule and worker count. Nil/zero arguments fall back
// to sensible defaults: default backoff schedule, a default *http.Client,
// defaultWorkers workers. router, st, snap and disabler are required.
func New(
	router *queue.Router,
	st store.Store,
	snap *config.Snapshot,
	disabler Disabler,
	httpc *http.Client,
	backoff []time.Duration,
	workers int,
	opts ...Option,
) *Dispatcher {
	if httpc == nil {
		// Never follow redirects: a 3xx is a failed delivery (only 2xx is
		// success), so return it as-is rather than chasing it elsewhere.
		httpc = &http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	if backoff == nil {
		backoff = defaultBackoff
	}
	if workers <= 0 {
		workers = defaultWorkers
	}
	d := &Dispatcher{
		sched:    queue.NewScheduler(router),
		store:    st,
		snap:     snap,
		disabler: disabler,
		httpc:    httpc,
		backoff:  backoff,
		workers:  workers,
		sleep:    realSleep,
		idle:     defaultIdleInterval,
		now:      func() time.Time { return time.Now().UTC() },
	}
	for _, o := range opts {
		o(d)
	}
	return d
}

// Run starts the worker pool and blocks until ctx is cancelled and every worker
// has drained (clean shutdown). Launch it in its own goroutine if the caller
// needs to keep working alongside it.
func (d *Dispatcher) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for i := 0; i < d.workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d.worker(ctx)
		}()
	}
	wg.Wait()
}

// worker performs round-robin passes until ctx is cancelled, parking briefly
// after any pass that made no forward progress.
func (d *Dispatcher) worker(ctx context.Context) {
	for {
		if ctx.Err() != nil {
			return
		}
		worked := false
		d.sched.RunOnce(func(cid string, q *queue.Queue) {
			if d.processHead(ctx, cid, q) {
				worked = true
			}
		})
		if ctx.Err() != nil {
			return
		}
		if !worked {
			if !d.sleep(ctx, d.idle) {
				return // ctx cancelled while idling
			}
		}
	}
}

// processHead handles exactly one head item of a locked, non-empty queue q and
// reports whether it made forward progress (a dequeue or a delivery-attempt
// cycle). "No progress" cases — a paused endpoint, or one with no URL set — keep
// the item at the head and return false so the pass can idle rather than
// busy-spin. The caller (Scheduler) holds and later releases the queue lock.
func (d *Dispatcher) processHead(ctx context.Context, cid string, q *queue.Queue) bool {
	ev, ok := q.Head()
	if !ok {
		return false
	}

	url, subscribed, deliver, found := d.snap.Lookup(cid, ev.EventType)

	// Not known to config, or explicitly not subscribed: filter late (D-009).
	if !found || !subscribed {
		q.Dequeue()
		_ = d.store.UpdateEventStatus(ctx, ev.ID, model.StatusFiltered)
		return true
	}

	// Subscribed but paused/auto-disabled: keep at head, no loss (D-006).
	if !deliver {
		return false
	}

	// Registered but URL not yet set: keep at head until the customer sets it.
	if url == "" {
		return false
	}

	// Active target: attempt delivery with bounded backoff.
	return d.deliver(ctx, cid, ev, q, url)
}

// deliver POSTs ev to url, retrying with bounded backoff up to maxAttempts. On a
// 2xx it records a success attempt, marks the event delivered and dequeues. On
// exhausting all attempts it marks the event suspended, auto-disables the
// endpoint (locally + remotely) and KEEPS the item at the head (no loss, D-005).
// It always returns true: a full attempt cycle is forward progress for the pass.
func (d *Dispatcher) deliver(ctx context.Context, cid string, ev *model.Event, q *queue.Queue, url string) bool {
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		code, snippet, err := d.post(ctx, ev, url)

		if err == nil && code >= 200 && code < 300 {
			_ = d.store.AddAttempt(ctx, &model.Attempt{
				EventID:         ev.ID,
				AttemptNo:       attempt,
				Success:         true,
				StatusCode:      code,
				ResponseSnippet: snippet,
				At:              d.now(),
			})
			_ = d.store.UpdateEventStatus(ctx, ev.ID, model.StatusDelivered)
			q.Dequeue()
			return true
		}

		errStr := ""
		if err != nil {
			errStr = err.Error()
		}
		_ = d.store.AddAttempt(ctx, &model.Attempt{
			EventID:         ev.ID,
			AttemptNo:       attempt,
			Success:         false,
			StatusCode:      code,
			ResponseSnippet: snippet,
			Error:           errStr,
			At:              d.now(),
		})

		// Sleep the backoff window between attempts (P-001: worker holds the
		// queue lock across this window — accepted). No sleep after the last
		// attempt. Bail early and keep the item if ctx is cancelled mid-sleep.
		if attempt < maxAttempts {
			if !d.sleep(ctx, d.backoffFor(attempt)) {
				return true
			}
		}
	}

	// All attempts exhausted: suspend + auto-disable, keep the item at head.
	reason := fmt.Sprintf("auto-disabled after %d failed delivery attempts", maxAttempts)
	_ = d.store.UpdateEventStatus(ctx, ev.ID, model.StatusSuspended)
	// Mark deliver=false locally immediately so the next pass sees it paused and
	// does not re-attempt (CONTRACT.md §B.3).
	d.snap.DisableLocal(cid, ev.EventType, reason)
	// Propagate to customer-service (this also re-applies the local mark).
	_ = d.disabler.Disable(ctx, cid, ev.EventType, reason)
	return true
}

// backoffFor returns the sleep to insert after the given 1-based attempt. If the
// schedule is shorter than the attempt index the last entry is reused; an empty
// schedule yields zero (no wait).
func (d *Dispatcher) backoffFor(attempt int) time.Duration {
	if len(d.backoff) == 0 {
		return 0
	}
	i := attempt - 1
	if i >= len(d.backoff) {
		i = len(d.backoff) - 1
	}
	return d.backoff[i]
}

// post issues the delivery POST with the contract headers and returns the
// status code and a bounded response snippet. A transport error returns
// (0, "", err); a completed request returns (code, snippet, nil) regardless of
// the status class — the caller decides success from the code.
func (d *Dispatcher) post(ctx context.Context, ev *model.Event, url string) (int, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(ev.Payload))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("X-Event-Id", ev.ID)
	req.Header.Set("X-Idempotency-Key", ev.ID)
	req.Header.Set("X-Event-Type", ev.EventType)
	req.Header.Set("Content-Type", "application/json")

	resp, err := d.httpc.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, snippetMax))
	return resp.StatusCode, string(body), nil
}

// realSleep is the production sleepFunc: it waits d honouring ctx cancellation.
func realSleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
