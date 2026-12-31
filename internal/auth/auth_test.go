package auth

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestPasswordPolicyAndHash(t *testing.T) {
	if ValidPassword("short") {
		t.Fatal("expected short password to be rejected")
	}
	if ValidPassword("validpassword\nnewline") {
		t.Fatal("expected newline password to be rejected")
	}
	if !ValidPassword("a-strong-passphrase-123") {
		t.Fatal("expected valid password to be accepted")
	}
	hash, err := HashPassword("a-strong-passphrase-123")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	if !VerifyPassword(hash, "a-strong-passphrase-123") {
		t.Fatal("expected VerifyPassword to succeed")
	}
	if VerifyPassword(hash, "wrong-passphrase-123") {
		t.Fatal("expected VerifyPassword to fail on wrong password")
	}
}

func TestLoginSessionsAndThrottle(t *testing.T) {
	hash, err := HashPassword("correct-horse-battery")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	store := NewStore(hash)
	store.now = func() time.Time { return now }

	postLogin := func(pw, remember string) *httptest.ResponseRecorder {
		form := url.Values{"password": {pw}}
		if remember != "" {
			form.Set("remember", remember)
		}
		req := httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		store.HandleLogin(rec, req)
		return rec
	}

	// Failed login sets throttle
	if rec := postLogin("wrong-password-123", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}
	// Immediate retry throttled
	if rec := postLogin("correct-horse-battery", ""); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429, got %d", rec.Code)
	}

	// Advance past throttle and log in (8h default)
	now = now.Add(4 * time.Second)
	rec := postLogin("correct-horse-battery", "")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d", rec.Code)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != CookieName {
		t.Fatalf("expected session cookie, got %+v", cookies)
	}
	if !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteStrictMode {
		t.Fatalf("expected HttpOnly Strict cookie, got %+v", cookies[0])
	}
	if diff := cookies[0].Expires.Sub(now); diff != DefaultSessionTTL {
		t.Fatalf("expected 8h TTL, got %v", diff)
	}

	// Valid auth before expiry
	req := httptest.NewRequest(http.MethodGet, "/api/overview", nil)
	req.AddCookie(cookies[0])
	if _, ok := store.Authenticate(req); !ok {
		t.Fatal("expected authenticated session")
	}

	// Expired after 9h
	now = now.Add(9 * time.Hour)
	if _, ok := store.Authenticate(req); ok {
		t.Fatal("expected session to expire")
	}

	// Remember me -> 30d
	rec = postLogin("correct-horse-battery", "1")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d", rec.Code)
	}
	c30 := rec.Result().Cookies()[0]
	if diff := c30.Expires.Sub(now); diff != RememberSessionTTL {
		t.Fatalf("expected 30d TTL, got %v", diff)
	}

	// Logout clears session
	logoutReq := httptest.NewRequest(http.MethodPost, "/api/logout", nil)
	logoutReq.AddCookie(c30)
	logoutRec := httptest.NewRecorder()
	store.HandleLogout(logoutRec, logoutReq)
	if logoutRec.Code != http.StatusNoContent {
		t.Fatalf("expected 204 logout, got %d", logoutRec.Code)
	}
	if _, ok := store.Authenticate(logoutReq); ok {
		t.Fatal("expected session invalidated after logout")
	}
}

func TestPrivateOnlyAndSecurityHeaders(t *testing.T) {
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	priv := PrivateOnly(inner)
	cases := []struct {
		remote string
		want   int
	}{
		{"127.0.0.1:43210", http.StatusOK},
		{"[::1]:43210", http.StatusOK},
		{"10.0.0.5:43210", http.StatusOK},
		{"192.168.1.20:43210", http.StatusOK},
		{"172.16.4.2:43210", http.StatusOK},
		{"203.0.113.10:43210", http.StatusForbidden},
		{"8.8.8.8:43210", http.StatusForbidden},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = tc.remote
		rec := httptest.NewRecorder()
		priv.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("PrivateOnly(%s): got %d, want %d", tc.remote, rec.Code, tc.want)
		}
	}

	sec := SecurityMiddleware(inner)
	// Missing X-Companion on /api/ -> 403
	req := httptest.NewRequest(http.MethodGet, "/api/overview", nil)
	rec := httptest.NewRecorder()
	sec.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 without X-Companion, got %d", rec.Code)
	}
	// With X-Companion -> 200 + headers
	req.Header.Set("X-Companion", "1")
	rec = httptest.NewRecorder()
	sec.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 with X-Companion, got %d", rec.Code)
	}
	if rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("missing security headers: %+v", rec.Header())
	}
}
