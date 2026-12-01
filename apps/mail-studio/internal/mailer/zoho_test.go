package mailer

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

const zohoAccountsJSON = `{"status":{"code":200,"description":"success"},"data":[
 {"accountId":1111111111111111111,"primaryEmailAddress":"someone@zylker.com","emailAddress":[{"mailId":"someone@zylker.com"}]},
 {"accountId":2560636000000008002,"primaryEmailAddress":"owner@zylker.com","mailboxAddress":"owner@zylker.com",
  "emailAddress":[{"mailId":"owner@zylker.com","isPrimary":true},{"mailId":"Team@Zylker.com","isAlias":true}],
  "sendMailDetails":[{"fromAddress":"owner@zylker.com"}]}
]}`

const zohoFoldersJSON = `{"status":{"code":200,"description":"success"},"data":[
 {"path":"/test","folderName":"test","folderType":"Inbox","folderId":2560636000000013018},
 {"path":"/Drafts","folderName":"Drafts","folderType":"Drafts","folderId":"2560636000000008016"},
 {"path":"/Inbox","folderName":"Inbox","folderType":"Inbox","folderId":2560636000000008014}
]}`

func TestZohoVerifyDiscoversAccountAndInbox(t *testing.T) {
	f := newFakeProviders(t)
	f.zoho("/zmail/com.au/api/accounts", func(w http.ResponseWriter, r *http.Request) {
		writeRaw(w, http.StatusOK, zohoAccountsJSON)
	})
	f.zoho("/zmail/com.au/api/accounts/2560636000000008002/folders", func(w http.ResponseWriter, r *http.Request) {
		writeRaw(w, http.StatusOK, zohoFoldersJSON)
	})
	f.zoho("/zmail/com.au/api/accounts/2560636000000008002/messages/view", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("folderId") != "2560636000000008014" {
			t.Errorf("probe folderId = %q", r.URL.Query().Get("folderId"))
		}
		writeRaw(w, http.StatusOK, `{"status":{"code":200,"description":"success"},"data":[]}`)
	})
	a := zohoAccount()
	a.ZohoAccountID, a.ZohoInboxFolderID = "", ""
	result, err := f.client().Verify(context.Background(), a)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if result.ZohoAccountID != "2560636000000008002" {
		t.Fatalf("account id lost precision or mismatched: %q", result.ZohoAccountID)
	}
	if result.ZohoInboxFolderID != "2560636000000008014" {
		t.Fatalf("inbox folder id = %q", result.ZohoInboxFolderID)
	}
	if result.MailboxEmail != "owner@zylker.com" || !result.CanReadInbox || result.Warning != "" {
		t.Fatalf("unexpected result: %+v", result)
	}
	if region, _ := f.lastZohoRegion.Load().(string); region != "com.au" {
		t.Fatalf("token refreshed against region %q", region)
	}
}

func TestZohoVerifyFailures(t *testing.T) {
	f := newFakeProviders(t)
	f.zoho("/zmail/com.au/api/accounts", func(w http.ResponseWriter, r *http.Request) {
		writeRaw(w, http.StatusOK, zohoAccountsJSON)
	})
	a := zohoAccount()
	a.Email = "nobody@zylker.com"
	if _, err := f.client().Verify(context.Background(), a); KindOf(err) != KindAuth || !strings.Contains(err.Error(), "nobody@zylker.com") {
		t.Fatalf("expected auth error for unknown mailbox, got %v", err)
	}
	bad := zohoAccount()
	bad.Creds.RefreshToken = "expired"
	if _, err := f.client().Verify(context.Background(), bad); KindOf(err) != KindAuth {
		t.Fatalf("expected HTTP-200 token error to be auth, got %v", err)
	}
}

func TestZohoVerifyMissingReadScopeIsWarning(t *testing.T) {
	f := newFakeProviders(t)
	f.zoho("/zmail/com.au/api/accounts", func(w http.ResponseWriter, r *http.Request) {
		writeRaw(w, http.StatusOK, zohoAccountsJSON)
	})
	f.zoho("/zmail/com.au/api/accounts/2560636000000008002/folders", func(w http.ResponseWriter, r *http.Request) {
		writeRaw(w, http.StatusBadRequest, `{"status":{"code":400,"description":"Invalid Input"},"data":{"errorCode":"OAUTH_SCOPE_MISMATCH"}}`)
	})
	result, err := f.client().Verify(context.Background(), zohoAccount())
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if result.CanReadInbox || result.ZohoAccountID != "2560636000000008002" || !strings.Contains(result.Warning, "ZohoMail.messages.READ") {
		t.Fatalf("unexpected result: %+v", result)
	}
}

