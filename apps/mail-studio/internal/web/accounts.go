package web

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/rajchodisetti/restaurant-platform/apps/mail-studio/internal/campaign"
	"github.com/rajchodisetti/restaurant-platform/apps/mail-studio/internal/mailer"
	"github.com/rajchodisetti/restaurant-platform/apps/mail-studio/internal/store"
)

func (s *Server) handleAccounts(w http.ResponseWriter, r *http.Request) {
	accounts, err := s.store.ListAccounts(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, "accounts", "Email accounts", "accounts", map[string]any{"Accounts": accounts})
}

type accountFormData struct {
	Account store.Account
	Regions []string
	Errors  []string
	IsNew   bool
}

func (s *Server) handleAccountForm(w http.ResponseWriter, r *http.Request) {
	data := accountFormData{IsNew: r.PathValue("id") == "", Account: store.Account{Provider: mailer.ProviderGmail, DailyLimit: 100, Enabled: true, Region: "com"}}
	if !data.IsNew {
		a, err := s.store.GetAccount(r.Context(), r.PathValue("id"))
		if errors.Is(err, store.ErrNotFound) {
			s.notFound(w, r)
			return
		}
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		data.Account = a
	} else if p := r.URL.Query().Get("provider"); p == mailer.ProviderZoho {
		data.Account.Provider = p
	}
	s.renderAccountForm(w, r, data)
}

func (s *Server) renderAccountForm(w http.ResponseWriter, r *http.Request, data accountFormData) {
	data.Regions = mailer.ZohoRegions()
	title := "Connect an email account"
	if !data.IsNew {
		title = data.Account.Email
	}
	s.render(w, r, "account_form", title, "accounts", data)
}

