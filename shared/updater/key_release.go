//go:build !sim

package updater

import "aead.dev/minisign"

// trustedKey is the key this binary verifies checksums.txt with: the
// NextDeploy release key. Only a build with the sim tag (key_sim.go, the
// Docker simulator's binaries) trusts another key. No flag or environment
// variable changes it at run time.
func trustedKey() minisign.PublicKey {
	return mustParseKey(releasePublicKey)
}
