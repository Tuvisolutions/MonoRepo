package mailer

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"strings"
	"testing"
	"time"
)

var fixedNow = time.Date(2026, 11, 30, 9, 30, 0, 0, time.UTC)

func TestBuildMIMERejectsHeaderInjection(t *testing.T) {
	cases := map[string][]string{
		"subject":  {"Ana", "sales@example.com", "", "Bob", "bob@client.com", "Hi\r\nBcc: victim@example.com"},
		"to name":  {"Ana", "sales@example.com", "", "Bob\nBcc: x@y.com", "bob@client.com", "Hi"},
		"from":     {"Ana\r", "sales@example.com", "", "Bob", "bob@client.com", "Hi"},
		"reply-to": {"Ana", "sales@example.com", "a@b.com\r\nX: y", "Bob", "bob@client.com", "Hi"},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			_, _, err := BuildMIME(args[0], args[1], args[2], args[3], args[4], args[5], "body", "", "", "", fixedNow)
			if err == nil {
				t.Fatal("expected header injection to be rejected")
			}
		})
	}
	if _, _, err := BuildMIME("Ana", "sales@example.com", "", "", "not-an-email", "Hi", "body", "", "", "", fixedNow); err == nil {
		t.Fatal("expected invalid recipient to be rejected")
	}
	if _, _, err := BuildMIME("Ana", "sales@example.com", "", "", "bob@client.com", "Hi", "  ", "", "", "", fixedNow); err == nil {
		t.Fatal("expected empty body to be rejected")
	}
}

func TestBuildMIMEEncodesUTF8AndAlternative(t *testing.T) {
	raw, messageID, err := BuildMIME("Zoë Sales", "sales@example.com", "", "Bob", "bob@client.com",
		"Grüße — your quote", "Hello Bob ✓", "<p>Hello <b>Bob</b> ✓</p>", "<orig@client.com>", "<a@x> <orig@client.com>", fixedNow)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if !strings.HasPrefix(messageID, "<") || !strings.HasSuffix(messageID, "@example.com>") || len(messageID) != len("<@example.com>")+32 {
		t.Fatalf("message id = %q", messageID)
	}
	if bytes.Contains(raw, []byte("\n")) && !bytes.Contains(raw, []byte("\r\n")) {
		t.Fatal("expected CRLF line endings")
	}
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	rawSubject := msg.Header.Get("Subject")
	if !strings.HasPrefix(strings.ToLower(rawSubject), "=?utf-8?q?") {
		t.Fatalf("subject not Q-encoded: %q", rawSubject)
	}
	subject, err := (&mime.WordDecoder{}).DecodeHeader(rawSubject)
	if err != nil || subject != "Grüße — your quote" {
		t.Fatalf("decoded subject = %q (%v)", subject, err)
	}
	from, err := mail.ParseAddress(msg.Header.Get("From"))
	if err != nil || from.Name != "Zoë Sales" || from.Address != "sales@example.com" {
		t.Fatalf("from = %+v (%v)", from, err)
	}
	if msg.Header.Get("Date") != fixedNow.Format(time.RFC1123Z) || msg.Header.Get("MIME-Version") != "1.0" {
		t.Fatalf("date/mime-version headers wrong: %v", msg.Header)
	}
	if msg.Header.Get("In-Reply-To") != "<orig@client.com>" || msg.Header.Get("References") != "<a@x> <orig@client.com>" {
		t.Fatalf("threading headers wrong: %v", msg.Header)
	}
	if msg.Header.Get("Reply-To") != "" {
		t.Fatalf("unexpected Reply-To")
	}
	mediaType, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/alternative" {
		t.Fatalf("content type = %q (%v)", mediaType, err)
	}
	reader := multipart.NewReader(msg.Body, params["boundary"])
	var types, bodies []string
	for {
		part, err := reader.NextRawPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("next part: %v", err)
		}
		if part.Header.Get("Content-Transfer-Encoding") != "quoted-printable" {
			t.Fatalf("part encoding = %q", part.Header.Get("Content-Transfer-Encoding"))
		}
		body, err := io.ReadAll(quotedprintable.NewReader(part))
		if err != nil {
			t.Fatalf("read part: %v", err)
		}
		types = append(types, part.Header.Get("Content-Type"))
		bodies = append(bodies, string(body))
	}
	if fmt.Sprint(types) != "[text/plain; charset=UTF-8 text/html; charset=UTF-8]" {
		t.Fatalf("part order = %v", types)
	}
	if bodies[0] != "Hello Bob ✓" || bodies[1] != "<p>Hello <b>Bob</b> ✓</p>" {
		t.Fatalf("bodies = %q", bodies)
	}
}

func TestHTMLToText(t *testing.T) {
	got := HTMLToText(`<html><head><title>x</title><style>p{color:red}</style></head><body><p>Hi&nbsp;Bob,</p><p>Line&amp;two<br>three</p><ul><li>a</li><li>b</li></ul><script>alert(1)</script></body></html>`)
	want := "Hi Bob,\nLine&two\nthree\n\n- a\n- b"
	if got != want {
		t.Fatalf("HTMLToText = %q, want %q", got, want)
	}
}

func TestRegions(t *testing.T) {
	if !ValidRegion("com.au") || !ValidRegion(" EU ") || ValidRegion("evil.com/x") || ValidRegion("") {
		t.Fatal("ValidRegion mismatch")
	}
	regions := ZohoRegions()
	regions[0] = "mutated"
	if ZohoRegions()[0] != "com" {
		t.Fatal("ZohoRegions must return a copy")
	}
	ep := defaultEndpoints()
	if ep.ZohoMail("ca") != "https://mail.zohocloud.ca" || ep.ZohoAccounts("com.au") != "https://accounts.zoho.com.au" || ep.ZohoMail("") != "https://mail.zoho.com" {
		t.Fatalf("unexpected hosts: %s %s %s", ep.ZohoMail("ca"), ep.ZohoAccounts("com.au"), ep.ZohoMail(""))
	}
	if ep.ZohoMail("evil.com/x") != "https://mail.zoho.com" {
		t.Fatal("invalid region must fall back to com")
	}
}

func TestKindOf(t *testing.T) {
	if KindOf(errors.New("plain")) != KindUnknownOutcome {
		t.Fatal("unclassified errors must be unknown outcome")
	}
	wrapped := fmt.Errorf("context: %w", &Error{Kind: KindRateLimited, Op: "send", Message: "slow down"})
	if KindOf(wrapped) != KindRateLimited {
		t.Fatal("KindOf must unwrap")
	}
	if (&Error{Op: "send", Message: "boom"}).Error() != "send: boom" {
		t.Fatal("Error() format")
	}
	long := newError(KindPermanent, "op", 0, strings.Repeat("é", 400))
	if len([]rune(long.Message)) > maxProviderText+1 {
		t.Fatalf("message not truncated: %d runes", len([]rune(long.Message)))
	}
}
