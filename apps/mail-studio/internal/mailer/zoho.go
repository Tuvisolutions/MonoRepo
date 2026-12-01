package mailer

import (
	"bytes"
	"context"
	"encoding/json"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const zohoReadScopeWarning = "Sending may work, but the inbox needs the ZohoMail.folders.READ and ZohoMail.messages.READ (or .ALL) scopes."

var zohoIDPattern = regexp.MustCompile(`^[0-9]{1,30}$`)

// zohoID accepts Zoho identifiers delivered as JSON numbers or strings and
// keeps their exact digits (they routinely exceed 2^53).
type zohoID string

func (z *zohoID) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(string(b))
	switch {
	case s == "" || s == "null":
		*z = ""
	case strings.HasPrefix(s, `"`):
		var str string
		if err := json.Unmarshal(b, &str); err != nil {
			return err
		}
		*z = zohoID(strings.TrimSpace(str))
	default:
		*z = zohoID(s)
	}
	return nil
}

func (z zohoID) String() string { return string(z) }

type zohoStatus struct {
	Code        int    `json:"code"`
	Description string `json:"description"`
}

type zohoEnvelope struct {
	Status zohoStatus      `json:"status"`
	Data   json.RawMessage `json:"data"`
}

type zohoErrorData struct {
	ErrorCode string `json:"errorCode"`
	MoreInfo  string `json:"moreInfo"`
}

func (c *Client) zohoBase(a Account) string {
	return strings.TrimRight(c.ep.ZohoMail(normalizeRegion(a.Region)), "/")
}

// zohoDo performs an authenticated Zoho Mail API call and returns the
// envelope's data on success.
func (c *Client) zohoDo(ctx context.Context, a Account, method, path string, query url.Values, payload any, limit int64, op string, isSend bool) (json.RawMessage, error) {
	token, err := c.accessToken(ctx, a)
	if err != nil {
		return nil, err
	}
	endpoint := c.zohoBase(a) + path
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
	req.Header.Set("Authorization", "Zoho-oauthtoken "+token)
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
		return nil, newError(kind, op, 0, "Zoho request failed: "+networkReason(err))
	}
	defer resp.Body.Close()
	data, readErr := io.ReadAll(io.LimitReader(resp.Body, limit))

	var envelope zohoEnvelope
	decodeErr := json.Unmarshal(data, &envelope)
	statusOK := resp.StatusCode >= 200 && resp.StatusCode < 300
	codeOK := envelope.Status.Code == 0 || envelope.Status.Code == 200 || envelope.Status.Code == 201
	if statusOK && codeOK {
		if readErr != nil || (decodeErr != nil && len(bytes.TrimSpace(data)) > 0) {
			kind := KindTransient
			if isSend {
				// The provider answered 2xx, so the message was most likely accepted.
				return json.RawMessage("{}"), nil
			}
			return nil, newError(kind, op, resp.StatusCode, "could not read the Zoho response")
		}
		return envelope.Data, nil
	}
	return nil, c.zohoError(a, op, resp, envelope, isSend)
}

