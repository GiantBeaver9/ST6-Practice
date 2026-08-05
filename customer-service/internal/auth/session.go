// Package auth provides password hashing and signed-cookie sessions for the
// customer-service UI (CONTRACT.md §A.4, D-010).
//
// Sessions are carried in a single cookie, "wds_session", whose value is the
// customer ID plus an HMAC-SHA256 signature over that ID, so the server never
// needs a server-side session store: it can verify a cookie's authenticity
// from the secret alone.
package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"net/http"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"
)

// sessionCookieName is the name of the signed session cookie set on login and
// cleared on logout (CONTRACT.md §A.4).
const sessionCookieName = "wds_session"

// HashPassword returns the bcrypt hash of pw, suitable for storing in
// customers.password_hash (CONTRACT.md §A.1).
func HashPassword(pw string) (string, error) {
	hash, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.DefaultCost)
	if err != nil {
		return "", err
	}
	return string(hash), nil
}

// CheckPassword reports whether pw matches the given bcrypt hash. Any error
// from bcrypt (mismatch, malformed hash, etc.) is treated as "not a match".
func CheckPassword(hash, pw string) bool {
	err := bcrypt.CompareHashAndPassword([]byte(hash), []byte(pw))
	return err == nil
}

// Sessions issues and verifies signed session cookies using an HMAC-SHA256
// secret. It holds no server-side state; the cookie itself carries everything
// needed to verify it, so a Sessions value is safe to construct fresh from
// the same secret at any time (e.g. across process restarts).
type Sessions struct {
	secret []byte
}

// NewSessions constructs a Sessions that signs and verifies cookies with the
// given secret (CONTRACT.md §A.5 SESSION_SECRET).
func NewSessions(secret []byte) *Sessions {
	return &Sessions{secret: secret}
}

// sign returns the HMAC-SHA256 signature of customerID under s.secret.
func (s *Sessions) sign(customerID string) []byte {
	mac := hmac.New(sha256.New, s.secret)
	mac.Write([]byte(customerID))
	return mac.Sum(nil)
}

// encode builds the cookie value: base64url(customerID + "." + sig).
func (s *Sessions) encode(customerID string) string {
	sig := s.sign(customerID)
	raw := customerID + "." + string(sig)
	return base64.URLEncoding.EncodeToString([]byte(raw))
}

// Issue sets the signed wds_session cookie identifying customerID
// (CONTRACT.md §A.4: "signed cookie wds_session" on POST /login).
func (s *Sessions) Issue(w http.ResponseWriter, customerID string) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    s.encode(customerID),
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
}

// Customer extracts and verifies the customer ID from the request's
// wds_session cookie. ok is false if the cookie is missing, malformed, or its
// signature does not verify (tampered or signed with a different secret).
func (s *Sessions) Customer(r *http.Request) (customerID string, ok bool) {
	c, err := r.Cookie(sessionCookieName)
	if err != nil || c.Value == "" {
		return "", false
	}

	raw, err := base64.URLEncoding.DecodeString(c.Value)
	if err != nil {
		return "", false
	}

	// The signature is a raw 32-byte SHA256 sum, so split on the last "."
	// that leaves exactly that many bytes after it; customer IDs themselves
	// are not expected to contain ".", but this keeps decoding unambiguous
	// even if one does.
	idx := strings.LastIndexByte(string(raw), '.')
	if idx < 0 {
		return "", false
	}
	id := string(raw[:idx])
	gotSig := raw[idx+1:]

	wantSig := s.sign(id)
	if len(gotSig) != len(wantSig) || subtle.ConstantTimeCompare(gotSig, wantSig) != 1 {
		return "", false
	}

	return id, true
}

// Clear expires the wds_session cookie, logging the customer out
// (CONTRACT.md §A.4 POST /logout).
func (s *Sessions) Clear(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
		Expires:  time.Unix(0, 0),
	})
}
