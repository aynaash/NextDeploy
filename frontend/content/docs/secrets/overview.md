---
title: Secrets overview
lede: "How secrets move from your machine to production: encrypted locally, pushed over SSH or cloud APIs, and scoped tightly at runtime."
status: ready
sourceRef: shared/secrets/, cli/cmd/secrets.go
related:
  - title: Local ChaCha20 Encryption
    href: /docs/secrets/encryption
  - title: AWS Lambda Extension
    href: /docs/secrets/lambda-extension
  - title: Doppler Integration
    href: /docs/secrets/doppler
---

## Rules NextDeploy follows

Production secrets (database connection strings, Stripe API keys, OAuth client secrets, auth tokens) are the part of a deploy you least want to get wrong. NextDeploy sticks to a few rules:

1. No plaintext secrets in the repo. They are never committed to git.
2. Authenticated encryption. Secrets stored locally or in CI/CD are encrypted with ChaCha20-Poly1305 (or AES-256-GCM), with a unique nonce each time.
3. Each target gets secrets the narrowest way it can:
   - VPS: secrets are stored root-only (`0600`) in `/opt/nextdeploy/secrets/<app>.json` and rendered atomically per release to `/opt/nextdeploy/secrets/rendered/<app>/<release-id>.env` (`0600`, `root:root`). systemd reads that file via `EnvironmentFile=` as `root` before dropping privileges to the unprivileged `nextdeploy` user, so the app process receives the variables without being able to read `/opt/nextdeploy/secrets/` on disk. Values travel over SSH stdin, never CLI args or `/etc/environment`. If you do not want static secrets on disk at all, enable `secrets.doppler.runtime: true`.
   - Cloudflare Workers: secrets are written to encrypted Worker Secret bindings through the Cloudflare API.
   - AWS: secrets are stored in AWS Secrets Manager and read into memory by the Lambda Extension.

---

## Providers

Pick a secrets provider in `nextdeploy.yml`:

```yaml
secrets:
  provider: local # 'local', 'doppler', or 'aws'
```

| Provider | Best For | Storage Location | Key Commands |
| :--- | :--- | :--- | :--- |
| `local` (default) | Solo developers, fast iteration, self-hosted | Local encrypted vault (`.secrets`) | `nextdeploy secrets set/get/list` |
| `doppler` | Teams, centralized secret rotation, multi-env | Doppler Secret Platform | `doppler run -- nextdeploy ship` |
| `aws` | AWS enterprise compliance, multi-account | AWS Secrets Manager | Automated via Lambda Extension |
| `cloudflare` | Edge workers | Cloudflare Encrypted Worker Secrets | Reconciled during `nextdeploy ship` |

---

## Where `ship` gets the secrets it pushes

`ship` and `secrets sync` merge these sources. A later one wins for a key that's in more than one:

1. The project-root `.env`, **only when no other source is in use**. It is usually local development config and often gitignored, so a project with Doppler, `secrets.files` or the managed store doesn't push it. The log says so and names its keys: `Not pushing the 11 key(s) in .env (...)`. To push it anyway, list it in `secrets.files`. When `.env` is the only source of a production deploy, `ship` warns and names the keys it pushes from it.
2. The files in `secrets.files`, in order.
3. Doppler, under `doppler run --` or with `secrets.doppler.inject_env: true`.
4. The managed store (`nextdeploy secrets set` / `load`).

Every run logs, for each source, the key names whose value came from it (never values), for example `Secrets from Doppler (24): AUTH_SECRET, ...`.

---

## Commands

```bash
# Set an encrypted secret
nextdeploy secrets set DATABASE_URL=postgres://user:pass@ep-cool.us-east-1.neon.tech/db

# View all secret keys (values masked by default)
nextdeploy secrets list

# Retrieve a secret value
nextdeploy secrets get DATABASE_URL

# Load variables from a .env file into the secret store
nextdeploy secrets load .env.production

# Remove a secret permanently
nextdeploy secrets unset OLD_TOKEN

# Sync secrets to the remote daemon or cloud provider
nextdeploy secrets sync

# Preview or remove orphaned remote secrets
nextdeploy secrets prune --apply
```

On a VPS, secrets are stored per server by that server's daemon. With more than one server in `nextdeploy.yml`, pass `--server <name>` to choose one, or `--all` to run `set`, `unset`, `load`, `sync`, `get` or `list` on every server. After a write with `--all`, NextDeploy compares a checksum of each server's secrets (never the values) and exits 1, naming the servers, if they differ.

---

## Secrets on a VPS ship

Your `.env` never goes into the release tarball. So `nextdeploy ship` to a VPS syncs your secrets itself, the way a Cloudflare or AWS ship does:

