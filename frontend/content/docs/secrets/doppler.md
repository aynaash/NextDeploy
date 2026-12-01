---
title: Doppler integration
lede: "Use Doppler to inject secrets into nextdeploy plan, build and ship, on your laptop, on staging, and in CI/CD."
status: ready
sourceRef: shared/secrets/, shared/config/
related:
  - title: Secrets Overview
    href: /docs/secrets/overview
  - title: CI/CD Pipelines
    href: /docs/operations/ci-cd
  - title: Local Development
    href: /docs/advanced/local-development
---

> NextDeploy isn't affiliated with Doppler. Nobody pays me to say this. It's just my favorite way to handle secrets, and I use it on every project I ship. If you use something else, the `${ENV_VAR}` placeholders work with any tool that puts secrets into the environment.

## Why use Doppler

NextDeploy tries to keep secrets off disk. A plaintext `.env` or `.env.production` file on a laptop or server can end up committed to Git or leaked some other way.

With Doppler:
- Secrets are loaded into process memory only when `nextdeploy plan` and `nextdeploy ship` run.
- `${ENV_VAR}` placeholders in `nextdeploy.yml` are filled in from the Doppler environment.
- On a VPS, secrets are written to systemd environment files with `chmod 600` permissions, or injected through the NextDeploy encrypted vault.
- On Cloudflare and AWS, secrets are synced to Worker environment variables or AWS Secrets Manager.

---

## Always use `--`

When you run NextDeploy through the Doppler CLI, put `--` before the command:

```bash
# Correct: doppler passes all flags directly to nextdeploy
doppler run -- nextdeploy plan
doppler run -- nextdeploy ship
doppler run -- nextdeploy status

# Incorrect: Doppler attempts to parse nextdeploy flags
doppler run nextdeploy ship --env prod   # Doppler might intercept --env!
```

---

## Example config

Declare secret bindings in `nextdeploy.yml` with `${VARIABLE_NAME}` syntax:

```yaml
version: "1.0"
target_type: serverless

app:
  name: saas-web
  domain: app.example.com
  environment: production

serverless:
  provider: cloudflare
  cloudflare:
    compatibility_date: "2026-05-01"
    compatibility_flags:
      - nodejs_compat
    resources:
      hyperdrive:
        - name: primary-db
          binding: HYPERDRIVE
          origin_env: DATABASE_URL
      r2:
        - name: saas-uploads
          binding: UPLOADS
```

Any runtime secrets injected by `doppler run --` (such as `STRIPE_SECRET_KEY` and `AUTH_SECRET`) are added to the Worker upload as `secret_text` bindings and copied onto `process.env`. You don't need to repeat them in `nextdeploy.yml`.

---

## Multiple environments (dev, staging, prod)

Doppler has a config per environment (`dev`, `stg`, `prd`). Pick one with Doppler's `--config` flag:

```bash
# Deploy to Staging using Staging credentials
doppler run --config stg -- nextdeploy ship

# Deploy to Production using Production credentials
doppler run --config prd -- nextdeploy ship
```

---

## Doppler in GitHub Actions

Store one `DOPPLER_TOKEN` service token in your repository's GitHub Actions secrets:

```yaml
name: Deploy Next.js to Cloudflare via NextDeploy & Doppler

on:
  push:
    branches: [main]

jobs:
  deploy:
    runs-on: ubuntu-latest
    steps:
      - name: Checkout Code
        uses: actions/checkout@v4

      - name: Install Doppler CLI
        uses: dopplerhq/cli-action@v3

      - name: Install NextDeploy
        run: curl -fsSL https://nextdeploy.org/install.sh | bash

      - name: Run NextDeploy Preflight Plan
        env:
          DOPPLER_TOKEN: ${{ secrets.DOPPLER_TOKEN_PROD }}
        run: doppler run -- nextdeploy plan --detailed-exitcode

      - name: Deploy Production Release
        env:
          DOPPLER_TOKEN: ${{ secrets.DOPPLER_TOKEN_PROD }}
        run: doppler run -- nextdeploy ship
```

---

## Troubleshooting

- `DOPPLER_TOKEN not found`: run `doppler login` locally, or export `DOPPLER_TOKEN` in your environment.
- `Variable ${NAME} is empty`: in the Doppler dashboard, check that the variable is defined and unlocked in the active project/config.
- Token scope: the Doppler service token needs read access to the right Doppler project and config.
