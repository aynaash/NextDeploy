---
title: CI/CD workflows
lede: Generate GitHub Actions and GitLab CI pipelines that read your target at runtime, pin SSH host keys, deploy PR previews, and check for infrastructure drift.
status: ready
sourceRef: cli/cmd/generate_ci.go, cli/internal/cicd/
related:
  - title: CLI Reference
    href: /docs/cli/reference
  - title: VPS systemd Hardening
    href: /docs/vps/systemd-hardening
  - title: Cloudflare Quickstart
    href: /docs/cloudflare/quickstart
---

## Overview

`nextdeploy generate-ci` writes a CI/CD pipeline for you. Most pipeline templates hard-code the target, so moving an app means rewriting the workflow YAML. NextDeploy's pipelines read the target when they run instead:

- The same jobs work for every target. The workflow reads `nextdeploy.yml` on each run, so if you move from VPS to Cloudflare Workers or AWS, you don't touch `.github/workflows/`.
- Pull requests get a drift check. They run a dry-run plan (`nextdeploy plan --detailed-exitcode`), which exits with code `2` if it finds infrastructure drift or schema mismatches.
- VPS deploys check two keys. Production VPS deploys pin the server's host-key fingerprint (`KNOWN_HOSTS`) and use a short-lived deploy key, which blocks man-in-the-middle attacks.
- Pull requests get previews. On Cloudflare Workers, each PR deploys its own preview at `<app>-pr-<pr_number>.workers.dev`, and it is cleaned up when the PR closes.

---

## Generating a workflow

### GitHub Actions
Writes a workflow file to `.github/workflows/nextdeploy.yml`:

```bash
# Generate workflow for default target
nextdeploy generate-ci --provider github

# Force overwrite of existing workflow
nextdeploy generate-ci --provider github --force

# Include ephemeral pull request preview deployments
nextdeploy generate-ci --provider github --preview
```

### GitLab CI
Writes `.gitlab-ci.yml`:

```bash
nextdeploy generate-ci --provider gitlab
```

---

## How the GitHub Actions workflow runs

```mermaid
flowchart TD
    subgraph PRFlow ["Pull Request Trigger"]
        PR["PR Opened / Synchronized"] --> PR_Lint["Lint & Typecheck"]
        PR_Lint --> PR_Plan["nextdeploy plan --detailed-exitcode"]
        PR_Plan -->|"Drift Detected (Exit 2)"| PR_Fail["Fail PR Check"]
        PR_Plan -->|"Clean (Exit 0)"| PR_Comment["Post Plan Summary to PR"]
        PR_Comment --> PR_Preview["Deploy Ephemeral Worker (app-pr-N)"]
    end

    subgraph MainFlow ["Push to Main Trigger"]
        Push["Push to main"] --> Main_Build["Install Dependencies"]
        Main_Build --> Main_Ship["nextdeploy ship --verify"]
        Main_Ship --> Main_Probe{"Dual-Stage Health Verification"}
        Main_Probe -->|"Healthy"| Main_Success["Cutover Production Traffic"]
        Main_Probe -->|"Probe Failed"| Main_Rollback["Keep Previous Active Release"]
    end
```

---

## The generated workflow

Here is the generated `.github/workflows/nextdeploy.yml`, with comments:

