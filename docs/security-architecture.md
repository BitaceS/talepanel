# TalePanel — Security Architecture

## Authentication Model

### Access Tokens (JWT)
- Algorithm: HS256 (HMAC-SHA256)
- Lifetime: 15 minutes
- Signed with `JWT_SECRET` (min 32 chars, from env only)
- Claims: `sub` (userID), `role`, `jti` (unique token ID for revocation), `exp`, `iat`
- Transmitted in `Authorization: Bearer <token>` header
- Never stored in browser localStorage (XSS risk) — stored in memory (Pinia store) with short TTL

### Refresh Tokens
- Format: random UUID (128-bit)
- Lifetime: 7 days
- Stored in DB as SHA-256 hash (never plaintext)
- Transmitted as httpOnly, Secure, SameSite=Strict cookie
  - httpOnly: not accessible via JavaScript (XSS protection)
  - Secure: HTTPS only in production
  - SameSite=Strict: CSRF protection
- On use: old session is revoked, new session + token issued (rotation)
- Refresh endpoint is rate-limited separately

### Token Revocation
- Blacklist: on logout, `jti` of the access token is stored in Redis with TTL = remaining token lifetime
- Every authenticated request checks Redis blacklist
- Refresh sessions stored in DB — checked on every refresh

### Password Hashing
- Algorithm: bcrypt, cost factor 12
- Never stored as plaintext or reversible hash
- Never logged

### 2FA (TOTP)
- RFC 6238 (Time-based One-Time Password)
- Secret stored encrypted at rest (application-layer encryption)
- On login with 2FA enabled: returns `requires_totp: true`, no full token
- Full token only issued after valid TOTP code verification
- Recovery codes: 10 single-use codes issued when 2FA is confirmed (`xxxxx-xxxxx`, Crockford base32 lower case, 50 bits each from `crypto/rand`). Returned once in the confirm response (`recovery_codes`), stored only as SHA-256 of the normalised code in `user_recovery_codes` (migration 044). The TOTP login step accepts a recovery code instead of the 6-digit code (dash, case and whitespace ignored); it is spent with `UPDATE … SET used_at = NOW() WHERE … AND used_at IS NULL RETURNING id`, so concurrent requests cannot reuse it, and each use is written to `activity_logs` (`auth.recovery_code.used`, without the code). `POST /auth/2fa/recovery-codes` (password + TOTP) replaces all codes; `GET /auth/2fa/recovery-codes/status` returns the remaining count. Disabling 2FA deletes the codes. The request audit log redacts `code` and `partial_token`.
- Lost device and lost recovery codes → `tale-cli admin disable-2fa --email ...` (also deletes the codes)

### Single sign-on (OpenID Connect)
- One provider, configured by an owner in Admin → Integrations → Single sign-on (`GET/PUT /admin/sso`, PUT owner only). The settings, including the client secret, are one JSON document in `app_settings` (`oidc_config`), encrypted with `TOTP_ENC_KEY` like the SMTP settings. The secret is never returned (`has_client_secret` instead) and `client_secret` is redacted in the request audit log. Enabling checks that the issuer's discovery document loads. Issuer and panel URL must be `https` (plain `http` only with `ENV=development`).
- Flow: authorization code with PKCE (S256). `GET /auth/oidc/start` stores a random `state`, `nonce` and code verifier in Redis (`oidc_flow:<state>`, 10 min) and sets the `tp_oidc_state` cookie (HttpOnly, `SameSite=Lax`, path `/api/v1/auth/oidc`, 10 min). The callback requires the `state` query to match that cookie (no login CSRF), reads the Redis entry with `GETDEL` (single use), exchanges the code with the verifier, and verifies the ID token with go-oidc against the provider's JWKS: signature, issuer, audience = client ID, expiry, and the nonce (constant-time compare).
- Accounts: a provider identity (issuer + subject) is linked to one user in `user_oidc_links` (migration 051). An existing account is never linked by a matching email: `/auth/register` does not prove the address, so an attacker could pre-register a future SSO user's email and own the account the victim then works in. A signed-in user connects their account under Settings → Security instead (`POST /auth/oidc/link` starts the flow with the user's ID in the single-use Redis state; the callback links the identity, refuses one that belongs to another account, and replaces an older identity of the same provider). A sign-in with an unlinked identity whose email matches an account is refused (`link_required`). Otherwise a user is created when auto-create is on and the provider marks the email verified (`email_verified`), with the default role `user` or `moderator` (never staff) and a random, unusable password. The allowed email domains (if set) apply to every SSO sign-in and connect, and need a verified email.
- 2FA: a user with 2FA still gets the TOTP step after SSO (the callback redirects to `/auth/login#sso_partial=<partial token>`; the fragment never reaches a server) unless the owner marked the provider as trusted for MFA. The staff 2FA policy is unchanged: an admin without TalePanel 2FA stays limited to their own account.
- The redirect URL is the panel URL plus `/api/v1/auth/oidc/callback`, so the API must answer under the panel's origin (the standard Caddy setup routes `/api/*` to it). The callback's `code` and `state` are redacted in the request log.
- Success sets the normal refresh cookie and redirects to the panel; the panel gets its access token with `/auth/refresh`. Disabled accounts are refused. Every SSO sign-in (`auth.sso.login`), refused sign-in (`auth.sso.failed`, with the reason) and settings change (`admin.sso.settings_changed`, without the secret) and account connect (`auth.sso.linked`, `auth.sso.link_failed`) is written to `activity_logs`.

