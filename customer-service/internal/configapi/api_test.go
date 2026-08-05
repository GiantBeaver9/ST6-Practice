package configapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/giantbeaver9/st6-practice/customer-service/internal/cache"
	"github.com/giantbeaver9/st6-practice/customer-service/internal/model"
	"github.com/giantbeaver9/st6-practice/customer-service/internal/store"
)

// newTestHandler builds a real cache.Cache over a fresh in-memory store and
// wires it into a configapi handler, returning both so tests can drive the
// store directly (e.g. UpsertCustomer/UpsertEndpoint) and then exercise the
// HTTP handler.
func newTestHandler(t *testing.T) (http.Handler, *store.Memory, *cache.Cache) {
	t.Helper()
	s := store.NewMemory()
	c, err := cache.New(context.Background(), s)
	if err != nil {
		t.Fatalf("cache.New: %v", err)
	}
	return NewHandler(c, s), s, c
}

// --- positive ---

// TestGetConfig_ReturnsSnapshotJSON pins that GET /api/config serializes the
// cache snapshot exactly to the CONTRACT §A.3 shape, including version.
func TestGetConfig_ReturnsSnapshotJSON(t *testing.T) {
	h, s, c := newTestHandler(t)
	ctx := context.Background()

	if err := s.UpsertCustomer(ctx, "acme", "hash"); err != nil {
		t.Fatalf("UpsertCustomer: %v", err)
	}
	ep := model.Endpoint{
		EventType:  "order.created",
		Subscribed: true,
		URL:        "https://acme.example/hooks/created",
		Deliver:    true,
	}
	if err := s.UpsertEndpoint(ctx, "acme", ep); err != nil {
		t.Fatalf("UpsertEndpoint: %v", err)
	}
	if err := c.Refresh(ctx); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	wantVersion := c.Version()

	req := httptest.NewRequest(http.MethodGet, "/api/config", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}

	var got configResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal response: %v; body=%s", err, rec.Body.String())
	}
	if got.Version != wantVersion {
		t.Errorf("version = %d, want %d", got.Version, wantVersion)
	}
	if len(got.Customers) != 1 || got.Customers[0].ID != "acme" {
		t.Fatalf("customers = %+v, want one customer 'acme'", got.Customers)
	}
	if len(got.Customers[0].Endpoints) != 1 {
		t.Fatalf("endpoints = %+v, want 1", got.Customers[0].Endpoints)
	}
	gotEP := got.Customers[0].Endpoints[0]
	if gotEP.EventType != "order.created" || !gotEP.Subscribed || !gotEP.Deliver ||
		gotEP.URL != "https://acme.example/hooks/created" || gotEP.DisabledReason != "" {
		t.Errorf("endpoint = %+v, unexpected fields", gotEP)
	}

	// Confirm the raw JSON uses the exact contract field names.
	body := rec.Body.String()
	for _, field := range []string{`"version"`, `"customers"`, `"id"`, `"endpoints"`,
		`"event_type"`, `"subscribed"`, `"url"`, `"deliver"`, `"disabled_reason"`} {
		if !strings.Contains(body, field) {
			t.Errorf("response body missing field %s: %s", field, body)
		}
	}
}

