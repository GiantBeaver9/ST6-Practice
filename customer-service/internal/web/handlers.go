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
	"time"

	"github.com/giantbeaver9/st6-practice/customer-service/internal/auth"
	"github.com/giantbeaver9/st6-practice/customer-service/internal/model"
)

// loginData is the template data for templates/login.html.
type loginData struct {
	Error      string
	CustomerID string
}

// handleLoginForm renders the login page (GET /login, CONTRACT.md §A.4).
func (s *Server) handleLoginForm(w http.ResponseWriter, r *http.Request) {
	s.render(w, "login.html", loginData{})
}

// handleLoginSubmit authenticates an existing customer, or self-registers a
// new one when allowSelfRegister is set (CONTRACT.md §A.4: "New customers
// self-register on first login if ALLOW_SELF_REGISTER=true"). On success it
// issues the signed session cookie and redirects to the dashboard; on
// failure it re-renders the login page with an error, without setting a
// cookie.
func (s *Server) handleLoginSubmit(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}

	customerID := strings.TrimSpace(r.FormValue("customer_id"))
	password := r.FormValue("password")

	if customerID == "" || password == "" {
		s.render(w, "login.html", loginData{
			Error:      "customer_id and password are required",
			CustomerID: customerID,
		})
		return
	}

	cust, err := s.store.GetCustomer(r.Context(), customerID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	switch {
	case cust != nil:
		if !auth.CheckPassword(cust.PasswordHash, password) {
			s.render(w, "login.html", loginData{
				Error:      "invalid customer_id or password",
				CustomerID: customerID,
			})
			return
		}
	case s.allowSelfRegister:
		hash, err := auth.HashPassword(password)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if err := s.store.UpsertCustomer(r.Context(), customerID, hash); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	default:
		s.render(w, "login.html", loginData{
			Error:      "invalid customer_id or password",
			CustomerID: customerID,
		})
		return
	}

	s.sessions.Issue(w, customerID)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// handleLogout clears the session cookie and returns to the login page
// (POST /logout, CONTRACT.md §A.4).
func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	s.sessions.Clear(w)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// dashboardRow is one line of the endpoint matrix rendered by
// templates/dashboard.html: a single event type, whether the customer is
// subscribed, its URL, its deliver flag, and any auto-disable reason
// (D-013, D-006).
type dashboardRow struct {
	EventType      string
	Subscribed     bool
	URL            string
	Deliver        bool
	DisabledReason string
}

// dashboardData is the template data for templates/dashboard.html.
type dashboardData struct {
	CustomerID       string
	Rows             []dashboardRow
	EventTypeOptions []string
}

// handleDashboard renders the logged-in customer's endpoint matrix
// (GET /, CONTRACT.md §A.4). Every entry in model.EventTypes gets a row,
// even if the customer has never configured that event type, so the matrix
// is always complete.
func (s *Server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	customerID := customerIDFromContext(r.Context())

	eps, err := s.store.ListEndpoints(r.Context(), customerID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	byType := make(map[string]model.Endpoint, len(eps))
	for _, e := range eps {
		byType[e.EventType] = e
	}

	rows := make([]dashboardRow, 0, len(model.EventTypes))
	for _, et := range model.EventTypes {
		e, ok := byType[et]
		if !ok {
			e = model.Endpoint{EventType: et}
		}
		rows = append(rows, dashboardRow{
			EventType:      e.EventType,
			Subscribed:     e.Subscribed,
			URL:            e.URL,
			Deliver:        e.Deliver,
			DisabledReason: e.DisabledReason,
		})
	}

	s.render(w, "dashboard.html", dashboardData{
		CustomerID:       customerID,
		Rows:             rows,
		EventTypeOptions: model.EventTypes,
	})
}

// handleEndpointUpsert persists one event_type row of the customer's
// endpoint matrix from a form post, refreshes the cache so the delivery
// engine sees the change on its next poll (D-001), and redirects back to the
// dashboard (POST /endpoints, CONTRACT.md §A.4).
func (s *Server) handleEndpointUpsert(w http.ResponseWriter, r *http.Request) {
	customerID := customerIDFromContext(r.Context())

	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}

	eventType := r.FormValue("event_type")
	if !model.ValidEventType(eventType) {
		http.Error(w, "invalid event_type", http.StatusBadRequest)
		return
	}

	ep := model.Endpoint{
		EventType:  eventType,
		Subscribed: formChecked(r, "subscribed"),
		URL:        strings.TrimSpace(r.FormValue("url")),
		Deliver:    formChecked(r, "deliver"),
	}

	if err := s.store.UpsertEndpoint(r.Context(), customerID, ep); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if err := s.cache.Refresh(r.Context()); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// handleEndpointToggle flips one event type's deliver flag for the logged-in
// customer (POST /endpoints/{eventType}/toggle, CONTRACT.md §A.4).
// Re-enabling (flipping deliver to true) clears any disabled_reason, per
// store.Store.SetDeliver's documented contract and D-006.
func (s *Server) handleEndpointToggle(w http.ResponseWriter, r *http.Request) {
	customerID := customerIDFromContext(r.Context())
	eventType := r.PathValue("eventType")

	if !model.ValidEventType(eventType) {
		http.Error(w, "invalid event_type", http.StatusBadRequest)
		return
	}

	eps, err := s.store.ListEndpoints(r.Context(), customerID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	var current model.Endpoint
	for _, e := range eps {
		if e.EventType == eventType {
			current = e
			break
		}
	}

	newDeliver := !current.Deliver
	reason := current.DisabledReason
	if newDeliver {
		reason = ""
	}

	if err := s.store.SetDeliver(r.Context(), customerID, eventType, newDeliver, reason); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if err := s.cache.Refresh(r.Context()); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// eventsData is the template data for templates/events.html.
type eventsData struct {
	CustomerID string
	Events     []EventRow
}

// handleEventsList renders the logged-in customer's event history by
// calling the event-handler's list API (GET /events, CONTRACT.md §A.4/§B.2).
func (s *Server) handleEventsList(w http.ResponseWriter, r *http.Request) {
	customerID := customerIDFromContext(r.Context())

	rows, err := s.eh.ListEvents(r.Context(), customerID)
	if err != nil {
		http.Error(w, "event-handler unavailable: "+err.Error(), http.StatusBadGateway)
		return
	}

	s.render(w, "events.html", eventsData{CustomerID: customerID, Events: rows})
}

// handleEventDetail renders one event's drill-down — every delivery attempt
// plus the outstanding_reason — by calling the event-handler's detail API
// (GET /events/{id}, CONTRACT.md §A.4/§B.2).
func (s *Server) handleEventDetail(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")

	detail, err := s.eh.GetEvent(r.Context(), id)
	if err != nil {
		http.Error(w, "event-handler unavailable: "+err.Error(), http.StatusBadGateway)
		return
	}

	s.render(w, "event_detail.html", detail)
}

// handlePublish is the demo helper that forwards a form-submitted event to
// the event-handler's publish API under the session's customer_id
// (POST /publish, CONTRACT.md §A.4/§B.2), then redirects to the history
// page so the new event is visible.
func (s *Server) handlePublish(w http.ResponseWriter, r *http.Request) {
	customerID := customerIDFromContext(r.Context())

	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}

	eventType := r.FormValue("event_type")
	if !model.ValidEventType(eventType) {
		http.Error(w, "invalid event_type", http.StatusBadRequest)
		return
	}

	payloadStr := strings.TrimSpace(r.FormValue("payload"))
	if payloadStr == "" {
		payloadStr = "{}"
	}
	if !json.Valid([]byte(payloadStr)) {
		http.Error(w, "payload must be valid JSON", http.StatusBadRequest)
		return
	}

	if err := s.eh.Publish(r.Context(), customerID, eventType, json.RawMessage(payloadStr)); err != nil {
		http.Error(w, "event-handler unavailable: "+err.Error(), http.StatusBadGateway)
		return
	}

	http.Redirect(w, r, "/events", http.StatusSeeOther)
}

// testData is the template data for templates/test.html: the logged-in
// customer, the event-type options for the burst forms, and the default
// mock-receiver base URL pre-filled into both test forms.
type testData struct {
	CustomerID       string
	EventTypeOptions []string
	MockBase         string
}

// handleTestPage renders the delivery-test page — a form to fire a burst of
// test events plus a live monitor that polls GET /test/status
// (GET /test). The mock-receiver base URL input on both forms is pre-filled
// with the server default (s.mockBase) but stays editable.
func (s *Server) handleTestPage(w http.ResponseWriter, r *http.Request) {
	customerID := customerIDFromContext(r.Context())
	s.render(w, "test.html", testData{
		CustomerID:       customerID,
		EventTypeOptions: model.EventTypes,
		MockBase:         s.mockBase,
	})
}

// testBehaviorPath maps the single-customer test's behavior selector to the
// mock receiver's path that shapes the delivery outcome. An unknown behavior
// falls back to /ok.
func testBehaviorPath(behavior string) string {
	switch behavior {
	case "err":
		return "/err"
	case "flaky":
		return "/flaky"
	case "slow":
		return "/slow"
	default:
		return "/ok"
	}
}

// testStartPropagate is how long the detached burst waits after upserting the
// endpoint + refreshing the cache before publishing, mirroring the noisy
// test's propagate phase, so the event-handler's config poll picks up the new
// endpoint before events flow (otherwise the first cycle may filter a few).
const testStartPropagate = 6 * time.Second

// testStartTimeout bounds the detached burst goroutine so a wedged
// event-handler can never keep it running forever.
const testStartTimeout = 2 * time.Minute

// testStartConcurrency caps how many publishes are in flight at once so a
// large burst does not open hundreds of sockets simultaneously.
const testStartConcurrency = 8

// handleTestStart auto-registers the endpoint for the logged-in customer, then
// fires a burst of count test events of the requested event type
// (POST /test/start). BEFORE publishing, it upserts an active endpoint keyed to
// the logged-in customer id — no manual dashboard step — pointing at the mock
// receiver's behavior path (ok/err/flaky/slow) with the customer id carried as
// the ?c= param, and refreshes the config cache. The publishes then run in a
// detached background goroutine on a bounded-timeout context — NOT the request
// context — so the burst keeps running after this response returns; concurrency
// is bounded by a semaphore. The burst waits out a short propagate delay first
// so the event-handler's config poll sees the new endpoint before events flow.
// Responds 200 with JSON {"started":<count>,"event_type":"...","url":"..."}.
func (s *Server) handleTestStart(w http.ResponseWriter, r *http.Request) {
	customerID := customerIDFromContext(r.Context())

	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}

	eventType := r.FormValue("event_type")
	if !model.ValidEventType(eventType) {
		http.Error(w, "invalid event_type", http.StatusBadRequest)
		return
	}

	// Resolve the mock base: form value if provided, else the server default.
	mockBase := strings.TrimRight(strings.TrimSpace(r.FormValue("mock_base")), "/")
	if mockBase == "" {
		mockBase = s.mockBase
	}
	if mockBase == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "mock_base is required"})
		return
	}

	// Map behavior → mock path (default /ok). The logged-in customer id — the
	// name used to log in — becomes the ?c= param, so the mock attributes
	// receipts to this customer.
	behavior := strings.TrimSpace(r.FormValue("behavior"))
	endpointURL := mockBase + testBehaviorPath(behavior) + "?c=" + url.QueryEscape(customerID)

	// count clamps to 1..500 with a default of 25 when absent or unparseable.
	count := 25
	if raw := strings.TrimSpace(r.FormValue("count")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			count = n
		}
	}
	if count < 1 {
		count = 1
	}
	if count > 500 {
		count = 500
	}

	// Auto-register the endpoint under the login name before publishing, so the
	// operator never has to configure it on the dashboard first.
	ep := model.Endpoint{
		EventType:  eventType,
		Subscribed: true,
		URL:        endpointURL,
		Deliver:    true,
	}
	if err := s.store.UpsertEndpoint(r.Context(), customerID, ep); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if err := s.cache.Refresh(r.Context()); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	// Detach from the request context so the burst survives the HTTP response.
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), testStartTimeout)
		defer cancel()

		// Wait out the event-handler's config poll so the just-registered
		// endpoint is live before events flow (prevents a few early filters).
		select {
		case <-ctx.Done():
			return
		case <-time.After(testStartPropagate):
		}

		sem := make(chan struct{}, testStartConcurrency)
		var wg sync.WaitGroup
		for i := 0; i < count; i++ {
			wg.Add(1)
			sem <- struct{}{}
			go func(seq int) {
				defer wg.Done()
				defer func() { <-sem }()
				payload := json.RawMessage(fmt.Sprintf(`{"seq":%d,"test":true}`, seq))
				_ = s.eh.Publish(ctx, customerID, eventType, payload)
			}(i)
		}
		wg.Wait()
	}()

	writeJSON(w, http.StatusOK, map[string]any{
		"started":    count,
		"event_type": eventType,
		"url":        endpointURL,
	})
}

