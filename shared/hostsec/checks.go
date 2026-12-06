package hostsec

import (
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Options for a check run.
type Options struct {
	Baseline    Baseline
	HasBaseline bool
	// IntegrityDir holds release manifests (see WriteReleaseManifest).
	IntegrityDir string
	AppsDir      string
	LoginWindow  time.Duration
}

// Run executes every check.
func Run(s System, o *Options) *Report {
	opts := *o // defaults below must not leak into the caller's Options.
	if opts.LoginWindow == 0 {
		opts.LoginWindow = 7 * 24 * time.Hour
	}

	if opts.IntegrityDir == "" {
		opts.IntegrityDir = DefaultIntegrityDir
	}

	if opts.AppsDir == "" {
		opts.AppsDir = DefaultAppsDir
	}

	r := &Report{GeneratedAt: s.now().UTC()}
	if hn, err := s.read("/etc/hostname"); err == nil {
		r.Hostname = strings.TrimSpace(string(hn))
	}

	if opts.HasBaseline {
		r.BaselineAt = opts.Baseline.CreatedAt
	}

	add := func(fs ...Finding) { r.Findings = append(r.Findings, fs...) }

	add(checkSSH(s)...)
	fw := firewallActive(s)
	add(checkFirewall(fw))
	add(checkListeners(s, fw, &opts)...)
	add(checkProcesses(s)...)
	add(checkAccounts(s, &opts)...)
	add(checkSSHKeys(s, &opts)...)
	add(checkWatchedFiles(s, &opts)...)
	add(checkServices(s, &opts)...)
	add(checkLogins(s, opts.LoginWindow)...)
	add(checkUpdates(s)...)
	add(checkFail2ban(s)...)
	add(checkIntegrity(s, &opts)...)
	r.Finalize()

	return r
}

// ── SSH ──────────────────────────────────────────────────────────────────────.

func checkSSH(s System) []Finding {
	out, err := s.run("sshd", "-T")
	if err != nil {
		return []Finding{{Severity: Info, Check: "ssh", Title: "Couldn't read the SSH server config (sshd -T)"}}
	}

	cfg := map[string]string{}

	for line := range strings.SplitSeq(out, "\n") {
		if f := strings.Fields(line); len(f) >= 2 {
			if _, seen := cfg[strings.ToLower(f[0])]; !seen {
				cfg[strings.ToLower(f[0])] = strings.ToLower(f[1])
			}
		}
	}

	var fs []Finding
	if cfg["passwordauthentication"] == "yes" {
		fs = append(fs, Finding{
			Severity: High, Check: "ssh", Title: "SSH accepts passwords — brute-force is possible",
			Fix: "add your key (ssh-copy-id), then run `nextdeploy prepare` to switch SSH to keys only",
		})
	}

	if cfg["permitrootlogin"] == "yes" {
		fs = append(fs, Finding{
			Severity: High, Check: "ssh", Title: "root can log in over SSH with a password",
			Fix: "`nextdeploy prepare` sets PermitRootLogin prohibit-password (keys only)",
		})
	}

	if cfg["permitemptypasswords"] == "yes" {
		fs = append(fs, Finding{
			Severity: Critical, Check: "ssh", Title: "SSH allows accounts with EMPTY passwords",
			Fix: "set PermitEmptyPasswords no; run `nextdeploy prepare`",
		})
	}

	if len(fs) == 0 {
		fs = append(fs, Finding{Severity: OK, Check: "ssh", Title: "SSH is keys-only"})
	}

	return fs
}

// ── Firewall ─────────────────────────────────────────────────────────────────.

func firewallActive(s System) string {
	if out, err := s.run("ufw", "status"); err == nil && strings.Contains(out, "Status: active") {
		return "ufw"
	}

	if out, err := s.run("firewall-cmd", "--state"); err == nil && strings.TrimSpace(out) == "running" {
		return "firewalld"
	}

	if out, err := s.run("nft", "list", "ruleset"); err == nil && strings.Contains(out, "hook input") && strings.Contains(out, "drop") {
		return "nftables"
	}

	return ""
}

func checkFirewall(active string) Finding {
	if active == "" {
		return Finding{
			Severity: High, Check: "firewall", Title: "No firewall is active — every listening port is reachable from the internet",
			Fix: "run `nextdeploy prepare` (allows SSH, 80, 443 and denies the rest)",
		}
	}

	return Finding{Severity: OK, Check: "firewall", Title: active + " is active"}
}

// ── Listening ports ──────────────────────────────────────────────────────────.

type listener struct {
	proto, addr, proc string
	port              int
	public            bool
}

func (l listener) baselineKey() string { return l.proc + "/" + l.proto }

var procNameRE = regexp.MustCompile(`\(\("([^"]+)"`)

// listeners parses `ss -H -tulpn`.
func listeners(s System) []listener {
	out, err := s.run("ss", "-H", "-tulpn")
	if err != nil {
		return nil
	}

	var ls []listener

	for line := range strings.SplitSeq(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 5 {
			continue
		}

		local := f[4]

		i := strings.LastIndexByte(local, ':')
		if i < 0 {
			continue
		}

		port, err := strconv.Atoi(local[i+1:])
		if err != nil {
			continue
		}

		host := strings.Trim(local[:i], "[]")
		if j := strings.IndexByte(host, '%'); j >= 0 {
			host = host[:j]
		}

		l := listener{proto: f[0], addr: local, port: port, public: isPublicBind(host)}
		if m := procNameRE.FindStringSubmatch(line); m != nil {
			l.proc = m[1]
		} else {
			l.proc = "?"
		}

		ls = append(ls, l)
	}

	return ls
}

func isPublicBind(host string) bool {
	if host == "*" || host == "" {
		return true
	}

	a, err := netip.ParseAddr(host)
	if err != nil {
		return true
	}

	a = a.Unmap()

	return !a.IsLoopback()
}

var (
	expectedPublic = []string{"sshd", "sshd-session", "caddy", "systemd-resolve", "chronyd", "dhclient", "systemd-network", "systemd-timesyn", "ntpd"}
	appProcs       = []string{"node", "bun", "next-server", "MainThread"}
)

func checkListeners(s System, fw string, opts *Options) []Finding {
	var (
		fs              []Finding
		unexpected, app []string
	)

	for _, l := range listeners(s) {
		if !l.public || slices.Contains(expectedPublic, l.proc) {
			continue
		}

		desc := fmt.Sprintf("%s %s (%s)", l.proto, l.addr, l.proc)
		if slices.Contains(appProcs, l.proc) {
			app = append(app, desc)

			continue
		}

		if opts.HasBaseline && slices.Contains(opts.Baseline.Listeners, l.baselineKey()) {
			continue
		}

		unexpected = append(unexpected, desc)
	}

	if len(app) > 0 {
		if fw == "" {
			fs = append(fs, Finding{
				Severity: High, Check: "listeners", Title: "Your app's Node port is reachable directly from the internet, bypassing Caddy and the WAF",
				Detail: app, Fix: "run `nextdeploy prepare` to enable the firewall",
			})
		} else {
			fs = append(fs, Finding{Severity: Info, Check: "listeners", Title: "App ports listen on all interfaces; the firewall keeps them private", Detail: app})
		}
	}

	if len(unexpected) > 0 {
		sev, title := High, "Unexpected program listening on a public address"
		if !opts.HasBaseline {
			sev, title = Medium, "Programs listening on a public address (check you expect them)"
		}

		if fw != "" {
			sev = Medium
			title += " (the firewall may block it)"
		}

		fs = append(fs, Finding{
			Severity: sev, Check: "listeners", Title: title, Detail: unexpected,
			Fix: "if you don't recognize one, find it with `sudo ss -tulpn` and `ls -l /proc/<pid>/exe`",
		})
	}

	if len(fs) == 0 {
		fs = append(fs, Finding{Severity: OK, Check: "listeners", Title: "No unexpected public listeners"})
	}

	return fs
}

// ── Processes ────────────────────────────────────────────────────────────────.

// minerNames are process names of common crypto-miners and the malware that
// drops them (Kinsing, TeamTNT, …) — the usual payload on a hacked VPS.
var minerNames = []string{"xmrig", "xmr-stak", "kdevtmpfsi", "kinsing", "minerd", "cpuminer", "ccminer", "nbminer", "t-rex", "lolminer", "phoenixminer", "kswapd0", "solrd", "dbused", "sysupdate", "networkservice"}

var tempDirs = []string{"/tmp/", "/dev/shm/", "/var/tmp/", "/run/shm/"}

var knownBusy = []string{"node", "bun", "caddy", "nextdeployd", "esbuild", "npm", "pnpm", "yarn", "apt", "dpkg", "dnf", "unattended-upgr", "packagekitd"}

// procScan collects suspicious processes by category.
type procScan struct {
	fromTemp, miners, deleted, hogs []string
}

func (ps *procScan) inspect(s System, dir string, uptime float64) {
	exe, err := os.Readlink(s.path(dir + "/exe"))
	if err != nil {
		return // kernel thread, or exited.
	}

	commB, _ := s.read(dir + "/comm")
	comm := strings.TrimSpace(string(commB))

	desc := fmt.Sprintf("pid %s %s (%s)", filepath.Base(dir), comm, exe)
	if isMiner(comm, exe) {
		ps.miners = append(ps.miners, desc)
	}

	if hasAnyPrefix(exe, tempDirs) {
		ps.fromTemp = append(ps.fromTemp, desc)
	} else if strings.HasSuffix(exe, " (deleted)") {
		ps.deleted = append(ps.deleted, desc)
	}

	if cpu := lifetimeCPU(s, dir, uptime); cpu > 80 && !slices.Contains(knownBusy, comm) {
		ps.hogs = append(ps.hogs, fmt.Sprintf("%s — %.0f%% CPU on average", desc, cpu))
	}
}

func isMiner(comm, exe string) bool {
	lowerComm := strings.ToLower(comm)
	lowerExe := strings.ToLower(filepath.Base(exe))

	return slices.ContainsFunc(minerNames, func(m string) bool {
		return m == lowerComm || strings.Contains(lowerExe, m)
	})
}

func checkProcesses(s System) []Finding {
	var (
		fs []Finding
		ps procScan
	)

	uptime := readUptime(s)
	for _, dir := range s.glob("/proc/[0-9]*") {
		ps.inspect(s, dir, uptime)
	}

	fromTemp, miners, deleted, hogs := ps.fromTemp, ps.miners, ps.deleted, ps.hogs
	if len(miners) > 0 {
		fs = append(fs, Finding{
			Severity: Critical, Check: "processes", Title: "Known crypto-miner / malware process running", Detail: miners,
			Fix: "treat the server as compromised: snapshot it, rotate secrets and SSH keys, rebuild from a clean image",
		})
	}

	if len(fromTemp) > 0 {
		fs = append(fs, Finding{
			Severity: Critical, Check: "processes", Title: "Program running from a temp directory (/tmp, /dev/shm) — a classic dropped payload", Detail: fromTemp,
			Fix: "inspect with `ls -l /proc/<pid>/exe` and `cat /proc/<pid>/cmdline`; legitimate software doesn't run from /tmp",
		})
	}

	if len(hogs) > 0 {
		fs = append(fs, Finding{Severity: Medium, Check: "processes", Title: "Unrecognized process using most of a CPU (miners look like this)", Detail: hogs})
	}

	if len(deleted) > 0 {
		fs = append(fs, Finding{Severity: Info, Check: "processes", Title: "Processes running a binary that was replaced or deleted (normal after updates; restart them)", Detail: deleted})
	}

	if data, err := s.read("/etc/ld.so.preload"); err == nil && strings.TrimSpace(string(data)) != "" {
		fs = append(fs, Finding{
			Severity: Critical, Check: "processes", Title: "/etc/ld.so.preload is set — a common rootkit technique to hide processes and files",
			Detail: strings.Split(strings.TrimSpace(string(data)), "\n"),
		})
	}

	if len(fs) == 0 {
		fs = append(fs, Finding{Severity: OK, Check: "processes", Title: "No miners, temp-dir binaries or preload hooks"})
	}

	return fs
}

func hasAnyPrefix(s string, prefixes []string) bool {
	return slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(s, p) })
}

