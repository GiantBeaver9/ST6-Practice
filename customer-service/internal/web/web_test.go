package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/giantbeaver9/st6-practice/customer-service/internal/auth"
	"github.com/giantbeaver9/st6-practice/customer-service/internal/cache"
	"github.com/giantbeaver9/st6-practice/customer-service/internal/model"
	"github.com/giantbeaver9/st6-practice/customer-service/internal/store"
)

// newEHStub returns an httptest.Server standing in for the event-handler's
// read/publish API (CONTRACT.md §B.2): two fixed history rows for "acme"
// (one delivered, one suspended-after-5-failures), a fixed drill-down detail
// for event "evt-2", and a no-op /publish. It is closed on test cleanup.
func newEHStub(t *testing.T) *httptest.Server {
	t.Helper()

	mux := http.NewServeMux()

	mux.HandleFunc("GET /api/events", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"events": []EventRow{
				{
					ID: "evt-1", CustomerID: "acme", EventType: "order.created",
					Status: "delivered", CreatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
					AttemptCount: 1, LastStatusCode: 200,
				},
				{
					ID: "evt-2", CustomerID: "acme", EventType: "payment.failed",
					Status: "suspended", CreatedAt: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC),
					AttemptCount: 5, LastStatusCode: 500, LastError: "boom",
				},
			},
		})
	})

	mux.HandleFunc("GET /api/events/{id}", func(w http.ResponseWriter, r *http.Request) {
		var detail EventDetail
		detail.Event.ID = r.PathValue("id")
		detail.Event.CustomerID = "acme"
		detail.Event.EventType = "payment.failed"
		detail.Event.Status = "suspended"
		detail.Event.CreatedAt = time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
		detail.Attempts = []EventAttempt{
			{AttemptNo: 1, Success: false, StatusCode: 500, Error: "connection refused", At: time.Date(2026, 1, 2, 0, 1, 0, 0, time.UTC)},
			{AttemptNo: 2, Success: false, StatusCode: 503, ResponseSnippet: "service unavailable", At: time.Date(2026, 1, 2, 0, 2, 0, 0, time.UTC)},
		}
		detail.OutstandingReason = "auto-disabled after 5 failed attempts"
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(detail)
	})

	mux.HandleFunc("POST /publish", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"event_id": "evt-new", "deduped": false})
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// testServer builds a Server wired to a fresh in-memory store (NewMemory), a
// real cache over it, real signed sessions, and an EHClient pointed at ehURL
// (an event-handler stub from newEHStub).
func testServer(t *testing.T, ehURL string, allowSelfRegister bool) (*Server, store.Store) {
	t.Helper()

	st := store.NewMemory()
	c, err := cache.New(context.Background(), st)
	if err != nil {
		t.Fatalf("cache.New: %v", err)
	}
	sessions := auth.NewSessions([]byte("test-secret"))
	eh := NewEHClient(ehURL, nil)

	return NewServer(st, c, sessions, eh, allowSelfRegister, "http://mock.example"), st
}

// loginCookie POSTs to /login with customerID/password (self-registering the
// customer if it doesn't exist yet, since testServer defaults
// allowSelfRegister to true) and returns the resulting wds_session cookie.
// It fails the test if login does not succeed.
func loginCookie(t *testing.T, h http.Handler, customerID, password string) *http.Cookie {
	t.Helper()

	form := url.Values{"customer_id": {customerID}, "password": {password}}
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("login POST: want 303, got %d: %s", rec.Code, rec.Body.String())
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == "wds_session" {
			return c
		}
	}
	t.Fatal("login POST: no wds_session cookie was set")
	return nil
}

// --- positive ---

// TestLoginSelfRegisterSetsCookieAndCreatesCustomer pins that POSTing /login
// for an unknown customer_id, with self-registration allowed, creates the
// customer, issues a signed session cookie, and redirects to the dashboard
// (CONTRACT.md §A.4: "New customers self-register on first login").
func TestLoginSelfRegisterSetsCookieAndCreatesCustomer(t *testing.T) {
	eh := newEHStub(t)
	srv, st := testServer(t, eh.URL, true)
	h := srv.Handler()

	cookie := loginCookie(t, h, "acme", "s3cret")
	if cookie.Value == "" {
		t.Fatal("expected a non-empty session cookie value")
	}

	cust, err := st.GetCustomer(context.Background(), "acme")
	if err != nil {
		t.Fatalf("GetCustomer: %v", err)
	}
	if cust == nil {
		t.Fatal("expected self-registration to create the customer record")
	}
}

