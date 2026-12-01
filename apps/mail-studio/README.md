# Mail Studio

A standalone outreach tool with its own login:

- **Placeholders**: design the fields you personalise with (`{{first_name}}`,
  `{{company}}`, `{{city}}`…). `{{email}}` is built in. Each placeholder can
  have a fallback, and templates can override inline: `{{first_name | there}}`.
- **Clients and lists**: add clients by hand, or drop an Excel/CSV file and pick
  which column fills the email and every placeholder. Unmapped columns can
  become new placeholders in one click. Re-imports merge by email.
- **Email accounts**: connect Gmail or Zoho mailboxes with an OAuth client ID,
  client secret and refresh token. Secrets are encrypted at rest.
- **Campaigns**: template + list + one or more sending accounts. Drafts show the
  rendered emails for real recipients, missing values and opt-outs. Nothing is
  sent until someone approves; sending is paced, rotates accounts and honours
  daily limits. Failed sends can be retried; unknown outcomes never auto-retry.
- **Unified inbox**: the latest mail from every connected account in one list,
  with replies from your clients flagged, a sandboxed message view and reply.
- **Do-not-contact** list, team logins and password changes.

## Production

| | |
| --- | --- |
| URL | `https://mailstudio.170.64.154.143.sslip.io` |
| Host | Tuvi VM (`root@170.64.154.143`), compose project `mailstudio` |
| Containers | `mailstudio-app-1` (bound `127.0.0.1:18095`), `mailstudio-db-1` (own PostgreSQL 16, volume `mailstudio_db_data`) |
| Release dirs | `/opt/tuvi/mailstudio/releases/<version>`, symlink `/opt/tuvi/mailstudio/current` |
| Protected env | `/opt/tuvi/env/mailstudio.env` (0600): DB password, encryption key, public URL, port, version |
| Proxy | `/etc/caddy/Caddyfile` block from `deploy/Caddyfile.snippet` |

Back up `/opt/tuvi/env/mailstudio.env` with the other protected env files.
Losing `MAILSTUDIO_ENCRYPTION_KEY` means every connected mailbox must be
reconnected (stored credentials become unreadable).

### Deploy a new version

The VM disk is nearly full, so images are built from a binary cross-compiled
locally; nothing is compiled or pulled on the VM.

```bash
cd apps/mail-studio
V=$(date -u +%Y%m%d)-$(git rev-parse --short HEAD)
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o bin/mailstudio ./cmd/mailstudio
ssh root@170.64.154.143 "mkdir -p /opt/tuvi/mailstudio/releases/$V"
scp bin/mailstudio deploy/Dockerfile.prebuilt deploy/docker-compose.yml root@170.64.154.143:/opt/tuvi/mailstudio/releases/$V/
ssh root@170.64.154.143 "cd /opt/tuvi/mailstudio/releases/$V && \
  docker build --pull=false -f Dockerfile.prebuilt -t mailstudio:$V . && \
  sed -i 's/^MAILSTUDIO_VERSION=.*/MAILSTUDIO_VERSION=$V/' /opt/tuvi/env/mailstudio.env && \
  docker compose -p mailstudio --env-file /opt/tuvi/env/mailstudio.env -f docker-compose.yml up -d app && \
  ln -sfn \$PWD /opt/tuvi/mailstudio/current && curl -fsS http://127.0.0.1:18095/healthz"
```

Migrations run automatically at start-up under an advisory lock.

### Roll back

Set `MAILSTUDIO_VERSION` in the env file back to the previous tag
(`docker image ls mailstudio`) and run the same `docker compose … up -d app`
from that release directory. Schema migrations are additive; check the release
notes before rolling back across one.

### Remove entirely

`docker compose -p mailstudio … down` (add `-v` only to delete all data), remove
the Caddy block (a backup is kept as `/etc/caddy/Caddyfile.prev-mailstudio-*`),
`caddy validate` and `systemctl reload caddy`.

### Logins

```bash
# Create or reset a login (prompts nothing; reads the password from stdin)
ssh root@170.64.154.143 'docker exec -i mailstudio-app-1 /app/mailstudio set-password someone@example.com' < password.txt
```

Team members can also be added from **Settings** in the app.

## Connecting mailboxes

Both providers use the refresh-token flow over HTTPS (outbound SMTP is blocked
on the VM).

- **Gmail / Google Workspace**: enable the Gmail API, create an OAuth client,
  authorise `https://www.googleapis.com/auth/gmail.modify` for the mailbox
  (OAuth Playground works with your own client), and paste the client ID,
  secret and refresh token. `gmail.send` alone can send but not read the inbox.
  Refresh tokens from an OAuth app in "Testing" status expire after 7 days.
- **Zoho Mail**: create a Self Client in the Zoho API Console for your data
  centre, generate a code with
  `ZohoMail.messages.ALL,ZohoMail.accounts.READ,ZohoMail.folders.READ`,
  exchange it for a refresh token, and choose the same data centre in the app.
  The account ID and Inbox folder are discovered on save.

## Local development

```bash
export MAILSTUDIO_DATABASE_URL=postgres://localhost/mailstudio?sslmode=disable
export MAILSTUDIO_ENCRYPTION_KEY=$(openssl rand -base64 32)
export MAILSTUDIO_PUBLIC_URL=http://localhost:8095
export MAILSTUDIO_BOOTSTRAP_EMAIL=you@example.com MAILSTUDIO_BOOTSTRAP_PASSWORD='at least 12 chars'
go run ./cmd/mailstudio
```

Set `MAILSTUDIO_DISABLE_WORKER=1` to browse without sending. Tests:
`go test ./...`; the full HTTP + worker test needs
`MAILSTUDIO_TEST_DATABASE_URL` pointing at a disposable database.
