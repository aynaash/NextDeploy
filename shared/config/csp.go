package config

import (
	"maps"
	"slices"
	"strings"
)

// app.csp.mode values. On a VPS, Caddy adds a Content-Security-Policy built
// from what the app uses (next/image hosts, well-known services) plus
// app.csp.allow. The mode decides whether browsers enforce it.
const (
	// CSPModeReportOnly sends the policy as Content-Security-Policy-Report-Only:
	// browsers report what it would block and block nothing. It is the
	// default, so an app whose scripts or embeds the detection misses keeps
	// working after an upgrade.
	CSPModeReportOnly = "report-only"
	// CSPModeEnforce sends the policy as Content-Security-Policy: browsers
	// block anything it does not allow.
	CSPModeEnforce = "enforce"
)

// cspModes lists the accepted app.csp.mode values.
func cspModes() []string {
	return []string{CSPModeReportOnly, CSPModeEnforce}
}

// CSPAllowDirectives lists the directives app.csp.allow may add sources to:
// the fetch directives the generated policy writes.
func CSPAllowDirectives() []string {
	return []string{
		"default-src", "script-src", "style-src", "img-src",
		"frame-src", "connect-src", "font-src", "media-src",
	}
}

// CSPConfig is app.csp in nextdeploy.yml.
type CSPConfig struct {
	// Mode is report-only or enforce; empty means report-only.
	Mode string `json:"mode,omitempty" yaml:"mode,omitempty"`
	// Allow adds sources to a directive of the generated policy, for example
	// script-src: [https://plausible.io]. Keys are CSPAllowDirectives.
	Allow map[string][]string `json:"allow,omitempty" yaml:"allow,omitempty"`
}

// ResolvedMode is the mode Caddy is rendered with: Mode, or report-only when
// app.csp or its mode is unset or not valid (only possible in metadata
// written by hand), so a bad value never starts blocking.
func (c *CSPConfig) ResolvedMode() string {
	if c == nil || !slices.Contains(cspModes(), c.Mode) {
		return CSPModeReportOnly
	}

	return c.Mode
}

// ModeSet reports whether app.csp.mode is written in the config.
func (c *CSPConfig) ModeSet() bool {
	return c != nil && c.Mode != ""
}

// AllowSources is app.csp.allow, or nil when app.csp is unset.
func (c *CSPConfig) AllowSources() map[string][]string {
	if c == nil {
		return nil
	}

	return c.Allow
}

// ValidateCSPConfig rejects an app.csp.mode other than report-only or
// enforce, an app.csp.allow directive the generated policy does not write,
// and a source that is empty or holds a character that would end the
// source, the directive or the header (whitespace, ';', ',', a quote).
func ValidateCSPConfig(csp *CSPConfig) error {
	if csp == nil {
		return nil
	}

	if csp.Mode != "" && !slices.Contains(cspModes(), csp.Mode) {
		return newConfigError(ErrInvalidCSP,
			"%s app.csp.mode %q is not valid: use report-only (the default: browsers report "+
				"violations and block nothing) or enforce (browsers block them)",
			EmojiWarning, csp.Mode)
	}

	for _, directive := range slices.Sorted(maps.Keys(csp.Allow)) {
		if !slices.Contains(CSPAllowDirectives(), directive) {
			return newConfigError(ErrInvalidCSP,
				"%s app.csp.allow.%s is not a directive NextDeploy writes: use one of %s",
				EmojiWarning, directive, strings.Join(CSPAllowDirectives(), ", "))
		}

		for _, source := range csp.Allow[directive] {
			if source == "" || strings.ContainsAny(source, " \t\r\n;,\"") {
				return newConfigError(ErrInvalidCSP,
					"%s app.csp.allow.%s source %q is not valid: give one source per list item, "+
						"with no spaces, ';', ',' or '\"'",
					EmojiWarning, directive, source)
			}
		}
	}

	return nil
}