---

### Discord bot
- One Discord application and one guild, configured by an owner in Admin → Integrations → Discord bot (`GET/PUT /admin/discord`, PUT owner only). The settings, including the bot token, are one JSON document in `app_settings` (`discord_config`), encrypted with `TOTP_ENC_KEY`. The token is never returned (`has_bot_token` instead) and `bot_token` is redacted in the request audit log. Enabling checks the token against Discord (`GET /applications/@me` must return the configured application) and registers the guild commands.
- Discord sends commands to `POST /api/v1/discord/interactions`. Every request must carry a valid Ed25519 signature over timestamp and body (`X-Signature-Ed25519`, `X-Signature-Timestamp`) for the configured public key, and the timestamp must be within 5 minutes; otherwise 401, including for PINGs. The route sits outside the `/api/v1` group: no per-IP rate limit (requests come from Discord's addresses and are authenticated by the signature) and no request audit (the body carries the interaction's reply token); the service writes its own audit entries. Commands from another application or guild, and DMs, are refused.
- Account link: a signed-in user creates a single-use code (8 characters, 10 minutes, Redis `discord_link:<code>`) and enters it with `/link` in Discord; `user_discord_links` (migration 052) then maps one Discord user to one TalePanel user. The code goes from the panel to Discord on purpose: someone tricked into entering a code links *their* Discord to the code owner's account, which gives the attacker nothing. Five wrong codes per Discord user lock `/link` for 10 minutes. A Discord account linked to another TalePanel account is refused until it is unlinked.
- `/server start|stop|restart|status` runs only for a linked, active user, checks `server.start` / `server.stop` / `server.view` with the normal per-server rules, and is refused for admins without 2FA while the staff 2FA policy is on. Servers are resolved only among those the user can see. Start/stop/restart share one code path with the panel's routes. `/status` and the status message show only the servers the owner picked, with their public address; player names only when enabled. Replies never mention anyone (`allowed_mentions` empty) and escape Discord formatting in names.
- Audit: Discord power actions are logged as `post_servers_<action>` with `via: discord` and the Discord user; also `auth.discord.linked`, `auth.discord.unlinked`, `admin.discord.settings_changed`.

## Authorization Model (RBAC)

Role hierarchy (highest → lowest):
```
owner (4) → admin (3) → moderator (2) → user (1)
```

Role scopes:
| Role | Scope |
|---|---|
| owner | Full platform access, manage all users, nodes, settings |
| admin | Manage servers, nodes, users (except owner operations) |
| moderator | Moderate players on assigned servers |
| user | Access only to owned or explicitly shared servers |

Server-level access:
- `server_members` table assigns per-server roles
- Users can have platform role `user` but `admin` role on a specific server
- Checked by: `RequireRole` middleware + service-layer permission checks

---

## API Security

### Rate Limiting
- Implementation: Redis sliding window counter
- Auth endpoints: 10 req/min per IP (login, register, refresh)
- General API: 60 req/min per IP
- Returns `429 Too Many Requests` with `Retry-After` header
- Whitelist: localhost (dev only — remove in production)

### Input Validation
- All request bodies bound with `gin.ShouldBindJSON` + struct validation tags
- Email: regex + CITEXT in DB (case-insensitive unique)
- Username: 3-30 chars, `[a-zA-Z0-9_-]` only (checked in DB constraint + handler)
- Passwords: min 8 chars enforced at handler level
- SQL: ALL queries use parameterized `$1, $2...` placeholders — no string interpolation

### SQL Injection Prevention
- pgx/v5 with parameterized queries throughout
- No ORM query building from user input
- No raw string concatenation in SQL

### XSS Prevention
- SPA frontend: Vue 3 auto-escapes template output
- API: returns JSON only, Content-Type enforced
- CSP headers set via middleware

### CSRF Prevention
- SameSite=Strict on refresh token cookie
- State-changing operations require Bearer token (not cookie) — CSRF-safe by design
- CORS: explicit allowedOrigins list, credentials mode required

