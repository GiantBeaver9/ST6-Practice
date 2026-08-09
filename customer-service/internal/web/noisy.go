// Package web — noisy.go implements the in-browser Noisy-Neighbor Fairness
// Test: a portal-driven replica of the CLI seed + loadgen flow. It auto-creates
// a population of normal customers plus one noisy customer (each pointed at a
// mock receiver), floods the event-handler, and reports a live fairness verdict
// computed with the same math as loadgen/fairness.go.
//
// The fix for the "0 delivered" CLI run lives here: the run seeds the customers
// AND their endpoints before flooding and then waits out the event-handler's
// config poll (propagate phase), so events are matched to a live endpoint
// instead of being filtered.
package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/giantbeaver9/st6-practice/customer-service/internal/auth"
	"github.com/giantbeaver9/st6-practice/customer-service/internal/model"
)

// Fairness-run phases, in order. error is a terminal off-path phase.
const (
	noisyPhaseSeeding     = "seeding"
	noisyPhasePropagating = "propagating"
	noisyPhaseFlooding    = "flooding"
	noisyPhaseDraining    = "draining"
	noisyPhaseDone        = "done"
	noisyPhaseError       = "error"
)

// noisyFairFraction is the fixed fairness threshold (loadgen's default): the
// normal group's drain time must be <= this fraction of the noisy customer's
// drain time to PASS.
const noisyFairFraction = 0.5

// noisyRunTimeout bounds the whole detached run so a wedged event-handler or
// mock can never leave a goroutine running forever.
const noisyRunTimeout = 8 * time.Minute

// noisyFloodConcurrency caps how many publishes are in flight at once during
// the flood, so a large run does not open hundreds of sockets simultaneously.
const noisyFloodConcurrency = 16

// noisySeedPassword is the fixed password hashed once and reused for every
// auto-seeded customer (mirrors the seeder's -password default).
const noisySeedPassword = "pw"

// Input caps (defaults live in handleNoisyStart).
const (
	noisyMaxNormals      = 100
	noisyMaxNormalCnt    = 2000
	noisyMaxNoisyCnt     = 50000
	noisyDefaultNormal   = 30
	noisyDefaultNormCnt  = 50
	noisyDefaultNoisyCnt = 5000
)

// noisyRun is the in-memory state of one fairness run. phase, message, and
// result are guarded by Server.noisyMu; published is atomic.
type noisyRun struct {
	mockBase        string
	normalIDs       []string
	noisyID         string
	normalCount     int
	noisyCount      int
	eventType       string
	normalPublished int
	noisyPublished  int

	published atomic.Int64

	// Guarded by Server.noisyMu.
	phase   string
	message string
	result  noisyResult
}

// noisyResult holds the last computed verdict numbers for a run, so the status
// endpoint can return last-known values when a live /stats fetch fails.
type noisyResult struct {
	normalDelivered int
	noisyDelivered  int
	normalDrainMs   int64
	noisyDrainMs    int64
	verdict         string // PASS | OBSERVE | running
	haveVerdict     bool
}

// --- mock-receiver /stats shapes (mirror loadgen/fairness.go + docs/TESTING.md) ---

// noisyCustomerStats mirrors the per-customer object in the mock's GET /stats.
type noisyCustomerStats struct {
	Received    int   `json:"received"`
	FirstUnixMs int64 `json:"first_unix_ms"`
	LastUnixMs  int64 `json:"last_unix_ms"`
}

// noisyStats mirrors the full body of the mock's GET /stats.
type noisyStats struct {
	Total struct {
		Received int `json:"received"`
	} `json:"total"`
	Customers map[string]noisyCustomerStats `json:"customers"`
}

// noisyCustomerIDs returns the n normal customer ids <prefix>-000..<prefix>-(n-1),
// zero-padded to at least 3 digits (wider if n needs more). The prefix is the
// logged-in customer id so a run's seeded population is namespaced under the
// operator's login (e.g. "acme-000"). The zero-padding mirrors loadgen's
// normalCustomerIDs.
func noisyCustomerIDs(prefix string, n int) []string {
	if n <= 0 {
		return nil
	}
	width := len(fmt.Sprintf("%d", n-1))
	if width < 3 {
		width = 3
	}
	ids := make([]string, n)
	for i := 0; i < n; i++ {
		ids[i] = fmt.Sprintf("%s-%0*d", prefix, width, i)
	}
	return ids
}

