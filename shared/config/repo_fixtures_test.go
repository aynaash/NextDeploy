package config

import (
	"path/filepath"
	"testing"
)

// TestRepoFixtureConfigsLoad loads the nextdeploy.yml files that test
// harnesses in this repo ship, so a key the strict loader rejects is caught
// here instead of when someone first runs the harness.
func TestRepoFixtureConfigsLoad(t *testing.T) {
	t.Parallel()

	for _, rel := range []string{
		"test/stress/app/nextdeploy.yml",
	} {
		path := filepath.Join("..", "..", filepath.FromSlash(rel))

		_, err := LoadFromPath(path)
		if err != nil {
			t.Errorf("%s: %v", rel, err)
		}
	}
}
