package caddy

import (
	"strings"

	"github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

// HSTSFromConfig maps app.hsts from nextdeploy.yml (nil means not set).
func HSTSFromConfig(cfg *config.HSTSConfig) HSTS {
	if cfg == nil {
		return HSTS{IncludeSubdomains: false, Preload: false}
	}

	return HSTS{IncludeSubdomains: cfg.IncludeSubdomains, Preload: cfg.Preload}
}

// WAFModeFromConfig maps app.waf from nextdeploy.yml (nil means not set, which
// is detect).
func WAFModeFromConfig(cfg *config.WAFConfig) WAFMode {
	return WAFMode(cfg.ResolvedMode())
}

// CSPFromConfig maps app.csp from nextdeploy.yml (nil means not set, which is
// report-only with no extra sources).
func CSPFromConfig(cfg *config.CSPConfig) CSP {
	return CSP{Enforce: cfg.ResolvedMode() == config.CSPModeEnforce, Allow: cfg.AllowSources()}
}

// CSP is app.csp: whether browsers enforce the generated
// Content-Security-Policy, and the extra sources it allows per directive.
type CSP struct {
	// Enforce sends Content-Security-Policy. False, the default, sends
	// Content-Security-Policy-Report-Only, which blocks nothing.
	Enforce bool
	// Allow adds sources per directive (app.csp.allow).
	Allow map[string][]string
}

// headerName is the response header the policy is sent in.
func (c CSP) headerName() string {
	if c.Enforce {
		return "Content-Security-Policy"
	}

	return "Content-Security-Policy-Report-Only"
}

// value is the policy for the app's detected features plus Allow. Browsers
// ignore upgrade-insecure-requests in a report-only policy and log a console
// warning on every page saying so, so report-only leaves it out.
func (c CSP) value(features *nextcore.DetectedFeatures) string {
	policy := nextcore.BuildCSPAllowing(features, c.Allow)
	if c.Enforce {
		return policy
	}

	return strings.Replace(policy, " upgrade-insecure-requests;", "", 1)
}

// ClientIPSourceFromConfig maps app.behind_cloudflare from nextdeploy.yml.
func ClientIPSourceFromConfig(safe *config.SafeConfig) ClientIPSource {
	if safe != nil && safe.BehindCloudflare {
		return ClientIPCloudflare
	}

	return ClientIPDirect
}

// WAFMode is app.waf.mode: what the Coraza WAF does with a request that trips
// the OWASP Core Rule Set.
type WAFMode string

// WAF modes, the values app.waf.mode accepts.
const (
	// WAFDetect logs a matching request to the audit log and lets it through
	// (SecRuleEngine DetectionOnly). The default.
	WAFDetect WAFMode = config.WAFModeDetect
	// WAFBlock refuses a matching request with 403 (SecRuleEngine On).
	WAFBlock WAFMode = config.WAFModeBlock
	// WAFOff renders no coraza_waf block at all.
	WAFOff WAFMode = config.WAFModeOff
)

// ruleEngine is Coraza's SecRuleEngine value for the mode. Anything but
// block, the zero value included, is DetectionOnly.
func (m WAFMode) ruleEngine() string {
	if m == WAFBlock {
		return "On"
	}

	return "DetectionOnly"
}

// ClientIPFromConfig maps app.behind_cloudflare and ingress.trusted_proxies
// (ingress.type: external) from the release's config. The CLI refuses a
// config that sets both; Cloudflare wins here, as it is the narrower trust.
func ClientIPFromConfig(safe *config.SafeConfig) ClientIP {
	source := ClientIPSourceFromConfig(safe)
	if source == ClientIPDirect && safe != nil && len(safe.TrustedProxies) > 0 {
		return ClientIP{Source: ClientIPProxies, Proxies: safe.TrustedProxies, ProxyProtocol: safe.ProxyProtocol}
	}

	return ClientIP{Source: source, Proxies: nil, ProxyProtocol: false}
}
