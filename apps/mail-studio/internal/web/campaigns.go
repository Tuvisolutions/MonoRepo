package web

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/rajchodisetti/restaurant-platform/apps/mail-studio/internal/campaign"
	"github.com/rajchodisetti/restaurant-platform/apps/mail-studio/internal/merge"
	"github.com/rajchodisetti/restaurant-platform/apps/mail-studio/internal/store"
)

func (s *Server) handleCampaigns(w http.ResponseWriter, r *http.Request) {
	items, err := s.store.ListCampaigns(r.Context(), 200)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, "campaigns", "Campaigns", "campaigns", map[string]any{"Campaigns": items})
}

type campaignFormData struct {
	Campaign  store.Campaign
	Templates []store.Template
	Lists     []store.List
	Accounts  []store.Account
	Errors    []string
	IsNew     bool
}

func (s *Server) handleCampaignForm(w http.ResponseWriter, r *http.Request) {
	data := campaignFormData{IsNew: r.PathValue("id") == "",
		Campaign: store.Campaign{DelaySeconds: 60, SkipMissing: true, Format: "text"}}
	if !data.IsNew {
		c, err := s.store.GetCampaign(r.Context(), r.PathValue("id"))
		if errors.Is(err, store.ErrNotFound) {
			s.notFound(w, r)
			return
		}
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		if c.Status != "draft" {
			s.redirect(w, r, "/campaigns/"+c.ID, "error", "Only draft campaigns can be edited.")
			return
		}
		data.Campaign = c
	} else {
		q := r.URL.Query()
		data.Campaign.TemplateID = q.Get("template")
		data.Campaign.ListID = q.Get("list")
	}
	s.renderCampaignForm(w, r, data)
}

func (s *Server) renderCampaignForm(w http.ResponseWriter, r *http.Request, data campaignFormData) {
	var err error
	if data.Templates, err = s.store.ListTemplates(r.Context()); err != nil {
		s.serverError(w, r, err)
		return
	}
	if data.Lists, err = s.store.ListLists(r.Context()); err != nil {
		s.serverError(w, r, err)
		return
	}
	if data.Accounts, err = s.store.ListAccounts(r.Context()); err != nil {
		s.serverError(w, r, err)
		return
	}
	if data.IsNew && len(data.Campaign.AccountIDs) == 0 {
		for _, a := range data.Accounts {
			if a.Enabled && a.Status != "error" {
				data.Campaign.AccountIDs = append(data.Campaign.AccountIDs, a.ID)
			}
		}
	}
	title := "New campaign"
	if !data.IsNew {
		title = "Edit " + data.Campaign.Name
	}
	s.render(w, r, "campaign_form", title, "campaigns", data)
}

func (s *Server) handleSaveCampaign(w http.ResponseWriter, r *http.Request) {
	audience := r.FormValue("audience")
	c := store.Campaign{
		ID:           r.PathValue("id"),
		Name:         strings.TrimSpace(r.FormValue("name")),
		TemplateID:   r.FormValue("template_id"),
		AllLists:     audience == "all",
		SkipMissing:  r.FormValue("skip_missing") != "",
		DelaySeconds: atoiDefault(r.FormValue("delay_seconds"), 60),
		AccountIDs:   r.Form["account_ids"],
	}
	if !c.AllLists {
		c.ListID = audience
	}
	data := campaignFormData{Campaign: c, IsNew: c.ID == ""}
	if c.Name == "" || len(c.Name) > 160 {
		data.Errors = append(data.Errors, "Name the campaign (max 160 characters).")
	}
	if c.TemplateID == "" {
		data.Errors = append(data.Errors, "Choose a template.")
	}
	if !c.AllLists && c.ListID == "" {
		data.Errors = append(data.Errors, "Choose who receives it.")
	}
	if len(c.AccountIDs) == 0 {
		data.Errors = append(data.Errors, "Pick at least one sending account.")
	}
	if c.DelaySeconds < 5 || c.DelaySeconds > 3600 {
		data.Errors = append(data.Errors, "The gap between emails must be 5–3600 seconds.")
	}
	if len(data.Errors) > 0 {
		w.WriteHeader(http.StatusUnprocessableEntity)
		s.renderCampaignForm(w, r, data)
		return
	}
	id, err := s.store.SaveDraft(r.Context(), c, sessionFrom(r).User.ID)
	switch {
	case errors.Is(err, store.ErrConflict):
		s.redirect(w, r, "/campaigns/"+c.ID, "error", "This campaign is no longer a draft.")
		return
	case errors.Is(err, store.ErrNotFound):
		data.Errors = append(data.Errors, "The template, list or account you picked no longer exists.")
		w.WriteHeader(http.StatusUnprocessableEntity)
		s.renderCampaignForm(w, r, data)
		return
	case err != nil:
		s.serverError(w, r, err)
		return
	}
	s.redirect(w, r, "/campaigns/"+id, "ok", "Draft saved. Review the preview, then approve to start sending.")
}

