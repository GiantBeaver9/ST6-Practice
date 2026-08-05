// Package store is the persistence seam for the customer-service config store.
//
// The Store interface is the frozen contract (CONTRACT.md §A.1). Two backends
// implement it: Postgres (production path — its own pgxpool over
// webhook_customers, independent from the event-handler pool) and in-memory
// (dev/test path).
package store

import (
	"context"

	"github.com/giantbeaver9/st6-practice/customer-service/internal/model"
)

// Store persists customers and their endpoint matrix.
type Store interface {
	// UpsertCustomer creates or updates a customer's credentials.
	UpsertCustomer(ctx context.Context, id, passwordHash string) error

	// GetCustomer returns the customer, or (nil, nil) if not found.
	GetCustomer(ctx context.Context, id string) (*model.Customer, error)

	// UpsertEndpoint creates or replaces one (customer, event_type) row. It sets
	// Subscribed/URL/Deliver and clears DisabledReason when Deliver is true.
	UpsertEndpoint(ctx context.Context, customerID string, e model.Endpoint) error

	// SetDeliver flips the deliver flag for one (customer, event_type) and sets
	// disabledReason (empty string clears it on re-enable). Used both by the UI
	// toggle and by the event-handler's auto-disable call.
	SetDeliver(ctx context.Context, customerID, eventType string, deliver bool, disabledReason string) error

	// ListEndpoints returns a customer's endpoint rows (one per configured type).
	ListEndpoints(ctx context.Context, customerID string) ([]model.Endpoint, error)

	// AllConfig returns every customer's delivery-relevant config, for a full
	// cache refresh (D-001).
	AllConfig(ctx context.Context) ([]model.CustomerConfig, error)

	// Close releases resources (connection pool, etc.).
	Close()
}
