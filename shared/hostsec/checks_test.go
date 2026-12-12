package hostsec

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func emptyOptions() *Options {
	return &Options{
		Baseline:     Baseline{CreatedAt: time.Time{}, Users: nil, SSHKeys: nil, Files: nil, Services: nil, Listeners: nil},
		HasBaseline:  false,
		IntegrityDir: "",
		AppsDir:      "",
		LoginWindow:  0,
	}
}

func TestWithDefaults(t *testing.T) {
	t.Parallel()

	opts := emptyOptions()
	got := opts.withDefaults()

	if got.LoginWindow != 7*24*time.Hour || got.IntegrityDir != DefaultIntegrityDir || got.AppsDir != DefaultAppsDir {
		t.Errorf("defaults = %+v", got)
	}

	if opts.LoginWindow != 0 || opts.IntegrityDir != "" {
		t.Error("withDefaults must not modify the caller's Options")
	}

	opts.LoginWindow, opts.AppsDir = time.Hour, "/srv"
	if kept := opts.withDefaults(); kept.LoginWindow != time.Hour || kept.AppsDir != "/srv" {
		t.Errorf("explicit values overwritten: %+v", kept)
	}
}

func TestParseSSHDConfig(t *testing.T) {
	t.Parallel()

	cfg := parseSSHDConfig("Port 22\nPasswordAuthentication YES\npasswordauthentication no\nlonely\n")
	if cfg["passwordauthentication"] != "yes" || cfg["port"] != "22" {
		t.Errorf("cfg = %v (first value must win, keys and values lower-cased)", cfg)
	}

	if _, ok := cfg["lonely"]; ok {
		t.Error("a key without a value must be skipped")
	}
}

func TestCheckSSH(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		out    string
		failed bool
		want   []Severity
	}{
		{name: "sshd -T fails", out: "", failed: true, want: []Severity{Info}},
		{name: "keys only", out: "passwordauthentication no\n", failed: false, want: []Severity{OK}},
		{name: "empty passwords", out: "permitemptypasswords yes\n", failed: false, want: []Severity{Critical}},
		{
			name: "all open", out: "passwordauthentication yes\npermitrootlogin yes\npermitemptypasswords yes\n",
			failed: false, want: []Severity{High, High, Critical},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			cmds := map[string]string{"sshd -T": test.out}
			if test.failed {
				cmds = nil
			}

			var got []Severity
			for _, f := range checkSSH(scriptedSystem(t, cmds)) {
				got = append(got, f.Severity)
			}

			if !slices.Equal(got, test.want) {
				t.Errorf("severities = %v, want %v", got, test.want)
			}
		})
	}
}

func TestFirewallActive(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		cmds map[string]string
		want string
	}{
		{name: "none", cmds: nil, want: ""},
		{name: "ufw", cmds: map[string]string{"ufw status": "Status: active\n"}, want: "ufw"},
		{name: "ufw inactive", cmds: map[string]string{"ufw status": "Status: inactive\n"}, want: ""},
		{name: "firewalld", cmds: map[string]string{"firewall-cmd --state": "running\n"}, want: "firewalld"},
		{
			name: "nftables", cmds: map[string]string{"nft list ruleset": "chain input { type filter hook input; policy drop; }"},
			want: "nftables",
		},
		{name: "nftables accept", cmds: map[string]string{"nft list ruleset": "hook input; policy accept;"}, want: ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			if got := firewallActive(scriptedSystem(t, test.cmds)); got != test.want {
				t.Errorf("firewallActive = %q, want %q", got, test.want)
			}
		})
	}
}

func TestCheckFirewall(t *testing.T) {
	t.Parallel()

	if f := checkFirewall(""); f.Severity != High {
		t.Errorf("no firewall = %+v", f)
	}

	if f := checkFirewall("ufw"); f.Severity != OK || f.Title != "ufw is active" {
		t.Errorf("ufw = %+v", f)
	}
}

