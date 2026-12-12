package hostsec

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
)

// ── Sites a Cloudflare lockdown cuts off ─────────────────────────────────────.
//
// The firewall is host-wide, but app.behind_cloudflare is per app. When
// prepare locks a host to Cloudflare's ranges, every site on it must be
// proxied (orange cloud): one whose DNS points straight at the origin stops
// answering, with nothing in any log to say why. This check names those
// apps. It warns and never fails: the DNS may well be proxied already.

const (
	// appMetadataGlobs are where the active release of every app records its
	// nextdeploy.yml (app.behind_cloudflare included); the daemon reads the
	// same two places.
	appsRoot              = "/opt/nextdeploy/apps/"
	appMetadataGlob       = appsRoot + "*/current/.nextdeploy/metadata.json"
	appMetadataGlobLegacy = appsRoot + "*/current/metadata.json"

	// ufwCloudflareComment ends every rule prepare adds for Cloudflare.
	ufwCloudflareComment = "via cloudflare (nextdeploy)"
	// firewalldCloudflareIPSet is the ipset prepare's rich rules admit.
	firewalldCloudflareIPSet = "nextdeploy-cf4"

	fixLockdown = "set app.behind_cloudflare: true for these apps and proxy their DNS records " +
		"(orange cloud) — or, if this host should serve them directly, " +
		"run `nextdeploy prepare` from an app with app.behind_cloudflare: false to reopen 80/443"

	// ufwProxiesComment ends every rule prepare adds for the load balancer
	// proxies of ingress.type: external (--trusted-proxies).
	ufwProxiesComment = "via load balancer (nextdeploy)"
	// firewalldProxiesIPSet4/6 are the ipsets prepare's rich rules admit
	// for those proxies.
	firewalldProxiesIPSet4 = "nextdeploy-lb4"
	firewalldProxiesIPSet6 = "nextdeploy-lb6"

	cloudflareLockdownLine = "this host accepts web traffic only from Cloudflare, but %s is not behind_cloudflare: " +
		"it answers only if its DNS is proxied (orange cloud)"
	proxiesLockdownLine = "this host accepts web traffic only from the load balancer's proxies, but %s is not " +
		"ingress.type: external: it answers only if the load balancer routes to it"

	fixProxiesLockdown = "put these apps behind the load balancer too (ingress.type: external with " +
		"ingress.trusted_proxies, then redeploy) — or, if this host should serve them directly, " +
		"run `nextdeploy prepare` from an app without ingress.trusted_proxies to reopen 80/443"

	// ufwDefaultsPath says whether ufw manages IPv6 (IPV6=yes).
	ufwDefaultsPath = "/etc/default/ufw"

	lockdownIPv6Title = "80/443 are locked to %s over IPv4 only: ufw does not manage IPv6 (IPV6=no in " +
		ufwDefaultsPath + "), and this host has a public IPv6 address, so anyone can reach 80/443 over IPv6"
	fixLockdownIPv6 = "set IPV6=yes in " + ufwDefaultsPath + ", run `ufw reload`, then re-run `nextdeploy prepare` " +
		"so the IPv6 rules are added too — or remove the host's public IPv6 address"
	lockdownIPv6Line = "%s: 80/443 are locked over IPv4 only; ufw does not manage IPv6 and this host has a public " +
		"IPv6 address (set IPV6=yes in " + ufwDefaultsPath + " and re-run prepare)"

	lockedToCloudflareName = "Cloudflare"
	lockedToProxiesName    = "the load balancer"
)

// appMetadata is the part of a release's metadata.json this check reads.
type appMetadata struct {
	Config appConfig `json:"config"`
}

// appConfig is the release's nextdeploy.yml, as the daemon stores it.
type appConfig struct {
	AppName          string   `json:"app_name"`
	Domain           string   `json:"domain"`
	BehindCloudflare bool     `json:"behind_cloudflare"`
	TrustedProxies   []string `json:"trusted_proxies"`
}

