# Upgrading TalePanel

## Standard upgrade (patch / minor releases)

From the panel host, in `/opt/talepanel/deploy/panel`:

```bash
git -C /opt/talepanel pull
docker compose pull
docker compose build api web
docker compose up -d
```

This works for all `0.9.x` → `0.9.y` and `0.x.*` → `0.x+1.*` jumps. Migrations run automatically when the Postgres container starts up the first time after the upgrade — the API's own `checkSchema` startup probe confirms they landed.

To upgrade the daemon on every gameserver host:

```bash
git -C /opt/taledaemon pull
cd /opt/taledaemon/deploy/daemon
docker compose build
docker compose up -d
```

## Major version upgrades

Major bumps (`v0.x` → `v1.x`, `v1.x` → `v2.x`) may include breaking changes. Before you upgrade:

1. Read the relevant section further down in this file (added per release).
2. Back up your Postgres database: `docker compose exec postgres pg_dump -U talepanel talepanel > backup-$(date +%F).sql`.
3. Upgrade on a staging host first if you run a production deployment.

---

## v0.9.0-beta → v0.10.0-beta

Run the installer's **Upgrade** mode (or `git pull` + `docker compose up -d --build` in `/opt/talepanel`). The API applies migrations 016–035 on start; nothing to run by hand.

Things that behave differently afterwards:

- **Hytale 0.6+ required.** Default commands were rewritten for the 0.6 syntax (`whitelist add/remove`, `give --quantity`, weather ids). Servers need Java 25.
- **Network mod:** update `talepanel-network` on every networked server. Handoff keys are now per server (config version 2), and the API rewrites each `network.json` on start.
- **Hytale account link** is opt-in per server (Settings → Launch Settings, admins only).
- **Stricter input:** world names `[A-Za-z0-9_-]{1,64}`, player names `[A-Za-z0-9_]{1,32}`. Console commands with control characters are rejected. Non-admin mod URLs must point at the CurseForge CDN.
- **Alerts:** global and node-level rules (CPU/RAM/disk, node offline, DDoS) are admin-only now. Existing global rules owned by non-admins stop firing.
- **Offline binaries** in `/srv/taledaemon/hytale-bin/` are copied per server instead of hardlinked, which costs about one `Assets.zip` of disk per server.

---

## v0.10.0-beta → v0.10.1-beta

Run the installer's **Upgrade** mode. It removes the unused MinIO containers; the `minio_data` volume stays and can be deleted with `docker volume rm panel_minio_data` once you are sure nothing else uses it.

---

## v0.10.1-beta → v0.11.0-beta

Run the installer's **Upgrade** mode on the panel **and on every node**. The new features need the new daemon, and the daemon image now includes rclone. Migrations 037–039 run automatically when the API starts.

