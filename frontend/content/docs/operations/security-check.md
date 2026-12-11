---
title: Security check
lede: "How to tell if your VPS was hacked: nextdeploy security check looks for what intruders leave behind, and prepare closes the doors they come in through."
status: ready
sourceRef: cli/cmd/security.go, shared/hostsec/checks.go, shared/hostsec/integrity.go, daemon/internal/prepare/security_steps.go
related:
  - title: Monitoring & Health
    href: /docs/operations/monitoring
  - title: Security Model
    href: /docs/concepts/security
---

A server gets hacked in two steps: someone gets in, then they make sure they can come back. The second step leaves traces. `nextdeploy security check` looks for them.

```bash
nextdeploy security check
```

It connects over SSH, runs the checks on the server as root, and prints findings with the worst first:

| Severity | Means |
| :--- | :--- |
| `critical` | Probably compromised. Look now. |
| `high` | Either a door is open, or something changed that an attacker would change. |
| `medium` | Weaker than it should be. |
| `info` | Context, like who logged in recently. |

## Signs of a break-in

These come up as `critical`:

- **A crypto-miner is running** (xmrig, kinsing and friends). Mining is what most hacked VPSs end up doing.
- **A program is running from `/tmp` or `/dev/shm`.** Real software doesn't run from there. Dropped payloads do.
- **An extra account has UID 0**, which gives it full root power under a different name.
- **`/etc/ld.so.preload` is set.** Rootkits use it to hide processes and files.
- **An SSH login succeeded from an IP that was guessing passwords.** Failed attempts are normal background noise; a success right after them isn't.
- **Your deployed app files changed after deploy.** Each ship fingerprints the release before it starts, and stores the fingerprint where the app can't write. A modified `server.js`, a new file in `node_modules` or a `shell.php` in `public/` shows up here. Files Next.js writes on purpose (ISR pages, and its build cache in `.next/cache/` or your `distDir`'s `cache/`) are ignored. Any other directory named `cache`, such as one inside `node_modules`, is still checked.

## Changes since the baseline

`nextdeploy prepare` records a baseline of the things intruders change, right after it sets the server up. If there's no baseline yet, the first check records one. Each later check compares against it, and these come up as `high`:

- new SSH keys in any `authorized_keys`, shown with the same `SHA256:` fingerprint `ssh-keygen -lf` prints, so you can match them against your own keys
- new accounts that can log in
- new or changed sudo rules
- new or changed cron jobs
- new services enabled at boot. NextDeploy's own units (`nextdeployd.service` and one `nextdeploy-<app>-<release>.service` per deployed release) are left out; any other `nextdeploy-*` unit is reported.
- new programs listening on a public address

When a change is yours (you added a key, installed a package that brought a cron job), accept it:

```bash
nextdeploy security check --accept
```

## Open doors

The check also flags the ways servers usually get in: SSH that accepts passwords, root login with a password, no firewall, ports 80/443 open to everyone on a server behind Cloudflare (`app.behind_cloudflare`), or locked over IPv4 only while ufw leaves IPv6 open on a server with a public IPv6 address, an app that isn't behind Cloudflare on a server whose firewall only lets Cloudflare in (a warning, since its DNS may be proxied anyway), your app's Node port reachable from the internet, automatic security updates turned off, a pending reboot for a kernel update, fail2ban not running, and a clock that `timedatectl` says isn't synchronized (cached pages, TLS checks and logs all compare timestamps). Running `nextdeploy prepare` fixes all of them.

## The WAF

The check reads the Caddy site file of every app (`/etc/caddy/nextdeploy.d/<app>.caddy`) and reports what the Coraza WAF really does for it, which is `app.waf.mode` as of the app's last ship (see [The WAF](/docs/vps/caddy#the-waf)):

| What it finds | Severity |
| :--- | :--- |
| `block`: attacks get `403` | ok |
| `detect`: attacks are logged to `/var/log/caddy/audit.log`, not blocked | `medium` |
| `off`: no WAF | `high` |
| Coraza with no rules (the site was shipped before the rules were loaded) | `high` |

`detect` is the default for now, so most servers show the medium finding until you set `app.waf.mode: block` and ship. A site with no rules gets them on its next ship. `--json` lists every app's mode under `waf`:

```json
"waf": [{ "app": "shop", "mode": "detect" }, { "app": "old", "mode": "off", "no_rules": true }]
```

## What prepare hardens

`nextdeploy prepare` keeps the clock synced: it enables `systemd-timesyncd` (chrony on RHEL-family), unless chrony or ntpd already runs, in which case it leaves that alone. At the end it warns if `timedatectl` still says the clock isn't synchronized; check that outgoing UDP 123 is allowed.

It also does three more things, each built so it can't lock you out:

- **SSH: keys only.** Password login and root password login go off, through a drop-in file (`/etc/ssh/sshd_config.d/10-nextdeploy-hardening.conf`; delete it to undo). If the account running prepare has no SSH key yet, password login stays on and prepare tells you so. The config is checked with `sshd -t` before SSH reloads, and removed if it doesn't pass. Your open session stays connected.
- **Firewall.** It allows SSH on the port `sshd` actually uses, plus 80, 443 and 443/udp, and blocks everything else coming in (ufw on Debian/Ubuntu, firewalld on RHEL-family). With `app.behind_cloudflare: true`, 80 and 443 are allowed from Cloudflare's IP ranges only, and fail2ban bans in Caddy instead of the firewall (see [Behind Cloudflare](/docs/vps/caddy)). The SSH rule goes in before the firewall turns on. If prepare can't tell which port SSH uses, it leaves the firewall off rather than guess. This also closes your app's Node port, which otherwise listens on every interface and lets anyone skip Caddy and the WAF. Use `--skip-firewall` if the server serves other ports or your provider firewalls it.
- **Automatic security updates.** `unattended-upgrades` on Debian/Ubuntu, `dnf-automatic` set to security updates on RHEL-family. No automatic reboots: the security check tells you when one is due.

## Run it on a schedule

The exit code is `0` when there's nothing high or critical, `2` for high and `3` for critical, so a scheduled job can alert you:

```bash
nextdeploy security check --json > report.json || notify-me "security check: exit $?"
```

## What it can't do

The check runs on the server it's checking. An attacker who already has root can change what the server reports, delete logs, or edit the baseline. A clean report means none of the common signs are there. It doesn't prove the server is clean. If you see a `critical` finding, assume the worst: take a snapshot, rotate your app secrets and SSH keys, and rebuild the server from a fresh image rather than trying to clean it.