func readUptime(s System) float64 {
	data, err := s.read("/proc/uptime")
	if err != nil {
		return 0
	}

	f := strings.Fields(string(data))
	if len(f) == 0 {
		return 0
	}

	v, _ := strconv.ParseFloat(f[0], 64)

	return v
}

// lifetimeCPU is the process's average CPU% since it started, from
// /proc/<pid>/stat (utime+stime and starttime in clock ticks, assumed 100Hz).
// Processes younger than 10 minutes are ignored: builds legitimately spike.
func lifetimeCPU(s System, dir string, uptime float64) float64 {
	data, err := s.read(dir + "/stat")
	if err != nil || uptime == 0 {
		return 0
	}

	str := string(data)

	i := strings.LastIndexByte(str, ')')
	if i < 0 {
		return 0
	}

	f := strings.Fields(str[i+1:])
	// After "pid (comm)": field 3 is index 0, so utime=14→11, stime=15→12, starttime=22→19.
	if len(f) < 20 {
		return 0
	}

	utime, _ := strconv.ParseFloat(f[11], 64)
	stime, _ := strconv.ParseFloat(f[12], 64)
	start, _ := strconv.ParseFloat(f[19], 64)

	const hz = 100.0

	age := uptime - start/hz
	if age < 600 {
		return 0
	}

	return (utime + stime) / hz / age * 100
}