```yaml
name: NextDeploy CI/CD

on:
  push:
    branches: [main]
  pull_request:
    branches: [main]

concurrency:
  group: ${{ github.workflow }}-${{ github.ref }}
  cancel-in-progress: true

jobs:
  # ─── 1. Pull Request Verification & Planning ───
  verify-and-plan:
    if: github.event_name == 'pull_request'
    runs-on: ubuntu-latest
    steps:
      - name: Checkout Code
        uses: actions/checkout@v7
        with:
          fetch-depth: 0 # Full history for git provenance tracking

      - name: Setup Go & Bun / Node
        uses: actions/setup-node@v7
        with:
          node-version: 26
          cache: 'npm'

      - name: Install NextDeploy CLI
        run: |
          curl -fsSL https://nextdeploy.org/install.sh | bash
          echo "$HOME/.local/bin" >> $GITHUB_PATH

      - name: Preflight Drift Check
        env:
          CLOUDFLARE_API_TOKEN: ${{ secrets.CLOUDFLARE_API_TOKEN }}
          CLOUDFLARE_ACCOUNT_ID: ${{ secrets.CLOUDFLARE_ACCOUNT_ID }}
          AWS_ACCESS_KEY_ID: ${{ secrets.AWS_ACCESS_KEY_ID }}
          AWS_SECRET_ACCESS_KEY: ${{ secrets.AWS_SECRET_ACCESS_KEY }}
        run: |
          # Exits 0 on clean plan, exits 2 on drift or pending infrastructure changes
          nextdeploy plan --detailed-exitcode

  # ─── 2. Production Deployment ───
  deploy-production:
    if: github.event_name == 'push' && github.ref == 'refs/heads/main'
    runs-on: ubuntu-latest
    steps:
      - name: Checkout Code
        uses: actions/checkout@v7

      - name: Install NextDeploy CLI
        run: |
          curl -fsSL https://nextdeploy.org/install.sh | bash
          echo "$HOME/.local/bin" >> $GITHUB_PATH

      - name: Pin the server's host key (VPS Target Only)
        run: |
          mkdir -p ~/.ssh
          echo "${{ secrets.SSH_KNOWN_HOSTS }}" >> ~/.ssh/known_hosts

      - name: Build, Ship & Verify
        env:
          CLOUDFLARE_API_TOKEN: ${{ secrets.CLOUDFLARE_API_TOKEN }}
          CLOUDFLARE_ACCOUNT_ID: ${{ secrets.CLOUDFLARE_ACCOUNT_ID }}
          AWS_ACCESS_KEY_ID: ${{ secrets.AWS_ACCESS_KEY_ID }}
          AWS_SECRET_ACCESS_KEY: ${{ secrets.AWS_SECRET_ACCESS_KEY }}
          NEXTDEPLOY_ENCRYPTION_KEY: ${{ secrets.NEXTDEPLOY_ENCRYPTION_KEY }}
          SSH_PRIVATE_KEY: ${{ secrets.SSH_PRIVATE_KEY }} # read in memory, never written to disk
        run: |
          nextdeploy ship --verify --verbose
```

---

## Secrets each target needs

`nextdeploy generate-ci` prints the secrets your current target needs. They are:

### For Cloudflare Workers
- `CLOUDFLARE_API_TOKEN`: Cloudflare API token with `Workers Scripts: Edit`, `Account Settings: Read`, and `R2 Storage: Edit`.
- `CLOUDFLARE_ACCOUNT_ID`: Your 32-character Cloudflare account identifier.
- `NEXTDEPLOY_ENCRYPTION_KEY`: (Optional) 32-byte hex key for encrypted state files.

### For a bare-metal VPS
- `SSH_PRIVATE_KEY`: Private SSH key authorized in `/root/.ssh/authorized_keys` or `/home/deploy/.ssh/authorized_keys`. `nextdeploy` reads it from the environment when `key_path` in `nextdeploy.yml` points at a file that doesn't exist, so the same config works on your laptop and in CI. `SSH_PRIVATE_KEY_<SERVER>` (for example `SSH_PRIVATE_KEY_WEB_01`) overrides it for one server.
- `SSH_KNOWN_HOSTS`: Output of `ssh-keyscan -H <your-server-ip>` for host-key pinning.
- `NEXTDEPLOY_STRICT_HOST_KEY`: (Optional) `1` makes the CLI refuse a server that isn't in `known_hosts` instead of trusting it on first use. A server whose key doesn't match is always refused.

The Server Actions key needs no CI secret: `ship` reads the one pinned on the servers, so a build in CI gets the same action IDs as one from your machine. With more than one server in `nextdeploy.yml`, the generated step runs `nextdeploy ship --verify --all`, which deploys to every server; with one it runs `nextdeploy ship --verify`. Run `generate-ci --force` again if you add or remove servers.

### For AWS serverless
- `AWS_ACCESS_KEY_ID`: IAM user access key with Lambda, CloudFront, S3, and Secrets Manager permissions.
- `AWS_SECRET_ACCESS_KEY`: Matching IAM secret key.
- `AWS_REGION`: Target region (e.g. `us-east-1`).

---

## PR previews

With `--preview`:
1. Every pull request gets its own environment:
   ```bash
   nextdeploy ship --environment pr-${{ github.event.pull_request.number }}
   ```
2. Cloudflare gives it a separate worker: `my-app-pr-42.workers.dev`.
3. When the PR is merged or closed, NextDeploy tears down the preview worker and its bound R2 assets:
   ```bash
   nextdeploy destroy --environment pr-${{ github.event.pull_request.number }} --force
   ```

The preview jobs run the pull request's own code with your Cloudflare secrets, so:
- They only run for pull requests from branches in your repository. Fork pull requests get no secrets from GitHub, so they are skipped instead of failing.
- They run in a GitHub environment called `preview`. GitHub creates it on the first run. Put a preview-only Cloudflare token in that environment's secrets, or add required reviewers, so a pull request can't reach production credentials.
