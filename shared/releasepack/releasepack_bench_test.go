package releasepack

import (
	"archive/tar"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

// Shape of the synthetic standalone build the tarball benchmark packs: many
// small compressible JS chunks, some incompressible images, and one file
// over largeFileThreshold so the streamed path runs too.
const (
	benchJSFiles    = 600
	benchJSFileSize = 12 << 10
	benchImages     = 20
	benchImageSize  = 64 << 10
	benchLargeSize  = largeFileThreshold + 1<<10
)

// discardLogger drops every line: a recordingLogger would grow for the
// whole benchmark run.
type discardLogger struct{}

func (discardLogger) Info(string, ...any)  {}
func (discardLogger) Warn(string, ...any)  {}
func (discardLogger) Error(string, ...any) {}

// writeBenchFile writes data to root/rel, creating parent directories.
func writeBenchFile(b *testing.B, root, rel string, data []byte) {
	b.Helper()

	path := filepath.Join(root, rel)

	err := os.MkdirAll(filepath.Dir(path), 0o750)
	if err != nil {
		b.Fatal(err)
	}

	err = os.WriteFile(path, data, 0o600)
	if err != nil {
		b.Fatal(err)
	}
}

// randomBytes returns n bytes that do not compress, like images or fonts.
func randomBytes(b *testing.B, n int) []byte {
	b.Helper()

	data := make([]byte, n)

	_, err := rand.Read(data)
	if err != nil {
		b.Fatal(err)
	}

	return data
}

// writeBenchBuild lays out a standalone-like build and returns its size.
func writeBenchBuild(b *testing.B, root string) int64 {
	b.Helper()

	var total int64

	for i := range benchJSFiles {
		line := fmt.Sprintf("export function chunk%d(props){return props.items.map(x=>x*%d)}\n", i, i)
		data := []byte(strings.Repeat(line, benchJSFileSize/len(line)+1)[:benchJSFileSize])
		writeBenchFile(b, root, fmt.Sprintf(".next/static/chunks/%03d/chunk-%d.js", i%40, i), data)
		total += int64(len(data))
	}

	for i := range benchImages {
		writeBenchFile(b, root, fmt.Sprintf("public/img/photo-%d.webp", i), randomBytes(b, benchImageSize))
		total += benchImageSize
	}

	writeBenchFile(b, root, "server/large-bundle.js", randomBytes(b, benchLargeSize))

	return total + benchLargeSize
}

// BenchmarkCreateTarball packs a ~12 MB standalone build the way `ship` does
// before every upload: walk, parallel reads, tar and gzip. MB/s is the
// source bytes packed per second.
func BenchmarkCreateTarball(b *testing.B) {
	src := b.TempDir()
	size := writeBenchBuild(b, src)
	target := filepath.Join(b.TempDir(), "release.tar.gz")
	payload := newPayload(nextcore.OutputModeStandalone)

	b.SetBytes(size)
	b.ReportAllocs()

	for b.Loop() {
		err := CreateTarball(src, target, targetVPS, payload, discardLogger{})
		if err != nil {
			b.Fatal(err)
		}
	}

	// b.Loop has stopped the timer: check the last archive is complete.
	const wantFiles = benchJSFiles + benchImages + 1

	files := 0

	for _, entry := range readTarGz(b, target) {
		if entry.typeflag == tar.TypeReg {
			files++
		}
	}

	if files != wantFiles {
		b.Fatalf("tarball holds %d files, want %d", files, wantFiles)
	}
}
