//go:build sim

package sim

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/v2/shared/caddy"
)

// T2: web-01 behind the edge (Cloudflare stand-in) with
// app.behind_cloudflare. The attacker sits on the public network: it can
// reach the edge like any visitor, and the origin's public address directly.

const (
	// outsider is an unbanned host on the public network (the mirror
	// container has curl), used to tell "origin closed" from "attacker banned".
	outsider = namePrefix + "ghmirror"
	attacker = namePrefix + "attacker"

	// wafProbe is a request the Coraza CRS blocks with 403.
	wafProbe     = "/?file=/etc/passwd"
	badRequests  = 8
	banTimeout   = 60 * time.Second
	banPoll      = 250 * time.Millisecond
	s8Bans       = 300
	s8MaxReloads = 2
	// s8MaxBurstReloads: B coalesces a burst of bans into one reload.
	s8MaxBurstReloads = 1
	s8QuietGap        = 3 * time.Second
	// s8Settle outlasts B's longest coalescing wait (30 s) so a pending
	// reload has run before reloads are counted.
	s8Settle    = 35 * time.Second
	s8Timeout   = 15 * time.Minute
	curlRefused = 7
	curlTimeout = 28
	t2Tabs      = 20

	// The app.waf.mode values the scenarios ship with. detect (the default)
	// logs a probe and answers it; only block answers 403, and only block's
	// "Access denied" line is what the caddy-waf jail bans on.
	wafDetect = "detect"
	wafBlock  = "block"
	// detectProbes is how many probes S5 sends while the WAF only detects.
	detectProbes = 3
	// corazaWarning starts each rule match Coraza writes to audit.log.
	corazaWarning = "Coraza: Warning."
)

// t2 starts web-01, the edge and the attacker, and prepares and ships
// release N with behindCloudflare and app.waf.mode waf ("" leaves it unset).
func (s *Scenario) t2(behindCloudflare bool, waf string) (*Node, *App) {
	s.T.Helper()

	node := s.Node(1)
	s.Must(s.Topo.StartEdge(s.Ctx(), EdgeOptions{CacheHTML: false, ProbePath: ""}, node), "start edge")
	s.Must(s.Topo.StartAttacker(s.Ctx()), "start attacker")

	app, err := s.Env.prepareApp(s.Ctx(), AppVariant{Release: releaseN, BlobMB: 0})
	s.Must(err, "prepare app "+releaseN)

	app.WAF = waf
	s.Configure(app, behindCloudflare, node)
	s.Prepare(app)
	s.Ship(app)
	s.WaitServing(s.EdgeDoor(), releaseN, serveTimeout)

	return node, app
}

// direct curls / on the origin's public address from container, skipping
// the edge.
func (s *Scenario) direct(container string, node *Node) (status, curlExit int) {
	return s.Topo.Curl(s.Ctx(), container, "-k", "--resolve", Domain+":443:"+node.PublicIP, "https://"+Domain+"/")
}

// viaEdge curls through the edge from container.
func (s *Scenario) viaEdge(container, path string) (status, curlExit int) {
	return s.Topo.Curl(s.Ctx(), container, "http://"+s.Topo.EdgePublicIP()+":"+strconv.Itoa(edgePort)+path)
}

func (s *Scenario) ufwStatus(node *Node) string {
	s.T.Helper()

	out, err := node.Exec(s.Ctx(), "ufw status verbose")
	s.Must(err, "ufw status")

	return out
}

func refused(status, curlExit int) bool {
	return status == 0 && (curlExit == curlRefused || curlExit == curlTimeout)
}

// TestS4_OriginLockdown: the attacker curls the origin's 443 directly.
// Pass: served before the Cloudflare prepare, refused after it.
func TestS4_OriginLockdown(t *testing.T) {
	Run(t, "S4", "attacker reaches the origin directly: served before, refused after", func(scn *Scenario) {
		node, app := scn.t2(false, "")

		status, exit := scn.direct(attacker, node)
		scn.Checkf("served before lockdown", Holds(status == http.StatusOK),
			"direct to %s:443 without behind_cloudflare: status %d (curl exit %d)", node.PublicIP, status, exit)

		scn.Configure(app, true, node)
		scn.Prepare(app)
		scn.Ship(app)

		status, exit = scn.direct(attacker, node)
		scn.Checkf("refused after lockdown", Holds(refused(status, exit)),
			"direct to %s:443 with behind_cloudflare: status %d (curl exit %d)", node.PublicIP, status, exit)

		status, exit = scn.direct(outsider, node)
		scn.Checkf("refused for any outsider", Holds(refused(status, exit)), "status %d (curl exit %d)", status, exit)

		status, exit = scn.viaEdge(attacker, "/")
		scn.Checkf("edge still serves", Holds(status == http.StatusOK), "via edge: status %d (curl exit %d)", status, exit)

		scn.Metric("ufw_after", scn.ufwStatus(node))
	})
}

