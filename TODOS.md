# NextDeploy — Open Work

Only open items live here. When something ships, delete its entry; git history
keeps the record. Never paste credentials into this file.

Last reviewed: 2026-12-01.

---

## 1. Guided setup for root-only servers (needs a product decision)

`cli/cmd/prepare.go` (`rootCredentialBlocked`) refuses to provision over a `root`
SSH login unless `--allow-root` is passed. Many fresh VPS images only offer root,
so first-time users hit this wall.

Proposal: with the user's consent, use root once to create a `nextdeploy` user
(SSH key copied, sudoers entry validated with `visudo -c`), reconnect as that
user, run the normal plan, and record `ssh.user: nextdeploy`. Steps must be safe
to re-run. A non-interactive `--bootstrap-user[=<name>]` flag covers CI.

Open questions:
- Full sudo or a command allowlist for the new user?
- Should `prepare` ever offer to disable root SSH, or only recommend it?
- Keep `--allow-root` as an escape hatch? (Suggested: yes, but the error message
  points at the bootstrap first.)

---

## 2. Cloudflare (nextserver / Turbopack engine)

Found in the 2026-12-01 review. Ordered by risk. The legacy (webpack) engine is
maintenance-only: webpack builds get an upgrade notice, not parity work.

1. **Prerendered pages skip `proxy.ts`.** `runtime_src/nextserver/nextserver_driver.mjs`
   serves SSG HTML and `/public/*` from R2 before `NextNodeServer` runs, so
   proxy auth and next.config `redirects`/`headers` don't apply to those pages.
   Only short-circuit when the app has no proxy/middleware and no redirect/header
   rules, and drop the non-Next `/public/<key>` route.
2. **On-demand revalidation doesn't clear pages.** `cf_cache_handler.mjs` `get()`
   ignores `x-next-cache-tags` (page entries) and `ctx.tags`/`softTags` (fetch
   entries), so `revalidatePath`/`revalidateTag` keep serving stale content.
   The driver's `manifest.isr.pathTags` check reads a field that is never emitted.
3. **`"use cache"` falls back to in-memory.** The handler is registered under
   `Default`/`Remote`; Next reads `DefaultCache`/`RemoteCache` and expects the V2
   handler interface.
4. **`require()` of node builtins returns a namespace object.** In
   `adapter/adapter.go` (node-native wrapper), `require("events")` is not a
   constructor, which breaks `ws`, `node-fetch` v2 and similar CJS packages.
5. **`/_next/image` serves non-images.** `runtime_src/image.mjs` doesn't check
   the upstream content type, doesn't negotiate `Accept`, and doesn't limit
   `w` to the configured sizes.
6. **`bundle.wasm_modules` and `bundle.vfs_include` are accepted but do nothing.**
   Wasm imports compile to a path string; `CompileOpts.VFSInclude` is never read.
   VFS files over 2 MiB are dropped silently.
7. **Smaller items**
   - Secrets Store sync always POSTs secrets (no update path; lookup not paginated).
   - D1 migrations: no lock, no checksum, no per-file transaction.
   - DNS: drift on multi-value A/AAAA/TXT records makes apply fail; MX priority
     isn't compared.
   - R2 custom domain: a 409 is treated as success even if another bucket owns it.
   - `tail`: one goroutine leaks per reconnect.
   - No test pins release pruning to after a live Worker in `DeployCompute`.
