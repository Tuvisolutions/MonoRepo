package web

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/rajchodisetti/restaurant-platform/apps/mail-studio/internal/store"
)

const bcryptCost = 12

// HashPassword hashes a password for storage.
func HashPassword(password string) (string, error) {
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcryptCost)
	return string(hash), err
}

// ValidatePassword enforces the minimum password policy.
func ValidatePassword(password string) error {
	if len(password) < 12 {
		return errors.New("use at least 12 characters")
	}
	if len(password) > 72 {
		return errors.New("use at most 72 characters")
	}
	return nil
}

// dummyHash keeps login timing similar for unknown emails.
var dummyHash, _ = bcrypt.GenerateFromPassword([]byte("mail-studio-timing-equaliser"), bcryptCost)

func randomToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

type loginPageData struct {
	CSRF  string
	Email string
	Next  string
	Error string
}

func (s *Server) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil && c.Value != "" {
		if _, err := s.store.SessionByToken(r.Context(), hashToken(c.Value)); err == nil {
			http.Redirect(w, r, safeNext(r.URL.Query().Get("next")), http.StatusSeeOther)
			return
		}
	}
	s.renderLogin(w, r, loginPageData{Next: safeNext(r.URL.Query().Get("next"))}, http.StatusOK)
}

func (s *Server) renderLogin(w http.ResponseWriter, r *http.Request, data loginPageData, status int) {
	token := randomToken(24)
	http.SetCookie(w, &http.Cookie{
		Name: loginCSRFCookie, Value: token, Path: "/login", HttpOnly: true,
		Secure: s.cfg.SecureCookies, SameSite: http.SameSiteStrictMode, MaxAge: 3600,
	})
	data.CSRF = token
	if status != http.StatusOK {
		w.WriteHeader(status)
	}
	s.render(w, r, "login", "Sign in", "", data)
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Malformed form", http.StatusBadRequest)
		return
	}
	email := strings.ToLower(strings.TrimSpace(r.PostFormValue("email")))
	data := loginPageData{Email: email, Next: safeNext(r.PostFormValue("next"))}

	cookie, err := r.Cookie(loginCSRFCookie)
	if err != nil || !s.sameOrigin(r) ||
		subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(r.PostFormValue("_csrf"))) != 1 {
		data.Error = "The sign-in form expired. Please try again."
		s.renderLogin(w, r, data, http.StatusForbidden)
		return
	}
	ip := clientIP(r)
	if wait := s.limiter.blocked(ip, email); wait > 0 {
		data.Error = "Too many failed attempts. Try again in " + humanDuration(wait) + "."
		s.renderLogin(w, r, data, http.StatusTooManyRequests)
		return
	}

	password := r.PostFormValue("password")
	user, err := s.store.UserByEmail(r.Context(), email)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.serverError(w, r, err)
		return
	}
	hash := dummyHash
	if err == nil {
		hash = []byte(user.PasswordHash)
	}
	if bcrypt.CompareHashAndPassword(hash, []byte(password)) != nil || err != nil {
		s.limiter.fail(ip, email)
		s.log.Warn("failed sign-in", "ip", ip)
		data.Error = "That email and password don't match."
		s.renderLogin(w, r, data, http.StatusUnauthorized)
		return
	}
	s.limiter.reset(ip, email)

	token := randomToken(32)
	expires := time.Now().Add(s.cfg.SessionTTL)
	if err := s.store.CreateSession(r.Context(), hashToken(token), user.ID, randomToken(24), expires); err != nil {
		s.serverError(w, r, err)
		return
	}
	_ = s.store.TouchLogin(r.Context(), user.ID)
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: token, Path: "/", HttpOnly: true, Secure: s.cfg.SecureCookies,
		SameSite: http.SameSiteLaxMode, Expires: expires,
	})
	http.SetCookie(w, &http.Cookie{Name: loginCSRFCookie, Value: "", Path: "/login", MaxAge: -1})
	s.log.Info("signed in", "user", user.ID, "ip", ip)
	http.Redirect(w, r, data.Next, http.StatusSeeOther)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if sess := sessionFrom(r); sess != nil {
		_ = s.store.DeleteSession(r.Context(), sess.TokenHash)
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: s.cfg.SecureCookies, SameSite: http.SameSiteLaxMode})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func safeNext(next string) string {
	if next == "" || !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") ||
		strings.Contains(next, "\\") || strings.HasPrefix(next, "/login") {
		return "/"
	}
	return next
}

func humanDuration(d time.Duration) string {
	if d < time.Minute {
		return "a minute"
	}
	m := int(d.Minutes()) + 1
	if m == 1 {
		return "1 minute"
	}
	return strconv.Itoa(m) + " minutes"
}

// loginLimiter throttles failed sign-ins per IP and per email.
type loginLimiter struct {
	mu       sync.Mutex
	failures map[string][]time.Time
}

const (
	loginWindow      = 15 * time.Minute
	maxFailuresIP    = 20
	maxFailuresEmail = 8
)

func newLoginLimiter() *loginLimiter { return &loginLimiter{failures: map[string][]time.Time{}} }

func (l *loginLimiter) prune(key string, now time.Time) []time.Time {
	kept := l.failures[key][:0]
	for _, t := range l.failures[key] {
		if now.Sub(t) < loginWindow {
			kept = append(kept, t)
		}
	}
	if len(kept) == 0 {
		delete(l.failures, key)
		return nil
	}
	l.failures[key] = kept
	return kept
}

func (l *loginLimiter) blocked(ip, email string) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	var wait time.Duration
	for _, check := range []struct {
		key string
		max int
	}{{"ip:" + ip, maxFailuresIP}, {"email:" + email, maxFailuresEmail}} {
		times := l.prune(check.key, now)
		if len(times) >= check.max {
			if w := loginWindow - now.Sub(times[0]); w > wait {
				wait = w
			}
		}
	}
	return wait
}

func (l *loginLimiter) fail(ip, email string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	l.failures["ip:"+ip] = append(l.failures["ip:"+ip], now)
	l.failures["email:"+email] = append(l.failures["email:"+email], now)
	if len(l.failures) > 10000 { // bound memory under a spray attack
		for key := range l.failures {
			l.prune(key, now)
		}
	}
}

func (l *loginLimiter) reset(ip, email string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.failures, "email:"+email)
	_ = ip
}
