package mailer

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const gmailReadScopeWarning = "Sending may work, but the inbox needs the gmail.modify (or gmail.readonly) scope."

var gmailIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

type gmailAPIError struct {
	Error struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Status  string `json:"status"`
		Errors  []struct {
			Reason string `json:"reason"`
		} `json:"errors"`
		Details []struct {
			Reason string `json:"reason"`
		} `json:"details"`
	} `json:"error"`
}

// gmailDo performs an authenticated Gmail API call and classifies failures.
func (c *Client) gmailDo(ctx context.Context, a Account, method, path string, query url.Values, payload any, limit int64, op string, isSend bool) ([]byte, error) {
	token, err := c.accessToken(ctx, a)
	if err != nil {
		return nil, err
	}
	endpoint := c.ep.GmailAPIBase + path
	if len(query) > 0 {
		endpoint += "?" + query.Encode()
	}
	var body io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return nil, newError(KindPermanent, op, 0, "could not encode the request")
		}
		body = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return nil, newError(KindTransient, op, 0, "could not build the request")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.http.Do(req)
	if err != nil {
		kind := KindTransient
		if isSend {
			kind = KindUnknownOutcome
		}
		return nil, newError(kind, op, 0, "Gmail request failed: "+networkReason(err))
	}
	defer resp.Body.Close()
	data, readErr := io.ReadAll(io.LimitReader(resp.Body, limit))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if readErr != nil {
			kind := KindTransient
			if isSend {
				kind = KindUnknownOutcome
			}
			return nil, newError(kind, op, resp.StatusCode, "could not read the Gmail response")
		}
		return data, nil
	}
	return nil, c.gmailError(a, op, resp, data, isSend)
}

func (c *Client) gmailError(a Account, op string, resp *http.Response, data []byte, isSend bool) error {
	var parsed gmailAPIError
	_ = json.Unmarshal(data, &parsed)
	message := strings.TrimSpace(parsed.Error.Message)
	if message == "" {
		message = resp.Status
	}
	reasons := make([]string, 0, len(parsed.Error.Errors)+len(parsed.Error.Details))
	for _, e := range parsed.Error.Errors {
		reasons = append(reasons, e.Reason)
	}
	for _, d := range parsed.Error.Details {
		reasons = append(reasons, d.Reason)
	}
	reason := strings.Join(reasons, ",")
	lowerReason := strings.ToLower(reason)

	var kind ErrorKind
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		c.invalidateToken(a)
		kind = KindAuth
	case resp.StatusCode == http.StatusTooManyRequests:
		kind = KindRateLimited
	case resp.StatusCode == http.StatusForbidden:
		if strings.Contains(lowerReason, "ratelimitexceeded") ||
			strings.Contains(lowerReason, "userratelimitexceeded") ||
			strings.Contains(lowerReason, "dailylimitexceeded") ||
			strings.Contains(lowerReason, "quotaexceeded") {
			kind = KindRateLimited
		} else {
			kind = KindAuth
		}
	case resp.StatusCode >= 500:
		if isSend {
			kind = KindUnknownOutcome
		} else {
			kind = KindTransient
		}
	default:
		kind = KindPermanent
	}
	mailErr := newError(kind, op, resp.StatusCode, "Gmail "+strconv.Itoa(resp.StatusCode)+": "+message)
	mailErr.reason = reason
	return mailErr
}

func isInsufficientScope(err error) bool {
	mailErr, ok := err.(*Error)
	if !ok || mailErr == nil || mailErr.Status != http.StatusForbidden {
		return false
	}
	lower := strings.ToLower(mailErr.reason + " " + mailErr.Message)
	return strings.Contains(lower, "insufficientpermissions") ||
		strings.Contains(lower, "access_token_scope_insufficient") ||
		strings.Contains(lower, "insufficient authentication scopes") ||
		strings.Contains(lower, "insufficient permission")
}

func (c *Client) gmailVerify(ctx context.Context, a Account) (VerifyResult, error) {
	result := VerifyResult{MailboxEmail: strings.ToLower(strings.TrimSpace(a.Email))}
	data, err := c.gmailDo(ctx, a, http.MethodGet, "/users/me/profile", nil, nil, maxBodyBytes, "verify", false)
	if err != nil {
		if isInsufficientScope(err) {
			result.Warning = gmailReadScopeWarning
			return result, nil
		}
		return VerifyResult{}, err
	}
	var profile struct {
		EmailAddress string `json:"emailAddress"`
	}
	if err := json.Unmarshal(data, &profile); err != nil {
		return VerifyResult{}, newError(KindTransient, "verify", 0, "could not decode the Gmail profile")
	}
	mailbox := strings.ToLower(strings.TrimSpace(profile.EmailAddress))
	if mailbox != "" && !strings.EqualFold(mailbox, strings.TrimSpace(a.Email)) {
		return VerifyResult{}, newError(KindAuth, "verify", 0, "these credentials belong to a different mailbox ("+mailbox+")")
	}
	if mailbox != "" {
		result.MailboxEmail = mailbox
	}

	query := url.Values{}
	query.Set("maxResults", "1")
	query.Add("labelIds", "INBOX")
	if _, err := c.gmailDo(ctx, a, http.MethodGet, "/users/me/messages", query, nil, maxBodyBytes, "verify", false); err != nil {
		if isInsufficientScope(err) {
			result.Warning = gmailReadScopeWarning
			return result, nil
		}
		return VerifyResult{}, err
	}
	result.CanReadInbox = true
	return result, nil
}

