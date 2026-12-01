package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

type Campaign struct {
	ID            string
	Name          string
	TemplateID    string
	TemplateName  string
	ListID        string
	ListName      string
	AllLists      bool
	Subject       string
	Body          string
	Format        string
	SkipMissing   bool
	DelaySeconds  int
	Status        string
	StatusMessage string
	NextSendAt    *time.Time
	ApprovedAt    *time.Time
	ApprovedBy    string
	CompletedAt   *time.Time
	CreatedAt     time.Time
	UpdatedAt     time.Time
	AccountIDs    []string
	Counts        RecipientCounts
}

type RecipientCounts struct {
	Pending int
	Sending int
	Sent    int
	Failed  int
	Skipped int
}

func (c RecipientCounts) Total() int { return c.Pending + c.Sending + c.Sent + c.Failed + c.Skipped }

// Done is the share of recipients that reached a final state, 0-100.
func (c RecipientCounts) Done() int {
	total := c.Total()
	if total == 0 {
		return 0
	}
	return (c.Sent + c.Failed + c.Skipped) * 100 / total
}

const campaignColumns = `c.id::text, c.name, COALESCE(c.template_id::text, ''), COALESCE(t.name, ''),
	COALESCE(c.list_id::text, ''), COALESCE(l.name, ''), c.all_lists, c.subject, c.body, c.format,
	c.skip_missing, c.delay_seconds, c.status, c.status_message, c.next_send_at, c.approved_at,
	COALESCE(u.email, ''), c.completed_at, c.created_at, c.updated_at,
	COALESCE((SELECT array_agg(ca.account_id::text ORDER BY ca.account_id) FROM campaign_accounts ca WHERE ca.campaign_id = c.id), '{}'),
	(SELECT count(*) FILTER (WHERE r.status = 'pending') FROM campaign_recipients r WHERE r.campaign_id = c.id),
	(SELECT count(*) FILTER (WHERE r.status = 'sending') FROM campaign_recipients r WHERE r.campaign_id = c.id),
	(SELECT count(*) FILTER (WHERE r.status = 'sent') FROM campaign_recipients r WHERE r.campaign_id = c.id),
	(SELECT count(*) FILTER (WHERE r.status = 'failed') FROM campaign_recipients r WHERE r.campaign_id = c.id),
	(SELECT count(*) FILTER (WHERE r.status = 'skipped') FROM campaign_recipients r WHERE r.campaign_id = c.id)`

const campaignFrom = ` FROM campaigns c
	LEFT JOIN templates t ON t.id = c.template_id
	LEFT JOIN lists l ON l.id = c.list_id
	LEFT JOIN users u ON u.id = c.approved_by`

func scanCampaign(row rowScanner) (Campaign, error) {
	var c Campaign
	err := row.Scan(&c.ID, &c.Name, &c.TemplateID, &c.TemplateName, &c.ListID, &c.ListName, &c.AllLists,
		&c.Subject, &c.Body, &c.Format, &c.SkipMissing, &c.DelaySeconds, &c.Status, &c.StatusMessage,
		&c.NextSendAt, &c.ApprovedAt, &c.ApprovedBy, &c.CompletedAt, &c.CreatedAt, &c.UpdatedAt, &c.AccountIDs,
		&c.Counts.Pending, &c.Counts.Sending, &c.Counts.Sent, &c.Counts.Failed, &c.Counts.Skipped)
	return c, err
}

