package web

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rajchodisetti/restaurant-platform/apps/mail-studio/internal/campaign"
	"github.com/rajchodisetti/restaurant-platform/apps/mail-studio/internal/mailer"
	"github.com/rajchodisetti/restaurant-platform/apps/mail-studio/internal/store"
)

type inboxCacheEntry struct {
	items []mailer.InboxItem
	err   error
	at    time.Time
}

type messageCacheEntry struct {
	msg *mailer.InboxMessage
	at  time.Time
}

func (s *Server) invalidateInbox() {
	s.cacheMu.Lock()
	s.inboxCache = map[string]inboxCacheEntry{}
	s.cacheMu.Unlock()
}

type inboxRow struct {
	mailer.InboxItem
	AccountID    string
	AccountEmail string
	AccountName  string
	Provider     string
	Client       *store.ClientRef
}

type inboxAccountState struct {
	Account store.Account
	Count   int
	Error   string
}

func (s *Server) fetchInbox(ctx context.Context, a store.Account, limit int, refresh bool) ([]mailer.InboxItem, error) {
	key := a.ID + "|" + itoaStr(limit)
	s.cacheMu.Lock()
	entry, ok := s.inboxCache[key]
	s.cacheMu.Unlock()
	if ok && !refresh && time.Since(entry.at) < inboxCacheTTL {
		return entry.items, entry.err
	}
	acct, err := campaign.AccountFor(s.vault, a)
	if err == nil {
		fctx, cancel := context.WithTimeout(ctx, 25*time.Second)
		entry.items, err = s.mail.ListInbox(fctx, acct, limit)
		cancel()
	}
	entry.err, entry.at = err, time.Now()
	s.cacheMu.Lock()
	s.inboxCache[key] = entry
	s.cacheMu.Unlock()
	return entry.items, err
}

func (s *Server) handleInbox(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()
	limit := atoiDefault(q.Get("limit"), 25)
	if limit < 10 {
		limit = 10
	}
	if limit > 100 {
		limit = 100
	}
	onlyAccount := q.Get("account")
	clientsOnly := q.Get("clients") == "1"
	unreadOnly := q.Get("unread") == "1"
	search := strings.ToLower(strings.TrimSpace(q.Get("q")))
	refresh := q.Get("refresh") == "1"

	accounts, err := s.store.ListAccounts(ctx)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	var selected []store.Account
	for _, a := range accounts {
		if onlyAccount == "" || onlyAccount == a.ID {
			selected = append(selected, a)
		}
	}
	states := make([]inboxAccountState, len(selected))
	results := make([][]mailer.InboxItem, len(selected))
	var wg sync.WaitGroup
	for i, a := range selected {
		states[i].Account = a
		wg.Add(1)
		go func(i int, a store.Account) {
			defer wg.Done()
			items, err := s.fetchInbox(ctx, a, limit, refresh)
			if err != nil {
				states[i].Error = err.Error()
				return
			}
			results[i] = items
			states[i].Count = len(items)
		}(i, a)
	}
	wg.Wait()

	var rows []inboxRow
	emailSet := map[string]bool{}
	for i, items := range results {
		a := selected[i]
		for _, item := range items {
			rows = append(rows, inboxRow{InboxItem: item, AccountID: a.ID, AccountEmail: a.Email,
				AccountName: a.DisplayName(), Provider: a.Provider})
			if item.FromEmail != "" {
				emailSet[strings.ToLower(item.FromEmail)] = true
			}
		}
	}
	emails := make([]string, 0, len(emailSet))
	for e := range emailSet {
		emails = append(emails, e)
	}
	known, err := s.store.ClientsByEmail(ctx, emails)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	filtered := rows[:0]
	clientReplies := 0
	for _, row := range rows {
		if ref, ok := known[strings.ToLower(row.FromEmail)]; ok {
			ref := ref
			row.Client = &ref
			clientReplies++
		}
		if clientsOnly && row.Client == nil {
			continue
		}
		if unreadOnly && !row.Unread {
			continue
		}
		if search != "" && !strings.Contains(strings.ToLower(row.Subject+" "+row.FromName+" "+row.FromEmail+" "+row.Snippet), search) {
			continue
		}
		filtered = append(filtered, row)
	}
	sort.SliceStable(filtered, func(i, j int) bool { return filtered[i].Date.After(filtered[j].Date) })

	filterURL := func(overrides map[string]string) string {
		v := url.Values{}
		for _, k := range []string{"account", "clients", "unread", "q", "limit"} {
			if val := q.Get(k); val != "" {
				v.Set(k, val)
			}
		}
		for k, val := range overrides {
			if val == "" {
				v.Del(k)
			} else {
				v.Set(k, val)
			}
		}
		if len(v) == 0 {
			return "/inbox"
		}
		return "/inbox?" + v.Encode()
	}
	data := map[string]any{
		"Rows": filtered, "States": states, "Accounts": accounts, "Account": onlyAccount,
		"ClientsOnly": clientsOnly, "UnreadOnly": unreadOnly, "Query": q.Get("q"), "Limit": limit,
		"ClientReplies": clientReplies, "Total": len(rows),
		"RefreshURL":  filterURL(map[string]string{"refresh": "1"}),
		"MoreURL":     filterURL(map[string]string{"limit": itoaStr(min(limit*2, 100))}),
		"CanLoadMore": limit < 100,
	}
	s.render(w, r, "inbox", "Inbox", "inbox", data)
}