// testStatusRecent is one compact row of the live monitor's recent-events list
// returned by GET /test/status.
type testStatusRecent struct {
	ID             string `json:"id"`
	EventType      string `json:"event_type"`
	Status         string `json:"status"`
	AttemptCount   int    `json:"attempt_count"`
	LastStatusCode int    `json:"last_status_code"`
}

// testStatusRecentLimit caps how many newest events the live monitor returns.
const testStatusRecentLimit = 15

// handleTestStatus aggregates the customer's current event history by status
// for the live monitor (GET /test/status). It returns per-status counts, a
// total, and up to ~15 newest rows as JSON. On an event-handler error it
// returns 502 with {"error":"..."}.
func (s *Server) handleTestStatus(w http.ResponseWriter, r *http.Request) {
	customerID := customerIDFromContext(r.Context())

	rows, err := s.eh.ListEvents(r.Context(), customerID)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}

	var delivered, pending, suspended, filtered, other int
	for _, row := range rows {
		switch row.Status {
		case "delivered":
			delivered++
		case "pending":
			pending++
		case "suspended":
			suspended++
		case "filtered":
			filtered++
		default:
			other++
		}
	}

	// ListEvents returns newest first (CONTRACT.md §B.2), so the head of the
	// slice is already the newest rows.
	recent := make([]testStatusRecent, 0, testStatusRecentLimit)
	for _, row := range rows {
		if len(recent) >= testStatusRecentLimit {
			break
		}
		recent = append(recent, testStatusRecent{
			ID:             row.ID,
			EventType:      row.EventType,
			Status:         row.Status,
			AttemptCount:   row.AttemptCount,
			LastStatusCode: row.LastStatusCode,
		})
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"total":     len(rows),
		"delivered": delivered,
		"pending":   pending,
		"suspended": suspended,
		"filtered":  filtered,
		"other":     other,
		"recent":    recent,
	})
}

// writeJSON writes v as an application/json response with the given status
// code, matching the small-handler conventions in this file.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// formChecked reports whether an HTML checkbox field named key was checked
// in the submitted form: present in the form values, with any value other
// than "" or "false".
func formChecked(r *http.Request, key string) bool {
	v := r.FormValue(key)
	return v != "" && v != "false"
}