func (s *Server) handleSaveAccount(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	isNew := id == ""
	var current store.Account
	if !isNew {
		var err error
		current, err = s.store.GetAccount(ctx, id)
		if errors.Is(err, store.ErrNotFound) {
			s.notFound(w, r)
			return
		}
		if err != nil {
			s.serverError(w, r, err)
			return
		}
	}
	a := store.Account{
		ID:         id,
		Label:      strings.TrimSpace(r.FormValue("label")),
		Provider:   r.FormValue("provider"),
		FromName:   strings.TrimSpace(r.FormValue("from_name")),
		ReplyTo:    strings.TrimSpace(r.FormValue("reply_to")),
		Region:     strings.TrimSpace(r.FormValue("region")),
		DailyLimit: atoiDefault(r.FormValue("daily_limit"), 100),
		Enabled:    r.FormValue("enabled") != "",
		Email:      r.FormValue("email"),
	}
	if !isNew {
		a.Provider, a.Email = current.Provider, current.Email
	}
	data := accountFormData{Account: a, IsNew: isNew}
	if a.Provider != mailer.ProviderGmail && a.Provider != mailer.ProviderZoho {
		data.Errors = append(data.Errors, "Choose Gmail or Zoho Mail.")
	}
	if isNew {
		email, err := normalizeEmail(a.Email)
		if err != nil {
			data.Errors = append(data.Errors, "Mailbox address: "+err.Error())
		}
		a.Email = email
	}
	if a.Provider == mailer.ProviderZoho {
		if a.Region == "" {
			a.Region = "com"
		}
		if !mailer.ValidRegion(a.Region) {
			data.Errors = append(data.Errors, "Choose your Zoho data centre.")
		}
		a.ReplyTo = ""
	} else {
		a.Region = ""
	}
	if a.ReplyTo != "" {
		if rt, err := normalizeEmail(a.ReplyTo); err != nil {
			data.Errors = append(data.Errors, "Reply-to: "+err.Error())
		} else {
			a.ReplyTo = rt
		}
	}
	if len(a.Label) > 120 || len(a.FromName) > 120 || strings.ContainsAny(a.FromName, "\r\n") {
		data.Errors = append(data.Errors, "Label and sender name must be single lines under 120 characters.")
	}
	if a.DailyLimit < 1 || a.DailyLimit > 2000 {
		data.Errors = append(data.Errors, "Daily limit must be between 1 and 2000.")
	}
	creds := campaign.Credentials{
		ClientID:     strings.TrimSpace(r.FormValue("client_id")),
		ClientSecret: strings.TrimSpace(r.FormValue("client_secret")),
		RefreshToken: strings.TrimSpace(r.FormValue("refresh_token")),
	}
	anyCred := creds.ClientID != "" || creds.ClientSecret != "" || creds.RefreshToken != ""
	allCred := creds.ClientID != "" && creds.ClientSecret != "" && creds.RefreshToken != ""
	if (isNew || anyCred) && !allCred {
		data.Errors = append(data.Errors, "Enter the client ID, client secret and refresh token together.")
	}
	data.Account = a
	if len(data.Errors) > 0 {
		w.WriteHeader(http.StatusUnprocessableEntity)
		s.renderAccountForm(w, r, data)
		return
	}

	if isNew {
		newID, err := s.store.NewAccountID(ctx)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		a.ID = newID
	}
	if allCred {
		sealed, err := campaign.SealCredentials(s.vault, a.ID, creds)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		a.Ciphertext = sealed
	}
	var err error
	if isNew {
		err = s.store.CreateAccount(ctx, a)
	} else {
		err = s.store.UpdateAccount(ctx, a)
	}
	if errors.Is(err, store.ErrDuplicate) {
		data.Errors = append(data.Errors, a.Email+" is already connected.")
		w.WriteHeader(http.StatusConflict)
		s.renderAccountForm(w, r, data)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.invalidateInbox()
	if allCred || (!isNew && a.Region != current.Region) {
		kind, msg := s.verifyAccount(ctx, a.ID)
		s.redirect(w, r, "/accounts", kind, msg)
		return
	}
	s.redirect(w, r, "/accounts", "ok", "Saved "+a.Email+".")
}

// verifyAccount checks credentials with the provider and records the result.
func (s *Server) verifyAccount(ctx context.Context, id string) (kind, message string) {
	stored, err := s.store.GetAccount(ctx, id)
	if err != nil {
		return "error", "Account not found."
	}
	acct, err := campaign.AccountFor(s.vault, stored)
	if err != nil {
		_ = s.store.SetAccountStatus(ctx, id, "error", err.Error(), "", "")
		return "error", err.Error()
	}
	vctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	result, err := s.mail.Verify(vctx, acct)
	if err != nil {
		_ = s.store.SetAccountStatus(ctx, id, "error", err.Error(), "", "")
		return "error", "Couldn't connect " + stored.Email + ": " + err.Error()
	}
	status, msg := "ok", "Connected. Sending and inbox are ready."
	if result.Warning != "" {
		status, msg = "warning", result.Warning
	}
	if err := s.store.SetAccountStatus(ctx, id, status, msg, result.ZohoAccountID, result.ZohoInboxFolderID); err != nil {
		return "error", "Verified, but saving the result failed: " + err.Error()
	}
	s.invalidateInbox()
	if status == "warning" {
		return "info", stored.Email + " connected with a warning: " + msg
	}
	return "ok", stored.Email + " is connected."
}

func (s *Server) handleVerifyAccount(w http.ResponseWriter, r *http.Request) {
	kind, msg := s.verifyAccount(r.Context(), r.PathValue("id"))
	s.redirect(w, r, back(r, "/accounts"), kind, msg)
}

func (s *Server) handleTestAccount(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	stored, err := s.store.GetAccount(ctx, r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		s.notFound(w, r)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	to, err := normalizeEmail(r.FormValue("to"))
	if err != nil {
		s.redirect(w, r, "/accounts", "error", "Test recipient: "+err.Error())
		return
	}
	acct, err := campaign.AccountFor(s.vault, stored)
	if err != nil {
		s.redirect(w, r, "/accounts", "error", err.Error())
		return
	}
	sctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	_, err = s.mail.Send(sctx, acct, mailer.Message{
		To:      to,
		Subject: "Mail Studio test from " + stored.Email,
		Text: "This is a test message from Mail Studio.\n\nIf you received it, " + stored.Email +
			" can send campaign emails.\n",
	})
	if err != nil {
		s.redirect(w, r, "/accounts", "error", "Test send failed: "+err.Error())
		return
	}
	s.log.Info("test email sent", "account", stored.ID)
	s.redirect(w, r, "/accounts", "ok", "Test email sent from "+stored.Email+" to "+to+".")
}

func (s *Server) handleDeleteAccount(w http.ResponseWriter, r *http.Request) {
	stored, err := s.store.GetAccount(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		s.notFound(w, r)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if err := s.store.DeleteAccount(r.Context(), stored.ID); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.invalidateInbox()
	s.redirect(w, r, "/accounts", "ok", "Disconnected "+stored.Email+". Its stored credentials were deleted.")
}