func (c *Client) zohoError(a Account, op string, resp *http.Response, envelope zohoEnvelope, isSend bool) error {
	var detail zohoErrorData
	_ = json.Unmarshal(envelope.Data, &detail)
	status := resp.StatusCode
	if status >= 200 && status < 300 && envelope.Status.Code >= 400 {
		status = envelope.Status.Code
	}
	message := strings.TrimSpace(envelope.Status.Description)
	if detail.ErrorCode != "" {
		if message != "" {
			message += " "
		}
		message += "(" + detail.ErrorCode + ")"
	}
	if strings.TrimSpace(detail.MoreInfo) != "" {
		message += " " + strings.TrimSpace(detail.MoreInfo)
	}
	if strings.TrimSpace(message) == "" {
		message = resp.Status
	}
	code := strings.ToUpper(detail.ErrorCode)

	var kind ErrorKind
	switch {
	case status == http.StatusUnauthorized ||
		strings.Contains(code, "INVALID_OAUTHTOKEN") ||
		strings.Contains(code, "INVALID_TICKET") ||
		strings.Contains(code, "OAUTH"):
		c.invalidateToken(a)
		kind = KindAuth
	case status == http.StatusTooManyRequests ||
		strings.Contains(code, "THROTTLE") ||
		strings.Contains(code, "LIMIT_EXCEEDED") ||
		strings.Contains(code, "TOO_MANY") ||
		looksRateLimited(message):
		kind = KindRateLimited
	case status == http.StatusForbidden:
		kind = KindAuth
	case status >= 500:
		if isSend {
			kind = KindUnknownOutcome
		} else {
			kind = KindTransient
		}
	default:
		kind = KindPermanent
	}
	mailErr := newError(kind, op, status, "Zoho "+strconv.Itoa(status)+": "+message)
	mailErr.reason = code
	return mailErr
}

type zohoAccountRecord struct {
	AccountID           zohoID `json:"accountId"`
	PrimaryEmailAddress string `json:"primaryEmailAddress"`
	MailboxAddress      string `json:"mailboxAddress"`
	IncomingUserName    string `json:"incomingUserName"`
	EmailAddress        []struct {
		MailID string `json:"mailId"`
	} `json:"emailAddress"`
	SendMailDetails []struct {
		FromAddress string `json:"fromAddress"`
	} `json:"sendMailDetails"`
}

func (r zohoAccountRecord) matches(email string) bool {
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" {
		return false
	}
	candidates := []string{r.PrimaryEmailAddress, r.MailboxAddress, r.IncomingUserName}
	for _, e := range r.EmailAddress {
		candidates = append(candidates, e.MailID)
	}
	for _, s := range r.SendMailDetails {
		candidates = append(candidates, s.FromAddress)
	}
	for _, candidate := range candidates {
		if strings.EqualFold(strings.TrimSpace(candidate), email) {
			return true
		}
	}
	return false
}

type zohoFolder struct {
	FolderID   zohoID `json:"folderId"`
	FolderName string `json:"folderName"`
	FolderType string `json:"folderType"`
	Path       string `json:"path"`
}

func (c *Client) zohoInboxFolder(ctx context.Context, a Account, accountID, op string) (string, error) {
	data, err := c.zohoDo(ctx, a, http.MethodGet, "/api/accounts/"+accountID+"/folders", nil, nil, maxBodyBytes, op, false)
	if err != nil {
		return "", err
	}
	var folders []zohoFolder
	if err := json.Unmarshal(data, &folders); err != nil {
		return "", newError(KindTransient, op, 0, "could not decode the Zoho folder list")
	}
	fallback := ""
	for _, f := range folders {
		id := f.FolderID.String()
		if !zohoIDPattern.MatchString(id) {
			continue
		}
		if strings.EqualFold(f.FolderType, "Inbox") {
			if strings.EqualFold(strings.TrimSpace(f.Path), "/Inbox") {
				return id, nil
			}
			if fallback == "" {
				fallback = id
			}
		}
	}
	if fallback == "" {
		for _, f := range folders {
			if strings.EqualFold(strings.TrimSpace(f.FolderName), "Inbox") && zohoIDPattern.MatchString(f.FolderID.String()) {
				return f.FolderID.String(), nil
			}
		}
		return "", newError(KindPermanent, op, 0, "no Inbox folder was found in the Zoho account")
	}
	return fallback, nil
}

