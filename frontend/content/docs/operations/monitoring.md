---
title: Monitoring and health checks
lede: "Keep an eye on live deployments with nextdeploy status, live logs, SmokeVerify checks after each deploy, HTML deploy reports, Prometheus metrics, and alerts."
status: ready
sourceRef: cli/cmd/status.go, cli/cmd/logs.go, cli/cmd/logs_traffic.go, shared/traffic/analyzer.go, cli/internal/serverless/smoke.go, cli/internal/serverless/resource_view.go
related:
  - title: Audit Log
    href: /docs/operations/audit-log
  - title: CI/CD Pipelines
    href: /docs/operations/ci-cd
  - title: Troubleshooting
    href: /docs/reference/troubleshooting
---

## What you get

Monitoring works the same way whether you deploy to a VPS, Cloudflare Workers, or AWS Lambda:

1. **`nextdeploy status`:** the current release ID, git hash, uptime, memory and CPU use, and active port.
2. **Logs from one command:** `nextdeploy logs` tails systemd journald on a VPS, CloudWatch Logs on AWS, or Tail Workers on Cloudflare.
3. **`SmokeVerify`:** after a serverless deploy, it checks that your public URLs answer. With `--verify` a failed check fails the deploy.
4. **Deploy reports:** an HTML report of every deploy in `.nextdeploy/reports/`.

Prometheus metrics and alert webhooks are not built yet. They're on the [roadmap](/docs/roadmap).

---

## Status and logs

### Check status (`nextdeploy status`)

```bash
# Output human-readable terminal table
nextdeploy status

# Output structured JSON for AI agents and automated monitors
nextdeploy status --json
```

Sample output:
```text
App: saas-dashboard
Target: VPS (203.0.113.10)
Release: 2026-11-23_14-20-00 (Git: 8f4a1c2 - "feat: add stripe checkout")
Uptime: 4h 12m
Status: HEALTHY (HTTP 200 OK - 14ms)
Memory: 184MB / 1024MB (18.0%)
CPU: 2.1%
Active Port: 3002 (Caddy routing via 127.0.0.1:3002)
Historical Releases: 5 retained (Rollback target: 2026-11-23_10-15-00)
```

### Tail logs (`nextdeploy logs`)

```bash
# Stream live logs (follow mode is default)
nextdeploy logs

# Filter by route path
nextdeploy logs --route /api/webhooks

# Stream daemon system logs
nextdeploy logs --daemon
```

- **VPS:** streams from `journalctl -u nextdeploy@<app> -f`.
- **Cloudflare:** connects to the Workers Trace/Tail WebSocket stream.
- **AWS Lambda:** tails `/aws/lambda/<app>-serverless` with CloudWatch Logs Live Tail.

### Who's visiting (`nextdeploy logs traffic`, VPS)

`nextdeploy logs` shows what your app printed. `nextdeploy logs traffic` shows who sent the requests. It reads Caddy's access log on the server and labels every request three ways.

```bash
nextdeploy logs traffic               # last 24h for your domain
nextdeploy logs traffic --since 7d --top 20
nextdeploy logs traffic --follow      # live, one labelled line per request
nextdeploy logs traffic --json        # for scripts and agents
```

**Who sent it:**

| Label | Meaning |
| :--- | :--- |
| `human` | A browser that behaves like one: it loads pages and the scripts, styles and images on them. |
| `verified-bot` | A crawler whose IP is proven to belong to its operator (Google, Bing, Apple, Yandex, Baidu, Ahrefs, Amazon, Huawei). |
| `declared-bot` | Says it's a bot and doesn't hide it (GPTBot, ClaudeBot, Bytespider…), but its operator publishes no way to check. |
| `fake-bot` | Claims to be a crawler like Googlebot, but the IP isn't the operator's. Usually a scraper hiding behind a trusted name. |
| `scanner` | Asks for paths no Next.js app has (`/.env`, `/wp-login.php`, `*.php`), gets blocked by the WAF 3+ times, or mostly gets 404s. |
| `automation` | curl, Python and other HTTP libraries, headless browsers, no user agent, or a browser user agent that opened 5+ pages without loading a single asset. |