func (s *Store) ListCampaigns(ctx context.Context, limit int) ([]Campaign, error) {
	if limit <= 0 {
		limit = 200
	}
	rows, err := s.pool.Query(ctx, `SELECT `+campaignColumns+campaignFrom+` ORDER BY c.created_at DESC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Campaign
	for rows.Next() {
		c, err := scanCampaign(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) GetCampaign(ctx context.Context, id string) (Campaign, error) {
	c, err := scanCampaign(s.pool.QueryRow(ctx, `SELECT `+campaignColumns+campaignFrom+` WHERE c.id = $1::uuid`, id))
	return c, notFound(err)
}

// SaveDraft creates or updates a draft campaign and its sending accounts.
func (s *Store) SaveDraft(ctx context.Context, c Campaign, userID string) (string, error) {
	id := c.ID
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		if id == "" {
			err := tx.QueryRow(ctx, `
				INSERT INTO campaigns (name, template_id, list_id, all_lists, skip_missing, delay_seconds, created_by)
				VALUES ($1, NULLIF($2, '')::uuid, NULLIF($3, '')::uuid, $4, $5, $6, NULLIF($7, '')::uuid)
				RETURNING id::text`,
				c.Name, c.TemplateID, c.ListID, c.AllLists, c.SkipMissing, c.DelaySeconds, userID).Scan(&id)
			if err != nil {
				return notFound(err)
			}
		} else {
			tag, err := tx.Exec(ctx, `
				UPDATE campaigns SET name = $2, template_id = NULLIF($3, '')::uuid, list_id = NULLIF($4, '')::uuid,
				  all_lists = $5, skip_missing = $6, delay_seconds = $7, updated_at = now()
				WHERE id = $1::uuid AND status = 'draft'`,
				id, c.Name, c.TemplateID, c.ListID, c.AllLists, c.SkipMissing, c.DelaySeconds)
			if err != nil {
				return notFound(err)
			}
			if tag.RowsAffected() == 0 {
				return ErrConflict
			}
			if _, err := tx.Exec(ctx, `DELETE FROM campaign_accounts WHERE campaign_id = $1::uuid`, id); err != nil {
				return err
			}
		}
		if len(c.AccountIDs) > 0 {
			if _, err := tx.Exec(ctx, `
				INSERT INTO campaign_accounts (campaign_id, account_id)
				SELECT $1::uuid, a.id FROM accounts a WHERE a.id = ANY($2::uuid[])`, id, c.AccountIDs); err != nil {
				return notFound(err)
			}
		}
		return nil
	})
	return id, err
}

func (s *Store) DeleteCampaign(ctx context.Context, id string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM campaigns WHERE id = $1::uuid AND status IN ('draft', 'completed', 'cancelled')`, id)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrConflict
	}
	return notFound(err)
}

// AudienceClients returns the clients a draft would target, excluding opted-out
// addresses, ordered by email. Duplicate emails across lists keep the oldest.
func (s *Store) AudienceClients(ctx context.Context, listID string, allLists bool) ([]Client, int, error) {
	var optedOut int
	if err := s.pool.QueryRow(ctx, `
		SELECT count(DISTINCT c.email) FROM clients c JOIN opt_outs o ON o.email = c.email
		WHERE $2 OR c.list_id = NULLIF($1, '')::uuid`, listID, allLists).Scan(&optedOut); err != nil {
		return nil, 0, notFound(err)
	}
	rows, err := s.pool.Query(ctx, `
		SELECT `+clientColumns+` FROM (
		  SELECT DISTINCT ON (email) * FROM clients
		  WHERE ($2 OR list_id = NULLIF($1, '')::uuid)
		    AND NOT EXISTS (SELECT 1 FROM opt_outs o WHERE o.email = clients.email)
		  ORDER BY email, created_at
		) c JOIN lists l ON l.id = c.list_id ORDER BY c.email`, listID, allLists)
	if err != nil {
		return nil, 0, notFound(err)
	}
	defer rows.Close()
	var out []Client
	for rows.Next() {
		c, err := scanClient(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, c)
	}
	return out, optedOut, rows.Err()
}

type RecipientInput struct {
	ClientID string
	Email    string
	Fields   map[string]string
	Skip     string // non-empty -> recorded as skipped with this reason
}

