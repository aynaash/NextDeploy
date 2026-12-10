package nextcompile

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Shape of the compiled bundle the content-hash benchmark digests.
const (
	benchBundleFiles    = 400
	benchBundleFileSize = 16 << 10
)

// BenchmarkHashBundle measures the content hash a compile computes over
// every emitted file. It decides whether `ship` can skip a deploy, so it
// runs on every build. MB/s is bundle bytes hashed per second.
func BenchmarkHashBundle(b *testing.B) {
	root := b.TempDir()
	paths := make([]string, 0, benchBundleFiles)

	for i := range benchBundleFiles {
		line := fmt.Sprintf("export const route%d=()=>import(\"./chunk-%d.js\");\n", i, i)
		path := filepath.Join(root, "functions", fmt.Sprintf("route-%03d.js", i))

		err := os.MkdirAll(filepath.Dir(path), 0o750)
		if err != nil {
			b.Fatal(err)
		}

		err = os.WriteFile(path, []byte(strings.Repeat(line, benchBundleFileSize/len(line))), 0o600)
		if err != nil {
			b.Fatal(err)
		}

		paths = append(paths, path)
	}

	manifest := manifestTestEmpty()
	manifest.AppName = "bench"

	_, total, err := hashBundle(root, &manifest, paths)
	if err != nil {
		b.Fatal(err)
	}

	b.SetBytes(total)
	b.ReportAllocs()

	for b.Loop() {
		_, _, err = hashBundle(root, &manifest, paths)
		if err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkParseClientReferenceManifest measures what the scanner does for
// every App Router page: pull the JSON out of Next 15's
// page_client-reference-manifest.js and flatten its entryCSSFiles.
func BenchmarkParseClientReferenceManifest(b *testing.B) {
	data, err := os.ReadFile(filepath.Join("testdata", "fixtures", "next15-appdir",
		"server", "app", "page_client-reference-manifest.js"))
	if err != nil {
		b.Fatal(err)
	}

	b.SetBytes(int64(len(data)))
	b.ReportAllocs()

	for b.Loop() {
		payload, ok := extractRSCManifestJSON(data)
		if !ok {
			b.Fatal("no manifest JSON in the fixture")
		}

		_, err = parseEntryCSSFiles(payload)
		if err != nil {
			b.Fatal(err)
		}
	}
}
