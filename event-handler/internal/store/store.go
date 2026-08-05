// Package store is the persistence seam for the event-handler's event log.
//
// The Store interface is the frozen contract (CONTRACT.md §B.1). Two backends
// implement it: a Postgres backend (production path — its own pgxpool over the
// webhook_events DB, independent from the customer-service pool) and an
// in-memory backend (dev/test path so the whole slice runs without Postgres).
package store

import (
	"context"

	"github.com/giantbeaver9/st6-practice/event-handler/internal/model"
)

// Store persists the durable event log and delivery attempts.
//
// Durability contract: InsertEvent must make the event durable before the
// caller enqueues it for delivery (PRD D-002) — that ordering is what makes
// "no lost events" possible.
type Store interface {
	// InsertEvent inserts ev if ev.ID (the idempotency key) is not already
	// present. Returns inserted=true when a new row was written, inserted=false
	// when the ID already existed (duplicate publish — caller must NOT enqueue
	// again). The existing row is never mutated on a duplicate.
	InsertEvent(ctx context.Context, ev *model.Event) (inserted bool, err error)

	// GetEvent returns the event, or (nil, nil) if not found.
	GetEvent(ctx context.Context, id string) (*model.Event, error)

	// UpdateEventStatus sets the delivery state and bumps updated_at.
	UpdateEventStatus(ctx context.Context, id string, status model.EventStatus) error

	// AddAttempt appends a delivery attempt record.
	AddAttempt(ctx context.Context, a *model.Attempt) error

	// ListEvents returns a customer's events newest-first, with an attempt
	// rollup, capped at limit (limit<=0 means a sensible default).
	ListEvents(ctx context.Context, customerID string, limit int) ([]model.EventSummary, error)

	// ListAttempts returns all attempts for an event, oldest-first.
	ListAttempts(ctx context.Context, eventID string) ([]model.Attempt, error)

	// LoadPendingEvents returns all events still in flight (StatusPending),
	// oldest-first, so the router can re-enqueue them on startup (crash-safety).
	LoadPendingEvents(ctx context.Context) ([]*model.Event, error)

	// Close releases resources (connection pool, etc.).
	Close()
}
