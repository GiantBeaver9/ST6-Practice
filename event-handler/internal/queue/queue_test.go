package queue

import (
	"math/rand"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/giantbeaver9/st6-practice/event-handler/internal/model"
)

// ev builds a minimal event carrying id in both ID and CustomerID-agnostic form;
// tests key off ID to assert ordering.
func ev(id string) *model.Event {
	return &model.Event{ID: id, EventType: "order.created", Status: model.StatusPending}
}

// --- positive -------------------------------------------------------------

// TestQueue_Enqueue_PreservesFIFOOrder pins arrival-order FIFO (D-011): events
// come off Head/Dequeue in exactly the order they were enqueued.
func TestQueue_Enqueue_PreservesFIFOOrder(t *testing.T) {
	q := &Queue{}
	want := []string{"e1", "e2", "e3", "e4", "e5"}
	for _, id := range want {
		q.Enqueue(ev(id))
	}

	if !q.TryLock() {
		t.Fatal("TryLock on a fresh queue must succeed")
	}
	defer q.Unlock()

	var got []string
	for {
		h, ok := q.Head()
		if !ok {
			break
		}
		got = append(got, h.ID)
		q.Dequeue()
	}
	if len(got) != len(want) {
		t.Fatalf("dequeued %d events, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("FIFO order broken at %d: got %v want %v", i, got, want)
		}
	}
	if q.Len() != 0 {
		t.Fatalf("queue should be empty, Len=%d", q.Len())
	}
}

// TestRouter_Enqueue_CreatesQueueAndAppendsOrder pins that a new customer both
// creates a queue and appends to the round-robin order, and a repeat customer
// does not re-append.
func TestRouter_Enqueue_CreatesQueueAndAppendsOrder(t *testing.T) {
	r := NewRouter()
	r.Enqueue("acme", ev("e1"))
	r.Enqueue("globex", ev("e2"))
	r.Enqueue("acme", ev("e3")) // repeat: no new order entry

	if r.Len() != 2 {
		t.Fatalf("Len=%d, want 2 customers", r.Len())
	}
	if ids := r.CustomerIDs(); ids[0] != "acme" || ids[1] != "globex" {
		t.Fatalf("order=%v, want [acme globex]", ids)
	}
	if r.Queue("acme").Len() != 2 {
		t.Fatalf("acme queue Len=%d, want 2", r.Queue("acme").Len())
	}
	if r.Queue("nope") != nil {
		t.Fatal("unknown customer must return nil queue")
	}
}

// TestScheduler_RunOnce_VisitsEveryCustomer pins that one round-robin pass
// reaches every customer with a ready queue.
func TestScheduler_RunOnce_VisitsEveryCustomer(t *testing.T) {
	r := NewRouter()
	want := []string{"a", "b", "c", "d"}
	for _, c := range want {
		r.Enqueue(c, ev(c+"-1"))
	}
	s := NewScheduler(r)

	visited := map[string]bool{}
	s.RunOnce(func(cid string, q *Queue) {
		visited[cid] = true
	})

	if len(visited) != len(want) {
		t.Fatalf("visited %v, want all of %v", visited, want)
	}
	for _, c := range want {
		if !visited[c] {
			t.Fatalf("customer %q was not visited in a single round-robin pass", c)
		}
	}
}

// TestScheduler_NewCustomerAppendedMidRun_GetsServed pins that a customer added
// to the router while scheduling is underway is served on a subsequent pass.
func TestScheduler_NewCustomerAppendedMidRun_GetsServed(t *testing.T) {
	r := NewRouter()
	r.Enqueue("a", ev("a-1"))
	s := NewScheduler(r)

	served := map[string]bool{}
	added := false

	for i := 0; i < 10 && !served["b"]; i++ {
		s.RunOnce(func(cid string, q *Queue) {
			served[cid] = true
			q.Dequeue()
			if !added { // append a brand-new customer mid-run
				added = true
				r.Enqueue("b", ev("b-1"))
			}
		})
	}

	if !served["b"] {
		t.Fatal("customer appended mid-run was never served")
	}
}

// --- negative -------------------------------------------------------------

// TestQueue_TryLock_OnHeldQueue_ReturnsFalse pins the non-blocking contract: a
// second TryLock on an already-held queue returns false rather than blocking.
func TestQueue_TryLock_OnHeldQueue_ReturnsFalse(t *testing.T) {
	q := &Queue{}
	if !q.TryLock() {
		t.Fatal("first TryLock must succeed")
	}
	if q.TryLock() {
		q.Unlock()
		q.Unlock()
		t.Fatal("second TryLock on a held queue must return false")
	}
	q.Unlock()
	if !q.TryLock() {
		t.Fatal("TryLock must succeed after Unlock")
	}
	q.Unlock()
}

// TestScheduler_SkipsExternallyLockedQueue_NoDeadlock pins D-004: a queue held
// by someone else is skipped, never stolen and never blocked on. The pass must
// complete promptly (no deadlock) and must still serve the unlocked customers.
func TestScheduler_SkipsExternallyLockedQueue_NoDeadlock(t *testing.T) {
	r := NewRouter()
	r.Enqueue("locked", ev("l-1"))
	r.Enqueue("free", ev("f-1"))
	s := NewScheduler(r)

	// Externally hold "locked" for the duration of the pass.
	if !r.Queue("locked").TryLock() {
		t.Fatal("could not pre-lock the target queue")
	}
	defer r.Queue("locked").Unlock()

	visited := map[string]bool{}
	done := make(chan struct{})
	go func() {
		s.RunOnce(func(cid string, q *Queue) {
			visited[cid] = true
		})
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("scheduler blocked on an externally locked queue (deadlock)")
	}

	if visited["locked"] {
		t.Fatal("externally locked queue must be skipped, not served")
	}
	if !visited["free"] {
		t.Fatal("unlocked queue must still be served in the same pass")
	}
}

