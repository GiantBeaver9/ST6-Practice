package deliver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/giantbeaver9/st6-practice/event-handler/internal/config"
	"github.com/giantbeaver9/st6-practice/event-handler/internal/model"
	"github.com/giantbeaver9/st6-practice/event-handler/internal/queue"
	"github.com/giantbeaver9/st6-practice/event-handler/internal/store"
)

// fastBackoff is a zero-wait retry schedule so retry tests run instantly.
var fastBackoff = []time.Duration{0, 0, 0, 0, 0}

// recordingDisabler is an observable fake Disabler that also applies the local
// snapshot mark (as the real *config.Client does), so tests can assert both the
// call happened and the snapshot flipped to deliver=false.
type recordingDisabler struct {
	snap  *config.Snapshot
	mu    sync.Mutex
	calls []disableCall
}

type disableCall struct {
	customerID, eventType, reason string
}

func (r *recordingDisabler) Disable(ctx context.Context, customerID, eventType, reason string) error {
	r.mu.Lock()
	r.calls = append(r.calls, disableCall{customerID, eventType, reason})
	r.mu.Unlock()
	if r.snap != nil {
		r.snap.DisableLocal(customerID, eventType, reason)
	}
	return nil
}

func (r *recordingDisabler) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

// snapshotWith builds a snapshot holding a single endpoint row.
func snapshotWith(ep config.EndpointConfig, customerID string) *config.Snapshot {
	snap := config.NewSnapshot()
	snap.Replace(config.ConfigResponse{
		Version: 1,
		Customers: []config.CustomerConfig{
			{ID: customerID, Endpoints: []config.EndpointConfig{ep}},
		},
	})
	return snap
}

func newEvent(id, customerID, eventType string) *model.Event {
	return &model.Event{
		ID:         id,
		CustomerID: customerID,
		EventType:  eventType,
		Payload:    json.RawMessage(`{"hello":"world"}`),
		Status:     model.StatusPending,
	}
}

// runInBackground launches d.Run under a cancellable context and returns a stop
// func that cancels and waits for the workers to drain.
func runInBackground(d *Dispatcher) (context.Context, func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		d.Run(ctx)
		close(done)
	}()
	return ctx, func() {
		cancel()
		<-done
	}
}

// waitFor polls cond until it is true or the deadline elapses.
func waitFor(t *testing.T, timeout time.Duration, cond func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(2 * time.Millisecond)
	}
	return cond()
}

func statusOf(t *testing.T, st store.Store, id string) model.EventStatus {
	t.Helper()
	ev, err := st.GetEvent(context.Background(), id)
	if err != nil || ev == nil {
		return ""
	}
	return ev.Status
}

// --- POSITIVE -------------------------------------------------------------

// Test_Positive_ActiveEndpoint_DeliversRecordsSuccessAndDequeues pins the happy
// path: an active endpoint receives the POST, the event becomes delivered, a
// single success attempt is recorded, and the item is dequeued.
func Test_Positive_ActiveEndpoint_DeliversRecordsSuccessAndDequeues(t *testing.T) {
	var gotEventID, gotIdem, gotType, gotCT, body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotEventID = r.Header.Get("X-Event-Id")
		gotIdem = r.Header.Get("X-Idempotency-Key")
		gotType = r.Header.Get("X-Event-Type")
		gotCT = r.Header.Get("Content-Type")
		b, _ := readAll(r)
		body = b
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	st := store.NewMemory()
	snap := snapshotWith(config.EndpointConfig{
		EventType: "order.created", Subscribed: true, URL: srv.URL, Deliver: true,
	}, "acme")
	dis := &recordingDisabler{snap: snap}
	router := queue.NewRouter()

	ev := newEvent("evt-1", "acme", "order.created")
	_, _ = st.InsertEvent(context.Background(), ev)
	router.Enqueue("acme", ev)

	d := New(router, st, snap, dis, srv.Client(), fastBackoff, 2,
		WithIdleInterval(time.Millisecond))
	_, stop := runInBackground(d)
	defer stop()

	if !waitFor(t, 2*time.Second, func() bool { return statusOf(t, st, "evt-1") == model.StatusDelivered }) {
		t.Fatalf("event never reached delivered, got %q", statusOf(t, st, "evt-1"))
	}

	// Item dequeued.
	q := router.Queue("acme")
	if q.TryLock() {
		if q.Len() != 0 {
			t.Errorf("expected empty queue after delivery, len=%d", q.Len())
		}
		q.Unlock()
	}

	// Exactly one success attempt.
	atts, _ := st.ListAttempts(context.Background(), "evt-1")
	if len(atts) != 1 {
		t.Fatalf("want 1 attempt, got %d", len(atts))
	}
	if !atts[0].Success || atts[0].StatusCode != http.StatusOK || atts[0].AttemptNo != 1 {
		t.Errorf("bad attempt record: %+v", atts[0])
	}
	if atts[0].ResponseSnippet != "ok" {
		t.Errorf("want snippet %q, got %q", "ok", atts[0].ResponseSnippet)
	}

	// Headers + body forwarded.
	if gotEventID != "evt-1" || gotIdem != "evt-1" || gotType != "order.created" || gotCT != "application/json" {
		t.Errorf("headers wrong: id=%q idem=%q type=%q ct=%q", gotEventID, gotIdem, gotType, gotCT)
	}
	if body != `{"hello":"world"}` {
		t.Errorf("payload not forwarded, got %q", body)
	}
	if dis.count() != 0 {
		t.Errorf("disable must not be called on success, got %d", dis.count())
	}
}

