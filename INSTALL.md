# Installing TalePanel

This is the reference for self-hosted installs. For a quick start, see the install section of `README.md`.

## Quick setup (beginners)

For one server that runs both the panel and your Hytale servers. You need a fresh Linux server (see the operating systems below) with at least 2 vCPU, 6 GB RAM and 50 GB disk, and these ports open in your provider's firewall: TCP 80 and 443 (panel and certificate), UDP and TCP 5520 and up (players).

```bash
sudo bash <(curl -fsSL https://raw.githubusercontent.com/BitaceS/talepanel/main/scripts/install.sh) --quick
```

What it does, without asking anything:

- installs Docker if needed and sets up the panel and the game server agent on this machine,
- builds an `sslip.io` hostname from the server's public IP (for example `203-0-113-7.sslip.io`) and gets a real Let's Encrypt certificate for it,
- prints a link and a one-time setup code at the end:

```
    1. Open this address:
         https://203-0-113-7.sslip.io/setup
    2. Enter this one-time setup code:
         ABCD-EFGH-JKLM
```

Open the link, type the code, create your admin account and, if you like, your first Hytale server. The code works only until the first account exists. If you lose it before that, run the installer again; it prints a new one.

Notes:

- Have a domain? Point it at the server and add `--domain panel.example.com`.
- If the public IP cannot be detected, the installer stops and asks you to rerun with `--domain`.
- **At home behind a router?** Use `--quick --lan` instead: it uses the machine's LAN address and needs no open ports. See [the home network guide](https://talepanel.com/docs/start/home-network/).
- The installer waits up to three minutes for the panel's address to work. If it does not, it stops before setting up the game server node and says what to check; run it again afterwards.
- Running the script without `--quick` shows a menu; **Quick setup** is the first entry. Piped into bash without a terminal (`curl ... | sudo bash`), it runs the quick setup automatically.

## Hardware

| Role | CPU | RAM | Disk | Network |
|---|---|---|---|---|
| Panel host | 1 vCPU | 2 GB | 20 GB | Public IP + domain |
| Daemon host (per) | 2 vCPU | 4 GB baseline + per-server overhead | 50 GB+ | Public IP, ports 5520–5600 open |

The panel and daemon **should** run on separate hosts — the panel is the control plane and only receives light web traffic; the daemon hosts carry real gameserver load. One daemon can manage up to 10 servers by default (configurable via `--max-servers` in the enrollment body).

### Only have one server? Run both on the same host.

If you don't have separate machines for the panel and daemon yet, you can run them side-by-side on a single host. Use enough hardware to cover both roles — at least **2 vCPU / 6 GB RAM / 50 GB disk**, plus the gameserver port range open. The interactive installer offers a "both" option, or run it non-interactively:

```bash
sudo bash <(curl -fsSL https://raw.githubusercontent.com/BitaceS/talepanel/main/scripts/install.sh) --mode both \
  --domain panel.example.com \
  --admin-email you@example.com \
  --admin-username your-handle \
  --admin-password 'Correct-Horse-Battery-4!' \
  --yes
```

The installer auto-enrolls the local daemon against the panel it just installed, so you skip the manual enrollment-token step. You can add additional daemon hosts later — when load grows past what one box can handle, just install in `--mode daemon` on the new host and the cluster scales horizontally.

## Supported operating systems

- Ubuntu 22.04 LTS, 24.04 LTS
- Debian 12 (Bookworm)
- Rocky Linux 9, AlmaLinux 9, RHEL 9

The installers refuse to run on anything else. Patches for other distros are welcome.

## Panel host

### 1. DNS

Point an A/AAAA record for your chosen domain (e.g. `panel.example.com`) at the panel host's public IP. Caddy needs this to request a Let's Encrypt certificate during install.

**Don't have a domain?** Pass `--ip-only` (or leave the prompt blank) and the installer auto-generates an `sslip.io` hostname from the server's public IP — e.g. `203-0-113-42.sslip.io`. Let's Encrypt still issues a valid cert for it, so the panel works over real HTTPS. You can point a proper domain at it later by editing `deploy/panel/.env` and `deploy/panel/Caddyfile`, then `docker compose restart caddy`.