### Security Headers (every response)
```
X-Frame-Options: DENY
X-Content-Type-Options: nosniff
X-XSS-Protection: 1; mode=block
Referrer-Policy: strict-origin-when-cross-origin
Content-Security-Policy: default-src 'self'
```

---

## Node Daemon Security

### Authentication
- Each node registers with a one-time token
- Token transmitted to API, stored as SHA-256 hash
- Every daemon→API request uses `Authorization: Bearer <node_token>`
- Node tokens are scoped to only node-specific endpoints

### Communication Security (MVP → Production path)
- **MVP**: API token over HTTPS (acceptable for private deployments)
- **Production**: Mutual TLS (mTLS)
  - API acts as CA, issues node certificates on registration
  - Node presents client certificate on every gRPC connection
  - API verifies certificate fingerprint matches registered node
  - Prevents rogue nodes from impersonating registered ones

### SFTP
- The daemon runs an SSH server (russh, ring crypto) on `TALEDAEMON_SFTP_PORT` (default 2022, 0 = off) that offers only the `sftp` subsystem. Shell, exec, PTY, agent and every kind of port forwarding are refused. The Ed25519 host key is created on first start in the data root (mode 0600); its fingerprint goes to the panel with the heartbeat (`nodes.metadata.sftp`) and is shown on the Files tab so users can check the first connection.
- Login: `<panel username>.<first 8 hex characters of the server ID>` with a public key (the signature is verified by the daemon first) or the user's SFTP password. The daemon forwards each attempt to `POST /api/v1/nodes/:id/sftp/auth` (node token, the node in the path must match it). The panel accepts only a key from `user_ssh_keys` (exact key, SHA256 fingerprint) or the bcrypt `users.sftp_password_hash`, never the account password; then the server must be on that node and unique by prefix, the account active, staff must meet the staff 2FA policy, and `server.files` must hold with the normal per-server rules (`HasServerPermission`). Every refusal looks the same. Failures count in Redis per account+node and per client address; ten within 15 minutes lock further attempts. Unauthenticated connections are closed after 60 s; at most 128 connections per node and 16 per address; a refusal takes 2 s.
- Session: every 60 s the daemon calls `POST /nodes/:id/sftp/session` with the user, server and the credential used (`key:<id>` or `password:<set time>`) and disconnects when the answer is no: key removed, password replaced or removed, permission lost, server deleted or moved, account disabled, staff 2FA required. When the panel cannot be reached the session continues.
- File access: the client sees the server directory as `/`; paths are normalised lexically (`..` stops at `/`), then resolved like the file API (canonical parent inside the root, the last component never followed when it is a symlink, `O_NOFOLLOW` on open). All path work runs with the server's fsuid/fsgid (`userfs`), so a link the server races in cannot reach anything the server could not. `readlink` and `symlink` are refused; setuid/setgid bits cannot be set; owner changes are ignored. `posix-rename@openssh.com` is supported (never replaces a directory).
- Audit: `server.sftp.login` (with method and client address), `auth.ssh_key.added`, `auth.ssh_key.removed`, `auth.sftp_password.set`, `auth.sftp_password.removed`.

### Process Isolation
- Done: each Hytale server process runs under its own UID/GID (`server_uid_base + n`, default from 2000000, recorded by a high-water mark so UIDs are not reused), no supplementary groups, `no_new_privs`, umask 007, an allowlisted environment and a private `TMPDIR`/`java.io.tmpdir` (`services/daemon/src/isolation.rs`, `process/hytale.rs`)
- Done: `/srv/taledaemon/servers/{server_id}/` belongs to that UID with mode 0700; `/srv/taledaemon` and `servers/` are 0711, everything else under the data root, the PKI dir and the config file are root-only, and the daemon runs with umask 077
- Done: the daemon's file work inside a server directory (file API, mod and world commands, backup reads, restore and import extraction, plugin scan) runs with the server's fsuid/fsgid (`services/daemon/src/userfs.rs`), so the kernel refuses any path a racing server redirects with symlinks
- Done: files root wrote (provisioning, upgrades) are handed to the server by an fd-based walk that never follows symlinks and skips foreign hard links
- Done: at most 4096 processes and threads per server UID (`RLIMIT_NPROC`), so a fork bomb cannot exhaust the node's PIDs; `tini` as PID 1 reaps orphans
- Done: leftover processes of a server UID are killed on stop, before start and before delete; a startup probe turns isolation off (or refuses, with `uid`) on file systems that ignore `chown`
- Done: `cgroups` v2 for CPU limits, and since v0.16 `memory.max` and `pids.max` per server (`services/daemon/src/process/cgroup.rs`)
- Done (v0.16): a seccomp filter on every server process, installed after `no_new_privs` right before exec and inherited by everything the server starts; denied calls fail with `EPERM`, `clone3` with `ENOSYS` so the C library falls back to `clone`, whose namespace flags the filter checks (`services/daemon/src/sandbox.rs`)
- Done (v0.16): nftables table `inet taledaemon_sandbox` in the daemon's network namespace: connections from server UIDs to the node's own addresses (everything routed through `lo`) are rejected except DNS, as is the cloud metadata address; established traffic and player connections are unaffected
- Open: a PID namespace or container per server (process list), filtering of LAN and Docker-host addresses (left to the host firewall)

