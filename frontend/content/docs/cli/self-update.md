---
title: Self-update
lede: "Upgrade the NextDeploy CLI in place, check its checksum, pin a version, keep the VPS daemon in step, and what to do when you upgrade to this release."
status: ready
sourceRef: cli/cmd/update.go, cli/cmd/upgrade_daemon.go
related:
  - title: Installation
    href: /docs/getting-started/installation
  - title: CLI Reference
    href: /docs/cli/reference
  - title: VPS Daemon
    href: /docs/vps/daemon
---

## Upgrading the CLI (`nextdeploy update`)

`nextdeploy update` needs nothing else installed. It checks GitHub Releases, downloads the binary for your OS and architecture, verifies its checksum, and swaps it in with an atomic POSIX rename:

```bash
# Upgrade CLI to the latest stable release
nextdeploy update

# Verify the newly active version and build commit
nextdeploy version
```

### What it does
1. Checks for a release: queries `https://api.github.com/repos/aynaash/NextDeploy/releases/latest`.
2. Picks the platform: detects the host operating system (`darwin`, `linux`, `windows`) and architecture (`arm64`, `amd64`).
3. Verifies the checksum: downloads `checksums.txt` and computes the SHA-256 hash of the archive. If the hashes don't match, the update stops and nothing on disk changes.
4. Swaps the binary: writes the new executable to a temporary file (`nextdeploy.tmp`) next to the current binary and calls `os.Rename()`. On POSIX systems the rename is atomic, so it's safe even while the CLI is running.

---

## Pinning a version

To install a specific release tag (for example `v1.3.0`) in CI/CD or on your machine, download the release archive from GitHub Releases or pass a versioned tag to the installer:

```bash
# Install a pinned release via GitHub Releases + checksum verification
curl -fsSL https://github.com/aynaash/NextDeploy/releases/download/v1.3.0/checksums.txt -o checksums.txt
```

---

## Upgrading the VPS daemon (`nextdeploy upgrade-daemon`)

On a Linux VPS target, the `nextdeployd` daemon on the server should be as new as your CLI: a command a daemon doesn't know yet (for example the `stage` and `activate` steps `ship --all` uses) is reported with this command as the fix. Run `upgrade-daemon` from your own machine:

```bash
# The only server in nextdeploy.yml
nextdeploy upgrade-daemon

# With several servers: one, or all of them one at a time
nextdeploy upgrade-daemon --server web-02
nextdeploy upgrade-daemon --all
```

### How the daemon upgrade works
1. The CLI looks up the latest release on GitHub and downloads its `nextdeployd` `linux_amd64` archive.
2. It checks the archive against the release's `checksums.txt`, the same check `nextdeploy update` makes. A mismatch stops the upgrade.
3. It uploads the binary over SFTP, moves it to `/usr/local/bin/nextdeployd` and runs `systemctl restart nextdeployd`.
4. It runs `nextdeployd version` on the server and fails unless that reports the new release.

Your running Next.js processes and Caddy are not restarted, so users see no downtime. The restart is immediate, so don't run `upgrade-daemon` while a deploy to that server is in progress. With `--all` the download happens once, and the first server that fails stops the run; the servers after it aren't touched.

### Automatic daemon updates

The daemon also updates itself: 5 minutes after it starts and every 6 hours after that, and in the background whenever you ship. When it finds a newer release, it installs the binary but doesn't restart right away. It waits until no deploy or rollback holds a lock, then restarts into the new version, so a ship that triggered the check, or any deploy that's running, finishes first. A command that arrives in the few seconds between that point and the restart is refused with:

```text
nextdeployd is restarting into an update it just installed; retry in a few seconds
```

Run it again. Older daemons restarted the moment an update was installed, which could kill a deploy halfway through switching releases.

---

## Upgrading to this release

What changes on a VPS when you move to the release with several-server support:

- **`--server` is required with several servers.** If `servers:` in `nextdeploy.yml` lists more than one, `ship`, `rollback`, `status`, `logs`, `logs traffic`, `secrets`, `security check`, `destroy`, `upgrade-daemon` and `prepare` stop and list your servers instead of using the first one. Pass `--server <name>`, or `--all` where it's offered. See [Choosing a server](/docs/cli/reference#choosing-a-server-vps).
- **The WAF now loads its rules, in `detect` mode.** Earlier releases ran Coraza with no rules, so it blocked nothing. Your next ship loads the OWASP Core Rule Set with `app.waf.mode: detect`: attacks are logged to `/var/log/caddy/audit.log` and still served. Read that log for a while; when only attacks show up there, set `app.waf.mode: block` and ship again. See [The WAF](/docs/vps/caddy#the-waf).
- **The first ship pins the Server Actions key, and changes the action IDs once.** Ship generates `NEXT_SERVER_ACTIONS_ENCRYPTION_KEY`, stores it in the app's secrets on the server and builds with it. That first build still gets new action IDs, so pages opened before it need a reload before their forms work. From then on the IDs only change when the code does. To use your own key, generate one with `openssl rand -base64 32` and set it before that ship with `nextdeploy secrets set NEXT_SERVER_ACTIONS_ENCRYPTION_KEY=<key>`. See [The Server Actions key](/docs/vps/several-servers#the-server-actions-key).
- **Re-run `nextdeploy prepare`** (`--all` with several servers). It picks up the fixes that live in the server's setup: the Cloudflare lockdown of ports 80/443 when `app.behind_cloudflare: true`, fail2ban jails that read Caddy's logs on Ubuntu 24.04 (they never banned anyone there before) and `nftables` for firewall bans, and Caddy rebuilt with the Cloudflare DNS module that `ssl_config.dns_provider: cloudflare` needs. If `/_next/static` files answer `403`, restart Caddy once (`sudo systemctl restart caddy`); see [Troubleshooting](/docs/reference/troubleshooting).
- **Upgrade the daemon** with `nextdeploy upgrade-daemon` (or `--all`) if it hasn't updated itself yet. `ship --all`, `secrets --all` checksums and the Server Actions key check need the new daemon.

---

## Fresh install with the curl script

For a machine or CI runner that doesn't have NextDeploy yet:

```bash
# Standard install (installs to /usr/local/bin or ~/.nextdeploy/bin)
curl -fsSL https://nextdeploy.org/install.sh | bash

# Non-root installation
curl -fsSL https://nextdeploy.org/install.sh | INSTALL_DIR=$HOME/.local/bin bash
```

---

## Homebrew

If you installed NextDeploy with Homebrew:

```bash
brew update
brew upgrade nextdeploy
```

Check the installed version:
```bash
nextdeploy --version
```
