package mailer

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime"
	"mime/quotedprintable"
	"net/http"
	"net/mail"
	"strings"
	"sync"
	"testing"
)

func decodeSentRaw(t *testing.T, r *http.Request) (*mail.Message, map[string]string) {
	t.Helper()
	var payload map[string]string
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		t.Fatalf("decode send payload: %v", err)
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload["raw"])
	if err != nil {
		t.Fatalf("raw is not unpadded base64url: %v", err)
	}
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("parse raw message: %v", err)
	}
	return msg, payload
}

func qpBody(t *testing.T, msg *mail.Message) string {
	t.Helper()
	body, err := io.ReadAll(quotedprintable.NewReader(msg.Body))
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return string(body)
}

func TestGmailVerifyMatchesMailbox(t *testing.T) {
	f := newFakeProviders(t)
	f.gmail("/gmail/v1/users/me/profile", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"emailAddress": "Sales@Example.com", "messagesTotal": 3})
	})
	f.gmail("/gmail/v1/users/me/messages", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("labelIds") != "INBOX" {
			t.Errorf("probe should list INBOX, got %q", r.URL.RawQuery)
		}
		writeJSON(w, http.StatusOK, map[string]any{"resultSizeEstimate": 0})
	})
	result, err := f.client().Verify(context.Background(), gmailAccount())
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if result.MailboxEmail != "sales@example.com" || !result.CanReadInbox || result.Warning != "" {
		t.Fatalf("unexpected result: %+v", result)
	}
}

func TestGmailVerifyRejectsDifferentMailbox(t *testing.T) {
	f := newFakeProviders(t)
	f.gmail("/gmail/v1/users/me/profile", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"emailAddress": "other@example.com"})
	})
	_, err := f.client().Verify(context.Background(), gmailAccount())
	if err == nil || KindOf(err) != KindAuth || !strings.Contains(err.Error(), "different mailbox") {
		t.Fatalf("expected auth error for mismatched mailbox, got %v", err)
	}
}

func TestGmailVerifyInsufficientScopeIsWarning(t *testing.T) {
	f := newFakeProviders(t)
	f.gmail("/gmail/v1/users/me/profile", func(w http.ResponseWriter, r *http.Request) {
		writeRaw(w, http.StatusForbidden, `{"error":{"code":403,"message":"Request had insufficient authentication scopes.","errors":[{"message":"Insufficient Permission","domain":"global","reason":"insufficientPermissions"}],"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`)
	})
	result, err := f.client().Verify(context.Background(), gmailAccount())
	if err != nil {
		t.Fatalf("insufficient scope must not fail verify: %v", err)
	}
	if result.CanReadInbox || !strings.Contains(result.Warning, "gmail.modify") {
		t.Fatalf("expected read-scope warning, got %+v", result)
	}
}

func TestGmailSendBuildsMessage(t *testing.T) {
	f := newFakeProviders(t)
	f.gmail("/gmail/v1/users/me/messages/send", func(w http.ResponseWriter, r *http.Request) {
		msg, payload := decodeSentRaw(t, r)
		if _, ok := payload["threadId"]; ok {
			t.Errorf("new message must not carry a threadId")
		}
		if got := msg.Header.Get("From"); got != `"Ana Sales" <sales@example.com>` {
			t.Errorf("From = %q", got)
		}
		if got := msg.Header.Get("To"); got != `"Bob Client" <bob@client.com>` {
			t.Errorf("To = %q", got)
		}
		if got := msg.Header.Get("Reply-To"); got != "<replies@example.com>" {
			t.Errorf("Reply-To = %q", got)
		}
		subject, _ := (&mime.WordDecoder{}).DecodeHeader(msg.Header.Get("Subject"))
		if subject != "Quote for Café" {
			t.Errorf("Subject = %q", subject)
		}
		if !strings.HasSuffix(msg.Header.Get("Message-ID"), "@example.com>") {
			t.Errorf("Message-ID = %q", msg.Header.Get("Message-ID"))
		}
		if !strings.HasPrefix(msg.Header.Get("Content-Type"), "text/plain") {
			t.Errorf("Content-Type = %q", msg.Header.Get("Content-Type"))
		}
		if body := qpBody(t, msg); !strings.Contains(body, "Hi Bob,\r\nLine two") {
			t.Errorf("body = %q", body)
		}
		writeJSON(w, http.StatusOK, map[string]any{"id": "m-1", "threadId": "t-1", "labelIds": []string{"SENT"}})
	})
	result, err := f.client().Send(context.Background(), gmailAccount(), Message{
		To: "bob@client.com", ToName: "Bob Client", Subject: "Quote for Café", Text: "Hi Bob,\nLine two",
	})
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	if result.ProviderMessageID != "m-1" || result.ThreadID != "t-1" {
		t.Fatalf("unexpected result: %+v", result)
	}
}

