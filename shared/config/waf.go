package config

import "slices"

// app.waf.mode values. Caddy on a VPS runs the Coraza WAF with the OWASP Core
// Rule Set; the mode decides what happens when a request trips the rules.
const (
	// WAFModeDetect logs a matching request to /var/log/caddy/audit.log and
	// lets it through (SecRuleEngine DetectionOnly). It is the default while
	// apps that never had working rules find their false positives; block
	// becomes the default in a later release.
	WAFModeDetect = "detect"
	// WAFModeBlock refuses a matching request with 403 (SecRuleEngine On),
	// and fail2ban's caddy-waf jail bans repeat offenders.
	WAFModeBlock = "block"
	// WAFModeOff renders no WAF at all.
	WAFModeOff = "off"
)

// wafModes lists the accepted app.waf.mode values.
func wafModes() []string {
	return []string{WAFModeDetect, WAFModeBlock, WAFModeOff}
}

// WAFConfig is app.waf in nextdeploy.yml.
type WAFConfig struct {
	// Mode is detect, block or off; empty means detect.
	Mode string `json:"mode,omitempty" yaml:"mode,omitempty"`
}

// ResolvedMode is the mode Caddy is rendered with: Mode, or detect when app.waf
// or its mode is unset. A value ValidateWAFConfig would refuse (only possible
// in metadata written by hand) also resolves to detect, so it never turns the
// WAF off.
func (w *WAFConfig) ResolvedMode() string {
	if w == nil || !slices.Contains(wafModes(), w.Mode) {
		return WAFModeDetect
	}

	return w.Mode
}

// ValidateWAFConfig rejects an app.waf.mode other than detect, block or off.
// A nil config or an empty mode is valid (detect).
func ValidateWAFConfig(waf *WAFConfig) error {
	if waf == nil || waf.Mode == "" || slices.Contains(wafModes(), waf.Mode) {
		return nil
	}

	return newConfigError(ErrInvalidWAFMode,
		"%s app.waf.mode %q is not valid: use detect (log attacks to /var/log/caddy/audit.log, "+
			"the default), block (refuse them with 403) or off (no WAF)",
		EmojiWarning, waf.Mode)
}
