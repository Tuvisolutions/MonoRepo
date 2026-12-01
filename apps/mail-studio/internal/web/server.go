// Package web serves the Mail Studio UI: server-rendered pages, a small
// amount of progressive JavaScript, cookie sessions and CSRF protection.
package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rajchodisetti/restaurant-platform/apps/mail-studio/internal/config"
	"github.com/rajchodisetti/restaurant-platform/apps/mail-studio/internal/mailer"
	"github.com/rajchodisetti/restaurant-platform/apps/mail-studio/internal/store"
	"github.com/rajchodisetti/restaurant-platform/apps/mail-studio/internal/vault"
)

//go:embed templates/*.html
var templateFiles embed.FS

//go:embed static
var staticFiles embed.FS

const (
	sessionCookie    = "ms_session"
	loginCSRFCookie  = "ms_login_csrf"
	flashCookie      = "ms_flash"
	maxFormBytes     = 2 << 20
	maxUploadBytes   = 20 << 20
	inboxCacheTTL    = 60 * time.Second
	messageCacheTTL  = 5 * time.Minute
	contentSecPolicy = "default-src 'self'; img-src 'self' data:; style-src 'self' 'unsafe-inline'; script-src 'self'; " +
		"frame-src 'self'; connect-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'; object-src 'none'"
)

// MailClient is the mailer surface used by the UI.
type MailClient interface {
	Verify(ctx context.Context, a mailer.Account) (mailer.VerifyResult, error)
	Send(ctx context.Context, a mailer.Account, m mailer.Message) (mailer.SendResult, error)
	ListInbox(ctx context.Context, a mailer.Account, limit int) ([]mailer.InboxItem, error)
	GetMessage(ctx context.Context, a mailer.Account, ref string) (*mailer.InboxMessage, error)
	Reply(ctx context.Context, a mailer.Account, ref string, text string) (mailer.SendResult, error)
}

type Server struct {
	cfg     config.Config
	store   *store.Store
	vault   *vault.Vault
	mail    MailClient
	log     *slog.Logger
	pages   map[string]*template.Template
	limiter *loginLimiter

	cacheMu      sync.Mutex
	inboxCache   map[string]inboxCacheEntry
	messageCache map[string]messageCacheEntry
}

