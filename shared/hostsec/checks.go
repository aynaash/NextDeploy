package hostsec

import (
	"cmp"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Check names (Finding.Check), part of the JSON contract.
const (
	chkSSH       = "ssh"
	chkFirewall  = "firewall"
	chkListeners = "listeners"
	chkProcesses = "processes"
	chkAccounts  = "accounts"
	chkSSHKeys   = "ssh-keys"
	chkSudoers   = "sudoers"
	chkCron      = "cron"
	chkServices  = "services"
	chkLogins    = "logins"
	chkUpdates   = "updates"
	chkFail2ban  = "fail2ban"
	chkClock     = "clock"
)

const (
	defaultLoginWindow = 7 * day
	day                = 24 * time.Hour

	fixRunPrepare = "run `nextdeploy prepare`"
	sshdYes       = "yes"

	procCaddy = "caddy"
	procNode  = "node"
	procBun   = "bun"

	// ss -H -tulpn columns: Netid State Recv-Q Send-Q Local Peer [Process].
	ssMinFields     = 5
	ssLocalAddrIdx  = 4
	sshdMinKVFields = 2

	// /proc/<pid>/stat, counted from just after "pid (comm)": field 3 is
	// index 0, so utime=14→11, stime=15→12, starttime=22→19.
	statUtimeIdx     = 11
	statStimeIdx     = 12
	statStartIdx     = 19
	statMinFields    = statStartIdx + 1
	clockTicksPerSec = 100.0 // USER_HZ, assumed 100Hz.
	minProcAgeSecs   = 600   // younger processes are ignored: builds legitimately spike.
	hogCPUPercent    = 80
	percent          = 100

	bruteForceAttempts = 5 // failed attempts from an IP before a success counts as brute-forced.
	topFailedIPs       = 5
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

// withDefaults returns a copy with zero fields filled in, so the defaults
// don't leak into the caller's Options.
func (o *Options) withDefaults() Options {
	opts := *o
	if opts.LoginWindow == 0 {
		opts.LoginWindow = defaultLoginWindow
	}

	if opts.IntegrityDir == "" {
		opts.IntegrityDir = DefaultIntegrityDir
	}

	if opts.AppsDir == "" {
		opts.AppsDir = DefaultAppsDir
	}

	return opts
}

// Run executes every check.
func Run(sys System, o *Options) *Report {
	opts := o.withDefaults()

	rep := &Report{
		GeneratedAt:      sys.now().UTC(),
		Hostname:         "",
		BaselineAt:       time.Time{},
		BaselineCreated:  false,
		BaselineAccepted: false,
		Verdict:          "",
		Counts:           nil,
		Findings:         nil,
		WAF:              appWAFModes(sys),
	}

	hostname, err := sys.read("/etc/hostname")
	if err == nil {
		rep.Hostname = strings.TrimSpace(string(hostname))
	}

	if opts.HasBaseline {
		rep.BaselineAt = opts.Baseline.CreatedAt
	}

	add := func(fs ...Finding) { rep.Findings = append(rep.Findings, fs...) }

	add(checkSSH(sys)...)
	fw := firewallActive(sys)
	add(checkFirewall(fw))
	add(checkCloudflareOrigin(sys, fw)...)
	add(checkCloudflareLockdown(sys, fw)...)
	add(checkProxiesLockdown(sys, fw)...)
	add(checkListeners(sys, fw, &opts)...)
	add(checkProcesses(sys)...)
	add(checkAccounts(sys, &opts)...)
	add(checkSSHKeys(sys, &opts)...)
	add(checkWatchedFiles(sys, &opts)...)
	add(checkServices(sys, &opts)...)
	add(checkLogins(sys, opts.LoginWindow)...)
	add(checkUpdates(sys)...)
	add(checkFail2ban(sys)...)
	add(checkClock(sys)...)
	add(checkWAF(rep.WAF)...)
	add(checkIntegrity(sys, &opts)...)
	rep.Finalize()

	return rep
}

// passed is the OK finding a check reports when it found nothing.
func passed(check, title string) Finding {
	return Finding{Severity: OK, Check: check, Title: title, Detail: nil, Fix: ""}
}

// ── SSH ──────────────────────────────────────────────────────────────────────.

// parseSSHDConfig reads `sshd -T` output into lower-cased key → value; the
// first occurrence of a key wins, as it does for sshd.
func parseSSHDConfig(out string) map[string]string {
	cfg := map[string]string{}

	for line := range strings.SplitSeq(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < sshdMinKVFields {
			continue
		}

		key := strings.ToLower(fields[0])
		if _, seen := cfg[key]; !seen {
			cfg[key] = strings.ToLower(fields[1])
		}
	}

	return cfg
}

func checkSSH(sys System) []Finding {
	out, err := sys.run("sshd", "-T")
	if err != nil {
		return []Finding{{
			Severity: Info, Check: chkSSH, Title: "Couldn't read the SSH server config (sshd -T)", Detail: nil, Fix: "",
		}}
	}

	cfg := parseSSHDConfig(out)

	var found []Finding
	if cfg["passwordauthentication"] == sshdYes {
		found = append(found, Finding{
			Severity: High, Check: chkSSH, Title: "SSH accepts passwords — brute-force is possible", Detail: nil,
			Fix: "add your key (ssh-copy-id), then run `nextdeploy prepare` to switch SSH to keys only",
		})
	}

	if cfg["permitrootlogin"] == sshdYes {
		found = append(found, Finding{
			Severity: High, Check: chkSSH, Title: "root can log in over SSH with a password", Detail: nil,
			Fix: "`nextdeploy prepare` sets PermitRootLogin prohibit-password (keys only)",
		})
	}

	if cfg["permitemptypasswords"] == sshdYes {
		found = append(found, Finding{
			Severity: Critical, Check: chkSSH, Title: "SSH allows accounts with EMPTY passwords", Detail: nil,
			Fix: "set PermitEmptyPasswords no; run `nextdeploy prepare`",
		})
	}

	if len(found) == 0 {
		found = append(found, passed(chkSSH, "SSH is keys-only"))
	}

	return found
}

// ── Firewall ─────────────────────────────────────────────────────────────────.

func firewallActive(sys System) string {
	out, err := sys.run("ufw", "status")
	if err == nil && strings.Contains(out, "Status: active") {
		return firewallUFW
	}

	out, err = sys.run("firewall-cmd", "--state")
	if err == nil && strings.TrimSpace(out) == "running" {
		return firewallFirewalld
	}

	out, err = sys.run("nft", "list", "ruleset")
	if err == nil && strings.Contains(out, "hook input") && strings.Contains(out, "drop") {
		return "nftables"
	}

	return ""
}

func checkFirewall(active string) Finding {
	if active == "" {
		return Finding{
			Severity: High, Check: chkFirewall,
			Title:  "No firewall is active — every listening port is reachable from the internet",
			Detail: nil,
			Fix:    "run `nextdeploy prepare` (allows SSH, 80, 443 and denies the rest)",
		}
	}

	return passed(chkFirewall, active+" is active")
}

// ── Listening ports ──────────────────────────────────────────────────────────.

type listener struct {
	proto, addr, proc string
	// exe is the listening process's binary, from /proc/<pid>/exe; "" when
	// ss showed no pid or the link could not be read.
	exe    string
	port   int
	public bool
}

// baselineKey is "proc/proto" for a system binary (or an unknown one), and
// "proc/proto@exe" for anything else, so a binary dropped in a home directory
// under a baselined name such as node does not match that baseline entry.
func (l *listener) baselineKey() string {
	key := l.proc + "/" + l.proto
	if l.exe == "" || isTrustedExe(l.exe) {
		return key
	}

	return key + "@" + l.exe
}

var (
	procNameRE = regexp.MustCompile(`\(\("([^"]+)"`)
	procPIDRE  = regexp.MustCompile(`\bpid=(\d+)`)
)

// parseListener parses one line of `ss -H -tulpn`.
func parseListener(line string) (listener, bool) {
	var none listener

	fields := strings.Fields(line)
	if len(fields) < ssMinFields {
		return none, false
	}

	local := fields[ssLocalAddrIdx]

	colon := strings.LastIndexByte(local, ':')
	if colon < 0 {
		return none, false
	}

	port, err := strconv.Atoi(local[colon+1:])
	if err != nil {
		return none, false
	}

	host := strings.Trim(local[:colon], "[]")
	if zone := strings.IndexByte(host, '%'); zone >= 0 {
		host = host[:zone]
	}

	proc := "?"
	if m := procNameRE.FindStringSubmatch(line); m != nil {
		proc = m[1]
	}

	return listener{proto: fields[0], addr: local, proc: proc, exe: "", port: port, public: isPublicBind(host)}, true
}

// listenerPID is the first pid ss printed for the socket, or "".
func listenerPID(line string) string {
	if m := procPIDRE.FindStringSubmatch(line); m != nil {
		return m[1]
	}

	return ""
}

// listenerExe resolves the binary behind an ss line's pid. It is "" when ss
// printed no pid or the process has gone; "" is treated as unknown, not as
// trusted, by isAppProc.
func listenerExe(sys System, line string) string {
	pid := listenerPID(line)
	if pid == "" {
		return ""
	}

	exe, err := os.Readlink(sys.path("/proc/" + pid + "/exe"))
	if err != nil {
		return ""
	}

	return exe
}

// trustedExeDirs are root-owned install locations. An app user (the account a
// compromised Next.js app runs as) cannot write there, so it cannot plant a
// binary that only borrows a trusted program's name.
func trustedExeDirs() []string {
	return []string{"/usr/", "/bin/", "/sbin/", "/opt/nextdeploy/bin/"}
}

// isTrustedExe reports whether exe is an installed system binary: under a
// root-owned directory and not deleted from disk since it started.
func isTrustedExe(exe string) bool {
	return hasAnyPrefix(exe, trustedExeDirs()) && !strings.HasSuffix(exe, " (deleted)")
}

// listeners parses `ss -H -tulpn`.
func listeners(sys System) []listener {
	out, err := sys.run("ss", "-H", "-tulpn")
	if err != nil {
		return nil
	}

	var found []listener

	for line := range strings.SplitSeq(out, "\n") {
		if l, ok := parseListener(line); ok {
			l.exe = listenerExe(sys, line)

			found = append(found, l)
		}
	}

	return found
}

func isPublicBind(host string) bool {
	if host == "*" || host == "" {
		return true
	}

	addr, err := netip.ParseAddr(host)
	if err != nil {
		return true
	}

	return !addr.Unmap().IsLoopback()
}

// isExpectedPublic reports system daemons that normally listen publicly.
func isExpectedPublic(proc string) bool {
	switch proc {
	case "sshd", "sshd-session", procCaddy, "systemd-resolve", "chronyd", "dhclient",
		"systemd-network", "systemd-timesyn", "ntpd":
		return true
	default:
		return false
	}
}

// isAppProc reports the processes that serve a NextDeploy app: an app
// runtime's name, running from an installed system binary. The name alone is
// not enough: any process can call itself node.
func isAppProc(proc, exe string) bool {
	if !isTrustedExe(exe) {
		return false
	}

	switch proc {
	case procNode, procBun, "next-server", "MainThread":
		return true
	default:
		return false
	}
}

// classifyListeners splits public listeners into the app's own ports and
// programs nobody expects (system daemons and baselined ones are dropped).
func classifyListeners(found []listener, opts *Options) (app, unexpected []string) {
	for i := range found {
		lis := &found[i]
		if !lis.public || isExpectedPublic(lis.proc) {
			continue
		}

		desc := fmt.Sprintf("%s %s (%s)", lis.proto, lis.addr, lis.proc)
		if isAppProc(lis.proc, lis.exe) {
			app = append(app, desc)

			continue
		}

		if opts.HasBaseline && slices.Contains(opts.Baseline.Listeners, lis.baselineKey()) {
			continue
		}

		unexpected = append(unexpected, desc)
	}

	return app, unexpected
}

func appListenerFinding(app []string, firewall string) Finding {
	if firewall == "" {
		return Finding{
			Severity: High, Check: chkListeners,
			Title:  "Your app's Node port is reachable directly from the internet, bypassing Caddy and the WAF",
			Detail: app, Fix: "run `nextdeploy prepare` to enable the firewall",
		}
	}

	return Finding{
		Severity: Info, Check: chkListeners,
		Title:  "App ports listen on all interfaces; the firewall keeps them private",
		Detail: app, Fix: "",
	}
}

func unexpectedListenerFinding(unexpected []string, firewall string, opts *Options) Finding {
	sev, title := High, "Unexpected program listening on a public address"
	if !opts.HasBaseline {
		sev, title = Medium, "Programs listening on a public address (check you expect them)"
	}

	if firewall != "" {
		sev = Medium
		title += " (the firewall may block it)"
	}

	return Finding{
		Severity: sev, Check: chkListeners, Title: title, Detail: unexpected,
		Fix: "if you don't recognize one, find it with `sudo ss -tulpn` and `ls -l /proc/<pid>/exe`",
	}
}

func checkListeners(sys System, firewall string, opts *Options) []Finding {
	var found []Finding

	app, unexpected := classifyListeners(listeners(sys), opts)
	if len(app) > 0 {
		found = append(found, appListenerFinding(app, firewall))
	}

	if len(unexpected) > 0 {
		found = append(found, unexpectedListenerFinding(unexpected, firewall, opts))
	}

	if len(found) == 0 {
		found = append(found, passed(chkListeners, "No unexpected public listeners"))
	}

	return found
}

// ── Processes ────────────────────────────────────────────────────────────────.

// minerNames are process names of common crypto-miners and the malware that
// drops them (Kinsing, TeamTNT, …) — the usual payload on a hacked VPS.
func minerNames() []string {
	return []string{
		"xmrig", "xmr-stak", "kdevtmpfsi", "kinsing", "minerd", "cpuminer", "ccminer", "nbminer", "t-rex",
		"lolminer", "phoenixminer", "kswapd0", "solrd", "dbused", "sysupdate", "networkservice",
	}
}

// tempDirs are world-writable directories legitimate software doesn't run from.
func tempDirs() []string {
	return []string{"/tmp/", "/dev/shm/", "/var/tmp/", "/run/shm/"}
}

// isKnownBusy reports programs expected to use a lot of CPU on a deploy box:
// a known name running from an installed system binary, so a miner that
// renames itself node is still reported.
func isKnownBusy(comm, exe string) bool {
	if !isTrustedExe(exe) {
		return false
	}

	switch comm {
	case procNode, procBun, procCaddy, "nextdeployd", "esbuild", "npm", "pnpm", "yarn",
		"apt", "dpkg", "dnf", "unattended-upgr", "packagekitd":
		return true
	default:
		return false
	}
}

// procScan collects suspicious processes by category.
type procScan struct {
	fromTemp, miners, deleted, hogs []string
}

func (ps *procScan) inspect(sys System, dir string, uptime float64) {
	exe, err := os.Readlink(sys.path(dir + "/exe"))
	if err != nil {
		return // kernel thread, or exited.
	}

	comm := ""

	commB, err := sys.read(dir + "/comm")
	if err == nil {
		comm = strings.TrimSpace(string(commB))
	}

	desc := fmt.Sprintf("pid %s %s (%s)", filepath.Base(dir), comm, exe)
	if isMiner(comm, exe) {
		ps.miners = append(ps.miners, desc)
	}

	if hasAnyPrefix(exe, tempDirs()) {
		ps.fromTemp = append(ps.fromTemp, desc)
	} else if strings.HasSuffix(exe, " (deleted)") {
		ps.deleted = append(ps.deleted, desc)
	}

	if cpu := lifetimeCPU(sys, dir, uptime); cpu > hogCPUPercent && !isKnownBusy(comm, exe) {
		ps.hogs = append(ps.hogs, fmt.Sprintf("%s — %.0f%% CPU on average", desc, cpu))
	}
}

func isMiner(comm, exe string) bool {
	lowerComm := strings.ToLower(comm)
	lowerExe := strings.ToLower(filepath.Base(exe))

	return slices.ContainsFunc(minerNames(), func(name string) bool {
		return name == lowerComm || strings.Contains(lowerExe, name)
	})
}

// findings turns the scan into findings, most serious first.
func (ps *procScan) findings() []Finding {
	var found []Finding

	if len(ps.miners) > 0 {
		found = append(found, Finding{
			Severity: Critical, Check: chkProcesses, Title: "Known crypto-miner / malware process running",
			Detail: ps.miners,
			Fix: "treat the server as compromised: snapshot it, rotate secrets and SSH keys, " +
				"rebuild from a clean image",
		})
	}

	if len(ps.fromTemp) > 0 {
		found = append(found, Finding{
			Severity: Critical, Check: chkProcesses,
			Title:  "Program running from a temp directory (/tmp, /dev/shm) — a classic dropped payload",
			Detail: ps.fromTemp,
			Fix: "inspect with `ls -l /proc/<pid>/exe` and `cat /proc/<pid>/cmdline`; " +
				"legitimate software doesn't run from /tmp",
		})
	}

	if len(ps.hogs) > 0 {
		found = append(found, Finding{
			Severity: Medium, Check: chkProcesses,
			Title:  "Unrecognized process using most of a CPU (miners look like this)",
			Detail: ps.hogs, Fix: "",
		})
	}

	if len(ps.deleted) > 0 {
		found = append(found, Finding{
			Severity: Info, Check: chkProcesses,
			Title:  "Processes running a binary that was replaced or deleted (normal after updates; restart them)",
			Detail: ps.deleted, Fix: "",
		})
	}

	return found
}

func checkProcesses(sys System) []Finding {
	var scan procScan

	uptime := readUptime(sys)
	for _, dir := range sys.glob("/proc/[0-9]*") {
		scan.inspect(sys, dir, uptime)
	}

	found := scan.findings()

	data, err := sys.read("/etc/ld.so.preload")
	if err == nil && strings.TrimSpace(string(data)) != "" {
		found = append(found, Finding{
			Severity: Critical, Check: chkProcesses,
			Title:  "/etc/ld.so.preload is set — a common rootkit technique to hide processes and files",
			Detail: strings.Split(strings.TrimSpace(string(data)), "\n"), Fix: "",
		})
	}

	if len(found) == 0 {
		found = append(found, passed(chkProcesses, "No miners, temp-dir binaries or preload hooks"))
	}

	return found
}

func hasAnyPrefix(s string, prefixes []string) bool {
	return slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(s, p) })
}

