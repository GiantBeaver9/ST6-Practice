package main

import (
	"context"
	"strings"
	"testing"

	"github.com/giantbeaver9/st6-practice/customer-service/internal/auth"
	"github.com/giantbeaver9/st6-practice/customer-service/internal/model"
	"github.com/giantbeaver9/st6-practice/customer-service/internal/store"
)

// baseOpts returns a minimal, valid options value tests can tweak.
func baseOpts() options {
	return options{
		ReceiverBase:   "https://mock",
		Customers:      3,
		EventType:      "order.created",
		Password:       "pw",
		NoisyID:        "noisy",
		NoisyBehavior:  "ok",
		NormalBehavior: "ok",
		SlowMs:         2000,
	}
}

// endpointFor is a small test helper: fetches the single endpoint row seed
// creates for a customer, failing the test if it's missing.
func endpointFor(t *testing.T, st store.Store, customerID string) model.Endpoint {
	t.Helper()
	eps, err := st.ListEndpoints(context.Background(), customerID)
	if err != nil {
		t.Fatalf("ListEndpoints(%s): %v", customerID, err)
	}
	if len(eps) != 1 {
		t.Fatalf("ListEndpoints(%s): got %d endpoints, want 1", customerID, len(eps))
	}
	return eps[0]
}

// --- positive ---

// TestSeed_CreatesNormalAndNoisyCustomers pins that -customers N seeds N
// zero-padded normal customers plus the noisy customer, all with credentials
// set (GetCustomer returns non-nil).
func TestSeed_CreatesNormalAndNoisyCustomers(t *testing.T) {
	st := store.NewMemory()
	opts := baseOpts() // Customers: 3

	sum, err := seed(context.Background(), st, opts)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}

	wantIDs := []string{"cust-000", "cust-001", "cust-002", "noisy"}
	if len(sum.CustomerIDs) != len(wantIDs) {
		t.Fatalf("CustomerIDs = %v, want %v", sum.CustomerIDs, wantIDs)
	}
	for i, id := range wantIDs {
		if sum.CustomerIDs[i] != id {
			t.Errorf("CustomerIDs[%d] = %q, want %q", i, sum.CustomerIDs[i], id)
		}
	}
	if sum.NormalCount != 3 {
		t.Errorf("NormalCount = %d, want 3", sum.NormalCount)
	}
	if sum.NoisyID != "noisy" {
		t.Errorf("NoisyID = %q, want %q", sum.NoisyID, "noisy")
	}

	for _, id := range wantIDs {
		c, err := st.GetCustomer(context.Background(), id)
		if err != nil {
			t.Fatalf("GetCustomer(%s): %v", id, err)
		}
		if c == nil {
			t.Fatalf("GetCustomer(%s) = nil, want a customer", id)
		}
		if c.PasswordHash == "" {
			t.Errorf("customer %s: PasswordHash empty", id)
		}
	}
}

// TestSeed_EndpointFieldsAndURLShape pins that every seeded customer's
// endpoint is subscribed+deliver, for the requested event type, with the
// ok-behavior path and the customer id in the c= query param.
func TestSeed_EndpointFieldsAndURLShape(t *testing.T) {
	st := store.NewMemory()
	opts := baseOpts()

	if _, err := seed(context.Background(), st, opts); err != nil {
		t.Fatalf("seed: %v", err)
	}

	for _, id := range []string{"cust-000", "cust-001", "cust-002", "noisy"} {
		ep := endpointFor(t, st, id)
		if !ep.Subscribed {
			t.Errorf("customer %s: Subscribed = false, want true", id)
		}
		if !ep.Deliver {
			t.Errorf("customer %s: Deliver = false, want true", id)
		}
		if ep.EventType != "order.created" {
			t.Errorf("customer %s: EventType = %q, want order.created", id, ep.EventType)
		}
		wantURL := "https://mock/ok?c=" + id
		if ep.URL != wantURL {
			t.Errorf("customer %s: URL = %q, want %q", id, ep.URL, wantURL)
		}
	}
}

// TestBuildURL_BehaviorPathMap pins the behavior->path table from
// docs/TESTING.md §2, including the slow-ms query param and c= joiner choice.
func TestBuildURL_BehaviorPathMap(t *testing.T) {
	cases := []struct {
		behavior string
		want     string
	}{
		{"ok", "https://mock/ok?c=cust-000"},
		{"err", "https://mock/err?c=cust-000"},
		{"bad", "https://mock/bad?c=cust-000"},
		{"flaky", "https://mock/flaky?c=cust-000"},
		{"slow", "https://mock/slow?ms=2000&c=cust-000"},
	}
	for _, tc := range cases {
		t.Run(tc.behavior, func(t *testing.T) {
			got, err := buildURL("https://mock", tc.behavior, 2000, "cust-000")
			if err != nil {
				t.Fatalf("buildURL(%s): %v", tc.behavior, err)
			}
			if got != tc.want {
				t.Errorf("buildURL(%s) = %q, want %q", tc.behavior, got, tc.want)
			}
		})
	}
}

// --- edge ---

