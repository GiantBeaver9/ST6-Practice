// Command mock-receiver is a single deployable HTTP service that stands in
// for a customer webhook endpoint under test. Its behavior is selected by
// path so one instance can cover every delivery scenario exercised by the
// seeder and load generator (see docs/TESTING.md §1):
//
//	/ok     -> 200
//	/bad    -> 400
//	/err    -> 500
//	/slow   -> 200 after a delay (?ms= or SLOW_MS env, default 2000ms)
//	/flaky  -> 500 with probability ?rate= (default 0.3), else 200
//	/stats  -> GET  JSON snapshot of recorded requests
//	/reset  -> POST clears recorded stats
//	/healthz-> GET  200, for platform liveness checks
//
// Every request to a behavior endpoint is recorded into a thread-safe stats
// structure keyed by the "c" query parameter (customer id; "unknown" if
// absent), tracking totals, per-status counts, and per-customer first/last
// receipt timestamps.
package main

import (
	"encoding/json"
	"log"
	"math/rand"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"
)

// defaultAddr is used when neither $PORT nor $MOCK_ADDR is set.
const defaultAddr = ":9099"

// defaultSlowMs is the delay used by /slow when neither ?ms= nor $SLOW_MS is set.
const defaultSlowMs = 2000

// defaultFlakyRate is the failure probability used by /flaky when ?rate= is absent.
const defaultFlakyRate = 0.3

// rng is a package-level random source for /flaky, seeded from wall-clock
// time at startup. It is guarded by rngMu so concurrent handlers can share
// it safely; deterministic seeding (e.g. via an env var) was not required by
// the spec and is intentionally omitted.
var (
	rngMu sync.Mutex
	rng   = rand.New(rand.NewSource(time.Now().UnixNano()))
)

// flakyFloat64 returns a random float64 in [0,1) from the shared rng in a
// concurrency-safe way.
func flakyFloat64() float64 {
	rngMu.Lock()
	defer rngMu.Unlock()
	return rng.Float64()
}

// statusCounts maps an HTTP status code (as its decimal string, matching the
// JSON shape in docs/TESTING.md §1) to the number of times it was recorded.
type statusCounts map[string]int

// customerStats holds the recorded activity for a single customer id.
type customerStats struct {
	Received    int          `json:"received"`
	ByStatus    statusCounts `json:"by_status"`
	FirstUnixMs int64        `json:"first_unix_ms"`
	LastUnixMs  int64        `json:"last_unix_ms"`
}

// totalStats holds the aggregate activity across all customers.
type totalStats struct {
	Received int          `json:"received"`
	ByStatus statusCounts `json:"by_status"`
}

// statsSnapshot is the exact JSON shape returned by GET /stats, per
// docs/TESTING.md §1.
type statsSnapshot struct {
	Total     totalStats                `json:"total"`
	Customers map[string]*customerStats `json:"customers"`
}

// stats is the thread-safe recorder of all requests received by the
// behavior endpoints. Zero value is ready to use.
type stats struct {
	mu        sync.Mutex
	total     totalStats
	customers map[string]*customerStats
}

// newStats returns an empty, ready-to-use stats recorder.
func newStats() *stats {
	return &stats{
		total:     totalStats{ByStatus: statusCounts{}},
		customers: map[string]*customerStats{},
	}
}

// record logs one request for customer id at the given HTTP status code,
// stamping the receipt time as now. It is safe for concurrent use.
func (s *stats) record(customerID string, status int, now time.Time) {
	code := strconv.Itoa(status)
	nowMs := now.UnixMilli()

	s.mu.Lock()
	defer s.mu.Unlock()

	s.total.Received++
	s.total.ByStatus[code]++

	c, ok := s.customers[customerID]
	if !ok {
		c = &customerStats{ByStatus: statusCounts{}, FirstUnixMs: nowMs}
		s.customers[customerID] = c
	}
	c.Received++
	c.ByStatus[code]++
	c.LastUnixMs = nowMs
}

// snapshot returns a deep copy of the current stats, safe to serialize
// outside the lock.
func (s *stats) snapshot() statsSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := statsSnapshot{
		Total:     totalStats{Received: s.total.Received, ByStatus: statusCounts{}},
		Customers: make(map[string]*customerStats, len(s.customers)),
	}
	for code, n := range s.total.ByStatus {
		out.Total.ByStatus[code] = n
	}
	for id, c := range s.customers {
		cc := &customerStats{
			Received:    c.Received,
			ByStatus:    statusCounts{},
			FirstUnixMs: c.FirstUnixMs,
			LastUnixMs:  c.LastUnixMs,
		}
		for code, n := range c.ByStatus {
			cc.ByStatus[code] = n
		}
		out.Customers[id] = cc
	}
	return out
}

// reset clears all recorded stats.
func (s *stats) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.total = totalStats{ByStatus: statusCounts{}}
	s.customers = map[string]*customerStats{}
}

