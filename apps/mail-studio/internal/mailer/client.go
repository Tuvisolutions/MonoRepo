package mailer

import (
	"context"
	"strings"
)

func checkAccount(a Account, op string) (Account, error) {
	a.Provider = strings.ToLower(strings.TrimSpace(a.Provider))
	a.Email = strings.ToLower(strings.TrimSpace(a.Email))
	if a.Provider != ProviderGmail && a.Provider != ProviderZoho {
		return a, newError(KindPermanent, op, 0, "unsupported provider")
	}
	if _, err := bareAddress(a.Email); err != nil {
		return a, newError(KindPermanent, op, 0, "mailbox email is invalid")
	}
	if a.Provider == ProviderZoho {
		a.Region = normalizeRegion(a.Region)
	}
	return a, nil
}

func clampLimit(limit int) int {
	if limit < 1 {
		return 1
	}
	if limit > maxInboxLimit {
		return maxInboxLimit
	}
	return limit
}

// Verify refreshes the OAuth token, confirms the mailbox identity, and checks
// whether the inbox can be read. For Zoho it also discovers the account and
// inbox folder IDs that later calls need.
func (c *Client) Verify(ctx context.Context, a Account) (VerifyResult, error) {
	a, err := checkAccount(a, "verify")
	if err != nil {
		return VerifyResult{}, err
	}
	if a.Provider == ProviderGmail {
		return c.gmailVerify(ctx, a)
	}
	return c.zohoVerify(ctx, a)
}

// Send delivers one message from the account.
func (c *Client) Send(ctx context.Context, a Account, m Message) (SendResult, error) {
	a, err := checkAccount(a, "send")
	if err != nil {
		return SendResult{}, err
	}
	if strings.TrimSpace(m.Text) == "" && strings.TrimSpace(m.HTML) == "" {
		return SendResult{}, newError(KindPermanent, "send", 0, "message body is required")
	}
	if a.Provider == ProviderGmail {
		return c.gmailSend(ctx, a, m)
	}
	return c.zohoSend(ctx, a, m)
}

// ListInbox returns the newest inbox messages, newest first.
func (c *Client) ListInbox(ctx context.Context, a Account, limit int) ([]InboxItem, error) {
	a, err := checkAccount(a, "inbox")
	if err != nil {
		return nil, err
	}
	limit = clampLimit(limit)
	if a.Provider == ProviderGmail {
		return c.gmailListInbox(ctx, a, limit)
	}
	return c.zohoListInbox(ctx, a, limit)
}

// GetMessage returns one received message with its bodies.
func (c *Client) GetMessage(ctx context.Context, a Account, ref string) (*InboxMessage, error) {
	a, err := checkAccount(a, "message")
	if err != nil {
		return nil, err
	}
	if a.Provider == ProviderGmail {
		return c.gmailGetMessage(ctx, a, ref)
	}
	return c.zohoGetMessage(ctx, a, ref)
}

// Reply sends a plain-text reply to a received message in its thread.
func (c *Client) Reply(ctx context.Context, a Account, ref string, text string) (SendResult, error) {
	a, err := checkAccount(a, "reply")
	if err != nil {
		return SendResult{}, err
	}
	if a.Provider == ProviderGmail {
		return c.gmailReply(ctx, a, ref, text)
	}
	return c.zohoReply(ctx, a, ref, text)
}
