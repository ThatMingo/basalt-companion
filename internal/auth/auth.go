package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"runtime/debug"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
)

const (
	CookieName         = "basalt_companion"
	DefaultSessionTTL  = 8 * time.Hour
	RememberSessionTTL = 30 * 24 * time.Hour
	LoginThrottle      = 3 * time.Second
)

// ValidPassword enforces the password policy: 10..1024 bytes, valid UTF-8, single line.
func ValidPassword(p string) bool {
	return len(p) <= 1024 && utf8.ValidString(p) && utf8.RuneCountInString(p) >= 10 && !strings.ContainsAny(p, "\r\n")
}

func derive(password, salt string) string {
	return hex.EncodeToString(argon2.IDKey([]byte(password), []byte(salt), 3, 64*1024, 2, 32))
}

// HashPassword produces a salted Argon2id hash string ("<salt>.<hexkey>").
func HashPassword(p string) (string, error) {
	if !ValidPassword(p) {
		return "", errors.New("password must be 10 to 1024 characters on one line")
	}
	defer debug.FreeOSMemory()
	salt := rand.Text()
	return salt + "." + derive(p, salt), nil
}

// VerifyPassword checks candidate against a stored "<salt>.<hexkey>" hash in constant time.
func VerifyPassword(stored, candidate string) bool {
	salt, key, ok := strings.Cut(strings.TrimSpace(stored), ".")
	if !ok || len(salt) < 16 || len(key) == 0 || len(candidate) > 1024 {
		return false
	}
	defer debug.FreeOSMemory()
	got := derive(candidate, salt)
	return subtle.ConstantTimeCompare([]byte(key), []byte(got)) == 1
}

// CheckHashFilePermissions returns a warning message if the password hash file is group- or world-accessible.
func CheckHashFilePermissions(path string) string {
	info, err := os.Stat(path)
	if err != nil {
		return ""
	}
	if info.Mode().Perm()&0o077 != 0 {
		return fmt.Sprintf("password hash file %s has permissions %04o; recommended 0600 (umask 077)", path, info.Mode().Perm())
	}
	return ""
}

// Store manages single-user authentication and session state.
type Store struct {
	hash     string
	now      func() time.Time
	throttle time.Duration

	mu        sync.Mutex
	session   string
	expires   time.Time
	nextLogin time.Time
}

// NewStore creates a Store backed by the given stored password hash.
func NewStore(hash string) *Store {
	return &Store{
		hash:     strings.TrimSpace(hash),
		now:      time.Now,
		throttle: LoginThrottle,
	}
}

// Authenticate validates the session cookie and returns the active session token.
func (s *Store) Authenticate(r *http.Request) (string, bool) {
	c, err := r.Cookie(CookieName)
	if err != nil || c.Value == "" {
		return "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.session == "" || s.now().After(s.expires) {
		return "", false
	}
	if subtle.ConstantTimeCompare([]byte(c.Value), []byte(s.session)) != 1 {
		return "", false
	}
	return s.session, true
}

// HandleLogin processes POST /api/login.
func (s *Store) HandleLogin(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	if now.Before(s.nextLogin) {
		http.Error(w, "Try again in three seconds", http.StatusTooManyRequests)
		return
	}
	s.nextLogin = now.Add(s.throttle)

	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid form data", http.StatusBadRequest)
		return
	}
	p := r.PostFormValue("password")
	if !VerifyPassword(s.hash, p) {
		http.Error(w, "Incorrect password", http.StatusUnauthorized)
		return
	}

	lifetime := DefaultSessionTTL
	if r.PostFormValue("remember") == "1" {
		lifetime = RememberSessionTTL
	}
	s.session = rand.Text()
	s.expires = now.Add(lifetime)

	http.SetCookie(w, &http.Cookie{
		Name:     CookieName,
		Value:    s.session,
		Path:     "/",
		Expires:  s.expires,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   r.TLS != nil,
	})
	w.WriteHeader(http.StatusNoContent)
}

// HandleLogout invalidates the active session and clears the session cookie.
func (s *Store) HandleLogout(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.Authenticate(r); !ok {
		http.Error(w, "Sign in", http.StatusUnauthorized)
		return
	}
	s.mu.Lock()
	s.session = ""
	s.expires = time.Time{}
	s.mu.Unlock()

	http.SetCookie(w, &http.Cookie{
		Name:     CookieName,
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   r.TLS != nil,
	})
	w.WriteHeader(http.StatusNoContent)
}

// PrivateOnly middleware rejects requests from non-loopback, non-private IPs.
func PrivateOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			host = r.RemoteAddr
		}
		ip := net.ParseIP(host)
		if ip == nil || (!ip.IsLoopback() && !ip.IsPrivate()) {
			http.Error(w, "Private network only", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// SecurityMiddleware applies strict CSP, no-store caching, CSRF protection,
// body size limits, and the same-origin X-Companion header gate on /api/*.
func SecurityMiddleware(next http.Handler) http.Handler {
	safe := http.NewCrossOriginProtection().Handler(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy",
			"default-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")

		if strings.HasPrefix(r.URL.Path, "/api/") && r.Header.Get("X-Companion") != "1" {
			http.Error(w, "Invalid request", http.StatusForbidden)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20) // 1 MiB ceiling for JSON/config payloads
		safe.ServeHTTP(w, r)
	})
}