func TestParseListener(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		line   string
		ok     bool
		proc   string
		port   int
		public bool
	}{
		{name: "short", line: "tcp LISTEN 0", ok: false, proc: "", port: 0, public: false},
		{name: "no colon", line: "tcp LISTEN 0 1 nocolon *:*", ok: false, proc: "", port: 0, public: false},
		{name: "bad port", line: "tcp LISTEN 0 1 1.2.3.4:http *:*", ok: false, proc: "", port: 0, public: false},
		{
			name: "public with proc", line: `tcp LISTEN 0 1 0.0.0.0:22 0.0.0.0:* users:(("sshd",pid=1,fd=3))`,
			ok: true, proc: "sshd", port: 22, public: true,
		},
		{name: "no proc", line: "tcp LISTEN 0 1 127.0.0.1:2019 0.0.0.0:*", ok: true, proc: "?", port: 2019, public: false},
		{name: "ipv6 zone", line: "udp UNCONN 0 0 [fe80::1%eth0]:546 [::]:*", ok: true, proc: "?", port: 546, public: true},
		{name: "ipv6 loopback", line: "tcp LISTEN 0 1 [::1]:5432 [::]:*", ok: true, proc: "?", port: 5432, public: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			got, ok := parseListener(test.line)
			if ok != test.ok {
				t.Fatalf("ok = %v, want %v", ok, test.ok)
			}

			if ok && (got.proc != test.proc || got.port != test.port || got.public != test.public) {
				t.Errorf("listener = %+v", got)
			}
		})
	}
}

func TestIsPublicBind(t *testing.T) {
	t.Parallel()

	tests := map[string]bool{
		"*": true, "": true, "0.0.0.0": true, "::": true, "not-an-ip": true,
		"127.0.0.1": false, "::1": false, "::ffff:127.0.0.1": false, "10.0.0.5": true,
	}
	for host, want := range tests {
		if got := isPublicBind(host); got != want {
			t.Errorf("isPublicBind(%q) = %v, want %v", host, got, want)
		}
	}
}

func TestProcessNameSets(t *testing.T) {
	t.Parallel()

	if !isExpectedPublic("caddy") || isExpectedPublic("node") {
		t.Error("isExpectedPublic wrong")
	}

	const nodeExe = "/usr/bin/node"

	if !isAppProc("node", nodeExe) || !isAppProc("MainThread", nodeExe) || isAppProc("caddy", "/usr/bin/caddy") {
		t.Error("isAppProc wrong")
	}

	if isAppProc("node", "/home/web/node") || isAppProc("node", "") || isAppProc("node", nodeExe+" (deleted)") {
		t.Error("isAppProc trusts a name without a system binary")
	}

	if !isKnownBusy("caddy", "/usr/bin/caddy") || !isKnownBusy("unattended-upgr", "/usr/bin/python3.12") ||
		isKnownBusy("xmrig", "/usr/bin/xmrig") || isKnownBusy("node", "/var/tmp/node") {
		t.Error("isKnownBusy wrong")
	}
}

func TestClassifyListeners(t *testing.T) {
	t.Parallel()

	found := []listener{
		{proto: "tcp", addr: "0.0.0.0:22", proc: "sshd", exe: "", port: 22, public: true},
		{proto: "tcp", addr: "*:3000", proc: "node", exe: "/usr/bin/node", port: 3000, public: true},
		{proto: "tcp", addr: "127.0.0.1:5432", proc: "postgres", exe: "", port: 5432, public: false},
		{proto: "tcp", addr: "0.0.0.0:6379", proc: "redis-server", exe: "", port: 6379, public: true},
		{proto: "tcp", addr: "0.0.0.0:4444", proc: "kworkerd", exe: "", port: 4444, public: true},
	}

	opts := emptyOptions()
	opts.HasBaseline = true
	opts.Baseline.Listeners = []string{"redis-server/tcp"}

	app, unexpected := classifyListeners(found, opts)
	if !slices.Equal(app, []string{"tcp *:3000 (node)"}) {
		t.Errorf("app = %v", app)
	}

	if !slices.Equal(unexpected, []string{"tcp 0.0.0.0:4444 (kworkerd)"}) {
		t.Errorf("unexpected = %v", unexpected)
	}
}