// parseFloatOrZero parses a /proc number; anything unparsable counts as 0.
func parseFloatOrZero(s string) float64 {
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0
	}

	return v
}

func readUptime(sys System) float64 {
	data, err := sys.read("/proc/uptime")
	if err != nil {
		return 0
	}

	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		return 0
	}

	return parseFloatOrZero(fields[0])
}

// lifetimeCPU is the process's average CPU% since it started, from
// /proc/<pid>/stat (utime+stime and starttime in clock ticks, assumed 100Hz).
// Processes younger than 10 minutes are ignored: builds legitimately spike.
func lifetimeCPU(sys System, dir string, uptime float64) float64 {
	data, err := sys.read(dir + "/stat")
	if err != nil || uptime == 0 {
		return 0
	}

	str := string(data)

	commEnd := strings.LastIndexByte(str, ')')
	if commEnd < 0 {
		return 0
	}

	fields := strings.Fields(str[commEnd+1:])
	if len(fields) < statMinFields {
		return 0
	}

	utime := parseFloatOrZero(fields[statUtimeIdx])
	stime := parseFloatOrZero(fields[statStimeIdx])
	start := parseFloatOrZero(fields[statStartIdx])

	age := uptime - start/clockTicksPerSec
	if age < minProcAgeSecs {
		return 0
	}

	return (utime + stime) / clockTicksPerSec / age * percent
}