// TestSeed_NoisyBehaviorSlow_URLHasMsAndCustomerParam pins that
// -noisy-behavior slow produces a URL containing both /slow?ms=<slow-ms> and
// c=<noisy-id>, independent of the normal customers' behavior.
func TestSeed_NoisyBehaviorSlow_URLHasMsAndCustomerParam(t *testing.T) {
	st := store.NewMemory()
	opts := baseOpts()
	opts.NoisyBehavior = "slow"
	opts.SlowMs = 4500

	if _, err := seed(context.Background(), st, opts); err != nil {
		t.Fatalf("seed: %v", err)
	}

	ep := endpointFor(t, st, "noisy")
	if !strings.Contains(ep.URL, "/slow?ms=4500") {
		t.Errorf("noisy URL = %q, want it to contain /slow?ms=4500", ep.URL)
	}
	if !strings.Contains(ep.URL, "c=noisy") {
		t.Errorf("noisy URL = %q, want it to contain c=noisy", ep.URL)
	}
	if ep.URL != "https://mock/slow?ms=4500&c=noisy" {
		t.Errorf("noisy URL = %q, want exact https://mock/slow?ms=4500&c=noisy", ep.URL)
	}

	// The normal customers keep their own (ok) behavior, unaffected by
	// -noisy-behavior.
	normalEp := endpointFor(t, st, "cust-000")
	if strings.Contains(normalEp.URL, "/slow") {
		t.Errorf("cust-000 URL = %q, should not be affected by -noisy-behavior", normalEp.URL)
	}
}

// TestSeed_Idempotent_ReRunDoesNotDuplicate pins that running seed twice with
// the same opts leaves exactly the same customers and upserts (not
// duplicates) their endpoints.
func TestSeed_Idempotent_ReRunDoesNotDuplicate(t *testing.T) {
	st := store.NewMemory()
	opts := baseOpts()

	if _, err := seed(context.Background(), st, opts); err != nil {
		t.Fatalf("seed #1: %v", err)
	}
	if _, err := seed(context.Background(), st, opts); err != nil {
		t.Fatalf("seed #2: %v", err)
	}

	all, err := st.AllConfig(context.Background())
	if err != nil {
		t.Fatalf("AllConfig: %v", err)
	}
	if len(all) != 4 {
		t.Fatalf("AllConfig returned %d customers, want 4 (re-run should not duplicate)", len(all))
	}

	for _, cfg := range all {
		if len(cfg.Endpoints) != 1 {
			t.Errorf("customer %s has %d endpoint rows, want 1 (re-run should upsert not append)", cfg.ID, len(cfg.Endpoints))
		}
	}

	// Re-running with a different password still results in the same
	// (updated) password hash, not a second customer record.
	opts2 := opts
	opts2.Password = "different-pw"
	if _, err := seed(context.Background(), st, opts2); err != nil {
		t.Fatalf("seed #3: %v", err)
	}
	c, err := st.GetCustomer(context.Background(), "cust-000")
	if err != nil {
		t.Fatalf("GetCustomer: %v", err)
	}
	if !auth.CheckPassword(c.PasswordHash, "different-pw") {
		t.Error("cust-000 password hash was not updated by re-seeding with a new password")
	}
	all2, err := st.AllConfig(context.Background())
	if err != nil {
		t.Fatalf("AllConfig: %v", err)
	}
	if len(all2) != 4 {
		t.Fatalf("AllConfig returned %d customers after 3rd seed, want 4", len(all2))
	}
}

// TestSeed_ZeroCustomers_OnlyNoisySeeded pins that -customers 0 seeds just
// the noisy customer, with no normal customers.
func TestSeed_ZeroCustomers_OnlyNoisySeeded(t *testing.T) {
	st := store.NewMemory()
	opts := baseOpts()
	opts.Customers = 0

	sum, err := seed(context.Background(), st, opts)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}

	if sum.NormalCount != 0 {
		t.Errorf("NormalCount = %d, want 0", sum.NormalCount)
	}
	if len(sum.CustomerIDs) != 1 || sum.CustomerIDs[0] != "noisy" {
		t.Errorf("CustomerIDs = %v, want [noisy]", sum.CustomerIDs)
	}

	all, err := st.AllConfig(context.Background())
	if err != nil {
		t.Fatalf("AllConfig: %v", err)
	}
	if len(all) != 1 {
		t.Fatalf("AllConfig returned %d customers, want 1 (just noisy)", len(all))
	}

	c, err := st.GetCustomer(context.Background(), "cust-000")
	if err != nil {
		t.Fatalf("GetCustomer(cust-000): %v", err)
	}
	if c != nil {
		t.Error("cust-000 should not exist when -customers 0")
	}
}

// TestBuildURL_UnknownBehavior pins that an unrecognized behavior name is a
// hard error rather than silently falling back to some default path.
func TestBuildURL_UnknownBehavior(t *testing.T) {
	if _, err := buildURL("https://mock", "bogus", 2000, "cust-000"); err == nil {
		t.Error("buildURL with unknown behavior: want error, got nil")
	}
}

// TestIDWidth_WidensPastThreeDigits pins the zero-pad width: at least 3
// digits, but wide enough to cover cust-(N-1) once N exceeds 1000.
func TestIDWidth_WidensPastThreeDigits(t *testing.T) {
	cases := []struct {
		n    int
		want int
	}{
		{0, 3},
		{1, 3},
		{999, 3},  // covers cust-000..cust-998, 3 digits
		{1001, 4}, // needs cust-1000, 4 digits
	}
	for _, tc := range cases {
		if got := idWidth(tc.n); got != tc.want {
			t.Errorf("idWidth(%d) = %d, want %d", tc.n, got, tc.want)
		}
	}
}