func TestListenerFindings(t *testing.T) {
	t.Parallel()

	if f := appListenerFinding([]string{"x"}, ""); f.Severity != High {
		t.Errorf("app without firewall = %+v", f)
	}

	if f := appListenerFinding([]string{"x"}, "ufw"); f.Severity != Info {
		t.Errorf("app behind firewall = %+v", f)
	}

	withBase := emptyOptions()
	withBase.HasBaseline = true

	tests := []struct {
		name     string
		firewall string
		opts     *Options
		sev      Severity
		suffix   string
	}{
		{name: "baseline, no firewall", firewall: "", opts: withBase, sev: High, suffix: "public address"},
		{name: "no baseline", firewall: "", opts: emptyOptions(), sev: Medium, suffix: "(check you expect them)"},
		{name: "behind firewall", firewall: "ufw", opts: withBase, sev: Medium, suffix: "(the firewall may block it)"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			f := unexpectedListenerFinding([]string{"x"}, test.firewall, test.opts)
			if f.Severity != test.sev || !strings.HasSuffix(f.Title, test.suffix) {
				t.Errorf("finding = %+v", f)
			}
		})
	}
}

func TestCheckListenersNoneUnexpected(t *testing.T) {
	t.Parallel()

	got := checkListeners(scriptedSystem(t, nil), "ufw", emptyOptions())
	if len(got) != 1 || got[0].Severity != OK {
		t.Errorf("findings = %+v", got)
	}
}

func TestIsMinerAndPrefixes(t *testing.T) {
	t.Parallel()

	if !isMiner("XMRig", "/usr/bin/anything") || !isMiner("bash", "/opt/kdevtmpfsi-x") || isMiner("bash", "/bin/bash") {
		t.Error("isMiner wrong")
	}

	if !hasAnyPrefix("/dev/shm/x", tempDirs()) || hasAnyPrefix("/usr/bin/x", tempDirs()) {
		t.Error("hasAnyPrefix wrong")
	}
}

func TestParseFloatOrZero(t *testing.T) {
	t.Parallel()

	if parseFloatOrZero("12.5") != 12.5 || parseFloatOrZero("x") != 0 {
		t.Error("parseFloatOrZero wrong")
	}
}

func TestReadUptime(t *testing.T) {
	t.Parallel()

	sys := scriptedSystem(t, nil)
	if readUptime(sys) != 0 {
		t.Error("missing /proc/uptime should be 0")
	}

	writeRooted(t, sys, "/proc/uptime", "  \n")

	if readUptime(sys) != 0 {
		t.Error("empty /proc/uptime should be 0")
	}

	writeRooted(t, sys, "/proc/uptime", "123.5 9.0\n")

	if readUptime(sys) != 123.5 {
		t.Error("uptime not parsed")
	}
}

func TestLifetimeCPU(t *testing.T) {
	t.Parallel()

	// 10 zero fields, utime, stime, 6 zero fields, starttime: indices 11, 12, 19.
	stat := func(utime, start string) string {
		return "1 (a b) S" + strings.Repeat(" 0", 10) + " " + utime + " 0" + strings.Repeat(" 0", 6) + " " + start
	}

	tests := []struct {
		name   string
		stat   string
		uptime float64
		want   float64
	}{
		{name: "no uptime", stat: stat("100", "0"), uptime: 0, want: 0},
		{name: "no paren", stat: "garbage", uptime: 1000, want: 0},
		{name: "too few fields", stat: "1 (a) S 0 0", uptime: 1000, want: 0},
		{name: "too young", stat: stat("100", "50000"), uptime: 1000, want: 0},
		{name: "half a cpu", stat: stat("50000", "0"), uptime: 1000, want: 50},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			sys := scriptedSystem(t, nil)
			writeRooted(t, sys, "/proc/1/stat", test.stat)

			if got := lifetimeCPU(sys, "/proc/1", test.uptime); got != test.want {
				t.Errorf("lifetimeCPU = %v, want %v", got, test.want)
			}
		})
	}

	if got := lifetimeCPU(scriptedSystem(t, nil), "/proc/404", 1000); got != 0 {
		t.Errorf("missing stat = %v", got)
	}
}