func New(cfg config.Config, st *store.Store, v *vault.Vault, mail MailClient, log *slog.Logger) (*Server, error) {
	s := &Server{
		cfg: cfg, store: st, vault: v, mail: mail, log: log,
		limiter:      newLoginLimiter(),
		inboxCache:   map[string]inboxCacheEntry{},
		messageCache: map[string]messageCacheEntry{},
	}
	if err := s.parseTemplates(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Server) parseTemplates() error {
	entries, err := fs.ReadDir(templateFiles, "templates")
	if err != nil {
		return err
	}
	s.pages = map[string]*template.Template{}
	for _, entry := range entries {
		name := entry.Name()
		if name == "layout.html" {
			continue
		}
		t, err := template.New("layout.html").Funcs(templateFuncs).ParseFS(templateFiles, "templates/layout.html", "templates/"+name)
		if err != nil {
			return fmt.Errorf("parse %s: %w", name, err)
		}
		s.pages[strings.TrimSuffix(name, ".html")] = t
	}
	return nil
}

// Handler returns the root handler with all routes and middleware.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	static, _ := fs.Sub(staticFiles, "static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", cacheStatic(http.FileServerFS(static))))
	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("GET /login", s.handleLoginPage)
	mux.HandleFunc("POST /login", s.handleLogin)

	auth := func(pattern string, h http.HandlerFunc) { mux.Handle(pattern, s.requireAuth(h)) }
	auth("POST /logout", s.handleLogout)
	auth("GET /{$}", s.handleDashboard)

	auth("GET /placeholders", s.handlePlaceholders)
	auth("POST /placeholders", s.handleCreatePlaceholder)
	auth("POST /placeholders/{key}", s.handleUpdatePlaceholder)
	auth("POST /placeholders/{key}/delete", s.handleDeletePlaceholder)

	auth("GET /templates", s.handleTemplates)
	auth("GET /templates/new", s.handleTemplateForm)
	auth("GET /templates/{id}", s.handleTemplateForm)
	auth("POST /templates", s.handleSaveTemplate)
	auth("POST /templates/preview", s.handlePreviewTemplate)
	auth("POST /templates/{id}", s.handleSaveTemplate)
	auth("POST /templates/{id}/delete", s.handleDeleteTemplate)

	auth("GET /clients", s.handleClients)
	auth("GET /clients/new", s.handleClientForm)
	auth("GET /clients/{id}", s.handleClientForm)
	auth("POST /clients", s.handleSaveClient)
	auth("POST /clients/delete", s.handleDeleteClients)
	auth("POST /clients/{id}", s.handleSaveClient)
	auth("POST /clients/{id}/optout", s.handleToggleOptOut)

	auth("GET /lists", s.handleLists)
	auth("POST /lists", s.handleCreateList)
	auth("POST /lists/{id}", s.handleRenameList)
	auth("POST /lists/{id}/delete", s.handleDeleteList)
	auth("GET /optouts", s.handleOptOuts)
	auth("POST /optouts", s.handleAddOptOut)
	auth("POST /optouts/delete", s.handleRemoveOptOut)

	auth("GET /import", s.handleImportPage)
	auth("POST /import", s.handleUpload)
	auth("GET /import/{id}", s.handleMappingPage)
	auth("POST /import/{id}", s.handleApplyMapping)

	auth("GET /accounts", s.handleAccounts)
	auth("GET /accounts/new", s.handleAccountForm)
	auth("GET /accounts/{id}", s.handleAccountForm)
	auth("POST /accounts", s.handleSaveAccount)
	auth("POST /accounts/{id}", s.handleSaveAccount)
	auth("POST /accounts/{id}/verify", s.handleVerifyAccount)
	auth("POST /accounts/{id}/test", s.handleTestAccount)
	auth("POST /accounts/{id}/delete", s.handleDeleteAccount)

	auth("GET /campaigns", s.handleCampaigns)
	auth("GET /campaigns/new", s.handleCampaignForm)
	auth("GET /campaigns/{id}", s.handleCampaign)
	auth("GET /campaigns/{id}/edit", s.handleCampaignForm)
	auth("POST /campaigns", s.handleSaveCampaign)
	auth("POST /campaigns/{id}", s.handleSaveCampaign)
	auth("POST /campaigns/{id}/test", s.handleTestCampaign)
	auth("POST /campaigns/{id}/approve", s.handleApproveCampaign)
	auth("POST /campaigns/{id}/{action}", s.handleCampaignAction)

	auth("GET /inbox", s.handleInbox)
	auth("GET /inbox/{account}/message", s.handleInboxMessage)
	auth("GET /inbox/{account}/body", s.handleInboxBody)
	auth("POST /inbox/{account}/reply", s.handleInboxReply)

	auth("GET /settings", s.handleSettings)
	auth("POST /settings/password", s.handleChangePassword)
	auth("POST /settings/users", s.handleCreateUser)
	auth("POST /settings/users/{id}/delete", s.handleDeleteUser)

	return s.securityHeaders(s.recoverer(mux))
}

