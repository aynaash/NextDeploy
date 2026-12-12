package config

import (
	"slices"
	"strings"
)

// Deploy targets (target_type, or its alias target).
const (
	// TargetVPS deploys to the servers in servers[]. It is the default.
	TargetVPS = "vps"
	// TargetServerless deploys to serverless.provider: AWS Lambda or
	// Cloudflare Workers.
	TargetServerless = "serverless"
)

// Serverless providers (serverless.provider).
const (
	ProviderAWS        = "aws"
	ProviderCloudflare = "cloudflare"
)

// TargetTypes lists the accepted target_type (and target) values.
func TargetTypes() []string {
	return []string{TargetVPS, TargetServerless}
}

// ServerlessProviders lists the accepted serverless.provider values.
func ServerlessProviders() []string {
	return []string{ProviderAWS, ProviderCloudflare}
}

// ValidateTarget rejects a target_type, target or serverless.provider that
// names no known target, and lower-cases the ones it accepts. Matching
// ignores case and surrounding spaces, as the commands always have; empty
// values keep their meaning (ResolveTargetType picks the target, and an empty
// provider is left for the command to default or refuse). Before this check
// a typo such as `target_type: vsp` loaded, and each command then fell
// through its own switch differently.
func ValidateTarget(cfg *NextDeployConfig) error {
	err := normalizeChoice("target_type", &cfg.TargetType, TargetTypes())
	if err != nil {
		return err
	}

	err = normalizeChoice("target", &cfg.Target, TargetTypes())
	if err != nil {
		return err
	}

	if cfg.Serverless == nil {
		return nil
	}

	return normalizeChoice("serverless.provider", &cfg.Serverless.Provider, ServerlessProviders())
}

// normalizeChoice lower-cases *value when it is one of allowed (ignoring case
// and spaces), leaves an empty value empty, and refuses anything else.
func normalizeChoice(key string, value *string, allowed []string) error {
	norm := strings.ToLower(strings.TrimSpace(*value))
	if norm == "" {
		*value = ""

		return nil
	}

	if !slices.Contains(allowed, norm) {
		return newConfigError(ErrInvalidTarget, "%s %s %q is not valid: use %s",
			EmojiWarning, key, *value, strings.Join(allowed, " or "))
	}

	*value = norm

	return nil
}
