//go:build !sim

package updater

import (
	"testing"

	"aead.dev/minisign"
)

// TestUntaggedBuildTrustsOnlyTheProductionKey: a normal build (no sim tag)
// verifies releases with exactly the embedded NextDeploy release key, and so
// does everything built on the updater.
func TestUntaggedBuildTrustsOnlyTheProductionKey(t *testing.T) {
	t.Parallel()

	want := mustParseKey(releasePublicKey)

	for name, got := range map[string]minisign.PublicKey{
		"trustedKey":    trustedKey(),
		"newUpdater":    newUpdater().publicKey,
		"DefaultSource": DefaultSource().upd.publicKey,
	} {
		if !got.Equal(want) || got.ID() != releaseKeyID {
			t.Errorf("%s trusts key %X, want only the release key %X", name, got.ID(), uint64(releaseKeyID))
		}
	}
}