// noisyDrainMs returns the wall-clock span in ms from the earliest FirstUnixMs
// to the latest LastUnixMs across the given customer stats, ignoring customers
// with no receipts. Ported from loadgen/fairness.go drainMs; never panics.
func noisyDrainMs(stats []noisyCustomerStats) int64 {
	var first, last int64
	haveAny := false
	for _, s := range stats {
		if s.Received == 0 {
			continue
		}
		if !haveAny || s.FirstUnixMs < first {
			first = s.FirstUnixMs
		}
		if !haveAny || s.LastUnixMs > last {
			last = s.LastUnixMs
		}
		haveAny = true
	}
	if !haveAny || last < first {
		return 0
	}
	return last - first
}

// noisyVerdict computes the fairness verdict from a mock /stats snapshot using
// the same math as loadgen's Verdict. It is pure and never panics or divides by
// zero: a customer absent from stats is treated as zero deliveries. verdict is
// "PASS" when the normal group drained within fairFraction of the noisy drain
// AND every published normal event was delivered; otherwise "OBSERVE".
func noisyVerdict(stats noisyStats, normalIDs []string, noisyID string, normalPublished int, fairFraction float64) noisyResult {
	normalStats := make([]noisyCustomerStats, 0, len(normalIDs))
	normalDelivered := 0
	for _, id := range normalIDs {
		cs := stats.Customers[id] // zero value if missing
		normalStats = append(normalStats, cs)
		normalDelivered += cs.Received
	}

	noisyCS := stats.Customers[noisyID] // zero value if missing

	normalDrain := noisyDrainMs(normalStats)
	noisyDrain := noisyDrainMs([]noisyCustomerStats{noisyCS})

	deliveredOK := normalDelivered == normalPublished

	var drainOK bool
	if noisyDrain == 0 {
		drainOK = normalDrain == 0
	} else {
		drainOK = float64(normalDrain) <= fairFraction*float64(noisyDrain)
	}

	verdict := "OBSERVE"
	if deliveredOK && drainOK {
		verdict = "PASS"
	}

	return noisyResult{
		normalDelivered: normalDelivered,
		noisyDelivered:  noisyCS.Received,
		normalDrainMs:   normalDrain,
		noisyDrainMs:    noisyDrain,
		verdict:         verdict,
		haveVerdict:     true,
	}
}

// handleNoisyStart validates the form, starts a detached fairness run, and
// returns immediately (POST /test/noisy/start). Only one run at a time: if a
// run is in flight (not done/error) it responds 409. Otherwise it responds
// 200 {"started":true}.
func (s *Server) handleNoisyStart(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}

	mockBase := strings.TrimRight(strings.TrimSpace(r.FormValue("mock_base")), "/")
	if mockBase == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "mock_base is required"})
		return
	}

	eventType := r.FormValue("event_type")
	if eventType == "" {
		eventType = "order.created"
	}
	if !model.ValidEventType(eventType) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid event_type"})
		return
	}

	normals := clampInt(r.FormValue("normals"), noisyDefaultNormal, 1, noisyMaxNormals)
	normalCount := clampInt(r.FormValue("normal_count"), noisyDefaultNormCnt, 1, noisyMaxNormalCnt)
	noisyCount := clampInt(r.FormValue("noisy_count"), noisyDefaultNoisyCnt, 1, noisyMaxNoisyCnt)

	// Namespace the seeded population under the logged-in customer id so a run's
	// customers/endpoints never collide with another operator's (or the generic
	// CLI seed's) ids.
	customerID := customerIDFromContext(r.Context())
	normalIDs := noisyCustomerIDs(customerID, normals)

	run := &noisyRun{
		mockBase:        mockBase,
		normalIDs:       normalIDs,
		noisyID:         customerID + "-noisy",
		normalCount:     normalCount,
		noisyCount:      noisyCount,
		eventType:       eventType,
		normalPublished: normals * normalCount,
		noisyPublished:  noisyCount,
		phase:           noisyPhaseSeeding,
		message:         "Seeding customers and endpoints…",
	}

	s.noisyMu.Lock()
	if cur := s.noisyRun; cur != nil && cur.phase != noisyPhaseDone && cur.phase != noisyPhaseError {
		curPhase := cur.phase
		s.noisyMu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": "a fairness test is already running",
			"phase": curPhase,
		})
		return
	}
	s.noisyRun = run
	s.noisyMu.Unlock()

	// Detach from the request context so the run survives the HTTP response.
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), noisyRunTimeout)
		defer cancel()
		s.runNoisy(ctx, run)
	}()

	writeJSON(w, http.StatusOK, map[string]any{"started": true})
}

