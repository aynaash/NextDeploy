package nextcore

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

func fpConfig() *config.NextDeployConfig {
	cfg := new(config.NextDeployConfig)
	cfg.TargetType = "vps"
	cfg.App.Name = "exampleapp"
	cfg.App.Port = 3000
	cfg.App.Environment = "production"
	cfg.App.Domain.Name = "example.com"

	return cfg
}

// enabledGoSidecar returns a sidecar config with only Enabled set.
func enabledGoSidecar() *config.GoSidecarConfig {
	sidecar := new(config.GoSidecarConfig)
	sidecar.Enabled = true

	return sidecar
}

// fpBuildLock returns a BuildLock with only the commit and config hash set.
func fpBuildLock(gitCommit, configHash string) BuildLock {
	var lock BuildLock

	lock.GitCommit = gitCommit
	lock.ConfigHash = configHash

	return lock
}

func TestConfigFingerprintIsStable(t *testing.T) {
	first := ConfigFingerprint(fpConfig())
	second := ConfigFingerprint(fpConfig())

	if first == "" {
		t.Fatal("fingerprint is empty for a valid config")
	}

	if first != second {
		t.Errorf("fingerprint not stable: %q vs %q", first, second)
	}
}

func TestConfigFingerprintChangesWithBuildAffectingFields(t *testing.T) {
	base := ConfigFingerprint(fpConfig())

	mutations := map[string]func(*config.NextDeployConfig){
		"app.name":        func(c *config.NextDeployConfig) { c.App.Name = "othername" },
		"app.domain":      func(c *config.NextDeployConfig) { c.App.Domain.Name = "other.com" },
		"app.environment": func(c *config.NextDeployConfig) { c.App.Environment = "staging" },
		"app.port":        func(c *config.NextDeployConfig) { c.App.Port = 4000 },
		"target_type":     func(c *config.NextDeployConfig) { c.TargetType = "serverless" },
		"cdn_enabled":     func(c *config.NextDeployConfig) { c.App.CDNEnabled = true },
	}
	for field, mutate := range mutations {
		cfg := fpConfig()
		mutate(cfg)

		if got := ConfigFingerprint(cfg); got == base {
			t.Errorf("changing %s did not change the fingerprint", field)
		}
	}
}

func TestConfigFingerprintIncludesEffectiveGoSidecarSettings(t *testing.T) {
	boolPtr := func(v bool) *bool { return &v }
	base := fpConfig()
	base.App.GoSidecar = enabledGoSidecar()
	baseHash := ConfigFingerprint(base)

	tests := map[string]func(*config.GoSidecarConfig){
		"ISR disabled":     func(g *config.GoSidecarConfig) { g.ISRCache = boolPtr(false) },
		"image disabled":   func(g *config.GoSidecarConfig) { g.ImageOptimization = boolPtr(false) },
		"worker count":     func(g *config.GoSidecarConfig) { g.MaxImageWorkers = 8 },
		"sidecar disabled": func(g *config.GoSidecarConfig) { g.Enabled = false },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			cfg := fpConfig()
			cfg.App.GoSidecar = enabledGoSidecar()
			mutate(cfg.App.GoSidecar)

			if got := ConfigFingerprint(cfg); got == baseHash {
				t.Fatal("effective sidecar setting did not change fingerprint")
			}
		})
	}
}

func TestConfigFingerprintNormalizesGoSidecarDefaults(t *testing.T) {
	boolPtr := func(v bool) *bool { return &v }
	omitted := fpConfig()
	omitted.App.GoSidecar = enabledGoSidecar()
	explicit := fpConfig()

	explicit.App.GoSidecar = enabledGoSidecar()
	explicit.App.GoSidecar.ISRCache = boolPtr(true)
	explicit.App.GoSidecar.ImageOptimization = boolPtr(true)
	explicit.App.GoSidecar.MaxImageWorkers = 4

	if ConfigFingerprint(omitted) != ConfigFingerprint(explicit) {
		t.Fatal("implicit and explicit Go sidecar defaults should fingerprint identically")
	}
}

func TestConfigFingerprintIgnoresUnrelatedFields(t *testing.T) {
	// Reformatting the YAML or editing an unrelated setting must not force a
	// rebuild — the key covers the inputs that reach the artifact, no more.
	cfg := fpConfig()
	cfg.Version = "99"

	cfg.App.DeletionProtection = true
	if ConfigFingerprint(cfg) != ConfigFingerprint(fpConfig()) {
		t.Error("an unrelated field changed the fingerprint")
	}
}

func TestConfigFingerprintFieldsCannotRunTogether(t *testing.T) {
	// NUL separators mean adjacent fields can't be shuffled into the same hash.
	left := fpConfig()
	left.App.Name = "ab"
	left.App.Environment = "c"
	right := fpConfig()
	right.App.Name = "a"

	right.App.Environment = "bc"
	if ConfigFingerprint(left) == ConfigFingerprint(right) {
		t.Error("adjacent fields collided — separators are not doing their job")
	}
}

func TestConfigFingerprintNilConfig(t *testing.T) {
	if got := ConfigFingerprint(nil); got != "" {
		t.Errorf("ConfigFingerprint(nil) = %q, want \"\"", got)
	}
}

// writeLock places a build.lock in a temp cwd so ValidateBuildState can read it.
func writeLock(t *testing.T, lock *BuildLock) {
	t.Helper()

	dir := t.TempDir()

	err := os.MkdirAll(filepath.Join(dir, ".nextdeploy"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	data, err := json.Marshal(lock)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(filepath.Join(dir, ".nextdeploy", "build.lock"), data, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	t.Chdir(dir)
}

func TestValidateBuildStateRejectsNilConfig(t *testing.T) {
	// A caller that can't supply the config can't prove the key is unchanged,
	// so it must not be allowed to skip.
	lock := fpBuildLock("", ConfigFingerprint(fpConfig()))
	writeLock(t, &lock)

	err := ValidateBuildState(nil)
	if err == nil {
		t.Error("ValidateBuildState(nil) returned nil — a build would be skipped on an unproven key")
	}
}

func TestValidateBuildStateRejectsLegacyLockWithoutHash(t *testing.T) {
	// A lock written before config_hash existed carries no key at all. Treat
	// "unknown" as "rebuild" rather than trusting a partial match.
	lock := fpBuildLock("deadbeef", "")
	writeLock(t, &lock)

	err := ValidateBuildState(fpConfig())
	if err == nil {
		t.Fatal("a lock with no config_hash should force a rebuild")
	}

	if !strings.Contains(err.Error(), "config") && !strings.Contains(err.Error(), "commit") {
		t.Errorf("error should explain what changed, got %v", err)
	}
}

func TestValidateBuildStateReportsConfigChange(t *testing.T) {
	// Same (fake) commit, different config → the git-only key would have said
	// "skip". This is the exact shape of the original incident.
	lock := fpBuildLock("deadbeef", ConfigFingerprint(fpConfig()))
	writeLock(t, &lock)

	changed := fpConfig()
	changed.App.Name = "renamed"

	err := ValidateBuildState(changed)
	if err == nil {
		t.Fatal("a config change with an unchanged commit should force a rebuild")
	}
}
