package hostsec

import (
	"path"
	"strings"
)

// ── Coraza WAF mode per app ──────────────────────────────────────────────────.
//
// app.waf.mode decides whether the Coraza WAF in front of an app blocks what
// the OWASP Core Rule Set flags (block), only logs it (detect, the default)
// or is not there at all (off). The check reads the Caddy fragment the daemon
// rendered for each app rather than the app's nextdeploy.yml, so it reports
// what Caddy actually runs: a fragment rendered by a daemon from before the
// rules were loaded has a coraza_waf block with no rules, which inspects
// nothing and counts as off.

const (
	// chkWAF is the Finding.Check of this check, part of the JSON contract.
	chkWAF = "waf"

	// caddyFragmentGlob matches the per-app site fragments the daemon writes.
	caddyFragmentGlob = "/etc/caddy/nextdeploy.d/*.caddy"
	caddyFragmentExt  = ".caddy"

	// WAF modes as AppWAF.Mode reports them, the same words app.waf.mode uses.
	wafModeBlock  = "block"
	wafModeDetect = "detect"
	wafModeOff    = "off"

	// Markers in a rendered fragment (see shared/caddy siteHeaders).
	wafDirective    = "coraza_waf"
	wafRulesInclude = "Include @owasp_crs/"
	wafEngineOn     = "SecRuleEngine On"

	fixWAFDetect = "once /var/log/caddy/audit.log shows no false positives for your app, " +
		"set app.waf.mode: block in nextdeploy.yml and run `nextdeploy ship`"
	fixWAFOff = "set app.waf.mode: block (or detect, to log first) in nextdeploy.yml " +
		"and run `nextdeploy ship`"
)

// AppWAF is one app's WAF mode in the security report.
type AppWAF struct {
	App string `json:"app"`
	// Mode is block, detect or off.
	Mode string `json:"mode"`
	// NoRules is true when the fragment has a coraza_waf block that loads no
	// rules (rendered before the CRS Includes existed). Mode is then off.
	NoRules bool `json:"no_rules,omitempty"`
}

// wafModeOf reads the WAF mode out of a rendered site fragment.
func wafModeOf(fragment string) AppWAF {
	switch {
	case !strings.Contains(fragment, wafDirective):
		return AppWAF{App: "", Mode: wafModeOff, NoRules: false}
	case !strings.Contains(fragment, wafRulesInclude):
		return AppWAF{App: "", Mode: wafModeOff, NoRules: true}
	case strings.Contains(fragment, wafEngineOn):
		return AppWAF{App: "", Mode: wafModeBlock, NoRules: false}
	default:
		return AppWAF{App: "", Mode: wafModeDetect, NoRules: false}
	}
}

// appWAFModes is the WAF mode of every app with a Caddy fragment, by app name.
func appWAFModes(sys System) []AppWAF {
	var apps []AppWAF

	for _, fragment := range sys.glob(caddyFragmentGlob) {
		data, err := sys.read(fragment)
		if err != nil {
			continue
		}

		waf := wafModeOf(string(data))
		waf.App = strings.TrimSuffix(path.Base(fragment), caddyFragmentExt)
		apps = append(apps, waf)
	}

	return apps
}

// checkWAF reports apps whose WAF does not block: High for off, Medium for
// detect. It says nothing when no app has a fragment.
func checkWAF(apps []AppWAF) []Finding {
	if len(apps) == 0 {
		return nil
	}

	var off, detect []string

	for _, app := range apps {
		switch {
		case app.NoRules:
			off = append(off, app.App+" (coraza_waf loads no rules: rendered before the OWASP CRS was included)")
		case app.Mode == wafModeOff:
			off = append(off, app.App+" (app.waf.mode: off)")
		case app.Mode == wafModeDetect:
			detect = append(detect, app.App)
		default: // Block: nothing to report.
		}
	}

	var findings []Finding

	if len(off) > 0 {
		findings = append(findings, Finding{
			Severity: High, Check: chkWAF,
			Title:  "The WAF is off for some apps — nothing inspects their requests",
			Detail: off, Fix: fixWAFOff,
		})
	}

	if len(detect) > 0 {
		findings = append(findings, Finding{
			Severity: Medium, Check: chkWAF,
			Title: "The WAF is in detection-only mode for some apps — attacks are logged to " +
				"/var/log/caddy/audit.log, not blocked",
			Detail: detect, Fix: fixWAFDetect,
		})
	}

	if len(findings) == 0 {
		return []Finding{passed(chkWAF, "The WAF blocks attacks for every app")}
	}

	return findings
}
