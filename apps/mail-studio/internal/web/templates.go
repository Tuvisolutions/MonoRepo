package web

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/rajchodisetti/restaurant-platform/apps/mail-studio/internal/campaign"
	"github.com/rajchodisetti/restaurant-platform/apps/mail-studio/internal/merge"
	"github.com/rajchodisetti/restaurant-platform/apps/mail-studio/internal/store"
)

func jsonUnmarshal(raw []byte, dest any) error {
	if len(raw) == 0 {
		return nil
	}
	return json.Unmarshal(raw, dest)
}

func (s *Server) handleTemplates(w http.ResponseWriter, r *http.Request) {
	items, err := s.store.ListTemplates(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, "templates", "Templates", "templates", map[string]any{"Templates": items})
}

type templateFormData struct {
	Template     store.Template
	Placeholders []store.Placeholder
	Samples      []store.Client
	Errors       []string
	IsNew        bool
}

func (s *Server) handleTemplateForm(w http.ResponseWriter, r *http.Request) {
	data := templateFormData{IsNew: r.PathValue("id") == "", Template: store.Template{Format: "text"}}
	if !data.IsNew {
		t, err := s.store.GetTemplate(r.Context(), r.PathValue("id"))
		if errors.Is(err, store.ErrNotFound) {
			s.notFound(w, r)
			return
		}
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		data.Template = t
	} else {
		data.Template.Subject = "Quick question for {{company | your team}}"
		data.Template.Body = "Hi {{first_name}},\n\n\n\nBest regards,\n"
	}
	s.renderTemplateForm(w, r, data)
}

func (s *Server) renderTemplateForm(w http.ResponseWriter, r *http.Request, data templateFormData) {
	var err error
	if data.Placeholders, err = s.store.ListPlaceholders(r.Context()); err != nil {
		s.serverError(w, r, err)
		return
	}
	if data.Samples, _, err = s.store.SearchClients(r.Context(), store.ClientFilter{Limit: 25}); err != nil {
		s.serverError(w, r, err)
		return
	}
	title := "New template"
	if !data.IsNew {
		title = data.Template.Name
	}
	s.render(w, r, "template_form", title, "templates", data)
}

func (s *Server) handleSaveTemplate(w http.ResponseWriter, r *http.Request) {
	t := store.Template{
		ID:      r.PathValue("id"),
		Name:    strings.TrimSpace(r.FormValue("name")),
		Subject: strings.TrimSpace(r.FormValue("subject")),
		Body:    strings.ReplaceAll(r.FormValue("body"), "\r\n", "\n"),
		Format:  r.FormValue("format"),
	}
	if t.Format != "html" {
		t.Format = "text"
	}
	data := templateFormData{Template: t, IsNew: t.ID == ""}
	if t.Name == "" || len(t.Name) > 160 {
		data.Errors = append(data.Errors, "Give the template a name (max 160 characters).")
	}
	if t.Subject == "" || len(t.Subject) > 998 || strings.ContainsAny(t.Subject, "\r\n") {
		data.Errors = append(data.Errors, "The subject is required and must be a single line.")
	}
	if strings.TrimSpace(t.Body) == "" || len(t.Body) > 200000 {
		data.Errors = append(data.Errors, "The body is required (max 200,000 characters).")
	}
	placeholders, err := s.store.ListPlaceholders(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if unknown := merge.Unknown(campaign.Defs(placeholders), t.Subject, t.Body); len(unknown) > 0 {
		data.Errors = append(data.Errors, "Unknown placeholders: {{"+strings.Join(unknown, "}}, {{")+
			"}}. Create them on the Placeholders page or fix the spelling.")
	}
	if len(data.Errors) > 0 {
		w.WriteHeader(http.StatusUnprocessableEntity)
		s.renderTemplateForm(w, r, data)
		return
	}
	id, err := s.store.SaveTemplate(r.Context(), t)
	if errors.Is(err, store.ErrNotFound) {
		s.notFound(w, r)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.redirect(w, r, "/templates/"+id, "ok", "Template saved.")
}

func (s *Server) handleDeleteTemplate(w http.ResponseWriter, r *http.Request) {
	err := s.store.DeleteTemplate(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		s.notFound(w, r)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.redirect(w, r, "/templates", "ok", "Template deleted. Approved campaigns keep their own copy.")
}

type previewResponse struct {
	Subject string   `json:"subject"`
	HTML    string   `json:"html"`
	Text    string   `json:"text"`
	Missing []string `json:"missing"`
	Unknown []string `json:"unknown"`
	Sample  string   `json:"sample"`
}

// handlePreviewTemplate renders unsaved copy against a sample client so the
// editor preview uses exactly the server's merge rules.
func (s *Server) handlePreviewTemplate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Subject  string `json:"subject"`
		Body     string `json:"body"`
		Format   string `json:"format"`
		ClientID string `json:"client_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	placeholders, err := s.store.ListPlaceholders(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	defs := campaign.Defs(placeholders)
	email, fields, sample := "jordan@example.com", map[string]string{}, "Example values"
	if req.ClientID != "" {
		if c, err := s.store.GetClient(r.Context(), req.ClientID); err == nil {
			email, fields, sample = c.Email, c.Fields, c.Email
		}
	} else {
		for _, p := range placeholders {
			if !p.IsSystem {
				fields[p.Key] = sampleValue(p)
			}
		}
	}
	msg := campaign.Compose(req.Subject, req.Body, req.Format, email, fields, defs)
	resp := previewResponse{
		Subject: msg.Subject, Text: msg.Text, Sample: sample,
		Missing: campaign.Missing(req.Subject, req.Body, email, fields, defs),
		Unknown: merge.Unknown(defs, req.Subject, req.Body),
	}
	if req.Format == "html" {
		resp.HTML = msg.HTML
	} else {
		resp.HTML = merge.TextToHTML(msg.Text)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(resp)
}

func sampleValue(p store.Placeholder) string {
	switch p.Key {
	case "first_name":
		return "Jordan"
	case "last_name":
		return "Lee"
	case "company":
		return "Acme Bakery"
	case "city":
		return "Sydney"
	}
	return "‹" + p.Label + "›"
}
