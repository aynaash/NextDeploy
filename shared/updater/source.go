package updater

import (
	"context"
	"io"
	"os"
	"runtime"
)

// CaddyArchiveBase is the archive name prefix of the Caddy build each
// release ships: Caddy with the Coraza WAF and the supported DNS provider
// modules, built in the release workflow by tools/caddybuild.
const CaddyArchiveBase = "caddy-coraza"

// CaddyArchiveName is the release asset holding the Caddy build for tag on
// linux/goarch, e.g. caddy-coraza_2.2.0_linux_amd64.tar.gz. It is listed in
// the release's signed checksums.txt like every other archive.
func CaddyArchiveName(tag, goarch string) string {
	return detectArchiveName(tag, CaddyArchiveBase, "linux", goarch)
}

// Source downloads NextDeploy release assets and verifies each against its
// release's signed checksums.txt, the same steps self-update takes.
type Source struct {
	upd *updater
}

// DefaultSource is the NextDeploy releases on GitHub, trusted through the
// release key embedded in this binary.
func DefaultSource() *Source {
	return quietSource(newUpdater())
}

// NewSource is a Source for the release download root baseURL (the
// ".../releases/download" prefix) that trusts publicKey, a minisign public
// key in its file format. Tests use it with a throwaway key; production code
// uses DefaultSource.
func NewSource(baseURL, publicKey string) (*Source, error) {
	key, err := parsePublicKey(publicKey)
	if err != nil {
		return nil, err
	}

	upd := newUpdater()
	upd.downloadBase = baseURL
	upd.publicKey = key

	return quietSource(upd), nil
}

// quietSource quiets upd's progress output: a Source runs inside other
// commands' output (prepare), where a progress bar is noise. Warnings still
// go to stderr.
func quietSource(upd *updater) *Source {
	upd.out = io.Discard
	upd.errOut = os.Stderr
	upd.goos = runtime.GOOS
	upd.goarch = runtime.GOARCH

	return &Source{upd: upd}
}

// Download downloads asset from release tag to destPath and verifies it
// against the release's signed checksums.txt. On any error nothing usable is
// left at destPath.
func (s *Source) Download(ctx context.Context, tag, asset, destPath string) error {
	err := s.upd.downloadVerified(ctx, tag, asset, destPath, nil)
	if err != nil {
		removeBestEffort(destPath)

		return err
	}

	return nil
}