// ── Accounts, keys, sudo/cron, services (baseline diffs) ─────────────────────.

func checkAccounts(s System, opts *Options) []Finding {
	var fs []Finding

	data, err := s.read("/etc/passwd")
	if err != nil {
		return []Finding{{Severity: Info, Check: "accounts", Title: "Couldn't read /etc/passwd"}}
	}

	var rootClones []string

	for line := range strings.SplitSeq(string(data), "\n") {
		f := strings.Split(line, ":")
		if len(f) >= 4 && f[2] == "0" && f[0] != "root" {
			rootClones = append(rootClones, f[0])
		}
	}

	if len(rootClones) > 0 {
		fs = append(fs, Finding{
			Severity: Critical, Check: "accounts", Title: "Account(s) other than root with UID 0 (full root power)", Detail: rootClones,
			Fix: "an extra UID-0 account is a classic backdoor; remove it unless you created it on purpose",
		})
	}

	if opts.HasBaseline {
		var added []string

		for _, u := range loginUsers(s) {
			if !slices.Contains(opts.Baseline.Users, u.key()) {
				added = append(added, fmt.Sprintf("%s (uid %s, shell %s)", u.name, u.uid, u.shell))
			}
		}

		if len(added) > 0 {
			fs = append(fs, Finding{
				Severity: High, Check: "accounts", Title: "New login-capable account since the baseline", Detail: added,
				Fix: "if you didn't add it: `sudo userdel -r <name>` and investigate how it got there",
			})
		}
	}

	if len(fs) == 0 {
		fs = append(fs, Finding{Severity: OK, Check: "accounts", Title: "No new or root-equivalent accounts"})
	}

	return fs
}

