package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// ---------------------------------------------------------------- placeholders

type Placeholder struct {
	Key      string
	Label    string
	Fallback string
	IsSystem bool
	Position int
}

func (s *Store) ListPlaceholders(ctx context.Context) ([]Placeholder, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT key, label, fallback, is_system, position FROM placeholders
		ORDER BY is_system DESC, position, created_at, key`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Placeholder
	for rows.Next() {
		var p Placeholder
		if err := rows.Scan(&p.Key, &p.Label, &p.Fallback, &p.IsSystem, &p.Position); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) CreatePlaceholder(ctx context.Context, key, label, fallback string) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO placeholders (key, label, fallback, position)
		VALUES ($1, $2, $3, COALESCE((SELECT max(position) + 1 FROM placeholders), 1))`,
		key, label, fallback)
	if isUniqueViolation(err) {
		return ErrDuplicate
	}
	return err
}

func (s *Store) UpdatePlaceholder(ctx context.Context, key, label, fallback string) error {
	tag, err := s.pool.Exec(ctx, `UPDATE placeholders SET label = $2, fallback = $3 WHERE key = $1`, key, label, fallback)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

// DeletePlaceholder removes a custom placeholder and the stored client values
// for it. System placeholders cannot be deleted.
func (s *Store) DeletePlaceholder(ctx context.Context, key string) error {
	return s.inTx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `DELETE FROM placeholders WHERE key = $1 AND NOT is_system`, key)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		_, err = tx.Exec(ctx, `UPDATE clients SET fields = fields - $1 WHERE fields ? $1`, key)
		return err
	})
}

// ----------------------------------------------------------------------- lists

type List struct {
	ID          string
	Name        string
	ClientCount int
	CreatedAt   time.Time
}

