package store

import (
	"context"
	"sort"
	"testing"

	"github.com/giantbeaver9/st6-practice/customer-service/internal/model"
)

// --- positive ---

// TestUpsertCustomer_CreateThenUpdate pins that UpsertCustomer both creates a
// new customer and updates credentials on an existing one.
func TestUpsertCustomer_CreateThenUpdate(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()

	if err := m.UpsertCustomer(ctx, "acme", "hash1"); err != nil {
		t.Fatalf("UpsertCustomer create: %v", err)
	}
	c, err := m.GetCustomer(ctx, "acme")
	if err != nil {
		t.Fatalf("GetCustomer: %v", err)
	}
	if c == nil || c.PasswordHash != "hash1" {
		t.Fatalf("got %+v, want PasswordHash=hash1", c)
	}

	if err := m.UpsertCustomer(ctx, "acme", "hash2"); err != nil {
		t.Fatalf("UpsertCustomer update: %v", err)
	}
	c, err = m.GetCustomer(ctx, "acme")
	if err != nil {
		t.Fatalf("GetCustomer: %v", err)
	}
	if c == nil || c.PasswordHash != "hash2" {
		t.Fatalf("got %+v, want PasswordHash=hash2 after update", c)
	}
}

// TestUpsertEndpoint_ThenListEndpoints pins that an upserted endpoint is
// retrievable via ListEndpoints with its fields intact.
func TestUpsertEndpoint_ThenListEndpoints(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()

	if err := m.UpsertCustomer(ctx, "acme", "hash"); err != nil {
		t.Fatalf("UpsertCustomer: %v", err)
	}
	ep := model.Endpoint{
		EventType:  "order.created",
		Subscribed: true,
		URL:        "https://acme.example/hooks/created",
		Deliver:    true,
	}
	if err := m.UpsertEndpoint(ctx, "acme", ep); err != nil {
		t.Fatalf("UpsertEndpoint: %v", err)
	}

	eps, err := m.ListEndpoints(ctx, "acme")
	if err != nil {
		t.Fatalf("ListEndpoints: %v", err)
	}
	if len(eps) != 1 {
		t.Fatalf("got %d endpoints, want 1", len(eps))
	}
	got := eps[0]
	if got.EventType != "order.created" || !got.Subscribed || got.URL != ep.URL || !got.Deliver {
		t.Fatalf("got %+v, want matching fields to %+v", got, ep)
	}
}

// TestSetDeliver_FlipsFlagAndReason pins that SetDeliver updates both the
// deliver flag and the disabled reason on an existing endpoint row.
func TestSetDeliver_FlipsFlagAndReason(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()

	_ = m.UpsertCustomer(ctx, "acme", "hash")
	_ = m.UpsertEndpoint(ctx, "acme", model.Endpoint{
		EventType:  "order.created",
		Subscribed: true,
		URL:        "https://acme.example/hooks/created",
		Deliver:    true,
	})

	if err := m.SetDeliver(ctx, "acme", "order.created", false, "too many failures"); err != nil {
		t.Fatalf("SetDeliver: %v", err)
	}

	eps, err := m.ListEndpoints(ctx, "acme")
	if err != nil {
		t.Fatalf("ListEndpoints: %v", err)
	}
	if len(eps) != 1 {
		t.Fatalf("got %d endpoints, want 1", len(eps))
	}
	if eps[0].Deliver {
		t.Fatalf("got Deliver=true, want false after SetDeliver(false, ...)")
	}
	if eps[0].DisabledReason != "too many failures" {
		t.Fatalf("got DisabledReason=%q, want %q", eps[0].DisabledReason, "too many failures")
	}
}

