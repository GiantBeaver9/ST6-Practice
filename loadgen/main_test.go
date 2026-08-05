package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestNormalCustomerIDs_ZeroPadsToAtLeastThreeDigits pins the id-generation
// scheme: cust-000..cust-(n-1), zero-padded to at least 3 digits.
func TestNormalCustomerIDs_ZeroPadsToAtLeastThreeDigits(t *testing.T) {
	got := normalCustomerIDs(3)
	want := []string{"cust-000", "cust-001", "cust-002"}
	if len(got) != len(want) {
		t.Fatalf("normalCustomerIDs(3) = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("normalCustomerIDs(3)[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

// TestNormalCustomerIDs_ZeroCustomersReturnsEmpty ensures the edge case of
// zero (or negative) customers never panics and yields no ids.
func TestNormalCustomerIDs_ZeroCustomersReturnsEmpty(t *testing.T) {
	if got := normalCustomerIDs(0); len(got) != 0 {
		t.Errorf("normalCustomerIDs(0) = %v, want empty", got)
	}
	if got := normalCustomerIDs(-1); len(got) != 0 {
		t.Errorf("normalCustomerIDs(-1) = %v, want empty", got)
	}
}

// TestBuildJobs_UniformModeIncludesNoisyAtNormalCount pins that in uniform
// mode, the noisy customer's job uses -normal-count, not -noisy-count.
func TestBuildJobs_UniformModeIncludesNoisyAtNormalCount(t *testing.T) {
	cfg := Config{Mode: modeUniform, NoisyID: "noisy", NormalCount: 50, NoisyCount: 5000}
	normalIDs := []string{"cust-000", "cust-001"}

	jobs := buildJobs(cfg, normalIDs)

	if len(jobs) != 3 {
		t.Fatalf("len(jobs) = %d, want 3", len(jobs))
	}
	for _, j := range jobs[:2] {
		if j.Count != 50 {
			t.Errorf("normal job %+v count = %d, want 50", j, j.Count)
		}
	}
	noisyJob := jobs[2]
	if noisyJob.CustomerID != "noisy" || noisyJob.Count != 50 {
		t.Errorf("noisy job = %+v, want {noisy 50}", noisyJob)
	}
}

// TestBuildJobs_NoisyModeUsesNoisyCount pins that in noisy mode, the noisy
// customer's job uses -noisy-count.
func TestBuildJobs_NoisyModeUsesNoisyCount(t *testing.T) {
	cfg := Config{Mode: modeNoisy, NoisyID: "noisy", NormalCount: 50, NoisyCount: 5000}
	normalIDs := []string{"cust-000"}

	jobs := buildJobs(cfg, normalIDs)

	noisyJob := jobs[len(jobs)-1]
	if noisyJob.CustomerID != "noisy" || noisyJob.Count != 5000 {
		t.Errorf("noisy job = %+v, want {noisy 5000}", noisyJob)
	}
}

// fakeEventHandler returns an httptest.Server stubbing POST /publish: it
// records the number of publish calls received into count and feeds the
// per-customer receipt into fm (so the paired fake mock-receiver's /stats
// reflects real publish traffic), always responding 200 with
// {"event_id":..,"deduped":false}.
func fakeEventHandler(t *testing.T, count *int64, fm *fakeMock) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/publish" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		var req publishRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		atomic.AddInt64(count, 1)
		fm.record(req.CustomerID)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(publishResponse{EventID: "evt", Deduped: false})
	}))
}

// fakeMock returns an httptest.Server stubbing POST /reset and GET /stats
// for the mock-receiver. Its /stats view mirrors the publishes recorded
// against the shared counters, using a per-customer received/first/last
// tracker so it looks enough like the real mock-receiver for waitForDrain
// and Verdict to operate on.
type fakeMock struct {
	mu        sync.Mutex
	customers map[string]*CustomerStats
	total     int
}

func newFakeMock() *fakeMock {
	return &fakeMock{customers: map[string]*CustomerStats{}}
}

func (m *fakeMock) record(customerID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now().UnixMilli()
	cs, ok := m.customers[customerID]
	if !ok {
		cs = &CustomerStats{FirstUnixMs: now}
		m.customers[customerID] = cs
	}
	cs.Received++
	cs.LastUnixMs = now
	m.total++
}