type previewItem struct {
	Email   string
	Subject string
	HTML    string
	Text    string
	Missing []string
	Fields  map[string]string
}

type audienceSummary struct {
	Total        int
	Sendable     int
	MissingCount int
	OptedOut     int
	MissingKeys  []string
	Preview      []previewItem
	Unknown      []string
	Template     *store.Template
}

// buildAudience renders the draft against its audience.
func (s *Server) buildAudience(ctx context.Context, c store.Campaign, previewCount int) (audienceSummary, []store.RecipientInput, error) {
	var sum audienceSummary
	if c.TemplateID == "" {
		return sum, nil, nil
	}
	t, err := s.store.GetTemplate(ctx, c.TemplateID)
	if err != nil {
		return sum, nil, err
	}
	sum.Template = &t
	placeholders, err := s.store.ListPlaceholders(ctx)
	if err != nil {
		return sum, nil, err
	}
	defs := campaign.Defs(placeholders)
	sum.Unknown = merge.Unknown(defs, t.Subject, t.Body)
	clients, optedOut, err := s.store.AudienceClients(ctx, c.ListID, c.AllLists)
	if err != nil {
		return sum, nil, err
	}
	sum.OptedOut = optedOut
	sum.Total = len(clients)
	keySeen := map[string]bool{}
	recipients := make([]store.RecipientInput, 0, len(clients))
	for _, cl := range clients {
		missing := campaign.Missing(t.Subject, t.Body, cl.Email, cl.Fields, defs)
		in := store.RecipientInput{ClientID: cl.ID, Email: cl.Email, Fields: cl.Fields}
		if len(missing) > 0 {
			sum.MissingCount++
			for _, k := range missing {
				if !keySeen[k] {
					keySeen[k] = true
					sum.MissingKeys = append(sum.MissingKeys, k)
				}
			}
			if c.SkipMissing {
				in.Skip = "Missing values for {{" + strings.Join(missing, "}}, {{") + "}}"
			}
		}
		if in.Skip == "" {
			sum.Sendable++
		}
		recipients = append(recipients, in)
		if len(sum.Preview) < previewCount && in.Skip == "" {
			msg := campaign.Compose(t.Subject, t.Body, t.Format, cl.Email, cl.Fields, defs)
			item := previewItem{Email: cl.Email, Subject: msg.Subject, Text: msg.Text, Missing: missing, Fields: cl.Fields}
			if t.Format == "html" {
				item.HTML = msg.HTML
			}
			sum.Preview = append(sum.Preview, item)
		}
	}
	return sum, recipients, nil
}

func (s *Server) handleCampaign(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	c, err := s.store.GetCampaign(ctx, r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		s.notFound(w, r)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	accounts, err := s.store.ListAccounts(ctx)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	var attached []store.Account
	for _, a := range accounts {
		for _, id := range c.AccountIDs {
			if a.ID == id {
				attached = append(attached, a)
			}
		}
	}
	data := map[string]any{"Campaign": c, "Accounts": attached}
	if c.Status == "draft" {
		sum, _, err := s.buildAudience(ctx, c, 3)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			s.serverError(w, r, err)
			return
		}
		data["Audience"] = sum
	} else {
		status := r.URL.Query().Get("status")
		switch status {
		case "pending", "sending", "sent", "failed", "skipped":
		default:
			status = ""
		}
		pageNum := atoiDefault(r.URL.Query().Get("page"), 1)
		if pageNum < 1 {
			pageNum = 1
		}
		recipients, total, err := s.store.Recipients(ctx, c.ID, status, 100, (pageNum-1)*100)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		data["Recipients"] = recipients
		data["RecipientTotal"] = total
		data["Filter"] = status
		data["Page"] = pageNum
		data["HasMore"] = pageNum*100 < total
		data["Live"] = c.Status == "sending"
	}
	s.render(w, r, "campaign", c.Name, "campaigns", data)
}