// TestDashboardRendersEndpointMatrix pins that GET / renders a complete
// matrix row for every model.EventTypes entry, even before the customer has
// configured any endpoints.
func TestDashboardRendersEndpointMatrix(t *testing.T) {
	eh := newEHStub(t)
	srv, _ := testServer(t, eh.URL, true)
	h := srv.Handler()
	cookie := loginCookie(t, h, "acme", "s3cret")

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET /: want 200, got %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, et := range model.EventTypes {
		if !strings.Contains(body, et) {
			t.Errorf("dashboard body missing event type %q", et)
		}
	}
}

// TestEndpointUpsertPersists pins that POST /endpoints writes the submitted
// subscribed/url/deliver fields through store.UpsertEndpoint and redirects to
// the dashboard.
func TestEndpointUpsertPersists(t *testing.T) {
	eh := newEHStub(t)
	srv, st := testServer(t, eh.URL, true)
	h := srv.Handler()
	cookie := loginCookie(t, h, "acme", "s3cret")

	form := url.Values{
		"event_type": {"order.created"},
		"subscribed": {"true"},
		"url":        {"https://example.com/hook"},
		"deliver":    {"true"},
	}
	req := httptest.NewRequest(http.MethodPost, "/endpoints", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST /endpoints: want 303, got %d: %s", rec.Code, rec.Body.String())
	}

	eps, err := st.ListEndpoints(context.Background(), "acme")
	if err != nil {
		t.Fatalf("ListEndpoints: %v", err)
	}
	var found *model.Endpoint
	for i := range eps {
		if eps[i].EventType == "order.created" {
			found = &eps[i]
		}
	}
	if found == nil {
		t.Fatal("expected an order.created endpoint row to be persisted")
	}
	if !found.Subscribed || !found.Deliver || found.URL != "https://example.com/hook" {
		t.Errorf("unexpected persisted endpoint: %+v", found)
	}
}