func gmailMetadata(id, from, subject, snippet, internalDate string, unread bool) map[string]any {
	labels := []string{"INBOX"}
	if unread {
		labels = append(labels, "UNREAD")
	}
	return map[string]any{
		"id": id, "threadId": "thread-" + id, "labelIds": labels, "snippet": snippet, "internalDate": internalDate,
		"payload": map[string]any{"headers": []map[string]string{
			{"name": "From", "value": from},
			{"name": "To", "value": "sales@example.com"},
			{"name": "Subject", "value": subject},
		}},
	}
}

func TestGmailListInboxOrdersAndSkipsDeleted(t *testing.T) {
	f := newFakeProviders(t)
	f.gmail("/gmail/v1/users/me/messages", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("maxResults") != "3" || r.URL.Query().Get("labelIds") != "INBOX" {
			t.Errorf("unexpected list query %q", r.URL.RawQuery)
		}
		writeJSON(w, http.StatusOK, map[string]any{"messages": []map[string]string{{"id": "m1"}, {"id": "m2"}, {"id": "gone"}}})
	})
	f.gmail("/gmail/v1/users/me/messages/", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("format") != "metadata" || len(q["metadataHeaders"]) != 4 {
			t.Errorf("unexpected metadata query %q", r.URL.RawQuery)
		}
		switch strings.TrimPrefix(r.URL.Path, "/gmail/v1/users/me/messages/") {
		case "m1":
			writeJSON(w, http.StatusOK, gmailMetadata("m1", `"Bob" <Bob@Client.com>`, "Older", "Hi &amp; hello", "1700000000000", false))
		case "m2":
			writeJSON(w, http.StatusOK, gmailMetadata("m2", "carol@client.com", "=?UTF-8?q?Caf=C3=A9_reply?=", "Newer", "1700000500000", true))
		default:
			writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"code": 404, "message": "Requested entity was not found."}})
		}
	})
	items, err := f.client().ListInbox(context.Background(), gmailAccount(), 3)
	if err != nil {
		t.Fatalf("list inbox: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("expected 2 items, got %d: %+v", len(items), items)
	}
	if items[0].Ref != "m2" || !items[0].Unread || items[0].Subject != "Café reply" || items[0].FromEmail != "carol@client.com" {
		t.Fatalf("unexpected newest item: %+v", items[0])
	}
	if items[1].Ref != "m1" || items[1].Unread || items[1].FromName != "Bob" || items[1].FromEmail != "bob@client.com" || items[1].Snippet != "Hi & hello" {
		t.Fatalf("unexpected older item: %+v", items[1])
	}
	if items[0].ThreadID != "thread-m2" || items[1].Date.UnixMilli() != 1700000000000 {
		t.Fatalf("thread/date not mapped: %+v", items)
	}
}

func b64url(s string) string { return base64.URLEncoding.EncodeToString([]byte(s)) }

