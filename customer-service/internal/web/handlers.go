package web

import (
	"encoding/json"
	"net/http"
	"strings"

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

// formChecked reports whether an HTML checkbox field named key was checked
// in the submitted form: present in the form values, with any value other
// than "" or "false".
func formChecked(r *http.Request, key string) bool {
	v := r.FormValue(key)
	return v != "" && v != "false"
}
