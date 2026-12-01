---
title: Self-update
lede: "Upgrade the NextDeploy CLI in place, check its checksum, pin a version, and keep the VPS daemon in step."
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

On a Linux VPS target, the `nextdeployd` daemon on the server should run the same version as your local CLI. Run `upgrade-daemon` from your own machine:

```bash
# Upgrade the daemon on the server configured in nextdeploy.yml
nextdeploy upgrade-daemon
```

### How the daemon upgrade works
1. The CLI builds or downloads the static `linux/amd64` or `linux/arm64` `nextdeployd` binary.
2. It uploads the binary over SSH / SFTP to `/usr/local/bin/nextdeployd.new`.
3. The CLI invokes the running daemon's hot-upgrade endpoint.
4. The daemon executes an atomic rename over `/usr/local/bin/nextdeployd` and restarts its systemd service unit via `systemctl restart nextdeployd`.
5. Your running Next.js processes and Caddy routing are not restarted, so users see no downtime.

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
