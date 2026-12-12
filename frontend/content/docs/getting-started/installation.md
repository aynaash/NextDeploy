---
title: Installation
lede: Install the NextDeploy CLI on macOS, Linux, or Windows, or build it from the Go source.
status: ready
sourceRef: cli/main.go, scripts/install.sh, shared/updater/signature.go, SECURITY.md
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

In Command Prompt, download the installer and run it:

```bat
curl.exe -sSfO https://nextdeploy.org/install.bat && install.bat
```

`install.bat` is a batch file, so it can't be piped into PowerShell's `iex`. You can also download it from [https://nextdeploy.org/install.bat](https://nextdeploy.org/install.bat) and run it.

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

## Verify a release

From v2.2.0, every release signs its `checksums.txt` with [minisign](https://jedisct1.github.io/minisign/). The signature is the `checksums.txt.minisig` file next to it. A checksum only proves the archive matches `checksums.txt`; anyone who can change a release can change both. The signature proves `checksums.txt` came from the NextDeploy release key.

`install.sh` checks the signature when minisign 2.0 or later is installed, and prints `Signature OK (NextDeploy release key)`. A bad signature stops the install (`checksums.txt signature verification FAILED — do not install this download`), and so does a missing one on a release from v2.2.0 on. Without minisign, or with an older one, it installs after the checksum check and says the signature wasn't checked. `nextdeploy update` and `upgrade-daemon` always check it, with the key built into the binary.

To check a download by hand, get the archive, `checksums.txt` and `checksums.txt.minisig` from the same release, then:

```bash
minisign -Vm checksums.txt -P U0wwNIwxjPctBVdtpeLBuiXt6CYDu+gHSgFIkneQ8Llx9XwsCVHDe9gF
sha256sum --ignore-missing -c checksums.txt
```

The first command proves `checksums.txt` was signed with the release key. The second proves your archive matches it. The key is also in [SECURITY.md](https://github.com/aynaash/NextDeploy/blob/main/SECURITY.md#verifying-releases). Releases before v2.2.0 have no signature.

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