- **Auto restart is now real.** The `auto_restart` setting always defaulted to on, but the daemon ignored it. After this upgrade, a crashed server is started again (5 s, 10 s, 20 s, up to 60 s; it gives up after 3 crashes in 10 minutes). Turn it off per server if you don't want that. Exit codes 8 and 11 and stops from the panel never trigger a restart.
- **Exit code 0 means stopped.** A server that shuts down on its own with code 0 (e.g. `stop` typed in the console) is now shown as stopped, not crashed.
- **CPU limit:** migration 038 resets the old default of 4 to 0 (unlimited). The limit was never enforced before, so nothing changes for running servers. In the default Docker install the daemon cannot write cgroups and only warns; see the [first server guide](https://talepanel.com/docs/start/first-server/).
- **Invitations:** newly accepted invitations grant the invited role's permissions on that server. Members who joined earlier keep the old behaviour (their global role) until you re-invite them or set their permissions.
- **Email alerts:** set up SMTP under Admin → Integrations. `SMTP_*` env vars still work as a fallback.
- **Backups:** the "Storage" field is gone. Off-site copies go to destinations you add under Backups → Destinations.

---

## v0.12.0-beta → v0.13.0

Run the installer's **Upgrade** mode on the panel **and on every node**. Migrations 042–047 run automatically when the API starts.

- **Game servers run under their own Linux user.** On first start, the new daemon converts every existing server: it creates a `tpsrv<uid>` user per server and gives it the server's directory (mode 0700). Big servers take a moment. If the data directory is on a file system that does not keep file owners, isolation stays off and the daemon logs why. `TALEDAEMON_SERVER_ISOLATION=off` keeps the old behaviour.
- **Hytale server updates are off until you turn them on.** After the upgrade the panel does not yet know which build each server runs; it learns it on the server's next install or update. Turn on automatic updates per server under **Schedules** (task type *Update*).
- **API keys** start empty. The unused `api_keys` table from the first migration is replaced (migration 047); nothing in it was ever used.
- **Version check:** the panel now shows its own version (`v0.13.0`) without `APP_VERSION`. If you set `APP_VERSION` yourself, remove it or keep it in sync, or the update notice compares against the wrong version.
- **Pre-releases:** from this release on, normal releases are not marked as pre-releases and have no `-beta` suffix.

---

## v0.13.0 → v0.14.0

Run the installer's **Upgrade** mode on the panel first, **then on every node**. Migration 048 runs automatically when the API starts.

- **Nodes require mutual TLS.** A v0.14 node refuses plaintext connections and exits if it cannot get its certificate from the panel. Panels from v0.12 on already use mTLS, so nothing changes for them. Only if a node must keep talking to a panel older than v0.12, set `TALEDAEMON_REQUIRE_MTLS=0` and `TALEDAEMON_ALLOW_LEGACY_BEARER=1` in the node's `.env` until that panel is updated.
- **Performance graphs** need the v0.14 daemon. Nodes that are not updated yet keep working, but their servers record no history; the graphs start filling from the moment a node runs v0.14.
- **Require 2FA for admins** is off after the upgrade. An owner can turn it on under Admin → Integrations once their own account has 2FA.
- **New-device sign-in emails** are on by default when SMTP is set up. The first sign-in of each account after the upgrade is not reported; users can turn the emails off in their notification settings.
- **Metric cleanup:** the API now deletes node and server metrics older than 8 days. On a panel that has run for a long time, the first cleanup right after the API starts removes a large number of old `node_metrics` rows at once.

---

## v0.14.0 → v0.15.0

Run the installer's **Upgrade** mode on the panel first, **then on every node**. Migrations 049 and 050 run automatically when the API starts.

- **Panel CA rotation** needs the v0.15 daemon on every node. Admin → Nodes → Node certificates lists nodes whose daemon cannot follow a rotation yet; rotate only when that list is empty. Nodes that are not updated keep working with their current certificate, which they renew on a restart within 30 days of expiry, as before.
- **Modtale** works without configuration. On a busy panel, `MODTALE_API_KEY` in the panel `.env` raises Modtale's limit of 60 requests per minute.
- Mods installed from CurseForge before v0.15 still show the source `manual`; new installs are recorded as `curseforge`.

---

## v0.15.0 → v0.16.0

Run the installer's **Upgrade** mode on the panel first, **then on every node**. No migration.

- **Server sandbox** is on by default (`TALEDAEMON_SERVER_SANDBOX=auto`) and needs nothing from you on a standard install: the daemon's `docker-compose.yml` already grants `NET_ADMIN`, which the network guard needs. If you run the daemon another way, give it `NET_ADMIN` (container) or run it as root (systemd), otherwise it logs that the network guard is not active. Admin → Nodes shows per node which layers are active; nodes still on an older daemon show "not reported".
- After the update, game servers can no longer connect to anything on their own node (the daemon's port, other servers, other services listening there). Plugins that talk to another server **on the same node** directly (e.g. a proxy or a cross-server chat over 127.0.0.1) need that server's public address instead, or `TALEDAEMON_SERVER_SANDBOX=off`. Connections to other machines and the internet are unchanged.
- **Memory limits** apply only where the daemon may manage cgroups (systemd with `Delegate=yes`, a container with a writable cgroup); in the default container nothing changes. Where they apply, a server is killed and reported as crashed if it uses more than its RAM limit plus half of it (at least 512 MiB more).
- The **DDoS rules** on the game ports now actually load on nodes with `NET_ADMIN`: more than 5000 UDP packets per second from one address, or 50000 in total, are dropped.

---

## v0.16.0 → v0.17.0

Run the installer's **Upgrade** mode on the panel. No migration, and nodes need no update: the new Config tab reads and writes files through the existing file routes.

- The **Config tab** writes the file as you see it in the form. Save while the server is stopped: Hytale reads its config at start, and a running server can write its own copy back when it stops.

---

## v0.17.0 → v0.18.0

Run the installer's **Upgrade** mode on the panel first, **then on every node**. The API applies migration 051 (`user_oidc_links`) on start. The nodes need the update for two security fixes: a node no longer accepts another node's certificate as an endorsement during CA rotation, and the server sandbox now refuses x32 system calls.

- The panel follows the browser language on the first visit, so German browsers now see the **German UI**. Switch it in the user menu (top right).
- **Single sign-on** is off until an owner sets it up in Admin → Integrations → Single sign-on. The provider's redirect URI is `https://<panel>/api/v1/auth/oidc/callback`, so the API must be reachable on the panel's own address, as in the standard install. Existing accounts are never linked by email: people connect their account once under Settings → Security → Single sign-on.
- The strict rate limit (30 per minute per IP) now covers only register, login, the 2FA step and SSO. Token refresh and the signed-in `/auth/*` routes use the general limit, so people behind one shared IP are no longer signed out.

---

## v0.18.0 → v0.18.1

Run the installer's **Upgrade** mode on the panel. No migration, and nodes need no update.

- New optional `API_RATE_LIMIT_PER_MIN` in the panel `.env`: the general API limit per client IP and minute, default 120 as before. Raise it when many people use the panel from one address (office, NAT). A value that is not a positive whole number stops the API at start.

---

## v0.18.1 → v0.19.0

Run the installer's **Upgrade** mode on the panel. The API applies migration 052 (`user_discord_links`) on start. Nodes need no update.

- New: a Discord bot, off until an owner sets it up in Admin → Integrations → Discord bot. It needs a Discord application of your own; the card lists the steps.
- Discord must reach the panel at `https://<panel>/api/v1/discord/interactions`, so the panel needs a public HTTPS address for the bot. Nothing else changes for panels without the bot.
- The bot token is encrypted with `TOTP_ENC_KEY`, like the SMTP and SSO settings.

---

## v0.19.0 → v0.20.0

Run the installer's **Upgrade** mode on the panel first, **then on every node**. The API applies migration 053 (`user_ssh_keys`, SFTP password columns) on start.

- Nodes now run an **SFTP server on port 2022**. The daemon's `docker-compose.yml` publishes it; open TCP 2022 in the node's firewall for the people who should upload files (or only for your own address). To keep SFTP off, set `TALEDAEMON_SFTP_PORT=0` in the daemon's `.env` and remove the SFTP line under `ports:` in its `docker-compose.yml`. Another port: set `TALEDAEMON_SFTP_PORT`, the compose file follows it.
- Nobody can sign in until they add an SSH key or create an SFTP password under Settings → Security; the account password does not work for SFTP. Each server's Files tab shows the address, username and host key fingerprint.
- SFTP uses the `server.files` permission, the same as the file manager: whoever may use the Files tab may use SFTP.
- The installer changes (`--lan` for home networks, "Install Both") concern new installs; a running install needs nothing. The menu numbers moved by one, because "Quick setup for a home network" is now entry 2.

---

## v0.20.0 → v1.0.0 (planned)

_Not released yet. Notes will appear here._

---

## Pre-0.9 (internal dev) → v0.9.0-beta

If you ran TalePanel from a dev clone before the first public release, two things changed:

### 1. Seed admin is gone

Migration `014_remove_seed_admin.sql` deletes `admin@talepanel.local`. Before upgrading, either note down your real admin credentials, or create a new admin:

```bash
docker compose run --rm api tale-cli admin create
```

### 2. TOTP secrets are re-encrypted

Migration `013_encrypt_totp.sql` clears any legacy plaintext TOTP secrets. Anyone who had 2FA set up must re-enrol after the upgrade (Settings → Security → Set up 2FA).

### 3. Daemon registration flow changed

The static `DAEMON_NODE_TOKEN` + `DAEMON_NODE_ID` env pair is no longer accepted in production. Re-run `scripts/install.sh --mode daemon` against the panel's new enrollment endpoint (`POST /api/v1/nodes/enroll`).

---

## Rollback

Rolling forward is preferred. If you have to roll back:

1. Restore Postgres from the pre-upgrade dump.
2. `git -C /opt/talepanel checkout <previous-tag>`.
3. `cd /opt/talepanel/deploy/panel && docker compose build api web && docker compose up -d`.

TalePanel does **not** generate down-migrations. Rollback relies on a database restore.
