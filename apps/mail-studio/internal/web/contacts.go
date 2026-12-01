package web

import (
	"errors"
	"net/http"
	"net/mail"
	"net/url"
	"strings"

	"github.com/rajchodisetti/restaurant-platform/apps/mail-studio/internal/merge"
	"github.com/rajchodisetti/restaurant-platform/apps/mail-studio/internal/store"
)

// normalizeEmail returns the lower-case bare address or an error.
func normalizeEmail(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("email is required")
	}
	addr, err := mail.ParseAddress(raw)
	if err != nil {
		return "", errors.New("not a valid email address")
	}
	email := strings.ToLower(addr.Address)
	at := strings.LastIndex(email, "@")
	if at < 1 || !strings.Contains(email[at+1:], ".") || len(email) > 320 {
		return "", errors.New("not a valid email address")
	}
	return email, nil
}

// --------------------------------------------------------------- placeholders

func (s *Server) handlePlaceholders(w http.ResponseWriter, r *http.Request) {
	items, err := s.store.ListPlaceholders(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, "placeholders", "Placeholders", "placeholders", map[string]any{"Placeholders": items})
}

func (s *Server) handleCreatePlaceholder(w http.ResponseWriter, r *http.Request) {
	label := strings.TrimSpace(r.FormValue("label"))
	key := strings.TrimSpace(strings.ToLower(r.FormValue("key")))
	if key == "" {
		key = merge.Slug(label)
	}
	if label == "" {
		label = key
	}
	if !merge.ValidKey(key) {
		s.redirect(w, r, "/placeholders", "error",
			"Placeholder keys start with a letter and use only lowercase letters, numbers and underscores (max 48).")
		return
	}
	if len(label) > 120 || len(r.FormValue("fallback")) > 500 {
		s.redirect(w, r, "/placeholders", "error", "Label or fallback is too long.")
		return
	}
	err := s.store.CreatePlaceholder(r.Context(), key, label, strings.TrimSpace(r.FormValue("fallback")))
	if errors.Is(err, store.ErrDuplicate) {
		s.redirect(w, r, "/placeholders", "error", "A placeholder called {{"+key+"}} already exists.")
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.redirect(w, r, "/placeholders", "ok", "Added {{"+key+"}}.")
}

func (s *Server) handleUpdatePlaceholder(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	label := strings.TrimSpace(r.FormValue("label"))
	if label == "" || len(label) > 120 || len(r.FormValue("fallback")) > 500 {
		s.redirect(w, r, "/placeholders", "error", "Labels are required (max 120 characters).")
		return
	}
	err := s.store.UpdatePlaceholder(r.Context(), key, label, strings.TrimSpace(r.FormValue("fallback")))
	if errors.Is(err, store.ErrNotFound) {
		s.notFound(w, r)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.redirect(w, r, "/placeholders", "ok", "Saved {{"+key+"}}.")
}

func (s *Server) handleDeletePlaceholder(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	err := s.store.DeletePlaceholder(r.Context(), key)
	if errors.Is(err, store.ErrNotFound) {
		s.redirect(w, r, "/placeholders", "error", "That placeholder can't be deleted.")
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.redirect(w, r, "/placeholders", "ok", "Deleted {{"+key+"}} and its stored client values.")
}

// --------------------------------------------------------------------- clients

const clientsPerPage = 50

func (s *Server) handleClients(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	pageNum := atoiDefault(q.Get("page"), 1)
	if pageNum < 1 {
		pageNum = 1
	}
	filter := store.ClientFilter{ListID: q.Get("list"), Query: q.Get("q"), Limit: clientsPerPage, Offset: (pageNum - 1) * clientsPerPage}
	clients, total, err := s.store.SearchClients(r.Context(), filter)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.serverError(w, r, err)
		return
	}
	lists, err := s.store.ListLists(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	placeholders, err := s.store.ListPlaceholders(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	var columns []store.Placeholder
	for _, p := range placeholders {
		if !p.IsSystem && len(columns) < 4 {
			columns = append(columns, p)
		}
	}
	pages := (total + clientsPerPage - 1) / clientsPerPage
	pageURL := func(n int) string {
		v := url.Values{}
		if filter.ListID != "" {
			v.Set("list", filter.ListID)
		}
		if filter.Query != "" {
			v.Set("q", filter.Query)
		}
		v.Set("page", itoaStr(n))
		return "/clients?" + v.Encode()
	}
	data := map[string]any{
		"Clients": clients, "Total": total, "Lists": lists, "Columns": columns,
		"ListID": filter.ListID, "Query": filter.Query, "Page": pageNum, "Pages": pages,
		"Back": r.URL.RequestURI(),
	}
	if pageNum > 1 {
		data["PrevURL"] = pageURL(pageNum - 1)
	}
	if pageNum < pages {
		data["NextURL"] = pageURL(pageNum + 1)
	}
	s.render(w, r, "clients", "Clients", "clients", data)
}

type clientFormData struct {
	Client       store.Client
	Lists        []store.List
	Placeholders []store.Placeholder
	Errors       []string
	IsNew        bool
}

func (s *Server) handleClientForm(w http.ResponseWriter, r *http.Request) {
	data := clientFormData{IsNew: r.PathValue("id") == ""}
	if !data.IsNew {
		c, err := s.store.GetClient(r.Context(), r.PathValue("id"))
		if errors.Is(err, store.ErrNotFound) {
			s.notFound(w, r)
			return
		}
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		data.Client = c
	} else {
		data.Client.ListID = r.URL.Query().Get("list")
		data.Client.Fields = map[string]string{}
	}
	s.renderClientForm(w, r, data)
}

func (s *Server) renderClientForm(w http.ResponseWriter, r *http.Request, data clientFormData) {
	var err error
	if data.Lists, err = s.store.ListLists(r.Context()); err != nil {
		s.serverError(w, r, err)
		return
	}
	if data.Placeholders, err = s.store.ListPlaceholders(r.Context()); err != nil {
		s.serverError(w, r, err)
		return
	}
	title := "Add client"
	if !data.IsNew {
		title = "Edit client"
	}
	s.render(w, r, "client_form", title, "clients", data)
}

func (s *Server) handleSaveClient(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	placeholders, err := s.store.ListPlaceholders(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	fields := map[string]string{}
	for _, p := range placeholders {
		if p.IsSystem {
			continue
		}
		if v := strings.TrimSpace(r.FormValue("f_" + p.Key)); v != "" {
			if len(v) > 2000 {
				v = v[:2000]
			}
			fields[p.Key] = v
		}
	}
	listID := r.FormValue("list_id")
	data := clientFormData{IsNew: id == "", Client: store.Client{ID: id, ListID: listID, Email: r.FormValue("email"), Fields: fields}}
	email, err := normalizeEmail(r.FormValue("email"))
	if err != nil {
		data.Errors = append(data.Errors, "Email: "+err.Error())
	}
	if listID == "" {
		data.Errors = append(data.Errors, "Choose a list.")
	}
	if len(data.Errors) > 0 {
		w.WriteHeader(http.StatusUnprocessableEntity)
		s.renderClientForm(w, r, data)
		return
	}
	if id == "" {
		_, err = s.store.CreateClient(r.Context(), listID, email, fields)
	} else {
		err = s.store.UpdateClient(r.Context(), id, listID, email, fields)
	}
	switch {
	case errors.Is(err, store.ErrDuplicate):
		data.Errors = append(data.Errors, email+" is already in that list.")
		w.WriteHeader(http.StatusConflict)
		s.renderClientForm(w, r, data)
		return
	case errors.Is(err, store.ErrNotFound):
		s.notFound(w, r)
		return
	case err != nil:
		s.serverError(w, r, err)
		return
	}
	if r.FormValue("again") != "" {
		s.redirect(w, r, "/clients/new?list="+url.QueryEscape(listID), "ok", "Saved "+email+". Add the next one.")
		return
	}
	s.redirect(w, r, "/clients?list="+url.QueryEscape(listID), "ok", "Saved "+email+".")
}

func (s *Server) handleDeleteClients(w http.ResponseWriter, r *http.Request) {
	ids := r.Form["ids"]
	if len(ids) == 0 {
		s.redirect(w, r, back(r, "/clients"), "error", "Select at least one client.")
		return
	}
	n, err := s.store.DeleteClients(r.Context(), ids)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.serverError(w, r, err)
		return
	}
	s.redirect(w, r, back(r, "/clients"), "ok", "Deleted "+itoaStr(int(n))+" "+plural(int(n), "client", "clients")+".")
}

func (s *Server) handleToggleOptOut(w http.ResponseWriter, r *http.Request) {
	c, err := s.store.GetClient(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		s.notFound(w, r)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if c.OptedOut {
		err = s.store.RemoveOptOut(r.Context(), c.Email)
	} else {
		err = s.store.AddOptOut(r.Context(), c.Email, "Marked from client record", sessionFrom(r).User.ID)
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	msg := c.Email + " will no longer receive campaign emails."
	if c.OptedOut {
		msg = c.Email + " can receive campaign emails again."
	}
	s.redirect(w, r, back(r, "/clients/"+c.ID), "ok", msg)
}

// ----------------------------------------------------------------------- lists

func (s *Server) handleLists(w http.ResponseWriter, r *http.Request) {
	lists, err := s.store.ListLists(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, "lists", "Lists", "clients", map[string]any{"Lists": lists})
}

func (s *Server) handleCreateList(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" || len(name) > 120 {
		s.redirect(w, r, "/lists", "error", "List names need 1–120 characters.")
		return
	}
	l, err := s.store.CreateList(r.Context(), name)
	if errors.Is(err, store.ErrDuplicate) {
		s.redirect(w, r, "/lists", "error", "A list with that name already exists.")
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.redirect(w, r, "/clients?list="+l.ID, "ok", "Created list "+name+".")
}

func (s *Server) handleRenameList(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" || len(name) > 120 {
		s.redirect(w, r, "/lists", "error", "List names need 1–120 characters.")
		return
	}
	err := s.store.RenameList(r.Context(), r.PathValue("id"), name)
	switch {
	case errors.Is(err, store.ErrDuplicate):
		s.redirect(w, r, "/lists", "error", "A list with that name already exists.")
	case errors.Is(err, store.ErrNotFound):
		s.notFound(w, r)
	case err != nil:
		s.serverError(w, r, err)
	default:
		s.redirect(w, r, "/lists", "ok", "Renamed to "+name+".")
	}
}

func (s *Server) handleDeleteList(w http.ResponseWriter, r *http.Request) {
	l, err := s.store.GetList(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		s.notFound(w, r)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if r.FormValue("confirm") != l.Name {
		s.redirect(w, r, "/lists", "error", "Type the list name exactly to confirm deleting it.")
		return
	}
	if err := s.store.DeleteList(r.Context(), l.ID); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.redirect(w, r, "/lists", "ok", "Deleted "+l.Name+" and its "+itoaStr(l.ClientCount)+" "+plural(l.ClientCount, "client", "clients")+".")
}

// -------------------------------------------------------------------- opt-outs

func (s *Server) handleOptOuts(w http.ResponseWriter, r *http.Request) {
	items, err := s.store.ListOptOuts(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, "optouts", "Do-not-contact", "clients", map[string]any{"OptOuts": items})
}

func (s *Server) handleAddOptOut(w http.ResponseWriter, r *http.Request) {
	var added, invalid int
	for _, raw := range strings.FieldsFunc(r.FormValue("emails"), func(c rune) bool {
		return c == ',' || c == ';' || c == '\n' || c == '\r' || c == ' ' || c == '\t'
	}) {
		email, err := normalizeEmail(raw)
		if err != nil {
			invalid++
			continue
		}
		if err := s.store.AddOptOut(r.Context(), email, strings.TrimSpace(r.FormValue("note")), sessionFrom(r).User.ID); err != nil {
			s.serverError(w, r, err)
			return
		}
		added++
	}
	msg := "Added " + itoaStr(added) + " " + plural(added, "address", "addresses") + " to do-not-contact."
	if invalid > 0 {
		msg += " Skipped " + itoaStr(invalid) + " invalid."
	}
	s.redirect(w, r, "/optouts", "ok", msg)
}

func (s *Server) handleRemoveOptOut(w http.ResponseWriter, r *http.Request) {
	email := strings.ToLower(strings.TrimSpace(r.FormValue("email")))
	if err := s.store.RemoveOptOut(r.Context(), email); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.redirect(w, r, "/optouts", "ok", "Removed "+email+" from do-not-contact.")
}

func itoaStr(n int) string { return templateFuncs["itoa"].(func(int) string)(n) }

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