func (c *Client) zohoVerify(ctx context.Context, a Account) (VerifyResult, error) {
	data, err := c.zohoDo(ctx, a, http.MethodGet, "/api/accounts", nil, nil, maxBodyBytes, "verify", false)
	if err != nil {
		return VerifyResult{}, err
	}
	var accounts []zohoAccountRecord
	if err := json.Unmarshal(data, &accounts); err != nil {
		return VerifyResult{}, newError(KindTransient, "verify", 0, "could not decode the Zoho account list")
	}
	var match *zohoAccountRecord
	for i := range accounts {
		if accounts[i].matches(a.Email) {
			match = &accounts[i]
			break
		}
	}
	if match == nil {
		return VerifyResult{}, newError(KindAuth, "verify", 0, "no Zoho mailbox for "+strings.ToLower(strings.TrimSpace(a.Email))+" is accessible with these credentials")
	}
	accountID := match.AccountID.String()
	if !zohoIDPattern.MatchString(accountID) {
		return VerifyResult{}, newError(KindTransient, "verify", 0, "Zoho returned an invalid account ID")
	}
	result := VerifyResult{
		MailboxEmail:  strings.ToLower(strings.TrimSpace(match.PrimaryEmailAddress)),
		ZohoAccountID: accountID,
	}
	if result.MailboxEmail == "" {
		result.MailboxEmail = strings.ToLower(strings.TrimSpace(a.Email))
	}

	folderID, err := c.zohoInboxFolder(ctx, a, accountID, "verify")
	if err != nil {
		if k := KindOf(err); k == KindAuth || k == KindPermanent {
			result.Warning = zohoReadScopeWarning
			return result, nil
		}
		return VerifyResult{}, err
	}
	result.ZohoInboxFolderID = folderID

	query := url.Values{}
	query.Set("folderId", folderID)
	query.Set("limit", "1")
	if _, err := c.zohoDo(ctx, a, http.MethodGet, "/api/accounts/"+accountID+"/messages/view", query, nil, maxBodyBytes, "verify", false); err != nil {
		if k := KindOf(err); k == KindAuth || k == KindPermanent {
			result.Warning = zohoReadScopeWarning
			return result, nil
		}
		return VerifyResult{}, err
	}
	result.CanReadInbox = true
	return result, nil
}

func (c *Client) zohoAccountID(a Account, op string) (string, error) {
	id := strings.TrimSpace(a.ZohoAccountID)
	if id == "" {
		return "", newError(KindPermanent, op, 0, "verify the account first so its Zoho account ID is known")
	}
	if !zohoIDPattern.MatchString(id) {
		return "", newError(KindPermanent, op, 0, "the stored Zoho account ID is invalid; verify the account again")
	}
	return id, nil
}

func (c *Client) zohoSend(ctx context.Context, a Account, m Message) (SendResult, error) {
	accountID, err := c.zohoAccountID(a, "send")
	if err != nil {
		return SendResult{}, err
	}
	to, err := bareAddress(m.To)
	if err != nil || strings.ContainsAny(m.To, "\r\n") {
		return SendResult{}, newError(KindPermanent, "send", 0, "recipient email is invalid")
	}
	from, err := bareAddress(a.Email)
	if err != nil {
		return SendResult{}, newError(KindPermanent, "send", 0, "from email is invalid")
	}
	if strings.ContainsAny(m.Subject, "\r\n") {
		return SendResult{}, newError(KindPermanent, "send", 0, "subject must not contain line breaks")
	}
	content, format := m.Text, "plaintext"
	if strings.TrimSpace(m.HTML) != "" {
		content, format = m.HTML, "html"
	}
	if strings.TrimSpace(content) == "" {
		return SendResult{}, newError(KindPermanent, "send", 0, "message body is required")
	}
	payload := map[string]string{
		"fromAddress": from,
		"toAddress":   to,
		"subject":     strings.TrimSpace(m.Subject),
		"content":     content,
		"mailFormat":  format,
	}
	data, err := c.zohoDo(ctx, a, http.MethodPost, "/api/accounts/"+accountID+"/messages", nil, payload, maxBodyBytes, "send", true)
	if err != nil {
		return SendResult{}, err
	}
	return zohoSendResult(data), nil
}