func TestZohoSendPayload(t *testing.T) {
	f := newFakeProviders(t)
	var payloads []map[string]string
	f.zoho("/zmail/com.au/api/accounts/2560636000000008002/messages", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s", r.Method)
		}
		var payload map[string]string
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode: %v", err)
		}
		payloads = append(payloads, payload)
		writeRaw(w, http.StatusOK, `{"status":{"code":200,"description":"success"},"data":{"messageId":1709876190693100009,"subject":"Hi"}}`)
	})
	client := f.client()
	result, err := client.Send(context.Background(), zohoAccount(), Message{To: "bob@client.com", ToName: "Bob", Subject: "Hi Bob", Text: "Plain text"})
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	if result.ProviderMessageID != "1709876190693100009" {
		t.Fatalf("message id lost precision: %q", result.ProviderMessageID)
	}
	if _, err := client.Send(context.Background(), zohoAccount(), Message{To: "bob@client.com", Subject: "Hi", Text: "Plain", HTML: "<p>Rich</p>"}); err != nil {
		t.Fatalf("send html: %v", err)
	}
	want := []map[string]string{
		{"fromAddress": "team@zylker.com", "toAddress": "bob@client.com", "subject": "Hi Bob", "content": "Plain text", "mailFormat": "plaintext"},
		{"fromAddress": "team@zylker.com", "toAddress": "bob@client.com", "subject": "Hi", "content": "<p>Rich</p>", "mailFormat": "html"},
	}
	if len(payloads) != 2 {
		t.Fatalf("got %d payloads", len(payloads))
	}
	for i := range want {
		for k, v := range want[i] {
			if payloads[i][k] != v {
				t.Errorf("payload %d %s = %q, want %q", i, k, payloads[i][k], v)
			}
		}
		if _, ok := payloads[i]["action"]; ok {
			t.Errorf("send payload must not include action")
		}
	}

	unverified := zohoAccount()
	unverified.ZohoAccountID = ""
	if _, err := client.Send(context.Background(), unverified, Message{To: "bob@client.com", Subject: "Hi", Text: "x"}); KindOf(err) != KindPermanent || !strings.Contains(err.Error(), "verify") {
		t.Fatalf("expected permanent verify-first error, got %v", err)
	}
}

func TestZohoErrorClassification(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   ErrorKind
	}{
		{"invalid input", http.StatusBadRequest, `{"status":{"code":400,"description":"Invalid Input"},"data":{"errorCode":"PATTERN_NOT_MATCHED","moreInfo":"toAddress"}}`, KindPermanent},
		{"expired token", http.StatusUnauthorized, `{"status":{"code":401,"description":"Invalid Input"},"data":{"errorCode":"INVALID_OAUTHTOKEN"}}`, KindAuth},
		{"throttled", http.StatusTooManyRequests, `{"status":{"code":429,"description":"Too many requests"}}`, KindRateLimited},
		{"server error on send", http.StatusInternalServerError, `<html>oops</html>`, KindUnknownOutcome},
		{"200 with error code", http.StatusOK, `{"status":{"code":404,"description":"Account not found"},"data":{"errorCode":"ACCOUNT_NOT_FOUND"}}`, KindPermanent},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeProviders(t)
			f.zoho("/zmail/com.au/api/accounts/2560636000000008002/messages", func(w http.ResponseWriter, r *http.Request) {
				writeRaw(w, tc.status, tc.body)
			})
			_, err := f.client().Send(context.Background(), zohoAccount(), Message{To: "bob@client.com", Subject: "Hi", Text: "x"})
			if got := KindOf(err); got != tc.want {
				t.Fatalf("kind = %v, want %v (err %v)", got, tc.want, err)
			}
		})
	}
}