// ── Accounts, keys, sudo/cron, services (baseline diffs) ─────────────────────.

// rootClones lists accounts other than root with UID 0 in /etc/passwd data.
func rootClones(passwd string) []string {
	var out []string

	for line := range strings.SplitSeq(passwd, "\n") {
		fields := strings.Split(line, ":")
		if len(fields) >= 4 && fields[2] == "0" && fields[0] != rootUser {
			out = append(out, fields[0])
		}
	}

	return out
}

// newAccounts lists login-capable accounts that aren't in the baseline.
func newAccounts(sys System, opts *Options) []string {
	if !opts.HasBaseline {
		return nil
	}

	var added []string

	for _, u := range loginUsers(sys) {
		if !slices.Contains(opts.Baseline.Users, u.key()) {
			added = append(added, fmt.Sprintf("%s (uid %s, shell %s)", u.name, u.uid, u.shell))
		}
	}

	return added
}

func checkAccounts(sys System, opts *Options) []Finding {
	data, err := sys.read("/etc/passwd")
	if err != nil {
		return []Finding{{Severity: Info, Check: chkAccounts, Title: "Couldn't read /etc/passwd", Detail: nil, Fix: ""}}
	}

	var found []Finding

	if clones := rootClones(string(data)); len(clones) > 0 {
		found = append(found, Finding{
			Severity: Critical, Check: chkAccounts,
			Title: "Account(s) other than root with UID 0 (full root power)", Detail: clones,
			Fix: "an extra UID-0 account is a classic backdoor; remove it unless you created it on purpose",
		})
	}

	if added := newAccounts(sys, opts); len(added) > 0 {
		found = append(found, Finding{
			Severity: High, Check: chkAccounts, Title: "New login-capable account since the baseline", Detail: added,
			Fix: "if you didn't add it: `sudo userdel -r <name>` and investigate how it got there",
		})
	}

	if len(found) == 0 {
		found = append(found, passed(chkAccounts, "No new or root-equivalent accounts"))
	}

	return found
}