func zohoSendResult(data json.RawMessage) SendResult {
	var parsed struct {
		MessageID zohoID `json:"messageId"`
		ThreadID  zohoID `json:"threadId"`
	}
	_ = json.Unmarshal(data, &parsed)
	id := parsed.MessageID.String()
	if id == "" {
		id = "zoho:unavailable"
	}
	return SendResult{ProviderMessageID: id, ThreadID: parsed.ThreadID.String()}
}

type zohoMessageRecord struct {
	MessageID    zohoID `json:"messageId"`
	FolderID     zohoID `json:"folderId"`
	ThreadID     zohoID `json:"threadId"`
	FromAddress  string `json:"fromAddress"`
	Sender       string `json:"sender"`
	ToAddress    string `json:"toAddress"`
	Subject      string `json:"subject"`
	Summary      string `json:"summary"`
	ReceivedTime zohoID `json:"receivedTime"`
	SentDateGMT  zohoID `json:"sentDateInGMT"`
	Status       zohoID `json:"status"`
}

func (r zohoMessageRecord) item(defaultFolder string) InboxItem {
	folder := r.FolderID.String()
	if folder == "" {
		folder = defaultFolder
	}
	name, email := parseFrom(r.FromAddress)
	if sender := strings.TrimSpace(html.UnescapeString(r.Sender)); sender != "" && !strings.EqualFold(sender, email) {
		name = sender
	}
	item := InboxItem{
		Ref:       folder + ":" + r.MessageID.String(),
		FromName:  name,
		FromEmail: email,
		To:        strings.TrimSpace(html.UnescapeString(r.ToAddress)),
		Subject:   strings.TrimSpace(html.UnescapeString(r.Subject)),
		Snippet:   strings.TrimSpace(html.UnescapeString(r.Summary)),
	}
	if thread := r.ThreadID.String(); thread != "" && thread != "0" {
		item.ThreadID = thread
	}
	for _, candidate := range []zohoID{r.ReceivedTime, r.SentDateGMT} {
		if ms, err := strconv.ParseInt(candidate.String(), 10, 64); err == nil && ms > 0 {
			item.Date = time.UnixMilli(ms).UTC()
			break
		}
	}
	status := strings.ToLower(strings.TrimSpace(r.Status.String()))
	item.Unread = status == "unread" || status == "0"
	return item
}

func (c *Client) zohoListInbox(ctx context.Context, a Account, limit int) ([]InboxItem, error) {
	accountID, err := c.zohoAccountID(a, "inbox")
	if err != nil {
		return nil, err
	}
	folderID := strings.TrimSpace(a.ZohoInboxFolderID)
	if folderID == "" {
		if folderID, err = c.zohoInboxFolder(ctx, a, accountID, "inbox"); err != nil {
			return nil, err
		}
	}
	if !zohoIDPattern.MatchString(folderID) {
		return nil, newError(KindPermanent, "inbox", 0, "the stored Zoho inbox folder ID is invalid; verify the account again")
	}
	query := url.Values{}
	query.Set("folderId", folderID)
	query.Set("start", "1")
	query.Set("limit", strconv.Itoa(limit))
	query.Set("sortorder", "false")
	data, err := c.zohoDo(ctx, a, http.MethodGet, "/api/accounts/"+accountID+"/messages/view", query, nil, maxBodyBytes, "inbox", false)
	if err != nil {
		return nil, err
	}
	var records []zohoMessageRecord
	if err := json.Unmarshal(data, &records); err != nil {
		return nil, newError(KindTransient, "inbox", 0, "could not decode the Zoho inbox listing")
	}
	out := make([]InboxItem, 0, len(records))
	for _, r := range records {
		if !zohoIDPattern.MatchString(r.MessageID.String()) {
			continue
		}
		out = append(out, r.item(folderID))
		if len(out) == limit {
			break
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Date.After(out[j].Date) })
	return out, nil
}

func parseZohoRef(ref string) (string, string, bool) {
	folder, message, ok := strings.Cut(strings.TrimSpace(ref), ":")
	if !ok || !zohoIDPattern.MatchString(folder) || !zohoIDPattern.MatchString(message) {
		return "", "", false
	}
	return folder, message, true
}