func TestProcScanFindings(t *testing.T) {
	t.Parallel()

	scan := procScan{fromTemp: []string{"t"}, miners: []string{"m"}, deleted: []string{"d"}, hogs: []string{"h"}}

	found := scan.findings()

	got := make([]Severity, 0, len(found))
	for i := range found {
		got = append(got, found[i].Severity)
	}

	if !slices.Equal(got, []Severity{Critical, Critical, Medium, Info}) {
		t.Errorf("severities = %v", got)
	}
}

func TestRootClones(t *testing.T) {
	t.Parallel()

	got := rootClones("root:x:0:0::/root:/bin/bash\ntoor:x:0:0::/root:/bin/sh\nbob:x:1000:1000::/home/bob:/bin/bash\nbad\n")
	if !slices.Equal(got, []string{"toor"}) {
		t.Errorf("rootClones = %v", got)
	}
}

func TestNewAccountsAndCheckAccounts(t *testing.T) {
	t.Parallel()

	sys := scriptedSystem(t, nil)
	if got := checkAccounts(sys, emptyOptions()); len(got) != 1 || got[0].Severity != Info {
		t.Errorf("unreadable passwd = %+v", got)
	}

	writeRooted(t, sys, "/etc/passwd", "root:x:0:0::/root:/bin/bash\nmallory:x:1001:1001::/home/m:/bin/bash\n")

	if newAccounts(sys, emptyOptions()) != nil {
		t.Error("without a baseline nothing is new")
	}

	opts := emptyOptions()
	opts.HasBaseline = true
	opts.Baseline.Users = []string{"root:0:/bin/bash"}

	added := newAccounts(sys, opts)
	if !slices.Equal(added, []string{"mallory (uid 1001, shell /bin/bash)"}) {
		t.Errorf("newAccounts = %v", added)
	}

	got := checkAccounts(sys, opts)
	if len(got) != 1 || got[0].Severity != High {
		t.Errorf("checkAccounts = %+v", got)
	}
}

func TestDiffWatched(t *testing.T) {
	t.Parallel()

	cur := map[string]string{
		"/etc/sudoers":         "same",
		"/etc/sudoers.d/evil":  "new",
		"/etc/cron.d/b":        "changed",
		"/etc/cron.d/a":        "new",
		"/var/spool/cron/root": "same",
	}
	base := map[string]string{
		"/etc/sudoers":         "same",
		"/etc/cron.d/b":        "old",
		"/var/spool/cron/root": "same",
		"/etc/cron.d/gone":     "x",
	}

	diff := diffWatched(cur, base)
	if !slices.Equal(diff.sudo, []string{"/etc/sudoers.d/evil (new)"}) {
		t.Errorf("sudo = %v", diff.sudo)
	}

	if !slices.Equal(diff.cron, []string{"/etc/cron.d/a (new)", "/etc/cron.d/b (changed)"}) {
		t.Errorf("cron = %v", diff.cron)
	}

	if !slices.Equal(diff.removed, []string{"/etc/cron.d/gone"}) {
		t.Errorf("removed = %v", diff.removed)
	}
}

func TestCheckWatchedFilesRemoved(t *testing.T) {
	t.Parallel()

	sys := scriptedSystem(t, nil)
	if checkWatchedFiles(sys, emptyOptions()) != nil {
		t.Error("no baseline should mean no findings")
	}

	opts := emptyOptions()
	opts.HasBaseline = true
	opts.Baseline.Files = map[string]string{"/etc/cron.d/gone": "x"}

	got := checkWatchedFiles(sys, opts)
	if len(got) != 1 || got[0].Severity != Info || got[0].Detail[0] != "/etc/cron.d/gone" {
		t.Errorf("findings = %+v", got)
	}

	opts.Baseline.Files = map[string]string{}
	if got = checkWatchedFiles(sys, opts); len(got) != 1 || got[0].Severity != OK {
		t.Errorf("unchanged = %+v", got)
	}
}

