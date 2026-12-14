---
title: Requirements
lede: What you need in place before deploying a full-stack Next.js app with NextDeploy, including the VPS, a non-root sudo user, an SSH key, DNS, and a way to sync secrets.
status: ready
sourceRef: cli/cmd/prepare.go, cli/cmd/secrets.go, shared/config/types.go
related:
  - title: Installation
    href: /docs/getting-started/installation
  - title: VPS Quickstart
    href: /docs/getting-started/vps-quickstart
  - title: AWS Quickstart
    href: /docs/getting-started/aws-quickstart
  - title: Cloudflare Quickstart
    href: /docs/getting-started/cloudflare-quickstart
  - title: Secrets Overview
    href: /docs/secrets/overview
  - title: Doppler Integration
    href: /docs/secrets/doppler
---

Before you run `nextdeploy prepare` or `nextdeploy ship`, check that your app, your machine, and your target infrastructure meet the requirements below.

---

## 1. Your Next.js app and local machine

- **Next.js version:** 14, 15, or 16 (App Router or Pages Router, Turbopack or Webpack). It has to build cleanly with `next build`.
- **Standalone output:** set `output: 'standalone'` in `next.config.mjs`. AWS and Cloudflare require it. On a VPS it is recommended because it keeps the bundle small:

```js
/** @type {import('next').NextConfig} */
const nextConfig = {
  output: 'standalone',
}

export default nextConfig
```

- **Git repository:** run `git init` so `nextdeploy build` can record where each deployment came from in `metadata.json`.
- **NextDeploy CLI:** installed locally (`nextdeploy version`).

---

## 2. Linux VPS (recommended for full-stack apps)

A full-stack Next.js app (SSR, Server Actions, API routes, databases, background jobs) on a Linux VPS needs four things on the host, plus a way to sync secrets.

### 1. A Linux VPS with the right ports open
- **OS:** Ubuntu (22.04 / 24.04) or Debian (12+) with a public IPv4 address.
- **Resources:** at least 1 GB RAM. Use 2 GB or more if you build or run SSR apps with image optimization.
- **Firewall:** allow inbound TCP on:
  - `22`: SSH and SFTP for the CLI
  - `80`: HTTP and Let's Encrypt ACME HTTP-01 challenges
  - `443`: HTTPS, served by Caddy

  `nextdeploy prepare` sets up the firewall for you. With `app.behind_cloudflare: true` it allows 80 and 443 from Cloudflare's IP ranges only, and it refuses to do that while `sshd` listens on 80 or 443, so keep SSH on its own port. See [Behind Cloudflare](/docs/vps/caddy#behind-cloudflare).

### 2. A non-root user with `sudo` (required by default)
`nextdeploy prepare` refuses to provision over a `root` SSH login unless you pass `--allow-root`. I don't recommend doing that.

The VPS username in `nextdeploy.yml` should be a non-root user with `sudo` access, such as `deploy` or your provider's default `ubuntu` user.

If your provider only gave you `root`, create a `deploy` user and copy your authorized SSH keys over:

```bash
# Run on your VPS as root:
adduser --disabled-password --gecos "" deploy
usermod -aG sudo deploy

# Allow passwordless sudo for automated provisioning (recommended)
echo "deploy ALL=(ALL) NOPASSWD:ALL" | tee /etc/sudoers.d/deploy
chmod 440 /etc/sudoers.d/deploy

# Copy your SSH public key to the new non-root user
mkdir -p /home/deploy/.ssh
cp /root/.ssh/authorized_keys /home/deploy/.ssh/authorized_keys
chown -R deploy:deploy /home/deploy/.ssh
chmod 700 /home/deploy/.ssh
chmod 600 /home/deploy/.ssh/authorized_keys
```

### 3. The path to your SSH private key
The CLI talks to your VPS over SSH and SFTP for `prepare`, `ship`, `status`, `logs`, `rollback`, and `secrets`. Give it the path to your local private key as `key_path` in `nextdeploy.yml`:

```yaml
servers:
  - name: prod-01
    host: 203.0.113.10
    username: deploy
    key_path: ~/.ssh/id_ed25519
    port: 22
```

If you don't have a keypair yet, generate one and copy the public key to the VPS:

```bash
ssh-keygen -t ed25519 -C "nextdeploy" -f ~/.ssh/id_ed25519
chmod 600 ~/.ssh/id_ed25519
ssh-copy-id -i ~/.ssh/id_ed25519.pub deploy@203.0.113.10
```

### 4. A domain pointing at your VPS
Caddy gets and renews Let's Encrypt certificates for your app's `domain` on its own. Before you run `nextdeploy ship`, add DNS records at your registrar that point to the VPS's public IPv4 address:

| Record Type | Host / Name | Value | Notes |
| :--- | :--- | :--- | :--- |
| **`A`** | `@` (or `app`) | `203.0.113.10` | Must resolve to your VPS IP before TLS issuance |
| **`CNAME`** *(optional)* | `www` | `@` (or `app.example.com`) | Redirects `www` traffic |

If Cloudflare DNS sits in front of the VPS, set the proxy status to "DNS only" (grey cloud) while Let's Encrypt issues the first certificate.

### 5. Secrets (Doppler recommended, or `.env`)
Full-stack apps need runtime environment variables and secrets: `DATABASE_URL`, `AUTH_SECRET`, `STRIPE_SECRET_KEY`, OAuth keys and so on. NextDeploy never puts `.env` files into build artifacts. Instead, `nextdeploy ship` sends your secrets to each server's root-only secret store over SSH before the new release starts. It reads them from one of these:

- **Option A, Doppler (recommended):** no plaintext `.env` files on disk, separate `dev`/`stg`/`prd` configs, and secrets held in memory at deploy time:
  ```bash
  doppler run -- nextdeploy ship
  ```
  To have the app read Doppler itself each time it starts, add `secrets.doppler.runtime: true` and ship with a Doppler service token. See [Doppler on a VPS](/docs/secrets/doppler#vps).
- **Option B, a `.env` file:** a `.env` at the project root is picked up on its own when it is your only source. List any other file (or `.env` itself, to use it alongside Doppler), such as `.env.production`, under `secrets.files` in `nextdeploy.yml`:
  ```yaml
  secrets:
    files:
      - .env.production
  ```
  Then `nextdeploy ship` as usual.

To change secrets on the server without a deploy, write them directly:
```bash
nextdeploy secrets load .env.production
nextdeploy secrets set DATABASE_URL="postgres://..." AUTH_SECRET="..."
```

### 6. Databases and external services
NextDeploy runs your Next.js compute, the reverse proxy, and secrets. It does not manage database instances. If your app uses PostgreSQL, MySQL, or Redis:
- Use a managed database (Neon, Supabase, RDS, Upstash), or run one on your server or private network.
- Provide its connection string (`DATABASE_URL`, `REDIS_URL`, etc.) through Doppler, your `.env` or `nextdeploy secrets set`. On a VPS, `nextdeploy ship` sends it to the server before the release starts.

---

## 3. AWS (serverless)

- **IAM credentials:** an IAM user or role with permissions for Lambda, S3, CloudFront, ACM, SQS, IAM, and Secrets Manager (`AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, `AWS_REGION`).
  - CloudFront's ACM certificates must be requested in `us-east-1`.
- **Standalone output:** `output: 'standalone'` in `next.config.mjs`.
- **Access to your registrar's DNS:** you add the ACM validation CNAME records and point your domain at the generated `xxxx.cloudfront.net` distribution. Both are written to `.nextdeploy/dns.md`.
- **Secrets:** every `nextdeploy ship` pushes your secrets: Doppler keys (with `doppler run -- nextdeploy ship`, recommended), the files under `secrets.files`, or your root `.env` when nothing else is set up ([which sources](/docs/secrets/overview#where-ship-gets-the-secrets-it-pushes)), to AWS Secrets Manager. `nextdeploy secrets sync` does the same without a deploy.

---

## 4. Cloudflare Workers

- **Cloudflare account and user API token:** export `CLOUDFLARE_ACCOUNT_ID` and `CLOUDFLARE_API_TOKEN`. The token needs `Workers Scripts: Edit`, `Workers R2 Storage: Edit`, `Account Settings: Read`, `Zone: Read`, `DNS: Edit`, and `Cache Purge: Purge`. See [API Token Permissions](/docs/cloudflare/tokens).
- **Standalone output:** `output: 'standalone'` in `next.config.mjs`.
- **Domain on Cloudflare DNS:** the domain has to be a zone in your Cloudflare account so custom domains can be attached for you.
- **Secrets:** every `nextdeploy ship` pushes your secrets: Doppler keys (with `doppler run -- nextdeploy ship`, recommended), the files under `secrets.files`, or your root `.env` when nothing else is set up ([which sources](/docs/secrets/overview#where-ship-gets-the-secrets-it-pushes)), as Worker secrets, or use Cloudflare Secret Store bindings in `nextdeploy.yml`. `nextdeploy secrets sync` updates them without a deploy.

---

## 5. Pre-flight check

Before `nextdeploy ship`, check that everything is wired up:

```bash
# 1. Verify non-root SSH key login and sudo access (VPS)
ssh -i ~/.ssh/id_ed25519 deploy@203.0.113.10 "sudo -n true && echo OK"

# 2. Verify DNS resolves to your VPS IP (VPS)
dig +short app.example.com

# 3. Verify cloud credentials (AWS / Cloudflare)
nextdeploy creds

# 4. Dry-run preflight validation (checks config, routes, secrets, and drift)
nextdeploy plan
```