func checkSSHKeys(sys System, opts *Options) []Finding {
	var added, all []string

	for _, u := range loginUsers(sys) {
		for _, k := range authorizedKeys(sys, u.home) {
			all = append(all, u.name+": "+k)
			if opts.HasBaseline && !slices.Contains(opts.Baseline.SSHKeys[u.name], k) {
				added = append(added, u.name+": "+k)
			}
		}
	}

	if len(added) > 0 {
		return []Finding{{
			Severity: High, Check: chkSSHKeys,
			Title:  "New SSH key(s) authorized since the baseline — attackers add one to get back in",
			Detail: added,
			Fix: "compare with `ssh-keygen -lf ~/.ssh/id_ed25519.pub` on your machines; " +
				"remove any you don't own from ~/.ssh/authorized_keys",
		}}
	}

	return []Finding{{Severity: OK, Check: chkSSHKeys, Title: "Authorized SSH keys unchanged", Detail: all, Fix: ""}}
}

// watchedDiff is how the watched sudo/cron files differ from the baseline.
type watchedDiff struct {
	sudo, cron, removed []string
}

// diffWatched compares current file hashes with the baseline's, labeling
// each new or changed path and listing removed ones, all sorted.
func diffWatched(cur, base map[string]string) watchedDiff {
	var diff watchedDiff

	for path, sum := range cur {
		old, known := base[path]
		if known && old == sum {
			continue
		}

		label := path + " (new)"
		if known {
			label = path + " (changed)"
		}

		if strings.Contains(path, "sudoers") {
			diff.sudo = append(diff.sudo, label)
		} else {
			diff.cron = append(diff.cron, label)
		}
	}

	for path := range base {
		if _, ok := cur[path]; !ok {
			diff.removed = append(diff.removed, path)
		}
	}

	slices.Sort(diff.sudo)
	slices.Sort(diff.cron)
	slices.Sort(diff.removed)

	return diff
}