func (c *Client) gmailSendRaw(ctx context.Context, a Account, raw []byte, threadID, op string) (SendResult, error) {
	payload := map[string]string{"raw": base64.RawURLEncoding.EncodeToString(raw)}
	if strings.TrimSpace(threadID) != "" {
		payload["threadId"] = strings.TrimSpace(threadID)
	}
	data, err := c.gmailDo(ctx, a, http.MethodPost, "/users/me/messages/send", nil, payload, maxBodyBytes, op, true)
	if err != nil {
		return SendResult{}, err
	}
	var parsed struct {
		ID       string `json:"id"`
		ThreadID string `json:"threadId"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil || strings.TrimSpace(parsed.ID) == "" {
		// The provider accepted the message (2xx) but the identity is unreadable.
		return SendResult{ProviderMessageID: "gmail:unavailable"}, nil
	}
	return SendResult{ProviderMessageID: parsed.ID, ThreadID: parsed.ThreadID}, nil
}

func (c *Client) gmailSend(ctx context.Context, a Account, m Message) (SendResult, error) {
	raw, _, err := BuildMIME(a.FromName, a.Email, a.ReplyTo, m.ToName, m.To, m.Subject, m.Text, m.HTML, "", "", c.now())
	if err != nil {
		return SendResult{}, newError(KindPermanent, "send", 0, err.Error())
	}
	return c.gmailSendRaw(ctx, a, raw, "", "send")
}

type gmailHeader struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type gmailPart struct {
	MimeType string        `json:"mimeType"`
	Filename string        `json:"filename"`
	Headers  []gmailHeader `json:"headers"`
	Body     struct {
		Data         string `json:"data"`
		AttachmentID string `json:"attachmentId"`
	} `json:"body"`
	Parts []gmailPart `json:"parts"`
}

type gmailMessage struct {
	ID           string    `json:"id"`
	ThreadID     string    `json:"threadId"`
	LabelIDs     []string  `json:"labelIds"`
	Snippet      string    `json:"snippet"`
	InternalDate string    `json:"internalDate"`
	Payload      gmailPart `json:"payload"`
}

func (m gmailMessage) header(name string) string {
	for _, h := range m.Payload.Headers {
		if strings.EqualFold(h.Name, name) {
			return strings.TrimSpace(h.Value)
		}
	}
	return ""
}

func (m gmailMessage) item() InboxItem {
	fromName, fromEmail := parseFrom(m.header("From"))
	item := InboxItem{
		Ref:       m.ID,
		ThreadID:  m.ThreadID,
		FromName:  fromName,
		FromEmail: fromEmail,
		To:        decodeHeader(m.header("To")),
		Subject:   decodeHeader(m.header("Subject")),
		Snippet:   strings.TrimSpace(html.UnescapeString(m.Snippet)),
	}
	if ms, err := strconv.ParseInt(strings.TrimSpace(m.InternalDate), 10, 64); err == nil && ms > 0 {
		item.Date = time.UnixMilli(ms).UTC()
	}
	for _, label := range m.LabelIDs {
		if label == "UNREAD" {
			item.Unread = true
			break
		}
	}
	return item
}

func (c *Client) gmailListInbox(ctx context.Context, a Account, limit int) ([]InboxItem, error) {
	query := url.Values{}
	query.Add("labelIds", "INBOX")
	query.Set("maxResults", strconv.Itoa(limit))
	data, err := c.gmailDo(ctx, a, http.MethodGet, "/users/me/messages", query, nil, maxBodyBytes, "inbox", false)
	if err != nil {
		return nil, err
	}
	var listing struct {
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(data, &listing); err != nil {
		return nil, newError(KindTransient, "inbox", 0, "could not decode the Gmail inbox listing")
	}
	ids := make([]string, 0, len(listing.Messages))
	for _, m := range listing.Messages {
		if gmailIDPattern.MatchString(m.ID) {
			ids = append(ids, m.ID)
		}
		if len(ids) == limit {
			break
		}
	}

	items := make([]*InboxItem, len(ids))
	errs := make([]error, len(ids))
	sem := make(chan struct{}, inboxConcurrency)
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Add(1)
		go func(i int, id string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			metaQuery := url.Values{}
			metaQuery.Set("format", "metadata")
			for _, h := range []string{"From", "To", "Subject", "Date"} {
				metaQuery.Add("metadataHeaders", h)
			}
			raw, err := c.gmailDo(ctx, a, http.MethodGet, "/users/me/messages/"+url.PathEscape(id), metaQuery, nil, maxBodyBytes, "inbox", false)
			if err != nil {
				errs[i] = err
				return
			}
			var msg gmailMessage
			if err := json.Unmarshal(raw, &msg); err != nil {
				errs[i] = newError(KindTransient, "inbox", 0, "could not decode a Gmail message")
				return
			}
			if msg.ID == "" {
				msg.ID = id
			}
			item := msg.item()
			items[i] = &item
		}(i, id)
	}
	wg.Wait()

	out := make([]InboxItem, 0, len(ids))
	for i := range ids {
		if errs[i] != nil {
			if mailErr, ok := errs[i].(*Error); ok && mailErr.Status == http.StatusNotFound {
				continue // deleted between listing and fetch
			}
			return nil, errs[i]
		}
		if items[i] != nil {
			out = append(out, *items[i])
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Date.After(out[j].Date) })
	return out, nil
}

func (c *Client) gmailGetMessage(ctx context.Context, a Account, ref string) (*InboxMessage, error) {
	ref = strings.TrimSpace(ref)
	if !gmailIDPattern.MatchString(ref) {
		return nil, newError(KindPermanent, "message", 0, "invalid message reference")
	}
	query := url.Values{}
	query.Set("format", "full")
	data, err := c.gmailDo(ctx, a, http.MethodGet, "/users/me/messages/"+url.PathEscape(ref), query, nil, maxMessageBytes, "message", false)
	if err != nil {
		return nil, err
	}
	var msg gmailMessage
	if err := json.Unmarshal(data, &msg); err != nil {
		return nil, newError(KindTransient, "message", 0, "could not decode the Gmail message")
	}
	if msg.ID == "" {
		msg.ID = ref
	}
	out := &InboxMessage{
		InboxItem:       msg.item(),
		MessageIDHeader: msg.header("Message-ID"),
		References:      msg.header("References"),
		ReplyTo:         decodeHeader(msg.header("Reply-To")),
	}
	if out.MessageIDHeader == "" {
		out.MessageIDHeader = msg.header("Message-Id")
	}
	var text, htmlBody string
	var foundText, foundHTML bool
	walkGmailParts(msg.Payload, func(part gmailPart) {
		if part.Filename != "" || part.Body.AttachmentID != "" || part.Body.Data == "" {
			return
		}
		mediaType := strings.ToLower(strings.TrimSpace(part.MimeType))
		switch {
		case mediaType == "text/plain" && !foundText:
			text, foundText = decodeGmailData(part.Body.Data), true
		case mediaType == "text/html" && !foundHTML:
			htmlBody, foundHTML = decodeGmailData(part.Body.Data), true
		}
	})
	out.TextBody = text
	out.HTMLBody = htmlBody
	if !foundText && foundHTML {
		out.TextBody = HTMLToText(htmlBody)
	}
	return out, nil
}

func walkGmailParts(part gmailPart, visit func(gmailPart)) {
	visit(part)
	for _, child := range part.Parts {
		walkGmailParts(child, visit)
	}
}

func decodeGmailData(data string) string {
	cleaned := strings.TrimRight(strings.TrimSpace(data), "=")
	cleaned = strings.NewReplacer("\n", "", "\r", "").Replace(cleaned)
	if decoded, err := base64.RawURLEncoding.DecodeString(cleaned); err == nil {
		return bodyText(decoded)
	}
	if decoded, err := base64.RawStdEncoding.DecodeString(cleaned); err == nil {
		return bodyText(decoded)
	}
	return ""
}

func (c *Client) gmailReply(ctx context.Context, a Account, ref, text string) (SendResult, error) {
	if strings.TrimSpace(text) == "" {
		return SendResult{}, newError(KindPermanent, "reply", 0, "reply text is required")
	}
	orig, err := c.gmailGetMessage(ctx, a, ref)
	if err != nil {
		if mailErr, ok := err.(*Error); ok {
			copied := *mailErr
			copied.Op = "reply"
			if copied.Kind == KindUnknownOutcome {
				copied.Kind = KindTransient
			}
			return SendResult{}, &copied
		}
		return SendResult{}, err
	}
	to := firstAddress(orig.ReplyTo)
	if to == "" {
		to = orig.FromEmail
	}
	if strings.EqualFold(to, a.Email) {
		if other := firstAddress(orig.To); other != "" {
			to = other
		}
	}
	if to == "" {
		return SendResult{}, newError(KindPermanent, "reply", 0, "the original message has no reply address")
	}
	toName := ""
	if strings.EqualFold(to, orig.FromEmail) {
		toName = orig.FromName
	}
	references := strings.TrimSpace(strings.Join(strings.Fields(orig.References+" "+orig.MessageIDHeader), " "))
	raw, _, err := BuildMIME(a.FromName, a.Email, a.ReplyTo, toName, to, replySubject(orig.Subject), text, "", orig.MessageIDHeader, references, c.now())
	if err != nil {
		return SendResult{}, newError(KindPermanent, "reply", 0, err.Error())
	}
	return c.gmailSendRaw(ctx, a, raw, orig.ThreadID, "reply")
}
