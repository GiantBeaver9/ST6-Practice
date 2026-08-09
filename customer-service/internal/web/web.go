// Package web is the server-rendered UI for the customer-service
// (CONTRACT.md §A.4, D-010): login/self-register, the per-customer endpoint
// matrix dashboard, and the event-handler history/drill-down views. UI
// polish is deliberately deprioritized (D-010) in favor of the delivery
// architecture; the pages here are plain html/template over Go's stdlib
// ServeMux.
package web

import (
	"context"
	"embed"
	"html/template"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/giantbeaver9/st6-practice/customer-service/internal/auth"
	"github.com/giantbeaver9/st6-practice/customer-service/internal/cache"
	"github.com/giantbeaver9/st6-practice/customer-service/internal/store"
)

// templateFS embeds the html/template sources for every page this server
// renders (login, dashboard, event history, event drill-down).
//
//go:embed templates/*.html
var templateFS embed.FS

// Server is the server-rendered UI over the customer-service's store, cache,
// and session auth, plus an EHClient for the event-handler's read/publish
// API (CONTRACT.md §A.4).
type Server struct {
	store             store.Store
	cache             *cache.Cache
	sessions          *auth.Sessions
	eh                *EHClient
	allowSelfRegister bool
	tmpl              *template.Template

	// mockBase is the default mock-receiver base URL pre-filled into the
	// delivery-test forms (configurable via MOCK_RECEIVER_URL). Stored with any
	// trailing slash trimmed so callers can safely append "/ok?c=…" etc.
	mockBase string

	// Noisy-neighbor fairness test state. noisyMu guards noisyRun (the single
	// in-flight run; a new start replaces it) and the run's phase/message/result
	// fields. The published counter on the run is atomic and updated without the
	// lock by the flood goroutines.
	noisyMu  sync.Mutex
	noisyRun *noisyRun

	// noisyHTTP is the client used to POST /reset and GET /stats on the mock
	// receiver during a fairness run. noisyPropagate is how long to wait after
	// seeding so the event-handler's config poll picks up the new customers
	// before flooding. noisyDrainTimeout/noisyDrainPoll bound the post-flood
	// drain wait. Tests shrink these to run fast.
	noisyHTTP         *http.Client
	noisyPropagate    time.Duration
	noisyDrainTimeout time.Duration
	noisyDrainPoll    time.Duration
}

// NewServer constructs a Server, parsing the embedded templates once. A
// malformed template set is a programmer error: NewServer panics via
// template.Must, the same way a missing embed would fail at build time.
func NewServer(st store.Store, c *cache.Cache, sessions *auth.Sessions, eh *EHClient, allowSelfRegister bool, mockBase string) *Server {
	tmpl := template.Must(template.ParseFS(templateFS, "templates/*.html"))
	return &Server{
		store:             st,
		cache:             c,
		sessions:          sessions,
		eh:                eh,
		allowSelfRegister: allowSelfRegister,
		mockBase:          strings.TrimRight(strings.TrimSpace(mockBase), "/"),
		tmpl:              tmpl,
		noisyHTTP:         &http.Client{Timeout: 10 * time.Second},
		noisyPropagate:    7 * time.Second,
		noisyDrainTimeout: 45 * time.Second,
		noisyDrainPoll:    1 * time.Second,
	}
}

// Handler builds the http.Handler for the UI: an http.ServeMux wired with
// Go 1.22-style method+pattern routing (CONTRACT.md §A.4). Every route
// except /login and /logout is wrapped with requireAuth, so an
// unauthenticated request anywhere else is redirected to /login.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /login", s.handleLoginForm)
	mux.HandleFunc("POST /login", s.handleLoginSubmit)
	mux.HandleFunc("POST /logout", s.handleLogout)

	mux.HandleFunc("GET /{$}", s.requireAuth(s.handleDashboard))
	mux.HandleFunc("POST /endpoints", s.requireAuth(s.handleEndpointUpsert))
	mux.HandleFunc("POST /endpoints/{eventType}/toggle", s.requireAuth(s.handleEndpointToggle))
	mux.HandleFunc("GET /events", s.requireAuth(s.handleEventsList))
	mux.HandleFunc("GET /events/{id}", s.requireAuth(s.handleEventDetail))
	mux.HandleFunc("POST /publish", s.requireAuth(s.handlePublish))

	mux.HandleFunc("GET /test", s.requireAuth(s.handleTestPage))
	mux.HandleFunc("POST /test/start", s.requireAuth(s.handleTestStart))
	mux.HandleFunc("GET /test/status", s.requireAuth(s.handleTestStatus))
	mux.HandleFunc("POST /test/noisy/start", s.requireAuth(s.handleNoisyStart))
	mux.HandleFunc("GET /test/noisy/status", s.requireAuth(s.handleNoisyStatus))

	return mux
}

// customerIDKey is the context key requireAuth stores the authenticated
// customer ID under, for handlers to read via customerIDFromContext.
type customerIDKey struct{}

// requireAuth wraps h so a request without a valid wds_session cookie is
// redirected to GET /login instead of reaching h (CONTRACT.md §A.4: "auth
// middleware: unauthenticated access to any route except /login and /logout
// redirects to /login").
func (s *Server) requireAuth(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		customerID, ok := s.sessions.Customer(r)
		if !ok {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		ctx := context.WithValue(r.Context(), customerIDKey{}, customerID)
		h(w, r.WithContext(ctx))
	}
}

// customerIDFromContext returns the authenticated customer ID stashed by
// requireAuth. Handlers registered under requireAuth may always call this;
// it returns "" if called outside that wrapper, which would be a programmer
// error.
func customerIDFromContext(ctx context.Context) string {
	id, _ := ctx.Value(customerIDKey{}).(string)
	return id
}

// render executes the named embedded template with data, writing an HTML
// content type. A template execution error is reported as a 500; partial
// output may already have been written, matching html/template's own
// best-effort semantics.
func (s *Server) render(w http.ResponseWriter, name string, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.tmpl.ExecuteTemplate(w, name, data); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}