func checkSSHKeys(s System, opts *Options) []Finding {
	var added, all []string

	for _, u := range loginUsers(s) {
		for _, k := range authorizedKeys(s, u.home) {
			all = append(all, u.name+": "+k)
			if opts.HasBaseline && !slices.Contains(opts.Baseline.SSHKeys[u.name], k) {
				added = append(added, u.name+": "+k)
			}
		}
	}

	if len(added) > 0 {
		return []Finding{{
			Severity: High, Check: "ssh-keys", Title: "New SSH key(s) authorized since the baseline — attackers add one to get back in", Detail: added,
			Fix: "compare with `ssh-keygen -lf ~/.ssh/id_ed25519.pub` on your machines; remove any you don't own from ~/.ssh/authorized_keys",
		}}
	}

	return []Finding{{Severity: OK, Check: "ssh-keys", Title: "Authorized SSH keys unchanged", Detail: all}}
}

func checkWatchedFiles(s System, opts *Options) []Finding {
	if !opts.HasBaseline {
		return nil
	}

	cur := hashFiles(s, watchedFiles(s))

	var sudo, cron, removed []string

	for p, h := range cur {
		if old, ok := opts.Baseline.Files[p]; ok && old == h {
			continue
		}

		label := p + " (new)"
		if _, ok := opts.Baseline.Files[p]; ok {
			label = p + " (changed)"
		}

		if strings.Contains(p, "sudoers") {
			sudo = append(sudo, label)
		} else {
			cron = append(cron, label)
		}
	}

	for p := range opts.Baseline.Files {
		if _, ok := cur[p]; !ok {
			removed = append(removed, p)
		}
	}

	sort.Strings(sudo)
	sort.Strings(cron)

	var fs []Finding
	if len(sudo) > 0 {
		fs = append(fs, Finding{
			Severity: High, Check: "sudoers", Title: "sudo rules changed since the baseline", Detail: sudo,
			Fix: "review with `sudo cat <file>`; a NOPASSWD line you didn't write is a backdoor",
		})
	}

	if len(cron) > 0 {
		fs = append(fs, Finding{
			Severity: High, Check: "cron", Title: "Scheduled jobs added or changed since the baseline — the usual way malware survives a reboot", Detail: cron,
			Fix: "review each file; package installs add some legitimately (then run --accept)",
		})
	}

	if len(removed) > 0 {
		sort.Strings(removed)
		fs = append(fs, Finding{Severity: Info, Check: "cron", Title: "Watched files removed since the baseline", Detail: removed})
	}

	if len(fs) == 0 {
		fs = append(fs, Finding{Severity: OK, Check: "cron", Title: "sudo rules and cron jobs unchanged"})
	}

	return fs
}

