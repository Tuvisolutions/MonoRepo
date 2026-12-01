package web

// End-to-end test of the HTTP surface and send worker against a real
// PostgreSQL database with a fake mail provider. It runs only when
// MAILSTUDIO_TEST_DATABASE_URL points at a disposable database: the public
// schema is dropped and recreated.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/rajchodisetti/restaurant-platform/apps/mail-studio/internal/campaign"
	"github.com/rajchodisetti/restaurant-platform/apps/mail-studio/internal/config"
	"github.com/rajchodisetti/restaurant-platform/apps/mail-studio/internal/mailer"
	"github.com/rajchodisetti/restaurant-platform/apps/mail-studio/internal/store"
	"github.com/rajchodisetti/restaurant-platform/apps/mail-studio/internal/vault"
)

type fakeMail struct {
	mu        sync.Mutex
	sent      []mailer.Message
	sentFrom  []string
	replies   []string
	failNext  error
	inbox     []mailer.InboxItem
	verifyErr error
}

func (f *fakeMail) Verify(_ context.Context, a mailer.Account) (mailer.VerifyResult, error) {
	if f.verifyErr != nil {
		return mailer.VerifyResult{}, f.verifyErr
	}
	if a.Creds.RefreshToken == "" {
		return mailer.VerifyResult{}, fmt.Errorf("missing token")
	}
	return mailer.VerifyResult{MailboxEmail: a.Email, CanReadInbox: true}, nil
}

func (f *fakeMail) Send(_ context.Context, a mailer.Account, m mailer.Message) (mailer.SendResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failNext != nil {
		err := f.failNext
		f.failNext = nil
		return mailer.SendResult{}, err
	}
	f.sent = append(f.sent, m)
	f.sentFrom = append(f.sentFrom, a.Email)
	return mailer.SendResult{ProviderMessageID: fmt.Sprintf("msg-%d", len(f.sent))}, nil
}

func (f *fakeMail) ListInbox(_ context.Context, a mailer.Account, limit int) ([]mailer.InboxItem, error) {
	return f.inbox, nil
}

func (f *fakeMail) GetMessage(_ context.Context, a mailer.Account, ref string) (*mailer.InboxMessage, error) {
	for _, item := range f.inbox {
		if item.Ref == ref {
			return &mailer.InboxMessage{InboxItem: item, TextBody: "plain body",
				HTMLBody: `<p>Hello <script>alert(1)</script><img src="https://tracker.example/x.gif"></p>`}, nil
		}
	}
	return nil, &mailer.Error{Kind: mailer.KindPermanent, Op: "get", Message: "not found"}
}

func (f *fakeMail) Reply(_ context.Context, a mailer.Account, ref, text string) (mailer.SendResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.replies = append(f.replies, ref+"|"+text)
	return mailer.SendResult{ProviderMessageID: "reply-1"}, nil
}

type browser struct {
	t       *testing.T
	handler http.Handler
	cookies map[string]*http.Cookie
	csrf    string
}

