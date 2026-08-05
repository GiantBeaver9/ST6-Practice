package auth

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

// --- positive ---

// TestIssueThenCustomer_RoundTripsID pins that a cookie set by Issue is read
// back by Customer with the same customer ID and ok=true.
func TestIssueThenCustomer_RoundTripsID(t *testing.T) {
	s := NewSessions([]byte("test-secret"))

	rec := httptest.NewRecorder()
	s.Issue(rec, "acme")

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	for _, c := range rec.Result().Cookies() {
		req.AddCookie(c)
	}

	id, ok := s.Customer(req)
	if !ok {
		t.Fatalf("Customer() ok = false, want true")
	}
	if id != "acme" {
		t.Fatalf("Customer() id = %q, want %q", id, "acme")
	}
}

// TestHashPassword_CheckPassword_AcceptsRightPassword pins that a password
// hashed with HashPassword is accepted by CheckPassword.
func TestHashPassword_CheckPassword_AcceptsRightPassword(t *testing.T) {
	hash, err := HashPassword("correct horse battery staple")
	if err != nil {
		t.Fatalf("HashPassword() error = %v", err)
	}
	if !CheckPassword(hash, "correct horse battery staple") {
		t.Fatalf("CheckPassword() = false, want true for the hashed password")
	}
}

// TestIssueThenCustomer_RoundTripsManyIDs is a regression test for the cookie
// encoding. The HMAC signature is 32 raw bytes that can contain the '.'
// delimiter byte (0x2E); an earlier encoding put id and raw sig in one blob and
// split on the last '.', which silently mis-parsed ~12% of ids (any id whose
// signature contained a 0x2E). Sweeping a large range of ids ensures many hit
// that condition, so every issued cookie must round-trip.
func TestIssueThenCustomer_RoundTripsManyIDs(t *testing.T) {
	s := NewSessions([]byte("test-secret"))
	for i := 0; i < 500; i++ {
		id := fmt.Sprintf("cust-%03d", i)
		rec := httptest.NewRecorder()
		s.Issue(rec, id)

		req := httptest.NewRequest(http.MethodGet, "/", nil)
		for _, c := range rec.Result().Cookies() {
			req.AddCookie(c)
		}

		got, ok := s.Customer(req)
		if !ok || got != id {
			t.Fatalf("id %q: Customer() = (%q, %v), want (%q, true)", id, got, ok, id)
		}
	}
}

// --- negative ---

// TestCustomer_RejectsTamperedCookie pins that mutating a valid cookie's
// value invalidates its signature.
func TestCustomer_RejectsTamperedCookie(t *testing.T) {
	s := NewSessions([]byte("test-secret"))

	rec := httptest.NewRecorder()
	s.Issue(rec, "acme")
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("got %d cookies, want 1", len(cookies))
	}

	tampered := *cookies[0]
	tampered.Value = tampered.Value + "x"

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(&tampered)

	if _, ok := s.Customer(req); ok {
		t.Fatalf("Customer() ok = true for tampered cookie, want false")
	}
}

// TestCheckPassword_RejectsWrongPassword pins that a non-matching password
// fails verification.
func TestCheckPassword_RejectsWrongPassword(t *testing.T) {
	hash, err := HashPassword("right-password")
	if err != nil {
		t.Fatalf("HashPassword() error = %v", err)
	}
	if CheckPassword(hash, "wrong-password") {
		t.Fatalf("CheckPassword() = true for wrong password, want false")
	}
}

// TestCustomer_RejectsCookieFromDifferentSecret pins that a cookie signed by
// one Sessions instance is rejected by a Sessions constructed with a
// different secret.
func TestCustomer_RejectsCookieFromDifferentSecret(t *testing.T) {
	issuer := NewSessions([]byte("secret-a"))
	verifier := NewSessions([]byte("secret-b"))

	rec := httptest.NewRecorder()
	issuer.Issue(rec, "acme")

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	for _, c := range rec.Result().Cookies() {
		req.AddCookie(c)
	}

	if _, ok := verifier.Customer(req); ok {
		t.Fatalf("Customer() ok = true for cookie signed with a different secret, want false")
	}
}

// --- edge ---

// TestCustomer_MissingCookieReturnsNotOK pins that a request with no session
// cookie at all fails closed.
func TestCustomer_MissingCookieReturnsNotOK(t *testing.T) {
	s := NewSessions([]byte("test-secret"))

	req := httptest.NewRequest(http.MethodGet, "/", nil)

	id, ok := s.Customer(req)
	if ok {
		t.Fatalf("Customer() ok = true with no cookie, want false")
	}
	if id != "" {
		t.Fatalf("Customer() id = %q, want empty string", id)
	}
}

// TestIssueThenCustomer_RoundTripsEmptyID pins that an empty customer ID is
// handled sanely: it round-trips through Issue/Customer rather than being
// confused with "no cookie".
func TestIssueThenCustomer_RoundTripsEmptyID(t *testing.T) {
	s := NewSessions([]byte("test-secret"))

	rec := httptest.NewRecorder()
	s.Issue(rec, "")

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	for _, c := range rec.Result().Cookies() {
		req.AddCookie(c)
	}

	id, ok := s.Customer(req)
	if !ok {
		t.Fatalf("Customer() ok = false for empty id, want true")
	}
	if id != "" {
		t.Fatalf("Customer() id = %q, want empty string", id)
	}
}

// TestClear_ExpiresCookie pins that Clear sets an expired/empty cookie so a
// subsequent request carrying it is treated as logged out.
func TestClear_ExpiresCookie(t *testing.T) {
	s := NewSessions([]byte("test-secret"))

	rec := httptest.NewRecorder()
	s.Clear(rec)

	cookies := rec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("got %d cookies from Clear, want 1", len(cookies))
	}
	c := cookies[0]
	if c.Name != sessionCookieName {
		t.Fatalf("cookie name = %q, want %q", c.Name, sessionCookieName)
	}
	if c.MaxAge >= 0 {
		t.Fatalf("cookie MaxAge = %d, want negative (expired)", c.MaxAge)
	}
}
