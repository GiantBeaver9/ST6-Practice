package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// newTestServer returns a server wired to a fresh stats recorder, with a
// zero default /slow delay so slow-path tests run fast even without ?ms=.
func newTestServer() *server {
	return &server{stats: newStats(), defaultSlow: 0}
}

// doRequest issues an HTTP request against srv's mux and returns the
// recorded response.
func doRequest(t *testing.T, srv *server, method, target string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, nil)
	rec := httptest.NewRecorder()
	srv.newMux().ServeHTTP(rec, req)
	return rec
}

// decodeStats fetches GET /stats from srv and decodes it into a statsSnapshot.
func decodeStats(t *testing.T, srv *server) statsSnapshot {
	t.Helper()
	rec := doRequest(t, srv, http.MethodGet, "/stats")
	if rec.Code != http.StatusOK {
		t.Fatalf("/stats returned %d, want 200", rec.Code)
	}
	var snap statsSnapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
		t.Fatalf("failed to decode /stats body: %v (body=%s)", err, rec.Body.String())
	}
	return snap
}

// --- positive: each behavior path returns its documented status ---

func TestOkReturns200(t *testing.T) {
	srv := newTestServer()
	rec := doRequest(t, srv, http.MethodGet, "/ok")
	if rec.Code != http.StatusOK {
		t.Errorf("/ok returned %d, want %d", rec.Code, http.StatusOK)
	}
}

func TestSlowReturns200AfterConfiguredDelay(t *testing.T) {
	srv := newTestServer()
	// ?ms=0 keeps this fast while still exercising the delay codepath.
	rec := doRequest(t, srv, http.MethodGet, "/slow?ms=0")
	if rec.Code != http.StatusOK {
		t.Errorf("/slow returned %d, want %d", rec.Code, http.StatusOK)
	}
}

func TestFlakyWithZeroRateAlwaysReturns200(t *testing.T) {
	srv := newTestServer()
	rec := doRequest(t, srv, http.MethodGet, "/flaky?rate=0")
	if rec.Code != http.StatusOK {
		t.Errorf("/flaky?rate=0 returned %d, want %d", rec.Code, http.StatusOK)
	}
}

func TestFlakyWithFullRateAlwaysReturns500(t *testing.T) {
	srv := newTestServer()
	rec := doRequest(t, srv, http.MethodGet, "/flaky?rate=1")
	if rec.Code != http.StatusInternalServerError {
		t.Errorf("/flaky?rate=1 returned %d, want %d", rec.Code, http.StatusInternalServerError)
	}
}

func TestHealthzReturns200(t *testing.T) {
	srv := newTestServer()
	rec := doRequest(t, srv, http.MethodGet, "/healthz")
	if rec.Code != http.StatusOK {
		t.Errorf("/healthz returned %d, want %d", rec.Code, http.StatusOK)
	}
}

func TestHealthzDoesNotAffectStats(t *testing.T) {
	srv := newTestServer()
	doRequest(t, srv, http.MethodGet, "/healthz")
	snap := decodeStats(t, srv)
	if snap.Total.Received != 0 {
		t.Errorf("/healthz was recorded into stats: total.received = %d, want 0", snap.Total.Received)
	}
}

func TestStatsReflectsHitsAcrossEndpoints(t *testing.T) {
	srv := newTestServer()
	doRequest(t, srv, http.MethodGet, "/ok?c=cust-004")
	doRequest(t, srv, http.MethodGet, "/ok?c=cust-004")
	doRequest(t, srv, http.MethodGet, "/bad?c=cust-004")

	snap := decodeStats(t, srv)
	if snap.Total.Received != 3 {
		t.Errorf("total.received = %d, want 3", snap.Total.Received)
	}
	if snap.Total.ByStatus["200"] != 2 {
		t.Errorf("total.by_status[200] = %d, want 2", snap.Total.ByStatus["200"])
	}
	if snap.Total.ByStatus["400"] != 1 {
		t.Errorf("total.by_status[400] = %d, want 1", snap.Total.ByStatus["400"])
	}

	c, ok := snap.Customers["cust-004"]
	if !ok {
		t.Fatalf("customers map missing cust-004: %+v", snap.Customers)
	}
	if c.Received != 3 {
		t.Errorf("cust-004.received = %d, want 3", c.Received)
	}
	if c.ByStatus["200"] != 2 || c.ByStatus["400"] != 1 {
		t.Errorf("cust-004.by_status = %+v, want {200:2, 400:1}", c.ByStatus)
	}
}

func TestCustomerKeyedFromQueryParamC(t *testing.T) {
	srv := newTestServer()
	doRequest(t, srv, http.MethodGet, "/ok?c=cust-alpha")
	doRequest(t, srv, http.MethodGet, "/ok?c=cust-beta")

	snap := decodeStats(t, srv)
	if _, ok := snap.Customers["cust-alpha"]; !ok {
		t.Errorf("customers map missing cust-alpha: %+v", snap.Customers)
	}
	if _, ok := snap.Customers["cust-beta"]; !ok {
		t.Errorf("customers map missing cust-beta: %+v", snap.Customers)
	}
}

func TestFirstAndLastUnixMsAreSetAndMonotonic(t *testing.T) {
	srv := newTestServer()
	doRequest(t, srv, http.MethodGet, "/ok?c=cust-time")
	doRequest(t, srv, http.MethodGet, "/ok?c=cust-time")

	snap := decodeStats(t, srv)
	c, ok := snap.Customers["cust-time"]
	if !ok {
		t.Fatalf("customers map missing cust-time: %+v", snap.Customers)
	}
	if c.FirstUnixMs == 0 {
		t.Errorf("first_unix_ms = 0, want a set timestamp")
	}
	if c.LastUnixMs == 0 {
		t.Errorf("last_unix_ms = 0, want a set timestamp")
	}
	if c.LastUnixMs < c.FirstUnixMs {
		t.Errorf("last_unix_ms (%d) < first_unix_ms (%d)", c.LastUnixMs, c.FirstUnixMs)
	}
}