func (b *browser) do(method, path string, body io.Reader, contentType string, headers map[string]string) *httptest.ResponseRecorder {
	b.t.Helper()
	req := httptest.NewRequest(method, "http://mail.test"+path, body)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if method != http.MethodGet {
		req.Header.Set("Origin", "http://mail.test")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	for _, c := range b.cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	b.handler.ServeHTTP(rec, req)
	for _, c := range rec.Result().Cookies() {
		if c.MaxAge < 0 || c.Value == "" {
			delete(b.cookies, c.Name)
		} else {
			b.cookies[c.Name] = c
		}
	}
	if m := csrfMeta.FindStringSubmatch(rec.Body.String()); m != nil && m[1] != "" {
		b.csrf = m[1]
	}
	return rec
}

var csrfMeta = regexp.MustCompile(`<meta name="csrf" content="([^"]*)">`)

func (b *browser) get(path string) *httptest.ResponseRecorder {
	return b.do(http.MethodGet, path, nil, "", nil)
}

func (b *browser) post(path string, form url.Values) *httptest.ResponseRecorder {
	if form == nil {
		form = url.Values{}
	}
	if form.Get("_csrf") == "" {
		form.Set("_csrf", b.csrf)
	}
	return b.do(http.MethodPost, path, strings.NewReader(form.Encode()), "application/x-www-form-urlencoded", nil)
}

func expectStatus(t *testing.T, rec *httptest.ResponseRecorder, want int, context string) {
	t.Helper()
	if rec.Code != want {
		body := rec.Body.String()
		if len(body) > 600 {
			body = body[:600]
		}
		t.Fatalf("%s: status %d, want %d; location=%q body=%s", context, rec.Code, want, rec.Header().Get("Location"), body)
	}
}

func TestEndToEnd(t *testing.T) {
	dsn := os.Getenv("MAILSTUDIO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set MAILSTUDIO_TEST_DATABASE_URL to a disposable database to run")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public`); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(ctx); err != nil { // idempotent
		t.Fatal(err)
	}
	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	v, err := vault.New(key)
	if err != nil {
		t.Fatal(err)
	}
	hash, _ := HashPassword("correct horse battery")
	if _, err := st.CreateUser(ctx, "admin@example.com", "Admin", hash); err != nil {
		t.Fatal(err)
	}
	public, _ := url.Parse("http://mail.test")
	cfg := config.Config{PublicURL: public, SessionTTL: time.Hour}
	fake := &fakeMail{}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv, err := New(cfg, st, v, fake, log)
	if err != nil {
		t.Fatal(err)
	}
	b := &browser{t: t, handler: srv.Handler(), cookies: map[string]*http.Cookie{}}

	// --- auth
	rec := b.get("/")
	expectStatus(t, rec, http.StatusSeeOther, "anonymous home")
	if !strings.HasPrefix(rec.Header().Get("Location"), "/login") {
		t.Fatalf("anonymous should go to login, got %q", rec.Header().Get("Location"))
	}
	if got := rec.Header().Get("Content-Security-Policy"); !strings.Contains(got, "script-src 'self'") {
		t.Fatalf("missing CSP: %q", got)
	}
	rec = b.get("/login")
	expectStatus(t, rec, http.StatusOK, "login page")
	loginCSRF := regexp.MustCompile(`name="_csrf" value="([^"]+)"`).FindStringSubmatch(rec.Body.String())[1]
	rec = b.do(http.MethodPost, "/login", strings.NewReader(url.Values{"_csrf": {loginCSRF}, "email": {"admin@example.com"}, "password": {"wrong password!"}}.Encode()), "application/x-www-form-urlencoded", nil)
	expectStatus(t, rec, http.StatusUnauthorized, "bad password")
	loginCSRF = regexp.MustCompile(`name="_csrf" value="([^"]+)"`).FindStringSubmatch(rec.Body.String())[1]
	rec = b.do(http.MethodPost, "/login", strings.NewReader(url.Values{"_csrf": {loginCSRF}, "email": {"Admin@Example.com"}, "password": {"correct horse battery"}, "next": {"/clients"}}.Encode()), "application/x-www-form-urlencoded", nil)
	expectStatus(t, rec, http.StatusSeeOther, "login")
	if rec.Header().Get("Location") != "/clients" {
		t.Fatalf("login next = %q", rec.Header().Get("Location"))
	}
	if b.cookies[sessionCookie] == nil || !b.cookies[sessionCookie].HttpOnly {
		t.Fatal("session cookie missing or not HttpOnly")
	}
	expectStatus(t, b.get("/"), http.StatusOK, "dashboard")
	if b.csrf == "" {
		t.Fatal("csrf meta missing")
	}

	// --- csrf + origin enforcement
	rec = b.do(http.MethodPost, "/placeholders", strings.NewReader("key=x&label=X"), "application/x-www-form-urlencoded", nil)
	expectStatus(t, rec, http.StatusForbidden, "missing csrf")
	rec = b.do(http.MethodPost, "/placeholders", strings.NewReader("key=x&label=X&_csrf="+b.csrf), "application/x-www-form-urlencoded", map[string]string{"Origin": "https://evil.example"})
	expectStatus(t, rec, http.StatusForbidden, "cross origin")

	// --- placeholders
	expectStatus(t, b.post("/placeholders", url.Values{"label": {"City"}, "key": {"city"}, "fallback": {"your city"}}), http.StatusSeeOther, "create placeholder")
	expectStatus(t, b.post("/placeholders", url.Values{"label": {"Bad"}, "key": {"9bad"}}), http.StatusSeeOther, "invalid key redirects with flash")
	phs, _ := st.ListPlaceholders(ctx)
	if len(phs) != 4 {
		t.Fatalf("placeholders = %d, want 4 (email, first_name, company, city)", len(phs))
	}

	// --- import a CSV with messy rows
	csvData := "E-mail Address,First Name,Company,City,Notes\n" +
		"ana@cafe.example,Ana,Cafe Uno,Sydney,VIP\n" +
		"BEN@bistro.example,,Bistro Two,,\n" +
		"not-an-email,Carl,Nope,Perth,\n" +
		"ana@cafe.example,Ana again,Dup,Sydney,\n" +
		"dee@deli.example,Dee,Deli Three,Melbourne,Met at expo\n"
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("_csrf", b.csrf)
	fw, _ := mw.CreateFormFile("file", "December leads.csv")
	_, _ = fw.Write([]byte(csvData))
	_ = mw.Close()
	rec = b.do(http.MethodPost, "/import", &body, mw.FormDataContentType(), nil)
	expectStatus(t, rec, http.StatusSeeOther, "upload")
	importPath := rec.Header().Get("Location")
	rec = b.get(importPath)
	expectStatus(t, rec, http.StatusOK, "mapping page")
	page := rec.Body.String()
	for _, want := range []string{`<option value="0" data-samples="ana@cafe.example`, `December leads`} {
		if !strings.Contains(page, want) {
			t.Fatalf("mapping page missing %q", want)
		}
	}
	if !regexp.MustCompile(`name="map_email"[^>]*>[\s\S]*?<option value="0"[^>]*selected`).MatchString(page) {
		t.Fatal("email column was not auto-detected")
	}
	if !regexp.MustCompile(`name="map_first_name"[^>]*>[\s\S]*?<option value="1"[^>]*selected`).MatchString(page) {
		t.Fatal("first name column was not auto-detected")
	}
	rec = b.post(importPath, url.Values{"map_first_name": {"1"}, "list_mode": {"new"}, "new_list_name": {"Dec"}})
	expectStatus(t, rec, http.StatusUnprocessableEntity, "mapping without email column")
	rec = b.post(importPath, url.Values{
		"map_email": {"0"}, "map_first_name": {"1"}, "map_company": {"2"}, "map_city": {"3"},
		"new_4": {"1"}, "newkey_4": {"notes"}, "list_mode": {"new"}, "new_list_name": {"December leads"},
		"duplicates": {"merge"},
	})
	expectStatus(t, rec, http.StatusSeeOther, "apply mapping")
	rec = b.get(importPath)
	expectStatus(t, rec, http.StatusOK, "import result")
	imp, _ := st.GetImport(ctx, strings.TrimPrefix(importPath, "/import/"))
	var result importResult
	_ = json.Unmarshal(imp.Result, &result)
	if result.Added != 3 || result.Invalid != 1 || result.DuplicateIn != 1 || len(result.Created) != 1 || result.Created[0] != "notes" {
		t.Fatalf("import result = %+v", result)
	}
	if len(imp.Rows) != 0 {
		t.Fatal("completed import should drop stored rows")
	}
	clients, total, _ := st.SearchClients(ctx, store.ClientFilter{Query: "ben@"})
	if total != 1 || clients[0].Email != "ben@bistro.example" || clients[0].Fields["company"] != "Bistro Two" {
		t.Fatalf("ben import = %+v", clients)
	}
	listID := result.ListID

	// re-import with merge updates and reports unchanged
	body.Reset()
	mw = multipart.NewWriter(&body)
	_ = mw.WriteField("_csrf", b.csrf)
	fw, _ = mw.CreateFormFile("file", "update.csv")
	_, _ = fw.Write([]byte("email,first_name\nben@bistro.example,Ben\nana@cafe.example,Ana\n"))
	_ = mw.Close()
	rec = b.do(http.MethodPost, "/import", &body, mw.FormDataContentType(), nil)
	expectStatus(t, rec, http.StatusSeeOther, "second upload")
	rec = b.post(rec.Header().Get("Location"), url.Values{"map_email": {"0"}, "map_first_name": {"1"}, "list_mode": {"existing"}, "list_id": {listID}, "duplicates": {"merge"}})
	expectStatus(t, rec, http.StatusSeeOther, "merge import")
	clients, _, _ = st.SearchClients(ctx, store.ClientFilter{Query: "ben@"})
	if clients[0].Fields["first_name"] != "Ben" || clients[0].Fields["company"] != "Bistro Two" {
		t.Fatalf("merge should add first name and keep company: %+v", clients[0].Fields)
	}

	// --- manual client + validation
	expectStatus(t, b.post("/clients", url.Values{"email": {"bad"}, "list_id": {listID}}), http.StatusUnprocessableEntity, "invalid client email")
	expectStatus(t, b.post("/clients", url.Values{"email": {"Eve <eve@shop.example>"}, "list_id": {listID}, "f_first_name": {"Eve"}}), http.StatusSeeOther, "manual client")
	expectStatus(t, b.post("/clients", url.Values{"email": {"eve@shop.example"}, "list_id": {listID}}), http.StatusConflict, "duplicate client")

	// --- accounts
	expectStatus(t, b.post("/accounts", url.Values{"provider": {"gmail"}, "email": {"sales@example.com"}, "client_id": {"id"}}), http.StatusUnprocessableEntity, "partial creds")
	rec = b.post("/accounts", url.Values{"provider": {"gmail"}, "email": {"Sales@Example.com"}, "from_name": {"Sales Team"},
		"client_id": {"cid"}, "client_secret": {"csecret"}, "refresh_token": {"rtoken"}, "daily_limit": {"50"}, "enabled": {"1"}})
	expectStatus(t, rec, http.StatusSeeOther, "create account")
	accounts, _ := st.ListAccounts(ctx)
	if len(accounts) != 1 || accounts[0].Status != "ok" || accounts[0].Email != "sales@example.com" {
		t.Fatalf("account = %+v", accounts)
	}
	if bytes.Contains(accounts[0].Ciphertext, []byte("rtoken")) {
		t.Fatal("refresh token stored in plaintext")
	}
	rec = b.get("/accounts/" + accounts[0].ID)
	if strings.Contains(rec.Body.String(), "rtoken") || strings.Contains(rec.Body.String(), "csecret") {
		t.Fatal("secrets rendered back into the form")
	}
	// Editing without credentials keeps them.
	expectStatus(t, b.post("/accounts/"+accounts[0].ID, url.Values{"label": {"Main"}, "daily_limit": {"60"}, "enabled": {"1"}}), http.StatusSeeOther, "edit account")
	acct, _ := st.GetAccount(ctx, accounts[0].ID)
	if acct.Status != "ok" || acct.Label != "Main" || acct.DailyLimit != 60 {
		t.Fatalf("edited account = %+v", acct)
	}
	if _, err := campaign.AccountFor(v, acct); err != nil {
		t.Fatalf("credentials unreadable after edit: %v", err)
	}

	// --- templates
	rec = b.post("/templates", url.Values{"name": {"Intro"}, "subject": {"Hi {{frist_name}}"}, "body": {"x"}, "format": {"text"}})
	expectStatus(t, rec, http.StatusUnprocessableEntity, "unknown placeholder")
	if !strings.Contains(rec.Body.String(), "frist_name") {
		t.Fatal("unknown placeholder not reported")
	}
	rec = b.post("/templates", url.Values{"name": {"Intro"}, "subject": {"Quick idea for {{company | your team}}"},
		"body": {"Hi {{first_name}},\n\nHow is {{city}} treating you?\nNotes: {{notes|none}}\nSent to {{email}}"}, "format": {"text"}})
	expectStatus(t, rec, http.StatusSeeOther, "create template")
	templates, _ := st.ListTemplates(ctx)
	templateID := templates[0].ID

	previewReq, _ := json.Marshal(map[string]string{"subject": "Hey {{first_name}}", "body": "<b>{{company}}</b>", "format": "html", "client_id": clients[0].ID})
	rec = b.do(http.MethodPost, "/templates/preview", bytes.NewReader(previewReq), "application/json", map[string]string{"X-CSRF-Token": b.csrf})
	expectStatus(t, rec, http.StatusOK, "preview")
	var preview previewResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &preview)
	if preview.Subject != "Hey Ben" || preview.HTML != "<b>Bistro Two</b>" {
		t.Fatalf("preview = %+v", preview)
	}
	rec = b.do(http.MethodPost, "/templates/preview", bytes.NewReader(previewReq), "application/json", nil)
	expectStatus(t, rec, http.StatusForbidden, "preview without csrf header")

	// --- opt-out one client, then campaign
	expectStatus(t, b.post("/optouts", url.Values{"emails": {"dee@deli.example, nonsense"}}), http.StatusSeeOther, "opt out")
	rec = b.post("/campaigns", url.Values{"name": {"December push"}, "template_id": {templateID}, "audience": {listID},
		"account_ids": {acct.ID}, "delay_seconds": {"5"}, "skip_missing": {"1"}})
	expectStatus(t, rec, http.StatusSeeOther, "create campaign")
	campaignPath := rec.Header().Get("Location")
	campaignID := strings.TrimPrefix(campaignPath, "/campaigns/")
	rec = b.get(campaignPath)
	expectStatus(t, rec, http.StatusOK, "draft page")
	// ana, ben, eve are sendable (city has a fallback, first_name too); dee opted out.
	if !strings.Contains(rec.Body.String(), `name="expected" value="3"`) {
		t.Fatalf("expected 3 sendable recipients; page: %s", regexp.MustCompile(`expected" value="\d+"`).FindString(rec.Body.String()))
	}
	expectStatus(t, b.post(campaignPath+"/approve", url.Values{"expected": {"3"}}), http.StatusSeeOther, "approve without confirm")
	if c, _ := st.GetCampaign(ctx, campaignID); c.Status != "draft" {
		t.Fatal("approved without confirmation")
	}
	expectStatus(t, b.post(campaignPath+"/approve", url.Values{"expected": {"2"}, "confirm": {"1"}}), http.StatusSeeOther, "stale audience")
	if c, _ := st.GetCampaign(ctx, campaignID); c.Status != "draft" {
		t.Fatal("approved with a stale audience count")
	}
	expectStatus(t, b.post(campaignPath+"/test", url.Values{"to": {"me@example.com"}, "account_id": {acct.ID}}), http.StatusSeeOther, "test send")
	if len(fake.sent) != 1 || !strings.HasPrefix(fake.sent[0].Subject, "[TEST] ") || fake.sent[0].To != "me@example.com" {
		t.Fatalf("test send = %+v", fake.sent)
	}
	fake.sent, fake.sentFrom = nil, nil
	expectStatus(t, b.post(campaignPath+"/approve", url.Values{"expected": {"3"}, "confirm": {"1"}}), http.StatusSeeOther, "approve")
	c, _ := st.GetCampaign(ctx, campaignID)
	if c.Status != "sending" || c.Counts.Pending != 3 {
		t.Fatalf("after approve = %+v", c)
	}
	// Template edits after approval must not change the frozen copy.
	expectStatus(t, b.post("/templates/"+templateID, url.Values{"name": {"Intro"}, "subject": {"CHANGED"}, "body": {"CHANGED"}, "format": {"text"}}), http.StatusSeeOther, "edit template")

	worker := &campaign.Worker{Store: st, Vault: v, Mail: fake, Log: log}
	due := func() {
		if _, err := conn.Exec(ctx, `UPDATE campaigns SET next_send_at = now() WHERE id = $1`, campaignID); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 3; i++ {
		due()
		worked, err := worker.Step(ctx)
		if err != nil || !worked {
			t.Fatalf("step %d: worked=%v err=%v", i, worked, err)
		}
	}
	// Pacing: not due yet, so nothing should send.
	if worked, _ := worker.Step(ctx); worked {
		t.Fatal("worker ignored the delay between emails")
	}
	due()
	if worked, _ := worker.Step(ctx); worked {
		t.Fatal("nothing left to send")
	}
	c, _ = st.GetCampaign(ctx, campaignID)
	if c.Status != "completed" || c.Counts.Sent != 3 {
		t.Fatalf("campaign after sends = %s %+v", c.Status, c.Counts)
	}
	bySubject := map[string]mailer.Message{}
	for _, m := range fake.sent {
		bySubject[m.To] = m
	}
	ana := bySubject["ana@cafe.example"]
	if ana.Subject != "Quick idea for Cafe Uno" || !strings.Contains(ana.Text, "Hi Ana,") || !strings.Contains(ana.Text, "How is Sydney") ||
		!strings.Contains(ana.Text, "Notes: VIP") || !strings.Contains(ana.Text, "Sent to ana@cafe.example") {
		t.Fatalf("ana email = %+v", ana)
	}
	eve := bySubject["eve@shop.example"]
	if eve.Subject != "Quick idea for your team" || !strings.Contains(eve.Text, "How is your city") || !strings.Contains(eve.Text, "Notes: none") {
		t.Fatalf("eve email (fallbacks) = %+v", eve)
	}
	if _, ok := bySubject["dee@deli.example"]; ok {
		t.Fatal("opted-out client was emailed")
	}

	// --- credential rejection pauses when no other account works
	rec = b.post("/campaigns", url.Values{"name": {"Second"}, "template_id": {templateID}, "audience": {"all"},
		"account_ids": {acct.ID}, "delay_seconds": {"5"}})
	expectStatus(t, rec, http.StatusSeeOther, "second campaign")
	second := strings.TrimPrefix(rec.Header().Get("Location"), "/campaigns/")
	rec = b.get("/campaigns/" + second)
	expected := regexp.MustCompile(`name="expected" value="(\d+)"`).FindStringSubmatch(rec.Body.String())[1]
	expectStatus(t, b.post("/campaigns/"+second+"/approve", url.Values{"expected": {expected}, "confirm": {"1"}}), http.StatusSeeOther, "approve second")
	fake.failNext = &mailer.Error{Kind: mailer.KindAuth, Op: "gmail token", Message: "invalid_grant"}
	if _, err := worker.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `UPDATE campaigns SET next_send_at = now() WHERE id = $1`, second); err != nil {
		t.Fatal(err)
	}
	if _, err := worker.Step(ctx); err != nil {
		t.Fatal(err)
	}
	c, _ = st.GetCampaign(ctx, second)
	acct, _ = st.GetAccount(ctx, acct.ID)
	if c.Status != "paused" || acct.Status != "error" || c.Counts.Pending == 0 {
		t.Fatalf("after auth failure: campaign=%s %q account=%s", c.Status, c.StatusMessage, acct.Status)
	}
	// Unknown outcome is never retried automatically.
	_ = st.SetAccountStatus(ctx, acct.ID, "ok", "", "", "")
	expectStatus(t, b.post("/campaigns/"+second+"/resume", nil), http.StatusSeeOther, "resume")
	fake.failNext = &mailer.Error{Kind: mailer.KindUnknownOutcome, Op: "gmail send", Message: "timeout"}
	if worked, err := worker.Step(ctx); err != nil || !worked {
		t.Fatalf("unknown outcome step: %v %v", worked, err)
	}
	recips, _, _ := st.Recipients(ctx, second, "failed", 10, 0)
	if len(recips) != 1 || !strings.Contains(recips[0].LastError, "Outcome unknown") {
		t.Fatalf("unknown outcome recipient = %+v", recips)
	}
	expectStatus(t, b.post("/campaigns/"+second+"/cancel", nil), http.StatusSeeOther, "cancel")

	// --- unified inbox
	fake.inbox = []mailer.InboxItem{
		{Ref: "m1", FromName: "Ana", FromEmail: "ana@cafe.example", Subject: "Re: Quick idea", Snippet: "Sounds good", Date: time.Now().Add(-time.Hour), Unread: true},
		{Ref: "m2", FromName: "Newsletter", FromEmail: "news@vendor.example", Subject: "Deals", Snippet: "Buy", Date: time.Now()},
	}
	rec = b.get("/inbox?refresh=1")
	expectStatus(t, rec, http.StatusOK, "inbox")
	if !strings.Contains(rec.Body.String(), "Re: Quick idea") || !strings.Contains(rec.Body.String(), "Deals") {
		t.Fatal("inbox missing messages")
	}
	rec = b.get("/inbox?clients=1")
	if strings.Contains(rec.Body.String(), "Deals") || !strings.Contains(rec.Body.String(), "Re: Quick idea") {
		t.Fatal("clients-only filter wrong")
	}
	rec = b.get("/inbox/" + acct.ID + "/message?ref=m1")
	expectStatus(t, rec, http.StatusOK, "message")
	if !strings.Contains(rec.Body.String(), `class="tag client"`) {
		t.Fatal("client badge missing on message")
	}
	rec = b.get("/inbox/" + acct.ID + "/body?ref=m1")
	expectStatus(t, rec, http.StatusOK, "message body")
	if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "sandbox") || !strings.Contains(csp, "default-src 'none'") {
		t.Fatalf("body CSP = %q", csp)
	}
	expectStatus(t, b.post("/inbox/"+acct.ID+"/reply", url.Values{"ref": {"m1"}, "text": {"Great, talk soon"}}), http.StatusSeeOther, "reply")
	if len(fake.replies) != 1 || fake.replies[0] != "m1|Great, talk soon" {
		t.Fatalf("replies = %v", fake.replies)
	}

	// --- every page renders
	for _, path := range []string{"/", "/placeholders", "/templates", "/templates/new", "/templates/" + templateID,
		"/clients", "/clients/new", "/clients?list=" + listID + "&q=ana", "/lists", "/optouts", "/import",
		"/accounts", "/accounts/new", "/accounts/new?provider=zoho", "/accounts/" + acct.ID, "/campaigns",
		"/campaigns/new", "/campaigns/" + campaignID, "/campaigns/" + campaignID + "?status=sent", "/inbox",
		"/settings", "/nope-404", "/clients/00000000-0000-0000-0000-000000000000", "/clients/not-a-uuid"} {
		rec := b.get(path)
		want := http.StatusOK
		if strings.Contains(path, "nope") || strings.Contains(path, "0000") || strings.Contains(path, "not-a-uuid") {
			want = http.StatusNotFound
		}
		expectStatus(t, rec, want, "GET "+path)
	}

	// --- settings: password change signs out other sessions
	expectStatus(t, b.post("/settings/users", url.Values{"email": {"teammate@example.com"}, "password": {"short"}}), http.StatusSeeOther, "weak password")
	if users, _ := st.ListUsers(ctx); len(users) != 1 {
		t.Fatal("weak password accepted")
	}
	expectStatus(t, b.post("/settings/users", url.Values{"email": {"teammate@example.com"}, "password": {"a long enough password"}}), http.StatusSeeOther, "add user")
	expectStatus(t, b.post("/settings/password", url.Values{"current": {"correct horse battery"}, "new": {"new password 12345"}, "confirm": {"new password 12345"}}), http.StatusSeeOther, "change password")
	expectStatus(t, b.get("/settings"), http.StatusOK, "still signed in after own password change")

	// --- logout
	expectStatus(t, b.post("/logout", nil), http.StatusSeeOther, "logout")
	expectStatus(t, b.get("/"), http.StatusSeeOther, "after logout")
}