func cacheStatic(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("v") != "" {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "public, max-age=300")
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	if err := s.store.Ping(ctx); err != nil {
		http.Error(w, "database unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte("ok"))
}

// ------------------------------------------------------------------ middleware

func (s *Server) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", contentSecPolicy)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		if s.cfg.SecureCookies {
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) recoverer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				if rec == http.ErrAbortHandler {
					panic(rec)
				}
				s.log.Error("panic serving request", "path", r.URL.Path, "panic", rec)
				http.Error(w, "Internal error", http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

type ctxKey struct{}

type sessionInfo struct {
	store.Session
	TokenHash []byte
}

func sessionFrom(r *http.Request) *sessionInfo {
	sess, _ := r.Context().Value(ctxKey{}).(*sessionInfo)
	return sess
}

func hashToken(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// requireAuth loads the session, redirects anonymous users to /login and
// enforces CSRF + same-origin checks on unsafe methods.
func (s *Server) requireAuth(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie(sessionCookie)
		var sess store.Session
		var tokenHash []byte
		if err == nil && cookie.Value != "" {
			tokenHash = hashToken(cookie.Value)
			sess, err = s.store.SessionByToken(r.Context(), tokenHash)
		}
		if err != nil || cookie == nil || cookie.Value == "" {
			if err != nil && !errors.Is(err, store.ErrNotFound) && !errors.Is(err, http.ErrNoCookie) {
				s.log.Error("load session", "error", err)
			}
			if r.Method == http.MethodGet {
				http.Redirect(w, r, "/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
				return
			}
			http.Error(w, "Your session expired. Sign in again.", http.StatusUnauthorized)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if !s.sameOrigin(r) {
				http.Error(w, "Cross-origin request blocked", http.StatusForbidden)
				return
			}
			limit := int64(maxFormBytes)
			if r.URL.Path == "/import" {
				limit = maxUploadBytes
			}
			r.Body = http.MaxBytesReader(w, r.Body, limit)
			token := r.Header.Get("X-CSRF-Token")
			if token == "" {
				if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
					if err := r.ParseMultipartForm(8 << 20); err != nil {
						http.Error(w, "Upload too large or malformed (limit 20 MB).", http.StatusRequestEntityTooLarge)
						return
					}
				} else if err := r.ParseForm(); err != nil {
					http.Error(w, "Malformed form", http.StatusBadRequest)
					return
				}
				token = r.PostFormValue("_csrf")
			}
			if subtle.ConstantTimeCompare([]byte(token), []byte(sess.CSRFToken)) != 1 {
				http.Error(w, "The form expired. Go back, refresh the page and try again.", http.StatusForbidden)
				return
			}
		}
		info := &sessionInfo{Session: sess, TokenHash: tokenHash}
		next(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, info)))
	})
}

// sameOrigin rejects unsafe requests whose Origin (or Referer) is another site.
func (s *Server) sameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		if ref := r.Header.Get("Referer"); ref != "" {
			if u, err := url.Parse(ref); err == nil {
				origin = u.Scheme + "://" + u.Host
			}
		}
	}
	if origin == "" || origin == "null" {
		// Same-site form posts from privacy-hardened browsers may omit both;
		// the CSRF token still has to match.
		return origin == ""
	}
	if strings.EqualFold(origin, s.cfg.Origin()) {
		return true
	}
	// Allow direct access (e.g. an SSH tunnel to the bound port) by Host.
	if u, err := url.Parse(origin); err == nil && strings.EqualFold(u.Host, r.Host) {
		return true
	}
	return false
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() || isPrivate(host) {
		// Behind the local reverse proxy: trust the right-most hop it appended.
		if fwd := r.Header.Get("X-Forwarded-For"); fwd != "" {
			parts := strings.Split(fwd, ",")
			return strings.TrimSpace(parts[len(parts)-1])
		}
	}
	return host
}

func isPrivate(host string) bool {
	ip := net.ParseIP(host)
	return ip != nil && ip.IsPrivate()
}

// -------------------------------------------------------------------- rendering

type flash struct {
	Kind    string // ok | error | info
	Message string
}

