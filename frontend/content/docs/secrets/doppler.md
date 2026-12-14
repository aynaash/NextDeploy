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
    compatibility_date: "2026-12-01"
    resources:
      hyperdrive:
        - name: primary-db
          binding: HYPERDRIVE
          origin_env: DATABASE_URL
      r2:
        - name: saas-uploads
          binding: UPLOADS
```

Any runtime secrets injected by `doppler run --` (such as `STRIPE_SECRET_KEY` and `AUTH_SECRET`) are added to the Worker upload as `secret_text` bindings and copied onto `process.env`. You don't need to repeat them in `nextdeploy.yml`. Deploy credentials are the exception, see below.

---

## What gets pushed

Under `doppler run --`, NextDeploy asks the Doppler CLI which keys the active config holds (`doppler secrets --json`) and reads only those names from the environment. Your shell's own variables never leave your machine.

Most people keep their deploy credentials in the same Doppler config as their app secrets. The app never needs `CLOUDFLARE_API_TOKEN` at runtime, and shipping it as a Worker secret means anyone who gets code execution in your app gets your Cloudflare account too. So NextDeploy drops these keys by default, on every target (Cloudflare `secret_text`, AWS Secrets Manager, and `nextdeploy secrets sync` to a VPS):

| Group | Keys |
| :--- | :--- |
| Cloudflare | `CLOUDFLARE_API_TOKEN`, `CLOUDFLARE_API_KEY`, `CLOUDFLARE_EMAIL`, `CLOUDFLARE_ACCOUNT_ID`, `CF_API_TOKEN` |
| R2 | `R2_ACCESS_KEY_ID`, `R2_SECRET_ACCESS_KEY`, `R2_PARENT_ACCESS_KEY_ID` |
| AWS | `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, `AWS_SESSION_TOKEN`, `AWS_PROFILE` |
| Git, registries, platforms | `GITHUB_TOKEN`, `GH_TOKEN`, `NPM_TOKEN`, `NODE_AUTH_TOKEN`, `VERCEL_TOKEN` |
| VPS and SSH | `VPS_HOST`, `VPS_USER`, `VPS_USERNAME`, `VPS_KEY_PATH`, `VPS_SSH_KEY_PATH`, `SSH_PRIVATE_KEY` and each one's per-server `_*` form, plus `SSH_KEY`, `SSH_KEY_PASSPHRASE` |
| NextDeploy | `NEXTDEPLOY_*` |
| Doppler | `DOPPLER_*` (always dropped, even if you include it) |
| Build-time public | `NEXT_PUBLIC_*` |

`NEXT_PUBLIC_*` values are inlined into the bundle by `next build`. The filter only decides what becomes a runtime secret; it never touches the environment, so `next build` still sees every `NEXT_PUBLIC_*` key.

Every ship prints one line with the key names it pushed, and one line per reason for the keys it held back. Holding back deploy credentials is the default doing its job, so that line is informational; keys dropped by your own `exclude` or `only` get a warning. Values are never printed.

```
Doppler keys pushed to the runtime (3): AUTH_SECRET, DATABASE_URL, STRIPE_SECRET_KEY
Doppler keys not pushed (2), default deploy-credential exclude (name it exactly in secrets.doppler.include to push it): CLOUDFLARE_API_TOKEN, GITHUB_TOKEN
```

### Include, exclude and only

The pushed set is the default set, plus `include`, minus `exclude`:

- `include` adds deploy credentials back, by exact name. Every other Doppler key is pushed already, so `include` never narrows the set.
- `exclude` takes globs and drops matching keys. It beats `include`.
- `only` takes globs and makes an allowlist: keys matching none of them are not pushed.

Matching is case-sensitive and `*` is the only wildcard.

```yaml
version: "1.0"
target_type: serverless

app:
  name: saas-web
  domain: app.example.com

serverless:
  provider: cloudflare

secrets:
  doppler:
    # Push this deploy credential too: the app calls the GitHub API.
    include:
      - GITHUB_TOKEN
    # Never pushed, even if include names it.
    exclude:
      - "STRIPE_TEST_*"
```

The rules, in order:

1. `DOPPLER_*` is always dropped.
2. If `only` is set, a key that matches none of its globs is dropped.
3. A key that matches `exclude` is dropped. `exclude` beats `include`.
4. A key in the default list above is dropped, unless you wrote its exact name in `include`. A glob like `"*"` or `"GITHUB_*"` does not opt a default-excluded key back in; you have to name it, so pushing a credential is always a deliberate choice.
5. Every other key is pushed.

