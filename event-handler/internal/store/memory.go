package store

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/giantbeaver9/st6-practice/event-handler/internal/model"
)

// defaultListLimit is applied by ListEvents when the caller passes limit<=0
// (CONTRACT.md §B.2, GET /api/events default).
const defaultListLimit = 50

// Memory is an in-memory implementation of Store, guarded by a mutex. It is
// the dev/test backend (CONTRACT.md §C) — the whole slice can run against it
// without a live Postgres instance.
type Memory struct {
	mu       sync.Mutex
	events   map[string]*model.Event
	attempts map[string][]*model.Attempt // keyed by event ID, append-order == attempt_no order
}

// NewMemory constructs an empty in-memory Store.
func NewMemory() *Memory {
	return &Memory{
		events:   make(map[string]*model.Event),
		attempts: make(map[string][]*model.Attempt),
	}
}

// InsertEvent inserts ev if ev.ID is not already present (dedupe-on-id,
// D-007). On a duplicate the existing row is left untouched and inserted is
// false. A defensive copy of ev is stored so later caller-side mutation of
// the passed-in pointer cannot corrupt the store.
func (m *Memory) InsertEvent(ctx context.Context, ev *model.Event) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if _, exists := m.events[ev.ID]; exists {
		return false, nil
	}

	cp := *ev
	m.events[ev.ID] = &cp
	return true, nil
}

// GetEvent returns the event, or (nil, nil) if not found.
func (m *Memory) GetEvent(ctx context.Context, id string) (*model.Event, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	ev, ok := m.events[id]
	if !ok {
		return nil, nil
	}
	cp := *ev
	return &cp, nil
}

// UpdateEventStatus sets the delivery state and bumps updated_at.
func (m *Memory) UpdateEventStatus(ctx context.Context, id string, status model.EventStatus) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	ev, ok := m.events[id]
	if !ok {
		return nil
	}
	ev.Status = status
	ev.UpdatedAt = time.Now().UTC()
	return nil
}

// AddAttempt appends a delivery attempt record. AttemptNo is assigned by the
// caller (model.Attempt.AttemptNo); Memory simply records it in arrival
// order, which is also oldest-first (ListAttempts' contract).
func (m *Memory) AddAttempt(ctx context.Context, a *model.Attempt) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	cp := *a
	cp.ID = int64(len(m.attempts[a.EventID]) + 1)
	m.attempts[a.EventID] = append(m.attempts[a.EventID], &cp)
	return nil
}

// ListEvents returns a customer's events newest-first (by CreatedAt, ties
// broken by ID for determinism), with an attempt rollup taken from the
// latest attempt, capped at limit (limit<=0 => defaultListLimit).
func (m *Memory) ListEvents(ctx context.Context, customerID string, limit int) ([]model.EventSummary, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if limit <= 0 {
		limit = defaultListLimit
	}

	var matched []*model.Event
	for _, ev := range m.events {
		if ev.CustomerID == customerID {
			matched = append(matched, ev)
		}
	}

	sort.Slice(matched, func(i, j int) bool {
		if matched[i].CreatedAt.Equal(matched[j].CreatedAt) {
			return matched[i].ID > matched[j].ID
		}
		return matched[i].CreatedAt.After(matched[j].CreatedAt)
	})

	if len(matched) > limit {
		matched = matched[:limit]
	}

	out := make([]model.EventSummary, 0, len(matched))
	for _, ev := range matched {
		summary := model.EventSummary{Event: *ev}
		if atts := m.attempts[ev.ID]; len(atts) > 0 {
			last := atts[len(atts)-1]
			summary.AttemptCount = len(atts)
			summary.LastStatusCode = last.StatusCode
			summary.LastError = last.Error
		}
		out = append(out, summary)
	}
	return out, nil
}

// ListAttempts returns all attempts for an event, oldest-first.
func (m *Memory) ListAttempts(ctx context.Context, eventID string) ([]model.Attempt, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	atts := m.attempts[eventID]
	out := make([]model.Attempt, 0, len(atts))
	for _, a := range atts {
		out = append(out, *a)
	}
	return out, nil
}

// LoadPendingEvents returns all StatusPending events, oldest-first, so the
// router can re-enqueue them on startup (crash-safety, CONTRACT.md §B.2).
func (m *Memory) LoadPendingEvents(ctx context.Context) ([]*model.Event, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	var pending []*model.Event
	for _, ev := range m.events {
		if ev.Status == model.StatusPending {
			cp := *ev
			pending = append(pending, &cp)
		}
	}

	sort.Slice(pending, func(i, j int) bool {
		if pending[i].CreatedAt.Equal(pending[j].CreatedAt) {
			return pending[i].ID < pending[j].ID
		}
		return pending[i].CreatedAt.Before(pending[j].CreatedAt)
	})

	return pending, nil
}

// Close is a no-op for the in-memory backend; it exists to satisfy Store.
func (m *Memory) Close() {}