// lockedToCloudflare reports whether prepare limited 80/443 to Cloudflare's
// ranges in the active firewall.
func lockedToCloudflare(sys System, active string) bool {
	switch active {
	case firewallUFW:
		out, err := sys.run("ufw", "status")

		return err == nil && strings.Contains(out, ufwCloudflareComment)
	case firewallFirewalld:
		out, err := sys.run("firewall-cmd", "--get-ipsets")

		return err == nil && slices.Contains(strings.Fields(out), firewalldCloudflareIPSet)
	default:
		return false
	}
}

// lockedToProxies reports whether prepare limited 80/443 to the load
// balancer proxies of ingress.type: external in the active firewall.
func lockedToProxies(sys System, active string) bool {
	switch active {
	case firewallUFW:
		out, err := sys.run("ufw", "status")

		return err == nil && strings.Contains(out, ufwProxiesComment)
	case firewallFirewalld:
		out, err := sys.run("firewall-cmd", "--get-ipsets")
		sets := strings.Fields(out)

		return err == nil && (slices.Contains(sets, firewalldProxiesIPSet4) || slices.Contains(sets, firewalldProxiesIPSet6))
	default:
		return false
	}
}

// appsNotBehindCloudflare lists "app (domain)" for each active app whose
// nextdeploy.yml does not set app.behind_cloudflare.
func appsNotBehindCloudflare(sys System) []string {
	return activeAppsWhere(sys, func(cfg *appConfig) bool { return !cfg.BehindCloudflare })
}

// appsNotBehindProxies lists "app (domain)" for each active app whose
// nextdeploy.yml has no ingress.trusted_proxies (ingress.type: external).
func appsNotBehindProxies(sys System) []string {
	return activeAppsWhere(sys, func(cfg *appConfig) bool { return len(cfg.TrustedProxies) == 0 })
}

// activeAppsWhere lists "app (domain)" for each active app whose recorded
// nextdeploy.yml matches.
func activeAppsWhere(sys System, match func(cfg *appConfig) bool) []string {
	seen := map[string]bool{}

	var apps []string

	for _, path := range append(sys.glob(appMetadataGlob), sys.glob(appMetadataGlobLegacy)...) {
		appDir, _, _ := strings.Cut(strings.TrimPrefix(path, appsRoot), "/")
		if seen[appDir] {
			continue
		}

		data, err := sys.read(path)
		if err != nil {
			continue
		}

		var meta appMetadata

		err = json.Unmarshal(data, &meta)
		if err != nil {
			continue
		}

		seen[appDir] = true

		if !match(&meta.Config) {
			continue
		}

		apps = append(apps, describeApp(appDir, meta))
	}

	return apps
}

// describeApp is "app (domain)", or just the app without a domain.
func describeApp(appDir string, meta appMetadata) string {
	name := meta.Config.AppName
	if name == "" {
		name = filepath.Base(appDir)
	}

	if meta.Config.Domain == "" {
		return name
	}

	return name + " (" + meta.Config.Domain + ")"
}

// checkCloudflareLockdown flags apps a Cloudflare-only firewall cuts off.
// It says nothing when the firewall is not locked to Cloudflare.
func checkCloudflareLockdown(sys System, active string) []Finding {
	if !lockedToCloudflare(sys, active) {
		return nil
	}

	findings := lockdownIPv6Findings(sys, active, lockedToCloudflareName)

	apps := appsNotBehindCloudflare(sys)
	if len(apps) == 0 {
		return append(findings, passed(chkFirewall, "Locked to Cloudflare: every app on this host is behind_cloudflare"))
	}

	return append(findings, Finding{
		Severity: Medium, Check: chkFirewall,
		Title: "80/443 accept only Cloudflare, but some apps are not behind_cloudflare — " +
			"they answer only if their DNS is proxied (orange cloud)",
		Detail: apps,
		Fix:    fixLockdown,
	})
}

