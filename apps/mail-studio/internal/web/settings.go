package web

import (
	"errors"
	"html/template"
	"net/http"
	"strings"

	"golang.org/x/crypto/bcrypt"

	"github.com/rajchodisetti/restaurant-platform/apps/mail-studio/internal/store"
)

func templateEscape(s string) string { return template.HTMLEscapeString(s) }

func (s *Server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	stats, err := s.store.Dashboard(ctx)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	campaigns, err := s.store.ListCampaigns(ctx, 5)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, "dashboard", "Overview", "dashboard", map[string]any{"Stats": stats, "Campaigns": campaigns})
}

func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	users, err := s.store.ListUsers(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, "settings", "Settings", "settings", map[string]any{"Users": users})
}

func (s *Server) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	sess := sessionFrom(r)
	current := r.FormValue("current")
	next := r.FormValue("new")
	if bcrypt.CompareHashAndPassword([]byte(sess.User.PasswordHash), []byte(current)) != nil {
		s.redirect(w, r, "/settings", "error", "Your current password is incorrect.")
		return
	}
	if err := ValidatePassword(next); err != nil {
		s.redirect(w, r, "/settings", "error", "New password: "+err.Error()+".")
		return
	}
	if next != r.FormValue("confirm") {
		s.redirect(w, r, "/settings", "error", "The new passwords don't match.")
		return
	}
	hash, err := HashPassword(next)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if err := s.store.SetPassword(r.Context(), sess.User.ID, hash, sess.TokenHash); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.redirect(w, r, "/settings", "ok", "Password changed. Other devices were signed out.")
}

func (s *Server) handleCreateUser(w http.ResponseWriter, r *http.Request) {
	email, err := normalizeEmail(r.FormValue("email"))
	if err != nil {
		s.redirect(w, r, "/settings", "error", "Email: "+err.Error()+".")
		return
	}
	password := r.FormValue("password")
	if err := ValidatePassword(password); err != nil {
		s.redirect(w, r, "/settings", "error", "Password: "+err.Error()+".")
		return
	}
	name := strings.TrimSpace(r.FormValue("name"))
	if len(name) > 120 {
		name = name[:120]
	}
	hash, err := HashPassword(password)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if _, err := s.store.CreateUser(r.Context(), email, name, hash); errors.Is(err, store.ErrDuplicate) {
		s.redirect(w, r, "/settings", "error", email+" already has a login.")
		return
	} else if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.log.Info("user created", "by", sessionFrom(r).User.ID)
	s.redirect(w, r, "/settings", "ok", "Created a login for "+email+". Share the password with them privately.")
}

func (s *Server) handleDeleteUser(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == sessionFrom(r).User.ID {
		s.redirect(w, r, "/settings", "error", "You can't delete your own login.")
		return
	}
	err := s.store.DeleteUser(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		s.notFound(w, r)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.redirect(w, r, "/settings", "ok", "Login removed and signed out.")
}
