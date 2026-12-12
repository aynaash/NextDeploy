package scaffold

import (
	"path/filepath"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// TestScaffold_ConfigLoadsStrictly guards against templates drifting from the
// config schema: every nextdeploy.yml that `nextdeploy init` can write must
// pass the same strict loader (unknown keys rejected) the next command uses.
func TestScaffold_ConfigLoadsStrictly(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		platform Platform
		db       DBVariant
		sidecar  bool
	}{
		{"cloudflare-d1", PlatformCloudflare, DBD1, false},
		{"cloudflare-byo", PlatformCloudflare, DBBYO, false},
		{"cloudflare-none", PlatformCloudflare, DBNone, false},
		{"vps-sidecar-on", PlatformVPS, "", true},
		{"vps-sidecar-off", PlatformVPS, "", false},
		{"aws", PlatformAWS, "", false},
	}

	for _, scenario := range cases {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			opts := testOptions("demo-app", dir)
			opts.Platform = scenario.platform
			opts.DBVariant = scenario.db
			opts.EnableGoSidecar = scenario.sidecar

			mustScaffold(t, &opts)

			_, err := config.LoadFromPath(filepath.Join(dir, "nextdeploy.yml"))
			if err != nil {
				t.Fatalf("scaffolded nextdeploy.yml does not load: %v", err)
			}
		})
	}
}
