package store

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/giantbeaver9/st6-practice/event-handler/internal/model"
)

func newTestEvent(id, customerID string, status model.EventStatus, createdAt time.Time) *model.Event {
	return &model.Event{
		ID:         id,
		CustomerID: customerID,
		EventType:  "order.created",
		Payload:    []byte(`{"k":"v"}`),
		Status:     status,
		CreatedAt:  createdAt,
		UpdatedAt:  createdAt,
	}
}

// --- positive ---

func TestInsertEvent_NewIDStoresCopyAndReturnsTrue(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()
	ev := newTestEvent("ev-1", "acme", model.StatusPending, time.Now())

	inserted, err := m.InsertEvent(ctx, ev)
	if err != nil {
		t.Fatalf("InsertEvent returned error: %v", err)
	}
	if !inserted {
		t.Fatalf("InsertEvent returned inserted=false for a new ID")
	}

	// Mutating the original after insert must not affect the stored copy.
	ev.Status = model.StatusDelivered

	got, err := m.GetEvent(ctx, "ev-1")
	if err != nil {
		t.Fatalf("GetEvent returned error: %v", err)
	}
	if got == nil {
		t.Fatalf("GetEvent returned nil for a just-inserted event")
	}
	if got.Status != model.StatusPending {
		t.Fatalf("stored event was not a defensive copy: got status %q, want %q", got.Status, model.StatusPending)
	}
}

func TestGetEvent_ReturnsMatchingEvent(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()
	ev := newTestEvent("ev-1", "acme", model.StatusPending, time.Now())
	if _, err := m.InsertEvent(ctx, ev); err != nil {
		t.Fatalf("InsertEvent returned error: %v", err)
	}

	got, err := m.GetEvent(ctx, "ev-1")
	if err != nil {
		t.Fatalf("GetEvent returned error: %v", err)
	}
	if got == nil || got.ID != "ev-1" || got.CustomerID != "acme" || got.EventType != "order.created" {
		t.Fatalf("GetEvent returned unexpected event: %+v", got)
	}
}

func TestUpdateEventStatus_SetsStatusAndBumpsUpdatedAt(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()
	created := time.Now().Add(-time.Hour)
	ev := newTestEvent("ev-1", "acme", model.StatusPending, created)
	if _, err := m.InsertEvent(ctx, ev); err != nil {
		t.Fatalf("InsertEvent returned error: %v", err)
	}

	if err := m.UpdateEventStatus(ctx, "ev-1", model.StatusDelivered); err != nil {
		t.Fatalf("UpdateEventStatus returned error: %v", err)
	}

	got, err := m.GetEvent(ctx, "ev-1")
	if err != nil {
		t.Fatalf("GetEvent returned error: %v", err)
	}
	if got.Status != model.StatusDelivered {
		t.Fatalf("status not updated: got %q, want %q", got.Status, model.StatusDelivered)
	}
	if !got.UpdatedAt.After(created) {
		t.Fatalf("UpdatedAt was not bumped: got %v, created %v", got.UpdatedAt, created)
	}
}

func TestAddAttempt_AppendsAttempt(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()
	ev := newTestEvent("ev-1", "acme", model.StatusPending, time.Now())
	if _, err := m.InsertEvent(ctx, ev); err != nil {
		t.Fatalf("InsertEvent returned error: %v", err)
	}

	a := &model.Attempt{EventID: "ev-1", AttemptNo: 1, Success: false, StatusCode: 500, Error: "boom", At: time.Now()}
	if err := m.AddAttempt(ctx, a); err != nil {
		t.Fatalf("AddAttempt returned error: %v", err)
	}

	atts, err := m.ListAttempts(ctx, "ev-1")
	if err != nil {
		t.Fatalf("ListAttempts returned error: %v", err)
	}
	if len(atts) != 1 || atts[0].AttemptNo != 1 || atts[0].Error != "boom" {
		t.Fatalf("unexpected attempts: %+v", atts)
	}
}

