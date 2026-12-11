package config

import (
	"errors"
	"net/url"
	"strings"
)

// DeploymentConfig is the `deployment:` block. It says how a fleet deploy
// (`nextdeploy ship --all`) rolls one release across the servers in
// servers[], how those servers share Next's cache, and what the health gate
// probes. health_path and shared_cache: redis also apply to a single-server
// deploy; the rest only to `ship --all`.
//
//	deployment:
//	  batch_size: 1              # servers switched to the new release at a time
//	  on_failure: rollback_fleet # or: halt
//	  shared_cache: redis        # or: none
//	  health_path: /api/health   # default: /
type DeploymentConfig struct {
	// BatchSize is how many servers are switched at once. 0 means 1.
	BatchSize int `yaml:"batch_size,omitempty"`
	// OnFailure is what happens when a server fails its health gate:
	// OnFailureRollbackFleet (the default) or OnFailureHalt.
	OnFailure string `yaml:"on_failure,omitempty"`
	// SharedCache says how the servers share Next's cache (ISR pages, the
	// data cache, revalidateTag). SharedCacheRedis wires NextDeploy's Redis
	// cache handler into the standalone build; SharedCacheNone keeps one
	// cache per server on purpose. Empty: nothing is wired, and ship --all
	// refuses an app that would need a shared cache.
	SharedCache string `yaml:"shared_cache,omitempty"`
	// HealthPath is the path the daemon's health gate requests on the new
	// release before it switches traffic. Empty means "/".
	HealthPath string `yaml:"health_path,omitempty"`
}

const (
	// OnFailureRollbackFleet switches every server that already took the new
	// release back to the release it ran before. It is the default.
	OnFailureRollbackFleet = "rollback_fleet"
	// OnFailureHalt stops where it is and leaves switched servers on the new
	// release, for operators who would rather look than revert.
	OnFailureHalt = "halt"

	// SharedCacheRedis shares Next's cache through one Redis
	// (NEXTDEPLOY_REDIS_URL on every server).
	SharedCacheRedis = "redis"
	// SharedCacheNone keeps a separate cache on each server, on purpose.
	SharedCacheNone = "none"

	// maxHealthPathLen bounds health_path; the daemon puts it in a URL.
	maxHealthPathLen = 512
)

// ErrInvalidDeployment marks a deployment: block that fails ValidateDeployment.
var ErrInvalidDeployment = errors.New("invalid deployment config")

// ValidateDeployment checks the deployment: block. A nil block is valid and
// means the defaults.
func ValidateDeployment(deployment *DeploymentConfig) error {
	if deployment == nil {
		return nil
	}

	if deployment.BatchSize < 0 {
		return newConfigError(ErrInvalidDeployment,
			"deployment.batch_size must be 1 or more (got %d)", deployment.BatchSize)
	}

	switch deployment.OnFailure {
	case "", OnFailureRollbackFleet, OnFailureHalt:
	default:
		return newConfigError(ErrInvalidDeployment, "deployment.on_failure must be %q or %q (got %q)",
			OnFailureRollbackFleet, OnFailureHalt, deployment.OnFailure)
	}

	switch deployment.SharedCache {
	case "", SharedCacheRedis, SharedCacheNone:
	default:
		return newConfigError(ErrInvalidDeployment, "deployment.shared_cache must be %q or %q (got %q)",
			SharedCacheRedis, SharedCacheNone, deployment.SharedCache)
	}

	return validateHealthPath(deployment.HealthPath)
}

// validateHealthPath accepts an absolute path with an optional query: "/",
// "/api/health", "/healthz?full=1". Anything that would change the host the
// daemon probes ("//evil", "http://x"), or that is not printable ASCII
// without spaces, is refused.
func validateHealthPath(healthPath string) error {
	if healthPath == "" {
		return nil
	}

	why := healthPathProblem(healthPath)
	if why == "" {
		return nil
	}

	return newConfigError(ErrInvalidDeployment,
		"deployment.health_path %s (got %q); use a path like /api/health", why, healthPath)
}

// healthPathProblem says what is wrong with a non-empty health_path, or "".
func healthPathProblem(healthPath string) string {
	switch {
	case len(healthPath) > maxHealthPathLen:
		return "is too long"
	case !strings.HasPrefix(healthPath, "/"), strings.HasPrefix(healthPath, "//"):
		return "must start with a single /"
	case strings.ContainsFunc(healthPath, func(r rune) bool { return r <= ' ' || r >= 0x7f }):
		return "must not contain spaces or control characters"
	case strings.Contains(healthPath, "#"):
		return "must not contain a #fragment"
	}

	parsed, err := url.Parse(healthPath)
	if err != nil || parsed.Scheme != "" || parsed.Host != "" {
		return "must be a path on the app, not a URL"
	}

	return ""
}

// Batch returns the batch size, 1 when unset. It is safe on a nil block.
func (d *DeploymentConfig) Batch() int {
	if d == nil || d.BatchSize <= 0 {
		return 1
	}

	return d.BatchSize
}

// Failure returns on_failure, OnFailureRollbackFleet when unset. It is safe
// on a nil block.
func (d *DeploymentConfig) Failure() string {
	if d == nil || d.OnFailure == "" {
		return OnFailureRollbackFleet
	}

	return d.OnFailure
}

// Cache returns shared_cache, "" when unset. It is safe on a nil block.
func (d *DeploymentConfig) Cache() string {
	if d == nil {
		return ""
	}

	return d.SharedCache
}

// Health returns health_path, "" when unset (the daemon then probes "/").
// It is safe on a nil block.
func (d *DeploymentConfig) Health() string {
	if d == nil {
		return ""
	}

	return d.HealthPath
}
