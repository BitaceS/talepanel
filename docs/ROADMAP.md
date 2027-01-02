# TalePanel Roadmap

_Last updated: 2027-01-02, after v0.20.0._

What is planned for TalePanel, in order of priority. This is a plan and not a promise: there are no dates, and the order can change with your feedback. Want something sooner, or something that is missing? Open a [feature request](https://github.com/BitaceS/talepanel/issues/new/choose) or tell us on [Discord](https://discord.gg/6N8WNrW5WJ).

Effort is a rough estimate for one developer: **S** up to 1 day, **M** 2–5 days, **L** 1–3 weeks, **XL** more.

## Now: dependable on real servers

| Item | Why | Effort |
|---|---|---|
| **Tests with real Hytale servers** | The automated tests use simulated servers. Sandbox, updates, mods and SFTP need a documented run with the real server on a real node. | M |
| **Installer tests on fresh machines** | Ubuntu, Debian, Rocky and Alma, both with a public address (Let's Encrypt) and with `--lan`. | M |
| **Disk quota per server** | Uploads through the file manager and SFTP have no limit yet, so one server can fill the disk of its node. | M |
| **Backup of the panel itself** | Server backups exist, but the panel's own database and keys must be saved by hand today. Goal: one command to back up and one to restore. | M |

## Next: less work for server owners

| Item | Why | Effort |
|---|---|---|
| **Mod update notices** | Show when a mod from CurseForge or Modtale has a newer version, and update it after a backup. | M |
| **Modpacks in templates** | Templates carry RAM, flags and settings today. They should also carry a mod list and config files. | M |
| **Copy a server** | Duplicate a server with its world and mods, for example to test an update first. | M |
| **Import an existing server** | A guided way to bring in a server that ran without a panel, instead of uploading files by hand. | M |
| **Crash help** | Keep the last log lines of a crash and point to the likely cause, such as a broken mod or too little memory. | M |
| **Alerts through the Discord bot** | Alerts use a webhook today. The bot could send them to a chosen channel. | S |
| **Separate SFTP permission** | SFTP follows the file permission today. Owners should be able to grant one without the other. | S |

## Later: larger steps

| Item | Why | Effort |
|---|---|---|
| **Container per server** (isolation, step 3) | Servers have their own Linux user, system call filter and network rules, but share the kernel and can see each other's processes. | L |
| **Public status page** | An optional page per server with status, player count and address, without a login. | M |
| **Single sign-on, part 2** | More than one provider, disconnecting in the settings, and roles from provider groups. | M |
| **Passkeys** | Sign in without a password, as an alternative to codes from an app. | M |
| **Metrics for Prometheus** | For people who already use Grafana. | S |
| **Admin API keys** | Create users and servers from scripts. Today's keys cover existing servers only. | M |
| **More languages** | Spanish and Portuguese first. Translations are welcome. | M |
| **Hooks for hosting providers** | Connect a billing system. Only if hosting providers ask for it, and open source like the rest. | XL |

## Ongoing

- More automated tests, especially for the admin pages and the API.
- Security fixes come before features. Known gaps are listed openly in [`SECURITY.md`](../SECURITY.md).
- Compatibility with new Hytale versions.

## Towards 1.0

Version 1.0 is ready when:

- everything under **Now** is done,
- upgrades from older versions are tested for every release,
- the panel has run on real servers for a while without serious bugs.

## Not planned

- **A paid or "enterprise" edition.** TalePanel stays AGPL-3.0 and free.
- **Support for other games.** TalePanel does Hytale only.
- **Generating Hytale worlds in the panel.** The server generates them, the panel manages them.

---

## Done

Details for every version are in the [changelog](../CHANGELOG.md).

| Item | Since |
|---|---|
| Auth: JWT + rotating refresh tokens, TOTP 2FA (encrypted at rest), RBAC (owner > admin > moderator > user), per-server members and invitations, audit log, rate limiting, no seed account | ≤ v0.9 |
| Servers: create / start / stop / restart / kill, live console and logs (polling), files, worlds, players (kick, ban, whitelist, op) | ≤ v0.9 |
| Multi-node with one-time enrollment tokens | ≤ v0.9 |
| Mod upload + CurseForge browser | ≤ v0.10 |
| Hytale 0.6 compatibility, launch flags, Release / Pre-release builds, Hytale account link (OAuth device flow), network mod with `/play` handoff | v0.10 |
| Injection-hardening pass (SSRF, path confinement, console input, zip-slip) | v0.10 |
| Quick setup (`install.sh --quick`) + browser setup wizard | v0.11 |
| Off-site backups via rclone (OneDrive, Google Drive, Dropbox, S3, B2, SFTP, WebDAV), auto restart, CPU limit (cgroup v2), SMTP in the panel | v0.11 |
| Encrypted backups (ChaCha20-Poly1305) with key rotation, mutual TLS panel ↔ node | v0.12 |
| Game theme, real dashboard data, self-hosted fonts/icons, SSE console, schedules, templates, 2FA recovery codes, per-server Linux user, Hytale server updates, API keys | v0.13 |
| mTLS required by default, 2FA required for admins (optional), new-device sign-in emails, performance graphs per server, slide-in sidebar on phones, changeable update channel, API key shown in the activity log | v0.14 |
| Modtale as a second mod source, panel CA rotation without downtime, certificate renewal while running | v0.15 |
| Server sandbox (seccomp filter, network guard, memory and task limits, isolation status per node), working DDoS rules on the game ports | v0.16 |
| Config editor with forms (Config tab: form built from the file, Raw JSON view, JSON validated before saving) | v0.17 |
| German UI, single sign-on with OpenID Connect, Playwright end-to-end tests in CI, separate rate-limit buckets | v0.18 |
| Configurable general API rate limit (`API_RATE_LIMIT_PER_MIN`), corrected SSO admin hint | v0.18.1 |
| Discord bot: `/status` and a live status message for chosen servers, `/server start/stop/restart/status` for linked accounts | v0.19 |
| SFTP per server: SSH keys or a generated SFTP password, every login checked by the panel, sessions closed when access is withdrawn | v0.20 |
| Installer: home network setup (`--lan`) for machines behind a home router, working "Install Both", clear advice when the panel address is unreachable | v0.20 |
