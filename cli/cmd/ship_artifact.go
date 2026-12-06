package cmd

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"

	"github.com/aynaash/nextdeploy/v2/shared"
)

// metadataMaxBytes caps how much of a tarball entry we'll read as metadata.
// The real file is a few KB; the cap stops a malformed or hostile archive from
// pulling an unbounded amount into memory during a cheap pre-flight check.
const metadataMaxBytes = 4 << 20

// shipMetadataPath is where the build writes the artifact's metadata.json,
// relative to the artifact root.
const shipMetadataPath = ".nextdeploy/metadata.json"

// errNoMetadata means the archive carried no metadata.json — an old or
// hand-built tarball. Callers treat it as "can't verify", not "mismatch".
var errNoMetadata = errors.New("no metadata.json in artifact")

// tarballAppName reads the app name recorded inside a deployment artifact.
//
// The daemon validates the app name from the tarball's OWN metadata.json, not
// from the config the CLI is holding. When an incremental skip reuses a stale
// tarball those two diverge, and the mismatch only surfaces after a multi-MB
// upload and an SSH round-trip. The CLI already has both values locally — this
// lets it compare them in milliseconds instead.
func tarballAppName(log *shared.Logger, tarballPath string) (string, error) {
	file, err := os.Open(tarballPath) // #nosec G304 — path is the artifact this command just built or was told to ship
	if err != nil {
		return "", fmt.Errorf("read artifact: %w", err)
	}
	defer shipCloseQuietly(log, tarballPath, file.Close)

	gzReader, err := gzip.NewReader(file)
	if err != nil {
		return "", fmt.Errorf("read artifact %s: %w", tarballPath, err)
	}
	defer shipCloseQuietly(log, tarballPath+" (gzip)", gzReader.Close)

	tarReader := tar.NewReader(gzReader)

	for {
		var hdr *tar.Header

		hdr, err = tarReader.Next()
		if errors.Is(err, io.EOF) {
			return "", errNoMetadata
		}

		if err != nil {
			return "", fmt.Errorf("read artifact %s: %w", tarballPath, err)
		}

		if hdr.Typeflag != tar.TypeReg || !shipIsMetadataEntry(hdr.Name) {
			continue
		}

		var appName string

		appName, err = shipDecodeAppName(tarReader, tarballPath)
		if err != nil {
			return "", err
		}

		if appName == "" {
			continue
		}

		return appName, nil
	}
}

// shipIsMetadataEntry reports whether a tar entry name is the artifact's own
// metadata.json. It mirrors the daemon's readMetadata, which tries
// <root>/.nextdeploy/metadata.json then <root>/metadata.json. Leading "./"
// varies with how tar was invoked, so it is normalized before comparing.
func shipIsMetadataEntry(name string) bool {
	clean := strings.TrimPrefix(path.Clean(name), "./")

	return clean == shipMetadataPath || clean == "metadata.json"
}

// shipDecodeAppName reads app_name from the metadata.json stream of the
// artifact at tarballPath, reading at most metadataMaxBytes.
func shipDecodeAppName(metadata io.Reader, tarballPath string) (string, error) {
	var meta struct {
		AppName string `json:"app_name"`
	}

	err := json.NewDecoder(io.LimitReader(metadata, metadataMaxBytes)).Decode(&meta)
	if err != nil {
		return "", fmt.Errorf("parse metadata.json in %s: %w", tarballPath, err)
	}

	return meta.AppName, nil
}
