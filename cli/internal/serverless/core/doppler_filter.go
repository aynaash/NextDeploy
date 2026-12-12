package core

import (
	"slices"
	"strings"

	"github.com/aynaash/nextdeploy/v3/shared"
	"github.com/aynaash/nextdeploy/v3/shared/config"
)

// Drop reasons logged for each Doppler key that is not pushed.
const (
	reasonDeployCredential = "default deploy-credential exclude " +
		"(name it exactly in secrets.doppler.include to push it)"
	reasonBuildTimePublic = "default exclude: NEXT_PUBLIC_* is inlined at build time, " +
		"the build still sees it (name it exactly in secrets.doppler.include to push it)"
	reasonUserExclude = "matches secrets.doppler.exclude"
	reasonNotInOnly   = "not in secrets.doppler.only"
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
		{Pattern: "VPS_USER_*", Reason: reasonDeployCredential},
		{Pattern: "VPS_USERNAME", Reason: reasonDeployCredential},
		{Pattern: "VPS_USERNAME_*", Reason: reasonDeployCredential},
		{Pattern: "VPS_KEY_PATH", Reason: reasonDeployCredential},
		{Pattern: "VPS_KEY_PATH_*", Reason: reasonDeployCredential},
		{Pattern: "VPS_SSH_KEY_PATH", Reason: reasonDeployCredential},
		{Pattern: "VPS_SSH_KEY_PATH_*", Reason: reasonDeployCredential},
		{Pattern: "SSH_PRIVATE_KEY", Reason: reasonDeployCredential},
		{Pattern: "SSH_PRIVATE_KEY_*", Reason: reasonDeployCredential},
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

// DefaultExcluded reports whether the built-in table keeps name out of the
// runtime unless secrets.doppler.include names it.
func DefaultExcluded(name string) bool {
	_, dropped := defaultExcludeReason(name)

	return dropped && !strings.HasPrefix(name, dopplerVarPrefix)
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

// dopplerFilter is secrets.doppler's include, exclude and only lists.
type dopplerFilter struct {
	include []string
	exclude []string
	only    []string
}

// filterDopplerKeys decides which Doppler key names are pushed to the runtime:
// the default set (every key the built-in table doesn't drop), plus keys
// named exactly in include, minus keys matching exclude. With only set, keys
// matching none of its globs are dropped first. DOPPLER_* is always dropped
// and not reported. Both results are sorted.
func filterDopplerKeys(keys []string, filter dopplerFilter) (kept []string, dropped []droppedKey) {
	sorted := slices.Sorted(slices.Values(keys))

	for _, name := range sorted {
		if strings.HasPrefix(name, dopplerVarPrefix) {
			continue
		}

		reason, drop := dopplerDropReason(name, filter)
		if drop {
			dropped = append(dropped, droppedKey{name: name, reason: reason})

			continue
		}

		kept = append(kept, name)
	}

	return kept, dropped
}

// dopplerDropReason says whether name is dropped, and why.
func dopplerDropReason(name string, filter dopplerFilter) (string, bool) {
	if len(filter.only) > 0 && !matchesAny(filter.only, name) {
		return reasonNotInOnly, true
	}

	if matchesAny(filter.exclude, name) {
		return reasonUserExclude, true
	}

	if slices.Contains(filter.include, name) {
		return "", false
	}

	return defaultExcludeReason(name)
}

// ineffectiveIncludes returns the include entries that change nothing: globs
// and names the built-in table doesn't drop (they are pushed anyway), plus
// DOPPLER_* names (never pushed). include used to be an allowlist, so such
// entries usually mean the config still expects it to narrow the set.
func ineffectiveIncludes(include []string) []string {
	var none []string

	for _, entry := range include {
		_, defaultDropped := defaultExcludeReason(entry)
		if strings.Contains(entry, "*") || !defaultDropped || strings.HasPrefix(entry, dopplerVarPrefix) {
			none = append(none, entry)
		}
	}

	return none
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

// dopplerFilters returns secrets.doppler's include, exclude and only lists.
func dopplerFilters(cfg *config.NextDeployConfig) dopplerFilter {
	if cfg == nil || cfg.Secrets.Doppler == nil {
		return dopplerFilter{include: nil, exclude: nil, only: nil}
	}

	doppler := cfg.Secrets.Doppler

	return dopplerFilter{include: doppler.Include, exclude: doppler.Exclude, only: doppler.Only}
}

// logDopplerFilter prints the pushed key names on one sorted line, one line
// per reason for the keys it held back, and one WARN for include entries
// that change nothing. Holding back deploy credentials is the default doing
// its job, so those lines are INFO; keys the user's own lists dropped are a
// WARN. It never sees, so never prints, a value.
func logDopplerFilter(log *shared.Logger, kept []string, dropped []droppedKey, filter dopplerFilter) {
	log.Info("Doppler keys pushed to the runtime (%d): %s", len(kept), strings.Join(kept, ", "))

	for _, group := range groupDropped(dropped) {
		if group.reason == reasonDeployCredential || group.reason == reasonBuildTimePublic {
			log.Info("Doppler keys not pushed (%d), %s: %s", len(group.names), group.reason,
				strings.Join(group.names, ", "))

			continue
		}

		log.Warn("Doppler keys not pushed (%d), %s: %s", len(group.names), group.reason,
			strings.Join(group.names, ", "))
	}

	none := ineffectiveIncludes(filter.include)
	if len(none) > 0 {
		log.Warn("secrets.doppler.include entries that change nothing: %s. include only adds deploy "+
			"credentials back, by exact name; every other Doppler key is pushed already. To push only "+
			"the keys you list, rename include to secrets.doppler.only", strings.Join(none, ", "))
	}
}

// droppedGroup is the dropped keys that share one reason.
type droppedGroup struct {
	reason string
	names  []string
}

// groupDropped groups dropped keys by reason, in the order each reason first
// appears. dropped is sorted by name, so each group's names are too.
func groupDropped(dropped []droppedKey) []droppedGroup {
	var groups []droppedGroup

	index := map[string]int{}

	for _, drop := range dropped {
		position, seen := index[drop.reason]
		if !seen {
			position = len(groups)
			index[drop.reason] = position
			groups = append(groups, droppedGroup{reason: drop.reason, names: nil})
		}

		groups[position].names = append(groups[position].names, drop.name)
	}

	return groups
}
