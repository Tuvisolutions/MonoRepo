package store

import (
	"context"
	"time"
)

// ------------------------------------------------------------------- templates

type Template struct {
	ID        string
	Name      string
	Subject   string
	Body      string
	Format    string
	CreatedAt time.Time
	UpdatedAt time.Time
}

func (s *Store) ListTemplates(ctx context.Context) ([]Template, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id::text, name, subject, body, format, created_at, updated_at
		FROM templates ORDER BY updated_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Template
	for rows.Next() {
		var t Template
		if err := rows.Scan(&t.ID, &t.Name, &t.Subject, &t.Body, &t.Format, &t.CreatedAt, &t.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) GetTemplate(ctx context.Context, id string) (Template, error) {
	var t Template
	err := s.pool.QueryRow(ctx, `
		SELECT id::text, name, subject, body, format, created_at, updated_at
		FROM templates WHERE id = $1::uuid`, id).
		Scan(&t.ID, &t.Name, &t.Subject, &t.Body, &t.Format, &t.CreatedAt, &t.UpdatedAt)
	return t, notFound(err)
}

func (s *Store) SaveTemplate(ctx context.Context, t Template) (string, error) {
	if t.ID == "" {
		var id string
		err := s.pool.QueryRow(ctx, `
			INSERT INTO templates (name, subject, body, format) VALUES ($1, $2, $3, $4) RETURNING id::text`,
			t.Name, t.Subject, t.Body, t.Format).Scan(&id)
		return id, err
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE templates SET name = $2, subject = $3, body = $4, format = $5, updated_at = now()
		WHERE id = $1::uuid`, t.ID, t.Name, t.Subject, t.Body, t.Format)
	if err == nil && tag.RowsAffected() == 0 {
		return "", ErrNotFound
	}
	return t.ID, notFound(err)
}

func (s *Store) DeleteTemplate(ctx context.Context, id string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM templates WHERE id = $1::uuid`, id)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return notFound(err)
}

// -------------------------------------------------------------------- accounts

type Account struct {
	ID                string
	Label             string
	Provider          string
	Email             string
	FromName          string
	ReplyTo           string
	Region            string
	Ciphertext        []byte
	ZohoAccountID     string
	ZohoInboxFolderID string
	DailyLimit        int
	Enabled           bool
	Status            string
	StatusMessage     string
	VerifiedAt        *time.Time
	SentToday         int
	CreatedAt         time.Time
}

// DisplayName is the label when set, otherwise the mailbox address.
func (a Account) DisplayName() string {
	if a.Label != "" {
		return a.Label
	}
	return a.Email
}

const accountColumns = `a.id::text, a.label, a.provider, a.email, a.from_name, a.reply_to, a.region,
	a.credential_ciphertext, a.zoho_account_id, a.zoho_inbox_folder_id, a.daily_limit, a.enabled,
	a.status, a.status_message, a.verified_at, a.created_at,
	(SELECT count(*) FROM campaign_recipients r
	 WHERE r.account_id = a.id AND r.status = 'sent' AND r.sent_at >= date_trunc('day', now()))`

type rowScanner interface{ Scan(dest ...any) error }

func scanAccount(row rowScanner) (Account, error) {
	var a Account
	err := row.Scan(&a.ID, &a.Label, &a.Provider, &a.Email, &a.FromName, &a.ReplyTo, &a.Region,
		&a.Ciphertext, &a.ZohoAccountID, &a.ZohoInboxFolderID, &a.DailyLimit, &a.Enabled,
		&a.Status, &a.StatusMessage, &a.VerifiedAt, &a.CreatedAt, &a.SentToday)
	return a, err
}

func (s *Store) ListAccounts(ctx context.Context) ([]Account, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+accountColumns+` FROM accounts a ORDER BY a.created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Account
	for rows.Next() {
		a, err := scanAccount(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) GetAccount(ctx context.Context, id string) (Account, error) {
	a, err := scanAccount(s.pool.QueryRow(ctx, `SELECT `+accountColumns+` FROM accounts a WHERE a.id = $1::uuid`, id))
	return a, notFound(err)
}

// NewAccountID reserves a UUID so credentials can be sealed with the row
// identity as associated data before the insert.
func (s *Store) NewAccountID(ctx context.Context) (string, error) {
	var id string
	err := s.pool.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&id)
	return id, err
}

func (s *Store) CreateAccount(ctx context.Context, a Account) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO accounts (id, label, provider, email, from_name, reply_to, region, credential_ciphertext,
		                      daily_limit, enabled)
		VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
		a.ID, a.Label, a.Provider, a.Email, a.FromName, a.ReplyTo, a.Region, a.Ciphertext, a.DailyLimit, a.Enabled)
	if isUniqueViolation(err) {
		return ErrDuplicate
	}
	return err
}

// UpdateAccount saves editable settings. A nil ciphertext keeps the stored
// credentials; a new ciphertext resets verification state.
func (s *Store) UpdateAccount(ctx context.Context, a Account) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE accounts SET label = $2, from_name = $3, reply_to = $4, region = $5, daily_limit = $6, enabled = $7,
		  credential_ciphertext = COALESCE($8, credential_ciphertext),
		  status = CASE WHEN $8::bytea IS NULL AND region = $5 THEN status ELSE 'unverified' END,
		  status_message = CASE WHEN $8::bytea IS NULL AND region = $5 THEN status_message ELSE '' END,
		  zoho_account_id = CASE WHEN $8::bytea IS NULL AND region = $5 THEN zoho_account_id ELSE '' END,
		  zoho_inbox_folder_id = CASE WHEN $8::bytea IS NULL AND region = $5 THEN zoho_inbox_folder_id ELSE '' END,
		  updated_at = now()
		WHERE id = $1::uuid`,
		a.ID, a.Label, a.FromName, a.ReplyTo, a.Region, a.DailyLimit, a.Enabled, nilIfEmpty(a.Ciphertext))
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return notFound(err)
}

func nilIfEmpty(b []byte) any {
	if len(b) == 0 {
		return nil
	}
	return b
}

func (s *Store) SetAccountStatus(ctx context.Context, id, status, message, zohoAccountID, zohoInboxFolderID string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE accounts SET status = $2, status_message = $3,
		  zoho_account_id = CASE WHEN $4 = '' THEN zoho_account_id ELSE $4 END,
		  zoho_inbox_folder_id = CASE WHEN $5 = '' THEN zoho_inbox_folder_id ELSE $5 END,
		  verified_at = CASE WHEN $2 IN ('ok', 'warning') THEN now() ELSE verified_at END,
		  updated_at = now()
		WHERE id = $1::uuid`, id, status, message, zohoAccountID, zohoInboxFolderID)
	return notFound(err)
}

func (s *Store) DeleteAccount(ctx context.Context, id string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM accounts WHERE id = $1::uuid`, id)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return notFound(err)
}