// --- NEGATIVE -------------------------------------------------------------

// Test_Negative_FiveFailures_SuspendsDisablesKeepsItemRecordsFiveAttempts pins
// the exhausted-retry path: 5 failed attempts, status suspended, Disable called,
// item KEPT at head (not dequeued), and 5 failure attempts recorded.
func Test_Negative_FiveFailures_SuspendsDisablesKeepsItemRecordsFiveAttempts(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("boom"))
	}))
	defer srv.Close()

	st := store.NewMemory()
	snap := snapshotWith(config.EndpointConfig{
		EventType: "order.created", Subscribed: true, URL: srv.URL, Deliver: true,
	}, "acme")
	dis := &recordingDisabler{snap: snap}
	router := queue.NewRouter()

	ev := newEvent("evt-fail", "acme", "order.created")
	_, _ = st.InsertEvent(context.Background(), ev)
	router.Enqueue("acme", ev)

	d := New(router, st, snap, dis, srv.Client(), fastBackoff, 1,
		WithIdleInterval(time.Millisecond))
	_, stop := runInBackground(d)
	defer stop()

	if !waitFor(t, 2*time.Second, func() bool { return statusOf(t, st, "evt-fail") == model.StatusSuspended }) {
		t.Fatalf("event never suspended, got %q", statusOf(t, st, "evt-fail"))
	}

	// Exactly 5 attempts, all failures with incrementing attempt_no.
	if !waitFor(t, time.Second, func() bool {
		a, _ := st.ListAttempts(context.Background(), "evt-fail")
		return len(a) == maxAttempts
	}) {
		a, _ := st.ListAttempts(context.Background(), "evt-fail")
		t.Fatalf("want %d attempts, got %d", maxAttempts, len(a))
	}
	atts, _ := st.ListAttempts(context.Background(), "evt-fail")
	for i, a := range atts {
		if a.Success {
			t.Errorf("attempt %d unexpectedly success", i)
		}
		if a.AttemptNo != i+1 {
			t.Errorf("attempt_no want %d got %d", i+1, a.AttemptNo)
		}
		if a.StatusCode != http.StatusInternalServerError {
			t.Errorf("want 500 got %d", a.StatusCode)
		}
	}

	// Disable called with a reason.
	if dis.count() != 1 {
		t.Errorf("want Disable called once, got %d", dis.count())
	}

	// Item KEPT at head (not dequeued).
	q := router.Queue("acme")
	if q.TryLock() {
		if q.Len() != 1 {
			t.Errorf("item must be kept after suspend, len=%d", q.Len())
		}
		q.Unlock()
	} else {
		t.Errorf("queue unexpectedly locked")
	}

	// After suspension the local snapshot is deliver=false, so no re-attempts:
	// the hit count must stay at exactly maxAttempts.
	stable := atomic.LoadInt32(&hits)
	time.Sleep(30 * time.Millisecond)
	if atomic.LoadInt32(&hits) != stable || stable != int32(maxAttempts) {
		t.Errorf("endpoint re-hit after suspend: stable=%d now=%d", stable, atomic.LoadInt32(&hits))
	}
}