func checkServices(s System, opts *Options) []Finding {
	if !opts.HasBaseline {
		return nil
	}

	var added []string

	for _, u := range enabledServices(s) {
		if !slices.Contains(opts.Baseline.Services, u) {
			added = append(added, u)
		}
	}

	if len(added) > 0 {
		return []Finding{{
			Severity: High, Check: "services", Title: "New services enabled at boot since the baseline", Detail: added,
			Fix: "inspect with `systemctl cat <unit>`; disable unknown ones with `systemctl disable --now <unit>`",
		}}
	}

	return []Finding{{Severity: OK, Check: "services", Title: "No new boot services"}}
}

// ── Logins ───────────────────────────────────────────────────────────────────.

var (
	acceptedRE = regexp.MustCompile(`Accepted (\S+) for (\S+) from (\S+) port`)
	failedRE   = regexp.MustCompile(`(?:Failed \S+ for (?:invalid user )?\S+|Invalid user \S*) from (\S+)`)
)

type loginAgg struct {
	user, ip, method string
	count            int
	last             string
}

func readSSHLog(s System, window time.Duration) string {
	since := fmt.Sprintf("-%dh", int(window.Hours()))

	out, err := s.run("journalctl", "-q", "--no-pager", "-o", "short-iso", "--since="+since, "-t", "sshd", "-t", "sshd-session")
	if err == nil && strings.TrimSpace(out) != "" {
		return out
	}

	for _, f := range []string{"/var/log/auth.log", "/var/log/secure"} {
		if data, rerr := s.read(f); rerr == nil {
			return string(data)
		}
	}

	return out
}

// parseSSHLog returns successful logins (newest first) and failed attempts per IP.
func parseSSHLog(out string) (logins []*loginAgg, failures map[string]int) {
	agg := map[string]*loginAgg{}
	failures = map[string]int{}

	for line := range strings.SplitSeq(out, "\n") {
		if m := acceptedRE.FindStringSubmatch(line); m != nil {
			k := m[2] + "|" + m[3] + "|" + m[1]

			a := agg[k]
			if a == nil {
				a = &loginAgg{user: m[2], ip: m[3], method: m[1]}
				agg[k] = a
			}

			a.count++
			if f := strings.Fields(line); len(f) > 0 {
				a.last = f[0]
			}

			continue
		}

		if m := failedRE.FindStringSubmatch(line); m != nil {
			failures[m[1]]++
		}
	}

	logins = make([]*loginAgg, 0, len(agg))
	for _, a := range agg {
		logins = append(logins, a)
	}

	sort.Slice(logins, func(i, j int) bool { return logins[i].last > logins[j].last })

	return logins, failures
}

func checkLogins(s System, window time.Duration) []Finding {
	out := readSSHLog(s, window)
	if strings.TrimSpace(out) == "" {
		return []Finding{{Severity: Info, Check: "logins", Title: "No SSH login records found"}}
	}

	list, failures := parseSSHLog(out)

	var (
		fs                                      []Finding
		logins, passwordLogins, afterBruteForce []string
	)

	for _, a := range list {
		where := a.ip
		if s.Country != nil {
			if c := s.Country(a.ip); c != "" {
				where += " [" + c + "]"
			}
		}

		line := fmt.Sprintf("%s from %s via %s — %dx, last %s", a.user, where, a.method, a.count, a.last)

		logins = append(logins, line)
		if a.method == "password" || a.method == "keyboard-interactive/pam" {
			passwordLogins = append(passwordLogins, line)
		}

		if failures[a.ip] >= 5 {
			afterBruteForce = append(afterBruteForce, fmt.Sprintf("%s (after %d failed attempts from the same IP)", line, failures[a.ip]))
		}
	}

	if len(afterBruteForce) > 0 {
		fs = append(fs, Finding{
			Severity: Critical, Check: "logins", Title: "Successful SSH login from an IP that was guessing passwords", Detail: afterBruteForce,
			Fix: "if that wasn't you: assume the account is compromised — rotate its password and keys and audit what it did (`last`, shell history)",
		})
	}

	if len(passwordLogins) > 0 {
		fs = append(fs, Finding{
			Severity: Medium, Check: "logins", Title: "Logins by password in the last " + humanWindow(window), Detail: passwordLogins,
			Fix: "switch to keys: ssh-copy-id, then `nextdeploy prepare`",
		})
	}

	if len(logins) > 0 {
		fs = append(fs, Finding{Severity: Info, Check: "logins", Title: "Successful SSH logins in the last " + humanWindow(window) + " — check every source is you", Detail: logins})
	}

	if len(failures) > 0 {
		fs = append(fs, failedLoginsFinding(failures))
	}

	return fs
}

