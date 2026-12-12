// Package config manages the deployment config for nextjs web apps.
package config

import (
	"fmt"
	"regexp"
	"strings"
)

// App-name rules. This is the SINGLE source of truth for what a valid app
// identifier looks like — the CLI (config load, pre-upload check) and the daemon
// (validateAppName, sanitizeAppName) all route through it. Before this existed
// there were two regexes and several raw usages, so `app.name` could be accepted
// by the CLI, baked into an artifact, and then rejected 500 lines deep in the
// daemon with a message that named neither the value nor the fix.
const (
	AppNameMinLen = 3
	AppNameMaxLen = 63
)

// AppNamePattern is the DNS-label rule an app name must match: lowercase
// letters, digits and hyphens, starting and ending with a letter or digit.
const AppNamePattern = `^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`

// appNameRe is deliberately lowercase-only: the name becomes a DNS label, a
// systemd unit name, and a directory on a case-insensitive-capable filesystem.
// A leading or trailing hyphen is not a valid DNS label, so it is refused here
// rather than by Cloudflare or a resolver after the build.
var appNameRe = regexp.MustCompile(AppNamePattern)

// appNameCharsRe matches names that only use allowed characters, so the error
// can tell a bad character apart from a misplaced hyphen.
var appNameCharsRe = regexp.MustCompile(`^[a-z0-9-]+$`)

// releaseIDSuffixRe matches a name that ends like a release id. Release
// units are named nextdeploy-{app}-{releaseID}.service, so an app called
// "shop-1764700000-abc1234" would have unit names that also read as a
// release of "shop", and commands for shop would act on it.
var releaseIDSuffixRe = regexp.MustCompile(`-\d{9,12}(-[a-z0-9]+)?$`)

// ValidateAppName reports whether name is usable as an app identifier. The error
// is UI: it names the offending value, states the rule, explains the slug-vs-
// domain distinction, and gives the concrete fix.
func ValidateAppName(name string) error {
	if name == "" {
		return appNameError("", "app.name is required")
	}

	if !appNameCharsRe.MatchString(name) {
		return appNameError(name, "contains characters outside [a-z0-9-]")
	}

	if !appNameRe.MatchString(name) {
		return appNameError(name, "must start and end with a letter or digit")
	}

	if len(name) < AppNameMinLen || len(name) > AppNameMaxLen {
		return appNameError(name, fmt.Sprintf("must be %d–%d characters (got %d)", AppNameMinLen, AppNameMaxLen, len(name)))
	}

	if releaseIDSuffixRe.MatchString(name) {
		return appNameError(name, "ends like a release id (-<9–12 digits>[-<sha>]); "+
			"its systemd units would read as releases of another app")
	}

	return nil
}

// appNameError renders the four-part constraint message — what's wrong, the
// offending value, the rule, the fix — boxed so it can't scroll past unnoticed.
func appNameError(name, why string) error {
	return newConfigError(ErrInvalidAppName,
		"\n╭─ INVALID app.name ─────────────────────────────────────────────╮\n"+
			"│ value : %q\n"+
			"│ problem: %s\n"+
			"│ rule  : lowercase letters, digits and hyphens, no leading or trailing hyphen (%s), %d–%d chars\n"+
			"│ note  : this is a SLUG, not a domain — the domain belongs in app.domain.name\n"+
			"│ fix   : set app.name in nextdeploy.yml to e.g. %q, then re-run\n"+
			"╰────────────────────────────────────────────────────────────────╯",
		name, why, AppNamePattern, AppNameMinLen, AppNameMaxLen, SlugifyAppName(name))
}

// SlugifyAppName derives a valid app identifier from an arbitrary string, so an
// error message can suggest a concrete replacement rather than just a regex.
// It is a suggestion helper only — nothing auto-applies it, because silently
// renaming an app would deploy under a different unit/directory than the user
// asked for.
func SlugifyAppName(s string) string {
	// Collapse any run of separators (dots, spaces, underscores) into one
	// hyphen, so "my app.co.uk" → "my-app-co-uk", not "my--app-co-uk".
	slug := collapseRuns(strings.ToLower(s), isLowerAlnum, '-')
	for releaseIDSuffixRe.MatchString(slug) {
		slug = releaseIDSuffixRe.ReplaceAllString(slug, "")
	}

	if len(slug) > AppNameMaxLen {
		slug = strings.TrimRight(slug[:AppNameMaxLen], "-")
	}

	if len(slug) < AppNameMinLen {
		return "my-app"
	}

	return slug
}

func isLowerAlnum(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
}

// collapseRuns keeps the runes of s that satisfy keep and replaces every run of
// other runes with a single sep. Leading and trailing separators are dropped,
// so the result never starts or ends with sep.
func collapseRuns(s string, keep func(rune) bool, sep rune) string {
	var out strings.Builder

	pendingSep := false

	for _, char := range s {
		if !keep(char) {
			pendingSep = out.Len() > 0

			continue
		}

		if pendingSep {
			out.WriteRune(sep)

			pendingSep = false
		}

		out.WriteRune(char)
	}

	return out.String()
}
