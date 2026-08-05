// Package model holds the core data types for the event-handler: the durable
// event log (system of record for what we were asked to deliver) and the
// per-attempt delivery records that make delivery observable (PRD §5, §7).
package model

import (
	"encoding/json"
	"time"
)

// EventTypes is the fixed working set for this build (PRD §5.3).
var EventTypes = []string{
	"order.created",
	"order.fulfilled",
	"order.shipped",
	"order.delivered",
	"payment.failed",
}

// ValidEventType reports whether t is one of the working event types.
func ValidEventType(t string) bool {
	for _, e := range EventTypes {
		if e == t {
			return true
		}
	}
	return false
}

// EventStatus is the delivery state of an event (the "current state" a customer
// drills into). See CONTRACT.md §B.1.
type EventStatus string

const (
	// StatusPending: durably stored, queued, and/or mid-retry — not yet delivered.
	StatusPending EventStatus = "pending"
	// StatusDelivered: a receiver returned 2xx (P-004: inferred from the positive return).
	StatusDelivered EventStatus = "delivered"
	// StatusSuspended: 5 failed attempts; endpoint auto-disabled, item kept (no loss).
	StatusSuspended EventStatus = "suspended"
	// StatusFiltered: the customer is not subscribed to this type; dropped late (D-009).
	StatusFiltered EventStatus = "filtered"
)

// Event is one durable, idempotent unit of work. ID is the idempotency key and
// the primary key (D-007): each event maps 1:1 to its row, so we never send it
// twice from our side.
type Event struct {
	ID         string          `json:"id"`
	CustomerID string          `json:"customer_id"`
	EventType  string          `json:"event_type"`
	Payload    json.RawMessage `json:"payload"`
	Status     EventStatus     `json:"status"`
	CreatedAt  time.Time       `json:"created_at"`
	UpdatedAt  time.Time       `json:"updated_at"`
}

// Attempt is a single delivery attempt against a receiver, retained for full
// traceability and trend analysis (D-005). AttemptNo counts from 1.
type Attempt struct {
	ID              int64     `json:"id"`
	EventID         string    `json:"event_id"`
	AttemptNo       int       `json:"attempt_no"`
	Success         bool      `json:"success"`
	StatusCode      int       `json:"status_code"`
	ResponseSnippet string    `json:"response_snippet"`
	Error           string    `json:"error"`
	At              time.Time `json:"at"`
}

// EventSummary is a list-view row: the event plus a rollup of its attempts, so
// the history list can render without a per-row attempts query.
type EventSummary struct {
	Event
	AttemptCount   int `json:"attempt_count"`
	LastStatusCode int `json:"last_status_code"`
	LastError      string `json:"last_error"`
}