// TestEndpointToggleFlipsDeliverAndClearsReason pins that POST
// /endpoints/{eventType}/toggle flips deliver via store.SetDeliver and, when
// re-enabling, clears any prior disabled_reason (D-006).
func TestEndpointToggleFlipsDeliverAndClearsReason(t *testing.T) {
	eh := newEHStub(t)
	srv, st := testServer(t, eh.URL, true)
	h := srv.Handler()
	cookie := loginCookie(t, h, "acme", "s3cret")
	ctx := context.Background()

	if err := st.UpsertEndpoint(ctx, "acme", model.Endpoint{
		EventType: "order.created", Subscribed: true, URL: "https://x", Deliver: true,
	}); err != nil {
		t.Fatalf("seed UpsertEndpoint: %v", err)
	}
	// Simulate an auto-disable (as the event-handler would call) so the
	// toggle-back-on path has a reason to clear.
	if err := st.SetDeliver(ctx, "acme", "order.created", false, "auto-disabled after 5 failed attempts"); err != nil {
		t.Fatalf("seed SetDeliver: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/endpoints/order.created/toggle", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("toggle: want 303, got %d: %s", rec.Code, rec.Body.String())
	}

	eps, err := st.ListEndpoints(ctx, "acme")
	if err != nil {
		t.Fatalf("ListEndpoints: %v", err)
	}
	var got model.Endpoint
	for _, e := range eps {
		if e.EventType == "order.created" {
			got = e
		}
	}
	if !got.Deliver {
		t.Error("expected deliver=true after toggling a disabled endpoint back on")
	}
	if got.DisabledReason != "" {
		t.Errorf("expected disabled_reason cleared on re-enable, got %q", got.DisabledReason)
	}
}

// TestEventsListRendersRowsFromStub pins that GET /events fetches the
// customer's history from EHClient.ListEvents (against the stubbed
// event-handler) and renders each row.
func TestEventsListRendersRowsFromStub(t *testing.T) {
	eh := newEHStub(t)
	srv, _ := testServer(t, eh.URL, true)
	h := srv.Handler()
	cookie := loginCookie(t, h, "acme", "s3cret")

	req := httptest.NewRequest(http.MethodGet, "/events", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET /events: want 200, got %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{"evt-1", "order.created", "delivered", "evt-2", "payment.failed", "suspended"} {
		if !strings.Contains(body, want) {
			t.Errorf("events page missing %q", want)
		}
	}
}

// TestTestPageRendersStartFormAndEventTypes pins that GET /test renders the
// delivery-test page with the Start button and an <option> for every
// model.EventTypes entry.
func TestTestPageRendersStartFormAndEventTypes(t *testing.T) {
	eh := newEHStub(t)
	srv, _ := testServer(t, eh.URL, true)
	h := srv.Handler()
	cookie := loginCookie(t, h, "acme", "s3cret")

	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET /test: want 200, got %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Start test") {
		t.Error("delivery-test page missing the Start test button")
	}
	if !strings.Contains(body, `action="/test/start"`) && !strings.Contains(body, "/test/start") {
		t.Error("delivery-test page missing a reference to /test/start")
	}
	for _, et := range model.EventTypes {
		if !strings.Contains(body, et) {
			t.Errorf("delivery-test page missing event type %q", et)
		}
	}
}

// TestTestPagePrefillsMockBase pins that GET /test pre-fills the mock-receiver
// base URL input(s) with the server default (from MOCK_RECEIVER_URL, passed to
// NewServer), so the operator never has to paste the URL again.
func TestTestPagePrefillsMockBase(t *testing.T) {
	eh := newEHStub(t)
	srv, _ := testServer(t, eh.URL, true)
	h := srv.Handler()
	cookie := loginCookie(t, h, "acme", "s3cret")

	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET /test: want 200, got %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	// testServer wires the default "http://mock.example".
	if !strings.Contains(body, `value="http://mock.example"`) {
		t.Error("delivery-test page did not pre-fill the mock-base input with the server default")
	}
}

// TestTestStartAutoRegistersEndpoint pins the main ask: POST /test/start
// auto-creates an ACTIVE endpoint for the logged-in customer, keyed to the
// login name, with URL <mockBase>/<behavior-path>?c=<login>, before the burst —
// no dashboard step. It uses the chosen behavior's mock path.
func TestTestStartAutoRegistersEndpoint(t *testing.T) {
	eh := newEHStub(t)
	srv, st := testServer(t, eh.URL, true)
	h := srv.Handler()
	cookie := loginCookie(t, h, "acme", "s3cret")

	form := url.Values{
		"event_type": {"order.created"},
		"behavior":   {"flaky"},
		"count":      {"3"},
	}
	req := httptest.NewRequest(http.MethodPost, "/test/start", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("POST /test/start: want 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var got struct {
		Started   int    `json:"started"`
		EventType string `json:"event_type"`
		URL       string `json:"url"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode start JSON: %v", err)
	}
	if got.Started != 3 {
		t.Errorf("want started=3, got %d", got.Started)
	}
	wantURL := "http://mock.example/flaky?c=acme"
	if got.URL != wantURL {
		t.Errorf("want url %q, got %q", wantURL, got.URL)
	}

	eps, err := st.ListEndpoints(context.Background(), "acme")
	if err != nil {
		t.Fatalf("ListEndpoints: %v", err)
	}
	var found *model.Endpoint
	for i := range eps {
		if eps[i].EventType == "order.created" {
			found = &eps[i]
		}
	}
	if found == nil {
		t.Fatal("expected an auto-registered order.created endpoint for the logged-in customer")
	}
	if !found.Active() {
		t.Errorf("expected the auto-registered endpoint to be active, got %+v", found)
	}
	if found.URL != wantURL {
		t.Errorf("want persisted endpoint URL %q, got %q", wantURL, found.URL)
	}
}

// TestTestStartUsesFormMockBaseOverride pins that a mock_base supplied on the
// single-customer form overrides the server default, and that the default
// behavior maps to /ok.
func TestTestStartUsesFormMockBaseOverride(t *testing.T) {
	eh := newEHStub(t)
	srv, st := testServer(t, eh.URL, true)
	h := srv.Handler()
	cookie := loginCookie(t, h, "acme", "s3cret")

	form := url.Values{
		"event_type": {"payment.failed"},
		"mock_base":  {"https://custom.example/"}, // trailing slash trimmed
		"count":      {"1"},
	}
	req := httptest.NewRequest(http.MethodPost, "/test/start", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("POST /test/start: want 200, got %d: %s", rec.Code, rec.Body.String())
	}

	eps, err := st.ListEndpoints(context.Background(), "acme")
	if err != nil {
		t.Fatalf("ListEndpoints: %v", err)
	}
	var found *model.Endpoint
	for i := range eps {
		if eps[i].EventType == "payment.failed" {
			found = &eps[i]
		}
	}
	if found == nil {
		t.Fatal("expected an auto-registered payment.failed endpoint")
	}
	if want := "https://custom.example/ok?c=acme"; found.URL != want {
		t.Errorf("want persisted endpoint URL %q, got %q", want, found.URL)
	}
}

// TestTestStatusAggregatesByStatus pins that GET /test/status returns
// valid JSON aggregating the stubbed history (one delivered, one suspended) by
// status, with a total and recent rows.
func TestTestStatusAggregatesByStatus(t *testing.T) {
	eh := newEHStub(t)
	srv, _ := testServer(t, eh.URL, true)
	h := srv.Handler()
	cookie := loginCookie(t, h, "acme", "s3cret")

	req := httptest.NewRequest(http.MethodGet, "/test/status", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET /test/status: want 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Errorf("want application/json content type, got %q", ct)
	}

	var got struct {
		Total     int `json:"total"`
		Delivered int `json:"delivered"`
		Pending   int `json:"pending"`
		Suspended int `json:"suspended"`
		Filtered  int `json:"filtered"`
		Other     int `json:"other"`
		Recent    []struct {
			ID             string `json:"id"`
			EventType      string `json:"event_type"`
			Status         string `json:"status"`
			AttemptCount   int    `json:"attempt_count"`
			LastStatusCode int    `json:"last_status_code"`
		} `json:"recent"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode status JSON: %v", err)
	}
	if got.Total != 2 || got.Delivered != 1 || got.Suspended != 1 {
		t.Errorf("unexpected aggregation: %+v", got)
	}
	if got.Pending != 0 || got.Filtered != 0 || got.Other != 0 {
		t.Errorf("unexpected non-zero buckets: %+v", got)
	}
	if len(got.Recent) != 2 {
		t.Fatalf("want 2 recent rows, got %d", len(got.Recent))
	}
	if got.Recent[0].ID != "evt-1" || got.Recent[0].Status != "delivered" {
		t.Errorf("unexpected first recent row: %+v", got.Recent[0])
	}
}

// TestTestStartReturnsStartedCount pins that POST /test/start returns 200 with
// JSON echoing the started count (clamped) and event type, dispatching the
// burst in the background.
func TestTestStartReturnsStartedCount(t *testing.T) {
	eh := newEHStub(t)
	srv, _ := testServer(t, eh.URL, true)
	h := srv.Handler()
	cookie := loginCookie(t, h, "acme", "s3cret")

	form := url.Values{"event_type": {"order.created"}, "count": {"3"}}
	req := httptest.NewRequest(http.MethodPost, "/test/start", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("POST /test/start: want 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var got struct {
		Started   int    `json:"started"`
		EventType string `json:"event_type"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode start JSON: %v", err)
	}
	if got.Started != 3 {
		t.Errorf("want started=3, got %d", got.Started)
	}
	if got.EventType != "order.created" {
		t.Errorf("want event_type=order.created, got %q", got.EventType)
	}
}

// TestTestStartRejectsInvalidEventType pins that POST /test/start with an
// unknown event type is a 400 and starts nothing.
func TestTestStartRejectsInvalidEventType(t *testing.T) {
	eh := newEHStub(t)
	srv, _ := testServer(t, eh.URL, true)
	h := srv.Handler()
	cookie := loginCookie(t, h, "acme", "s3cret")

	form := url.Values{"event_type": {"not.a.type"}, "count": {"3"}}
	req := httptest.NewRequest(http.MethodPost, "/test/start", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("POST /test/start invalid type: want 400, got %d", rec.Code)
	}
}

// --- negative ---

// TestUnauthenticatedDashboardRedirectsToLogin pins the auth middleware
// contract: a request to a protected route without a valid session cookie is
// redirected to /login (CONTRACT.md §A.4), never reaching the handler.
func TestUnauthenticatedDashboardRedirectsToLogin(t *testing.T) {
	eh := newEHStub(t)
	srv, _ := testServer(t, eh.URL, true)
	h := srv.Handler()

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("GET / unauthenticated: want 303, got %d", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/login" {
		t.Errorf("want redirect Location /login, got %q", loc)
	}
}

// TestLoginBadPasswordDoesNotLogIn pins that a wrong password for an
// existing customer re-renders the login page with an error and never sets
// a session cookie.
func TestLoginBadPasswordDoesNotLogIn(t *testing.T) {
	eh := newEHStub(t)
	srv, _ := testServer(t, eh.URL, true)
	h := srv.Handler()

	// Establish the customer with a known password first.
	loginCookie(t, h, "acme", "correct-password")

	form := url.Values{"customer_id": {"acme"}, "password": {"wrong-password"}}
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("bad password: want 200 (re-render), got %d", rec.Code)
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == "wds_session" && c.Value != "" {
			t.Error("expected no session cookie to be set on a failed login")
		}
	}
	if !strings.Contains(rec.Body.String(), "invalid customer_id or password") {
		t.Error("expected an error message in the re-rendered login page")
	}
}

// --- edge ---

// TestEventDetailRendersAttemptsAndOutstandingReason pins that GET
// /events/{id} renders every attempt (number, success, status code,
// response snippet, error, time) plus the outstanding_reason from the
// stubbed event-handler's drill-down response.
func TestEventDetailRendersAttemptsAndOutstandingReason(t *testing.T) {
	eh := newEHStub(t)
	srv, _ := testServer(t, eh.URL, true)
	h := srv.Handler()
	cookie := loginCookie(t, h, "acme", "s3cret")

	req := httptest.NewRequest(http.MethodGet, "/events/evt-2", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET /events/evt-2: want 200, got %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		"evt-2", "connection refused", "service unavailable",
		"auto-disabled after 5 failed attempts", "503",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("event detail page missing %q", want)
		}
	}
}

// TestDashboardSurfacesOffBadgeAndDisabledReason pins that an auto-disabled
// endpoint (deliver=false with a disabled_reason) shows the OFF badge and
// the reason text on the dashboard (CONTRACT.md §A.4).
func TestDashboardSurfacesOffBadgeAndDisabledReason(t *testing.T) {
	eh := newEHStub(t)
	srv, st := testServer(t, eh.URL, true)
	h := srv.Handler()
	cookie := loginCookie(t, h, "acme", "s3cret")
	ctx := context.Background()

	if err := st.UpsertEndpoint(ctx, "acme", model.Endpoint{
		EventType: "payment.failed", Subscribed: true, URL: "https://x", Deliver: true,
	}); err != nil {
		t.Fatalf("seed UpsertEndpoint: %v", err)
	}
	if err := st.SetDeliver(ctx, "acme", "payment.failed", false, "auto-disabled after 5 failed attempts"); err != nil {
		t.Fatalf("seed SetDeliver: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET /: want 200, got %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "OFF") {
		t.Error("expected an OFF badge for the auto-disabled endpoint")
	}
	if !strings.Contains(body, "auto-disabled after 5 failed attempts") {
		t.Error("expected disabled_reason to be surfaced on the dashboard")
	}
}
