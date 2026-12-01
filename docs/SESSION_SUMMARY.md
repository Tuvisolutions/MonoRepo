Mail Studio (`apps/mail-studio`) is live at https://mailstudio.170.64.154.143.sslip.io as an isolated compose project `mailstudio` with its own PostgreSQL and login; no Tuvi platform service, env file or database changed.
It supports custom placeholders, Excel/CSV client import with column mapping, Gmail/Zoho OAuth mailboxes, approval-gated paced campaigns and a unified inbox with replies.
The VM root disk is 99% full (about 1.8 GB free) and outbound SMTP is blocked; Mail Studio uses provider HTTPS APIs only.
The initial admin password is in the local, git-ignored `apps/mail-studio/.secrets/admin-login.txt`; all work is uncommitted.
