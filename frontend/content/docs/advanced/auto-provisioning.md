---
title: Auto-Provisioning
lede: "You declare resources in nextdeploy.yml. nextdeploy plan shows the drift, and nextdeploy ship creates and wires the Cloudflare and AWS resources."
status: ready
sourceRef: cli/internal/serverless/cloudflare/resources.go, cli/internal/serverless/cloudflare/plan.go, cli/cmd/plan.go, cli/internal/serverless/cloudflare/d1.go, cli/internal/serverless/cloudflare/d1_split.go
related:
  - title: Cloudflare Bindings
    href: /docs/cloudflare/bindings
  - title: CLI Reference
    href: /docs/cli/reference
  - title: MCP Server
    href: /docs/mcp/server
---

## Infrastructure without Terraform

A serverless deployment usually means hundreds of lines of HashiCorp HCL (Terraform/OpenTofu) or a vendor's own YAML stack (Serverless Framework, SST).

NextDeploy does it without any extra tool:
1. You list the cloud resources your app needs in `nextdeploy.yml`.
2. NextDeploy asks the live provider APIs (Cloudflare API or AWS SDK) what exists.
3. It computes a diff (`CREATE`, `UPDATE`, `NOOP`, `DELETE`).
4. When you confirm (or automatically in CI/CD with `nextdeploy ship`), it provisions the resources in parallel and binds their IDs/ARNs into your app's runtime.

```mermaid
flowchart TD
    Config["nextdeploy.yml Spec"] --> Engine["NextDeploy Reconciliation Engine"]
    Live["Live Provider APIs: Cloudflare / AWS"] --> Engine
    State["Encrypted State: .nextdeploy/cf-state.json.enc"] --> Engine
    Engine --> Diff{"Compute Drift"}
    Diff -->|"No Changes"| Safe["Zero API Calls / Deploy Instantly"]
    Diff -->|"Drift Detected"| Plan["Display Plan & Diff"]
    Plan --> Apply["Auto-Provision Missing Resources & Update Encrypted State"]
```

---

## What it can provision

### 1. Cloudflare
NextDeploy creates and wires these Cloudflare services through the Cloudflare v4 REST API:
- **R2 buckets**: S3-compatible asset buckets (`assets_bucket`) and user data buckets with CORS and lifecycle policies.
- **KV namespaces**: key-value stores for edge caching, metadata, and feature flags.
- **D1 databases**: serverless SQLite at the edge, with migration tracking.
- **Queues**: message queues, with the Dead-Letter Queue (DLQ) bound for you.
- **Hyperdrive configs**: connection pooling and read caching for PostgreSQL databases hosted anywhere.
- **Custom domains**: edge routing (`AAAA 100::`) and managed SSL/TLS edge certificates.

### 2. AWS
NextDeploy creates and wires these AWS services with the AWS SDK for Go v2:
- **S3 asset buckets**: private buckets with CloudFront Origin Access Control (OAC) policies.
- **IAM roles and policies**: least-privilege Lambda execution roles that can write CloudWatch logs.
- **Lambda functions and aliases**: Node.js 20/22 runtime, memory limits, and alias routing.
- **CloudFront distributions**: separate cache behaviors for static chunks (`/_next/static/*`) and dynamic API routes.
- **ACM SSL certificates**: DNS validation for custom domains, done in Route53 or printed as instructions for external DNS.

---

## Encrypted state (`.nextdeploy/cf-state.json.enc`)

NextDeploy keeps a small local state file so repeat deploys are fast and idempotent, without a shared state database:
- Resource UUIDs, ARNs, and creation timestamps are stored in `.nextdeploy/cf-state.json.enc`.
- The file is encrypted with **AES-256-GCM**, using a key derived from your Cloudflare API token, or from `NEXTDEPLOY_CF_STATE_KEY` when that is set.
- `.nextdeploy/` is in `.gitignore`, so secrets and infrastructure state stay out of your git repository.
- In CI/CD, where there is usually no state file, NextDeploy compares `nextdeploy.yml` against the live provider APIs and rebuilds the state.

### Sharing state across a team (`NEXTDEPLOY_CF_STATE_KEY`)

Set `NEXTDEPLOY_CF_STATE_KEY` to the same value on every machine and CI runner, and the state is also kept, encrypted, in your R2 bucket, so everyone deploys from the same record. The value must be a random key, at least 32 bytes as base64 or hex:

```bash
openssl rand -base64 32
```

NextDeploy derives the encryption key from it with HKDF-SHA256. Older versions accepted any 32-character text and hashed it once with SHA-256, which anyone holding the state file could try to guess offline. Such a passphrase still decrypts the state, so nothing is lost, but NextDeploy no longer writes with it: `ship`, `plan` and `destroy` stop before changing anything, with a deprecation message and the steps below. To move to a random key:

1. Generate a key with `openssl rand -base64 32`.
2. Set it as `NEXTDEPLOY_CF_STATE_KEY` everywhere, and put the old value in `NEXTDEPLOY_CF_STATE_KEY_LEGACY`.
3. Deploy. The local and R2 state are read with the old value and written back under the new key.
4. Once every machine has deployed, remove `NEXTDEPLOY_CF_STATE_KEY_LEGACY`.

If your old value was already a random base64 or hex key, nothing to do: the next deploy moves the state to the new derivation by itself. Machines still running an older NextDeploy can't read the state after that, so upgrade the whole team together.

---

