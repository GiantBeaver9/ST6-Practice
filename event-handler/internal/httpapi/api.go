// Package httpapi is the HTTP ingest + history read API for the event-handler
// (CONTRACT.md §B.2): POST /publish, GET /api/events, GET /api/events/{id},
// GET /healthz.
package httpapi

import (
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/giantbeaver9/st6-practice/event-handler/internal/model"
	"github.com/giantbeaver9/st6-practice/event-handler/internal/store"
)

// defaultListLimit is applied by GET /api/events when limit is absent or
// invalid (CONTRACT.md §B.2).
const defaultListLimit = 50

// Enqueuer is the seam this package routes durably-written events through.
// queue.Router satisfies it; tests use a fake to record calls without a live
// delivery loop.
type Enqueuer interface {
	Enqueue(customerID string, ev *model.Event)
}

// API is the HTTP handler for the ingest + history read surface. Construct
// with New and mount via ServeHTTP (it implements http.Handler through its
// internal ServeMux).
type API struct {
	store    store.Store
	enqueuer Enqueuer
	mux      *http.ServeMux
}

// New builds an API backed by st (durable event log) and enq (the real
// delivery-queue router in production, a fake in tests).
func New(st store.Store, enq Enqueuer) *API {
	a := &API{store: st, enqueuer: enq, mux: http.NewServeMux()}
	a.routes()
	return a
}

// ServeHTTP dispatches to the underlying ServeMux, so an *API is itself a
// drop-in http.Handler.
func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mux.ServeHTTP(w, r)
}

func (a *API) routes() {
	a.mux.HandleFunc("POST /publish", a.handlePublish)
	a.mux.HandleFunc("GET /api/events", a.handleListEvents)
	a.mux.HandleFunc("GET /api/events/{id}", a.handleGetEvent)
	a.mux.HandleFunc("GET /healthz", a.handleHealthz)
}

// publishRequest is the decoded body of POST /publish.
type publishRequest struct {
	CustomerID     string          `json:"customer_id"`
	EventType      string          `json:"event_type"`
	Payload        json.RawMessage `json:"payload"`
	IdempotencyKey string          `json:"idempotency_key"`
}

// publishResponse is the body of a successful POST /publish.
type publishResponse struct {
	EventID string `json:"event_id"`
	Deduped bool   `json:"deduped"`
}

// handlePublish durably writes the event (D-002) then enqueues it for
// delivery, unless the idempotency key was already present (D-007: dedupe on
// ingest, no re-enqueue on a duplicate).
func (a *API) handlePublish(w http.ResponseWriter, r *http.Request) {
	var req publishRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}

	if req.CustomerID == "" {
		writeError(w, http.StatusBadRequest, "customer_id is required")
		return
	}
	if !model.ValidEventType(req.EventType) {
		writeError(w, http.StatusBadRequest, "invalid event_type")
		return
	}

	key := req.IdempotencyKey
	if key == "" {
		key = uuid.NewString()
	}

	now := time.Now().UTC()
	ev := &model.Event{
		ID:         key,
		CustomerID: req.CustomerID,
		EventType:  req.EventType,
		Payload:    req.Payload,
		Status:     model.StatusPending,
		CreatedAt:  now,
		UpdatedAt:  now,
	}

	inserted, err := a.store.InsertEvent(r.Context(), ev)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to store event")
		return
	}

	if inserted {
		a.enqueuer.Enqueue(req.CustomerID, ev)
	}

	writeJSON(w, http.StatusOK, publishResponse{EventID: key, Deduped: !inserted})
}

// eventListRow is one row of GET /api/events (CONTRACT.md §B.2).
type eventListRow struct {
	ID             string             `json:"id"`
	CustomerID     string             `json:"customer_id"`
	EventType      string             `json:"event_type"`
	Status         model.EventStatus  `json:"status"`
	CreatedAt      time.Time          `json:"created_at"`
	AttemptCount   int                `json:"attempt_count"`
	LastStatusCode int                `json:"last_status_code"`
	LastError      string             `json:"last_error"`
}

// handleListEvents serves GET /api/events?customer=<id>&limit=<n>, newest
// first (per store.Store.ListEvents' contract).
func (a *API) handleListEvents(w http.ResponseWriter, r *http.Request) {
	customer := r.URL.Query().Get("customer")

	limit := defaultListLimit
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}

	summaries, err := a.store.ListEvents(r.Context(), customer, limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list events")
		return
	}

	rows := make([]eventListRow, 0, len(summaries))
	for _, s := range summaries {
		rows = append(rows, eventListRow{
			ID:             s.ID,
			CustomerID:     s.CustomerID,
			EventType:      s.EventType,
			Status:         s.Status,
			CreatedAt:      s.CreatedAt,
			AttemptCount:   s.AttemptCount,
			LastStatusCode: s.LastStatusCode,
			LastError:      s.LastError,
		})
	}

	writeJSON(w, http.StatusOK, map[string]any{"events": rows})
}

// attemptRow is one entry of GET /api/events/{id}'s attempts array.
type attemptRow struct {
	AttemptNo       int       `json:"attempt_no"`
	Success         bool      `json:"success"`
	StatusCode      int       `json:"status_code"`
	ResponseSnippet string    `json:"response_snippet"`
	Error           string    `json:"error"`
	At              time.Time `json:"at"`
}

// handleGetEvent serves GET /api/events/{id}: the event, its attempts
// (oldest-first), and a derived outstanding_reason (CONTRACT.md §B.2).
func (a *API) handleGetEvent(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")

	ev, err := a.store.GetEvent(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load event")
		return
	}
	if ev == nil {
		writeError(w, http.StatusNotFound, "event not found")
		return
	}

	atts, err := a.store.ListAttempts(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load attempts")
		return
	}

	rows := make([]attemptRow, 0, len(atts))
	for _, at := range atts {
		rows = append(rows, attemptRow{
			AttemptNo:       at.AttemptNo,
			Success:         at.Success,
			StatusCode:      at.StatusCode,
			ResponseSnippet: at.ResponseSnippet,
			Error:           at.Error,
			At:              at.At,
		})
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"event":              ev,
		"attempts":           rows,
		"outstanding_reason": outstandingReason(ev.Status, len(atts)),
	})
}

// outstandingReason derives the human-readable reason an event has not
// (yet) been delivered, per CONTRACT.md §B.2's status->reason mapping.
func outstandingReason(status model.EventStatus, attemptCount int) string {
	switch status {
	case model.StatusDelivered:
		return ""
	case model.StatusSuspended:
		return "auto-disabled after " + strconv.Itoa(attemptCount) + " failed attempts"
	case model.StatusFiltered:
		return "not subscribed"
	case model.StatusPending:
		return "queued / retrying"
	default:
		return ""
	}
}

// handleHealthz is a liveness probe: 200 with no body semantics beyond status.
func (a *API) handleHealthz(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
}

// writeJSON writes v as a JSON body with the given status code.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeError writes a {"error": msg} JSON body with the given status code.
func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
