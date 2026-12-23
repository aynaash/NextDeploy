---
title: Cloudflare API Token Permissions
lede: Which Cloudflare API Token permissions NextDeploy needs and why, how to scope the token, how to pass it in (including Doppler), and what to do when it fails.
status: ready
sourceRef: cli/internal/serverless/cloudflare/, shared/config/
related:
  - title: Cloudflare Quickstart
    href: /docs/cloudflare/quickstart
  - title: Cloudflare Overview
    href: /docs/cloudflare/overview
  - title: Cloudflare DNS
    href: /docs/cloudflare/dns
  - title: Bindings
    href: /docs/cloudflare/bindings
---

NextDeploy talks to Cloudflare's REST APIs to deploy Workers, sync versioned static assets to R2, reconcile bindings (D1, KV, Queues, Vectorize, AI, Hyperdrive), attach custom domains, and purge edge caches after a deploy.

For all of that it needs an API Token with the right permissions.

---

## 1. Quick reference: recommended token permissions

When you create a custom API Token in the [Cloudflare Dashboard](https://dash.cloudflare.com/profile/api-tokens), give it these permissions:

| Scope | Permission Group | Access Level | Why NextDeploy Needs It |
| :--- | :--- | :--- | :--- |
| **Account** | **Workers Scripts** | **Edit** | Upload and publish the compiled `worker.mjs` bundle and secrets. |
| **Account** | **Workers R2 Storage** | **Edit** | Provision R2 asset buckets and upload static `.html`, `.rsc`, and `/_next/` files. |
| **Account** | **Account Settings** | **Read** | Automatically detect and resolve your Cloudflare Account ID. |
| **Zone** | **Zone** | **Read** | Look up your domain's Zone ID for custom domain routing. |
| **Zone** | **DNS** | **Edit** | Automatically attach and configure custom domains (`app.example.com`). |
| **Zone** | **Cache Purge** | **Purge** | **Required for zero-stale releases.** Automatically invalidates CDN edge caches on ship. |
| **Zone** | **Workers Routes** | **Edit** | Attach route patterns and custom domain bindings. |

### Optional binding permissions (only if declared in `nextdeploy.yml`)

If your app declares more bindings under `serverless.cloudflare.bindings`, add the matching permissions:

| Binding in `nextdeploy.yml` | Cloudflare Permission | Access Level |
| :--- | :--- | :--- |
| `kv:` | **Account → Workers KV Storage** | **Edit** |
| `d1:` | **Account → D1** | **Edit** |
| `queues:` | **Account → Workers Queues** | **Edit** |
| `vectorize:` | **Account → Workers Vectorize** | **Edit** |
| `ai:` | **Account → Workers AI** | **Read / Edit** |
| `hyperdrive:` | **Account → Workers Hyperdrive** | **Edit** |

---

## 2. User API Tokens vs. Account API Tokens

> [!IMPORTANT]
> Always create a **User API Token** (`My Profile → API Tokens`), **not** an Account API Token (`Manage Account → Account API tokens`).

Cloudflare has two kinds of tokens:
1. **User API Tokens (`cfut_...`):** created at `https://dash.cloudflare.com/profile/api-tokens`. They can reach both Account-level resources (Workers, R2) and Zone-level resources (DNS, Cache Purge). NextDeploy is built around this kind.
2. **Account API Tokens (`cfat_...`):** created at `Manage Account → Account API tokens`. They are scoped to account administration and often fail on Zone operations like `POST /zones/:id/purge_cache`.

---

## 3. Creating the token in Cloudflare

1. Log into the Cloudflare Dashboard and go to [My Profile → API Tokens](https://dash.cloudflare.com/profile/api-tokens).
2. Click **Create Token**.
3. Under *Custom Token* (at the bottom), click **Get started**.
4. Set a **Token name** (e.g. `NextDeploy Deployer`).
5. Under **Permissions**, add these policies:

   **Account Permissions:**
   * `Account` → `Workers Scripts` → `Edit`
   * `Account` → `Workers R2 Storage` → `Edit`
   * `Account` → `Account Settings` → `Read`
   * *(Optional: Add KV, D1, Queues, Vectorize if your project uses them)*

   **Zone Permissions:**
   * `Zone` → `Zone` → `Read`
   * `Zone` → `DNS` → `Edit`
   * `Zone` → `Cache Purge` → `Purge`
   * `Zone` → `Workers Routes` → `Edit`

6. Under **Account Resources**, select:
   * **Include** → **All accounts** (or your specific account).
7. Under **Zone Resources**, select:
   * **Include** → **All zones** (or your specific domains).
8. Click **Continue to summary**.
9. On the summary page, check the permissions and click **Create Token**.
10. Copy the token now. Cloudflare will not show it again.

---

## 4. Passing in credentials

### Option A: Doppler (recommended for teams and production)
Store your token in Doppler:
```bash
doppler secrets set CLOUDFLARE_API_TOKEN="cfut_your_token_here"
```
Deploy via Doppler:
```bash
doppler run -- nextdeploy ship
```

### Option B: local environment variables
Export the token in your shell or CI runner:
```bash
export CLOUDFLARE_API_TOKEN="cfut_your_token_here"
# Optional: if you have multiple accounts, you can specify your Account ID:
export CLOUDFLARE_ACCOUNT_ID="your_account_id_here"
```

### Option C: NextDeploy credential store
Store the token encrypted in your OS keychain:
```bash
nextdeploy creds set --provider cloudflare
```

### Checked before the build
Right after the Cloudflare login, before `next build`, `ship` checks that the token can do what `nextdeploy.yml` needs: one cheap read each for Workers Scripts and R2 (every deploy), D1 and KV (when you bind or declare them), and the zone of `app.domain` on a production deploy. If the token can read its own permissions, it also checks Zone → Cache Purge, unless `cache_purge.strategy` is `none`. Each missing permission is named with the setting that needs it, and the deploy stops with `stage: "preflight"`. A check that fails for another reason (a 5xx, the network) is only a warning.

`next build` itself never sees your deploy credentials. NextDeploy removes `CLOUDFLARE_API_TOKEN`, `CLOUDFLARE_API_KEY`, `CF_API_TOKEN`, `R2_ACCESS_KEY_ID`, `R2_SECRET_ACCESS_KEY`, `R2_PARENT_ACCESS_KEY_ID`, `NEXTDEPLOY_CF_STATE_KEY`, `NEXTDEPLOY_DNS_API_TOKEN`, `DOPPLER_TOKEN` and `NEXTDEPLOY_DOPPLER_TOKEN` from its environment, because every dependency can run code during the build. If your app needs R2 or Cloudflare access while building, give it a separate key under another name.

### Keep the token out of the Worker
The deploy token is for deploys. The running Worker never needs it, and if it's one of the app's secrets, code in the app (or anyone who gets the app to run code) can change your account with it. When a secret pushed to the Worker holds the exact value of the token or R2 secret key the deploy is using, whatever it's called, `ship` warns right after the Cloudflare login, before the build. It compares the values in memory and never prints them:

```
WARN Worker secret MY_CF_COPY holds this deploy's Cloudflare credential, so the running app could change your account. ...
```

Remove it from the app's secrets and keep the token for deploys only, in the shell, in CI, or with `nextdeploy creds set --provider cloudflare`. If the app does call the Cloudflare API, give it its own token with only the permissions it uses. The deploy still pushes the secret after the warning. Removing it from the app's secrets doesn't remove it from the Worker: run `nextdeploy secrets unset <NAME>` (see [Secrets you stop pushing](/docs/secrets/doppler#secrets-you-stop-pushing)).

---

## 5. Troubleshooting

### Checking that the token works
To see whether Cloudflare accepts your token, run:

```bash
curl -s -H "Authorization: Bearer $CLOUDFLARE_API_TOKEN" \
  https://api.cloudflare.com/client/v4/user/tokens/verify | jq .
```
Expected output:
```json
{
  "result": { "id": "...", "status": "active" },
  "success": true,
  "errors": [],
  "messages": [{ "code": 10000, "message": "This API Token is valid and active" }]
}
```

### Error: `401 Unauthorized` on cache purge
```text
ERROR 💥 Cache invalidation failed (non-fatal): cache purge failed:
POST "https://api.cloudflare.com/client/v4/zones/:id/purge_cache": 401 Unauthorized
{"code": 10000, "message": "Authentication error"}
```
**Cause:** Your API Token is missing **Zone → Cache Purge → Purge**, or you are using an Account API Token (`cfat_...`) instead of a User API Token (`cfut_...`).  
**Fix:** Edit your token at `My Profile → API Tokens`, add `Zone → Cache Purge → Purge`, and click **Update Token**.

### Error: `403 Forbidden` on Worker upload
```text
ERROR 💥 Worker upload failed: 403 Forbidden
```
**Cause:** The token lacks `Account → Workers Scripts → Edit`.  
**Fix:** Add `Account → Workers Scripts → Edit` to the token and check that the account ID is the account you're deploying to.
