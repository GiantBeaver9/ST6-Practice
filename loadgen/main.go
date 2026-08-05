// Command loadgen drives the event-handler with synthetic publish traffic
// and prints a noisy-neighbor fairness verdict, per docs/TESTING.md §3.
//
// It resets the mock-receiver, publishes events for a configurable customer
// population (uniform / noisy / slow-neighbor mode) through a bounded
// worker pool, polls the mock-receiver's /stats until delivery drains or a
// timeout elapses, then computes and prints a Report (see fairness.go).
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"sync"
	"time"
)

// Config holds every loadgen CLI flag.
type Config struct {
	EventHandlerURL string
	MockURL         string
	Mode            string // uniform | noisy | slow-neighbor
	Customers       int
	NoisyID         string
	EventType       string
	NormalCount     int
	NoisyCount      int
	Concurrency     int
	Timeout         time.Duration
	FairFraction    float64
}

const (
	modeUniform      = "uniform"
	modeNoisy        = "noisy"
	modeSlowNeighbor = "slow-neighbor"
)

// parseFlags parses CLI flags from args (typically os.Args[1:]) into a
// Config, using the defaults from docs/TESTING.md §3.
func parseFlags(args []string) (Config, error) {
	fs := flag.NewFlagSet("loadgen", flag.ContinueOnError)

	cfg := Config{}
	fs.StringVar(&cfg.EventHandlerURL, "event-handler-url", "", "base URL of the event-handler service")
	fs.StringVar(&cfg.MockURL, "mock-url", "", "base URL of the mock-receiver service")
	fs.StringVar(&cfg.Mode, "mode", modeUniform, "load mode: uniform|noisy|slow-neighbor")
	fs.IntVar(&cfg.Customers, "customers", 0, "number of normal customers (must match what was seeded)")
	fs.StringVar(&cfg.NoisyID, "noisy-id", "noisy", "customer id of the noisy neighbor")
	fs.StringVar(&cfg.EventType, "event-type", "order.created", "event type to publish")
	fs.IntVar(&cfg.NormalCount, "normal-count", 50, "events published per normal customer")
	fs.IntVar(&cfg.NoisyCount, "noisy-count", 5000, "events published by the noisy customer (noisy/slow-neighbor modes)")
	fs.IntVar(&cfg.Concurrency, "concurrency", 32, "number of concurrent publish workers")
	fs.DurationVar(&cfg.Timeout, "timeout", 60*time.Second, "max time to wait for delivery to drain")
	fs.Float64Var(&cfg.FairFraction, "fair-fraction", 0.5, "normal drain time must be <= this fraction of noisy drain time to pass")

	if err := fs.Parse(args); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// normalCustomerIDs returns the n normal customer ids cust-000..cust-(n-1),
// zero-padded to at least 3 digits (wider if n itself needs more digits).
func normalCustomerIDs(n int) []string {
	if n <= 0 {
		return nil
	}
	width := len(fmt.Sprintf("%d", n-1))
	if width < 3 {
		width = 3
	}
	ids := make([]string, n)
	for i := 0; i < n; i++ {
		ids[i] = fmt.Sprintf("cust-%0*d", width, i)
	}
	return ids
}

// publishJob is one unit of publish work: send `count` events for
// `customerID` starting at sequence 0.
type publishJob struct {
	CustomerID string
	Count      int
}

// buildJobs constructs the per-mode publish job list: one job per normal
// customer (cfg.NormalCount events each) plus one job for the noisy
// customer, whose count depends on the mode.
func buildJobs(cfg Config, normalIDs []string) []publishJob {
	jobs := make([]publishJob, 0, len(normalIDs)+1)
	for _, id := range normalIDs {
		jobs = append(jobs, publishJob{CustomerID: id, Count: cfg.NormalCount})
	}

	noisyCount := cfg.NoisyCount
	if cfg.Mode == modeUniform {
		noisyCount = cfg.NormalCount
	}
	jobs = append(jobs, publishJob{CustomerID: cfg.NoisyID, Count: noisyCount})

	return jobs
}

// publishEventPayload is the payload object nested in a publish request
// body, per docs/TESTING.md §3.
type publishEventPayload struct {
	Seq        int   `json:"seq"`
	SentUnixMs int64 `json:"sent_unix_ms"`
}

// publishRequest is the JSON body posted to {event-handler-url}/publish.
type publishRequest struct {
	CustomerID string              `json:"customer_id"`
	EventType  string              `json:"event_type"`
	Payload    publishEventPayload `json:"payload"`
}

// publishResponse is the JSON body the event-handler returns from
// /publish; loadgen only needs to drain it, but decodes it for logging.
type publishResponse struct {
	EventID string `json:"event_id"`
	Deduped bool   `json:"deduped"`
}

// publishOne sends a single publish request and returns an error if the
// request failed or the event-handler responded with a non-2xx status.
func publishOne(client *http.Client, baseURL, eventType, customerID string, seq int) error {
	body := publishRequest{
		CustomerID: customerID,
		EventType:  eventType,
		Payload: publishEventPayload{
			Seq:        seq,
			SentUnixMs: time.Now().UnixMilli(),
		},
	}
	buf, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("marshal publish request: %w", err)
	}

	req, err := http.NewRequest(http.MethodPost, baseURL+"/publish", bytes.NewReader(buf))
	if err != nil {
		return fmt.Errorf("build publish request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("publish request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("publish returned status %d", resp.StatusCode)
	}

	var pr publishResponse
	_ = json.NewDecoder(resp.Body).Decode(&pr) // best-effort; not required for loadgen's own logic
	return nil
}

// runPublishers fans jobs out over a bounded worker pool of size
// concurrency, each worker pulling individual (customerID, seq) units of
// work off a shared channel and POSTing them to {baseURL}/publish. It
// returns the total number of successful publishes and the number of
// errors encountered (logged but not fatal — a load generator should keep
// pushing load rather than abort on isolated failures).
func runPublishers(client *http.Client, baseURL, eventType string, jobs []publishJob, concurrency int, logger *log.Logger) (succeeded int, failed int) {
	if concurrency < 1 {
		concurrency = 1
	}

	type unit struct {
		customerID string
		seq        int
	}

	units := make(chan unit)
	go func() {
		defer close(units)
		for _, j := range jobs {
			for seq := 0; seq < j.Count; seq++ {
				units <- unit{customerID: j.CustomerID, seq: seq}
			}
		}
	}()

	var mu sync.Mutex
	var wg sync.WaitGroup
	for w := 0; w < concurrency; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for u := range units {
				err := publishOne(client, baseURL, eventType, u.customerID, u.seq)
				mu.Lock()
				if err != nil {
					failed++
					if logger != nil {
						logger.Printf("publish failed for %s seq=%d: %v", u.customerID, u.seq, err)
					}
				} else {
					succeeded++
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	return succeeded, failed
}

// resetMock POSTs {mockURL}/reset to clear the mock-receiver's stats.
func resetMock(client *http.Client, mockURL string) error {
	resp, err := client.Post(mockURL+"/reset", "application/octet-stream", nil)
	if err != nil {
		return fmt.Errorf("reset request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("reset returned status %d", resp.StatusCode)
	}
	return nil
}

// fetchStats GETs {mockURL}/stats and decodes the response into a Stats.
func fetchStats(client *http.Client, mockURL string) (Stats, error) {
	resp, err := client.Get(mockURL + "/stats")
	if err != nil {
		return Stats{}, fmt.Errorf("stats request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Stats{}, fmt.Errorf("stats returned status %d", resp.StatusCode)
	}
	var s Stats
	if err := json.NewDecoder(resp.Body).Decode(&s); err != nil {
		return Stats{}, fmt.Errorf("decode stats: %w", err)
	}
	return s, nil
}

// waitForDrain polls {mockURL}/stats every pollInterval until the total
// received count stops increasing across two consecutive polls, or until
// timeout elapses — whichever comes first. It always returns the last
// successfully fetched Stats (zero value if every poll failed) and never
// blocks past timeout.
func waitForDrain(client *http.Client, mockURL string, timeout, pollInterval time.Duration) Stats {
	deadline := time.Now().Add(timeout)

	var last Stats
	lastTotal := -1
	stableCount := 0

	for {
		s, err := fetchStats(client, mockURL)
		if err == nil {
			last = s
			if s.Total.Received == lastTotal {
				stableCount++
			} else {
				stableCount = 0
			}
			lastTotal = s.Total.Received
		}

		if stableCount >= 2 {
			return last
		}
		if time.Now().After(deadline) {
			return last
		}
		time.Sleep(pollInterval)
	}
}

// run executes the full loadgen flow (reset, publish, drain, verdict)
// against the given Config and http.Client, writing the report table to
// out. pollInterval controls how often /stats is polled while draining
// (500ms in production; tests pass a smaller value to run fast). It
// returns the computed Report plus the first hard error encountered (a
// failed /reset), if any — publish/stats hiccups are tolerated and folded
// into the Report rather than aborting the run.
func run(cfg Config, client *http.Client, out io.Writer, pollInterval time.Duration) (Report, error) {
	logger := log.New(out, "", 0)

	if err := resetMock(client, cfg.MockURL); err != nil {
		return Report{}, fmt.Errorf("reset mock-receiver: %w", err)
	}

	normalIDs := normalCustomerIDs(cfg.Customers)
	jobs := buildJobs(cfg, normalIDs)

	succeeded, failed := runPublishers(client, cfg.EventHandlerURL, cfg.EventType, jobs, cfg.Concurrency, logger)
	logger.Printf("published %d events (%d failed)", succeeded, failed)

	stats := waitForDrain(client, cfg.MockURL, cfg.Timeout, pollInterval)

	report := Verdict(stats, normalIDs, cfg.NoisyID, cfg.NormalCount, cfg.FairFraction)
	fmt.Fprint(out, report.String())

	return report, nil
}

func main() {
	cfg, err := parseFlags(os.Args[1:])
	if err != nil {
		os.Exit(2)
	}

	client := &http.Client{Timeout: 30 * time.Second}
	if _, err := run(cfg, client, os.Stdout, 500*time.Millisecond); err != nil {
		fmt.Fprintln(os.Stderr, "loadgen: "+err.Error())
		os.Exit(1)
	}
}