// banAttacker sends WAF-tripping requests through the edge and returns the
// time from the last one until the attacker's normal requests get 403.
func (s *Scenario) banAttacker() time.Duration {
	s.T.Helper()

	status, exit := s.viaEdge(attacker, "/")
	s.Checkf("attacker served before tripping the WAF", Holds(status == http.StatusOK), "status %d (curl exit %d)",
		status, exit)

	blocked := 0

	for range badRequests {
		status, _ = s.viaEdge(attacker, wafProbe)
		if status == http.StatusForbidden {
			blocked++
		}
	}

	last := time.Now()

	s.Checkf("WAF blocks the probe", Holds(blocked == badRequests), "%d/%d probes got 403", blocked, badRequests)

	var banned time.Duration

	err := waitFor(s.Ctx(), banTimeout, banPoll, "attacker banned", func() error {
		status, _ = s.viaEdge(attacker, "/")
		if status == http.StatusForbidden {
			banned = time.Since(last)

			return nil
		}

		return fmt.Errorf("%w: attacker still gets %d", errWaitTimedOut, status)
	})

	s.Checkf("attacker banned through the edge", Holds(err == nil), "%v", err)

	return banned
}

// detectOnly sends probes through the edge with the WAF in detect mode.
// Pass: each is answered (not 403), audit.log has Coraza's warnings for the
// attacker, and nobody is banned.
func (s *Scenario) detectOnly(node *Node) {
	s.T.Helper()

	answered := 0

	for range detectProbes {
		status, _ := s.viaEdge(attacker, wafProbe)
		if status != http.StatusForbidden && status != 0 {
			answered++
		}
	}

	s.Checkf("detect answers the probes", Holds(answered == detectProbes), "%d/%d probes answered", answered,
		detectProbes)

	audit, err := node.Exec(s.Ctx(), "cat /var/log/caddy/audit.log")
	s.Must(err, "read audit.log")

	logged := strings.Contains(audit, `[client "`+s.Topo.AttackerIP()+`"] `+corazaWarning)
	s.Checkf("detect logs the probes", Holds(logged && !strings.Contains(audit, "Coraza: Access denied")),
		"audit.log has the attacker's warnings: %v; tail:\n%s", logged, tail(audit))

	// A ban would need an "Access denied" line, which detect never writes;
	// the jail's poll interval is well under the time the probes took.
	sleepCtx(s.Ctx(), 2*time.Second)

	bans, err := node.Exec(s.Ctx(), "cat "+caddy.BanFilePath)
	s.Must(err, "read ban file")
	s.Checkf("detect bans no one", Holds(!strings.Contains(bans, s.Topo.AttackerIP())), "ban file:\n%s", bans)
}

// TestS5_BanThroughEdge: the attacker probes through the edge with the WAF
// in detect mode, then trips it in block mode.
// Pass: detect answers and logs the probes and bans no one; in block the
// attacker gets 403 within one fail2ban cycle; visitors through the same
// edge get 200; `ufw status` unchanged.
func TestS5_BanThroughEdge(t *testing.T) {
	Run(t, "S5", "attacker trips the WAF through the edge and is banned by client IP", func(scn *Scenario) {
		node, app := scn.t2(true, wafDetect)
		scn.detectOnly(node)

		app.WAF = wafBlock
		scn.Configure(app, true, node)
		scn.Ship(app)
		scn.WaitServing(scn.EdgeDoor(), releaseN, serveTimeout)

		before := scn.ufwStatus(node)

		door := scn.EdgeDoor()
		tabs := OpenTabs(scn.Ctx(), door, scn.Rec, LoadOptions{Tabs: t2Tabs, Seed: 5})

		stop := scn.runInBackground(tabs, time.Second)

		banned := scn.banAttacker()
		scn.Metric("time_to_ban_s", banned.Seconds())

		sleepCtx(scn.Ctx(), settleAfter)
		stop()

		stats := scn.Rec.Stats()
		scn.Visitors(&stats)

		failures := stats.Requests - stats.Classes[ClassOK]
		scn.Checkf("visitors through the same edge unaffected", Holds(failures == 0 && stats.Requests > 0),
			"%d requests, %s", stats.Requests, formatClasses(stats.Classes))

		bans, err := node.Exec(scn.Ctx(), "cat "+caddy.BanFilePath)
		scn.Must(err, "read ban file")
		scn.Checkf("ban is by client IP", Holds(strings.Contains(bans, scn.Topo.AttackerIP())), "ban file:\n%s", bans)
		scn.Checkf("edge not banned", Holds(!strings.Contains(bans, scn.Topo.EdgeIP())), "ban file:\n%s", bans)

		after := scn.ufwStatus(node)
		scn.Checkf("ufw status unchanged", Holds(after == before), "before:\n%s\nafter:\n%s", before, after)
	})
}