// Approve freezes the copy, materialises recipients and starts sending. It
// only succeeds while the campaign is still a draft.
func (s *Store) Approve(ctx context.Context, id, userID, subject, body, format string, recipients []RecipientInput) error {
	return s.inTx(ctx, func(tx pgx.Tx) error {
		var status string
		if err := tx.QueryRow(ctx, `SELECT status FROM campaigns WHERE id = $1::uuid FOR UPDATE`, id).Scan(&status); err != nil {
			return notFound(err)
		}
		if status != "draft" {
			return ErrConflict
		}
		var accounts int
		if err := tx.QueryRow(ctx, `
			SELECT count(*) FROM campaign_accounts ca JOIN accounts a ON a.id = ca.account_id
			WHERE ca.campaign_id = $1::uuid AND a.enabled AND a.status <> 'error'`, id).Scan(&accounts); err != nil {
			return err
		}
		if accounts == 0 {
			return errors.New("attach at least one enabled sending account whose credentials work")
		}
		batch := &pgx.Batch{}
		for i, r := range recipients {
			raw, err := json.Marshal(nonNil(r.Fields))
			if err != nil {
				return err
			}
			status, reason := "pending", ""
			if r.Skip != "" {
				status, reason = "skipped", r.Skip
			}
			batch.Queue(`
				INSERT INTO campaign_recipients (campaign_id, client_id, email, fields, position, status, last_error)
				VALUES ($1::uuid, NULLIF($2, '')::uuid, $3, $4, $5, $6, $7)
				ON CONFLICT (campaign_id, email) DO NOTHING`,
				id, r.ClientID, r.Email, raw, i, status, reason)
		}
		if err := tx.SendBatch(ctx, batch).Close(); err != nil {
			return fmt.Errorf("queue recipients: %w", err)
		}
		_, err := tx.Exec(ctx, `
			UPDATE campaigns SET subject = $2, body = $3, format = $4, status = 'sending', status_message = '',
			  approved_by = NULLIF($5, '')::uuid, approved_at = now(), next_send_at = now(), updated_at = now()
			WHERE id = $1::uuid`, id, subject, body, format, userID)
		return err
	})
}

// Transition moves a campaign between states when its current state is one of from.
func (s *Store) Transition(ctx context.Context, id string, from []string, to, message string) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE campaigns SET status = $3, status_message = $4, updated_at = now(),
		  next_send_at = CASE WHEN $3 = 'sending' THEN now() ELSE next_send_at END,
		  completed_at = CASE WHEN $3 IN ('completed', 'cancelled') THEN now() ELSE completed_at END
		WHERE id = $1::uuid AND status = ANY($2)`, id, from, to, message)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrConflict
	}
	return notFound(err)
}

// RetryFailed requeues failed recipients and resumes the campaign.
func (s *Store) RetryFailed(ctx context.Context, id string) (int64, error) {
	var n int64
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var status string
		if err := tx.QueryRow(ctx, `SELECT status FROM campaigns WHERE id = $1::uuid FOR UPDATE`, id).Scan(&status); err != nil {
			return notFound(err)
		}
		if status == "draft" || status == "cancelled" {
			return ErrConflict
		}
		tag, err := tx.Exec(ctx, `
			UPDATE campaign_recipients SET status = 'pending', next_attempt_at = NULL, last_error = '', updated_at = now()
			WHERE campaign_id = $1::uuid AND status = 'failed'`, id)
		if err != nil {
			return err
		}
		n = tag.RowsAffected()
		if n > 0 && status == "completed" {
			_, err = tx.Exec(ctx, `
				UPDATE campaigns SET status = 'sending', status_message = '', completed_at = NULL, next_send_at = now(),
				  updated_at = now() WHERE id = $1::uuid`, id)
		}
		return err
	})
	return n, err
}

type Recipient struct {
	ID                string
	ClientID          string
	Email             string
	Fields            map[string]string
	Status            string
	Attempts          int
	LastError         string
	SenderEmail       string
	ProviderMessageID string
	SentAt            *time.Time
	UpdatedAt         time.Time
}

func (s *Store) Recipients(ctx context.Context, campaignID, status string, limit, offset int) ([]Recipient, int, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	var total int
	if err := s.pool.QueryRow(ctx, `
		SELECT count(*) FROM campaign_recipients WHERE campaign_id = $1::uuid AND ($2 = '' OR status = $2)`,
		campaignID, status).Scan(&total); err != nil {
		return nil, 0, notFound(err)
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id::text, COALESCE(client_id::text, ''), email, fields, status, attempts, last_error, sender_email,
		       provider_message_id, sent_at, updated_at
		FROM campaign_recipients WHERE campaign_id = $1::uuid AND ($2 = '' OR status = $2)
		ORDER BY position LIMIT $3 OFFSET $4`, campaignID, status, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []Recipient
	for rows.Next() {
		var r Recipient
		var raw []byte
		if err := rows.Scan(&r.ID, &r.ClientID, &r.Email, &raw, &r.Status, &r.Attempts, &r.LastError, &r.SenderEmail,
			&r.ProviderMessageID, &r.SentAt, &r.UpdatedAt); err != nil {
			return nil, 0, err
		}
		_ = json.Unmarshal(raw, &r.Fields)
		out = append(out, r)
	}
	return out, total, rows.Err()
}

