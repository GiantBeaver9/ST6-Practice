package config

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// sampleConfig returns a ConfigResponse matching CONTRACT.md §A.3's example
// shape, for use across the positive/edge tests below.
func sampleConfig() ConfigResponse {
	return ConfigResponse{
		Version: 42,
		Customers: []CustomerConfig{
			{
				ID: "acme",
				Endpoints: []EndpointConfig{
					{
						EventType:      "order.created",
						Subscribed:     true,
						URL:            "https://acme.example/hooks/created",
						Deliver:        true,
						DisabledReason: "",
					},
				},
			},
		},
	}
}

// --- positive ---

// TestRefresh_PopulatesSnapshotFromConfigEndpoint pins that a successful
// GET /api/config decodes into the snapshot and bumps its Version.
func TestRefresh_PopulatesSnapshotFromConfigEndpoint(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/config" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		if r.Method != http.MethodGet {
			t.Errorf("unexpected method: %s", r.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(sampleConfig())
	}))
	defer srv.Close()

	snap := NewSnapshot()
	c := NewClient(srv.URL, srv.Client(), snap)

	if err := c.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh returned error: %v", err)
	}

	if got := snap.Version(); got != 42 {
		t.Errorf("Version() = %d, want 42", got)
	}
}

// TestLookup_ReturnsEndpointValuesAfterRefresh pins that Lookup surfaces the
// url/subscribed/deliver fields decoded off the wire.
func TestLookup_ReturnsEndpointValuesAfterRefresh(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(sampleConfig())
	}))
	defer srv.Close()

	snap := NewSnapshot()
	c := NewClient(srv.URL, srv.Client(), snap)

	if err := c.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh returned error: %v", err)
	}

	url, subscribed, deliver, found := snap.Lookup("acme", "order.created")
	if !found {
		t.Fatal("Lookup found = false, want true")
	}
	if url != "https://acme.example/hooks/created" {
		t.Errorf("url = %q, want %q", url, "https://acme.example/hooks/created")
	}
	if !subscribed {
		t.Error("subscribed = false, want true")
	}
	if !deliver {
		t.Error("deliver = false, want true")
	}
}

// TestDisable_PostsToDisableEndpointAndMarksLocalOnSuccess pins the happy
// path: the POST body/path match CONTRACT.md §A.3 and the local snapshot
// reflects deliver=false + reason afterward.
func TestDisable_PostsToDisableEndpointAndMarksLocalOnSuccess(t *testing.T) {
	var gotPath, gotMethod string
	var gotBody disableRequest

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotMethod = r.Method
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	snap := NewSnapshot()
	snap.Replace(sampleConfig())
	c := NewClient(srv.URL, srv.Client(), snap)

	err := c.Disable(context.Background(), "acme", "order.created", "too many failures")
	if err != nil {
		t.Fatalf("Disable returned error: %v", err)
	}

	if gotMethod != http.MethodPost {
		t.Errorf("method = %s, want POST", gotMethod)
	}
	if gotPath != "/api/endpoints/acme/order.created/disable" {
		t.Errorf("path = %q, want %q", gotPath, "/api/endpoints/acme/order.created/disable")
	}
	if gotBody.Reason != "too many failures" {
		t.Errorf("reason = %q, want %q", gotBody.Reason, "too many failures")
	}

	_, _, deliver, found := snap.Lookup("acme", "order.created")
	if !found {
		t.Fatal("Lookup found = false, want true")
	}
	if deliver {
		t.Error("deliver = true after Disable, want false")
	}
}

// --- negative ---

// TestRefresh_KeepsPriorSnapshotOn500 pins CONTRACT.md §B.3: a fetch failure
// (5xx) returns an error but must never clear or overwrite the last-good
// snapshot.
func TestRefresh_KeepsPriorSnapshotOn500(t *testing.T) {
	snap := NewSnapshot()
	snap.Replace(sampleConfig())

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	c := NewClient(srv.URL, srv.Client(), snap)

	err := c.Refresh(context.Background())
	if err == nil {
		t.Fatal("Refresh returned nil error, want non-nil on 500")
	}

	// Prior snapshot must be untouched.
	if got := snap.Version(); got != 42 {
		t.Errorf("Version() = %d, want 42 (prior snapshot should survive)", got)
	}
	url, subscribed, deliver, found := snap.Lookup("acme", "order.created")
	if !found || url != "https://acme.example/hooks/created" || !subscribed || !deliver {
		t.Errorf("Lookup after failed refresh changed: url=%q subscribed=%v deliver=%v found=%v",
			url, subscribed, deliver, found)
	}
}

