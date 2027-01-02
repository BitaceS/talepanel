# r/Hytale / r/HytaleInfo – Post-Entwurf

## Hinweise (Deutsch)

- **Stand:** v0.20.0 (2027-01-02). Erst posten, wenn Release und Website live sind, und nicht am selben Tag wie r/selfhosted.
- **Erst fragen:** Wenn die Regeln Werbung für eigene Tools nicht klar erlauben, vorher die Moderatoren anschreiben (Text unten). Ohne Erlaubnis nicht posten.
- **r/HytaleServers ist für Spielserver-Werbung** – dort TalePanel nicht posten.
- **Nichts andeuten, was offiziell aussieht** (kein Hytale-Logo, nicht „official panel“). Quelle: https://hytale.com/community-guidelines
- **Ein Video von 30–60 Sekunden ist hier wichtiger als der Text:** Server anlegen → starten → im Spiel verbinden.
- **Variante A** = Vorstellung, **Variante B** = Hilfe nach einem Hytale-Update, **Variante C** = kurz für fremde Discords (nur Showcase-Kanäle).
- Platzhalter `<…>` ersetzen.

## Nachricht an die Moderatoren

```
Hi! I'm the developer of TalePanel, a free, open-source (AGPL-3.0) panel for hosting your own Hytale server. There is no paid version. Would a post introducing it be okay here, and if so, with which flair?
```

---

## Variante A – Vorstellung

### Title

```
I made a free, open-source panel for hosting your own Hytale server, at home or on a VPS
```

### Body

```markdown
Hi all! I'm the developer of TalePanel. It lets you run your own Hytale server from the browser instead of the command line. It's free and open source, and there is no paid version.

[VIDEO: create a server in the panel → join it in Hytale]

**What you can do with it**

- Create a server from a template, start and stop it, and use the live console
- Install mods from CurseForge or Modtale, or upload your own
- Switch worlds, and kick, ban, whitelist or op players
- Update the server when a new Hytale build is out, with a player warning and a backup first
- Upload big worlds with FileZilla or WinSCP (new in v0.20)
- Give friends access to just one server
- Let people check in Discord whether the server is up

**Hosting at home?** New in v0.20: a setup for machines behind a normal home router. Family in the same house can join right away. For friends outside, you forward one port. Guide: https://talepanel.com/docs/start/home-network/

**What you need:** a Linux machine or VPS (Ubuntu, Debian, Rocky or Alma) with 2 CPU cores and 6 GB RAM. One command installs it, and you finish the setup in your browser.

**Good to know:** it's a young project, still below version 1.0. It doesn't run on Windows. If you want one server and nobody else needs access, running the Hytale server directly is simpler.

Website: https://talepanel.com
Code: https://github.com/BitaceS/talepanel
Help: https://discord.gg/6N8WNrW5WJ

How do you run your server right now, and what annoys you most about it?

TalePanel is a community project and is not affiliated with Hypixel Studios.
```

---

## Variante B – Nach einem Hytale-Update (Hilfe zuerst)

### Title

```
Server owners: what Update <N> changes for your Hytale server, and a checklist for updating
```

### Body

```markdown
Update <N> is out. A few things matter if you host a server:

- <server-relevant change 1, with source link>
- <server-relevant change 2>
- Players on the new version can't join servers on the old one, so update your server soon after the client update.

**Checklist that works for any setup**

1. Back up the world first (and check the backup actually contains the world folder).
2. Check each mod/plugin for a build that supports Update <N>; disable the ones that don't.
3. Update the server files to the new build, start it, watch the console for plugin errors.
4. Join and test before you announce it.

If you use TalePanel (free, open-source panel I'm building): back up from the Backups tab, disable mods per server in the Mods tab, and pick the new build for the server. Or schedule the update: players get a warning, a backup is made first, and the server comes back by itself.

Sources: <official patch notes link>
```

**Hinweis:** Variante B nur mit echten, verlinkten Patchnotes schreiben. Der TalePanel-Absatz bleibt kurz – der Post muss auch ohne ihn nützlich sein.

---

## Variante C – Kurz, für Hytale-Discords

```markdown
**TalePanel v0.20** – a free, open-source panel I'm building for hosting your own Hytale server.
• Live console, mods (CurseForge, Modtale), worlds, players, backups, server updates
• New: home network setup behind a normal router, and SFTP for big worlds
• Linux, one-command install, no paid version
Still below 1.0, feedback is welcome.
<https://talepanel.com> · <https://github.com/BitaceS/talepanel>
```
