// Package campaign runs the durable, paced send loop for approved campaigns.
package campaign

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/rajchodisetti/restaurant-platform/apps/mail-studio/internal/mailer"
	"github.com/rajchodisetti/restaurant-platform/apps/mail-studio/internal/merge"
	"github.com/rajchodisetti/restaurant-platform/apps/mail-studio/internal/store"
	"github.com/rajchodisetti/restaurant-platform/apps/mail-studio/internal/vault"
)

const maxAttempts = 4

// Sender is the subset of the mail client the worker needs.
type Sender interface {
	Send(ctx context.Context, a mailer.Account, m mailer.Message) (mailer.SendResult, error)
}

type Worker struct {
	Store    *store.Store
	Vault    *vault.Vault
	Mail     Sender
	Interval time.Duration
	Log      *slog.Logger
}

// Run processes due recipients until ctx is cancelled.
func (w *Worker) Run(ctx context.Context) {
	if w.Interval <= 0 {
		w.Interval = 3 * time.Second
	}
	if n, err := w.Store.RecoverStale(ctx, 0); err != nil {
		w.Log.Error("recover stale recipients", "error", err)
	} else if n > 0 {
		w.Log.Warn("marked in-flight recipients as unknown outcome after restart", "count", n)
	}
	ticker := time.NewTicker(w.Interval)
	defer ticker.Stop()
	housekeeping := time.NewTicker(time.Hour)
	defer housekeeping.Stop()
	for {
		// Drain everything that is due before sleeping again.
		for i := 0; i < 20; i++ {
			worked, err := w.Step(ctx)
			if err != nil && ctx.Err() == nil {
				w.Log.Error("campaign worker step", "error", err)
			}
			if !worked || ctx.Err() != nil {
				break
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-housekeeping.C:
			if err := w.Store.Housekeeping(ctx); err != nil {
				w.Log.Error("housekeeping", "error", err)
			}
		case <-ticker.C:
		}
	}
}

// Step claims and sends at most one recipient. It reports whether a message
// was attempted.
func (w *Worker) Step(ctx context.Context) (bool, error) {
	job, err := w.Store.ClaimNext(ctx)
	if err != nil || job == nil {
		return false, err
	}
	w.deliver(ctx, job)
	return true, nil
}

func (w *Worker) deliver(ctx context.Context, job *store.Job) {
	log := w.Log.With("campaign", job.CampaignID, "recipient", job.RecipientID, "account", job.Account.ID)
	// Use a detached context for bookkeeping so shutdown never strands a row.
	bookkeeping, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()

	account, err := AccountFor(w.Vault, job.Account)
	if err != nil {
		_ = w.Store.Requeue(bookkeeping, job.RecipientID, time.Now().Add(time.Minute), err.Error())
		_ = w.Store.PauseCampaign(bookkeeping, job.CampaignID, "Paused: "+err.Error())
		return
	}
	defs, err := w.placeholderDefs(bookkeeping)
	if err != nil {
		_ = w.Store.Requeue(bookkeeping, job.RecipientID, time.Now().Add(time.Minute), "load placeholders: "+err.Error())
		return
	}
	msg := Compose(job.Subject, job.Body, job.Format, job.Email, job.Fields, defs)

	sendCtx, cancelSend := context.WithTimeout(ctx, 60*time.Second)
	result, err := w.Mail.Send(sendCtx, account, msg)
	cancelSend()
	if err == nil {
		if err := w.Store.MarkSent(bookkeeping, job.RecipientID, result.ProviderMessageID); err != nil {
			log.Error("record sent", "error", err)
		}
		return
	}

	reason := err.Error()
	switch mailer.KindOf(err) {
	case mailer.KindAuth:
		// Take the mailbox out of rotation; ClaimNext pauses the campaign if
		// no other working account is attached.
		log.Warn("account credentials rejected; removing from rotation", "error", reason)
		_ = w.Store.Requeue(bookkeeping, job.RecipientID, time.Now(), reason)
		_ = w.Store.MarkAccountError(bookkeeping, job.Account.ID,
			fmt.Sprintf("%s rejected these credentials: %s", providerName(job.Account.Provider), reason))
	case mailer.KindRateLimited, mailer.KindTransient:
		if job.Attempts >= maxAttempts {
			_ = w.Store.MarkFailed(bookkeeping, job.RecipientID, reason)
			return
		}
		backoff := time.Duration(job.Attempts*job.Attempts) * 2 * time.Minute
		_ = w.Store.Requeue(bookkeeping, job.RecipientID, time.Now().Add(backoff), reason)
	case mailer.KindPermanent:
		_ = w.Store.MarkFailed(bookkeeping, job.RecipientID, reason)
	default: // KindUnknownOutcome: never resend automatically.
		_ = w.Store.MarkFailed(bookkeeping, job.RecipientID,
			"Outcome unknown, so it was not retried automatically. Check the Sent folder before retrying. Detail: "+reason)
	}
}

func (w *Worker) placeholderDefs(ctx context.Context) (map[string]merge.Placeholder, error) {
	items, err := w.Store.ListPlaceholders(ctx)
	if err != nil {
		return nil, err
	}
	return Defs(items), nil
}

// Defs converts stored placeholders to merge definitions.
func Defs(items []store.Placeholder) map[string]merge.Placeholder {
	defs := make(map[string]merge.Placeholder, len(items))
	for _, p := range items {
		defs[p.Key] = merge.Placeholder{Key: p.Key, Label: p.Label, Fallback: p.Fallback}
	}
	return defs
}

// Values returns the merge values for a recipient, including the built-in email.
func Values(email string, fields map[string]string) map[string]string {
	values := make(map[string]string, len(fields)+1)
	for k, v := range fields {
		values[k] = v
	}
	values[merge.EmailKey] = email
	return values
}

// Compose renders a campaign's frozen copy for one recipient.
func Compose(subject, body, format, email string, fields map[string]string, defs map[string]merge.Placeholder) mailer.Message {
	values := Values(email, fields)
	renderedSubject, _ := merge.Render(subject, values, defs, merge.Options{SingleLine: true})
	msg := mailer.Message{To: email, Subject: renderedSubject}
	if format == "html" {
		msg.HTML, _ = merge.Render(body, values, defs, merge.Options{EscapeHTML: true})
		msg.Text = merge.HTMLToText(msg.HTML)
	} else {
		msg.Text, _ = merge.Render(body, values, defs, merge.Options{})
	}
	return msg
}

// Missing lists placeholder keys that resolve empty for a recipient.
func Missing(subject, body string, email string, fields map[string]string, defs map[string]merge.Placeholder) []string {
	values := Values(email, fields)
	_, a := merge.Render(subject, values, defs, merge.Options{})
	_, b := merge.Render(body, values, defs, merge.Options{})
	seen := map[string]bool{}
	var out []string
	for _, k := range append(a, b...) {
		if !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	return out
}

// Credentials is the encrypted payload stored for every account.
type Credentials struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	RefreshToken string `json:"refresh_token"`
}

// SealCredentials encrypts OAuth material bound to the account row identity.
func SealCredentials(v *vault.Vault, accountID string, c Credentials) ([]byte, error) {
	return v.Seal("account:"+accountID, c)
}

// AccountFor decrypts a stored account into a mailer account.
func AccountFor(v *vault.Vault, a store.Account) (mailer.Account, error) {
	var creds Credentials
	if err := v.Open("account:"+a.ID, a.Ciphertext, &creds); err != nil {
		return mailer.Account{}, errors.New("credentials for " + a.Email + " could not be decrypted")
	}
	return mailer.Account{
		Provider:          a.Provider,
		Email:             a.Email,
		FromName:          a.FromName,
		ReplyTo:           a.ReplyTo,
		Region:            a.Region,
		Creds:             mailer.Credentials{ClientID: creds.ClientID, ClientSecret: creds.ClientSecret, RefreshToken: creds.RefreshToken},
		ZohoAccountID:     a.ZohoAccountID,
		ZohoInboxFolderID: a.ZohoInboxFolderID,
	}, nil
}

func providerName(p string) string {
	if p == mailer.ProviderZoho {
		return "Zoho"
	}
	return "Gmail"
}