**Home network?** Pass `--lan` (or pick "Home network" at the prompt) to use the machine's LAN IP with a self-signed certificate. See [Install at home](https://talepanel.com/docs/start/home-network/).

### 2. Ports

Open TCP 80 and 443 to the internet (needed for Let's Encrypt HTTP-01 challenge and the panel itself).

Do **not** expose:
- Postgres (5432) — stays on the internal Docker network
- Redis (6379) — same
- API (8080) — proxied through Caddy, not directly reachable
- Web (3000) — same

### 3. Install

```bash
sudo bash <(curl -fsSL https://raw.githubusercontent.com/BitaceS/talepanel/main/scripts/install.sh)
```

The script is interactive by default and asks what you want to install (panel / daemon / both). For an unattended panel install:

```bash
sudo bash install.sh --mode panel \
  --domain panel.example.com \
  --admin-email you@example.com \
  --admin-username your-handle \
  --admin-password 'Correct-Horse-Battery-4!' \
  --yes
```

Or the IP-only variant — same command, no DNS required:

```bash
sudo bash install.sh --mode panel \
  --ip-only \
  --admin-email you@example.com \
  --admin-username your-handle \
  --admin-password 'Correct-Horse-Battery-4!' \
  --yes
```

The admin password must be at least 12 characters with one digit and one non-alphanumeric symbol. This matches the policy the API enforces for owner/admin accounts.

### 4. After install

- Visit `https://<your-domain>` — first request may take 30 seconds while Caddy issues the TLS certificate.
- Log in with the admin credentials you supplied.
- Enable 2FA (Settings → Security) immediately for the owner account.

## Daemon host

### 1. Ports

Open:
- TCP 8444 inbound from the panel host only (control plane).
- TCP 2022 inbound for SFTP, from where your users upload files (set `TALEDAEMON_SFTP_PORT=0` to turn SFTP off).
- TCP/UDP 5520-5600 inbound from the internet (gameserver traffic; adjust range if you expect > 80 concurrent servers).

### 2. Enrollment token

In the panel: **Nodes → Add Node**. Provide a display name and capacity limits; you receive a one-shot token with a 15-minute TTL. Copy it now — you will not see it again.

### 3. Install

```bash
sudo bash <(curl -fsSL https://raw.githubusercontent.com/BitaceS/talepanel/main/scripts/install.sh) --mode daemon \
  --panel-url https://panel.example.com \
  --enrollment-token '<paste-token-here>'
```

Repeat for each additional daemon host.

### 4. After install

The panel's Nodes page shows the new daemon as **online** within 30 seconds. If it stays offline, check `docker compose logs -f daemon` on the daemon host — the most common cause is a firewall blocking either direction of the control plane.

## Troubleshooting

### The panel address opens my router, or the installer cannot open it

The machine is behind a router and the address points to your public IP. Run the installer again with `--quick --lan`; see [Install at home](https://talepanel.com/docs/start/home-network/).

### The script fails at `curl https://get.docker.com | sh`

Manually install Docker following <https://docs.docker.com/engine/install>, then re-run the installer. The installer skips Docker setup if both `docker` and `docker compose version` already work.

### Let's Encrypt certificate issuance fails

- Confirm DNS propagation: `dig +short panel.example.com` returns your panel IP.
- Confirm port 80 is reachable from the public internet (not only from your own network).
- Check Caddy logs: `docker compose logs caddy`.

### API refuses to start with `TOTP_ENC_KEY is required`

You ran the installer with a pre-existing `.env` that is missing `TOTP_ENC_KEY`, or the placeholder was not substituted. Delete the `.env` and re-run the installer, or add the key manually:

```bash
echo "TOTP_ENC_KEY=$(openssl rand -hex 32)" >> /opt/talepanel/deploy/panel/.env
docker compose restart api
```

### Daemon enrollment returns 404

The token was already redeemed or has expired. Generate a new one in the panel.

### Daemon enrollment returns 503 / "static-token node registration is disabled"

You are hitting the legacy endpoint by mistake. Use `/api/v1/nodes/enroll` (the redeem endpoint), not `/api/v1/nodes/:id/register`. The installer uses the correct one automatically; if you script manual enrollment, copy the installer's `curl` invocation.