func (s *Store) ListLists(ctx context.Context) ([]List, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT l.id::text, l.name, l.created_at, count(c.id)
		FROM lists l LEFT JOIN clients c ON c.list_id = l.id
		GROUP BY l.id ORDER BY l.created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []List
	for rows.Next() {
		var l List
		if err := rows.Scan(&l.ID, &l.Name, &l.CreatedAt, &l.ClientCount); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

func (s *Store) GetList(ctx context.Context, id string) (List, error) {
	var l List
	err := s.pool.QueryRow(ctx, `
		SELECT l.id::text, l.name, l.created_at, (SELECT count(*) FROM clients WHERE list_id = l.id)
		FROM lists l WHERE l.id = $1::uuid`, id).Scan(&l.ID, &l.Name, &l.CreatedAt, &l.ClientCount)
	return l, notFound(err)
}

func (s *Store) CreateList(ctx context.Context, name string) (List, error) {
	var l List
	err := s.pool.QueryRow(ctx, `INSERT INTO lists (name) VALUES ($1) RETURNING id::text, name, created_at`, name).
		Scan(&l.ID, &l.Name, &l.CreatedAt)
	if isUniqueViolation(err) {
		return List{}, ErrDuplicate
	}
	return l, err
}

// EnsureList returns the id of the list with this exact name, creating it.
func (s *Store) EnsureList(ctx context.Context, name string) (string, error) {
	var id string
	err := s.pool.QueryRow(ctx, `
		INSERT INTO lists (name) VALUES ($1)
		ON CONFLICT (name) DO UPDATE SET name = EXCLUDED.name
		RETURNING id::text`, name).Scan(&id)
	return id, err
}

func (s *Store) RenameList(ctx context.Context, id, name string) error {
	tag, err := s.pool.Exec(ctx, `UPDATE lists SET name = $2 WHERE id = $1::uuid`, id, name)
	if isUniqueViolation(err) {
		return ErrDuplicate
	}
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return notFound(err)
}

func (s *Store) DeleteList(ctx context.Context, id string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM lists WHERE id = $1::uuid`, id)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return notFound(err)
}

// --------------------------------------------------------------------- clients

type Client struct {
	ID        string
	ListID    string
	ListName  string
	Email     string
	Fields    map[string]string
	Source    string
	OptedOut  bool
	CreatedAt time.Time
	UpdatedAt time.Time
}

type ClientFilter struct {
	ListID string
	Query  string
	Limit  int
	Offset int
}

const clientColumns = `c.id::text, c.list_id::text, l.name, c.email, c.fields, c.source,
	EXISTS (SELECT 1 FROM opt_outs o WHERE o.email = c.email), c.created_at, c.updated_at`

func scanClient(row pgx.Row) (Client, error) {
	var c Client
	var raw []byte
	err := row.Scan(&c.ID, &c.ListID, &c.ListName, &c.Email, &raw, &c.Source, &c.OptedOut, &c.CreatedAt, &c.UpdatedAt)
	if err != nil {
		return Client{}, err
	}
	c.Fields = map[string]string{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &c.Fields); err != nil {
			return Client{}, fmt.Errorf("decode client fields: %w", err)
		}
	}
	return c, nil
}

func (s *Store) SearchClients(ctx context.Context, f ClientFilter) ([]Client, int, error) {
	if f.Limit <= 0 || f.Limit > 500 {
		f.Limit = 50
	}
	where := []string{"TRUE"}
	args := []any{}
	if f.ListID != "" {
		args = append(args, f.ListID)
		where = append(where, fmt.Sprintf("c.list_id = $%d::uuid", len(args)))
	}
	if q := strings.TrimSpace(f.Query); q != "" {
		args = append(args, "%"+escapeLike(strings.ToLower(q))+"%")
		where = append(where, fmt.Sprintf("(c.email LIKE $%d OR lower(c.fields::text) LIKE $%d)", len(args), len(args)))
	}
	cond := strings.Join(where, " AND ")
	var total int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM clients c WHERE `+cond, args...).Scan(&total); err != nil {
		return nil, 0, notFound(err)
	}
	args = append(args, f.Limit, f.Offset)
	rows, err := s.pool.Query(ctx, fmt.Sprintf(`
		SELECT %s FROM clients c JOIN lists l ON l.id = c.list_id
		WHERE %s ORDER BY c.created_at DESC, c.email LIMIT $%d OFFSET $%d`,
		clientColumns, cond, len(args)-1, len(args)), args...)
	if err != nil {
		return nil, 0, err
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
	return out, total, rows.Err()
}

func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

func (s *Store) GetClient(ctx context.Context, id string) (Client, error) {
	c, err := scanClient(s.pool.QueryRow(ctx, `SELECT `+clientColumns+`
		FROM clients c JOIN lists l ON l.id = c.list_id WHERE c.id = $1::uuid`, id))
	return c, notFound(err)
}

func (s *Store) CreateClient(ctx context.Context, listID, email string, fields map[string]string) (string, error) {
	raw, err := json.Marshal(nonNil(fields))
	if err != nil {
		return "", err
	}
	var id string
	err = s.pool.QueryRow(ctx, `
		INSERT INTO clients (list_id, email, fields, source) VALUES ($1::uuid, $2, $3, 'manual')
		RETURNING id::text`, listID, email, raw).Scan(&id)
	if isUniqueViolation(err) {
		return "", ErrDuplicate
	}
	return id, notFound(err)
}

func (s *Store) UpdateClient(ctx context.Context, id, listID, email string, fields map[string]string) error {
	raw, err := json.Marshal(nonNil(fields))
	if err != nil {
		return err
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE clients SET list_id = $2::uuid, email = $3, fields = $4, updated_at = now()
		WHERE id = $1::uuid`, id, listID, email, raw)
	if isUniqueViolation(err) {
		return ErrDuplicate
	}
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return notFound(err)
}

func (s *Store) DeleteClients(ctx context.Context, ids []string) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	tag, err := s.pool.Exec(ctx, `DELETE FROM clients WHERE id = ANY($1::uuid[])`, ids)
	return tag.RowsAffected(), notFound(err)
}

type ClientInput struct {
	Email  string
	Fields map[string]string
}

type UpsertResult struct {
	Added     int `json:"added"`
	Updated   int `json:"updated"`
	Unchanged int `json:"unchanged"`
}

// UpsertClients inserts clients into a list. Existing emails in the same list
// get non-empty incoming values merged over their stored values when merge is
// true, and are left untouched otherwise.
func (s *Store) UpsertClients(ctx context.Context, listID string, inputs []ClientInput, merge bool) (UpsertResult, error) {
	var result UpsertResult
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		batch := &pgx.Batch{}
		for _, in := range inputs {
			raw, err := json.Marshal(nonNil(in.Fields))
			if err != nil {
				return err
			}
			if merge {
				batch.Queue(`
					INSERT INTO clients (list_id, email, fields, source) VALUES ($1::uuid, $2, $3, 'import')
					ON CONFLICT (list_id, email) DO UPDATE
					SET fields = clients.fields || EXCLUDED.fields, updated_at = now()
					WHERE clients.fields IS DISTINCT FROM clients.fields || EXCLUDED.fields
					RETURNING (xmax = 0)`, listID, in.Email, raw)
			} else {
				batch.Queue(`
					INSERT INTO clients (list_id, email, fields, source) VALUES ($1::uuid, $2, $3, 'import')
					ON CONFLICT (list_id, email) DO NOTHING
					RETURNING true`, listID, in.Email, raw)
			}
		}
		results := tx.SendBatch(ctx, batch)
		for range inputs {
			var inserted bool
			err := results.QueryRow().Scan(&inserted)
			switch {
			case err == pgx.ErrNoRows:
				result.Unchanged++
			case err != nil:
				_ = results.Close()
				return err
			case inserted:
				result.Added++
			default:
				result.Updated++
			}
		}
		return results.Close()
	})
	return result, err
}

// ClientRef identifies a known client for inbox annotation.
type ClientRef struct {
	ID      string
	Display string
}

// ClientsByEmail maps lower-case emails to a known client (first match).
func (s *Store) ClientsByEmail(ctx context.Context, emails []string) (map[string]ClientRef, error) {
	out := map[string]ClientRef{}
	if len(emails) == 0 {
		return out, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT DISTINCT ON (email) email, id::text,
		       btrim(concat_ws(' ', NULLIF(fields->>'first_name', ''), NULLIF(fields->>'last_name', ''))),
		       COALESCE(fields->>'company', '')
		FROM clients WHERE email = ANY($1) ORDER BY email, created_at`, emails)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var email, id, name, company string
		if err := rows.Scan(&email, &id, &name, &company); err != nil {
			return nil, err
		}
		display := name
		if company != "" {
			if display != "" {
				display += " · "
			}
			display += company
		}
		out[email] = ClientRef{ID: id, Display: display}
	}
	return out, rows.Err()
}

func nonNil(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}

// -------------------------------------------------------------------- opt-outs

type OptOut struct {
	Email     string
	Note      string
	CreatedAt time.Time
}

func (s *Store) ListOptOuts(ctx context.Context) ([]OptOut, error) {
	rows, err := s.pool.Query(ctx, `SELECT email, note, created_at FROM opt_outs ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OptOut
	for rows.Next() {
		var o OptOut
		if err := rows.Scan(&o.Email, &o.Note, &o.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

func (s *Store) AddOptOut(ctx context.Context, email, note, userID string) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO opt_outs (email, note, created_by) VALUES ($1, $2, NULLIF($3, '')::uuid)
		ON CONFLICT (email) DO UPDATE SET note = EXCLUDED.note`, email, note, userID)
	return err
}

func (s *Store) RemoveOptOut(ctx context.Context, email string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM opt_outs WHERE email = $1`, email)
	return err
}

// --------------------------------------------------------------------- imports

type Import struct {
	ID          string
	Filename    string
	SheetName   string
	Headers     []string
	Rows        [][]string
	RowCount    int
	Status      string
	Result      json.RawMessage
	CreatedAt   time.Time
	CompletedAt *time.Time
}

func (s *Store) CreateImport(ctx context.Context, filename, sheetName string, headers []string, rows [][]string, userID string) (string, error) {
	rawHeaders, err := json.Marshal(headers)
	if err != nil {
		return "", err
	}
	rawRows, err := json.Marshal(rows)
	if err != nil {
		return "", err
	}
	var id string
	err = s.pool.QueryRow(ctx, `
		INSERT INTO imports (filename, sheet_name, headers, rows, row_count, created_by)
		VALUES ($1, $2, $3, $4, $5, NULLIF($6, '')::uuid) RETURNING id::text`,
		filename, sheetName, rawHeaders, rawRows, len(rows), userID).Scan(&id)
	return id, err
}

func (s *Store) GetImport(ctx context.Context, id string) (Import, error) {
	var imp Import
	var rawHeaders, rawRows []byte
	err := s.pool.QueryRow(ctx, `
		SELECT id::text, filename, sheet_name, headers, rows, row_count, status, result, created_at, completed_at
		FROM imports WHERE id = $1::uuid`, id).
		Scan(&imp.ID, &imp.Filename, &imp.SheetName, &rawHeaders, &rawRows, &imp.RowCount, &imp.Status,
			&imp.Result, &imp.CreatedAt, &imp.CompletedAt)
	if err != nil {
		return Import{}, notFound(err)
	}
	if err := json.Unmarshal(rawHeaders, &imp.Headers); err != nil {
		return Import{}, err
	}
	if err := json.Unmarshal(rawRows, &imp.Rows); err != nil {
		return Import{}, err
	}
	return imp, nil
}

// CompleteImport records the outcome and drops the stored rows.
func (s *Store) CompleteImport(ctx context.Context, id string, result any) error {
	raw, err := json.Marshal(result)
	if err != nil {
		return err
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE imports SET status = 'completed', result = $2, rows = '[]'::jsonb, completed_at = now()
		WHERE id = $1::uuid AND status = 'pending'`, id, raw)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrConflict
	}
	return notFound(err)
}