func checkWatchedFiles(sys System, opts *Options) []Finding {
	if !opts.HasBaseline {
		return nil
	}

	diff := diffWatched(hashFiles(sys, watchedFiles(sys)), opts.Baseline.Files)

	var found []Finding
	if len(diff.sudo) > 0 {
		found = append(found, Finding{
			Severity: High, Check: chkSudoers, Title: "sudo rules changed since the baseline", Detail: diff.sudo,
			Fix: "review with `sudo cat <file>`; a NOPASSWD line you didn't write is a backdoor",
		})
	}

	if len(diff.cron) > 0 {
		found = append(found, Finding{
			Severity: High, Check: chkCron,
			Title:  "Scheduled jobs added or changed since the baseline — the usual way malware survives a reboot",
			Detail: diff.cron,
			Fix:    "review each file; package installs add some legitimately (then run --accept)",
		})
	}

	if len(diff.removed) > 0 {
		found = append(found, Finding{
			Severity: Info, Check: chkCron, Title: "Watched files removed since the baseline",
			Detail: diff.removed, Fix: "",
		})
	}

	if len(found) == 0 {
		found = append(found, passed(chkCron, "sudo rules and cron jobs unchanged"))
	}

	return found
}

func checkServices(sys System, opts *Options) []Finding {
	if !opts.HasBaseline {
		return nil
	}

	var added []string

	for _, unit := range enabledServices(sys, opts.AppsDir) {
		if !slices.Contains(opts.Baseline.Services, unit) {
			added = append(added, unit)
		}
	}

	if len(added) > 0 {
		return []Finding{{
			Severity: High, Check: chkServices, Title: "New services enabled at boot since the baseline", Detail: added,
			Fix: "inspect with `systemctl cat <unit>`; disable unknown ones with `systemctl disable --now <unit>`",
		}}
	}

	return []Finding{passed(chkServices, "No new boot services")}
}