### Secrets you stop pushing

On Cloudflare, a deploy never deletes a Worker secret. The upload asks Cloudflare to keep the secrets it doesn't list (`keep_bindings`, as `wrangler deploy` does): the ones it pushes get the new value, the rest stay. So a key you drop from Doppler, or a deploy credential the default exclude holds back, is still on the Worker afterwards.

Right after the Cloudflare login, before the build, `ship` compares the pushed set with the Worker's secret names and lists each stale one with its reason and fix:

```
2 secret(s) on the live Worker are not in this deploy. The upload keeps them, so the Worker still has them:
  CLOUDFLARE_API_TOKEN  held back by the default deploy-credential exclude → if the app reads it, add it to secrets.doppler.include; if not, delete it: `nextdeploy secrets unset CLOUDFLARE_API_TOKEN`
  OLD_KEY               not in this deploy's secrets → add it back to Doppler or secrets.files (check secrets.doppler.exclude/only), or delete it: `nextdeploy secrets unset OLD_KEY`
To delete all of them on purpose: set serverless.cloudflare.delete_stale_secrets: true for one deploy, or run `nextdeploy secrets prune --apply`.
```

`serverless.cloudflare.delete_stale_secrets: true` deletes them after the upload, through Cloudflare's secrets API, so the next deploy is clean and you can remove the setting again. Each delete deploys a new version to all traffic, so during a canary (`ship --canary`) nothing is deleted; run `nextdeploy secrets unset` after `nextdeploy promote`. `allow_secret_wipe` is the old name of the setting and does the same.

If `include` lists something that changes nothing (a glob, or a key that is pushed anyway), the ship warns once and names the entries. That usually means the config was written when `include` was an allowlist: rename it to `only`.

### Migrating

Deploy credentials are no longer pushed. If your app reads one of the keys above at runtime (for example it calls the GitHub API with `GITHUB_TOKEN`), add that exact name to `secrets.doppler.include`.

In 2.1.0 and 2.1.1, `include` was an allowlist: naming one key dropped every key you didn't list. It now adds to the default set. If you used it to push only a few keys, rename it to `only`, and keep any exact deploy-credential names in `include`.

On Cloudflare and AWS, the next ship replaces the whole secret set, so a credential that is no longer pushed disappears from the Worker and from the Secrets Manager secret (AWS keeps the previous version for a while). On a VPS, `ship` and `nextdeploy secrets sync` only set keys, so remove an old one with `nextdeploy secrets unset KEY`. Either way, rotate any deploy credential that was shipped to a runtime before this change.

### VPS

On a VPS, `doppler run -- nextdeploy ship` writes the Doppler keys (same filter) to each server's secret store before the new release starts, together with your `.env` and other sources. See [Secrets on a VPS ship](/docs/secrets/overview#secrets-on-a-vps-ship). `nextdeploy secrets sync` does the same without a deploy.

That copies values: rotate a secret in Doppler and the server keeps the old value until the next ship. To have the app read Doppler itself every time it starts, turn on `runtime`:

```yaml
secrets:
  doppler:
    runtime: true
```

With it, ship also stores a Doppler **service token** on each server. The daemon hands it to the app as `DOPPLER_TOKEN` and starts the app under `doppler run`, so a restart picks up what Doppler holds now. Doppler's values win over the synced copies, which stay as a fallback.

The token comes from `DOPPLER_TOKEN` when you ship (or `secrets.doppler.token`). It must be a service token, which starts with `dp.st.` and reads one project config. A personal or CLI token (`dp.pt.`, `dp.ct.`, what `doppler login` gives you) is refused: it acts as you, so a server holding it would let anyone who gets code execution in your app read every project your Doppler account can see. Create a service token for the config you deploy:

```bash
doppler configs tokens create vps-runtime --project my-app --config prd --plain
```

Then ship with it, the same way on your laptop and in CI:

```bash
DOPPLER_TOKEN=dp.st.prd.xxxx doppler run -- nextdeploy ship
```

The token never goes on a command line: it travels to the daemon over stdin, like every other secret. The servers' daemon must be current (`nextdeploy upgrade-daemon`, with `--all` on several servers); ship refuses an older one. Turn `runtime` off and the next ship removes the stored token, so the next release runs without `doppler run`. A token given to the daemon directly with `--dopplerToken` still works, and is kept in the release's env file when you `nextdeploy secrets set` or `unset` another key.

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
        uses: actions/checkout@v7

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
