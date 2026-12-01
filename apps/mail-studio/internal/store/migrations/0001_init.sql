-- Mail Studio schema. This database is owned only by Mail Studio; it shares no
-- tables with the Tuvi platform database.

CREATE TABLE users (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  email text NOT NULL UNIQUE
    CHECK (email = lower(btrim(email)) AND length(email) BETWEEN 3 AND 320 AND position('@' IN email) > 1),
  name text NOT NULL DEFAULT '' CHECK (length(name) <= 120),
  password_hash text NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  last_login_at timestamptz
);

CREATE TABLE sessions (
  token_hash bytea PRIMARY KEY CHECK (octet_length(token_hash) = 32),
  user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  csrf_token text NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now(),
  expires_at timestamptz NOT NULL
);
CREATE INDEX sessions_user_idx ON sessions (user_id);
CREATE INDEX sessions_expiry_idx ON sessions (expires_at);

CREATE TABLE placeholders (
  key text PRIMARY KEY CHECK (key ~ '^[a-z][a-z0-9_]{0,47}$'),
  label text NOT NULL CHECK (length(btrim(label)) BETWEEN 1 AND 120),
  fallback text NOT NULL DEFAULT '' CHECK (length(fallback) <= 500),
  is_system boolean NOT NULL DEFAULT false,
  position integer NOT NULL DEFAULT 0,
  created_at timestamptz NOT NULL DEFAULT now()
);
INSERT INTO placeholders (key, label, fallback, is_system, position) VALUES
  ('email', 'Email', '', true, 0),
  ('first_name', 'First name', 'there', false, 1),
  ('company', 'Company', '', false, 2);

CREATE TABLE lists (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  name text NOT NULL UNIQUE CHECK (length(btrim(name)) BETWEEN 1 AND 120),
  created_at timestamptz NOT NULL DEFAULT now()
);
INSERT INTO lists (name) VALUES ('General');

CREATE TABLE clients (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  list_id uuid NOT NULL REFERENCES lists(id) ON DELETE CASCADE,
  email text NOT NULL
    CHECK (email = lower(btrim(email)) AND length(email) BETWEEN 3 AND 320 AND position('@' IN email) > 1),
  fields jsonb NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(fields) = 'object'),
  source text NOT NULL DEFAULT 'manual' CHECK (source IN ('manual', 'import')),
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (list_id, email)
);
CREATE INDEX clients_email_idx ON clients (email);
CREATE INDEX clients_list_created_idx ON clients (list_id, created_at DESC);

-- Manual do-not-contact list. Opted-out addresses are excluded from every
-- campaign at approval time.
CREATE TABLE opt_outs (
  email text PRIMARY KEY CHECK (email = lower(btrim(email)) AND position('@' IN email) > 1),
  note text NOT NULL DEFAULT '' CHECK (length(note) <= 500),
  created_by uuid REFERENCES users(id) ON DELETE SET NULL,
  created_at timestamptz NOT NULL DEFAULT now()
);

-- Parsed spreadsheets awaiting column mapping. Pending rows are purged after
-- seven days.
CREATE TABLE imports (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  filename text NOT NULL,
  sheet_name text NOT NULL DEFAULT '',
  headers jsonb NOT NULL CHECK (jsonb_typeof(headers) = 'array'),
  rows jsonb NOT NULL CHECK (jsonb_typeof(rows) = 'array'),
  row_count integer NOT NULL,
  status text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'completed')),
  result jsonb,
  created_by uuid REFERENCES users(id) ON DELETE SET NULL,
  created_at timestamptz NOT NULL DEFAULT now(),
  completed_at timestamptz
);

CREATE TABLE templates (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  name text NOT NULL CHECK (length(btrim(name)) BETWEEN 1 AND 160),
  subject text NOT NULL CHECK (length(subject) <= 998),
  body text NOT NULL CHECK (length(body) <= 200000),
  format text NOT NULL DEFAULT 'text' CHECK (format IN ('text', 'html')),
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);

