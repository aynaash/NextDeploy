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
3. Verifies the checksum: downloads the release's `checksums.txt` first, then the archive, and compares the archive's SHA-256 hash with its line in that file. If `checksums.txt` can't be downloaded, has no line for the archive, or the hashes don't match, the update stops and nothing on disk changes:

   ```text
   [verification] refusing to install a release that did not verify against checksums.txt: checksums.txt could not be downloaded for v1.3.0: HTTP 404
   ```

   Before it trusts any hash in `checksums.txt`, it checks the file's minisign signature (`checksums.txt.minisig`) against the NextDeploy release key built into the binary. Anyone who can edit a release can replace both the archive and `checksums.txt`, but not re-sign it. A signature that doesn't verify stops the update, and so does a missing one on any release from v2.2.0 on. Releases before v2.2.0 were never signed: installing one prints a warning and checks the hash only. The key and how to check a download by hand are in [SECURITY.md](https://github.com/aynaash/NextDeploy/blob/main/SECURITY.md#verifying-releases).

   Earlier versions installed the archive unchecked when `checksums.txt` was missing. Every NextDeploy release publishes `checksums.txt`, so this only fails when GitHub can't be reached or a download was tampered with. Try again later. The daemon's own updates fail the same way; it logs the error and tries again at its next check.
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
1. The CLI looks up the latest release on GitHub and asks the server for its architecture (`uname -m`). `x86_64` gets the `linux_amd64` archive and `aarch64` (Graviton, Ampere, Raspberry Pi 64-bit) gets `linux_arm64`. Any other architecture stops the upgrade with an error that names it.
2. It checks the archive against the release's signed `checksums.txt`, the same check `nextdeploy update` makes. A mismatch, or a release with no `checksums.txt` entry for the archive, stops the upgrade.
3. It uploads the binary over SFTP and moves it to `/usr/local/bin/nextdeployd`. The running daemon keeps going.
4. It runs `nextdeployd restart` on the server. The daemon refuses new commands (with `nextdeployd is restarting; retry in a few seconds`), waits until no deploy, rollback or destroy is running, then restarts into the new binary. If a deploy is still running after 5 minutes, nothing is restarted, commands are accepted again and the run fails; run `upgrade-daemon` again once the deploy has finished.
5. It runs `nextdeployd version` on the server and fails unless that reports the new release.

Your running Next.js processes and Caddy are not restarted, so users see no downtime, and a deploy that's running finishes first. A daemon older than this release has no `restart` command; the CLI then checks the server every 5 seconds until no `nextdeployd ship`, `rollback` or other deploy command is running (for up to 5 minutes) and only then runs `systemctl restart nextdeployd`. With `--all` each archive is downloaded once, even if your servers mix x86_64 and arm64, and the first server that fails stops the run; the servers after it aren't touched.

### Automatic daemon updates

The daemon also updates itself: 5 minutes after it starts and every 6 hours after that, and in the background whenever you ship. Like `nextdeploy update`, it installs nothing that doesn't verify against the release's `checksums.txt`; a failed check is logged and retried at the next one. When it finds a newer release, it installs the binary but doesn't restart right away. It stops accepting deploys, rollbacks, destroys, `stop` and secret changes, waits for the ones already running to finish, then restarts into the new version, so a ship that triggered the check, or any deploy that's running, finishes first. A command that arrives while it waits is refused with:

```text
nextdeployd is restarting into an update it just installed; retry in a few seconds
```

Run it again once the running deploy has finished. If a deploy is still running after 5 minutes, the daemon gives up on the restart, accepts commands again and logs `run: sudo systemctl restart nextdeployd`; it keeps running the old version until it's restarted (or until `nextdeploy upgrade-daemon`). Older daemons restarted the moment an update was installed, which could kill a deploy halfway through switching releases.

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