// TestRefresh_KeepsPriorSnapshotOnBrokenBody pins the same last-good
// guarantee when the server returns 200 but an undecodable body (broken
// server), not just a 5xx.
func TestRefresh_KeepsPriorSnapshotOnBrokenBody(t *testing.T) {
	snap := NewSnapshot()
	snap.Replace(sampleConfig())

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("not json"))
	}))
	defer srv.Close()

	c := NewClient(srv.URL, srv.Client(), snap)

	if err := c.Refresh(context.Background()); err == nil {
		t.Fatal("Refresh returned nil error, want non-nil on broken body")
	}

	if got := snap.Version(); got != 42 {
		t.Errorf("Version() = %d, want 42 (prior snapshot should survive)", got)
	}
}

// TestDisable_MarksLocalDeliverFalseEvenWhenPOSTFails pins the spec's
// explicit "even if the POST fails, the local mark is set" requirement: a
// 500 from the disable endpoint still returns an error but DisableLocal must
// have already taken effect.
func TestDisable_MarksLocalDeliverFalseEvenWhenPOSTFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	snap := NewSnapshot()
	snap.Replace(sampleConfig())
	c := NewClient(srv.URL, srv.Client(), snap)

	err := c.Disable(context.Background(), "acme", "order.created", "server error case")
	if err == nil {
		t.Fatal("Disable returned nil error, want non-nil on 500")
	}

	_, _, deliver, found := snap.Lookup("acme", "order.created")
	if !found {
		t.Fatal("Lookup found = false, want true")
	}
	if deliver {
		t.Error("deliver = true after failed Disable POST, want false (local mark should still apply)")
	}
}

// --- edge ---

// TestLookup_UnknownCustomerReturnsNotFound pins that an unknown customer ID
// yields found=false rather than a zero-value hit.
func TestLookup_UnknownCustomerReturnsNotFound(t *testing.T) {
	snap := NewSnapshot()
	snap.Replace(sampleConfig())

	url, subscribed, deliver, found := snap.Lookup("nonexistent", "order.created")
	if found {
		t.Error("found = true for unknown customer, want false")
	}
	if url != "" || subscribed || deliver {
		t.Errorf("expected zero values for unknown customer, got url=%q subscribed=%v deliver=%v",
			url, subscribed, deliver)
	}
}

// TestLookup_UnknownEventTypeReturnsNotFound pins that a known customer but
// unsubscribed/absent event type also yields found=false.
func TestLookup_UnknownEventTypeReturnsNotFound(t *testing.T) {
	snap := NewSnapshot()
	snap.Replace(sampleConfig())

	_, _, _, found := snap.Lookup("acme", "payment.failed")
	if found {
		t.Error("found = true for unknown event type, want false")
	}
}

// TestLookup_OnEmptySnapshotReturnsNotFound pins the zero-value case: a
// freshly constructed Snapshot (never Replace()d) must not panic and must
// report found=false.
func TestLookup_OnEmptySnapshotReturnsNotFound(t *testing.T) {
	snap := NewSnapshot()

	_, _, _, found := snap.Lookup("acme", "order.created")
	if found {
		t.Error("found = true on empty snapshot, want false")
	}
	if v := snap.Version(); v != 0 {
		t.Errorf("Version() on empty snapshot = %d, want 0", v)
	}
}

// TestRefresh_WithEmptyCustomerListSucceeds pins that a config response with
// zero customers is a legitimate (not erroneous) state: refresh succeeds,
// version updates, and lookups correctly report not-found.
func TestRefresh_WithEmptyCustomerListSucceeds(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(ConfigResponse{Version: 1, Customers: nil})
	}))
	defer srv.Close()

	snap := NewSnapshot()
	c := NewClient(srv.URL, srv.Client(), snap)

	if err := c.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh returned error: %v", err)
	}
	if got := snap.Version(); got != 1 {
		t.Errorf("Version() = %d, want 1", got)
	}
	_, _, _, found := snap.Lookup("acme", "order.created")
	if found {
		t.Error("found = true against empty-customer config, want false")
	}
}

// TestDisableLocal_OnUnknownCustomerIsNoOp pins that DisableLocal doesn't
// panic or fabricate an entry when the customer/event type isn't present.
func TestDisableLocal_OnUnknownCustomerIsNoOp(t *testing.T) {
	snap := NewSnapshot()
	snap.Replace(sampleConfig())

	snap.DisableLocal("nonexistent", "order.created", "reason")

	_, _, _, found := snap.Lookup("nonexistent", "order.created")
	if found {
		t.Error("found = true after DisableLocal on unknown customer, want false")
	}
}