// TestS6_TurnCloudflareOff: switch behind_cloudflare off and re-prepare,
// then back on and re-prepare.
// Pass: origin open again, ban file still valid, Caddy validates, and the
// attacker banned through the edge stays banned both ways: in the firewall
// once off Cloudflare, back in Caddy's ban list once on it again.
func TestS6_TurnCloudflareOff(t *testing.T) {
	Run(t, "S6", "behind_cloudflare off and on again: origin reopens, bans survive both switches", func(scn *Scenario) {
		node, app := scn.t2(true, wafBlock)
		scn.banAttacker()

		status, exit := scn.direct(outsider, node)
		scn.Checkf("locked while behind Cloudflare", Holds(refused(status, exit)), "status %d (curl exit %d)", status, exit)

		scn.Configure(app, false, node)
		scn.Prepare(app)

		status, exit = scn.direct(outsider, node)
		scn.Checkf("origin open again", Holds(status == http.StatusOK), "direct: status %d (curl exit %d)", status, exit)

		bans, err := node.Exec(scn.Ctx(), "cat "+caddy.BanFilePath)
		// Off Cloudflare the jails ban in the firewall again, so fail2ban
		// flushes the Caddy list and re-bans the attacker by packet source:
		// the file must stay a valid snippet, and the attacker stay banned.
		scn.Checkf("ban file still valid", Holds(err == nil && strings.Contains(bans, "(nextdeploy_bans)")),
			"%v\n%s", err, bans)

		status, exit = scn.direct(attacker, node)
		scn.Checkf("attacker still banned (now in the firewall)",
			Holds(refused(status, exit) || status == http.StatusForbidden), "direct: status %d (curl exit %d)",
			status, exit)

		out, err := node.Exec(scn.Ctx(), "caddy validate --config /etc/caddy/Caddyfile --adapter caddyfile 2>&1")
		scn.Checkf("Caddy validates", Holds(err == nil), "%v\n%s", err, tail(out))

		status, exit = scn.viaEdge(outsider, "/")
		scn.Checkf("edge still serves", Holds(status == http.StatusOK), "status %d (curl exit %d)", status, exit)

		scn.Metric("ufw_after", scn.ufwStatus(node))

		// Back behind Cloudflare: fail2ban moves the ban from the firewall
		// back to Caddy's list, where the edge's traffic meets it.
		scn.Configure(app, true, node)
		scn.Prepare(app)

		bans, err = node.Exec(scn.Ctx(), "cat "+caddy.BanFilePath)
		scn.Checkf("ban back in Caddy's list", Holds(err == nil && strings.Contains(bans, scn.Topo.AttackerIP())),
			"%v\n%s", err, bans)

		status, exit = scn.viaEdge(attacker, "/")
		scn.Checkf("attacker still banned through the edge", Holds(status == http.StatusForbidden),
			"via edge: status %d (curl exit %d)", status, exit)

		status, exit = scn.viaEdge(outsider, "/")
		scn.Checkf("edge serves everyone else", Holds(status == http.StatusOK), "status %d (curl exit %d)", status,
			exit)
	})
}

// TestS7_OldCLIKeepsLockdown: the released CLI (before the lockdown
// existed) runs prepare on a locked-down host. Pass: lockdown kept.
func TestS7_OldCLIKeepsLockdown(t *testing.T) {
	Run(t, "S7", "released CLI "+OldCLIVersion+" re-runs prepare: lockdown kept", func(scn *Scenario) {
		node, app := scn.t2(true, "")
		before := scn.ufwStatus(node)

		oldBin, err := scn.Env.OldCLI(scn.Ctx(), OldCLIVersion)
		scn.Must(err, "download CLI "+OldCLIVersion)

		old := newCLI(oldBin, scn.CLI.Home, scn.LogDir)
		run := old.Run(scn.Ctx(), app, "prepare", "--allow-root")
		scn.Checkf("old CLI prepare succeeds", Holds(run.Err == nil), "%v\n%s", run.Err, tail(run.Output))
		scn.Metric("old_cli_prepare_s", run.Duration.Seconds())

		status, exit := scn.direct(outsider, node)
		scn.Checkf("origin still locked to Cloudflare", Holds(refused(status, exit)),
			"direct after old-CLI prepare: status %d (curl exit %d)", status, exit)

		after := scn.ufwStatus(node)
		scn.Checkf("ufw rules unchanged", Holds(after == before), "before:\n%s\nafter:\n%s", before, after)

		status, exit = scn.viaEdge(outsider, "/")
		scn.Checkf("edge still serves", Holds(status == http.StatusOK), "status %d (curl exit %d)", status, exit)
	})
}