func fullGmailMessage() map[string]any {
	return map[string]any{
		"id": "orig1", "threadId": "t9", "labelIds": []string{"INBOX", "UNREAD"}, "snippet": "Can you send pricing?", "internalDate": "1700000000000",
		"payload": map[string]any{
			"mimeType": "multipart/mixed",
			"headers": []map[string]string{
				{"name": "From", "value": `"Bob Client" <bob@client.com>`},
				{"name": "To", "value": "sales@example.com"},
				{"name": "Subject", "value": "Pricing"},
				{"name": "Message-ID", "value": "<orig@client.com>"},
				{"name": "References", "value": "<first@example.com>"},
				{"name": "Reply-To", "value": "Help Desk <help@client.com>"},
			},
			"parts": []map[string]any{
				{"mimeType": "multipart/alternative", "parts": []map[string]any{
					{"mimeType": "text/plain", "body": map[string]any{"data": b64url("Plain body ✓")}},
					{"mimeType": "text/html", "body": map[string]any{"data": b64url("<p>HTML body</p>")}},
				}},
				{"mimeType": "text/plain", "filename": "notes.txt", "body": map[string]any{"attachmentId": "att1", "data": ""}},
			},
		},
	}
}

func TestGmailGetMessageWalksNestedParts(t *testing.T) {
	f := newFakeProviders(t)
	f.gmail("/gmail/v1/users/me/messages/orig1", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("format") != "full" {
			t.Errorf("expected format=full, got %q", r.URL.RawQuery)
		}
		writeJSON(w, http.StatusOK, fullGmailMessage())
	})
	msg, err := f.client().GetMessage(context.Background(), gmailAccount(), "orig1")
	if err != nil {
		t.Fatalf("get message: %v", err)
	}
	if msg.TextBody != "Plain body ✓" || msg.HTMLBody != "<p>HTML body</p>" {
		t.Fatalf("bodies: text=%q html=%q", msg.TextBody, msg.HTMLBody)
	}
	if msg.MessageIDHeader != "<orig@client.com>" || msg.References != "<first@example.com>" || msg.ReplyTo != "Help Desk <help@client.com>" {
		t.Fatalf("headers not mapped: %+v", msg)
	}
	if _, err := f.client().GetMessage(context.Background(), gmailAccount(), "../../etc"); KindOf(err) != KindPermanent {
		t.Fatalf("expected invalid ref to be permanent, got %v", err)
	}
}

func TestGmailReplyThreadsAndHeaders(t *testing.T) {
	f := newFakeProviders(t)
	f.gmail("/gmail/v1/users/me/messages/orig1", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, fullGmailMessage())
	})
	f.gmail("/gmail/v1/users/me/messages/send", func(w http.ResponseWriter, r *http.Request) {
		msg, payload := decodeSentRaw(t, r)
		if payload["threadId"] != "t9" {
			t.Errorf("threadId = %q", payload["threadId"])
		}
		if got := msg.Header.Get("To"); got != "<help@client.com>" {
			t.Errorf("reply should go to Reply-To, got %q", got)
		}
		if got := msg.Header.Get("Subject"); got != "Re: Pricing" {
			t.Errorf("Subject = %q", got)
		}
		if got := msg.Header.Get("In-Reply-To"); got != "<orig@client.com>" {
			t.Errorf("In-Reply-To = %q", got)
		}
		if got := msg.Header.Get("References"); got != "<first@example.com> <orig@client.com>" {
			t.Errorf("References = %q", got)
		}
		if body := qpBody(t, msg); body != "Thanks, attached." {
			t.Errorf("body = %q", body)
		}
		writeJSON(w, http.StatusOK, map[string]any{"id": "r1", "threadId": "t9"})
	})
	result, err := f.client().Reply(context.Background(), gmailAccount(), "orig1", "Thanks, attached.")
	if err != nil {
		t.Fatalf("reply: %v", err)
	}
	if result.ProviderMessageID != "r1" || result.ThreadID != "t9" {
		t.Fatalf("unexpected result: %+v", result)
	}
}