// customerID extracts the customer id from the "c" query parameter,
// defaulting to "unknown" when absent or empty.
func customerID(r *http.Request) string {
	c := r.URL.Query().Get("c")
	if c == "" {
		return "unknown"
	}
	return c
}

// server bundles the stats recorder and configuration needed by the HTTP
// handlers.
type server struct {
	stats       *stats
	defaultSlow time.Duration
}

// writeStatus writes status with no body, then records the request against
// the stats recorder for the customer derived from the request.
func (srv *server) writeStatus(w http.ResponseWriter, r *http.Request, status int) {
	w.WriteHeader(status)
	srv.stats.record(customerID(r), status, time.Now())
}

// handleOK implements GET /ok -> 200.
func (srv *server) handleOK(w http.ResponseWriter, r *http.Request) {
	srv.writeStatus(w, r, http.StatusOK)
}

// handleBad implements GET /bad -> 400.
func (srv *server) handleBad(w http.ResponseWriter, r *http.Request) {
	srv.writeStatus(w, r, http.StatusBadRequest)
}

// handleErr implements GET /err -> 500.
func (srv *server) handleErr(w http.ResponseWriter, r *http.Request) {
	srv.writeStatus(w, r, http.StatusInternalServerError)
}

// handleSlow implements GET /slow -> 200 after a delay taken from ?ms=,
// falling back to the server's configured default (SLOW_MS env or 2000ms).
func (srv *server) handleSlow(w http.ResponseWriter, r *http.Request) {
	delay := srv.defaultSlow
	if msStr := r.URL.Query().Get("ms"); msStr != "" {
		if ms, err := strconv.Atoi(msStr); err == nil && ms >= 0 {
			delay = time.Duration(ms) * time.Millisecond
		}
	}
	if delay > 0 {
		time.Sleep(delay)
	}
	srv.writeStatus(w, r, http.StatusOK)
}

// handleFlaky implements GET /flaky -> 500 with probability ?rate= (default
// 0.3), else 200.
func (srv *server) handleFlaky(w http.ResponseWriter, r *http.Request) {
	rate := defaultFlakyRate
	if rateStr := r.URL.Query().Get("rate"); rateStr != "" {
		if v, err := strconv.ParseFloat(rateStr, 64); err == nil && v >= 0 && v <= 1 {
			rate = v
		}
	}
	status := http.StatusOK
	if flakyFloat64() < rate {
		status = http.StatusInternalServerError
	}
	srv.writeStatus(w, r, status)
}

// handleStats implements GET /stats, returning the JSON shape documented in
// docs/TESTING.md §1.
func (srv *server) handleStats(w http.ResponseWriter, r *http.Request) {
	snap := srv.stats.snapshot()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(snap); err != nil {
		log.Printf("mock-receiver: failed to encode /stats response: %v", err)
	}
}

// handleReset implements POST /reset, clearing all recorded stats.
func (srv *server) handleReset(w http.ResponseWriter, r *http.Request) {
	srv.stats.reset()
	w.WriteHeader(http.StatusOK)
}

// handleHealthz implements GET /healthz -> 200. It intentionally does not
// touch the stats recorder so it never pollutes /stats.
func (srv *server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
}

// newMux builds the HTTP routing table for srv.
func (srv *server) newMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/ok", srv.handleOK)
	mux.HandleFunc("/bad", srv.handleBad)
	mux.HandleFunc("/err", srv.handleErr)
	mux.HandleFunc("/slow", srv.handleSlow)
	mux.HandleFunc("/flaky", srv.handleFlaky)
	mux.HandleFunc("/stats", srv.handleStats)
	mux.HandleFunc("/reset", srv.handleReset)
	mux.HandleFunc("/healthz", srv.handleHealthz)
	return mux
}

// listenAddr resolves the address to listen on: $PORT (as ":<port>") if set,
// else $MOCK_ADDR if set, else defaultAddr.
func listenAddr() string {
	if port := os.Getenv("PORT"); port != "" {
		return ":" + port
	}
	if addr := os.Getenv("MOCK_ADDR"); addr != "" {
		return addr
	}
	return defaultAddr
}

// slowDefaultFromEnv resolves the default /slow delay: $SLOW_MS if set and
// valid, else defaultSlowMs.
func slowDefaultFromEnv() time.Duration {
	if msStr := os.Getenv("SLOW_MS"); msStr != "" {
		if ms, err := strconv.Atoi(msStr); err == nil && ms >= 0 {
			return time.Duration(ms) * time.Millisecond
		}
	}
	return time.Duration(defaultSlowMs) * time.Millisecond
}

func main() {
	srv := &server{
		stats:       newStats(),
		defaultSlow: slowDefaultFromEnv(),
	}
	addr := listenAddr()
	log.Printf("mock-receiver: listening on %s", addr)
	if err := http.ListenAndServe(addr, srv.newMux()); err != nil {
		log.Fatalf("mock-receiver: server failed: %v", err)
	}
}
