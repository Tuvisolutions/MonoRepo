# ADR: Standalone Mail Studio service for general-purpose outreach

Date: 2026-12-01
Status: Accepted

## Context

The team asked for an outreach workflow like the restaurant email pipeline but
fully customizable: user-designed placeholders, clients from Excel with column
mapping, mailbox credentials entered in the UI, a separate login, and a
unified inbox across Gmail and Zoho mailboxes. The existing pipeline is
restaurant-specific (leads, OCR, demos, sequences) and its production
API/worker run an operator-enabled outreach job whose fingerprints the VM
runbook requires to stay unchanged during unrelated releases. The VM's root
disk was 99% full and outbound SMTP ports are blocked.

## Decision

Build `apps/mail-studio` as a standalone Go module and container with its own
PostgreSQL 16 container, login, and Caddy host
(`mailstudio.170.64.154.143.sslip.io`). Send and read mail through the Gmail
and Zoho HTTPS APIs using per-mailbox OAuth refresh tokens, encrypted with
AES-256-GCM. Campaigns are drafts until a human approves an exact audience.
Deploy a locally cross-compiled binary in a runtime-only image.

## Options

1. Extend the Go monolith and admin portal: reuses auth and providers, but
   needs a production migration and API/worker/admin redeploys next to a live
   outreach job, and couples a generic tool to restaurant lead policy.
2. Standalone service (chosen): zero contact with platform tables, env files
   or containers; small, separately reversible deployment.
3. SaaS mail-merge tool: no inbox/control over data; out of scope.

## Consequences

- A second Go module and database to maintain; no shared users with the admin
  portal. Mailbox credentials are entered separately from the platform's.
- Repository guidance prefers the monolith; this is a deliberate exception for
  isolation, recorded here.
- Losing `MAILSTUDIO_ENCRYPTION_KEY` requires reconnecting mailboxes.
- Runs on the shared VM, so it shares its disk-space risk.

## Rollback / Revisit Trigger

Rollback: `docker compose -p mailstudio down`, remove the Caddy block (backup
retained), reload Caddy. Revisit if the platform admin portal needs the same
features for restaurant leads, if multi-tenant client separation is needed, or
if a custom domain replaces the sslip.io host.
