---
title: Installation
lede: Install the NextDeploy CLI on macOS, Linux, or Windows, or build it from the Go source.
status: ready
sourceRef: cli/main.go, scripts/install.sh
related:
  - title: Requirements
    href: /docs/getting-started/requirements
  - title: VPS Quickstart
    href: /docs/getting-started/vps-quickstart
  - title: Cloudflare Quickstart
    href: /docs/getting-started/cloudflare-quickstart
  - title: AWS Quickstart
    href: /docs/getting-started/aws-quickstart
---

## macOS and Linux

Install the prebuilt binary with the install script:

```bash
curl -fsSL https://nextdeploy.org/install.sh | bash
```

The script downloads the release binary for your OS and architecture, installs `nextdeploy` into `/usr/local/bin` (or `~/.local/bin`), and checks permissions.

## Windows

Run the PowerShell installer:

```powershell
irm https://nextdeploy.org/install.bat | iex
```

Or download `install.bat` from [https://nextdeploy.org/install.bat](https://nextdeploy.org/install.bat).

The installer finds the latest version from the `github.com/aynaash/NextDeploy/releases/latest` redirect, not GitHub's API, which allows 60 requests an hour per IP and so fails on shared networks and CI runners. It checks the zip against the release's `checksums.txt` before it extracts anything, and stops on a mismatch (`Error: checksum mismatch. Expected <hash>, got <hash>`). Then it installs `nextdeploy.exe` to `%USERPROFILE%\.nextdeploy\bin` and adds that folder to your user `PATH`.

## Build from source

NextDeploy is written in Go and needs Go 1.25 or newer:

```bash
git clone https://github.com/aynaash/NextDeploy.git
cd NextDeploy
go build -o nextdeploy ./cli
sudo mv nextdeploy /usr/local/bin/
```

## Check the install

```bash
nextdeploy version
```

## What your Next.js app needs

- A Next.js 14, 15, or 16 app where `next build` succeeds (Turbopack or Webpack).
- Standalone output turned on in `next.config.mjs`. NextDeploy warns you, or patches the file, if it is missing:

```js
/** @type {import('next').NextConfig} */
const nextConfig = {
  output: 'standalone',
}

export default nextConfig
```

- Somewhere to deploy, and credentials for it. The [Requirements guide](/docs/getting-started/requirements) has the full list:
  - **VPS (full-stack apps):** an Ubuntu or Debian VPS with ports `22`, `80` and `443` open; a non-root user with `sudo` (`nextdeploy prepare` refuses `root` by default); the path to your SSH private key (`key_path: ~/.ssh/id_ed25519`); a domain with an `A` record pointing at the VPS IP; and a way to sync secrets, either Doppler (recommended) or `.env` (`nextdeploy secrets load`).
  - **Cloudflare:** `CLOUDFLARE_API_TOKEN`, `CLOUDFLARE_ACCOUNT_ID`, a domain on Cloudflare DNS, and secrets synced through Doppler or `.env`.
  - **AWS:** `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, `AWS_REGION`, access to your registrar's DNS for ACM and CloudFront, and secrets synced through Doppler or `.env`.

## Staying up to date

Upgrade in place whenever you like:

```bash
nextdeploy update
```