func (s *Server) handleTestCampaign(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	c, err := s.store.GetCampaign(ctx, r.PathValue("id"))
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
		s.redirect(w, r, "/campaigns/"+c.ID, "error", "Test recipient: "+err.Error())
		return
	}
	accountID := r.FormValue("account_id")
	stored, err := s.store.GetAccount(ctx, accountID)
	if err != nil {
		s.redirect(w, r, "/campaigns/"+c.ID, "error", "Choose a sending account for the test.")
		return
	}
	subject, body, format := c.Subject, c.Body, c.Format
	if c.Status == "draft" {
		t, err := s.store.GetTemplate(ctx, c.TemplateID)
		if err != nil {
			s.redirect(w, r, "/campaigns/"+c.ID, "error", "The campaign has no template.")
			return
		}
		subject, body, format = t.Subject, t.Body, t.Format
	}
	sum, _, err := s.buildAudience(ctx, store.Campaign{TemplateID: c.TemplateID, ListID: c.ListID, AllLists: c.AllLists, SkipMissing: true}, 1)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	placeholders, err := s.store.ListPlaceholders(ctx)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	email, fields := to, map[string]string{}
	if len(sum.Preview) > 0 {
		email, fields = sum.Preview[0].Email, sum.Preview[0].Fields
	}
	msg := campaign.Compose(subject, body, format, email, fields, campaign.Defs(placeholders))
	msg.To = to
	msg.Subject = "[TEST] " + msg.Subject
	acct, err := campaign.AccountFor(s.vault, stored)
	if err != nil {
		s.redirect(w, r, "/campaigns/"+c.ID, "error", err.Error())
		return
	}
	sctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	if _, err := s.mail.Send(sctx, acct, msg); err != nil {
		s.redirect(w, r, "/campaigns/"+c.ID, "error", "Test send failed: "+err.Error())
		return
	}
	s.redirect(w, r, "/campaigns/"+c.ID, "ok", "Test sent to "+to+" using "+email+"'s values.")
}

func (s *Server) handleApproveCampaign(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	c, err := s.store.GetCampaign(ctx, r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		s.notFound(w, r)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if c.Status != "draft" {
		s.redirect(w, r, "/campaigns/"+c.ID, "error", "This campaign was already approved.")
		return
	}
	if r.FormValue("confirm") == "" {
		s.redirect(w, r, "/campaigns/"+c.ID, "error", "Tick the confirmation box to approve sending.")
		return
	}
	sum, recipients, err := s.buildAudience(ctx, c, 0)
	if err != nil {
		s.redirect(w, r, "/campaigns/"+c.ID, "error", "The campaign's template is missing. Edit the draft.")
		return
	}
	if len(sum.Unknown) > 0 {
		s.redirect(w, r, "/campaigns/"+c.ID, "error", "The template uses unknown placeholders. Fix the template first.")
		return
	}
	if sum.Sendable == 0 {
		s.redirect(w, r, "/campaigns/"+c.ID, "error", "No recipients can be sent to. Check the list and missing values.")
		return
	}
	if expected := atoiDefault(r.FormValue("expected"), -1); expected != sum.Sendable {
		s.redirect(w, r, "/campaigns/"+c.ID, "error", "The audience changed since you loaded this page. Review it again.")
		return
	}
	t := sum.Template
	err = s.store.Approve(ctx, c.ID, sessionFrom(r).User.ID, t.Subject, t.Body, t.Format, recipients)
	if errors.Is(err, store.ErrConflict) {
		s.redirect(w, r, "/campaigns/"+c.ID, "error", "This campaign was already approved.")
		return
	}
	if err != nil {
		s.redirect(w, r, "/campaigns/"+c.ID, "error", err.Error())
		return
	}
	s.log.Info("campaign approved", "campaign", c.ID, "recipients", sum.Sendable, "user", sessionFrom(r).User.ID)
	s.redirect(w, r, "/campaigns/"+c.ID, "ok",
		"Approved. Sending to "+itoaStr(sum.Sendable)+" "+plural(sum.Sendable, "recipient", "recipients")+
			", one every "+itoaStr(c.DelaySeconds)+" seconds.")
}

func (s *Server) handleCampaignAction(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	target := "/campaigns/" + id
	var err error
	var msg string
	switch r.PathValue("action") {
	case "pause":
		err, msg = s.store.Transition(ctx, id, []string{"sending"}, "paused", "Paused by "+sessionFrom(r).User.Email), "Paused. Nothing more will send until you resume."
	case "resume":
		err, msg = s.store.Transition(ctx, id, []string{"paused"}, "sending", ""), "Resumed."
	case "cancel":
		err, msg = s.store.Transition(ctx, id, []string{"sending", "paused"}, "cancelled", "Cancelled by "+sessionFrom(r).User.Email), "Cancelled. Unsent recipients stay pending and will not be sent."
	case "retry":
		var n int64
		n, err = s.store.RetryFailed(ctx, id)
		msg = "Requeued " + itoaStr(int(n)) + " failed " + plural(int(n), "recipient", "recipients") + "."
	case "delete":
		err, msg, target = s.store.DeleteCampaign(ctx, id), "Campaign deleted.", "/campaigns"
	default:
		s.notFound(w, r)
		return
	}
	switch {
	case errors.Is(err, store.ErrConflict):
		s.redirect(w, r, "/campaigns/"+id, "error", "That action isn't available in the campaign's current state.")
	case errors.Is(err, store.ErrNotFound):
		s.notFound(w, r)
	case err != nil:
		s.serverError(w, r, err)
	default:
		s.redirect(w, r, target, "ok", msg)
	}
}
