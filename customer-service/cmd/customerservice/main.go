// Command customerservice is the "customer service side": it owns the
// config/subscription store (its own pool over webhook_customers), a
// read-through cache with pause-on-refresh, the server-rendered UI, and the
// /api/config snapshot the event-handler pulls (CONTRACT.md §A).
package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/giantbeaver9/st6-practice/customer-service/internal/auth"
	"github.com/giantbeaver9/st6-practice/customer-service/internal/cache"
	"github.com/giantbeaver9/st6-practice/customer-service/internal/configapi"
	"github.com/giantbeaver9/st6-practice/customer-service/internal/store"
	"github.com/giantbeaver9/st6-practice/customer-service/internal/web"
)

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("[customer-service] ")

	addr := env("CS_ADDR", ":8080")
	if p := os.Getenv("PORT"); p != "" { // Railway (and most PaaS) inject PORT
		addr = ":" + p
	}
	storeKind := env("STORE", "memory")
	dsn := env("DATABASE_URL", "")
	ehURL := env("EVENT_HANDLER_URL", "http://localhost:8090")
	secret := env("SESSION_SECRET", "dev-secret-change-me")
	allowSelfRegister := envBool("ALLOW_SELF_REGISTER", true)
	mockReceiverURL := env("MOCK_RECEIVER_URL", "https://steadfast-cooperation-production-ebb4.up.railway.app")

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// --- persistence: its own pool over webhook_customers, isolated from the
	// event-handler's pool so the delivery firehose can't starve the UI. ---
	st, err := buildStore(ctx, storeKind, dsn)
	if err != nil {
		log.Fatalf("store init: %v", err)
	}
	defer st.Close()

	// --- read-through cache (pause-on-refresh, D-001) ---
	c, err := cache.New(ctx, st)
	if err != nil {
		log.Fatalf("cache init: %v", err)
	}

	sessions := auth.NewSessions([]byte(secret))
	ehClient := web.NewEHClient(ehURL, &http.Client{Timeout: 10 * time.Second})
	ui := web.NewServer(st, c, sessions, ehClient, allowSelfRegister, mockReceiverURL).Handler()
	api := configapi.NewHandler(c, st)

	// Config API under /api/ (consumed by the event-handler); UI under / .
	mux := http.NewServeMux()
	mux.Handle("/api/", api)
	mux.Handle("/", ui)

	srv := &http.Server{Addr: addr, Handler: mux}
	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()

	log.Printf("listening on %s (store=%s, self-register=%v)", addr, storeKind, allowSelfRegister)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("http server: %v", err)
	}
	log.Print("shut down cleanly")
}

// buildStore selects the persistence backend. memory is the dev/test path;
// postgres is the production path (its own pgxpool over webhook_customers).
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

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func envBool(k string, def bool) bool {
	switch os.Getenv(k) {
	case "1", "true", "TRUE", "yes":
		return true
	case "0", "false", "FALSE", "no":
		return false
	default:
		return def
	}
}