func TestTokenIsCachedAcrossCalls(t *testing.T) {
	f := newFakeProviders(t)
	f.gmail("/gmail/v1/users/me/messages", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{})
	})
	client := f.client()
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := client.ListInbox(context.Background(), gmailAccount(), 5); err != nil {
				t.Errorf("list inbox: %v", err)
			}
		}()
	}
	wg.Wait()
	if _, err := client.ListInbox(context.Background(), gmailAccount(), 5); err != nil {
		t.Fatalf("list inbox: %v", err)
	}
	if hits := f.googleTokenHits.Load(); hits != 1 {
		t.Fatalf("token endpoint hit %d times, want 1", hits)
	}
	// A different refresh token is a different cache entry.
	other := gmailAccount()
	other.Creds.RefreshToken = "revoked"
	if _, err := client.ListInbox(context.Background(), other, 5); KindOf(err) != KindAuth {
		t.Fatalf("expected auth error for revoked token, got %v", err)
	}
	if hits := f.googleTokenHits.Load(); hits != 2 {
		t.Fatalf("token endpoint hit %d times, want 2", hits)
	}
}

func TestGmailErrorClassification(t *testing.T) {
	cases := []struct {
		name    string
		refresh string
		status  int
		body    string
		want    ErrorKind
	}{
		{name: "revoked token", refresh: "revoked", want: KindAuth},
		{name: "token endpoint down", refresh: "down", want: KindTransient},
		{name: "rate limited", refresh: "good", status: http.StatusTooManyRequests, body: `{"error":{"code":429,"message":"Too many"}}`, want: KindRateLimited},
		{name: "403 user rate limit", refresh: "good", status: http.StatusForbidden, body: `{"error":{"code":403,"message":"User-rate limit exceeded","errors":[{"reason":"userRateLimitExceeded"}]}}`, want: KindRateLimited},
		{name: "403 forbidden", refresh: "good", status: http.StatusForbidden, body: `{"error":{"code":403,"message":"Delegation denied","errors":[{"reason":"forbidden"}]}}`, want: KindAuth},
		{name: "401", refresh: "good", status: http.StatusUnauthorized, body: `{"error":{"code":401,"message":"Invalid Credentials"}}`, want: KindAuth},
		{name: "bad request", refresh: "good", status: http.StatusBadRequest, body: `{"error":{"code":400,"message":"Invalid To header"}}`, want: KindPermanent},
		{name: "server error on send", refresh: "good", status: http.StatusInternalServerError, body: `{"error":{"code":500,"message":"Backend Error"}}`, want: KindUnknownOutcome},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeProviders(t)
			f.gmail("/gmail/v1/users/me/messages/send", func(w http.ResponseWriter, r *http.Request) {
				writeRaw(w, tc.status, tc.body)
			})
			a := gmailAccount()
			a.Creds.RefreshToken = tc.refresh
			_, err := f.client().Send(context.Background(), a, Message{To: "bob@client.com", Subject: "Hi", Text: "Hello"})
			if err == nil {
				t.Fatal("expected an error")
			}
			if got := KindOf(err); got != tc.want {
				t.Fatalf("kind = %v, want %v (err %v)", got, tc.want, err)
			}
			if strings.Contains(err.Error(), "csecret") || strings.Contains(err.Error(), "g-access") {
				t.Fatalf("error leaks a secret: %v", err)
			}
		})
	}
}

func TestGmailListServerErrorIsTransient(t *testing.T) {
	f := newFakeProviders(t)
	f.gmail("/gmail/v1/users/me/messages", func(w http.ResponseWriter, r *http.Request) {
		writeRaw(w, http.StatusInternalServerError, `{"error":{"code":500,"message":"Backend Error"}}`)
	})
	_, err := f.client().ListInbox(context.Background(), gmailAccount(), 10)
	if KindOf(err) != KindTransient {
		t.Fatalf("expected transient, got %v", err)
	}
}
