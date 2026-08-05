// Package cache is the read-through config cache for the customer-service
// (D-001). It holds an in-memory snapshot of every customer's delivery-relevant
// config ([]model.CustomerConfig) and serves reads from that snapshot, avoiding
// an SQL round-trip on every lookup.
//
// Concurrency model (D-001, CONTRACT §A.2): the snapshot is guarded by a
// sync.RWMutex. Reads take the RLock and are cheap and concurrent. A refresh
// takes the write Lock, reloads the whole snapshot from the underlying
// store.Store, and — on success — swaps it in and bumps a monotonic Version.
// Because the refresh holds the write lock, any read that collides with an
// in-flight refresh PAUSES until the refresh finishes. That brief pause is the
// intended "slight latency spike, by design": we trade a rare small spike for a
// faster steady state on reads.
package cache

import (
	"context"
	"sync"

	"github.com/giantbeaver9/st6-practice/customer-service/internal/model"
)

// Source is the narrow read-side of the persistence layer the cache depends on:
// a full-snapshot load for a refresh (D-001). It is exactly the AllConfig method
// of store.Store, so a store.Store (memory or Postgres backend) satisfies Source
// directly. Depending on this segregated interface — rather than the whole store
// package — keeps the cache decoupled from the rest of the persistence wiring.
type Source interface {
	// AllConfig returns every customer's delivery-relevant config, for a full
	// cache refresh (D-001).
	AllConfig(ctx context.Context) ([]model.CustomerConfig, error)
}

// Cache is a read-through, refresh-on-write cache over a config Source (D-001).
//
// The zero value is not usable; construct with New. All exported methods are
// safe for concurrent use.
type Cache struct {
	store Source

	mu       sync.RWMutex
	snapshot []model.CustomerConfig
	version  int64
}

// New constructs a Cache over s and performs an initial Refresh so the snapshot
// is populated before any read. If the initial Refresh fails, New returns the
// store error and a nil Cache.
func New(ctx context.Context, s Source) (*Cache, error) {
	c := &Cache{store: s}
	if err := c.Refresh(ctx); err != nil {
		return nil, err
	}
	return c, nil
}

// Refresh reloads the whole snapshot from the underlying store under the write
// lock and, on success, swaps it in and increments Version.
//
// It holds the write Lock for the duration of the store call, so concurrent
// reads pause until it returns (the by-design latency spike, D-001). On a store
// error the prior snapshot and Version are left unchanged and the error is
// returned — a failed refresh never discards the last-good config.
func (c *Cache) Refresh(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	cfg, err := c.store.AllConfig(ctx)
	if err != nil {
		return err
	}
	c.snapshot = cfg
	c.version++
	return nil
}

// Snapshot returns a deep-enough copy of the current config plus its Version,
// taken under the RLock. The returned slice is the caller's own: mutating it
// (or its Endpoints) does not affect the cache.
func (c *Cache) Snapshot() (configs []model.CustomerConfig, version int64) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return copyConfigs(c.snapshot), c.version
}

// Version returns the current snapshot version, taken under the RLock. It is
// monotonically increasing: bumped once per successful Refresh.
func (c *Cache) Version() int64 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.version
}

// Lookup returns the endpoint for (customerID, eventType) from the current
// snapshot and whether it was found, taken under the RLock.
func (c *Cache) Lookup(customerID, eventType string) (model.Endpoint, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, cfg := range c.snapshot {
		if cfg.ID != customerID {
			continue
		}
		for _, e := range cfg.Endpoints {
			if e.EventType == eventType {
				return e, true
			}
		}
		return model.Endpoint{}, false
	}
	return model.Endpoint{}, false
}

// copyConfigs returns an independent copy of cfgs, including each customer's
// Endpoints slice, so callers cannot mutate cached state through the return
// value. Endpoint values are copied by assignment (no pointer fields).
func copyConfigs(cfgs []model.CustomerConfig) []model.CustomerConfig {
	if cfgs == nil {
		return nil
	}
	out := make([]model.CustomerConfig, len(cfgs))
	for i, cfg := range cfgs {
		out[i] = model.CustomerConfig{ID: cfg.ID}
		if cfg.Endpoints != nil {
			eps := make([]model.Endpoint, len(cfg.Endpoints))
			copy(eps, cfg.Endpoints)
			out[i].Endpoints = eps
		}
	}
	return out
}
