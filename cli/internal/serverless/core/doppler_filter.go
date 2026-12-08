package core

import (
	"slices"
	"strings"

	"github.com/aynaash/nextdeploy/v2/shared"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// Drop reasons logged for each Doppler key that is not pushed.
const (
	reasonDeployCredential = "default deploy-credential exclude " +
		"(name it exactly in secrets.doppler.include to push it)"
	reasonBuildTimePublic = "default exclude: NEXT_PUBLIC_* is inlined at build time, " +
		"the build still sees it (name it exactly in secrets.doppler.include to push it)"
	reasonUserExclude = "matches secrets.doppler.exclude"
	reasonNotIncluded = "not in secrets.doppler.include"
)

// DopplerExclude is one built-in exclude rule: a key glob and the reason
// logged when a Doppler key matches it.
type DopplerExclude struct {
	Pattern string
	Reason  string
}

// DefaultDopplerExcludes are the Doppler keys never pushed to the deployed
// runtime unless the user names one exactly in secrets.doppler.include.
// They are deploy credentials: NextDeploy (or the toolchain around it) needs
// them on the machine running `nextdeploy ship`, the app never does, and a
// leaked runtime secret is one RCE away from a leaked account. Patterns are
// case-sensitive and `*` is the only wildcard. Each call returns a fresh
// copy, so no caller can edit the table for everyone else.
func DefaultDopplerExcludes() []DopplerExclude {
	return []DopplerExclude{
		// Cloudflare: API credentials NextDeploy reads in loadCloudflareCreds,
		// plus the legacy global-key pair and the wrangler alias.
		{Pattern: "CLOUDFLARE_API_TOKEN", Reason: reasonDeployCredential},
		{Pattern: "CLOUDFLARE_API_KEY", Reason: reasonDeployCredential},
		{Pattern: "CLOUDFLARE_EMAIL", Reason: reasonDeployCredential},
		{Pattern: "CLOUDFLARE_ACCOUNT_ID", Reason: reasonDeployCredential},
		{Pattern: "CF_API_TOKEN", Reason: reasonDeployCredential},

		// R2: the S3-style keys NextDeploy uses to upload assets and sync state.
		{Pattern: "R2_ACCESS_KEY_ID", Reason: reasonDeployCredential},
		{Pattern: "R2_SECRET_ACCESS_KEY", Reason: reasonDeployCredential},
		{Pattern: "R2_PARENT_ACCESS_KEY_ID", Reason: reasonDeployCredential},

		// AWS: the SDK default credential chain. Lambda injects its own role
		// credentials at runtime; shipping these would override them.
		{Pattern: "AWS_ACCESS_KEY_ID", Reason: reasonDeployCredential},
		{Pattern: "AWS_SECRET_ACCESS_KEY", Reason: reasonDeployCredential},
		{Pattern: "AWS_SESSION_TOKEN", Reason: reasonDeployCredential},
		{Pattern: "AWS_PROFILE", Reason: reasonDeployCredential},

		// Git hosting, package registries and other deploy platforms used by CI.
		{Pattern: "GITHUB_TOKEN", Reason: reasonDeployCredential},
		{Pattern: "GH_TOKEN", Reason: reasonDeployCredential},
		{Pattern: "NPM_TOKEN", Reason: reasonDeployCredential},
		{Pattern: "NODE_AUTH_TOKEN", Reason: reasonDeployCredential},
		{Pattern: "VERCEL_TOKEN", Reason: reasonDeployCredential},

		// VPS / SSH: the server address and key NextDeploy connects with
		// (shared/config/server_resolve.go) and SSH private-key material.
		{Pattern: "VPS_HOST", Reason: reasonDeployCredential},
		{Pattern: "VPS_HOST_*", Reason: reasonDeployCredential},
		{Pattern: "VPS_USER", Reason: reasonDeployCredential},
		{Pattern: "VPS_USERNAME", Reason: reasonDeployCredential},
		{Pattern: "VPS_KEY_PATH", Reason: reasonDeployCredential},
		{Pattern: "VPS_SSH_KEY_PATH", Reason: reasonDeployCredential},
		{Pattern: "SSH_PRIVATE_KEY", Reason: reasonDeployCredential},
		{Pattern: "SSH_KEY", Reason: reasonDeployCredential},
		{Pattern: "SSH_KEY_PASSPHRASE", Reason: reasonDeployCredential},

		// NextDeploy's own settings (NEXTDEPLOY_CF_STATE_KEY, telemetry, …).
		{Pattern: "NEXTDEPLOY_*", Reason: reasonDeployCredential},

		// Doppler bookkeeping. Always dropped, silently, even when included:
		// the VPS daemon passes DOPPLER_TOKEN to the app through its own path.
		{Pattern: dopplerVarPrefix + "*", Reason: reasonDeployCredential},

		// Inlined into the bundle by `next build`, which still sees them in the
		// process environment; pushing them again as runtime secrets adds nothing.
		{Pattern: "NEXT_PUBLIC_*", Reason: reasonBuildTimePublic},
	}
}

// droppedKey is a Doppler key that was not pushed, and why.
type droppedKey struct {
	name   string
	reason string
}

// defaultExcludeReason returns the reason the built-in table drops name, and
// whether it does.
func defaultExcludeReason(name string) (string, bool) {
	for _, rule := range DefaultDopplerExcludes() {
		if matchKeyGlob(rule.Pattern, name) {
			return rule.Reason, true
		}
	}

	return "", false
}

// filterDopplerKeys decides which Doppler key names are pushed to the runtime.
// With include set, only matching keys are candidates. Then the user's
// exclude list and the built-in table drop keys; a key named exactly in
// include (no wildcard) escapes the built-in table, not the user's exclude.
// DOPPLER_* is always dropped and not reported. Both results are sorted.
func filterDopplerKeys(keys, include, exclude []string) (kept []string, dropped []droppedKey) {
	sorted := slices.Sorted(slices.Values(keys))

	for _, name := range sorted {
		if strings.HasPrefix(name, dopplerVarPrefix) {
			continue
		}

		reason, drop := dopplerDropReason(name, include, exclude)
		if drop {
			dropped = append(dropped, droppedKey{name: name, reason: reason})

			continue
		}

		kept = append(kept, name)
	}

	return kept, dropped
}

// dopplerDropReason says whether name is dropped, and why.
func dopplerDropReason(name string, include, exclude []string) (string, bool) {
	if len(include) > 0 && !matchesAny(include, name) {
		return reasonNotIncluded, true
	}

	if matchesAny(exclude, name) {
		return reasonUserExclude, true
	}

	if slices.Contains(include, name) {
		return "", false
	}

	return defaultExcludeReason(name)
}

// matchesAny reports whether name matches one of patterns.
func matchesAny(patterns []string, name string) bool {
	return slices.ContainsFunc(patterns, func(pattern string) bool { return matchKeyGlob(pattern, name) })
}

// matchKeyGlob matches name against pattern, case-sensitively. `*` matches any
// run of characters (including none); every other character is literal.
func matchKeyGlob(pattern, name string) bool {
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == name
	}

	first, last := parts[0], parts[len(parts)-1]
	if !strings.HasPrefix(name, first) {
		return false
	}

	rest := name[len(first):]

	for _, part := range parts[1 : len(parts)-1] {
		idx := strings.Index(rest, part)
		if idx < 0 {
			return false
		}

		rest = rest[idx+len(part):]
	}

	return strings.HasSuffix(rest, last)
}

// dopplerFilters returns secrets.doppler.include and exclude, if configured.
func dopplerFilters(cfg *config.NextDeployConfig) (include, exclude []string) {
	if cfg == nil || cfg.Secrets.Doppler == nil {
		return nil, nil
	}

	return cfg.Secrets.Doppler.Include, cfg.Secrets.Doppler.Exclude
}

// logDopplerFilter prints the pushed key names on one sorted line and a WARN
// for each dropped key. It never sees, so never prints, a value.
func logDopplerFilter(log *shared.Logger, kept []string, dropped []droppedKey) {
	log.Info("Doppler keys pushed to the runtime (%d): %s", len(kept), strings.Join(kept, ", "))

	for _, drop := range dropped {
		log.Warn("Doppler key %s not pushed: %s", drop.name, drop.reason)
	}
}