// --- EDGE -----------------------------------------------------------------

// Test_Edge_NotSubscribed_DequeuedAndFiltered pins the late-filter drop: an
// event whose type is not subscribed is dequeued and marked filtered, with no
// POST attempted.
func Test_Edge_NotSubscribed_DequeuedAndFiltered(t *testing.T) {
	var posted int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&posted, 1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	st := store.NewMemory()
	// Subscribed=false for this event type.
	snap := snapshotWith(config.EndpointConfig{
		EventType: "order.created", Subscribed: false, URL: srv.URL, Deliver: true,
	}, "acme")
	dis := &recordingDisabler{snap: snap}
	router := queue.NewRouter()

	ev := newEvent("evt-filter", "acme", "order.created")
	_, _ = st.InsertEvent(context.Background(), ev)
	router.Enqueue("acme", ev)

	d := New(router, st, snap, dis, srv.Client(), fastBackoff, 1,
		WithIdleInterval(time.Millisecond))
	_, stop := runInBackground(d)
	defer stop()

	if !waitFor(t, 2*time.Second, func() bool { return statusOf(t, st, "evt-filter") == model.StatusFiltered }) {
		t.Fatalf("event never filtered, got %q", statusOf(t, st, "evt-filter"))
	}

	q := router.Queue("acme")
	if q.TryLock() {
		if q.Len() != 0 {
			t.Errorf("filtered item must be dequeued, len=%d", q.Len())
		}
		q.Unlock()
	}
	if atomic.LoadInt32(&posted) != 0 {
		t.Errorf("no POST expected for filtered event, got %d", posted)
	}
}

// Test_Edge_SubscribedButDeliverFalse_KeptNotPosted pins the paused endpoint
// case: subscribed && deliver==false keeps the item at head and never POSTs.
func Test_Edge_SubscribedButDeliverFalse_KeptNotPosted(t *testing.T) {
	var posted int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&posted, 1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	st := store.NewMemory()
	snap := snapshotWith(config.EndpointConfig{
		EventType: "order.created", Subscribed: true, URL: srv.URL, Deliver: false,
	}, "acme")
	dis := &recordingDisabler{snap: snap}
	router := queue.NewRouter()

	ev := newEvent("evt-paused", "acme", "order.created")
	_, _ = st.InsertEvent(context.Background(), ev)
	router.Enqueue("acme", ev)

	d := New(router, st, snap, dis, srv.Client(), fastBackoff, 1,
		WithIdleInterval(time.Millisecond))
	_, stop := runInBackground(d)
	defer stop()

	// Let the workers spin a while; nothing should happen.
	time.Sleep(60 * time.Millisecond)

	if got := statusOf(t, st, "evt-paused"); got != model.StatusPending {
		t.Errorf("paused event status should stay pending, got %q", got)
	}
	if atomic.LoadInt32(&posted) != 0 {
		t.Errorf("paused endpoint must not be POSTed, got %d", posted)
	}
	q := router.Queue("acme")
	if q.TryLock() {
		if q.Len() != 1 {
			t.Errorf("paused item must be kept at head, len=%d", q.Len())
		}
		q.Unlock()
	} else {
		t.Errorf("queue unexpectedly locked (a worker should not be holding a paused queue)")
	}
	atts, _ := st.ListAttempts(context.Background(), "evt-paused")
	if len(atts) != 0 {
		t.Errorf("no attempts expected for paused endpoint, got %d", len(atts))
	}
}