## Checking drift first (`nextdeploy plan`)

Before changing anything, run `nextdeploy plan` to see exactly what would change:

```bash
# Preview what resources will be created or modified
nextdeploy plan

# In CI/CD pipelines, exit with code 2 if infrastructure drift is detected
nextdeploy plan --detailed-exitcode
```

### Example plan output

```text
NextDeploy Infrastructure Plan (Cloudflare Target)
Reconciling nextdeploy.yml against account: 9a8b7c6d5e4f3a2b1c0d...

  + CREATE  R2 Bucket       "nextdeploy-prod-assets" (Region: WNAM)
  + CREATE  KV Namespace    "APP_CACHE" (ID to be generated)
  ~ UPDATE  Hyperdrive      "pg-prod" (Origin: aws.postgres.internal -> pool size 20)
  = NOOP    D1 Database     "users-db" (ID: 4d2e1a8f-...)
  + BIND    Worker -> R2    Binding: ASSETS_BUCKET
  + BIND    Worker -> KV    Binding: CACHE

Plan: 2 to add, 1 to change, 0 to destroy.
```

---

## A fuller example

Here is a production `nextdeploy.yml` that provisions several resources at once:

```yaml
version: "1.0"
target_type: serverless

app:
  name: saas-dashboard
  domain: app.mycompany.com
  environment: production

serverless:
  provider: cloudflare
  cloudflare:
    compatibility_date: "2026-12-01"
    custom_domains:
      - hostname: app.mycompany.com
        zone_name: mycompany.com
    resources:
      r2:
        - name: saas-user-uploads
          binding: UPLOADS
          protect: true
      kv:
        - name: app-cache
          binding: CACHE
      d1:
        - name: core-db
          binding: DB
          migrations_dir: ./migrations
          protect: true
      queues:
        - name: email-jobs
          binding: EMAIL_QUEUE
        - name: email-jobs-dlq
      hyperdrive:
        - name: primary-db
          binding: HYPERDRIVE
          origin_env: DATABASE_URL
    bindings:
      queues:
        consumers:
          - queue: email-jobs
            dead_letter_queue: email-jobs-dlq
```

---

## D1 migrations

With `migrations_dir` set on a D1 resource, every `ship` (unless `--no-provision`) and `apply` runs the `.sql` files in that folder that haven't run yet, in file-name order (`0000_init.sql`, `0001_users.sql`, as drizzle-kit names them). Each file runs once. Its name is recorded in a `_nextdeploy_migrations` table in the database. A database that Wrangler migrated before keeps its history: names already in Wrangler's `d1_migrations` table are copied over and not run again.

### One statement at a time

D1 doesn't accept `BEGIN`/`COMMIT`, and it doesn't promise that a request with several statements is undone when one of them fails. So a file can't run as one transaction. If it ran as one request and failed halfway, its first statements could stay applied with the file unrecorded, and the next deploy would run them again and fail with `table already exists`.

So NextDeploy splits each file into statements and sends them one per request. Each statement goes in the same request as a row in `_nextdeploy_migration_progress` that records it (file name, statement number, SHA-256 of the file). Once the last statement has run, the file is recorded in `_nextdeploy_migrations` and its progress rows are deleted. The splitter knows about semicolons inside strings, quoted names, comments and `CREATE TRIGGER ... BEGIN ... END` bodies.

### When a statement fails

The deploy stops and says where:

```text
apply migration 0002_orders.sql statement 3 of 5 (the next deploy resumes here; statements before it are recorded and will not run again): ...
```

Fix the cause (often the statement itself, or data it didn't expect) and deploy again. Statements 1 and 2 are skipped and it starts at statement 3.

Fixing the statement means editing the file, and that changes its hash. A file that was partly applied and then edited is refused, because running the rest of the new file on top of the start of the old one could apply a mix of the two:

```text
migration was partly applied: 0002_orders.sql ran 2 of its statements, then the file changed since. Restore the file as it was, or finish the migration by hand and delete its rows from _nextdeploy_migration_progress
```

You have two ways out:

- Restore the file exactly as it was, fix what made the statement fail outside the file (for example the data), and deploy again. It resumes where it stopped.
- Or finish the migration by hand: run the remaining statements with `wrangler d1 execute`, then record the file as applied and clear its progress, the same two statements NextDeploy runs after a file's last statement:
  ```sql
  INSERT OR IGNORE INTO _nextdeploy_migrations (name, applied_at) VALUES ('0002_orders.sql', datetime('now'));
  DELETE FROM _nextdeploy_migration_progress WHERE name = '0002_orders.sql';
  ```
  If you only delete the progress rows, the next deploy runs the edited file again from its first statement.

---

## Removing resources (`nextdeploy destroy`)

When you're done with a staging environment, or want to test a teardown:

```bash
# Interactive teardown with safety confirmation prompt
nextdeploy destroy

# Non-interactive force destroy in automated ephemeral CI branches
nextdeploy destroy --force
```

`nextdeploy destroy` reads `.nextdeploy/cf-state.json.enc`, empties dependent R2 buckets, detaches custom domains, deletes Worker bindings, and then removes the cloud resources.

---

## AI agents and MCP

If an AI coding agent (Cursor, Claude Code, Antigravity) is driving your infrastructure, it calls the `nextdeploy_plan` MCP tool to check drift and review the proposed changes as JSON. It should run `nextdeploy_ship` only after confirming nothing destructive will happen to production data stores.