func TestCheckServicesWithoutBaseline(t *testing.T) {
	t.Parallel()

	if checkServices(scriptedSystem(t, nil), emptyOptions()) != nil {
		t.Error("no baseline should mean no findings")
	}
}

func TestReadSSHLogFallsBackToFiles(t *testing.T) {
	t.Parallel()

	sys := scriptedSystem(t, nil)
	if got := readSSHLog(sys, time.Hour); got != "" {
		t.Errorf("no sources = %q", got)
	}

	writeRooted(t, sys, "/var/log/secure", "from secure")

	if got := readSSHLog(sys, time.Hour); got != "from secure" {
		t.Errorf("secure fallback = %q", got)
	}

	writeRooted(t, sys, "/var/log/auth.log", "from auth.log")

	if got := readSSHLog(sys, time.Hour); got != "from auth.log" {
		t.Errorf("auth.log first = %q", got)
	}
}

func TestReadSSHLogUsesWindow(t *testing.T) {
	t.Parallel()

	sys := scriptedSystem(t, map[string]string{
		"journalctl -q --no-pager -o short-iso --since=-48h -t sshd -t sshd-session": "journal",
	})
	if got := readSSHLog(sys, 48*time.Hour); got != "journal" {
		t.Errorf("readSSHLog = %q", got)
	}
}

func TestParseSSHLog(t *testing.T) {
	t.Parallel()

	log := strings.Join([]string{
		"2026-12-01T09:00:00 h sshd[1]: Accepted publickey for root from 1.1.1.1 port 1 ssh2",
		"2026-12-01T10:00:00 h sshd[1]: Accepted publickey for root from 1.1.1.1 port 2 ssh2",
		"2026-12-01T11:00:00 h sshd[1]: Accepted password for bob from 2.2.2.2 port 3 ssh2",
		"2026-12-01T11:00:01 h sshd[1]: Failed password for invalid user admin from 3.3.3.3 port 4 ssh2",
		"2026-12-01T11:00:02 h sshd[1]: Invalid user test from 3.3.3.3 port 5",
		"noise",
	}, "\n")

	logins, failures := parseSSHLog(log)
	if len(logins) != 2 || logins[0].user != "bob" || logins[1].count != 2 || logins[1].last != "2026-12-01T10:00:00" {
		t.Errorf("logins = %+v %+v", logins[0], logins[1])
	}

	if failures["3.3.3.3"] != 2 || len(failures) != 1 {
		t.Errorf("failures = %v", failures)
	}
}

func TestSummarizeLogins(t *testing.T) {
	t.Parallel()

	sys := scriptedSystem(t, nil)
	sys.Country = func(ip string) string {
		if ip == "9.9.9.9" {
			return "DE"
		}

		return ""
	}

	list := []*loginAgg{
		{user: "root", ip: "9.9.9.9", method: "password", count: 1, last: "t2"},
		{user: "bob", ip: "8.8.8.8", method: "keyboard-interactive/pam", count: 3, last: "t1"},
		{user: "ci", ip: "7.7.7.7", method: "publickey", count: 1, last: "t0"},
	}

	sum := summarizeLogins(sys, list, map[string]int{"9.9.9.9": 5, "8.8.8.8": 4})
	if len(sum.all) != 3 || len(sum.password) != 2 || len(sum.afterBruteForce) != 1 {
		t.Fatalf("summary = %+v", sum)
	}

	if !strings.Contains(sum.all[0], "9.9.9.9 [DE] via password — 1x, last t2") {
		t.Errorf("line = %q", sum.all[0])
	}

	if !strings.Contains(sum.afterBruteForce[0], "(after 5 failed attempts from the same IP)") {
		t.Errorf("brute force = %q", sum.afterBruteForce[0])
	}
}

func TestCheckLoginsWithoutRecords(t *testing.T) {
	t.Parallel()

	got := checkLogins(scriptedSystem(t, nil), time.Hour)
	if len(got) != 1 || got[0].Severity != Info || got[0].Title != "No SSH login records found" {
		t.Errorf("findings = %+v", got)
	}
}

