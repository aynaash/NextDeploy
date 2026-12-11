package prepare

import "github.com/aynaash/nextdeploy/v2/shared/caddy"

// Config file contents provisioned onto the host. Kept as package constants so
// the Go path and the (legacy) Ansible playbook can be diffed against one
// source of truth instead of drifting apart in two places.

// logrotateCaddy rotates everything Caddy and Coraza append to.
//
// copytruncate because Caddy holds the log file open: a plain rotate renames the
// inode and Caddy keeps writing to the old one until reload. copytruncate copies
// then truncates in place so the running process keeps its handle — the trade is
// a tiny race window (writes between copy and truncate are lost) versus a
// `postrotate systemctl reload caddy` that costs a reload. For access logs the
// race is the cheaper side.
//
//nolint:dupword // "su caddy caddy" is logrotate's `su <user> <group>`, not a typo
const logrotateCaddy = `/var/log/caddy/*.log {
  daily
  rotate 14
  compress
  delaycompress
  missingok
  notifempty
  copytruncate
  su caddy caddy
}
`

// logrotateNextdeployd rotates /var/log/nextdeployd/*.log (audit.log and
// nextdeployd.log).
//
// copytruncate because nextdeployd holds nextdeployd.log open for its lifetime
// (O_APPEND) and does not reopen log files on SIGHUP: renaming the inode
// without copytruncate would leave the daemon writing to an unlinked file until
// restart, while restarting during rotation could interrupt an active deploy.
const logrotateNextdeployd = `/var/log/nextdeployd/*.log {
  daily
  rotate 14
  compress
  delaycompress
  missingok
  notifempty
  copytruncate
  su root nextdeploy
}
`

// filterCaddyAuth bans on repeated 401/403 in Caddy's JSON access log.
//
// It keys on client_ip, not remote_ip: behind Cloudflare remote_ip is the
// Cloudflare edge, and banning it locks out every visitor routed through that
// edge. client_ip is the real visitor once caddy.GlobalOptions' trusted_proxies
// is in place (and equals remote_ip for direct traffic).
//
// The lookaheads require both fields on the line without assuming remote_ip
// textually precedes status. JSON guarantees no key order, so the older
// positional regex would have silently stopped matching after a Caddy format
// change — and you'd only find out while under attack.
const filterCaddyAuth = `[Definition]
failregex = ^(?=.*"status":\s*(401|403))(?=.*"client_ip":\s*"<HOST>").*$
ignoreregex =
`

// filterCaddyWAF bans IPs the Coraza WAF blocked.
//
// Coraza writes to audit.log, NOT access.log, so before this jail existed the
// WAF caught attacks that fail2ban never saw — two defensive layers that didn't
// talk to each other. A blocked request's serial audit entry (coraza-caddy v2,
// OWASP CRS 4) has one "[client ...] Coraza: Warning." line per rule that
// scored and a single "Access denied" line for the block itself:
//
//	[client "198.51.100.9"] Coraza: Access denied (phase 2). Inbound Anomaly Score Exceeded ...
//
// Only that line counts, so maxretry is blocked requests, not rule hits. In
// app.waf.mode: detect (the default) Coraza runs DetectionOnly: it writes the
// same entry with its Warning lines, including "Inbound Anomaly Score
// Exceeded", but never an "Access denied" line, so this jail bans no one —
// detect logs attacks without acting on them. block brings the bans back. The
// client is Caddy's client_ip, so behind Cloudflare it is the visitor, not
// the edge. The line carries no date: fail2ban takes the entry's section A
// header date. Verified with
//
//	fail2ban-regex /var/log/caddy/audit.log /etc/fail2ban/filter.d/caddy-waf.conf
const filterCaddyWAF = `[Definition]
failregex = ^\[client "<HOST>"\] Coraza: Access denied
ignoreregex =
`

// caddyBanAction is the fail2ban action that bans at the Caddy layer.
const caddyBanAction = "nextdeploy-caddy-ban"

// jailCaddyPath is the access-log jail. Its action line tells a later
// prepare which mode this host is in.
const jailCaddyPath = "/etc/fail2ban/jail.d/caddy.conf"

// actionCaddyBan bans by client_ip in Caddy (see caddy.BanSnippet).
//
// fail2ban's own actions ban in the firewall, by packet source. Behind
// Cloudflare every packet comes from a Cloudflare edge, so such a ban never
// matches the visitor fail2ban meant to ban. Caddy knows the visitor's IP, so
// nextdeployd caddy-ban writes it to Caddy's ban file and reloads Caddy.
// Each jail keeps its own list (<name>), so flushing one jail on stop leaves
// the other jail's bans alone.
const actionCaddyBan = `# Managed by nextdeployd prepare. Bans by client_ip in Caddy.
[Definition]
actionstart =
actionstop =
actioncheck =
actionflush = /usr/local/bin/nextdeployd caddy-ban flush --jail=<name>
actionban = /usr/local/bin/nextdeployd caddy-ban add --jail=<name> <ip>
actionunban = /usr/local/bin/nextdeployd caddy-ban remove --jail=<name> <ip>

[Init]
name = default
`

// jailFileBackend makes a jail read its logpath. Ubuntu 24.04's fail2ban
// package sets "[DEFAULT] backend = systemd" in jail.d/defaults-debian.conf,
// and a jail on the systemd backend ignores logpath and reads only the
// journal, where Caddy's access and audit logs never go: the jail would
// start, report "uses systemd", and never ban anyone.
const jailFileBackend = "backend  = auto\n"