// ---------------------------------------------------------------------- worker

// Job is one claimed recipient ready to send through Account.
type Job struct {
	CampaignID  string
	Subject     string
	Body        string
	Format      string
	RecipientID string
	Email       string
	Fields      map[string]string
	Attempts    int
	Account     Account
}

// ClaimNext picks the next due recipient across sending campaigns. It
// returns (nil, nil) when nothing is due. It also completes campaigns with no
// remaining work and pauses campaigns that have no usable account.
func (s *Store) ClaimNext(ctx context.Context) (*Job, error) {
	var job *Job
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var campaignID, subject, body, format string
		var delay int
		err := tx.QueryRow(ctx, `
			SELECT id::text, subject, body, format, delay_seconds FROM campaigns
			WHERE status = 'sending' AND (next_send_at IS NULL OR next_send_at <= now())
			ORDER BY next_send_at NULLS FIRST, approved_at
			LIMIT 1 FOR UPDATE SKIP LOCKED`).Scan(&campaignID, &subject, &body, &format, &delay)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}

		var recipientID, email string
		var rawFields []byte
		var attempts int
		err = tx.QueryRow(ctx, `
			SELECT id::text, email, fields, attempts FROM campaign_recipients
			WHERE campaign_id = $1::uuid AND status = 'pending' AND (next_attempt_at IS NULL OR next_attempt_at <= now())
			ORDER BY position LIMIT 1 FOR UPDATE SKIP LOCKED`, campaignID).Scan(&recipientID, &email, &rawFields, &attempts)
		if errors.Is(err, pgx.ErrNoRows) {
			var waiting time.Time
			var remaining int
			if err := tx.QueryRow(ctx, `
				SELECT count(*), COALESCE(min(next_attempt_at), now() + interval '1 minute')
				FROM campaign_recipients WHERE campaign_id = $1::uuid AND status IN ('pending', 'sending')`,
				campaignID).Scan(&remaining, &waiting); err != nil {
				return err
			}
			if remaining == 0 {
				_, err := tx.Exec(ctx, `
					UPDATE campaigns SET status = 'completed', status_message = '', completed_at = now(), updated_at = now()
					WHERE id = $1::uuid`, campaignID)
				return err
			}
			_, err := tx.Exec(ctx, `UPDATE campaigns SET next_send_at = $2 WHERE id = $1::uuid`, campaignID, waiting)
			return err
		}
		if err != nil {
			return err
		}

		// Least-used enabled account with quota left today.
		account, err := scanAccount(tx.QueryRow(ctx, `
			SELECT `+accountColumns+` FROM accounts a
			JOIN campaign_accounts ca ON ca.account_id = a.id AND ca.campaign_id = $1::uuid
			WHERE a.enabled AND a.status <> 'error'
			ORDER BY (SELECT count(*) FROM campaign_recipients r
			          WHERE r.account_id = a.id AND r.status = 'sent' AND r.sent_at >= date_trunc('day', now())) ASC,
			         a.created_at
			LIMIT 1`, campaignID))
		if errors.Is(err, pgx.ErrNoRows) {
			_, err := tx.Exec(ctx, `
				UPDATE campaigns SET status = 'paused', updated_at = now(),
				  status_message = 'Paused: no working sending account is attached (all are disabled or their credentials were rejected). Reconnect an account, then resume.'
				WHERE id = $1::uuid`, campaignID)
			return err
		}
		if err != nil {
			return err
		}
		if account.SentToday >= account.DailyLimit {
			_, err := tx.Exec(ctx, `
				UPDATE campaigns SET next_send_at = date_trunc('day', now()) + interval '1 day',
				  status_message = 'Daily sending limits reached; sending resumes after midnight UTC.', updated_at = now()
				WHERE id = $1::uuid`, campaignID)
			return err
		}

		if _, err := tx.Exec(ctx, `
			UPDATE campaign_recipients SET status = 'sending', attempts = attempts + 1, claimed_at = now(),
			  account_id = $2::uuid, sender_email = $3, updated_at = now()
			WHERE id = $1::uuid`, recipientID, account.ID, account.Email); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE campaigns SET next_send_at = now() + make_interval(secs => $2), status_message = '', updated_at = now()
			WHERE id = $1::uuid`, campaignID, delay); err != nil {
			return err
		}
		fields := map[string]string{}
		_ = json.Unmarshal(rawFields, &fields)
		job = &Job{
			CampaignID: campaignID, Subject: subject, Body: body, Format: format,
			RecipientID: recipientID, Email: email, Fields: fields, Attempts: attempts + 1, Account: account,
		}
		return nil
	})
	return job, err
}

func (s *Store) MarkSent(ctx context.Context, recipientID, providerMessageID string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE campaign_recipients SET status = 'sent', provider_message_id = $2, sent_at = now(), last_error = '',
		  next_attempt_at = NULL, updated_at = now()
		WHERE id = $1::uuid AND status = 'sending'`, recipientID, providerMessageID)
	return err
}

