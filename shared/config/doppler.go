package config

import (
	"strings"
)

const (
	// DopplerRuntimeTokenSecret is the app secret a VPS ship stores the
	// Doppler service token under when secrets.doppler.runtime is on. The
	// daemon keeps it out of the app's environment under this name, hands it
	// to the app as DOPPLER_TOKEN, and starts the app under `doppler run`.
	DopplerRuntimeTokenSecret = "NEXTDEPLOY_DOPPLER_TOKEN" //nolint:gosec // G101: the secret's name, not a credential.

	// dopplerServiceTokenPrefix starts every Doppler service token. A service
	// token reads one project config and nothing else.
	dopplerServiceTokenPrefix = "dp.st."

	// dopplerServiceTokenHelp says how to make a service token.
	dopplerServiceTokenHelp = "create a service token for this project config (Doppler dashboard: Project → " +
		"Config → Access → Generate, or `doppler configs tokens create <name> --project <p> --config <c> " +
		"--plain`) and set it as DOPPLER_TOKEN"
)

// ValidateDopplerServiceToken refuses any Doppler token that is not a service
// token. A personal or CLI token (dp.pt., dp.ct., ...) acts as the user: put
// on a server, it would let anyone who gets code execution in the app read
// every project the user can see. The error never repeats the token.
func ValidateDopplerServiceToken(token string) error {
	if strings.HasPrefix(token, dopplerServiceTokenPrefix) {
		return nil
	}

	kind := "not a Doppler token"

	if prefix, _, found := strings.Cut(token, "."); found && prefix == "dp" {
		kind = "a " + dopplerTokenKind(token) + " token (personal, CLI or service account)"
	}

	return newConfigError(ErrInvalidSecrets, "%s secrets.doppler.runtime needs a Doppler service token "+
		"(%s...), but the token (DOPPLER_TOKEN, or secrets.doppler.token) is %s. Put on the server, it "+
		"would give the server access to every project your Doppler account can see; a service token reads "+
		"only this project config. To fix it, %s",
		EmojiWarning, dopplerServiceTokenPrefix, kind, dopplerServiceTokenHelp)
}

// dopplerTokenKind is a token's "dp.xx." prefix, which says its kind and
// holds no secret.
func dopplerTokenKind(token string) string {
	_, rest, _ := strings.Cut(token, ".")

	kind, _, found := strings.Cut(rest, ".")
	if !found {
		return "dp.?"
	}

	return "dp." + kind + "."
}

// ValidateSecrets checks the secrets block: secrets.doppler.runtime is for
// VPS targets only (serverless targets receive the values themselves), and a
// token written in nextdeploy.yml must be a service token when runtime is on.
func ValidateSecrets(cfg *NextDeployConfig) error {
	doppler := cfg.Secrets.Doppler
	if doppler == nil || !doppler.Runtime {
		return nil
	}

	if cfg.ResolveTargetType("") == TargetServerless {
		return newConfigError(ErrInvalidSecrets, "%s secrets.doppler.runtime is for VPS targets: on %s the "+
			"secret values are pushed to the provider at ship time. Remove it", EmojiWarning, TargetServerless)
	}

	if doppler.Token == "" {
		return nil
	}

	return ValidateDopplerServiceToken(doppler.Token)
}
