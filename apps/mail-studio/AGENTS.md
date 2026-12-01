# Mail Studio Agent Instructions

These instructions specialize the repository-root `AGENTS.md` for everything
under `apps/mail-studio/` and must not weaken its global safety or approval
rules.

## Scope and Boundary

Mail Studio is a standalone, general-purpose outreach tool: custom
placeholders, clients and lists, Excel/CSV import with column mapping, Gmail and
Zoho mailboxes connected with OAuth refresh tokens, approval-gated paced
campaigns, and a unified inbox. It is its own Go module with its own
PostgreSQL database and login. It shares no tables, env files, containers or
code with the Tuvi platform (`backend/`, `apps/web/`); see
`docs/adr/2026-12-01-standalone-mail-studio.md`.

## Layout

- `cmd/mailstudio`: `serve`, `set-password EMAIL` (password on stdin), `healthcheck`.
- `internal/store`: all SQL; embedded sequential migrations in `store/migrations`.
- `internal/web`: server-rendered handlers, `templates/*.html`, `static/` (no
  build step). Sessions are DB-backed httpOnly cookies; every unsafe request
  needs the session CSRF token and a same-origin `Origin`/`Referer`.
- `internal/mailer`: Gmail and Zoho HTTPS APIs (send, inbox, message, reply).
- `internal/sheet`: stdlib-only `.xlsx`/`.csv` reader.
- `internal/merge`: `{{key}}` / `{{key | fallback}}` rendering.
- `internal/campaign`: durable paced send worker.

## Rules

- Keep it dependency-light: stdlib plus pgx and x/crypto only. Builds must work
  offline (`GOPROXY=off`) from the module cache.
- Never store or render mailbox secrets in plaintext; they are AES-GCM sealed
  with `MAILSTUDIO_ENCRYPTION_KEY` and bound to the account row id.
- Campaigns stay drafts until a human ticks the confirmation and approves the
  exact audience count. Never auto-approve or send on page load.
- Never auto-retry a send whose outcome is unknown (`KindUnknownOutcome`).
- Opted-out addresses are excluded at approval time; keep that invariant.
- Email bodies in the inbox render only through the sandboxed `/body` endpoint
  with its restrictive CSP. Do not inject provider HTML into app pages.
- Outbound SMTP is blocked on the production VM; use provider HTTPS APIs.
- Schema changes: add the next `NNNN_name.sql`; never edit an applied one.

## Checks

```bash
cd apps/mail-studio && gofmt -l . && go vet ./... && go test ./...
# Full HTTP + worker test against a disposable database (drops the public schema):
MAILSTUDIO_TEST_DATABASE_URL=postgres://...disposable... go test -run TestEndToEnd ./internal/web/
```

Deployment follows `README.md` (prebuilt binary, isolated compose project,
Caddy block). Production deploys still need explicit human approval.
