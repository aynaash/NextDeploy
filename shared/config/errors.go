package config

import (
	"errors"
	"fmt"
)

// Sentinel errors for the classes of problem this package reports. Callers
// match them with errors.Is; the human-readable text comes from the wrapping
// configError, so the message a user sees is unchanged.
var (
	// ErrInvalidAppName marks an app.name that fails ValidateAppName.
	ErrInvalidAppName = errors.New("invalid app.name")
	// ErrInvalidCloudflareConfig marks a serverless.cloudflare block that
	// fails ValidateCloudflareConfig.
	ErrInvalidCloudflareConfig = errors.New("invalid serverless.cloudflare config")
	// ErrInvalidAlarmTopicARN marks a serverless.alarm_sns_topic_arn that is
	// not an SNS topic ARN.
	ErrInvalidAlarmTopicARN = errors.New("invalid serverless.alarm_sns_topic_arn")
	// ErrInvalidServerConfig marks a servers[] entry that fails
	// ValidateServerConfig.
	ErrInvalidServerConfig = errors.New("invalid server config")
	// ErrNoServers is returned by ValidateServers for an empty server list.
	ErrNoServers = errors.New("no servers configured in nextdeploy.yml")
	// ErrInvalidResourceLimits marks app.resources values that would not be
	// safe to write into a systemd unit.
	ErrInvalidResourceLimits = errors.New("invalid resource limits")
	// ErrUnknownField marks a key that is not part of the nextdeploy.yml schema.
	ErrUnknownField = errors.New("unknown field")
	// ErrInvalidTarget marks a target_type, target or serverless.provider
	// that ValidateTarget does not know.
	ErrInvalidTarget = errors.New("invalid target")
	// ErrInvalidWAFMode marks an app.waf.mode that is not detect, block or off.
	ErrInvalidWAFMode = errors.New("invalid app.waf.mode")
	// ErrInvalidCSP marks an app.csp block with an unknown mode or directive,
	// or a source that would break the header.
	ErrInvalidCSP = errors.New("invalid app.csp")
	// ErrInvalidSecrets marks a secrets block that fails ValidateSecrets, or
	// a Doppler token that is not a service token.
	ErrInvalidSecrets = errors.New("invalid secrets config")
)

// configError carries a fully formatted, user-facing message while still
// matching a sentinel through errors.Is. It lets validation keep its exact
// wording (tests and docs quote it) without building ad-hoc dynamic errors.
type configError struct {
	kind error
	msg  string
}

func (e *configError) Error() string { return e.msg }

func (e *configError) Unwrap() error { return e.kind }

// newConfigError formats msg like fmt.Sprintf and tags it with kind.
func newConfigError(kind error, format string, args ...any) error {
	return &configError{kind: kind, msg: fmt.Sprintf(format, args...)}
}