// --- negative: error paths return their status and are recorded ---

func TestErrReturns500(t *testing.T) {
	srv := newTestServer()
	rec := doRequest(t, srv, http.MethodGet, "/err")
	if rec.Code != http.StatusInternalServerError {
		t.Errorf("/err returned %d, want %d", rec.Code, http.StatusInternalServerError)
	}
}

func TestBadReturns400(t *testing.T) {
	srv := newTestServer()
	rec := doRequest(t, srv, http.MethodGet, "/bad")
	if rec.Code != http.StatusBadRequest {
		t.Errorf("/bad returned %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestErrAndBadAreRecordedUnderTheirStatusCodes(t *testing.T) {
	srv := newTestServer()
	doRequest(t, srv, http.MethodGet, "/err?c=cust-x")
	doRequest(t, srv, http.MethodGet, "/bad?c=cust-x")

	snap := decodeStats(t, srv)
	if snap.Total.ByStatus["500"] != 1 {
		t.Errorf("total.by_status[500] = %d, want 1", snap.Total.ByStatus["500"])
	}
	if snap.Total.ByStatus["400"] != 1 {
		t.Errorf("total.by_status[400] = %d, want 1", snap.Total.ByStatus["400"])
	}
}

// --- edge cases ---

func TestMissingCustomerParamDefaultsToUnknown(t *testing.T) {
	srv := newTestServer()
	doRequest(t, srv, http.MethodGet, "/ok")

	snap := decodeStats(t, srv)
	c, ok := snap.Customers["unknown"]
	if !ok {
		t.Fatalf("customers map missing \"unknown\": %+v", snap.Customers)
	}
	if c.Received != 1 {
		t.Errorf("unknown.received = %d, want 1", c.Received)
	}
}

func TestEmptyCustomerParamDefaultsToUnknown(t *testing.T) {
	srv := newTestServer()
	doRequest(t, srv, http.MethodGet, "/ok?c=")

	snap := decodeStats(t, srv)
	if _, ok := snap.Customers["unknown"]; !ok {
		t.Fatalf("customers map missing \"unknown\": %+v", snap.Customers)
	}
}

func TestResetZeroesStats(t *testing.T) {
	srv := newTestServer()
	doRequest(t, srv, http.MethodGet, "/ok?c=cust-004")
	doRequest(t, srv, http.MethodGet, "/err?c=cust-004")

	rec := doRequest(t, srv, http.MethodPost, "/reset")
	if rec.Code != http.StatusOK {
		t.Errorf("/reset returned %d, want %d", rec.Code, http.StatusOK)
	}

	snap := decodeStats(t, srv)
	if snap.Total.Received != 0 {
		t.Errorf("total.received after reset = %d, want 0", snap.Total.Received)
	}
	if len(snap.Total.ByStatus) != 0 {
		t.Errorf("total.by_status after reset = %+v, want empty", snap.Total.ByStatus)
	}
	if len(snap.Customers) != 0 {
		t.Errorf("customers after reset = %+v, want empty", snap.Customers)
	}
}

func TestConcurrentRequestsAreRaceCleanAndCountedCorrectly(t *testing.T) {
	srv := newTestServer()

	const workers = 50
	const perWorker = 20

	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func(id int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				doRequest(t, srv, http.MethodGet, "/ok?c=cust-concurrent")
			}
		}(w)
	}
	wg.Wait()

	snap := decodeStats(t, srv)
	want := workers * perWorker
	if snap.Total.Received != want {
		t.Errorf("total.received = %d, want %d", snap.Total.Received, want)
	}
	if snap.Total.ByStatus["200"] != want {
		t.Errorf("total.by_status[200] = %d, want %d", snap.Total.ByStatus["200"], want)
	}
	c, ok := snap.Customers["cust-concurrent"]
	if !ok {
		t.Fatalf("customers map missing cust-concurrent: %+v", snap.Customers)
	}
	if c.Received != want {
		t.Errorf("cust-concurrent.received = %d, want %d", c.Received, want)
	}
}

func TestConcurrentMixedEndpointsAreCountedCorrectly(t *testing.T) {
	srv := newTestServer()

	paths := []string{"/ok?c=mix", "/bad?c=mix", "/err?c=mix", "/flaky?c=mix&rate=0"}
	const rounds = 25

	var wg sync.WaitGroup
	for _, p := range paths {
		wg.Add(rounds)
		for i := 0; i < rounds; i++ {
			go func(path string) {
				defer wg.Done()
				doRequest(t, srv, http.MethodGet, path)
			}(p)
		}
	}
	wg.Wait()

	snap := decodeStats(t, srv)
	want := rounds * len(paths)
	if snap.Total.Received != want {
		t.Errorf("total.received = %d, want %d", snap.Total.Received, want)
	}
	// /ok and /flaky?rate=0 both yield 200; /bad yields 400; /err yields 500.
	if snap.Total.ByStatus["200"] != rounds*2 {
		t.Errorf("total.by_status[200] = %d, want %d", snap.Total.ByStatus["200"], rounds*2)
	}
	if snap.Total.ByStatus["400"] != rounds {
		t.Errorf("total.by_status[400] = %d, want %d", snap.Total.ByStatus["400"], rounds)
	}
	if snap.Total.ByStatus["500"] != rounds {
		t.Errorf("total.by_status[500] = %d, want %d", snap.Total.ByStatus["500"], rounds)
	}
}