// jailCaddy bans on repeated 401/403. Behind Cloudflare or a load balancer
// it bans through actionCaddyBan; otherwise through the distro's firewall
// banaction.
func jailCaddy(web webPolicy) string {
	return `[caddy]
enabled  = true
port     = http,https
filter   = caddy-auth
logpath  = /var/log/caddy/access.log
` + jailFileBackend + `maxretry = 5
bantime  = 3600
` + jailAction("caddy", web)
}

// jailCaddyWAF bans on Coraza intervention, the same way as jailCaddy.
func jailCaddyWAF(web webPolicy) string {
	return `[caddy-waf]
enabled  = true
port     = http,https
filter   = caddy-waf
logpath  = /var/log/caddy/audit.log
` + jailFileBackend + `maxretry = 3
bantime  = 7200
` + jailAction("caddy-waf", web)
}

// jailAction is the jail's action line: none (the distro default) for direct
// traffic, actionCaddyBan behind Cloudflare or a load balancer. Behind a load
// balancer the jail also ignores its addresses: a request without
// X-Forwarded-For (a health check, say) has the load balancer as client_ip,
// and banning it would lock every visitor out.
func jailAction(jail string, web webPolicy) string {
	if !web.bansInCaddy() {
		return ""
	}

	action := "action   = " + caddyBanAction + "[name=" + jail + "]\n"
	if web.access == WebAccessProxies && len(web.proxies) > 0 {
		action += jailIgnoreLine(web.proxies)
	}

	return action
}

// mainCaddyfile is the seed for /etc/caddy/Caddyfile.
//
// The daemon's CaddyManager.EnsureMainCaddyfile converges on exactly this shape
// at deploy time, but Caddy has to START before the first deploy — and it won't
// start against the distro's default welcome-page Caddyfile once a nextdeploy.d
// fragment lands, nor against no file at all. Seeding it here means the service
// is up and valid from the end of prepare.
//
// `order coraza_waf first` is what makes every generated fragment parseable;
// without the Coraza module present, Caddy rejects this file outright, which is
// why the module step runs before the service is started.
//
// The ban file is imported first: every fragment imports the snippet it
// defines, and Caddy only resolves a snippet defined earlier in the file.
func mainCaddyfile() string {
	return caddy.GlobalOptions() + "\n" + caddyBanImport() + caddyFragmentImport()
}

// caddyBanImport is the main Caddyfile line that loads fail2ban's bans.
func caddyBanImport() string {
	return caddy.BanImportDirective(caddy.BanFilePath)
}

// caddyFragmentImport is the main Caddyfile line that loads every app.
func caddyFragmentImport() string {
	return "import " + CaddyFragmentDir + "/*.caddy\n"
}

// caddyUnit is written ONLY when the package manager didn't supply one (the
// static-binary fallback path on hosts where neither the Cloudsmith repo nor
// COPR is reachable). The apt and COPR packages ship their own unit and we
// leave it alone.
const caddyUnit = `[Unit]
Description=Caddy web server
Documentation=https://caddyserver.com/docs/
After=network.target network-online.target
Requires=network-online.target

[Service]
User=root
ExecStart=/usr/local/bin/caddy run --config /etc/caddy/Caddyfile --adapter caddyfile
ExecReload=/usr/local/bin/caddy reload --config /etc/caddy/Caddyfile --adapter caddyfile
TimeoutStopSec=5s
Restart=on-failure
RestartSec=5s
LimitNOFILE=1048576

[Install]
WantedBy=multi-user.target
`

// daemonUnit runs nextdeployd itself.
//
// RuntimeDirectory/LogsDirectory are the load-bearing lines: systemd creates
// /run/nextdeployd (which holds the control socket) and /var/log/nextdeployd
// (audit log) with group `nextdeploy` before ExecStart, and cleans the runtime
// dir up on stop. Without them the daemon starts, fails to bind its socket in a
// directory that doesn't exist, and every CLI command reports "is nextdeployd
// running?" against a process that is, in fact, running.
//
// After/Wants caddy: the daemon reloads Caddy on every activation, so ordering
// it after the web server avoids a first-deploy race on a freshly booted host.
const daemonUnit = `[Unit]
Description=NextDeploy Daemon
Documentation=https://nextdeploy.org/docs
After=network.target caddy.service
Wants=caddy.service

[Service]
Type=simple
User=root
ExecStart=/usr/local/bin/nextdeployd --foreground=true
Restart=on-failure
RestartSec=5s
StandardOutput=journal
StandardError=journal
SyslogIdentifier=nextdeployd

RuntimeDirectory=nextdeployd
RuntimeDirectoryMode=0755
RuntimeDirectoryGroup=nextdeploy
LogsDirectory=nextdeployd
LogsDirectoryMode=0755
LogsDirectoryGroup=nextdeploy

# The daemon writes to /etc/caddy, /etc/systemd/system, /opt/nextdeploy,
# /run/nextdeployd and /var/log/nextdeployd, and chowns release trees to the
# service user — so the bounding set stays broad on purpose.
NoNewPrivileges=yes
CapabilityBoundingSet=CAP_DAC_OVERRIDE CAP_NET_BIND_SERVICE CAP_CHOWN CAP_FOWNER

[Install]
WantedBy=multi-user.target
`

// geoCron refreshes the GeoIP database on the 4th of each month (DB-IP
// publishes at the start of the month). A random minute spreads load off the
// top of the hour; failures leave the previous database in place.
//
//nolint:lll // a crontab entry is one line; wrapping it would change the job
const geoCron = `# Managed by nextdeployd prepare — refresh DB-IP Lite country database
SHELL=/bin/sh
PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
17 4 4 * * root /usr/local/bin/nextdeployd geoip update --path=/var/lib/nextdeploy/geo/dbip-country-lite.mmdb >/dev/null 2>&1
`
