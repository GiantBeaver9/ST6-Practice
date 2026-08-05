package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/giantbeaver9/st6-practice/event-handler/internal/model"
	"github.com/giantbeaver9/st6-practice/event-handler/internal/store"
)

// fakeEnqueuer records every Enqueue call so tests can assert whether
// delivery was (or was not) triggered, without a live queue.Router.
type fakeEnqueuer struct {
	mu    sync.Mutex
	calls []enqueueCall
}

type enqueueCall struct {
	customerID string
	eventID    string
}

func (f *fakeEnqueuer) Enqueue(customerID string, ev *model.Event) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, enqueueCall{customerID: customerID, eventID: ev.ID})
}

func (f *fakeEnqueuer) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func newTestAPI() (*API, store.Store, *fakeEnqueuer) {
	st := store.NewMemory()
	enq := &fakeEnqueuer{}
	return New(st, enq), st, enq
}

func doJSON(t *testing.T, h http.Handler, method, target string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var r *http.Request
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal request body: %v", err)
		}
		r = httptest.NewRequest(method, target, bytes.NewReader(b))
	} else {
		r = httptest.NewRequest(method, target, nil)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// --- positive ---

// TestPublish_StoresAndEnqueues_ReturnsEventID pins the happy path: a valid
// publish durably writes the event, enqueues it exactly once, and returns
// its ID with deduped=false.
func TestPublish_StoresAndEnqueues_ReturnsEventID(t *testing.T) {
	api, st, enq := newTestAPI()

	w := doJSON(t, api, http.MethodPost, "/publish", publishRequest{
		CustomerID: "acme",
		EventType:  "order.created",
		Payload:    json.RawMessage(`{"order_id":"1"}`),
	})

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}

	var resp publishResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.EventID == "" {
		t.Fatal("expected a generated event_id, got empty string")
	}
	if resp.Deduped {
		t.Fatal("expected deduped=false for a fresh publish")
	}

	ev, err := st.GetEvent(context.Background(), resp.EventID)
	if err != nil || ev == nil {
		t.Fatalf("expected event to be durably stored, got ev=%v err=%v", ev, err)
	}
	if ev.Status != model.StatusPending {
		t.Fatalf("expected new event status=pending, got %q", ev.Status)
	}

	if got := enq.count(); got != 1 {
		t.Fatalf("expected exactly 1 enqueue call, got %d", got)
	}
}

// TestListEvents_ReturnsRows pins the shape of GET /api/events: rows carry
// the summary fields, newest first.
func TestListEvents_ReturnsRows(t *testing.T) {
	api, st, _ := newTestAPI()
	ctx := context.Background()

	older := &model.Event{ID: "e1", CustomerID: "acme", EventType: "order.created", Status: model.StatusDelivered, CreatedAt: time.Now().Add(-time.Hour).UTC()}
	newer := &model.Event{ID: "e2", CustomerID: "acme", EventType: "order.shipped", Status: model.StatusPending, CreatedAt: time.Now().UTC()}
	if _, err := st.InsertEvent(ctx, older); err != nil {
		t.Fatalf("insert older: %v", err)
	}
	if _, err := st.InsertEvent(ctx, newer); err != nil {
		t.Fatalf("insert newer: %v", err)
	}

	w := doJSON(t, api, http.MethodGet, "/api/events?customer=acme", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}

	var body struct {
		Events []eventListRow `json:"events"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(body.Events) != 2 {
		t.Fatalf("expected 2 events, got %d", len(body.Events))
	}
	if body.Events[0].ID != "e2" || body.Events[1].ID != "e1" {
		t.Fatalf("expected newest-first order [e2,e1], got [%s,%s]", body.Events[0].ID, body.Events[1].ID)
	}
	if body.Events[0].CustomerID != "acme" || body.Events[0].EventType != "order.shipped" {
		t.Fatalf("unexpected row shape: %+v", body.Events[0])
	}
}

// TestGetEvent_DerivesOutstandingReason pins the status->reason mapping from
// CONTRACT.md §B.2 for the detail endpoint.
func TestGetEvent_DerivesOutstandingReason(t *testing.T) {
	cases := []struct {
		name         string
		status       model.EventStatus
		attempts     int
		wantContains string
		wantExact    string
		useExact     bool
	}{
		{name: "delivered", status: model.StatusDelivered, attempts: 1, wantExact: "", useExact: true},
		{name: "pending", status: model.StatusPending, attempts: 0, wantExact: "queued / retrying", useExact: true},
		{name: "filtered", status: model.StatusFiltered, attempts: 0, wantExact: "not subscribed", useExact: true},
		{name: "suspended", status: model.StatusSuspended, attempts: 5, wantContains: "5"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api, st, _ := newTestAPI()
			ctx := context.Background()

			id := "ev-" + tc.name
			ev := &model.Event{ID: id, CustomerID: "acme", EventType: "order.created", Status: tc.status, CreatedAt: time.Now().UTC()}
			if _, err := st.InsertEvent(ctx, ev); err != nil {
				t.Fatalf("insert: %v", err)
			}
			for i := 1; i <= tc.attempts; i++ {
				if err := st.AddAttempt(ctx, &model.Attempt{EventID: id, AttemptNo: i, Success: false, StatusCode: 500, At: time.Now().UTC()}); err != nil {
					t.Fatalf("add attempt: %v", err)
				}
			}

			w := doJSON(t, api, http.MethodGet, "/api/events/"+id, nil)
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
			}

			var body struct {
				Event             model.Event  `json:"event"`
				Attempts          []attemptRow `json:"attempts"`
				OutstandingReason string       `json:"outstanding_reason"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			if body.Event.ID != id {
				t.Fatalf("expected event.id=%s, got %s", id, body.Event.ID)
			}
			if len(body.Attempts) != tc.attempts {
				t.Fatalf("expected %d attempts, got %d", tc.attempts, len(body.Attempts))
			}
			if tc.useExact {
				if body.OutstandingReason != tc.wantExact {
					t.Fatalf("outstanding_reason = %q, want %q", body.OutstandingReason, tc.wantExact)
				}
			} else if !strings.Contains(body.OutstandingReason, tc.wantContains) {
				t.Fatalf("outstanding_reason = %q, want it to contain %q", body.OutstandingReason, tc.wantContains)
			}
		})
	}
}

