package mailer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const tokenOp = "token refresh"

func tokenKey(a Account) string {
	sum := sha256.Sum256([]byte(a.Creds.RefreshToken))
	return strings.Join([]string{
		strings.ToLower(strings.TrimSpace(a.Provider)),
		strings.ToLower(strings.TrimSpace(a.Email)),
		normalizeRegion(a.Region),
		strings.TrimSpace(a.Creds.ClientID),
		hex.EncodeToString(sum[:]),
	}, "\x00")
}

func (c *Client) keyLock(key string) *sync.Mutex {
	c.mu.Lock()
	defer c.mu.Unlock()
	lock, ok := c.tokenLocks[key]
	if !ok {
		lock = &sync.Mutex{}
		c.tokenLocks[key] = lock
	}
	return lock
}

func (c *Client) cachedToken(key string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	token, ok := c.tokens[key]
	if !ok || token.token == "" || !c.now().Before(token.expires) {
		return "", false
	}
	return token.token, true
}

func (c *Client) invalidateToken(a Account) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.tokens, tokenKey(a))
}

// accessToken returns a cached or freshly refreshed OAuth access token.
func (c *Client) accessToken(ctx context.Context, a Account) (string, error) {
	if strings.TrimSpace(a.Creds.ClientID) == "" ||
		strings.TrimSpace(a.Creds.ClientSecret) == "" ||
		strings.TrimSpace(a.Creds.RefreshToken) == "" {
		return "", newError(KindAuth, tokenOp, 0, "client ID, client secret, and refresh token are all required")
	}
	key := tokenKey(a)
	if token, ok := c.cachedToken(key); ok {
		return token, nil
	}
	lock := c.keyLock(key)
	lock.Lock()
	defer lock.Unlock()
	if token, ok := c.cachedToken(key); ok {
		return token, nil
	}

	var tokenURL string
	switch a.Provider {
	case ProviderGmail:
		tokenURL = c.ep.GoogleTokenURL
	case ProviderZoho:
		tokenURL = strings.TrimRight(c.ep.ZohoAccounts(normalizeRegion(a.Region)), "/") + "/oauth/v2/token"
	default:
		return "", newError(KindPermanent, tokenOp, 0, "unsupported provider")
	}

	token, expiresIn, err := c.refresh(ctx, tokenURL, a.Creds)
	if err != nil {
		return "", err
	}
	if expiresIn <= 0 {
		expiresIn = time.Hour
	}
	lifetime := expiresIn - time.Minute
	if lifetime <= 0 {
		lifetime = expiresIn / 2
	}
	c.mu.Lock()
	c.tokens[key] = cachedToken{token: token, expires: c.now().Add(lifetime)}
	c.mu.Unlock()
	return token, nil
}

func (c *Client) refresh(ctx context.Context, tokenURL string, creds Credentials) (string, time.Duration, error) {
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("client_id", strings.TrimSpace(creds.ClientID))
	form.Set("client_secret", strings.TrimSpace(creds.ClientSecret))
	form.Set("refresh_token", strings.TrimSpace(creds.RefreshToken))

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", 0, newError(KindTransient, tokenOp, 0, "could not build the token request")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return "", 0, newError(KindTransient, tokenOp, 0, "token endpoint unreachable: "+networkReason(err))
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return "", 0, newError(KindTransient, tokenOp, resp.StatusCode, "could not read the token response")
	}

	var parsed struct {
		AccessToken      string          `json:"access_token"`
		ExpiresIn        json.RawMessage `json:"expires_in"`
		Error            string          `json:"error"`
		ErrorDescription string          `json:"error_description"`
	}
	_ = json.Unmarshal(body, &parsed)

	if resp.StatusCode == http.StatusTooManyRequests || looksRateLimited(parsed.Error+" "+parsed.ErrorDescription) {
		return "", 0, newError(KindRateLimited, tokenOp, resp.StatusCode, tokenErrorText(parsed.Error, parsed.ErrorDescription, resp.Status))
	}
	if resp.StatusCode >= 500 {
		return "", 0, newError(KindTransient, tokenOp, resp.StatusCode, "token endpoint returned "+resp.Status)
	}
	if parsed.Error != "" || resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return "", 0, newError(KindAuth, tokenOp, resp.StatusCode, "credentials rejected: "+tokenErrorText(parsed.Error, parsed.ErrorDescription, resp.Status))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", 0, newError(KindTransient, tokenOp, resp.StatusCode, "token endpoint returned "+resp.Status)
	}
	if strings.TrimSpace(parsed.AccessToken) == "" {
		return "", 0, newError(KindTransient, tokenOp, resp.StatusCode, "token response did not include an access token")
	}
	return strings.TrimSpace(parsed.AccessToken), parseSeconds(parsed.ExpiresIn), nil
}

func tokenErrorText(code, description, status string) string {
	code = strings.TrimSpace(code)
	description = strings.TrimSpace(description)
	switch {
	case code != "" && description != "":
		return code + " (" + description + ")"
	case code != "":
		return code
	case description != "":
		return description
	default:
		return status
	}
}

func looksRateLimited(text string) bool {
	text = strings.ToLower(text)
	return strings.Contains(text, "too many requests") ||
		strings.Contains(text, "rate limit") ||
		strings.Contains(text, "ratelimit") ||
		strings.Contains(text, "throttl")
}

func parseSeconds(raw json.RawMessage) time.Duration {
	text := strings.Trim(strings.TrimSpace(string(raw)), `"`)
	if text == "" || text == "null" {
		return 0
	}
	seconds, err := strconv.ParseFloat(text, 64)
	if err != nil || seconds <= 0 {
		return 0
	}
	return time.Duration(seconds * float64(time.Second))
}

// networkReason returns a short, secret-free description of a transport error.
func networkReason(err error) string {
	if err == nil {
		return ""
	}
	if ue, ok := err.(*url.Error); ok {
		if ue.Timeout() {
			return "timed out"
		}
		err = ue.Err
	}
	return truncate(err.Error(), 120)
}
