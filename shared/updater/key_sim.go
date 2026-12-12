//go:build sim

package updater

import (
	"bytes"

	"aead.dev/minisign"
)

// The Docker simulator (test/sim) serves its own NextDeploy release from a
// GitHub mirror, so it cannot sign with the real release key. Binaries built
// with the sim tag trust a throwaway key instead, derived from a fixed seed
// that is in this file, and therefore secret from no one: only sim builds
// may trust it. Release builds compile key_release.go instead.

// simSeedBytes is more entropy than SLH-DSA-128s key generation reads.
const simSeedBytes = 1024

// simSeedByte fills the simulator's fixed key seed.
const simSeedByte = 0x51

// simKeyPair derives the simulator's throwaway release key.
func simKeyPair() (minisign.PublicKey, minisign.PrivateKey) {
	pub, priv, err := minisign.GenerateKey(bytes.NewReader(bytes.Repeat([]byte{simSeedByte}, simSeedBytes)))
	if err != nil {
		panic("updater: derive the simulator key: " + err.Error())
	}

	return pub, priv
}

// trustedKey is the simulator's throwaway key in a sim build.
func trustedKey() minisign.PublicKey {
	pub, _ := simKeyPair()

	return pub
}

// SimSign signs message with the simulator's throwaway release key, so the
// simulator's mirror can publish a checksums.txt.minisig that sim builds
// accept.
func SimSign(message []byte) []byte {
	_, priv := simKeyPair()

	return minisign.Sign(priv, message)
}