// checkProxiesLockdown flags apps a firewall locked to load balancer
// proxies (ingress.type: external) cuts off: their visitors never reach
// the host. It says nothing when the firewall is not locked that way.
func checkProxiesLockdown(sys System, active string) []Finding {
	if !lockedToProxies(sys, active) {
		return nil
	}

	findings := lockdownIPv6Findings(sys, active, lockedToProxiesName)

	apps := appsNotBehindProxies(sys)
	if len(apps) == 0 {
		return append(findings,
			passed(chkFirewall, "Locked to load balancer proxies: every app on this host is behind them"))
	}

	return append(findings, Finding{
		Severity: Medium, Check: chkFirewall,
		Title: "80/443 accept only the load balancer's proxies, but some apps are not ingress.type: external — " +
			"they answer only if the load balancer routes to them",
		Detail: apps,
		Fix:    fixProxiesLockdown,
	})
}

// lockdownIPv6Findings warns when a ufw lockdown covers IPv4 only: with
// IPV6=no ufw neither filters IPv6 nor takes IPv6 rules, so a host with a
// public IPv6 address serves 80/443 to anyone over it. That is the same
// bypass as 80/443 open to everyone over IPv4 (High in
// checkCloudflareOrigin), so it carries the same severity. firewalld filters
// both families, so it is never flagged. Detail stays empty: it names no
// app, and lockdownLines prints one line per app.
func lockdownIPv6Findings(sys System, active, lockedTo string) []Finding {
	if !lockdownMissesIPv6(sys, active) {
		return nil
	}

	return []Finding{{
		Severity: High, Check: chkFirewall,
		Title:  fmt.Sprintf(lockdownIPv6Title, lockedTo),
		Detail: nil,
		Fix:    fixLockdownIPv6,
	}}
}

// lockdownMissesIPv6 reports whether the active firewall is ufw without
// IPv6 on a host with a global IPv6 address. A host whose addresses can't
// be read is not flagged.
func lockdownMissesIPv6(sys System, active string) bool {
	if active != firewallUFW || UFWManagesIPv6(sys) {
		return false
	}

	return HasGlobalIPv6(sys)
}

// UFWManagesIPv6 reports whether /etc/default/ufw sets IPV6=yes. An
// unreadable file counts as no, as prepare reads it.
func UFWManagesIPv6(sys System) bool {
	data, err := sys.read(ufwDefaultsPath)
	if err != nil {
		return false
	}

	for line := range strings.SplitSeq(string(data), "\n") {
		if strings.ReplaceAll(strings.TrimSpace(line), `"`, "") == "IPV6=yes" {
			return true
		}
	}

	return false
}

// HasGlobalIPv6 reports whether `ip -6 addr show scope global` lists an
// address: the host is reachable over IPv6 from the internet (or a routed
// prefix). A failed command counts as no.
func HasGlobalIPv6(sys System) bool {
	out, err := sys.run("ip", "-6", "addr", "show", "scope", "global")

	return err == nil && strings.Contains(out, "inet6 ")
}

// LockdownWarnings is checkCloudflareLockdown and checkProxiesLockdown for
// `nextdeployd status`: one line per app a locked firewall may cut off,
// none otherwise.
func LockdownWarnings(sys System) []string {
	active := firewallActive(sys)

	warnings := lockdownLines(checkCloudflareLockdown(sys, active), cloudflareLockdownLine)
	warnings = append(warnings, lockdownLines(checkProxiesLockdown(sys, active), proxiesLockdownLine)...)

	if (lockedToCloudflare(sys, active) || lockedToProxies(sys, active)) && lockdownMissesIPv6(sys, active) {
		warnings = append(warnings, fmt.Sprintf(lockdownIPv6Line, "this host"))
	}

	return warnings
}

// lockdownLines is one line per app of each non-OK finding.
func lockdownLines(findings []Finding, format string) []string {
	var lines []string

	for i := range findings {
		if findings[i].Severity == OK {
			continue
		}

		for _, app := range findings[i].Detail {
			lines = append(lines, fmt.Sprintf(format, app))
		}
	}

	return lines
}

// CloudflareLockdownWarnings is the Cloudflare half of LockdownWarnings.
func CloudflareLockdownWarnings(sys System) []string {
	return lockdownLines(checkCloudflareLockdown(sys, firewallActive(sys)), cloudflareLockdownLine)
}