func (s *Server) loadMessage(ctx context.Context, accountID, ref string) (store.Account, *mailer.InboxMessage, error) {
	stored, err := s.store.GetAccount(ctx, accountID)
	if err != nil {
		return store.Account{}, nil, err
	}
	key := accountID + "|" + ref
	s.cacheMu.Lock()
	entry, ok := s.messageCache[key]
	s.cacheMu.Unlock()
	if ok && time.Since(entry.at) < messageCacheTTL {
		return stored, entry.msg, nil
	}
	acct, err := campaign.AccountFor(s.vault, stored)
	if err != nil {
		return stored, nil, err
	}
	mctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	msg, err := s.mail.GetMessage(mctx, acct, ref)
	if err != nil {
		return stored, nil, err
	}
	s.cacheMu.Lock()
	if len(s.messageCache) > 200 {
		for k, v := range s.messageCache {
			if time.Since(v.at) > messageCacheTTL {
				delete(s.messageCache, k)
			}
		}
	}
	s.messageCache[key] = messageCacheEntry{msg: msg, at: time.Now()}
	s.cacheMu.Unlock()
	return stored, msg, nil
}

func (s *Server) handleInboxMessage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ref := r.URL.Query().Get("ref")
	stored, msg, err := s.loadMessage(ctx, r.PathValue("account"), ref)
	if errors.Is(err, store.ErrNotFound) {
		s.notFound(w, r)
		return
	}
	data := map[string]any{"Account": stored, "Ref": ref}
	if err != nil {
		data["Error"] = err.Error()
	} else {
		data["Message"] = msg
		if known, kerr := s.store.ClientsByEmail(ctx, []string{strings.ToLower(msg.FromEmail)}); kerr == nil {
			if ref, ok := known[strings.ToLower(msg.FromEmail)]; ok {
				data["Client"] = ref
			}
		}
		subject := msg.Subject
		if subject == "" {
			subject = "(no subject)"
		}
		data["Subject"] = subject
	}
	s.render(w, r, "message", "Message", "inbox", data)
}

// handleInboxBody serves an email's HTML inside a locked-down sandbox: no
// scripts, no remote resources (blocks tracking pixels), unique origin.
func (s *Server) handleInboxBody(w http.ResponseWriter, r *http.Request) {
	_, msg, err := s.loadMessage(r.Context(), r.PathValue("account"), r.URL.Query().Get("ref"))
	if err != nil {
		http.Error(w, "Message unavailable", http.StatusNotFound)
		return
	}
	body := msg.HTMLBody
	if body == "" {
		body = "<pre style=\"white-space:pre-wrap;font:14px/1.5 system-ui,sans-serif\">" + templateEscape(msg.TextBody) + "</pre>"
	}
	h := w.Header()
	h.Set("Content-Security-Policy", "default-src 'none'; img-src data: cid:; style-src 'unsafe-inline'; font-src data:; "+
		"sandbox allow-popups allow-popups-to-escape-sandbox; frame-ancestors 'self'")
	h.Set("X-Frame-Options", "SAMEORIGIN")
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "private, no-store")
	_, _ = w.Write([]byte("<!doctype html><meta charset=\"utf-8\"><base target=\"_blank\">" +
		"<style>body{margin:16px;font:14px/1.5 system-ui,sans-serif;color:#1f2933;word-wrap:break-word}img{max-width:100%;height:auto}</style>" +
		body))
}

func (s *Server) handleInboxReply(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	accountID := r.PathValue("account")
	ref := r.FormValue("ref")
	target := "/inbox/" + accountID + "/message?ref=" + url.QueryEscape(ref)
	text := strings.TrimSpace(strings.ReplaceAll(r.FormValue("text"), "\r\n", "\n"))
	if text == "" {
		s.redirect(w, r, target, "error", "Write a reply first.")
		return
	}
	stored, err := s.store.GetAccount(ctx, accountID)
	if errors.Is(err, store.ErrNotFound) {
		s.notFound(w, r)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	acct, err := campaign.AccountFor(s.vault, stored)
	if err != nil {
		s.redirect(w, r, target, "error", err.Error())
		return
	}
	rctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	if _, err := s.mail.Reply(rctx, acct, ref, text); err != nil {
		s.redirect(w, r, target, "error", "Reply failed: "+err.Error())
		return
	}
	s.log.Info("inbox reply sent", "account", stored.ID)
	s.redirect(w, r, target, "ok", "Reply sent from "+stored.Email+".")
}