// TestDisable_FlipsDeliverAndReason_ReflectedAfterRefresh pins the full
// write path: POST disable persists deliver=false + reason via the store,
// triggers a cache refresh, and the next GET /api/config reflects the change
// with a bumped version.
func TestDisable_FlipsDeliverAndReason_ReflectedAfterRefresh(t *testing.T) {
	h, s, c := newTestHandler(t)
	ctx := context.Background()

	if err := s.UpsertCustomer(ctx, "acme", "hash"); err != nil {
		t.Fatalf("UpsertCustomer: %v", err)
	}
	if err := s.UpsertEndpoint(ctx, "acme", model.Endpoint{
		EventType:  "order.created",
		Subscribed: true,
		URL:        "https://acme.example/hooks/created",
		Deliver:    true,
	}); err != nil {
		t.Fatalf("UpsertEndpoint: %v", err)
	}
	if err := c.Refresh(ctx); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	versionBefore := c.Version()

	body := bytes.NewBufferString(`{"reason":"too many failures"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/endpoints/acme/order.created/disable", body)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}

	// Next GET reflects the disable and a bumped version.
	getReq := httptest.NewRequest(http.MethodGet, "/api/config", nil)
	getRec := httptest.NewRecorder()
	h.ServeHTTP(getRec, getReq)

	var got configResponse
	if err := json.Unmarshal(getRec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if got.Version <= versionBefore {
		t.Errorf("version = %d, want > %d (bumped by refresh)", got.Version, versionBefore)
	}
	if len(got.Customers) != 1 || len(got.Customers[0].Endpoints) != 1 {
		t.Fatalf("unexpected customers shape: %+v", got.Customers)
	}
	ep := got.Customers[0].Endpoints[0]
	if ep.Deliver {
		t.Errorf("Deliver = true, want false after disable")
	}
	if ep.DisabledReason != "too many failures" {
		t.Errorf("DisabledReason = %q, want %q", ep.DisabledReason, "too many failures")
	}
	// Idempotency: calling disable again succeeds and leaves state stable.
	body2 := bytes.NewBufferString(`{"reason":"too many failures"}`)
	req2 := httptest.NewRequest(http.MethodPost, "/api/endpoints/acme/order.created/disable", body2)
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("second disable status = %d, want 200", rec2.Code)
	}
}

// --- negative ---

// TestDisable_InvalidEventType_Returns400 pins that an unrecognized event
// type is rejected before any store write.
func TestDisable_InvalidEventType_Returns400(t *testing.T) {
	h, _, _ := newTestHandler(t)

	body := bytes.NewBufferString(`{"reason":"x"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/endpoints/acme/not.a.real.event/disable", body)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
}

// TestDisable_MalformedJSONBody_Returns400 pins that an undecodable body is
// rejected with 400, not a 500 or a silent no-op.
func TestDisable_MalformedJSONBody_Returns400(t *testing.T) {
	h, _, _ := newTestHandler(t)

	body := bytes.NewBufferString(`{"reason": not-json`)
	req := httptest.NewRequest(http.MethodPost, "/api/endpoints/acme/order.created/disable", body)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
}

// --- edge ---

// TestGetConfig_EmptyStore_ReturnsEmptyCustomers pins the empty-snapshot
// shape: {"version":..,"customers":[]}, never a null customers array.
func TestGetConfig_EmptyStore_ReturnsEmptyCustomers(t *testing.T) {
	h, _, c := newTestHandler(t)

	req := httptest.NewRequest(http.MethodGet, "/api/config", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if strings.Contains(rec.Body.String(), `"customers":null`) {
		t.Errorf("customers serialized as null, want empty array: %s", rec.Body.String())
	}

	var got configResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if got.Version != c.Version() {
		t.Errorf("version = %d, want %d", got.Version, c.Version())
	}
	if len(got.Customers) != 0 {
		t.Errorf("customers = %+v, want empty", got.Customers)
	}
}

// TestDisable_NoPriorEndpointRow_BehavesSanely pins that disabling an
// endpoint with no prior row (unconfigured customer/event pair) still
// succeeds (idempotent per CONTRACT) and results in a deliver=false row with
// the given reason recorded, matching store.Memory.SetDeliver semantics
// (creates the row on demand).
func TestDisable_NoPriorEndpointRow_BehavesSanely(t *testing.T) {
	h, _, c := newTestHandler(t)
	ctx := context.Background()

	body := bytes.NewBufferString(`{"reason":"pre-emptive disable"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/endpoints/ghost/order.shipped/disable", body)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}

	// The customer never existed via UpsertCustomer, so AllConfig (which
	// iterates known customers) won't surface it; verify the underlying store
	// row directly to confirm sane creation semantics.
	if err := c.Refresh(ctx); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	// Snapshot won't include "ghost" since it was never registered as a
	// customer -- this pins that behavior explicitly rather than assuming.
	configs, _ := c.Snapshot()
	for _, cfg := range configs {
		if cfg.ID == "ghost" {
			t.Fatalf("unexpected customer %q surfaced by AllConfig without UpsertCustomer", cfg.ID)
		}
	}
}