func TestListAttempts_OldestFirst(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()
	ev := newTestEvent("ev-1", "acme", model.StatusPending, time.Now())
	if _, err := m.InsertEvent(ctx, ev); err != nil {
		t.Fatalf("InsertEvent returned error: %v", err)
	}

	base := time.Now()
	for i := 1; i <= 3; i++ {
		a := &model.Attempt{
			EventID:    "ev-1",
			AttemptNo:  i,
			Success:    false,
			StatusCode: 500,
			At:         base.Add(time.Duration(i) * time.Second),
		}
		if err := m.AddAttempt(ctx, a); err != nil {
			t.Fatalf("AddAttempt returned error: %v", err)
		}
	}

	atts, err := m.ListAttempts(ctx, "ev-1")
	if err != nil {
		t.Fatalf("ListAttempts returned error: %v", err)
	}
	if len(atts) != 3 {
		t.Fatalf("expected 3 attempts, got %d", len(atts))
	}
	for i, a := range atts {
		if a.AttemptNo != i+1 {
			t.Fatalf("attempts not oldest-first: index %d has AttemptNo %d", i, a.AttemptNo)
		}
	}
}

func TestListEvents_NewestFirst(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()
	now := time.Now()
	older := newTestEvent("ev-old", "acme", model.StatusPending, now.Add(-time.Hour))
	newer := newTestEvent("ev-new", "acme", model.StatusPending, now)
	if _, err := m.InsertEvent(ctx, older); err != nil {
		t.Fatalf("InsertEvent(older) returned error: %v", err)
	}
	if _, err := m.InsertEvent(ctx, newer); err != nil {
		t.Fatalf("InsertEvent(newer) returned error: %v", err)
	}

	summaries, err := m.ListEvents(ctx, "acme", 10)
	if err != nil {
		t.Fatalf("ListEvents returned error: %v", err)
	}
	if len(summaries) != 2 {
		t.Fatalf("expected 2 events, got %d", len(summaries))
	}
	if summaries[0].ID != "ev-new" || summaries[1].ID != "ev-old" {
		t.Fatalf("events not newest-first: got order %q, %q", summaries[0].ID, summaries[1].ID)
	}
}

func TestLoadPendingEvents_OldestFirstPendingOnly(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()
	now := time.Now()
	pendingOld := newTestEvent("ev-p-old", "acme", model.StatusPending, now.Add(-time.Hour))
	pendingNew := newTestEvent("ev-p-new", "acme", model.StatusPending, now)
	delivered := newTestEvent("ev-d", "acme", model.StatusDelivered, now.Add(-2*time.Hour))

	for _, ev := range []*model.Event{pendingOld, pendingNew, delivered} {
		if _, err := m.InsertEvent(ctx, ev); err != nil {
			t.Fatalf("InsertEvent(%s) returned error: %v", ev.ID, err)
		}
	}

	pending, err := m.LoadPendingEvents(ctx)
	if err != nil {
		t.Fatalf("LoadPendingEvents returned error: %v", err)
	}
	if len(pending) != 2 {
		t.Fatalf("expected 2 pending events, got %d", len(pending))
	}
	if pending[0].ID != "ev-p-old" || pending[1].ID != "ev-p-new" {
		t.Fatalf("pending events not oldest-first: got order %q, %q", pending[0].ID, pending[1].ID)
	}
	for _, ev := range pending {
		if ev.Status != model.StatusPending {
			t.Fatalf("LoadPendingEvents returned a non-pending event: %+v", ev)
		}
	}
}

// --- negative ---

func TestInsertEvent_DuplicateIDNotInsertedRowUntouched(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()
	original := newTestEvent("ev-1", "acme", model.StatusPending, time.Now())
	if _, err := m.InsertEvent(ctx, original); err != nil {
		t.Fatalf("InsertEvent returned error: %v", err)
	}

	dup := newTestEvent("ev-1", "other-customer", model.StatusDelivered, time.Now())
	inserted, err := m.InsertEvent(ctx, dup)
	if err != nil {
		t.Fatalf("InsertEvent (dup) returned error: %v", err)
	}
	if inserted {
		t.Fatalf("InsertEvent returned inserted=true for a duplicate ID")
	}

	got, err := m.GetEvent(ctx, "ev-1")
	if err != nil {
		t.Fatalf("GetEvent returned error: %v", err)
	}
	if got.CustomerID != "acme" || got.Status != model.StatusPending {
		t.Fatalf("duplicate insert mutated the existing row: %+v", got)
	}
}