func (m *fakeMock) server(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/reset" && r.Method == http.MethodPost:
			m.mu.Lock()
			m.customers = map[string]*CustomerStats{}
			m.total = 0
			m.mu.Unlock()
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/stats" && r.Method == http.MethodGet:
			m.mu.Lock()
			out := Stats{Total: TotalStats{Received: m.total}, Customers: map[string]CustomerStats{}}
			for id, cs := range m.customers {
				out.Customers[id] = *cs
			}
			m.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(out)
		default:
			http.NotFound(w, r)
		}
	}))
}

// TestRun_UniformModePublishesExpectedCountAndProducesReport runs a tiny
// end-to-end uniform-mode load against stubbed event-handler and
// mock-receiver servers, asserting the expected number of /publish calls
// happened and that run() returns a Report without error.
func TestRun_UniformModePublishesExpectedCountAndProducesReport(t *testing.T) {
	var publishCount int64
	fm := newFakeMock()
	eh := fakeEventHandler(t, &publishCount, fm)
	defer eh.Close()

	mock := fm.server(t)
	defer mock.Close()

	cfg := Config{
		EventHandlerURL: eh.URL,
		MockURL:         mock.URL,
		Mode:            modeUniform,
		Customers:       3,
		NoisyID:         "noisy",
		EventType:       "order.created",
		NormalCount:     5,
		NoisyCount:      500,
		Concurrency:     4,
		Timeout:         5 * time.Second,
		FairFraction:    0.5,
	}

	var out strings.Builder
	report, err := run(cfg, http.DefaultClient, &out, 20*time.Millisecond)
	if err != nil {
		t.Fatalf("run() returned error: %v", err)
	}

	// uniform mode: 3 normal customers + noisy, each publishing
	// NormalCount(5) events => 4 * 5 = 20.
	wantPublishes := int64(20)
	if got := atomic.LoadInt64(&publishCount); got != wantPublishes {
		t.Errorf("publish count = %d, want %d", got, wantPublishes)
	}

	if report.NormalPublished != 15 { // 3 customers * 5 events
		t.Errorf("report.NormalPublished = %d, want 15", report.NormalPublished)
	}
	if report.NormalDelivered != 15 {
		t.Errorf("report.NormalDelivered = %d, want 15", report.NormalDelivered)
	}

	if !strings.Contains(out.String(), "FAIRNESS:") {
		t.Errorf("expected printed output to contain a FAIRNESS verdict line, got %q", out.String())
	}
}

// TestRun_ResetFailureReturnsError ensures a failing /reset call surfaces
// as an error from run() rather than silently proceeding.
func TestRun_ResetFailureReturnsError(t *testing.T) {
	badMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer badMock.Close()

	cfg := Config{
		EventHandlerURL: "http://127.0.0.1:0", // unused, reset fails first
		MockURL:         badMock.URL,
		Mode:            modeUniform,
		Customers:       1,
		NoisyID:         "noisy",
		NormalCount:     1,
		NoisyCount:      1,
		Concurrency:     1,
		Timeout:         time.Second,
		FairFraction:    0.5,
	}

	var out strings.Builder
	_, err := run(cfg, http.DefaultClient, &out, 10*time.Millisecond)
	if err == nil {
		t.Fatalf("expected error when /reset fails, got nil")
	}
}

// TestParseFlags_DefaultsMatchSpec pins the documented flag defaults from
// docs/TESTING.md §3.
func TestParseFlags_DefaultsMatchSpec(t *testing.T) {
	cfg, err := parseFlags([]string{
		"-event-handler-url", "http://eh",
		"-mock-url", "http://mock",
	})
	if err != nil {
		t.Fatalf("parseFlags returned error: %v", err)
	}

	if cfg.Mode != modeUniform {
		t.Errorf("Mode = %q, want %q", cfg.Mode, modeUniform)
	}
	if cfg.NoisyID != "noisy" {
		t.Errorf("NoisyID = %q, want noisy", cfg.NoisyID)
	}
	if cfg.EventType != "order.created" {
		t.Errorf("EventType = %q, want order.created", cfg.EventType)
	}
	if cfg.NormalCount != 50 {
		t.Errorf("NormalCount = %d, want 50", cfg.NormalCount)
	}
	if cfg.NoisyCount != 5000 {
		t.Errorf("NoisyCount = %d, want 5000", cfg.NoisyCount)
	}
	if cfg.Concurrency != 32 {
		t.Errorf("Concurrency = %d, want 32", cfg.Concurrency)
	}
	if cfg.Timeout != 60*time.Second {
		t.Errorf("Timeout = %v, want 60s", cfg.Timeout)
	}
	if cfg.FairFraction != 0.5 {
		t.Errorf("FairFraction = %v, want 0.5", cfg.FairFraction)
	}
}
