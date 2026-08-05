// Package config holds the event-handler's local view of customer
// subscription/delivery config: the wire shapes returned by customer-service
// (CONTRACT.md §A.3) and an in-memory last-good snapshot used for late
// (delivery-time) filtering (D-009).
package config

import "sync"

// EndpointConfig is one customer's per-event-type routing row, mirroring
// customer-service's one-hot endpoint matrix (D-013, CONTRACT.md §A.1/§A.3).
type EndpointConfig struct {
	EventType      string `json:"event_type"`
	Subscribed     bool   `json:"subscribed"`
	URL            string `json:"url"`
	Deliver        bool   `json:"deliver"`
	DisabledReason string `json:"disabled_reason"`
}

// CustomerConfig is one customer's full set of endpoint rows.
type CustomerConfig struct {
	ID        string           `json:"id"`
	Endpoints []EndpointConfig `json:"endpoints"`
}

// ConfigResponse is the full-snapshot wire shape returned by
// GET /api/config (CONTRACT.md §A.3).
type ConfigResponse struct {
	Version   int64            `json:"version"`
	Customers []CustomerConfig `json:"customers"`
}

// Snapshot is the event-handler's local, last-good copy of customer config,
// guarded by a RWMutex (mirrors customer-service's own read-through cache,
// D-001). It is consulted at delivery time for late filtering (D-009) and is
// never cleared on a failed refresh (CONTRACT.md §B.3 "Config refresh").
type Snapshot struct {
	mu        sync.RWMutex
	version   int64
	customers map[string]map[string]EndpointConfig // customerID -> eventType -> endpoint
}

// NewSnapshot returns an empty, ready-to-use Snapshot (version 0, no
// customers). Lookups against an empty snapshot report found=false.
func NewSnapshot() *Snapshot {
	return &Snapshot{
		customers: make(map[string]map[string]EndpointConfig),
	}
}

// Version returns the currently held config version.
func (s *Snapshot) Version() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.version
}

// Lookup returns the routing info for (customerID, eventType): the target
// url, whether the customer is subscribed, whether delivery is currently
// enabled, and whether an endpoint row was found at all. found=false when
// the customer or event type is unknown to the snapshot.
func (s *Snapshot) Lookup(customerID, eventType string) (url string, subscribed bool, deliver bool, found bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	endpoints, ok := s.customers[customerID]
	if !ok {
		return "", false, false, false
	}
	ep, ok := endpoints[eventType]
	if !ok {
		return "", false, false, false
	}
	return ep.URL, ep.Subscribed, ep.Deliver, true
}

// Replace atomically swaps the held config for cfg, bumping the version to
// cfg.Version. Callers only invoke this after a successful fetch, so a
// failed refresh never reaches here and the prior snapshot survives
// (last-good, CONTRACT.md §B.3).
func (s *Snapshot) Replace(cfg ConfigResponse) {
	customers := make(map[string]map[string]EndpointConfig, len(cfg.Customers))
	for _, c := range cfg.Customers {
		endpoints := make(map[string]EndpointConfig, len(c.Endpoints))
		for _, ep := range c.Endpoints {
			endpoints[ep.EventType] = ep
		}
		customers[c.ID] = endpoints
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.version = cfg.Version
	s.customers = customers
}

// DisableLocal marks (customerID, eventType) as deliver=false with the given
// reason immediately, in place, without waiting for the next poll. Used both
// by Client.Disable (so the local mark lands even if the remote call fails)
// and by the delivery engine's own auto-disable path (CONTRACT.md §B.3).
// A no-op if the customer/event type isn't present in the snapshot.
func (s *Snapshot) DisableLocal(customerID, eventType, reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	endpoints, ok := s.customers[customerID]
	if !ok {
		return
	}
	ep, ok := endpoints[eventType]
	if !ok {
		return
	}
	ep.Deliver = false
	ep.DisabledReason = reason
	endpoints[eventType] = ep
}