func TestFailedLoginsFindingTopFive(t *testing.T) {
	t.Parallel()

	failures := map[string]int{"a": 1, "b": 2, "c": 3, "d": 4, "e": 5, "f": 6, "g": 7}

	finding := failedLoginsFinding(failures)
	if len(finding.Detail) != 5 || finding.Detail[0] != "g — 7 attempts" || finding.Detail[4] != "c — 3 attempts" {
		t.Errorf("detail = %v", finding.Detail)
	}

	if !strings.HasPrefix(finding.Title, "28 failed SSH login attempts from 7 IPs (normal background noise;") {
		t.Errorf("title = %q", finding.Title)
	}
}

func TestHumanWindow(t *testing.T) {
	t.Parallel()

	tests := []struct {
		window time.Duration
		want   string
	}{
		{window: 7 * 24 * time.Hour, want: "7 days"},
		{window: 24 * time.Hour, want: "1 days"},
		{window: 36 * time.Hour, want: "36h0m0s"},
	}
	for _, test := range tests {
		if got := humanWindow(test.window); got != test.want {
			t.Errorf("humanWindow(%v) = %q, want %q", test.window, got, test.want)
		}
	}
}

func TestAutoUpdatesEnabled(t *testing.T) {
	t.Parallel()

	if autoUpdatesEnabled(scriptedSystem(t, nil)) {
		t.Error("nothing configured should be off")
	}

	for _, timer := range []string{"dnf-automatic.timer", "dnf-automatic-install.timer"} {
		sys := scriptedSystem(t, map[string]string{"systemctl is-enabled --quiet " + timer: ""})
		if !autoUpdatesEnabled(sys) {
			t.Errorf("%s should count as automatic updates", timer)
		}
	}
}

func TestCheckUpdatesRebootRequired(t *testing.T) {
	t.Parallel()

	sys := scriptedSystem(t, nil)
	writeRooted(t, sys, "/var/run/reboot-required", "")

	got := checkUpdates(sys)
	if len(got) != 2 || got[0].Severity != Medium || got[1].Title != "A security update (kernel or libc) is waiting for a reboot" {
		t.Errorf("findings = %+v", got)
	}
}

func TestJailBans(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		cmds map[string]string
		want []string
	}{
		{name: "client fails", cmds: nil, want: nil},
		{name: "no jail list", cmds: map[string]string{"fail2ban-client status": "Status\n"}, want: nil},
		{
			name: "two jails, one fails",
			cmds: map[string]string{
				"fail2ban-client status":       "Status\n`- Jail list:\tsshd, caddy\n",
				"fail2ban-client status sshd":  "   |- Currently banned: 2\n",
				"fail2ban-client status caddy": "",
			},
			want: []string{"sshd: 2 banned now"},
		},
		{
			name: "jail status errors",
			cmds: map[string]string{"fail2ban-client status": "`- Jail list: sshd,\n"},
			want: nil,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			if got := jailBans(scriptedSystem(t, test.cmds)); !slices.Equal(got, test.want) {
				t.Errorf("jailBans = %v, want %v", got, test.want)
			}
		})
	}
}

// TestClockCheck: an unsynchronized clock is a medium finding that prepare
// fixes; a synchronized one passes; no timedatectl reports nothing.
func TestClockCheck(t *testing.T) {
	for answer, want := range map[string]Severity{"yes\n": OK, "no\n": Medium} {
		box := newBox(t)
		box.cmds["timedatectl show"] = answer

		found := checkClock(box.sys())
		if len(found) != 1 || found[0].Severity != want || found[0].Check != chkClock {
			t.Errorf("NTPSynchronized=%q: findings = %+v, want one %s", answer, found, want)
		}
	}

	if found := checkClock(newBox(t).sys()); len(found) != 0 {
		t.Errorf("without timedatectl: findings = %+v, want none", found)
	}

	box := newBox(t)
	box.cmds["timedatectl show"] = "no\n"

	if !slicesContainsCheck(box.check(nil).Findings, chkClock) {
		t.Error("Run must include the clock check")
	}
}

func slicesContainsCheck(found []Finding, check string) bool {
	return slices.ContainsFunc(found, func(finding Finding) bool { return finding.Check == check })
}