// ── Logins ───────────────────────────────────────────────────────────────────.

var (
	acceptedRE = regexp.MustCompile(`Accepted (\S+) for (\S+) from (\S+) port`)
	failedRE   = regexp.MustCompile(`(?:Failed \S+ for (?:invalid user )?\S+|Invalid user \S*) from (\S+)`)
	bannedRE   = regexp.MustCompile(`Currently banned:\s*(\d+)`)
)

type loginAgg struct {
	user, ip, method string
	count            int
	last             string
}

func readSSHLog(sys System, window time.Duration) string {
	since := fmt.Sprintf("-%dh", int(window.Hours()))

	out, err := sys.run("journalctl", "-q", "--no-pager", "-o", "short-iso",
		"--since="+since, "-t", "sshd", "-t", "sshd-session")
	if err == nil && strings.TrimSpace(out) != "" {
		return out
	}

	for _, logFile := range []string{"/var/log/auth.log", "/var/log/secure"} {
		data, readErr := sys.read(logFile)
		if readErr == nil {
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
			key := m[2] + "|" + m[3] + "|" + m[1]

			login := agg[key]
			if login == nil {
				login = &loginAgg{user: m[2], ip: m[3], method: m[1], count: 0, last: ""}
				agg[key] = login
			}

			login.count++
			if f := strings.Fields(line); len(f) > 0 {
				login.last = f[0]
			}

			continue
		}

		if m := failedRE.FindStringSubmatch(line); m != nil {
			failures[m[1]]++
		}
	}

	logins = make([]*loginAgg, 0, len(agg))
	for _, login := range agg {
		logins = append(logins, login)
	}

	slices.SortFunc(logins, func(a, b *loginAgg) int { return strings.Compare(b.last, a.last) })

	return logins, failures
}