// Test_Edge_Fairness_HungCustomerDoesNotBlockHealthyCustomer pins the isolation
// property (D-012, P-001): one customer whose receiver hangs ties up only its
// own worker; a second, healthy customer is still delivered promptly.
func Test_Edge_Fairness_HungCustomerDoesNotBlockHealthyCustomer(t *testing.T) {
	release := make(chan struct{})
	var hungHit int32
	hung := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hungHit, 1)
		select {
		case <-release:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer hung.Close()
	defer close(release)

	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer healthy.Close()

	st := store.NewMemory()
	snap := config.NewSnapshot()
	snap.Replace(config.ConfigResponse{
		Version: 1,
		Customers: []config.CustomerConfig{
			{ID: "slow", Endpoints: []config.EndpointConfig{
				{EventType: "order.created", Subscribed: true, URL: hung.URL, Deliver: true},
			}},
			{ID: "fast", Endpoints: []config.EndpointConfig{
				{EventType: "order.created", Subscribed: true, URL: healthy.URL, Deliver: true},
			}},
		},
	})
	dis := &recordingDisabler{snap: snap}
	router := queue.NewRouter()

	slowEv := newEvent("evt-slow", "slow", "order.created")
	fastEv := newEvent("evt-fast", "fast", "order.created")
	_, _ = st.InsertEvent(context.Background(), slowEv)
	_, _ = st.InsertEvent(context.Background(), fastEv)
	// Enqueue the hung customer first so a worker grabs and stalls on it.
	router.Enqueue("slow", slowEv)
	router.Enqueue("fast", fastEv)

	// Need >=2 workers so one can stall on "slow" while another serves "fast".
	d := New(router, st, snap, dis, http.DefaultClient, fastBackoff, 3,
		WithIdleInterval(time.Millisecond))
	_, stop := runInBackground(d)
	defer stop()

	// The healthy customer must be delivered promptly even while "slow" hangs.
	if !waitFor(t, 2*time.Second, func() bool { return statusOf(t, st, "evt-fast") == model.StatusDelivered }) {
		t.Fatalf("healthy customer blocked by hung customer; evt-fast status=%q", statusOf(t, st, "evt-fast"))
	}

	// The hung customer is still stuck (not delivered): its worker is parked in
	// the request while holding that queue's lock.
	if got := statusOf(t, st, "evt-slow"); got == model.StatusDelivered {
		t.Errorf("hung customer should not be delivered while its receiver hangs, got %q", got)
	}
	if atomic.LoadInt32(&hungHit) == 0 {
		t.Errorf("expected the hung endpoint to have been hit")
	}
}

// Test_Edge_RedirectNotFollowedTreatedAsFailure pins that a 3xx response is a
// failed delivery (only 2xx is success) and the delivery client does NOT follow
// the redirect to another host: a misconfigured endpoint must back off, not be
// chased elsewhere. Uses the engine's default client (nil) to prove the default
// is safe.
func Test_Edge_RedirectNotFollowedTreatedAsFailure(t *testing.T) {
	var followed int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&followed, 1)
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/elsewhere", http.StatusFound) // 302
	}))
	defer srv.Close()

	st := store.NewMemory()
	snap := snapshotWith(config.EndpointConfig{
		EventType: "order.created", Subscribed: true, URL: srv.URL, Deliver: true,
	}, "acme")
	dis := &recordingDisabler{snap: snap}
	router := queue.NewRouter()

	ev := newEvent("evt-redir", "acme", "order.created")
	_, _ = st.InsertEvent(context.Background(), ev)
	router.Enqueue("acme", ev)

	// nil client -> engine default, which must not follow redirects.
	d := New(router, st, snap, dis, nil, fastBackoff, 1, WithIdleInterval(time.Millisecond))
	_, stop := runInBackground(d)
	defer stop()

	if !waitFor(t, 2*time.Second, func() bool { return statusOf(t, st, "evt-redir") == model.StatusSuspended }) {
		t.Fatalf("3xx endpoint should exhaust retries and suspend, got %q", statusOf(t, st, "evt-redir"))
	}
	if n := atomic.LoadInt32(&followed); n != 0 {
		t.Errorf("redirect was followed to another host %d time(s); must not follow", n)
	}
	atts, _ := st.ListAttempts(context.Background(), "evt-redir")
	if len(atts) != 5 {
		t.Fatalf("want 5 failed attempts, got %d", len(atts))
	}
	for _, a := range atts {
		if a.Success || a.StatusCode != http.StatusFound {
			t.Errorf("want failed 302 attempt, got success=%v code=%d", a.Success, a.StatusCode)
		}
	}
	if dis.count() == 0 {
		t.Errorf("expected auto-disable after exhausting retries on a 3xx endpoint")
	}
}

// readAll reads a request body fully and returns it as a string.
func readAll(r *http.Request) (string, error) {
	if r.Body == nil {
		return "", nil
	}
	var sb strings.Builder
	buf := make([]byte, 512)
	for {
		n, err := r.Body.Read(buf)
		sb.Write(buf[:n])
		if err != nil {
			if err.Error() == "EOF" {
				return sb.String(), nil
			}
			return sb.String(), nil
		}
	}
}
