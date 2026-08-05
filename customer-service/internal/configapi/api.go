// Package configapi is the HTTP API the event-handler consumes to read the
// customer-service's config snapshot and to disable an endpoint's delivery
// (CONTRACT.md §A.3).
//
// It exposes exactly two routes:
//
//   - GET  /api/config
//   - POST /api/endpoints/{customerID}/{eventType}/disable
package configapi

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/giantbeaver9/st6-practice/customer-service/internal/model"
)

// SnapshotSource is the narrow read side this API depends on: a config
// snapshot plus its version (CONTRACT.md §A.2). *cache.Cache satisfies this
// directly.
type SnapshotSource interface {
	// Snapshot returns the current config snapshot and its version.
	Snapshot() (configs []model.CustomerConfig, version int64)
}

// Refresher is the narrow refresh side this API depends on: reload the
// snapshot from the underlying store after a write. *cache.Cache satisfies
// this directly.
type Refresher interface {
	// Refresh reloads the cache's snapshot from the underlying store.
	Refresh(ctx context.Context) error
}

// DeliverSetter is the narrow write side this API depends on: flip an
// endpoint's deliver flag and record why. store.Store satisfies this
// directly.
type DeliverSetter interface {
	// SetDeliver flips the deliver flag for one (customer, event_type) and
	// sets disabledReason (empty string clears it on re-enable).
	SetDeliver(ctx context.Context, customerID, eventType string, deliver bool, disabledReason string) error
}

// configResponse is the wire shape of GET /api/config (CONTRACT.md §A.3).
type configResponse struct {
	Version   int64                  `json:"version"`
	Customers []model.CustomerConfig `json:"customers"`
}

// disableRequest is the wire shape of the POST disable body.
type disableRequest struct {
	Reason string `json:"reason"`
}

// NewHandler builds the http.Handler for this API: an http.ServeMux wired
// with 1.22-style pattern routing over the given snapshot source, refresher,
// and store. cache is used for both reads (Snapshot) and post-write refresh
// (Refresh); store is used to persist the disable.
func NewHandler(cache interface {
	SnapshotSource
	Refresher
}, store DeliverSetter) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/config", handleGetConfig(cache))
	mux.HandleFunc("POST /api/endpoints/{customerID}/{eventType}/disable", handleDisable(store, cache))
	return mux
}

// handleGetConfig serves the full config snapshot as JSON (CONTRACT.md §A.3).
func handleGetConfig(cache SnapshotSource) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		configs, version := cache.Snapshot()
		if configs == nil {
			configs = []model.CustomerConfig{}
		}
		writeJSON(w, http.StatusOK, configResponse{Version: version, Customers: configs})
	}
}

// handleDisable decodes the request body, validates the event type, persists
// the disable via store.SetDeliver, then refreshes the cache so subsequent
// GET /api/config calls reflect it. It is idempotent: disabling an
// already-disabled (or never-configured) endpoint still succeeds.
func handleDisable(store DeliverSetter, cache Refresher) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		customerID := r.PathValue("customerID")
		eventType := r.PathValue("eventType")

		if !model.ValidEventType(eventType) {
			http.Error(w, "invalid event_type", http.StatusBadRequest)
			return
		}

		var body disableRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "malformed JSON body", http.StatusBadRequest)
			return
		}

		if err := store.SetDeliver(r.Context(), customerID, eventType, false, body.Reason); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		if err := cache.Refresh(r.Context()); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		w.WriteHeader(http.StatusOK)
	}
}

// writeJSON encodes v as JSON to w with the given status code.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