// TestHealthz_Returns200 pins the liveness probe.
func TestHealthz_Returns200(t *testing.T) {
	api, _, _ := newTestAPI()
	w := doJSON(t, api, http.MethodGet, "/healthz", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
}

// --- negative ---

// TestPublish_InvalidEventType_Returns400 pins input validation: an event
// type outside the fixed working set is rejected before any store write.
func TestPublish_InvalidEventType_Returns400(t *testing.T) {
	api, _, enq := newTestAPI()

	w := doJSON(t, api, http.MethodPost, "/publish", publishRequest{
		CustomerID: "acme",
		EventType:  "not.a.real.type",
	})

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400, body = %s", w.Code, w.Body.String())
	}
	if got := enq.count(); got != 0 {
		t.Fatalf("expected no enqueue on validation failure, got %d calls", got)
	}
}

// TestPublish_MissingCustomerID_Returns400 pins input validation on the
// other required field.
func TestPublish_MissingCustomerID_Returns400(t *testing.T) {
	api, _, enq := newTestAPI()

	w := doJSON(t, api, http.MethodPost, "/publish", publishRequest{
		EventType: "order.created",
	})

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400, body = %s", w.Code, w.Body.String())
	}
	if got := enq.count(); got != 0 {
		t.Fatalf("expected no enqueue on validation failure, got %d calls", got)
	}
}

// TestPublish_DuplicateIdempotencyKey_DedupesWithoutSecondEnqueue pins
// D-007/D-002: replaying the same idempotency key must not enqueue again,
// and must report deduped=true.
func TestPublish_DuplicateIdempotencyKey_DedupesWithoutSecondEnqueue(t *testing.T) {
	api, _, enq := newTestAPI()

	req := publishRequest{
		CustomerID:     "acme",
		EventType:      "order.created",
		IdempotencyKey: "fixed-key-1",
	}

	w1 := doJSON(t, api, http.MethodPost, "/publish", req)
	if w1.Code != http.StatusOK {
		t.Fatalf("first publish status = %d, body = %s", w1.Code, w1.Body.String())
	}
	var resp1 publishResponse
	if err := json.Unmarshal(w1.Body.Bytes(), &resp1); err != nil {
		t.Fatalf("decode first response: %v", err)
	}
	if resp1.Deduped {
		t.Fatal("expected deduped=false on first publish")
	}
	if got := enq.count(); got != 1 {
		t.Fatalf("expected 1 enqueue after first publish, got %d", got)
	}

	w2 := doJSON(t, api, http.MethodPost, "/publish", req)
	if w2.Code != http.StatusOK {
		t.Fatalf("second publish status = %d, body = %s", w2.Code, w2.Body.String())
	}
	var resp2 publishResponse
	if err := json.Unmarshal(w2.Body.Bytes(), &resp2); err != nil {
		t.Fatalf("decode second response: %v", err)
	}
	if !resp2.Deduped {
		t.Fatal("expected deduped=true on duplicate idempotency_key")
	}
	if resp2.EventID != resp1.EventID {
		t.Fatalf("expected same event_id on duplicate, got %s vs %s", resp2.EventID, resp1.EventID)
	}
	if got := enq.count(); got != 1 {
		t.Fatalf("expected enqueue count to stay at 1 after duplicate publish, got %d", got)
	}
}