func TestZohoListInbox(t *testing.T) {
	f := newFakeProviders(t)
	f.zoho("/zmail/com.au/api/accounts/2560636000000008002/messages/view", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("folderId") != "2560636000000008014" || q.Get("limit") != "100" || q.Get("sortorder") != "false" {
			t.Errorf("unexpected query %q", r.URL.RawQuery)
		}
		writeRaw(w, http.StatusOK, `{"status":{"code":200,"description":"success"},"data":[
 {"messageId":1709876190693100009,"folderId":2560636000000008014,"threadId":0,"fromAddress":"Bob@Client.com","sender":"Bob Client",
  "toAddress":"&lt;team@zylker.com&gt;","subject":"Re: Quote &amp; terms","summary":"Sounds good &amp; thanks","receivedTime":"1425388373920","status":"0"},
 {"messageId":"1709876190693100011","folderId":"2560636000000008014","threadId":"1709876190693100000","fromAddress":"carol@client.com","sender":"carol@client.com",
  "subject":"Newest","summary":"Hello","receivedTime":1425388400000,"status":"1"},
 {"messageId":"not-a-number","folderId":"1","fromAddress":"x@y.com","receivedTime":"1"}
]}`)
	})
	items, err := f.client().ListInbox(context.Background(), zohoAccount(), 500)
	if err != nil {
		t.Fatalf("list inbox: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("expected 2 items, got %+v", items)
	}
	newest, older := items[0], items[1]
	if newest.Ref != "2560636000000008014:1709876190693100011" || newest.Unread || newest.ThreadID != "1709876190693100000" || newest.FromName != "" {
		t.Fatalf("unexpected newest: %+v", newest)
	}
	if older.Ref != "2560636000000008014:1709876190693100009" || !older.Unread || older.FromName != "Bob Client" || older.FromEmail != "bob@client.com" {
		t.Fatalf("unexpected older: %+v", older)
	}
	if older.Subject != "Re: Quote & terms" || older.Snippet != "Sounds good & thanks" || older.To != "<team@zylker.com>" || older.Date.UnixMilli() != 1425388373920 {
		t.Fatalf("fields not unescaped/mapped: %+v", older)
	}
}

func TestZohoGetMessageAndReply(t *testing.T) {
	f := newFakeProviders(t)
	base := "/zmail/com.au/api/accounts/2560636000000008002/folders/2560636000000008014/messages/1709876190693100009"
	f.zoho(base+"/details", func(w http.ResponseWriter, r *http.Request) {
		writeRaw(w, http.StatusOK, `{"status":{"code":200,"description":"success"},"data":{"messageId":1709876190693100009,"folderId":2560636000000008014,
 "fromAddress":"\"Bob Client\" &lt;bob@client.com&gt;","sender":"Bob Client","toAddress":"team@zylker.com","subject":"Pricing","summary":"Hi","receivedTime":1425388373920,"status":"1"}}`)
	})
	f.zoho(base+"/content", func(w http.ResponseWriter, r *http.Request) {
		writeRaw(w, http.StatusOK, `{"status":{"code":200,"description":"success"},"data":{"messageId":1709876190693100009,"content":"<div>Hello team,<br />Can you send <b>pricing</b>?</div><style>.x{}</style>"}}`)
	})
	var replyPayload map[string]string
	f.zoho("/zmail/com.au/api/accounts/2560636000000008002/messages/1709876190693100009", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s", r.Method)
		}
		_ = json.NewDecoder(r.Body).Decode(&replyPayload)
		writeRaw(w, http.StatusOK, `{"status":{"code":200,"description":"success"},"data":{"messageId":"1709876190693100099"}}`)
	})
	client := f.client()
	msg, err := client.GetMessage(context.Background(), zohoAccount(), "2560636000000008014:1709876190693100009")
	if err != nil {
		t.Fatalf("get message: %v", err)
	}
	if msg.FromEmail != "bob@client.com" || msg.Subject != "Pricing" || !strings.Contains(msg.HTMLBody, "<b>pricing</b>") {
		t.Fatalf("unexpected message: %+v", msg)
	}
	if msg.TextBody != "Hello team,\nCan you send pricing?" {
		t.Fatalf("text body = %q", msg.TextBody)
	}
	result, err := client.Reply(context.Background(), zohoAccount(), "2560636000000008014:1709876190693100009", "Sure, attached.")
	if err != nil {
		t.Fatalf("reply: %v", err)
	}
	if result.ProviderMessageID != "1709876190693100099" {
		t.Fatalf("result = %+v", result)
	}
	want := map[string]string{"fromAddress": "team@zylker.com", "toAddress": "bob@client.com", "subject": "Re: Pricing", "content": "Sure, attached.", "mailFormat": "plaintext", "action": "reply"}
	for k, v := range want {
		if replyPayload[k] != v {
			t.Errorf("reply %s = %q, want %q", k, replyPayload[k], v)
		}
	}
	if _, err := client.GetMessage(context.Background(), zohoAccount(), "1/../2:3"); KindOf(err) != KindPermanent {
		t.Fatalf("expected invalid ref to be permanent, got %v", err)
	}
}