func (c *Client) zohoDetails(ctx context.Context, a Account, accountID, folderID, messageID, op string) (zohoMessageRecord, error) {
	path := "/api/accounts/" + accountID + "/folders/" + folderID + "/messages/" + messageID + "/details"
	data, err := c.zohoDo(ctx, a, http.MethodGet, path, nil, nil, maxBodyBytes, op, false)
	if err != nil {
		return zohoMessageRecord{}, err
	}
	var record zohoMessageRecord
	if err := json.Unmarshal(data, &record); err != nil {
		return zohoMessageRecord{}, newError(KindTransient, op, 0, "could not decode the Zoho message details")
	}
	if record.MessageID == "" {
		record.MessageID = zohoID(messageID)
	}
	if record.FolderID == "" {
		record.FolderID = zohoID(folderID)
	}
	return record, nil
}

func (c *Client) zohoGetMessage(ctx context.Context, a Account, ref string) (*InboxMessage, error) {
	accountID, err := c.zohoAccountID(a, "message")
	if err != nil {
		return nil, err
	}
	folderID, messageID, ok := parseZohoRef(ref)
	if !ok {
		return nil, newError(KindPermanent, "message", 0, "invalid message reference")
	}
	record, err := c.zohoDetails(ctx, a, accountID, folderID, messageID, "message")
	if err != nil {
		return nil, err
	}
	path := "/api/accounts/" + accountID + "/folders/" + folderID + "/messages/" + messageID + "/content"
	data, err := c.zohoDo(ctx, a, http.MethodGet, path, nil, nil, maxMessageBytes, "message", false)
	if err != nil {
		return nil, err
	}
	var content struct {
		Content string `json:"content"`
	}
	if err := json.Unmarshal(data, &content); err != nil {
		return nil, newError(KindTransient, "message", 0, "could not decode the Zoho message content")
	}
	item := record.item(folderID)
	item.Ref = folderID + ":" + messageID
	return &InboxMessage{
		InboxItem: item,
		HTMLBody:  content.Content,
		TextBody:  HTMLToText(content.Content),
	}, nil
}

func (c *Client) zohoReply(ctx context.Context, a Account, ref, text string) (SendResult, error) {
	if strings.TrimSpace(text) == "" {
		return SendResult{}, newError(KindPermanent, "reply", 0, "reply text is required")
	}
	accountID, err := c.zohoAccountID(a, "reply")
	if err != nil {
		return SendResult{}, err
	}
	folderID, messageID, ok := parseZohoRef(ref)
	if !ok {
		return SendResult{}, newError(KindPermanent, "reply", 0, "invalid message reference")
	}
	record, err := c.zohoDetails(ctx, a, accountID, folderID, messageID, "reply")
	if err != nil {
		return SendResult{}, err
	}
	_, to := parseFrom(record.FromAddress)
	if to == "" {
		return SendResult{}, newError(KindPermanent, "reply", 0, "the original message has no reply address")
	}
	from, err := bareAddress(a.Email)
	if err != nil {
		return SendResult{}, newError(KindPermanent, "reply", 0, "from email is invalid")
	}
	subject := replySubject(html.UnescapeString(record.Subject))
	if strings.ContainsAny(subject, "\r\n") {
		subject = strings.Join(strings.Fields(subject), " ")
	}
	payload := map[string]string{
		"fromAddress": from,
		"toAddress":   to,
		"subject":     subject,
		"content":     text,
		"mailFormat":  "plaintext",
		"action":      "reply",
	}
	data, err := c.zohoDo(ctx, a, http.MethodPost, "/api/accounts/"+accountID+"/messages/"+messageID, nil, payload, maxBodyBytes, "reply", true)
	if err != nil {
		return SendResult{}, err
	}
	return zohoSendResult(data), nil
}
