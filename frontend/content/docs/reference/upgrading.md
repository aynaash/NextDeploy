---
title: Upgrading to 3.0
lede: "Two changes in 3.0 can stop a setup that worked on 2.x: the Cloudflare state key and stricter config loading. Each one, the error you'll see, and the fix. Plus: releases are signed from 3.0.0, and the Go module path is now /v3."
status: ready
sourceRef: cli/internal/serverless/cloudflare/state_sync.go, shared/config/load.go, shared/config/validate_cloudflare.go, shared/config/validate_cloudflare_bindings.go, shared/updater/download.go
related:
  - title: Self-update
    href: /docs/cli/self-update
  - title: Cloudflare bindings
    href: /docs/cloudflare/bindings
  - title: YAML configuration reference
    href: /docs/config/reference
---

## Overview

Most setups upgrade with `nextdeploy update` and nothing else. Two changes can make a command refuse after the upgrade. Both refuse before anything is built or changed, so nothing is half-deployed. Fix the cause and run the command again.

## The Cloudflare state key

This only affects you if you set `NEXTDEPLOY_CF_STATE_KEY`. That variable turns on the encrypted resource state that NextDeploy keeps in R2, so every machine and CI runner sees the same D1 databases, KV namespaces and queues.

### What changed

`NEXTDEPLOY_CF_STATE_KEY` must now be base64 or hex of at least 32 random bytes. Before 3.0, any text of 32 characters or more worked, because NextDeploy hashed it once with SHA-256 to get the key. A passphrase hashed once can be guessed offline by anyone who gets a copy of the state file. A random key can't.

### What you'll see

If your key is a passphrase, NextDeploy can still read the state with it, but `ship` and `plan` stop before they write:

```text
DEPRECATED: NEXTDEPLOY_CF_STATE_KEY is a passphrase, not a random key; generate a random key (generate one with: openssl rand -base64 32)
```

followed by:

```text
NEXTDEPLOY_CF_STATE_KEY is a passphrase, not a random key. NextDeploy reads state with it but no longer writes with it, because a passphrase hashed once with SHA-256 can be guessed offline by anyone holding the state file. Generate a key (openssl rand -base64 32), set it as NEXTDEPLOY_CF_STATE_KEY on every machine and CI runner, and move the old value to NEXTDEPLOY_CF_STATE_KEY_LEGACY: the next deploy re-encrypts the state under the new key.
```

It refuses before anything is provisioned. A deploy that created resources and then couldn't record them would leave them orphaned. `destroy` skips the recorded resources and reports `resource state sync: ...`.

A key shorter than 32 characters is refused outright:

```text
NEXTDEPLOY_CF_STATE_KEY must contain at least 32 bytes (generate one with: openssl rand -base64 32)
```

### The fix

```bash
# 1. Keep the old value, so the existing state can still be read
export NEXTDEPLOY_CF_STATE_KEY_LEGACY="<your old NEXTDEPLOY_CF_STATE_KEY>"

# 2. Make a random key
export NEXTDEPLOY_CF_STATE_KEY="$(openssl rand -base64 32)"

# 3. Deploy once: the state is re-encrypted under the new key
nextdeploy ship
```

Set both variables the same way on every machine and CI runner that deploys this app (in CI, as repository secrets). The next deploy reads the state with the old key and writes it back under the new one. After every machine has deployed once, you can remove `NEXTDEPLOY_CF_STATE_KEY_LEGACY`.

A key made with `openssl rand -hex 32` works too. A value with too few distinct bytes (32 zero bytes, `aaaa...` in hex) counts as a passphrase.

## Config is checked when it loads

### What changed

`nextdeploy.yml` is now checked when any command loads it, not when a command gets to the part that uses a value. Before 3.0, a typo like `target_type: vsp` loaded fine, and then each command did something different with it: `destroy` and `rollback` said `unknown target_type` only once they ran, and `secrets` fell back to VPS.

### Targets

`target_type`, `target` and `serverless.provider` must be a known value. Case and surrounding spaces are ignored, and an empty value still means the default.

```text
⚠️ target_type "vsp" is not valid: use vps or serverless
⚠️ serverless.provider "gcp" is not valid: use aws or cloudflare
```

Fix the value in `nextdeploy.yml`.

### Missing Cloudflare ids

The ids a Worker upload needs are now checked at load too, so a missing one fails before the build instead of after it:

| Entry | Needs |
| :--- | :--- |
| `bindings.d1`, `bindings.hyperdrive` | `id` or `ref` |
| `bindings.kv` | `namespace_id` (or `id`) or `ref` |
| `bindings.secrets_store` | `secret_name`, and `store_id` or `ref` |
| `bindings.dispatch_namespaces` | `namespace` or `ref` |
| `bindings.mtls_certificates` | `certificate_id` |
| `bindings.ratelimit` | `namespace_id`, and a `limit` of 1 or more |
| `resources.r2`, `d1`, `kv`, `secrets_store`, `dispatch_namespaces` | `name` |
| `resources.ai_gateway` | `slug` |
| `resources.dns` | `zone`, `name` and `content` |
| `resources.zone_settings` | `zone`; `min_ttl: 1` is refused |

The error names the entry and the key:

```text
serverless.cloudflare.bindings.d1[DB]: id or ref is required
serverless.cloudflare.bindings.ratelimit[LIMITER]: namespace_id is required
serverless.cloudflare.resources.dns[www]: zone, name and content are required
```

A `ref` points at a resource NextDeploy creates for you under `resources`, so you don't need to copy ids around. See [Cloudflare bindings](/docs/cloudflare/bindings).

## Releases are signed

From v3.0.0, every release's `checksums.txt` is signed with minisign, and `nextdeploy update` checks the signature with the public key built into the binary before it trusts any checksum. A release from v3.0.0 on without a signature is refused:

```text
checksums.txt is not signed: v3.0.0 has no checksums.txt.minisig, and every release from v3.0.0 on is signed
```

A signature that doesn't match the key is refused too (`checksums.txt signature does not verify against the NextDeploy release key`). Both mean the release was changed after it was published, or signed by someone else: don't install it.

Updating to a release older than v3.0.0 still works, with a warning that its checksums aren't signed. The check runs in the binary doing the update, so it protects updates made from 3.0 onwards; the update from 2.x to 3.0 itself is checked the old way, against the checksum alone.

## The Go module is /v3

This only matters if you install with `go install` or import NextDeploy's packages. The module path is now `github.com/aynaash/nextdeploy/v3`, because Go only accepts a v3 tag on a module whose path ends in `/v3`. The old path stays on 2.x:

```bash
go install github.com/aynaash/nextdeploy/v3/cli@latest
```

`install.sh`, Homebrew and `nextdeploy update` are unaffected: they install the release binary.

