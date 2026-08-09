package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// newMockReceiver returns an httptest.Server standing in for the mock receiver
// (docs/TESTING.md §1): GET /stats returns the supplied fixed body, POST /reset
// is a no-op 200. It is closed on test cleanup.
func newMockReceiver(t *testing.T, stats map[string]any) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /stats", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(stats)
	})
	mux.HandleFunc("POST /reset", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// fastNoisyServer wires a Server with an EH stub and shrinks the fairness-run
// timings so the detached run completes in milliseconds during tests.
func fastNoisyServer(t *testing.T) (*Server, http.Handler) {
	t.Helper()
	eh := newEHStub(t)
	srv, _ := testServer(t, eh.URL, true)
	srv.noisyPropagate = 5 * time.Millisecond
	srv.noisyDrainTimeout = 2 * time.Second
	srv.noisyDrainPoll = 5 * time.Millisecond
	return srv, srv.Handler()
}

// noisyStatusJSON is the decoded shape of GET /test/noisy/status used in tests.
type noisyStatusJSON struct {
	Phase           string  `json:"phase"`
	NormalPublished int     `json:"normal_published"`
	NoisyPublished  int     `json:"noisy_published"`
	PublishedSoFar  int     `json:"published_so_far"`
	NormalDelivered int     `json:"normal_delivered"`
	NoisyDelivered  int     `json:"noisy_delivered"`
	NormalDrainMs   int64   `json:"normal_drain_ms"`
	NoisyDrainMs    int64   `json:"noisy_drain_ms"`
	FairFraction    float64 `json:"fair_fraction"`
	Verdict         string  `json:"verdict"`
	Message         string  `json:"message"`
}

func getNoisyStatus(t *testing.T, h http.Handler, cookie *http.Cookie) noisyStatusJSON {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/test/noisy/status", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /test/noisy/status: want 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Errorf("want application/json content type, got %q", ct)
	}
	var got noisyStatusJSON
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode noisy status JSON: %v", err)
	}
	return got
}