// --- edge -----------------------------------------------------------------

// TestScheduler_EmptyQueueSkippedButRetained pins D-003: an empty queue is not
// handed to the handler, yet it is retained in the router order (never deleted).
func TestScheduler_EmptyQueueSkippedButRetained(t *testing.T) {
	r := NewRouter()
	r.Enqueue("solo", ev("s-1"))
	s := NewScheduler(r)

	// Drain "solo" to empty.
	s.RunOnce(func(cid string, q *Queue) { q.Dequeue() })
	if r.Queue("solo").Len() != 0 {
		t.Fatalf("expected empty queue, Len=%d", r.Queue("solo").Len())
	}

	// A pass over the now-empty queue must not invoke the handler...
	invoked := false
	s.RunOnce(func(cid string, q *Queue) { invoked = true })
	if invoked {
		t.Fatal("handler invoked for an empty queue")
	}
	// ...but the customer must still be registered (queue kept, not deleted).
	if r.Len() != 1 || r.CustomerIDs()[0] != "solo" {
		t.Fatalf("empty queue was not retained: Len=%d ids=%v", r.Len(), r.CustomerIDs())
	}
}

// TestScheduler_SingleCustomer pins the degenerate ring: one customer is served
// FIFO across repeated passes.
func TestScheduler_SingleCustomer(t *testing.T) {
	r := NewRouter()
	for i := 1; i <= 3; i++ {
		r.Enqueue("only", ev("e"+strconv.Itoa(i)))
	}
	s := NewScheduler(r)

	var got []string
	for i := 0; i < 3; i++ {
		s.RunOnce(func(cid string, q *Queue) {
			h, _ := q.Head()
			got = append(got, h.ID)
			q.Dequeue()
		})
	}
	want := []string{"e1", "e2", "e3"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("single-customer FIFO broken: got %v want %v", got, want)
		}
	}
}

// TestRouter_ConcurrentEnqueueWhileScheduling_RaceClean pins concurrency safety:
// many producers enqueue across customers while several workers schedule and
// drain, all under -race. Every produced event is delivered exactly once.
func TestRouter_ConcurrentEnqueueWhileScheduling_RaceClean(t *testing.T) {
	r := NewRouter()
	s := NewScheduler(r)

	const producers = 8
	const perProducer = 200
	const customers = 5

	var produced, delivered int64
	seen := sync.Map{} // event ID -> struct{}, to assert exactly-once
	var dupes int64

	handler := func(cid string, q *Queue) {
		for q.Len() > 0 {
			h, _ := q.Head()
			if _, loaded := seen.LoadOrStore(h.ID, struct{}{}); loaded {
				atomic.AddInt64(&dupes, 1)
			}
			q.Dequeue()
			atomic.AddInt64(&delivered, 1)
		}
	}

	var stop atomic.Bool
	var workers sync.WaitGroup
	for w := 0; w < 4; w++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for !stop.Load() {
				s.RunOnce(handler)
			}
		}()
	}

	var prod sync.WaitGroup
	for p := 0; p < producers; p++ {
		prod.Add(1)
		go func(pid int) {
			defer prod.Done()
			rng := rand.New(rand.NewSource(int64(pid)))
			for i := 0; i < perProducer; i++ {
				cid := "c" + strconv.Itoa(rng.Intn(customers))
				id := "p" + strconv.Itoa(pid) + "-" + strconv.Itoa(i)
				r.Enqueue(cid, ev(id))
				atomic.AddInt64(&produced, 1)
			}
		}(p)
	}
	prod.Wait()

	// Drain: keep scheduling until every produced event is delivered.
	deadline := time.After(10 * time.Second)
	for atomic.LoadInt64(&delivered) < atomic.LoadInt64(&produced) {
		select {
		case <-deadline:
			stop.Store(true)
			workers.Wait()
			t.Fatalf("drain stalled: delivered=%d produced=%d",
				atomic.LoadInt64(&delivered), atomic.LoadInt64(&produced))
		default:
			s.RunOnce(handler)
		}
	}
	stop.Store(true)
	workers.Wait()

	if got, want := atomic.LoadInt64(&produced), int64(producers*perProducer); got != want {
		t.Fatalf("produced=%d, want %d", got, want)
	}
	if atomic.LoadInt64(&delivered) != atomic.LoadInt64(&produced) {
		t.Fatalf("delivered=%d != produced=%d", delivered, produced)
	}
	if d := atomic.LoadInt64(&dupes); d != 0 {
		t.Fatalf("exactly-once violated: %d duplicate deliveries", d)
	}

	// All customers remain registered (empty queues retained).
	ids := r.CustomerIDs()
	sort.Strings(ids)
	if len(ids) != customers {
		t.Fatalf("registered customers=%v, want %d", ids, customers)
	}
}
