// Package queue implements the array-of-queues fairness engine primitives for
// the event-handler delivery loop (CONTRACT.md §B.3; DECISIONS D-003, D-004,
// D-011, D-012).
//
// The design is: fan out events by customer ID into one FIFO Queue each; the
// ordered list of customer IDs is the round-robin fairness iterator. Each Queue
// is guarded by its own mutex. A Scheduler round-robins the ordered list and
// uses TryLock so that a queue already held by another worker is skipped, never
// stolen — giving at most one worker per queue (per-customer FIFO ordering plus
// noisy-neighbor fairness).
package queue

import (
	"sync"

	"github.com/giantbeaver9/st6-practice/event-handler/internal/model"
)

// Queue is a per-customer FIFO of *model.Event guarded by a mutex.
//
// Enqueue is independently safe to call from any goroutine: it takes the mutex
// internally. Head, Dequeue and Len assume the caller already holds the queue
// lock (acquired via TryLock, as the Scheduler does before invoking a handler).
type Queue struct {
	mu    sync.Mutex
	items []*model.Event
}

// Enqueue appends ev to the tail of the queue (arrival-order FIFO, D-011). It
// acquires the queue mutex itself, so it is safe to call concurrently with a
// worker that holds the lock via TryLock — the append simply waits for the
// worker to release.
func (q *Queue) Enqueue(ev *model.Event) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.items = append(q.items, ev)
}

// TryLock attempts to acquire the queue's mutex without blocking. It reports
// whether the lock was taken. A false return means another worker holds the
// queue; the caller must skip it (D-004: skip, never steal).
func (q *Queue) TryLock() bool { return q.mu.TryLock() }

// Unlock releases the queue's mutex. The caller must hold it (via TryLock).
func (q *Queue) Unlock() { q.mu.Unlock() }

// Head returns the event at the front of the queue without removing it (peek).
// The bool is false when the queue is empty. The caller must hold the queue
// lock.
func (q *Queue) Head() (*model.Event, bool) {
	if len(q.items) == 0 {
		return nil, false
	}
	return q.items[0], true
}

// Dequeue removes the front event. It is a no-op on an empty queue. The caller
// must hold the queue lock. The removed slot is cleared so the *model.Event can
// be garbage-collected.
func (q *Queue) Dequeue() {
	if len(q.items) == 0 {
		return
	}
	q.items[0] = nil
	q.items = q.items[1:]
}

// Len reports the number of queued events. The caller must hold the queue lock.
func (q *Queue) Len() int { return len(q.items) }

// Router fans events out by customer ID into per-customer queues and maintains
// the ordered customer list that the Scheduler round-robins over.
//
// A new customer creates a queue and appends its ID to the ordered list. An
// empty queue is kept, never deleted (D-003), so the ordered list only grows.
// Router is safe for concurrent Enqueue and scheduling.
type Router struct {
	mu     sync.Mutex
	queues map[string]*Queue
	order  []string
}

// NewRouter returns an empty Router ready for use.
func NewRouter() *Router {
	return &Router{queues: make(map[string]*Queue)}
}

// Enqueue appends ev to customerID's queue, creating the queue and registering
// the customer in the round-robin order on first sight. The per-queue append
// happens outside the Router lock, so a queue held by a worker never blocks
// routing for other customers.
func (r *Router) Enqueue(customerID string, ev *model.Event) {
	r.mu.Lock()
	q, ok := r.queues[customerID]
	if !ok {
		q = &Queue{}
		r.queues[customerID] = q
		r.order = append(r.order, customerID)
	}
	r.mu.Unlock()

	q.Enqueue(ev)
}

// Queue returns the queue for customerID, or nil if the customer is unknown.
func (r *Router) Queue(customerID string) *Queue {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.queues[customerID]
}

// Len reports the number of registered customers (queues), including empty ones.
func (r *Router) Len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.order)
}

// CustomerIDs returns a snapshot copy of the ordered customer list.
func (r *Router) CustomerIDs() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.order))
	copy(out, r.order)
	return out
}

// Scheduler drives round-robin fairness over a Router. It keeps a persistent
// cursor across RunOnce calls so that the starting point rotates and no
// customer is favoured over time. A Scheduler is safe for concurrent RunOnce
// calls (one per worker).
type Scheduler struct {
	r      *Router
	mu     sync.Mutex
	cursor int
}

// NewScheduler returns a Scheduler bound to r.
func NewScheduler(r *Router) *Scheduler {
	return &Scheduler{r: r}
}

// RunOnce performs one round-robin pass over the current customer list. It
// starts at the persistent cursor (which it then advances by one so successive
// passes rotate their starting position), visiting each customer exactly once.
//
// For each customer it attempts a non-blocking TryLock on the queue:
//   - if the lock is already held by another worker, the queue is skipped
//     (never stolen, never blocked on — D-004);
//   - otherwise, if the queue is non-empty, handler is invoked with the locked
//     queue and customer ID, and the queue is unlocked after handler returns.
//
// handler may safely call Head, Dequeue and Len on q because the lock is held
// for the duration of the call. A customer appended after this call snapshots
// the order is served on a subsequent pass.
func (s *Scheduler) RunOnce(handler func(customerID string, q *Queue)) {
	ids := s.r.CustomerIDs()
	n := len(ids)
	if n == 0 {
		return
	}

	s.mu.Lock()
	start := s.cursor
	s.cursor++
	s.mu.Unlock()

	for i := 0; i < n; i++ {
		cid := ids[(start+i)%n]
		q := s.r.Queue(cid)
		if q == nil {
			continue
		}
		if !q.TryLock() {
			continue // held by another worker: skip, never steal
		}
		if q.Len() > 0 {
			handler(cid, q)
		}
		q.Unlock()
	}
}

// EachReady is a convenience wrapper for a single round-robin pass without
// constructing a Scheduler. It does not maintain a persistent cursor across
// calls (it always starts at the front of the order); use a Scheduler when
// long-run fairness across many passes matters. The skip-locked-queue semantics
// are identical to Scheduler.RunOnce.
func (r *Router) EachReady(fn func(customerID string, q *Queue)) {
	for _, cid := range r.CustomerIDs() {
		q := r.Queue(cid)
		if q == nil {
			continue
		}
		if !q.TryLock() {
			continue
		}
		if q.Len() > 0 {
			fn(cid, q)
		}
		q.Unlock()
	}
}
