package packaging

import (
	"archive/zip"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// awsPackager is a test packager already set to the AWS target, as Package
// sets it before writing the zip.
func awsPackager(t *testing.T) (packager *Packager, projectRoot string) {
	t.Helper()

	packager, projectRoot = newTestPackager(t, testPayload(nil, nil, nil))
	packager.target = targetAWS

	return packager, projectRoot
}

func TestAddLambdaCacheLink_HeaderFailure(t *testing.T) {
	packager, _ := awsPackager(t)
	// A name longer than zip.Writer's 4 KiB buffer has to flush, and the
	// sink refuses the flush.
	packager.app.Subdir = strings.Repeat("n", 8192)

	err := packager.addLambdaCacheLink(zip.NewWriter(failingSink{}))
	if !errors.Is(err, errPkgTestSink) || !strings.HasPrefix(err.Error(), "zip entry .next/cache") {
		t.Fatalf("err = %v, want the zip entry error", err)
	}
}

func TestAddLambdaCacheLink_WriteFailure(t *testing.T) {
	packager, _ := awsPackager(t)
	// The local header (30 bytes + name) just fits the 4 KiB buffer; the link
	// target does not, so writing it forces the flush the sink refuses.
	const headerSize, bufferSize = 30, 4096

	name := bufferSize - headerSize - len("/.next/cache") - 1
	packager.app.Subdir = strings.Repeat("n", name)

	err := packager.addLambdaCacheLink(zip.NewWriter(failingSink{}))
	if !errors.Is(err, errPkgTestSink) || !strings.HasPrefix(err.Error(), "write zip entry .next/cache") {
		t.Fatalf("err = %v, want the write error", err)
	}
}

func TestAddLambdaPublic_UnreadableDirStopsWalk(t *testing.T) {
	packager, projectRoot := awsPackager(t)
	writePkgFile(t, filepath.Join(projectRoot, "public", "a.txt"), "a")
	locked := filepath.Join(projectRoot, "public", "locked")
	lockedEmptyDir(t, locked)

	err := packager.addLambdaPublic(zip.NewWriter(&strings.Builder{}))

	var stop *lambdaWalkStopError
	if !errors.As(err, &stop) || !strings.HasPrefix(err.Error(), "add public files: ") {
		t.Fatalf("err = %v, want a wrapped *lambdaWalkStopError", err)
	}

	if stop.path != locked || stop.reason != walkReasonUnreadable {
		t.Errorf("stop = %+v, want path %s and the read reason", stop, locked)
	}
}

func TestAddLambdaPublic_ZipFailureStopsWalk(t *testing.T) {
	packager, projectRoot := awsPackager(t)
	big := filepath.Join(projectRoot, "public", "big.bin")

	err := os.MkdirAll(filepath.Dir(big), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(big, randomBytes(t, 64*1024), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = packager.addLambdaPublic(zip.NewWriter(failingSink{}))

	var stop *lambdaWalkStopError
	if !errors.As(err, &stop) || !errors.Is(err, errPkgTestSink) {
		t.Fatalf("err = %v, want a *lambdaWalkStopError from the sink", err)
	}

	if stop.path != big {
		t.Errorf("stop.path = %s, want %s", stop.path, big)
	}
}