---

## Data Security

### Secrets Management
- All secrets via environment variables
- No hardcoded secrets anywhere in code
- `.env` is gitignored
- Production: use secret manager (Vault, AWS Secrets Manager, etc.)

### Database
- Passwords: bcrypt hashed
- Refresh tokens: SHA-256 hashed
- Node tokens: SHA-256 hashed
- API keys: SHA-256 hashed
- TOTP secrets: encrypted at rest (AES-256-GCM, key `TOTP_ENC_KEY`, since migration 013)
- All connections use pgxpool with SSL in production

### Audit Trail
- All write operations (POST/PATCH/DELETE) logged to `activity_logs`
- Logs include: user_id, IP, action, timestamp, sanitized payload
- Passwords, tokens stripped from logged payloads
- Logs are append-only (no update/delete endpoints)

### Backup Storage
- Backups are Zip archives written by the daemon on the server's node (`/srv/taledaemon/backups/<server>/<backup>.zip`). They are served through the authenticated API (RBAC-checked); there is no public URL.
- **Off-site destinations** (OneDrive, Google Drive, Dropbox, S3-compatible, Backblaze B2, SFTP, WebDAV) are configured by admins/owners only. The node uploads with rclone to `<base path>/<server id>/<backup id>.zip`.
- **Credentials at rest:** tokens, keys and passwords are stored AES-256-GCM encrypted with `TOTP_ENC_KEY` (same envelope as `app_settings`). The API never returns them; the UI only sees a "stored" flag per secret. Request bodies with a `secrets` object are redacted in the audit log.
- **Credentials in transit:** the API sends the destination to the daemon in the request body of each backup operation (never in a URL). Protect the panel ↔ daemon link as described under *Node Daemon Security → Communication Security*; anyone who can read that traffic can read the destination credentials.
- **On the node:** rclone gets its config from a per-operation file (0600 in a 0700 directory below `/srv/taledaemon/backups/.rclone/`, removed afterwards; stale ones are swept). Secrets never appear on the rclone command line (`ps`); passwords are obscured through `rclone obscure -` on stdin. rclone is started without a shell, with `--` before positional arguments, under a timeout.
- **Option allowlist:** the API accepts only the options listed per provider; the daemon additionally refuses option keys that run commands or read local files (`ssh`, `*_command`, `*_file`, `config_*`, `type`) and values containing line breaks, and validates the base path (no `..`, no segment starting with `-`).
- **Token refresh:** rclone writes refreshed OAuth tokens (and the OneDrive drive it looked up) into the temporary config; the daemon returns only `token`, `drive_id` and `drive_type` changes, which the API re-encrypts.
- SFTP destinations do not pin the server's host key (rclone's default without `known_hosts_file`); use a host you reach over a trusted network or prefer another provider when that matters.
- Uploaded archives are not encrypted by TalePanel; rely on the provider's encryption at rest.

---

## Session Management

### Session Lifecycle
1. Login → creates session record in DB
2. Access token used for 15 minutes
3. After 15 minutes: client uses refresh token cookie → new access token
4. After 7 days: user must log in again
5. Logout: session revoked in DB + access token JTI blacklisted in Redis

### Concurrent Sessions
- Multiple sessions allowed per user (different devices)
- Admin can revoke individual sessions via `DELETE /auth/sessions/:id`
- Password change optionally revokes all sessions

### Inactive Session Cleanup
- DB: sessions more than 30 days past `expires_at` are deleted by a background job in the API (on start and every 6 h)
- Redis: blacklist entries auto-expire via TTL

---

## Threat Model

| Threat | Mitigation |
|---|---|
| Stolen access token | 15min TTL, JTI blacklist on logout |
| Stolen refresh cookie | httpOnly + Secure + SameSite=Strict |
| CSRF attack | SameSite=Strict cookie + Bearer token requirement |
| XSS → token theft | Access token not in localStorage, httpOnly cookie |
| Brute force login | Rate limit (10/min/IP) + bcrypt cost 12 |
| SQL injection | Parameterized queries throughout |
| Rogue daemon node | Node token authentication + future mTLS |
| Privilege escalation | RBAC at middleware + service layer (dual check) |
| Backup data exposure | Downloadable only through the RBAC-checked API; off-site destinations configured by admins only, credentials encrypted at rest and never returned |
| Log injection | Structured logging (zap), no string interpolation |