// runNoisy executes the full detached fairness flow: seed → propagate → flood
// → drain → done. Any hard failure moves the run to the error phase.
func (s *Server) runNoisy(ctx context.Context, run *noisyRun) {
	// 1. Auto-seed customers + endpoints (the fix for all-filtered runs).
	hash, err := auth.HashPassword(noisySeedPassword)
	if err != nil {
		s.setNoisyPhase(run, noisyPhaseError, "hash password: "+err.Error())
		return
	}

	ids := append(append([]string{}, run.normalIDs...), run.noisyID)
	for _, id := range ids {
		if ctx.Err() != nil {
			s.setNoisyPhase(run, noisyPhaseError, "cancelled during seeding")
			return
		}
		if err := s.store.UpsertCustomer(ctx, id, hash); err != nil {
			s.setNoisyPhase(run, noisyPhaseError, "upsert customer "+id+": "+err.Error())
			return
		}
		ep := model.Endpoint{
			EventType:  run.eventType,
			Subscribed: true,
			URL:        run.mockBase + "/ok?c=" + url.QueryEscape(id),
			Deliver:    true,
		}
		if err := s.store.UpsertEndpoint(ctx, id, ep); err != nil {
			s.setNoisyPhase(run, noisyPhaseError, "upsert endpoint "+id+": "+err.Error())
			return
		}
	}
	if err := s.cache.Refresh(ctx); err != nil {
		s.setNoisyPhase(run, noisyPhaseError, "cache refresh: "+err.Error())
		return
	}

	// 2. Reset mock stats so the verdict is clean (soft-fail).
	s.resetMock(ctx, run.mockBase)

	// 3. Propagate: wait for the event-handler's config poll to pick up the
	//    seeded customers before flooding (prevents the all-filtered result).
	s.setNoisyPhase(run, noisyPhasePropagating, "Waiting for the event-handler to load the new config…")
	select {
	case <-ctx.Done():
		s.setNoisyPhase(run, noisyPhaseError, "cancelled during propagation")
		return
	case <-time.After(s.noisyPropagate):
	}

	// 4. Flood: noisy gets noisyCount, each normal gets normalCount.
	s.setNoisyPhase(run, noisyPhaseFlooding, "Publishing flood traffic…")
	s.floodNoisy(ctx, run)

	// 5. Drain: wait for delivery to settle, computing the verdict live.
	s.setNoisyPhase(run, noisyPhaseDraining, "Flood published — waiting for delivery to drain…")
	s.drainNoisy(ctx, run)

	s.setNoisyPhase(run, noisyPhaseDone, "Run complete.")
}

// floodNoisy publishes the flood traffic through EHClient.Publish with a bounded
// concurrency semaphore, incrementing the run's published counter on success.
func (s *Server) floodNoisy(ctx context.Context, run *noisyRun) {
	sem := make(chan struct{}, noisyFloodConcurrency)
	var wg sync.WaitGroup

	publishBatch := func(id string, count int) {
		for i := 0; i < count; i++ {
			if ctx.Err() != nil {
				return
			}
			wg.Add(1)
			sem <- struct{}{}
			go func(seq int) {
				defer wg.Done()
				defer func() { <-sem }()
				payload := json.RawMessage(fmt.Sprintf(`{"seq":%d}`, seq))
				if err := s.eh.Publish(ctx, id, run.eventType, payload); err == nil {
					run.published.Add(1)
				}
			}(i)
		}
	}

	publishBatch(run.noisyID, run.noisyCount)
	for _, id := range run.normalIDs {
		publishBatch(id, run.normalCount)
	}
	wg.Wait()
}

// drainNoisy polls the mock's /stats until the total received count stabilizes
// across two consecutive polls or the drain timeout elapses, storing the
// computed verdict on the run after each successful poll.
func (s *Server) drainNoisy(ctx context.Context, run *noisyRun) {
	deadline := time.Now().Add(s.noisyDrainTimeout)
	lastTotal := -1
	stable := 0

	for {
		stats, err := s.fetchMockStats(ctx, run.mockBase)
		if err == nil {
			res := noisyVerdict(stats, run.normalIDs, run.noisyID, run.normalPublished, noisyFairFraction)
			s.noisyMu.Lock()
			if s.noisyRun == run {
				run.result = res
			}
			s.noisyMu.Unlock()

			if stats.Total.Received == lastTotal {
				stable++
			} else {
				stable = 0
			}
			lastTotal = stats.Total.Received
		}

		if stable >= 2 || time.Now().After(deadline) || ctx.Err() != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(s.noisyDrainPoll):
		}
	}
}

