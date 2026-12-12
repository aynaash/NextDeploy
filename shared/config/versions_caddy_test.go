package config

import (
	"strings"
	"testing"
)

func TestCaddyModulesArePinned(t *testing.T) {
	t.Parallel()

	modules := CaddyModules()
	for _, module := range []string{CorazaCaddyModule, CaddyDNSCloudflareModule} {
		if !strings.HasPrefix(modules[module], "v") {
			t.Errorf("%s pinned to %q, want a tagged version", module, modules[module])
		}
	}

	for _, version := range []string{CaddyVersion, XcaddyVersion} {
		if !strings.HasPrefix(version, "v") {
			t.Errorf("version %q is not a tag", version)
		}
	}
}