func failedLoginsFinding(failures map[string]int) Finding {
	type ipc struct {
		ip string
		n  int
	}

	total := 0

	top := make([]ipc, 0, len(failures))
	for ip, c := range failures {
		total += c
		top = append(top, ipc{ip, c})
	}

	sort.Slice(top, func(i, j int) bool { return top[i].n > top[j].n })
	top = top[:min(5, len(top))]

	detail := make([]string, 0, len(top))
	for _, t := range top {
		detail = append(detail, fmt.Sprintf("%s — %d attempts", t.ip, t.n))
	}

	return Finding{
		Severity: Info, Check: "logins",
		Title: fmt.Sprintf("%d failed SSH login attempts from %d IPs (normal background noise; fail2ban and keys-only SSH handle it)", total, len(failures)), Detail: detail,
	}
}

func humanWindow(d time.Duration) string {
	if d%(24*time.Hour) == 0 {
		return fmt.Sprintf("%d days", int(d.Hours()/24))
	}

	return d.String()
}

// ── Updates & fail2ban ───────────────────────────────────────────────────────.

func checkUpdates(s System) []Finding {
	var fs []Finding

	enabled := false
	if data, err := s.read("/etc/apt/apt.conf.d/20auto-upgrades"); err == nil && strings.Contains(string(data), `Unattended-Upgrade "1"`) {
		enabled = true
	}

	if _, err := s.run("systemctl", "is-enabled", "--quiet", "dnf-automatic.timer"); err == nil {
		enabled = true
	}

	if _, err := s.run("systemctl", "is-enabled", "--quiet", "dnf-automatic-install.timer"); err == nil {
		enabled = true
	}

	if enabled {
		fs = append(fs, Finding{Severity: OK, Check: "updates", Title: "Automatic security updates are on"})
	} else {
		fs = append(fs, Finding{
			Severity: Medium, Check: "updates", Title: "Automatic security updates are off — known holes stay open until you patch by hand",
			Fix: "run `nextdeploy prepare`",
		})
	}

	if _, err := os.Stat(s.path("/var/run/reboot-required")); err == nil {
		fs = append(fs, Finding{
			Severity: Medium, Check: "updates", Title: "A security update (kernel or libc) is waiting for a reboot",
			Fix: "reboot during a quiet moment: `sudo reboot`",
		})
	}

	return fs
}

func checkFail2ban(s System) []Finding {
	if _, err := s.run("systemctl", "is-active", "--quiet", "fail2ban"); err != nil {
		return []Finding{{
			Severity: Medium, Check: "fail2ban", Title: "fail2ban isn't running — repeated attackers aren't being banned",
			Fix: "run `nextdeploy prepare`",
		}}
	}

	out, _ := s.run("fail2ban-client", "status")

	var detail []string

	if _, after, ok := strings.Cut(out, "Jail list:"); ok {
		for j := range strings.SplitSeq(after, ",") {
			jail := strings.TrimSpace(strings.Split(j, "\n")[0])
			if jail == "" {
				continue
			}

			st, _ := s.run("fail2ban-client", "status", jail)
			if m := regexp.MustCompile(`Currently banned:\s*(\d+)`).FindStringSubmatch(st); m != nil {
				detail = append(detail, fmt.Sprintf("%s: %s banned now", jail, m[1]))
			}
		}
	}

	return []Finding{{Severity: OK, Check: "fail2ban", Title: "fail2ban is running", Detail: detail}}
}