1. **Before the build**, it reads the same sources, by the same rules, as a serverless ship ([Where `ship` gets the secrets it pushes](#where-ship-gets-the-secrets-it-pushes)): the root `.env` only when nothing else is set up, then `secrets.files`, Doppler and the managed store, later ones winning.

   If you declared a source and it can't be read (a `secrets.files` entry that doesn't exist, a broken managed store), ship stops right there, before the build, with `stage: "secrets"`. If there is no source at all, it does nothing and says nothing.
2. **Before the daemon starts the new release**, it writes them to each server's secret store (every server with `--all`, before any of them is staged). The daemon renders the store into the new release's environment file when it starts it.

What it writes, and how:

- **Merge, never delete.** Keys on the server that aren't in your local sources stay. `nextdeploy secrets prune` removes them.
- **Not synced:** `NEXT_PUBLIC_*` (`next build` inlines them, and the build still sees them; name one exactly in `secrets.doppler.include` to sync it anyway) and `DOPPLER_*` (the Doppler CLI's own variables).
- **The live release is left alone.** Each value is stored without restarting the running app, so a ship never restarts the old release once per key. A key whose value didn't change isn't written at all.
- **Values never touch a command line.** Each value goes to the daemon over the SSH session's stdin, so it doesn't show in `ps` on the server or in logs.
- **The pinned Server Actions key wins.** A local `NEXT_SERVER_ACTIONS_ENCRYPTION_KEY` that differs from the key the build was made with isn't synced, with a warning. To change it on purpose: `nextdeploy secrets sync --replace-actions-key`, then `nextdeploy ship --force`.

Ship prints one line per server, with key names only:

```text
Secrets → web-01: pushed 2 (DATABASE_URL, STRIPE_SECRET_KEY), 5 unchanged
```

`--json` has the same under `secrets`: one `{server, pushed, unchanged, doppler_runtime}` per server. Pass `--skip-secrets` to ship without touching the servers' secrets.

---

## Secrets NextDeploy uses on a VPS

Four secret names mean something to NextDeploy itself. They live with your app's other secrets and you manage them with the same commands.

| Secret | Who sets it | What it does |
| :--- | :--- | :--- |
| `NEXT_SERVER_ACTIONS_ENCRYPTION_KEY` | `ship`, on the first deploy (or you) | The key `next build` derives Server Action IDs from. Ship generates a 32-byte key when no server has one, stores it here and builds with it, so action IDs stay the same across deploys. A key in your environment when you run `ship` wins. `secrets set` refuses a value that isn't base64 of 16, 24 or 32 bytes. See [The Server Actions key](/docs/vps/several-servers#the-server-actions-key). |
| `NEXTDEPLOY_REDIS_URL` | You | The Redis behind `deployment.shared_cache: redis`. Must be `redis://` or `rediss://`. Same value on every server. See [Several servers](/docs/vps/several-servers). |
| `NEXTDEPLOY_DOPPLER_TOKEN` | `ship`, with `secrets.doppler.runtime: true` | The Doppler service token the app runs with. The daemon keeps it out of the app's environment under this name, hands it to the app as `DOPPLER_TOKEN` and starts the app under `doppler run`. A ship with `runtime` off removes it. See [Doppler on a VPS](/docs/secrets/doppler#vps). |
| `NEXTDEPLOY_DNS_API_TOKEN` | You | A Cloudflare API token (Zone / DNS / Edit) for DNS-01 certificates with `ssl_config.dns_provider: cloudflare`. The daemon keeps it out of the app's environment and writes it to `/etc/caddy/nextdeploy-dns/<app>.token` (root:caddy, 0640) for Caddy on each ship. |

`secrets sync` and `secrets load` never replace a pinned `NEXT_SERVER_ACTIONS_ENCRYPTION_KEY` by accident. Before writing it, they read the key the server holds:

- **No key stored yet:** they set it.
- **The same key:** they leave it alone.
- **A different key:** they skip that one key, keep the server's, and print a warning that starts `NOT replacing NEXT_SERVER_ACTIONS_ENCRYPTION_KEY`. The other keys are still written and the command exits 0. A new key changes every Server Action ID once, so pages already open in a browser fail on their next form submit until they reload.

To replace the key on purpose, pass `--replace-actions-key` (with `--all` on several servers, so they all get the same key):

```bash
nextdeploy secrets sync --all --replace-actions-key
```

If the stored key can't be read (the connection fails), the key isn't written and the command exits 1; run it again, or pass `--replace-actions-key` to write it anyway.

---

## Checks before deploy

During `nextdeploy plan` and `nextdeploy ship`, NextDeploy's introspection code (`shared/nextcore`) compares the external services it finds in your compiled bundles against the secrets you've configured:

- If it finds the Stripe SDK in `node_modules` but `STRIPE_SECRET_KEY` is missing, it warns you.
- If it finds Supabase or Prisma but `DATABASE_URL` is empty, it stops the deploy before broken code reaches production.