// loginSummary is the successful logins rendered for a report.
type loginSummary struct {
	all, password, afterBruteForce []string
}

func summarizeLogins(sys System, list []*loginAgg, failures map[string]int) loginSummary {
	var sum loginSummary

	for _, login := range list {
		where := login.ip
		if sys.Country != nil {
			if country := sys.Country(login.ip); country != "" {
				where += " [" + country + "]"
			}
		}

		line := fmt.Sprintf("%s from %s via %s — %dx, last %s", login.user, where, login.method, login.count, login.last)

		sum.all = append(sum.all, line)
		if login.method == "password" || login.method == "keyboard-interactive/pam" {
			sum.password = append(sum.password, line)
		}

		if failures[login.ip] >= bruteForceAttempts {
			sum.afterBruteForce = append(sum.afterBruteForce,
				fmt.Sprintf("%s (after %d failed attempts from the same IP)", line, failures[login.ip]))
		}
	}

	return sum
}

func checkLogins(sys System, window time.Duration) []Finding {
	out := readSSHLog(sys, window)
	if strings.TrimSpace(out) == "" {
		return []Finding{{Severity: Info, Check: chkLogins, Title: "No SSH login records found", Detail: nil, Fix: ""}}
	}

	list, failures := parseSSHLog(out)
	sum := summarizeLogins(sys, list, failures)

	var found []Finding

	if len(sum.afterBruteForce) > 0 {
		found = append(found, Finding{
			Severity: Critical, Check: chkLogins,
			Title: "Successful SSH login from an IP that was guessing passwords", Detail: sum.afterBruteForce,
			Fix: "if that wasn't you: assume the account is compromised — rotate its password and keys " +
				"and audit what it did (`last`, shell history)",
		})
	}

	if len(sum.password) > 0 {
		found = append(found, Finding{
			Severity: Medium, Check: chkLogins,
			Title: "Logins by password in the last " + humanWindow(window), Detail: sum.password,
			Fix: "switch to keys: ssh-copy-id, then `nextdeploy prepare`",
		})
	}

	if len(sum.all) > 0 {
		found = append(found, Finding{
			Severity: Info, Check: chkLogins,
			Title:  "Successful SSH logins in the last " + humanWindow(window) + " — check every source is you",
			Detail: sum.all, Fix: "",
		})
	}

	if len(failures) > 0 {
		found = append(found, failedLoginsFinding(failures))
	}

	return found
}

