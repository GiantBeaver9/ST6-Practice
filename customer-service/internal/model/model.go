// Package model holds the config/subscription types for the customer-service:
// customers and their one-hot event→URL endpoint matrix (PRD §5.2, D-013).
package model

import "time"

// EventTypes is the fixed working set for this build (PRD §5.3). It mirrors the
// event-handler's set; the two modules are independent but must agree on it.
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

// Endpoint is one cell of a customer's one-hot matrix: for a single event type,
// a subscription flag, its own URL, and a deliver flag (D-013). Keeping the
// flag separate from the URL lets a customer register a URL without turning
// delivery on.
//
//   - Subscribed: the customer wants this event type at all.
//   - Deliver:    send-enabled. Toggling off pauses without loss (D-006);
//     auto-disable after 5 failures sets Deliver=false + DisabledReason.
//
// An endpoint is an active delivery target iff Subscribed && Deliver && URL != "".
type Endpoint struct {
	EventType      string    `json:"event_type"`
	Subscribed     bool      `json:"subscribed"`
	URL            string    `json:"url"`
	Deliver        bool      `json:"deliver"`
	DisabledReason string    `json:"disabled_reason"`
	UpdatedAt      time.Time `json:"-"`
}

// Active reports whether this endpoint is a live delivery target.
func (e Endpoint) Active() bool {
	return e.Subscribed && e.Deliver && e.URL != ""
}

// Customer is a business that uses our service (PRD §2). Not the end user.
type Customer struct {
	ID           string    `json:"id"`
	PasswordHash string    `json:"-"`
	CreatedAt    time.Time `json:"-"`
}

// CustomerConfig is the delivery-relevant projection of a customer used by the
// config cache and the /api/config snapshot the event-handler consumes.
type CustomerConfig struct {
	ID        string     `json:"id"`
	Endpoints []Endpoint `json:"endpoints"`
}
