# r/selfhosted – Post-Entwurf

## Hinweise (Deutsch)

- **Stand:** v0.20.0 (2027-01-02). Erst posten, wenn Release und Website live sind.
- **Wann:** Samstag oder Sonntag, ca. 14–16 Uhr deutscher Zeit. Der nächste Post erst wieder zu v1.0, mit neuem Text.
- **Regeln zuerst lesen** (Sidebar, angepinnte Posts): Sammelthread für neue Projekte, feste Wochentage, Pflicht-Flair, Angaben zu KI-Nutzung. Was dort steht, gilt vor diesem Dokument.
- **Ehrlich als Entwickler auftreten.** Der Text sagt das im ersten Satz; nicht streichen.
- **Bilder:** `docs/images/classic-dashboard.png`, `server-console.png`, `create-from-template.png`.
- **In den ersten 2–3 Stunden auf Kommentare antworten.** Vorlagen stehen unten.
- `<…>` vor dem Posten durch einen eigenen Satz ersetzen. Nicht um Upvotes oder Sterne bitten.

---

## Title

```
I built TalePanel, a free, open-source panel for self-hosting Hytale servers (AGPL-3.0, now works behind a home router)
```

## Body

```markdown
Hi, I'm the developer of TalePanel. It's a web panel for running Hytale servers on your own hardware. It's free, AGPL-3.0, and there is no paid edition.

<One sentence in your own words: why you started it.>

Version 0.20 is out, and the part that fits here best came from a user's email: they wanted a server for their family, but their OPNsense router already used port 443 and the installer couldn't cope. There is now a home network mode. It uses the machine's LAN address, needs no domain, and the panel needs no open ports.

**What it does**

- Create, start, stop and update Hytale servers, with a live console, worlds, players and a file manager
- Mods from CurseForge or Modtale, or your own files
- SFTP per server (new), with SSH keys or a generated password
- Scheduled, encrypted backups, optionally to S3, B2, OneDrive, Google Drive, SFTP or Nextcloud
- Access per server for friends, 2FA, OIDC single sign-on, audit log
- Several machines from one panel, connected over mutual TLS

**Install**

One Linux machine (Ubuntu 22.04/24.04, Debian 12, Rocky/Alma 9) with 2 CPU cores and 6 GB RAM.

At home, behind a router:

    sudo bash <(curl -fsSL https://raw.githubusercontent.com/BitaceS/talepanel/main/scripts/install.sh) --quick --lan

On a VPS, with a Let's Encrypt certificate and no domain needed:

    sudo bash <(curl -fsSL https://raw.githubusercontent.com/BitaceS/talepanel/main/scripts/install.sh) --quick

The script is in the repo if you'd rather read it first, and there is a Docker demo with simulated servers in `examples/demo`.

**What you should know before trying it**

- It's a young project, below 1.0, with a small user base.
- Each server runs under its own Linux user in a sandbox, but not in its own container. I wouldn't host strangers' plugins next to each other on one node.
- There is no disk quota for uploads yet.
- In home network mode the browser shows a certificate warning, because the panel signs its own certificate.
- It only does Hytale. If you already run Pterodactyl or Pelican for other games, a Hytale egg there may suit you better.

**Stack:** Go API, Rust node agent, Nuxt web UI, Postgres, Redis, Caddy.

Home network guide: https://talepanel.com/docs/start/home-network/
Code: https://github.com/BitaceS/talepanel

If you run game servers at home: what would stop you from using this, and what is missing?
```

---

## Antworten auf erwartbare Kommentare (Englisch, zum Anpassen)

**„curl | bash, really?“**
> Fair point. The script is in the repo (`scripts/install.sh`), so you can download and read it first. Running it with `--check` only tests OS, Docker, ports and network, and changes nothing.

**„Why not just use Pterodactyl/Pelican with the Hytale egg?“**
> That works, and if you already run one of them for other games it's probably the right call. They also give each server its own container, which TalePanel doesn't. TalePanel only does Hytale, so worlds, mods, players, server updates and the Hytale account link are built into the UI. Comparison: https://talepanel.com/docs/reference/pterodactyl-vs-talepanel/

**„Why AGPL?“**
> So that a hosted, modified version stays open. Anyone can run it for free, including commercial hosters.

**„Does it phone home?“**
> There is no telemetry and nothing is sent to me. The panel asks GitHub whether a newer release exists, and it talks to Hytale's own services, plus Modtale, CurseForge, Discord, your mail server or your backup storage if you use them. The installer asks api.ipify.org for your public IP. The Hytale server has its own crash reporting; you can turn that off per server with the `--disable-sentry` launch flag in the panel.

**„Is it secure enough to give friends access?“**
> You give access per server and per role, and 2FA can be required for admins. Servers on one node are separated by Linux user, system call filter and network rules, but they share a kernel. The open gaps are listed here: https://talepanel.com/docs/reference/security/

**„Was this written with AI?“**
> <Answer truthfully in your own words. The pull requests on GitHub show that Claude Code was used, so say so and explain how you review and test the changes.>

**„Has this been tested with real Hytale servers?“**
> <Answer with what you have really run yourself. The newest features, such as SFTP and the sandbox, were tested mainly with simulated servers.>