func failedLoginsFinding(failures map[string]int) Finding {
	type ipCount struct {
		ip    string
		count int
	}

	total := 0

	top := make([]ipCount, 0, len(failures))
	for ip, count := range failures {
		total += count
		top = append(top, ipCount{ip: ip, count: count})
	}

	slices.SortFunc(top, func(a, b ipCount) int { return cmp.Compare(b.count, a.count) })
	top = top[:min(topFailedIPs, len(top))]

	detail := make([]string, 0, len(top))
	for _, entry := range top {
		detail = append(detail, fmt.Sprintf("%s — %d attempts", entry.ip, entry.count))
	}

	return Finding{
		Severity: Info, Check: chkLogins,
		Title: fmt.Sprintf("%d failed SSH login attempts from %d IPs "+
			"(normal background noise; fail2ban and keys-only SSH handle it)", total, len(failures)),
		Detail: detail, Fix: "",
	}
}

func humanWindow(window time.Duration) string {
	if window%day == 0 {
		return fmt.Sprintf("%d days", int(window/day))
	}

	return window.String()
}

// ── Updates & fail2ban ───────────────────────────────────────────────────────.

// autoUpdatesEnabled reports unattended-upgrades (apt) or dnf-automatic.
func autoUpdatesEnabled(sys System) bool {
	data, err := sys.read("/etc/apt/apt.conf.d/20auto-upgrades")
	if err == nil && strings.Contains(string(data), `Unattended-Upgrade "1"`) {
		return true
	}

	for _, timer := range []string{"dnf-automatic.timer", "dnf-automatic-install.timer"} {
		_, err = sys.run("systemctl", "is-enabled", "--quiet", timer)
		if err == nil {
			return true
		}
	}

	return false
}

func checkUpdates(sys System) []Finding {
	var found []Finding

	if autoUpdatesEnabled(sys) {
		found = append(found, passed(chkUpdates, "Automatic security updates are on"))
	} else {
		found = append(found, Finding{
			Severity: Medium, Check: chkUpdates,
			Title:  "Automatic security updates are off — known holes stay open until you patch by hand",
			Detail: nil, Fix: fixRunPrepare,
		})
	}

	_, err := os.Stat(sys.path("/var/run/reboot-required"))
	if err == nil {
		found = append(found, Finding{
			Severity: Medium, Check: chkUpdates, Title: "A security update (kernel or libc) is waiting for a reboot",
			Detail: nil, Fix: "reboot during a quiet moment: `sudo reboot`",
		})
	}

	return found
}

// checkClock reports whether timedatectl says the clock is synchronized. A
// drifting clock stamps cache entries, TLS checks and logs wrong. No
// timedatectl (not systemd) means no answer, so no finding.
func checkClock(sys System) []Finding {
	out, err := sys.run("timedatectl", "show", "--property=NTPSynchronized", "--value")
	if err != nil {
		return nil
	}

	if strings.TrimSpace(out) == "no" {
		return []Finding{{
			Severity: Medium, Check: chkClock,
			Title:  "The clock is not synchronized: cache timestamps, TLS checks and logs drift",
			Detail: nil, Fix: fixRunPrepare + " (it enables systemd-timesyncd unless chrony or ntpd runs)",
		}}
	}

	return []Finding{passed(chkClock, "The clock is synchronized (NTP)")}
}

// jailBans reports "<jail>: N banned now" for each fail2ban jail.
func jailBans(sys System) []string {
	out, err := sys.run("fail2ban-client", "status")
	if err != nil {
		return nil
	}

	_, after, ok := strings.Cut(out, "Jail list:")
	if !ok {
		return nil
	}

	var detail []string

	for entry := range strings.SplitSeq(after, ",") {
		jail := strings.TrimSpace(strings.Split(entry, "\n")[0])
		if jail == "" {
			continue
		}

		status, jailErr := sys.run("fail2ban-client", "status", jail)
		if jailErr != nil {
			continue
		}

		if m := bannedRE.FindStringSubmatch(status); m != nil {
			detail = append(detail, fmt.Sprintf("%s: %s banned now", jail, m[1]))
		}
	}

	return detail
}

func checkFail2ban(sys System) []Finding {
	_, err := sys.run("systemctl", "is-active", "--quiet", "fail2ban")
	if err != nil {
		return []Finding{{
			Severity: Medium, Check: chkFail2ban,
			Title:  "fail2ban isn't running — repeated attackers aren't being banned",
			Detail: nil, Fix: fixRunPrepare,
		}}
	}

	return []Finding{{
		Severity: OK, Check: chkFail2ban, Title: "fail2ban is running", Detail: jailBans(sys), Fix: "",
	}}
}