func TestGetEvent_MissingReturnsNilNil(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()

	got, err := m.GetEvent(ctx, "does-not-exist")
	if err != nil {
		t.Fatalf("GetEvent returned error for a missing ID: %v", err)
	}
	if got != nil {
		t.Fatalf("GetEvent returned non-nil for a missing ID: %+v", got)
	}
}

// --- edge ---

func TestListEvents_LimitLessEqualZeroDefaultsTo50(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()
	base := time.Now()
	for i := 0; i < 60; i++ {
		ev := newTestEvent(
			fmt.Sprintf("ev-%02d", i),
			"acme",
			model.StatusPending,
			base.Add(time.Duration(i)*time.Second),
		)
		if _, err := m.InsertEvent(ctx, ev); err != nil {
			t.Fatalf("InsertEvent(%d) returned error: %v", i, err)
		}
	}

	for _, limit := range []int{0, -1, -100} {
		summaries, err := m.ListEvents(ctx, "acme", limit)
		if err != nil {
			t.Fatalf("ListEvents(limit=%d) returned error: %v", limit, err)
		}
		if len(summaries) != defaultListLimit {
			t.Fatalf("ListEvents(limit=%d) returned %d events, want default %d", limit, len(summaries), defaultListLimit)
		}
	}
}

func TestListEvents_EmptyCustomerReturnsEmptySlice(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()
	ev := newTestEvent("ev-1", "acme", model.StatusPending, time.Now())
	if _, err := m.InsertEvent(ctx, ev); err != nil {
		t.Fatalf("InsertEvent returned error: %v", err)
	}

	summaries, err := m.ListEvents(ctx, "no-such-customer", 50)
	if err != nil {
		t.Fatalf("ListEvents returned error: %v", err)
	}
	if len(summaries) != 0 {
		t.Fatalf("expected 0 events for an unknown customer, got %d", len(summaries))
	}
}

func TestListEvents_AttemptRollupReflectsLatestAttempt(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()
	ev := newTestEvent("ev-1", "acme", model.StatusPending, time.Now())
	if _, err := m.InsertEvent(ctx, ev); err != nil {
		t.Fatalf("InsertEvent returned error: %v", err)
	}

	attempts := []*model.Attempt{
		{EventID: "ev-1", AttemptNo: 1, Success: false, StatusCode: 500, Error: "first failure", At: time.Now()},
		{EventID: "ev-1", AttemptNo: 2, Success: false, StatusCode: 502, Error: "second failure", At: time.Now()},
		{EventID: "ev-1", AttemptNo: 3, Success: false, StatusCode: 503, Error: "third failure", At: time.Now()},
	}
	for _, a := range attempts {
		if err := m.AddAttempt(ctx, a); err != nil {
			t.Fatalf("AddAttempt returned error: %v", err)
		}
	}

	summaries, err := m.ListEvents(ctx, "acme", 10)
	if err != nil {
		t.Fatalf("ListEvents returned error: %v", err)
	}
	if len(summaries) != 1 {
		t.Fatalf("expected 1 event, got %d", len(summaries))
	}
	s := summaries[0]
	if s.AttemptCount != 3 {
		t.Fatalf("AttemptCount = %d, want 3", s.AttemptCount)
	}
	if s.LastStatusCode != 503 {
		t.Fatalf("LastStatusCode = %d, want 503 (from latest attempt)", s.LastStatusCode)
	}
	if s.LastError != "third failure" {
		t.Fatalf("LastError = %q, want %q (from latest attempt)", s.LastError, "third failure")
	}
}