// TestAllConfig_MultipleCustomers pins that AllConfig aggregates every
// customer's endpoints, not just one.
func TestAllConfig_MultipleCustomers(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()

	_ = m.UpsertCustomer(ctx, "acme", "hash")
	_ = m.UpsertCustomer(ctx, "globex", "hash")

	_ = m.UpsertEndpoint(ctx, "acme", model.Endpoint{
		EventType: "order.created", Subscribed: true, URL: "https://acme.example/a", Deliver: true,
	})
	_ = m.UpsertEndpoint(ctx, "globex", model.Endpoint{
		EventType: "payment.failed", Subscribed: true, URL: "https://globex.example/b", Deliver: true,
	})
	_ = m.UpsertEndpoint(ctx, "globex", model.Endpoint{
		EventType: "order.shipped", Subscribed: false, URL: "", Deliver: true,
	})

	all, err := m.AllConfig(ctx)
	if err != nil {
		t.Fatalf("AllConfig: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("got %d customers, want 2", len(all))
	}

	byID := make(map[string]model.CustomerConfig, len(all))
	for _, cc := range all {
		byID[cc.ID] = cc
	}

	acme, ok := byID["acme"]
	if !ok || len(acme.Endpoints) != 1 {
		t.Fatalf("acme config = %+v, want 1 endpoint", acme)
	}
	globex, ok := byID["globex"]
	if !ok || len(globex.Endpoints) != 2 {
		t.Fatalf("globex config = %+v, want 2 endpoints", globex)
	}
}

// --- negative ---

// TestGetCustomer_MissingReturnsNilNil pins the documented not-found contract:
// GetCustomer returns (nil, nil), never an error, for an unknown ID.
func TestGetCustomer_MissingReturnsNilNil(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()

	c, err := m.GetCustomer(ctx, "does-not-exist")
	if err != nil {
		t.Fatalf("got err=%v, want nil", err)
	}
	if c != nil {
		t.Fatalf("got customer=%+v, want nil", c)
	}
}

// TestListEndpoints_UnknownCustomerReturnsEmpty pins that listing endpoints
// for a customer with none configured returns an empty slice, not an error.
func TestListEndpoints_UnknownCustomerReturnsEmpty(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()

	eps, err := m.ListEndpoints(ctx, "ghost")
	if err != nil {
		t.Fatalf("got err=%v, want nil", err)
	}
	if len(eps) != 0 {
		t.Fatalf("got %d endpoints, want 0", len(eps))
	}
}

// --- edge ---

// TestUpsertEndpoint_DeliverTrueClearsPriorDisabledReason pins D-006/D-013
// re-enable semantics: replacing an endpoint row with Deliver=true clears any
// DisabledReason left over from a prior auto-disable, even if the caller
// didn't explicitly zero it.
func TestUpsertEndpoint_DeliverTrueClearsPriorDisabledReason(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()

	_ = m.UpsertCustomer(ctx, "acme", "hash")
	_ = m.UpsertEndpoint(ctx, "acme", model.Endpoint{
		EventType: "order.created", Subscribed: true, URL: "https://acme.example/a", Deliver: true,
	})
	// Simulate an auto-disable after 5 failures.
	if err := m.SetDeliver(ctx, "acme", "order.created", false, "auto-disabled after 5 failed attempts"); err != nil {
		t.Fatalf("SetDeliver: %v", err)
	}

	// A fresh upsert with Deliver=true (e.g. the customer re-saves the form)
	// must clear the stale reason even though the caller left it unset.
	if err := m.UpsertEndpoint(ctx, "acme", model.Endpoint{
		EventType: "order.created", Subscribed: true, URL: "https://acme.example/a", Deliver: true,
	}); err != nil {
		t.Fatalf("UpsertEndpoint: %v", err)
	}

	eps, err := m.ListEndpoints(ctx, "acme")
	if err != nil {
		t.Fatalf("ListEndpoints: %v", err)
	}
	if len(eps) != 1 {
		t.Fatalf("got %d endpoints, want 1", len(eps))
	}
	if !eps[0].Deliver {
		t.Fatalf("got Deliver=false, want true")
	}
	if eps[0].DisabledReason != "" {
		t.Fatalf("got DisabledReason=%q, want empty after Deliver=true upsert", eps[0].DisabledReason)
	}
}

// TestSetDeliver_EmptyReasonClears pins that passing an empty disabledReason
// to SetDeliver clears any previously stored reason (the re-enable path).
func TestSetDeliver_EmptyReasonClears(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()

	_ = m.UpsertCustomer(ctx, "acme", "hash")
	_ = m.UpsertEndpoint(ctx, "acme", model.Endpoint{
		EventType: "order.created", Subscribed: true, URL: "https://acme.example/a", Deliver: true,
	})
	if err := m.SetDeliver(ctx, "acme", "order.created", false, "auto-disabled after 5 failed attempts"); err != nil {
		t.Fatalf("SetDeliver disable: %v", err)
	}

	// Re-enable via SetDeliver directly (UI toggle path), passing "" as reason.
	if err := m.SetDeliver(ctx, "acme", "order.created", true, ""); err != nil {
		t.Fatalf("SetDeliver re-enable: %v", err)
	}

	eps, err := m.ListEndpoints(ctx, "acme")
	if err != nil {
		t.Fatalf("ListEndpoints: %v", err)
	}
	if len(eps) != 1 {
		t.Fatalf("got %d endpoints, want 1", len(eps))
	}
	if !eps[0].Deliver {
		t.Fatalf("got Deliver=false, want true")
	}
	if eps[0].DisabledReason != "" {
		t.Fatalf("got DisabledReason=%q, want empty", eps[0].DisabledReason)
	}
}

// TestAllConfig_EmptyStoreReturnsEmptySlice pins that AllConfig on a fresh
// store returns an empty (not nil-erroring) result.
func TestAllConfig_EmptyStoreReturnsEmptySlice(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()

	all, err := m.AllConfig(ctx)
	if err != nil {
		t.Fatalf("got err=%v, want nil", err)
	}
	if len(all) != 0 {
		t.Fatalf("got %d customers, want 0", len(all))
	}
}

// TestUpsertEndpoint_SameEventTypeReplacesRow pins that upserting the same
// (customer, event_type) twice replaces the row rather than accumulating
// duplicates (mirrors the DB PRIMARY KEY (customer_id, event_type)).
func TestUpsertEndpoint_SameEventTypeReplacesRow(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()

	_ = m.UpsertCustomer(ctx, "acme", "hash")
	_ = m.UpsertEndpoint(ctx, "acme", model.Endpoint{
		EventType: "order.created", Subscribed: true, URL: "https://old.example", Deliver: true,
	})
	_ = m.UpsertEndpoint(ctx, "acme", model.Endpoint{
		EventType: "order.created", Subscribed: false, URL: "https://new.example", Deliver: false,
	})

	eps, err := m.ListEndpoints(ctx, "acme")
	if err != nil {
		t.Fatalf("ListEndpoints: %v", err)
	}
	if len(eps) != 1 {
		t.Fatalf("got %d endpoints, want 1 (replace, not accumulate)", len(eps))
	}
	if eps[0].URL != "https://new.example" || eps[0].Subscribed {
		t.Fatalf("got %+v, want replaced row with new URL and Subscribed=false", eps[0])
	}
}

// TestListEndpoints_MultipleEventTypesSorted is a smoke check that all
// configured event-type rows for a customer come back distinctly.
func TestListEndpoints_MultipleEventTypesSorted(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()

	_ = m.UpsertCustomer(ctx, "acme", "hash")
	for _, et := range model.EventTypes {
		_ = m.UpsertEndpoint(ctx, "acme", model.Endpoint{
			EventType: et, Subscribed: true, URL: "https://acme.example/" + et, Deliver: true,
		})
	}

	eps, err := m.ListEndpoints(ctx, "acme")
	if err != nil {
		t.Fatalf("ListEndpoints: %v", err)
	}
	if len(eps) != len(model.EventTypes) {
		t.Fatalf("got %d endpoints, want %d", len(eps), len(model.EventTypes))
	}

	var got []string
	for _, e := range eps {
		got = append(got, e.EventType)
	}
	sort.Strings(got)
	want := append([]string(nil), model.EventTypes...)
	sort.Strings(want)
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}