-- Connected mailboxes. OAuth client id/secret/refresh token are encrypted by
-- the application (AES-256-GCM) before they reach this table.
CREATE TABLE accounts (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  label text NOT NULL DEFAULT '' CHECK (length(label) <= 120),
  provider text NOT NULL CHECK (provider IN ('gmail', 'zoho')),
  email text NOT NULL
    CHECK (email = lower(btrim(email)) AND length(email) BETWEEN 3 AND 320 AND position('@' IN email) > 1),
  from_name text NOT NULL DEFAULT '' CHECK (length(from_name) <= 120 AND from_name !~ E'[\\r\\n]'),
  reply_to text NOT NULL DEFAULT '' CHECK (length(reply_to) <= 320 AND reply_to !~ E'[\\r\\n]'),
  region text NOT NULL DEFAULT '',
  credential_ciphertext bytea NOT NULL CHECK (octet_length(credential_ciphertext) >= 32),
  zoho_account_id text NOT NULL DEFAULT '',
  zoho_inbox_folder_id text NOT NULL DEFAULT '',
  daily_limit integer NOT NULL DEFAULT 100 CHECK (daily_limit BETWEEN 1 AND 2000),
  enabled boolean NOT NULL DEFAULT true,
  status text NOT NULL DEFAULT 'unverified' CHECK (status IN ('unverified', 'ok', 'warning', 'error')),
  status_message text NOT NULL DEFAULT '',
  verified_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (provider, email)
);

CREATE TABLE campaigns (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  name text NOT NULL CHECK (length(btrim(name)) BETWEEN 1 AND 160),
  template_id uuid REFERENCES templates(id) ON DELETE SET NULL,
  list_id uuid REFERENCES lists(id) ON DELETE SET NULL,
  all_lists boolean NOT NULL DEFAULT false,
  -- Copy frozen at approval so later template edits never change a running send.
  subject text NOT NULL DEFAULT '',
  body text NOT NULL DEFAULT '',
  format text NOT NULL DEFAULT 'text' CHECK (format IN ('text', 'html')),
  skip_missing boolean NOT NULL DEFAULT true,
  delay_seconds integer NOT NULL DEFAULT 60 CHECK (delay_seconds BETWEEN 5 AND 3600),
  status text NOT NULL DEFAULT 'draft'
    CHECK (status IN ('draft', 'sending', 'paused', 'completed', 'cancelled')),
  status_message text NOT NULL DEFAULT '',
  next_send_at timestamptz,
  created_by uuid REFERENCES users(id) ON DELETE SET NULL,
  approved_by uuid REFERENCES users(id) ON DELETE SET NULL,
  approved_at timestamptz,
  completed_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX campaigns_status_idx ON campaigns (status, next_send_at);

-- Sending mailboxes used by a campaign; the worker rotates between them.
CREATE TABLE campaign_accounts (
  campaign_id uuid NOT NULL REFERENCES campaigns(id) ON DELETE CASCADE,
  account_id uuid NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
  PRIMARY KEY (campaign_id, account_id)
);

CREATE TABLE campaign_recipients (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  campaign_id uuid NOT NULL REFERENCES campaigns(id) ON DELETE CASCADE,
  client_id uuid REFERENCES clients(id) ON DELETE SET NULL,
  email text NOT NULL,
  fields jsonb NOT NULL DEFAULT '{}'::jsonb,
  position integer NOT NULL DEFAULT 0,
  status text NOT NULL DEFAULT 'pending'
    CHECK (status IN ('pending', 'sending', 'sent', 'failed', 'skipped')),
  attempts integer NOT NULL DEFAULT 0,
  last_error text NOT NULL DEFAULT '',
  provider_message_id text NOT NULL DEFAULT '',
  account_id uuid REFERENCES accounts(id) ON DELETE SET NULL,
  sender_email text NOT NULL DEFAULT '',
  next_attempt_at timestamptz,
  claimed_at timestamptz,
  sent_at timestamptz,
  updated_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (campaign_id, email)
);
CREATE INDEX campaign_recipients_queue_idx ON campaign_recipients (campaign_id, status, position);
CREATE INDEX campaign_recipients_sent_idx ON campaign_recipients (account_id, sent_at) WHERE status = 'sent';