// startNoisy POSTs /test/noisy/start with the given form and returns the recorder.
func startNoisy(t *testing.T, h http.Handler, cookie *http.Cookie, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/test/noisy/start", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// waitForNoisyDone polls status until the run reaches phase done (or error),
// failing the test if it does not settle within the deadline.
func waitForNoisyDone(t *testing.T, h http.Handler, cookie *http.Cookie) noisyStatusJSON {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		st := getNoisyStatus(t, h, cookie)
		if st.Phase == noisyPhaseDone {
			return st
		}
		if st.Phase == noisyPhaseError {
			t.Fatalf("run entered error phase: %s", st.Message)
		}
		if time.Now().After(deadline) {
			t.Fatalf("run did not reach done in time; last phase=%s", st.Phase)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// --- pure verdict math (mirrors loadgen/fairness.go) ---

func TestNoisyVerdictPassAndObserve(t *testing.T) {
	normalIDs := []string{"cust-000", "cust-001"}
	// PASS: normal fully delivered (6==6) and normal drain (100) <= 0.5*noisy drain (4000).
	pass := noisyStats{Customers: map[string]noisyCustomerStats{
		"cust-000": {Received: 3, FirstUnixMs: 1000, LastUnixMs: 1100},
		"cust-001": {Received: 3, FirstUnixMs: 1000, LastUnixMs: 1100},
		"noisy":    {Received: 5, FirstUnixMs: 1000, LastUnixMs: 5000},
	}}
	r := noisyVerdict(pass, normalIDs, "noisy", 6, noisyFairFraction)
	if r.verdict != "PASS" {
		t.Errorf("want PASS, got %s (%+v)", r.verdict, r)
	}
	if r.normalDelivered != 6 || r.noisyDelivered != 5 || r.normalDrainMs != 100 || r.noisyDrainMs != 4000 {
		t.Errorf("unexpected numbers: %+v", r)
	}

	// OBSERVE: normal drain (4000) exceeds 0.5*noisy drain (500).
	observe := noisyStats{Customers: map[string]noisyCustomerStats{
		"cust-000": {Received: 3, FirstUnixMs: 1000, LastUnixMs: 5000},
		"cust-001": {Received: 3, FirstUnixMs: 1000, LastUnixMs: 5000},
		"noisy":    {Received: 5, FirstUnixMs: 1000, LastUnixMs: 2000},
	}}
	r2 := noisyVerdict(observe, normalIDs, "noisy", 6, noisyFairFraction)
	if r2.verdict != "OBSERVE" {
		t.Errorf("want OBSERVE, got %s (%+v)", r2.verdict, r2)
	}

	// OBSERVE: normal not fully delivered even though drain is fine.
	under := noisyStats{Customers: map[string]noisyCustomerStats{
		"cust-000": {Received: 3, FirstUnixMs: 1000, LastUnixMs: 1100},
		"cust-001": {Received: 1, FirstUnixMs: 1000, LastUnixMs: 1100},
		"noisy":    {Received: 5, FirstUnixMs: 1000, LastUnixMs: 5000},
	}}
	r3 := noisyVerdict(under, normalIDs, "noisy", 6, noisyFairFraction)
	if r3.verdict != "OBSERVE" {
		t.Errorf("want OBSERVE for under-delivery, got %s", r3.verdict)
	}
}

// --- start endpoint ---

func TestNoisyStartReturnsStarted(t *testing.T) {
	mock := newMockReceiver(t, map[string]any{
		"total":     map[string]any{"received": 0},
		"customers": map[string]any{},
	})
	srv, h := fastNoisyServer(t)
	cookie := loginCookie(t, h, "acme", "s3cret")

	form := url.Values{
		"mock_base":    {mock.URL},
		"event_type":   {"order.created"},
		"normals":      {"2"},
		"normal_count": {"3"},
		"noisy_count":  {"5"},
	}
	rec := startNoisy(t, h, cookie, form)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /test/noisy/start: want 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var got struct {
		Started bool `json:"started"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode start JSON: %v", err)
	}
	if !got.Started {
		t.Errorf("want started=true, got %+v", got)
	}
	_ = srv
	waitForNoisyDone(t, h, cookie)
}

func TestNoisyStartRequiresMockBase(t *testing.T) {
	_, h := fastNoisyServer(t)
	cookie := loginCookie(t, h, "acme", "s3cret")

	form := url.Values{"event_type": {"order.created"}, "normals": {"2"}}
	rec := startNoisy(t, h, cookie, form)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("start without mock_base: want 400, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestNoisyStartRejectsInvalidEventType(t *testing.T) {
	mock := newMockReceiver(t, map[string]any{"total": map[string]any{"received": 0}, "customers": map[string]any{}})
	_, h := fastNoisyServer(t)
	cookie := loginCookie(t, h, "acme", "s3cret")

	form := url.Values{"mock_base": {mock.URL}, "event_type": {"not.a.type"}, "normals": {"2"}}
	rec := startNoisy(t, h, cookie, form)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("start with bad event type: want 400, got %d", rec.Code)
	}
}

// --- status endpoint end-to-end ---

func TestNoisyStatusComputesPass(t *testing.T) {
	// N=2 normals * normalCount=3 -> normal published 6, all delivered; small
	// normal drain vs a wide noisy drain -> PASS.
	mock := newMockReceiver(t, map[string]any{
		"total": map[string]any{"received": 11},
		"customers": map[string]any{
			"acme-000":   map[string]any{"received": 3, "first_unix_ms": 1000, "last_unix_ms": 1100},
			"acme-001":   map[string]any{"received": 3, "first_unix_ms": 1000, "last_unix_ms": 1100},
			"acme-noisy": map[string]any{"received": 5, "first_unix_ms": 1000, "last_unix_ms": 5000},
		},
	})
	srv, h := fastNoisyServer(t)
	cookie := loginCookie(t, h, "acme", "s3cret")

	form := url.Values{
		"mock_base":    {mock.URL},
		"event_type":   {"order.created"},
		"normals":      {"2"},
		"normal_count": {"3"},
		"noisy_count":  {"5"},
	}
	if rec := startNoisy(t, h, cookie, form); rec.Code != http.StatusOK {
		t.Fatalf("start: want 200, got %d: %s", rec.Code, rec.Body.String())
	}

	st := waitForNoisyDone(t, h, cookie)
	if st.Verdict != "PASS" {
		t.Errorf("want verdict PASS, got %s (%+v)", st.Verdict, st)
	}
	if st.NormalPublished != 6 || st.NoisyPublished != 5 {
		t.Errorf("want normal_published=6 noisy_published=5, got %d/%d", st.NormalPublished, st.NoisyPublished)
	}
	if st.NormalDelivered != 6 || st.NoisyDelivered != 5 {
		t.Errorf("want delivered 6/5, got %d/%d", st.NormalDelivered, st.NoisyDelivered)
	}
	if st.NormalDrainMs != 100 || st.NoisyDrainMs != 4000 {
		t.Errorf("want drain 100/4000, got %d/%d", st.NormalDrainMs, st.NoisyDrainMs)
	}
	if st.FairFraction != 0.5 {
		t.Errorf("want fair_fraction 0.5, got %v", st.FairFraction)
	}

	// Auto-seeding must have created the customers AND their endpoints so the
	// flood is not filtered (the fix for the 0-delivery CLI run). The seeded ids
	// are namespaced under the logged-in customer ("acme").
	eps, err := srv.store.ListEndpoints(context.Background(), "acme-000")
	if err != nil {
		t.Fatalf("ListEndpoints: %v", err)
	}
	if len(eps) == 0 || !eps[0].Active() {
		t.Errorf("expected an active seeded endpoint for acme-000, got %+v", eps)
	}
	if !strings.Contains(eps[0].URL, "/ok?c=acme-000") {
		t.Errorf("expected endpoint URL to point at mock /ok, got %q", eps[0].URL)
	}
	// The generic (non-prefixed) ids must NOT be seeded — the prefix is confined
	// to this login's run.
	if generic, err := srv.store.ListEndpoints(context.Background(), "cust-000"); err != nil {
		t.Fatalf("ListEndpoints cust-000: %v", err)
	} else if len(generic) != 0 {
		t.Errorf("expected no endpoints for un-prefixed cust-000, got %+v", generic)
	}
	// The noisy customer is namespaced too.
	nEps, err := srv.store.ListEndpoints(context.Background(), "acme-noisy")
	if err != nil {
		t.Fatalf("ListEndpoints acme-noisy: %v", err)
	}
	if len(nEps) == 0 || !nEps[0].Active() {
		t.Errorf("expected an active seeded endpoint for acme-noisy, got %+v", nEps)
	}
}

func TestNoisyStatusComputesObserve(t *testing.T) {
	// Normal drain (4000) exceeds 0.5 * noisy drain (1000) -> OBSERVE.
	mock := newMockReceiver(t, map[string]any{
		"total": map[string]any{"received": 11},
		"customers": map[string]any{
			"acme-000":   map[string]any{"received": 3, "first_unix_ms": 1000, "last_unix_ms": 5000},
			"acme-001":   map[string]any{"received": 3, "first_unix_ms": 1000, "last_unix_ms": 5000},
			"acme-noisy": map[string]any{"received": 5, "first_unix_ms": 1000, "last_unix_ms": 2000},
		},
	})
	_, h := fastNoisyServer(t)
	cookie := loginCookie(t, h, "acme", "s3cret")

	form := url.Values{
		"mock_base":    {mock.URL},
		"event_type":   {"order.created"},
		"normals":      {"2"},
		"normal_count": {"3"},
		"noisy_count":  {"5"},
	}
	if rec := startNoisy(t, h, cookie, form); rec.Code != http.StatusOK {
		t.Fatalf("start: want 200, got %d: %s", rec.Code, rec.Body.String())
	}

	st := waitForNoisyDone(t, h, cookie)
	if st.Verdict != "OBSERVE" {
		t.Errorf("want verdict OBSERVE, got %s (%+v)", st.Verdict, st)
	}
}

// TestNoisyStatusIdleBeforeStart pins that the status endpoint returns valid
// JSON with an idle phase before any run has started, never panicking.
func TestNoisyStatusIdleBeforeStart(t *testing.T) {
	_, h := fastNoisyServer(t)
	cookie := loginCookie(t, h, "acme", "s3cret")
	st := getNoisyStatus(t, h, cookie)
	if st.Phase != "idle" {
		t.Errorf("want phase idle before any run, got %s", st.Phase)
	}
}

// TestNoisyStartConflictWhileRunning pins that a second start while a run is in
// flight returns 409.
func TestNoisyStartConflictWhileRunning(t *testing.T) {
	// A mock that blocks /stats keeps the run in the draining phase so a second
	// start collides with it.
	block := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("GET /stats", func(w http.ResponseWriter, r *http.Request) {
		<-block // holds the drain poll open, keeping the run non-terminal
	})
	mux.HandleFunc("POST /reset", func(w http.ResponseWriter, r *http.Request) {})
	mock := httptest.NewServer(mux)
	// Cleanups run LIFO: unblock the handler first, then close the server, so
	// httptest.Server.Close does not wait on the blocked in-flight request.
	t.Cleanup(mock.Close)
	t.Cleanup(func() { close(block) })

	_, h := fastNoisyServer(t)
	cookie := loginCookie(t, h, "acme", "s3cret")

	form := url.Values{
		"mock_base":    {mock.URL},
		"event_type":   {"order.created"},
		"normals":      {"1"},
		"normal_count": {"1"},
		"noisy_count":  {"1"},
	}
	if rec := startNoisy(t, h, cookie, form); rec.Code != http.StatusOK {
		t.Fatalf("first start: want 200, got %d", rec.Code)
	}

	// Wait until the run advances past seeding into a non-terminal phase.
	deadline := time.Now().Add(3 * time.Second)
	for {
		st := getNoisyStatus(t, h, cookie)
		if st.Phase == noisyPhaseFlooding || st.Phase == noisyPhaseDraining || st.Phase == noisyPhasePropagating {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("run never left seeding; phase=%s", st.Phase)
		}
		time.Sleep(2 * time.Millisecond)
	}

	rec := startNoisy(t, h, cookie, form)
	if rec.Code != http.StatusConflict {
		t.Fatalf("second start while running: want 409, got %d: %s", rec.Code, rec.Body.String())
	}
}