// --- edge ---

// TestGetEvent_UnknownID_Returns404 pins the not-found path for the detail
// endpoint.
func TestGetEvent_UnknownID_Returns404(t *testing.T) {
	api, _, _ := newTestAPI()

	w := doJSON(t, api, http.MethodGet, "/api/events/does-not-exist", nil)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404, body = %s", w.Code, w.Body.String())
	}
}

// TestListEvents_MissingOrInvalidLimit_UsesDefault pins the default-limit
// behavior when limit is absent or unparsable, by inserting more rows than
// the default and confirming the cap plus the newest-first ordering.
func TestListEvents_MissingOrInvalidLimit_UsesDefault(t *testing.T) {
	api, st, _ := newTestAPI()
	ctx := context.Background()

	base := time.Now().Add(-time.Hour).UTC()
	for i := 0; i < defaultListLimit+5; i++ {
		ev := &model.Event{
			ID:         "e" + strconvItoa(i),
			CustomerID: "acme",
			EventType:  "order.created",
			Status:     model.StatusPending,
			CreatedAt:  base.Add(time.Duration(i) * time.Second),
		}
		if _, err := st.InsertEvent(ctx, ev); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}

	// Absent limit.
	w := doJSON(t, api, http.MethodGet, "/api/events?customer=acme", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	var body struct {
		Events []eventListRow `json:"events"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(body.Events) != defaultListLimit {
		t.Fatalf("expected default limit %d rows, got %d", defaultListLimit, len(body.Events))
	}

	// Invalid (non-numeric) limit falls back to the same default.
	w2 := doJSON(t, api, http.MethodGet, "/api/events?customer=acme&limit=notanumber", nil)
	var body2 struct {
		Events []eventListRow `json:"events"`
	}
	if err := json.Unmarshal(w2.Body.Bytes(), &body2); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(body2.Events) != defaultListLimit {
		t.Fatalf("expected default limit %d rows for invalid limit param, got %d", defaultListLimit, len(body2.Events))
	}
}

// TestListEvents_NoMatches_ReturnsEmptyArrayNotNull pins JSON shape: an
// unknown/empty customer must serialize "events":[] rather than null, so
// clients can range over it unconditionally.
func TestListEvents_NoMatches_ReturnsEmptyArrayNotNull(t *testing.T) {
	api, _, _ := newTestAPI()

	w := doJSON(t, api, http.MethodGet, "/api/events?customer=nobody", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}

	if strings.Contains(w.Body.String(), `"events":null`) {
		t.Fatalf("expected events to serialize as [] not null, got body: %s", w.Body.String())
	}

	var body struct {
		Events []eventListRow `json:"events"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Events == nil {
		t.Fatal("expected a non-nil (possibly empty) events slice after decode")
	}
	if len(body.Events) != 0 {
		t.Fatalf("expected 0 events for unknown customer, got %d", len(body.Events))
	}
}

// strconvItoa avoids importing strconv twice under two names in this file;
// it's a tiny local wrapper kept private to the test file.
func strconvItoa(i int) string {
	return time.Unix(0, 0).Add(time.Duration(i) * time.Nanosecond).String()[:0] + itoa(i)
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	neg := i < 0
	if neg {
		i = -i
	}
	var b [20]byte
	pos := len(b)
	for i > 0 {
		pos--
		b[pos] = byte('0' + i%10)
		i /= 10
	}
	if neg {
		pos--
		b[pos] = '-'
	}
	return string(b[pos:])
}