Crawlers are checked the way Google and Bing document: reverse DNS on the IP must end in the operator's domain, and that name must resolve back to the same IP. A DNS timeout counts as `declared-bot`, never `fake-bot`, so a slow resolver can't brand a real crawler as fake.

**Who served it:** the Go sidecar stamps every response it touches, and Caddy logs those headers, so the report can split traffic by layer:

| Layer | Meaning |
| :--- | :--- |
| `caddy-static` | `/_next/static` or a `public/` file. Node never woke up. |
| `go-sidecar` | Prerendered HTML (`go-html`), RSC payload (`go-rsc`) or optimized image (`go-image`), with `HIT` or `STALE`. |
| `node` | The sidecar passed it to Node, with the reason: `middleware`, `query-string`, `not-prerendered`, `request-not-cacheable`, `image-disabled`. |
| `node-direct` | Node answered without the sidecar, because none is deployed or it was down. |
| `blocked` | Rejected before the app (WAF / 403). |
| `caddy-error` | Caddy couldn't reach the app (502/503/504). |

**Where it came from:** if the request came through Cloudflare, the country is Cloudflare's `CF-IPCountry` header. That header is only trusted when the connection really came from a Cloudflare IP, because anyone hitting your server directly can set it. Otherwise the country comes from the free [DB-IP Lite](https://db-ip.com) database, which `nextdeployd prepare` installs and refreshes every month (`sudo nextdeployd geoip update` does it by hand). IP Geolocation by DB-IP.

The report ends with the fake bots and scanners by IP, with sample paths and the reason for each label, so you can decide who to block. The analysis runs on the server; only the summary and those IPs come back over SSH.

If your domain is behind Cloudflare, Caddy needs to know Cloudflare's IP ranges to see the real visitor IP. NextDeploy sets this up (`trusted_proxies` in the main Caddyfile) on the next ship or prepare. Until then the report shows a warning, because every visitor looks like a Cloudflare edge IP.

---

## Checking the deploy (`SmokeVerify`)

After a serverless deploy (Cloudflare Workers or AWS), NextDeploy requests the root `/` of your domain and up to three of your static routes. Preview deploys without a custom domain probe the provider's preview URL instead. There is nothing to configure in `nextdeploy.yml`; the settings are fixed in the code (`cli/internal/serverless/smoke.go`):

- Each URL gets up to 3 attempts, 5 seconds apart, with a 10 second timeout per request.
- Any 2xx or 3xx response counts as healthy, and so do 401 and 403 (a login wall still means the app is up).
- Requests use the user agent `nextdeploy-smoke/1.0`.
- Next.js's internal error paths (`/_not-found`, `/_global-error`, `/_error`, `/404`, `/500`) are skipped.

By default a failed check only logs a warning; the deploy still counts as done. Pass `--verify` to make it fail the deploy instead, which is what you want in CI:

```bash
nextdeploy ship --verify
```

A failed `--verify` stops with an error. It doesn't roll back on its own; run `nextdeploy rollback` if you need to.

VPS deploys are checked differently: the new release has to pass a TCP check and an HTTP health check before the cutover happens at all. See [zero-downtime cutover](/docs/vps/atomic-cutover).

---

## HTML deploy reports

Every deploy writes a self-contained HTML report covering the architecture and DNS to `.nextdeploy/reports/`. The folder is gitignored, so deploys never leave your Git tree dirty.

- `.nextdeploy/reports/<app>-<timestamp>-report.html`: the report for that deploy. It never changes.
- `.nextdeploy/reports/<app>-latest.html`: always the current release.

The report shows:
- Git details (author, branch, commit message, commit hash).
- A summary of the Agent Trace session and its prompts.
- AWS resource ARNs or Cloudflare IDs.
- The exact DNS records to check.
- A latency waterfall from the SmokeVerify run.