type page struct {
	Title string
	Nav   string
	User  *store.User
	CSRF  string
	Flash *flash
	Data  any
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, name, title, nav string, data any) {
	t, ok := s.pages[name]
	if !ok {
		http.Error(w, "template not found", http.StatusInternalServerError)
		return
	}
	p := page{Title: title, Nav: nav, Data: data, Flash: s.takeFlash(w, r)}
	if sess := sessionFrom(r); sess != nil {
		p.User = &sess.User
		p.CSRF = sess.CSRFToken
	}
	var buf bytes.Buffer
	if err := t.Execute(&buf, p); err != nil {
		s.log.Error("render", "template", name, "error", err)
		http.Error(w, "Page failed to render", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = buf.WriteTo(w)
}

func (s *Server) setFlash(w http.ResponseWriter, kind, message string) {
	http.SetCookie(w, &http.Cookie{
		Name: flashCookie, Value: url.QueryEscape(kind + "|" + message), Path: "/",
		HttpOnly: true, Secure: s.cfg.SecureCookies, SameSite: http.SameSiteLaxMode, MaxAge: 60,
	})
}

func (s *Server) takeFlash(w http.ResponseWriter, r *http.Request) *flash {
	c, err := r.Cookie(flashCookie)
	if err != nil || c.Value == "" {
		return nil
	}
	http.SetCookie(w, &http.Cookie{Name: flashCookie, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: s.cfg.SecureCookies, SameSite: http.SameSiteLaxMode})
	raw, err := url.QueryUnescape(c.Value)
	if err != nil {
		return nil
	}
	kind, message, ok := strings.Cut(raw, "|")
	if !ok || message == "" {
		return nil
	}
	return &flash{Kind: kind, Message: message}
}

// redirect sets a flash message and redirects with 303.
func (s *Server) redirect(w http.ResponseWriter, r *http.Request, to, kind, message string) {
	if message != "" {
		s.setFlash(w, kind, message)
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

func (s *Server) serverError(w http.ResponseWriter, r *http.Request, err error) {
	s.log.Error("request failed", "method", r.Method, "path", r.URL.Path, "error", err)
	http.Error(w, "Something went wrong. The error was logged.", http.StatusInternalServerError)
}

func (s *Server) notFound(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusNotFound)
	s.render(w, r, "notfound", "Not found", "", nil)
}

// back returns a safe local redirect target from the form or a default.
func back(r *http.Request, fallback string) string {
	target := r.FormValue("back")
	if target == "" || !strings.HasPrefix(target, "/") || strings.HasPrefix(target, "//") || strings.Contains(target, "\\") {
		return fallback
	}
	return target
}

// ----------------------------------------------------------------- template fns

// assetVersion is a content hash of the embedded static files, appended to
// asset URLs so browsers never keep a stale stylesheet or script after deploys.
var assetVersion = func() string {
	h := sha256.New()
	_ = fs.WalkDir(staticFiles, "static", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			b, _ := staticFiles.ReadFile(p)
			h.Write([]byte(p))
			h.Write(b)
		}
		return nil
	})
	return fmt.Sprintf("%x", h.Sum(nil))[:12]
}()

var templateFuncs = template.FuncMap{
	"asset": func(name string) string { return "/static/" + name + "?v=" + assetVersion },
	"datetime": func(t any) string {
		switch v := t.(type) {
		case time.Time:
			if v.IsZero() {
				return "—"
			}
			return v.UTC().Format("02 Jan 2006 15:04 UTC")
		case *time.Time:
			if v == nil || v.IsZero() {
				return "—"
			}
			return v.UTC().Format("02 Jan 2006 15:04 UTC")
		}
		return "—"
	},
	"ago": func(t time.Time) string { return humanAgo(time.Since(t)) },
	"plural": func(n int, one, many string) string {
		if n == 1 {
			return one
		}
		return many
	},
	"add": func(a, b int) int { return a + b },
	"pct": func(n, total int) float64 {
		if total <= 0 {
			return 0
		}
		return float64(int(float64(n)*1000/float64(total))) / 10
	},
	"field": func(m map[string]string, key string) string { return m[key] },
	"join":  strings.Join,
	"lower": strings.ToLower,
	"upper": strings.ToUpper,
	"itoa":  strconv.Itoa,
	"initial": func(s string) string {
		s = strings.TrimSpace(s)
		if s == "" {
			return "?"
		}
		return strings.ToUpper(string([]rune(s)[0]))
	},
	"provider": func(p string) string {
		if p == mailer.ProviderZoho {
			return "Zoho Mail"
		}
		return "Gmail"
	},
	"base": path.Base,
	"contains": func(list []string, v string) bool {
		for _, item := range list {
			if item == v {
				return true
			}
		}
		return false
	},
}

func humanAgo(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	case d < 30*24*time.Hour:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	default:
		return fmt.Sprintf("%dmo ago", int(d.Hours()/(24*30)))
	}
}

func atoiDefault(s string, fallback int) int {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return fallback
	}
	return n
}