// handleNoisyStatus returns the current run's phase, published progress, and a
// live fairness verdict computed from the mock's /stats (GET /test/noisy/status).
// A mock-fetch error returns the last-known numbers with a soft message and
// HTTP 200, so a transient mock hiccup never wedges the poller.
func (s *Server) handleNoisyStatus(w http.ResponseWriter, r *http.Request) {
	s.noisyMu.Lock()
	run := s.noisyRun
	s.noisyMu.Unlock()

	if run == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"phase":            "idle",
			"normal_published": 0,
			"noisy_published":  0,
			"published_so_far": 0,
			"normal_delivered": 0,
			"noisy_delivered":  0,
			"normal_drain_ms":  0,
			"noisy_drain_ms":   0,
			"fair_fraction":    noisyFairFraction,
			"verdict":          "running",
			"message":          "No fairness test has been started yet.",
		})
		return
	}

	s.noisyMu.Lock()
	phase := run.phase
	message := run.message
	last := run.result
	s.noisyMu.Unlock()

	res := last
	res.verdict = "running"
	if last.haveVerdict {
		res.verdict = last.verdict
	}

	// Once draining/done, compute a fresh verdict from the mock; on error fall
	// back to the last-known numbers with a soft note.
	if phase == noisyPhaseDraining || phase == noisyPhaseDone {
		if stats, err := s.fetchMockStats(r.Context(), run.mockBase); err == nil {
			res = noisyVerdict(stats, run.normalIDs, run.noisyID, run.normalPublished, noisyFairFraction)
			s.noisyMu.Lock()
			if s.noisyRun == run {
				run.result = res
			}
			s.noisyMu.Unlock()
		} else if last.haveVerdict {
			message = message + " (mock stats unavailable; showing last-known numbers)"
		} else {
			message = message + " (mock stats unavailable)"
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"phase":            phase,
		"normal_published": run.normalPublished,
		"noisy_published":  run.noisyPublished,
		"published_so_far": run.published.Load(),
		"normal_delivered": res.normalDelivered,
		"noisy_delivered":  res.noisyDelivered,
		"normal_drain_ms":  res.normalDrainMs,
		"noisy_drain_ms":   res.noisyDrainMs,
		"fair_fraction":    noisyFairFraction,
		"verdict":          res.verdict,
		"message":          message,
	})
}

// resetMock POSTs <base>/reset to clear the mock's stats; errors are ignored
// softly (a missing reset only means a dirtier baseline, not a failed run).
func (s *Server) resetMock(ctx context.Context, base string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/reset", nil)
	if err != nil {
		return
	}
	resp, err := s.noisyHTTP.Do(req)
	if err != nil {
		return
	}
	_ = resp.Body.Close()
}

// fetchMockStats GETs <base>/stats and decodes it into a noisyStats.
func (s *Server) fetchMockStats(ctx context.Context, base string) (noisyStats, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/stats", nil)
	if err != nil {
		return noisyStats{}, err
	}
	resp, err := s.noisyHTTP.Do(req)
	if err != nil {
		return noisyStats{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return noisyStats{}, fmt.Errorf("mock GET /stats: status %d", resp.StatusCode)
	}
	var out noisyStats
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return noisyStats{}, err
	}
	return out, nil
}

// setNoisyPhase updates the run's phase and message under the lock, but only if
// it is still the current run (a newer start supersedes it).
func (s *Server) setNoisyPhase(run *noisyRun, phase, message string) {
	s.noisyMu.Lock()
	defer s.noisyMu.Unlock()
	if s.noisyRun == run {
		run.phase = phase
		run.message = message
	}
}

// clampInt parses raw as an int, falling back to def when empty/unparseable,
// then clamps the result into [min, max].
func clampInt(raw string, def, min, max int) int {
	v := def
	if t := strings.TrimSpace(raw); t != "" {
		if n, err := strconv.Atoi(t); err == nil {
			v = n
		}
	}
	if v < min {
		v = min
	}
	if v > max {
		v = max
	}
	return v
}