// TestS8_Fail2banRestartWithBans: restart fail2ban with 300 active bans.
// Pass: at most 2 Caddy reloads for the restart (the plan), and at most 1
// for the burst of 300 bans that seeds them (B coalesces a burst's reloads).
func TestS8_Fail2banRestartWithBans(t *testing.T) {
	Run(t, "S8", "restart fail2ban with 300 active bans: at most 2 Caddy reloads", func(scn *Scenario) {
		node, _ := scn.t2(true, "")

		ips := banIPs(s8Bans)

		// The ship's own Caddy reload can land in the second the window
		// opens (journalctl --since has 1 s resolution): open it after a
		// quiet gap and ban a second later.
		sleepCtx(scn.Ctx(), s8QuietGap)

		since := scn.nodeNow(node)

		sleepCtx(scn.Ctx(), time.Second)

		start := time.Now()
		_, err := node.Exec(scn.Ctx(), "fail2ban-client set caddy banip "+strings.Join(ips, " "))
		scn.Must(err, "ban 300 IPs")

		scn.waitBans(node, s8Bans)
		seedReloads := scn.caddyReloadsSince(node, since)
		scn.Metric("seed_ban_reloads", seedReloads)
		scn.Metric("seed_ban_s", time.Since(start).Seconds())
		scn.Checkf("a burst of 300 bans reloads Caddy at most once", Holds(seedReloads <= s8MaxBurstReloads),
			"%d reloads", seedReloads)

		since = scn.nodeNow(node)
		start = time.Now()

		_, err = node.Exec(scn.Ctx(), "systemctl restart fail2ban")
		scn.Must(err, "restart fail2ban")

		scn.waitBans(node, s8Bans)
		scn.Metric("restart_s", time.Since(start).Seconds())

		counted := scn.caddyReloadsSince(node, since)
		scn.Metric("caddy_reloads_on_restart", counted)
		scn.Checkf("restart reloads Caddy at most twice", Holds(counted <= s8MaxReloads), "%d reloads", counted)

		restored := scn.bansInFile(node)
		scn.Checkf("all bans restored", Holds(restored == s8Bans), "%d IPs in the ban file", restored)
	})
}

// banIPs returns n documentation addresses.
func banIPs(n int) []string {
	ips := make([]string, 0, n)

	for _, prefix := range []string{"203.0.113.", "192.0.2.", "100.64.0."} {
		for host := 1; host <= 254 && len(ips) < n; host++ {
			ips = append(ips, prefix+strconv.Itoa(host))
		}
	}

	return ips
}

func (s *Scenario) nodeNow(node *Node) string {
	s.T.Helper()

	out, err := node.Exec(s.Ctx(), "date +%s")
	s.Must(err, "node clock")

	return strings.TrimSpace(out)
}

// caddyReloadsSince counts `systemctl reload caddy` runs since epoch.
func (s *Scenario) caddyReloadsSince(node *Node, epoch string) int {
	s.T.Helper()

	out, err := node.Exec(s.Ctx(), "journalctl --no-pager -u caddy --since @"+epoch+
		" | grep -c 'Reloading caddy' || true")
	s.Must(err, "count reloads")

	count, err := strconv.Atoi(strings.TrimSpace(out))
	s.Must(err, "parse reload count")

	return count
}

func (s *Scenario) bansInFile(node *Node) int {
	s.T.Helper()

	out, err := node.Exec(s.Ctx(), "cat "+caddy.BanFilePath)
	if err != nil {
		return -1
	}

	line := ""

	for candidate := range strings.SplitSeq(out, "\n") {
		if strings.Contains(candidate, "client_ip") {
			line = candidate
		}
	}

	fields := strings.Fields(line)
	if len(fields) < 2 {
		return 0
	}

	return len(fields) - 2 // "@nextdeploy_banned client_ip" then the IPs.
}

// waitBans waits until the ban file holds want IPs and has stopped
// changing for s8Settle, which outlasts B's coalescing window, so every
// reload the change caused has run.
func (s *Scenario) waitBans(node *Node, want int) {
	s.T.Helper()

	stableSince := time.Time{}
	last := -1

	err := waitFor(s.Ctx(), s8Timeout, time.Second, "ban file settles at "+strconv.Itoa(want), func() error {
		count := s.bansInFile(node)
		if count != last {
			last = count
			stableSince = time.Now()
		}

		if count == want && time.Since(stableSince) >= s8Settle {
			return nil
		}

		return fmt.Errorf("%w: %d IPs in the ban file", errWaitTimedOut, count)
	})
	s.Checkf("ban file reached "+strconv.Itoa(want), Holds(err == nil), "%v", err)
}
