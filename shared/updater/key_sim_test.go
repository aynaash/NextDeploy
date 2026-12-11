//go:build sim

package updater

import "testing"

// TestSimBuildTrustsTheSimulatorKey: a sim build accepts what SimSign signs
// and nothing signed by the production key's holder is needed.
func TestSimBuildTrustsTheSimulatorKey(t *testing.T) {
	t.Parallel()

	if trustedKey().Equal(mustParseKey(releasePublicKey)) {
		t.Fatal("a sim build trusts the production key")
	}

	message := []byte("aaaa  nextdeployd_2.99.0-sim_linux_amd64.tar.gz\n")
	if !VerifyReleaseSignature(message, SimSign(message)) {
		t.Fatal("a sim build rejects the simulator's signature")
	}
}
