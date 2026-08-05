// Command eventhandler is the delivery engine: it ingests events durably,
// routes them per-customer into an array of queues, and delivers them with one
// worker per queue, bounded backoff, and no-loss auto-disable. It also serves
// the publish + delivery-history HTTP API (CONTRACT.md §B).
package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/giantbeaver9/st6-practice/event-handler/internal/config"
	"github.com/giantbeaver9/st6-practice/event-handler/internal/deliver"
	"github.com/giantbeaver9/st6-practice/event-handler/internal/httpapi"
	"github.com/giantbeaver9/st6-practice/event-handler/internal/queue"
	"github.com/giantbeaver9/st6-practice/event-handler/internal/store"
)

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("[event-handler] ")

	addr := env("EH_ADDR", ":8090")
	if p := os.Getenv("PORT"); p != "" { // Railway (and most PaaS) inject PORT
		addr = ":" + p
	}
	storeKind := env("STORE", "memory")
	dsn := env("DATABASE_URL", "")
	csURL := env("CUSTOMER_SERVICE_URL", "http://localhost:8080")
	workers := envInt("EH_WORKERS", 5)
	backoff := parseBackoff(env("EH_BACKOFF", "3s,10s,30s,1m,2m"))
	refreshEvery := envDuration("EH_CONFIG_REFRESH", 5*time.Second)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// --- persistence (its own pool over webhook_events; isolated from the UI DB) ---
	st, err := buildStore(ctx, storeKind, dsn)
	if err != nil {
		log.Fatalf("store init: %v", err)
	}
	defer st.Close()

	// --- routing: array of queues keyed by customer ---
	router := queue.NewRouter()

	// Crash recovery: durably-stored but undelivered events are re-enqueued in
	// arrival order so a restart never loses in-flight work (no-loss guarantee).
	if pending, err := st.LoadPendingEvents(ctx); err != nil {
		log.Printf("warning: could not load pending events: %v", err)
	} else {
		for _, ev := range pending {
			router.Enqueue(ev.CustomerID, ev)
		}
		if len(pending) > 0 {
			log.Printf("re-enqueued %d pending event(s) on startup", len(pending))
		}
	}

	// --- config: pull the customer-service snapshot for late (delivery-time) filtering ---
	snap := config.NewSnapshot()
	cfg := config.NewClient(csURL, &http.Client{Timeout: 5 * time.Second}, snap)
	if err := cfg.Refresh(ctx); err != nil {
		log.Printf("warning: initial config refresh failed (will retry): %v", err)
	}
	go refreshLoop(ctx, cfg, refreshEvery)

	// --- delivery engine ---
	// Do NOT follow redirects: a 3xx from a receiver means the endpoint isn't
	// set up right, so it must count as a failed delivery (only 2xx is success)
	// and trigger backoff — not be chased to some other host.
	deliverClient := &http.Client{
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	disp := deliver.New(router, st, snap, cfg, deliverClient, backoff, workers)
	go disp.Run(ctx)
	log.Printf("delivery engine running: %d workers, backoff %v", workers, backoff)

	// --- HTTP API (publish + history); router satisfies httpapi.Enqueuer ---
	srv := &http.Server{Addr: addr, Handler: httpapi.New(st, router)}
	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()

	log.Printf("listening on %s (store=%s)", addr, storeKind)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("http server: %v", err)
	}
	log.Print("shut down cleanly")
}

// buildStore selects the persistence backend. memory is the dev/test path;
// postgres is the production path (its own pgxpool over webhook_events).
func buildStore(ctx context.Context, kind, dsn string) (store.Store, error) {
	switch kind {
	case "postgres":
		if dsn == "" {
			return nil, errors.New("STORE=postgres requires DATABASE_URL")
		}
		return store.NewPostgres(ctx, dsn)
	case "memory", "":
		return store.NewMemory(), nil
	default:
		return nil, errors.New("unknown STORE: " + kind)
	}
}

// refreshLoop re-reads the customer-service config on an interval (the PRD's
// end-of-pass cache read). A failed fetch keeps the last-good snapshot.
func refreshLoop(ctx context.Context, cfg *config.Client, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := cfg.Refresh(ctx); err != nil {
				log.Printf("config refresh failed (keeping last-good): %v", err)
			}
		}
	}
}

// parseBackoff turns "3s,10s,30s,1m,2m" into a duration schedule, skipping
// unparseable entries.
func parseBackoff(s string) []time.Duration {
	var out []time.Duration
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if d, err := time.ParseDuration(part); err == nil {
			out = append(out, d)
		}
	}
	return out
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func envInt(k string, def int) int {
	if v := os.Getenv(k); v != "" {
		var n int
		if _, err := fmtSscan(v, &n); err == nil {
			return n
		}
	}
	return def
}

func envDuration(k string, def time.Duration) time.Duration {
	if v := os.Getenv(k); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}

// fmtSscan is a tiny indirection so we don't import fmt just for one Sscan.
func fmtSscan(s string, n *int) (int, error) {
	val := 0
	sign := 1
	i := 0
	if len(s) > 0 && (s[0] == '+' || s[0] == '-') {
		if s[0] == '-' {
			sign = -1
		}
		i++
	}
	if i >= len(s) {
		return 0, errors.New("empty number")
	}
	for ; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, errors.New("not a number")
		}
		val = val*10 + int(s[i]-'0')
	}
	*n = val * sign
	return 1, nil
}