func (s *Store) MarkFailed(ctx context.Context, recipientID, message string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE campaign_recipients SET status = 'failed', last_error = $2, updated_at = now()
		WHERE id = $1::uuid AND status = 'sending'`, recipientID, truncate(message, 500))
	return err
}

// Requeue returns a recipient to pending; it is safe only when the provider
// definitely did not accept the message.
func (s *Store) Requeue(ctx context.Context, recipientID string, at time.Time, message string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE campaign_recipients SET status = 'pending', next_attempt_at = $2, last_error = $3, updated_at = now()
		WHERE id = $1::uuid AND status = 'sending'`, recipientID, at, truncate(message, 500))
	return err
}

// MarkAccountError records that a mailbox's credentials were rejected.
func (s *Store) MarkAccountError(ctx context.Context, accountID, message string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE accounts SET status = 'error', status_message = $2, updated_at = now() WHERE id = $1::uuid`,
		accountID, truncate(message, 500))
	return err
}

func (s *Store) PauseCampaign(ctx context.Context, campaignID, message string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE campaigns SET status = 'paused', status_message = $2, updated_at = now()
		WHERE id = $1::uuid AND status = 'sending'`, campaignID, truncate(message, 500))
	return err
}

// RecoverStale fails recipients left in 'sending' (e.g. after a crash). The
// outcome is unknown, so they are not resent automatically.
func (s *Store) RecoverStale(ctx context.Context, olderThan time.Duration) (int64, error) {
	tag, err := s.pool.Exec(ctx, `
		UPDATE campaign_recipients SET status = 'failed', updated_at = now(),
		  last_error = 'Delivery outcome unknown (worker stopped mid-send). Check the sender''s Sent folder before retrying.'
		WHERE status = 'sending' AND claimed_at < now() - make_interval(secs => $1)`, olderThan.Seconds())
	return tag.RowsAffected(), err
}

// Dashboard returns headline counts for the home page.
func (s *Store) Dashboard(ctx context.Context) (DashboardStats, error) {
	var d DashboardStats
	err := s.pool.QueryRow(ctx, `
		SELECT (SELECT count(*) FROM clients),
		       (SELECT count(*) FROM lists),
		       (SELECT count(*) FROM templates),
		       (SELECT count(*) FROM accounts),
		       (SELECT count(*) FROM accounts WHERE status IN ('ok', 'warning')),
		       (SELECT count(*) FROM campaigns),
		       (SELECT count(*) FROM campaigns WHERE status = 'sending'),
		       (SELECT count(*) FROM campaign_recipients WHERE status = 'sent' AND sent_at >= date_trunc('day', now())),
		       (SELECT count(*) FROM campaign_recipients WHERE status = 'sent'),
		       (SELECT count(*) FROM placeholders WHERE NOT is_system)`).
		Scan(&d.Clients, &d.Lists, &d.Templates, &d.Accounts, &d.VerifiedAccounts, &d.Campaigns, &d.Sending,
			&d.SentToday, &d.SentTotal, &d.CustomPlaceholders)
	return d, err
}

type DashboardStats struct {
	Clients, Lists, Templates, Accounts, VerifiedAccounts int
	Campaigns, Sending, SentToday, SentTotal              int
	CustomPlaceholders                                    int
}

// truncate shortens s to at most n bytes without splitting a UTF-8 sequence.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
