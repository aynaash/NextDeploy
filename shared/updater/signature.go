package updater

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"

	"aead.dev/minisign"
)

// Release signing.
//
// checksums.txt and the archives it lists both come from the GitHub release,
// so a checksum alone only proves the archive arrived intact: anyone who can
// replace release assets can replace checksums.txt too. The release workflow
// therefore signs checksums.txt with a minisign key the maintainer holds
// offline and in a GitHub secret (tools/releasesign), and publishes the
// signature as checksums.txt.minisig. Every binary embeds the public key
// below and trusts no hash from checksums.txt until the signature over the
// whole file verifies. A swapped archive then needs the private key, not
// just write access to the release.

// releasePublicKey is the minisign 2.0 public key (SLH-DSA-SHA2-128s) that
// signs every NextDeploy release's checksums.txt. SECURITY.md publishes the
// same key for `minisign -Vm checksums.txt -P <key>`;
// TestReleasePublicKeyMatchesSecurityDoc keeps the two in step.
const releasePublicKey = `untrusted comment: minisign2 public key 052DF78C318C3430
U0wwNIwxjPctBVdtpeLBuiXt6CYDu+gHSgFIkneQ8Llx9XwsCVHDe9gF
`

// FirstSignedVersion is the first release whose checksums.txt is signed.
//
// Releases before it were published without a signature and cannot gain one
// now, so an update to one of them only warns that the signature is missing.
// From this version on a missing checksums.txt.minisig is refused like a bad
// one: otherwise an attacker who can edit a release would delete the
// signature and fall back to the unsigned path.
//
// It is v2.2.0 because v2.1.1 is the latest tag (git tag --sort=-v:refname)
// and the next release-please release is a minor bump: main already carries
// feat commits since v2.1.1 (#124, multi-server), and release-please bumps
// the minor version for a feat on a >= 1.0 version. The release workflow
// signs every tag from the commit that adds it, so the first release built
// with this change is v2.2.0 or later. If a release is ever cut before this
// change lands, raise this to the release that first carries it.
const FirstSignedVersion = "v2.2.0"

// signatureSuffix names the signature asset next to the file it signs.
const signatureSuffix = ".minisig"

// maxSignatureSize caps checksums.txt.minisig. An SLH-DSA signature is about
// 10 KiB of base64; 64 KiB bounds memory with room to spare.
const maxSignatureSize = 64 << 10

var (
	// errBadSignature means checksums.txt.minisig exists but does not verify
	// against the embedded key: the release was tampered with, or signed by
	// someone else.
	errBadSignature = errors.New("checksums.txt signature does not verify against the NextDeploy release key")
	// errUnsigned means a release at or after FirstSignedVersion has no
	// checksums.txt.minisig.
	errUnsigned = errors.New("checksums.txt is not signed")
	// errSignatureUnavailable is a signature download that failed for a
	// reason other than the asset not existing.
	errSignatureUnavailable = errors.New("checksums.txt.minisig could not be downloaded")
)

// mustParseKey parses an embedded public key. A key that does not parse is
// a build defect, so it fails every verification rather than none.
func mustParseKey(text string) minisign.PublicKey {
	key, err := parsePublicKey(text)
	if err != nil {
		panic(fmt.Sprintf("updater: embedded release key: %v", err))
	}

	return key
}

// parsePublicKey decodes a minisign public key in its file format (with or
// without the untrusted comment line).
func parsePublicKey(text string) (minisign.PublicKey, error) {
	var key minisign.PublicKey

	err := key.UnmarshalText([]byte(text))
	if err != nil {
		return minisign.PublicKey{}, fmt.Errorf("parse minisign public key: %w", err)
	}

	return key, nil
}

// fetchVerifiedChecksums downloads checksums.txt for tag and its signature,
// and returns the parsed checksums only once the signature verifies. A
// release before FirstSignedVersion with no signature is accepted with a
// loud warning on errOut; every other missing or bad signature is an error.
func (u *updater) fetchVerifiedChecksums(ctx context.Context, tag string) (map[string]string, error) {
	base := u.downloadBase + "/" + tag + "/checksums.txt"

	body, err := downloadSmall(ctx, base, u.maxChecksumsBytes)
	if err != nil {
		return nil, fmt.Errorf("%w for %s: %w", errChecksumsUnavailable, tag, err)
	}

	sig, err := downloadSmall(ctx, base+signatureSuffix, maxSignatureSize)
	if err != nil {
		if !isNotFound(err) {
			return nil, fmt.Errorf("%w for %s: %w", errSignatureUnavailable, tag, err)
		}

		sig = nil
	}

	return u.verifyChecksums(tag, body, sig)
}

// verifyChecksums applies the signing rules to release tag's checksums.txt
// (body) and its checksums.txt.minisig (sig, nil when the release has none)
// and returns the parsed checksums. A signature must verify against
// u.publicKey. A missing one is refused from u.firstSigned on, and accepted
// before it with a loud warning on errOut.
func (u *updater) verifyChecksums(tag string, body, sig []byte) (map[string]string, error) {
	if sig == nil {
		if compareVersions(tag, u.firstSigned) >= 0 {
			return nil, fmt.Errorf("%w: %s has no checksums.txt.minisig, and every release from %s on is signed",
				errUnsigned, tag, u.firstSigned)
		}

		writef(u.errOut, "\n⚠️  WARNING: %s predates release signing (first signed release: %s).\n"+
			"   Its checksums.txt is NOT signed, so this download is checked against\n"+
			"   checksums published in the same place as the archive. Update to %s or\n"+
			"   later to get signed releases.\n\n", tag, u.firstSigned, u.firstSigned)

		return parseChecksums(string(body)), nil
	}

	if !minisign.Verify(u.publicKey, body, sig) {
		return nil, fmt.Errorf("%w (release %s)", errBadSignature, tag)
	}

	u.printf(" checksums.txt signature verified (release key %X)\n", u.publicKey.ID())

	return parseChecksums(string(body)), nil
}

// VerifyReleaseChecksums checks release tag's checksums.txt (checksums)
// against its checksums.txt.minisig (sig, nil when the release has none)
// with the key this binary trusts, under the same rules self-update follows,
// and returns the parsed checksums. The prepare bootstrap uses it for the
// files the server downloaded. Warnings go to warn.
func VerifyReleaseChecksums(tag string, checksums, sig []byte, warn io.Writer) (map[string]string, error) {
	upd := newUpdater()
	upd.out = io.Discard
	upd.errOut = warn

	return upd.verifyChecksums(tag, checksums, sig)
}

// isNotFound reports whether err is a 404 from downloadSmall.
func isNotFound(err error) bool {
	statusErr, ok := errors.AsType[*statusError](err)

	return ok && statusErr.code == http.StatusNotFound
}

// VerifyReleaseSignature reports whether sig is a valid minisign signature
// of message by the embedded NextDeploy release key. The release signer
// (tools/releasesign) uses it to refuse a signing key that is not the one
// every binary trusts.
func VerifyReleaseSignature(message, sig []byte) bool {
	return minisign.Verify(trustedKey(), message, sig)
}
