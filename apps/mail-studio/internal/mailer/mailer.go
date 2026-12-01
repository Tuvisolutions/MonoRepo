// Package mailer talks to mailbox providers (Gmail API and Zoho Mail API)
// over HTTPS using OAuth refresh tokens. It sends messages, reads the inbox,
// and replies to received messages. It never logs or returns secrets.
package mailer

import (
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	ProviderGmail = "gmail"
	ProviderZoho  = "zoho"
)

const (
	defaultHTTPTimeout = 30 * time.Second
	maxBodyBytes       = 1 << 20 // 1 MiB for ordinary API responses
	maxMessageBytes    = 8 << 20 // 8 MiB for full message bodies
	maxInboxLimit      = 100
	inboxConcurrency   = 6
	maxProviderText    = 300
)

var zohoRegions = []string{"com", "eu", "in", "com.au", "jp", "ca", "sa", "uk", "com.cn"}

// ZohoRegions returns the supported Zoho data-centre suffixes in display order.
func ZohoRegions() []string {
	return append([]string(nil), zohoRegions...)
}

// ValidRegion reports whether r is a supported Zoho data-centre suffix.
func ValidRegion(r string) bool {
	r = strings.ToLower(strings.TrimSpace(r))
	for _, candidate := range zohoRegions {
		if candidate == r {
			return true
		}
	}
	return false
}

func normalizeRegion(r string) string {
	r = strings.ToLower(strings.TrimSpace(r))
	if r == "" || !ValidRegion(r) {
		return "com"
	}
	return r
}

func zohoHost(prefix, region string) string {
	region = normalizeRegion(region)
	if region == "ca" {
		return "https://" + prefix + ".zohocloud.ca"
	}
	return "https://" + prefix + ".zoho." + region
}

// Credentials are the OAuth client and refresh token for one mailbox.
type Credentials struct {
	ClientID     string
	ClientSecret string
	RefreshToken string
}

// Account describes one connected mailbox.
type Account struct {
	Provider          string // "gmail" | "zoho"
	Email             string // mailbox address (lowercase)
	FromName          string // display name used in the Gmail From header
	ReplyTo           string // optional, Gmail only
	Region            string // Zoho data centre; ignored for Gmail
	Creds             Credentials
	ZohoAccountID     string // filled by Verify
	ZohoInboxFolderID string // filled by Verify
}

// Message is an outbound message. Text is required; HTML is an optional
// alternative part.
type Message struct {
	To      string
	ToName  string
	Subject string
	Text    string
	HTML    string
}

// SendResult identifies an accepted message at the provider.
type SendResult struct {
	ProviderMessageID string
	ThreadID          string
}

// VerifyResult describes what a credential check discovered.
type VerifyResult struct {
	MailboxEmail      string
	ZohoAccountID     string
	ZohoInboxFolderID string
	CanReadInbox      bool
	Warning           string
}

// InboxItem is one message summary in an inbox listing.
type InboxItem struct {
	Ref       string // opaque: gmail message id, or zoho "folderId:messageId"
	ThreadID  string
	FromName  string
	FromEmail string // lowercase
	To        string
	Subject   string
	Snippet   string // plain text
	Date      time.Time
	Unread    bool
}

// InboxMessage is a full received message.
type InboxMessage struct {
	InboxItem
	TextBody        string
	HTMLBody        string
	MessageIDHeader string
	References      string
	ReplyTo         string
}

// Endpoints are the provider base URLs. Tests override them; production uses
// the Google and Zoho public endpoints.
type Endpoints struct {
	GoogleTokenURL string
	GmailAPIBase   string
	ZohoAccounts   func(region string) string
	ZohoMail       func(region string) string
}

func defaultEndpoints() Endpoints {
	return Endpoints{
		GoogleTokenURL: "https://oauth2.googleapis.com/token",
		GmailAPIBase:   "https://gmail.googleapis.com/gmail/v1",
		ZohoAccounts:   func(region string) string { return zohoHost("accounts", region) },
		ZohoMail:       func(region string) string { return zohoHost("mail", region) },
	}
}

// Client performs provider calls and caches OAuth access tokens in memory.
type Client struct {
	http *http.Client
	ep   Endpoints
	now  func() time.Time

	mu         sync.Mutex
	tokens     map[string]cachedToken
	tokenLocks map[string]*sync.Mutex
}

type cachedToken struct {
	token   string
	expires time.Time
}

// New returns a client that talks to the production provider endpoints.
func New(httpClient *http.Client) *Client {
	return NewWithEndpoints(httpClient, defaultEndpoints())
}

// NewWithEndpoints returns a client using the given endpoints; empty fields
// fall back to production endpoints.
func NewWithEndpoints(httpClient *http.Client, ep Endpoints) *Client {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultHTTPTimeout}
	}
	defaults := defaultEndpoints()
	if strings.TrimSpace(ep.GoogleTokenURL) == "" {
		ep.GoogleTokenURL = defaults.GoogleTokenURL
	}
	if strings.TrimSpace(ep.GmailAPIBase) == "" {
		ep.GmailAPIBase = defaults.GmailAPIBase
	}
	if ep.ZohoAccounts == nil {
		ep.ZohoAccounts = defaults.ZohoAccounts
	}
	if ep.ZohoMail == nil {
		ep.ZohoMail = defaults.ZohoMail
	}
	ep.GmailAPIBase = strings.TrimRight(ep.GmailAPIBase, "/")
	return &Client{
		http:       httpClient,
		ep:         ep,
		now:        time.Now,
		tokens:     map[string]cachedToken{},
		tokenLocks: map[string]*sync.Mutex{},
	}
}

// ErrorKind tells callers how to react to a provider failure.
type ErrorKind int

const (
	// KindUnknownOutcome: the send request may have reached the provider.
	// Never retry automatically.
	KindUnknownOutcome ErrorKind = iota
	// KindAuth: credentials were rejected. Pause and ask a human.
	KindAuth
	// KindRateLimited: the provider asked us to slow down. Retry later.
	KindRateLimited
	// KindTransient: failed before anything was sent. Safe to retry.
	KindTransient
	// KindPermanent: the request itself is invalid (recipient, content, ref).
	KindPermanent
)

func (k ErrorKind) String() string {
	switch k {
	case KindUnknownOutcome:
		return "unknown_outcome"
	case KindAuth:
		return "auth"
	case KindRateLimited:
		return "rate_limited"
	case KindTransient:
		return "transient"
	case KindPermanent:
		return "permanent"
	default:
		return "unknown"
	}
}

// Error is a classified provider failure. Message never contains secrets.
type Error struct {
	Kind    ErrorKind
	Op      string
	Status  int
	Message string

	reason string // provider reason code, used internally (e.g. insufficient scope)
}

func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	if e.Op == "" {
		return e.Message
	}
	return e.Op + ": " + e.Message
}

// KindOf returns the classification of err. Unclassified errors are treated
// as an unknown outcome so callers never retry them automatically.
func KindOf(err error) ErrorKind {
	var mailErr *Error
	if errors.As(err, &mailErr) && mailErr != nil {
		return mailErr.Kind
	}
	return KindUnknownOutcome
}

func newError(kind ErrorKind, op string, status int, message string) *Error {
	return &Error{Kind: kind, Op: op, Status: status, Message: truncate(message, maxProviderText)}
}

func truncate(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}
