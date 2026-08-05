package store

import (
	"context"
	"sync"
	"time"

	"github.com/giantbeaver9/st6-practice/customer-service/internal/model"
)

// Memory is an in-memory Store implementation for dev/test (CONTRACT.md §C:
// "STORE=memory is a dev/test backend so the whole slice runs without
// Postgres"). All state lives in maps guarded by a single mutex; there is no
// persistence across process restarts.
type Memory struct {
	mu sync.Mutex

	// customers maps customer ID -> customer record.
	customers map[string]*model.Customer

	// endpoints maps customer ID -> event type -> endpoint row, mirroring the
	// one-hot matrix in migrations.sql (PRIMARY KEY (customer_id, event_type)).
	endpoints map[string]map[string]model.Endpoint
}

// NewMemory constructs an empty in-memory Store.
func NewMemory() *Memory {
	return &Memory{
		customers: make(map[string]*model.Customer),
		endpoints: make(map[string]map[string]model.Endpoint),
	}
}

// UpsertCustomer creates or updates a customer's credentials.
func (m *Memory) UpsertCustomer(ctx context.Context, id, passwordHash string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if c, ok := m.customers[id]; ok {
		c.PasswordHash = passwordHash
		return nil
	}
	m.customers[id] = &model.Customer{
		ID:           id,
		PasswordHash: passwordHash,
		CreatedAt:    time.Now(),
	}
	return nil
}

// GetCustomer returns the customer, or (nil, nil) if not found.
func (m *Memory) GetCustomer(ctx context.Context, id string) (*model.Customer, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	c, ok := m.customers[id]
	if !ok {
		return nil, nil
	}
	cp := *c
	return &cp, nil
}

// UpsertEndpoint creates or replaces one (customer, event_type) row. It sets
// Subscribed/URL/Deliver and clears DisabledReason when Deliver is true.
func (m *Memory) UpsertEndpoint(ctx context.Context, customerID string, e model.Endpoint) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if e.Deliver {
		e.DisabledReason = ""
	}
	e.UpdatedAt = time.Now()

	rows, ok := m.endpoints[customerID]
	if !ok {
		rows = make(map[string]model.Endpoint)
		m.endpoints[customerID] = rows
	}
	rows[e.EventType] = e
	return nil
}

// SetDeliver flips the deliver flag for one (customer, event_type) and sets
// disabledReason (empty string clears it on re-enable).
func (m *Memory) SetDeliver(ctx context.Context, customerID, eventType string, deliver bool, disabledReason string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	rows, ok := m.endpoints[customerID]
	if !ok {
		rows = make(map[string]model.Endpoint)
		m.endpoints[customerID] = rows
	}
	e := rows[eventType]
	e.EventType = eventType
	e.Deliver = deliver
	e.DisabledReason = disabledReason
	e.UpdatedAt = time.Now()
	rows[eventType] = e
	return nil
}

// ListEndpoints returns a customer's endpoint rows (one per configured type).
func (m *Memory) ListEndpoints(ctx context.Context, customerID string) ([]model.Endpoint, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	rows := m.endpoints[customerID]
	out := make([]model.Endpoint, 0, len(rows))
	for _, e := range rows {
		out = append(out, e)
	}
	return out, nil
}

// AllConfig returns every customer's delivery-relevant config, for a full
// cache refresh (D-001).
func (m *Memory) AllConfig(ctx context.Context) ([]model.CustomerConfig, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	out := make([]model.CustomerConfig, 0, len(m.customers))
	for id := range m.customers {
		rows := m.endpoints[id]
		eps := make([]model.Endpoint, 0, len(rows))
		for _, e := range rows {
			eps = append(eps, e)
		}
		out = append(out, model.CustomerConfig{ID: id, Endpoints: eps})
	}
	return out, nil
}

// Close is a no-op for the in-memory backend; there is no resource to
// release.
func (m *Memory) Close() {}
