package packaging

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// mustSymlink creates link pointing at target.
func mustSymlink(t *testing.T, target, link string) {
	t.Helper()

	err := os.MkdirAll(filepath.Dir(link), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.Symlink(target, link)
	if err != nil {
		t.Fatal(err)
	}
}

// pnpmStandalone lays out a standalone tree as pnpm and Turbopack leave it:
// node_modules/<pkg> and .next/node_modules/<pkg>-<hash> are relative links
// into node_modules/.pnpm.
func pnpmStandalone(t *testing.T, standalone string) {
	t.Helper()

	store := filepath.Join(standalone, "node_modules", ".pnpm", "@aws-sdk+client-s3@3.0.0",
		"node_modules", "@aws-sdk", "client-s3")
	writePkgFile(t, filepath.Join(store, "package.json"), `{"name":"@aws-sdk/client-s3"}`)
	writePkgFile(t, filepath.Join(store, "dist", "index.js"), "module.exports = {}")

	mustSymlink(t, filepath.Join("..", ".pnpm", "@aws-sdk+client-s3@3.0.0", "node_modules", "@aws-sdk", "client-s3"),
		filepath.Join(standalone, "node_modules", "@aws-sdk", "client-s3"))
	mustSymlink(t, filepath.Join("..", "..", "..", "node_modules", "@aws-sdk", "client-s3"),
		filepath.Join(standalone, ".next", "node_modules", "@aws-sdk", "client-s3-1a2b3c"))
}

// Regression for #175: pnpm packages are symlinks to directories, which the
// walk stopped at, so the Lambda zip missed every file after them. The
// files are now stored under the link's path, as Node resolves them.
func TestPackage_AWSZipFollowsPnpmSymlinkedPackages(t *testing.T) {
	packager, projectRoot := newTestPackager(t, testPayload(nil, nil, nil))
	pnpmStandalone(t, filepath.Join(projectRoot, ".next", "standalone"))

	result, err := packager.Package(targetAWS)
	if err != nil {
		t.Fatalf("Package: %v", err)
	}

	names := zipEntryNames(t, result.LambdaZipPath)
	for _, want := range []string{
		"node_modules/@aws-sdk/client-s3/package.json",
		"node_modules/@aws-sdk/client-s3/dist/index.js",
		".next/node_modules/@aws-sdk/client-s3-1a2b3c/dist/index.js",
		"server.js",
		"bridge.js",
	} {
		if !slices.Contains(names, want) {
			t.Errorf("zip lacks %s: %v", want, names)
		}
	}
}

// A link back to an ancestor would be walked forever; the walk skips it and
// still zips everything else.
func TestWalkZipTree_SymlinkCycleTerminates(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writePkgFile(t, filepath.Join(root, "pkg", "index.js"), "x")
	mustSymlink(t, "..", filepath.Join(root, "pkg", "node_modules", "self"))
	mustSymlink(t, ".", filepath.Join(root, "loop"))

	var got []string

	err := walkZipTree(root, root, func(_, rel string) error {
		got = append(got, filepath.ToSlash(rel))

		return nil
	})
	if err != nil {
		t.Fatalf("walkZipTree: %v", err)
	}

	if !slices.Equal(got, []string{"pkg/index.js"}) {
		t.Errorf("visited %v, want only pkg/index.js", got)
	}
}

// A link that leaves the tree (to /, $HOME, a secrets file) is refused with
// a message naming the link and its target, and nothing behind it is read.
func TestWalkZipTree_RefusesLinksThatEscape(t *testing.T) {
	t.Parallel()

	outside := t.TempDir()
	secret := filepath.Join(outside, "id_ed25519")
	writePkgFile(t, secret, "PRIVATE KEY")

	for name, target := range map[string]string{"dir": outside, "file": secret, "root": "/"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			writePkgFile(t, filepath.Join(root, "server.js"), "x")

			link := filepath.Join(root, "node_modules", "leak")
			mustSymlink(t, target, link)

			var visited []string

			err := walkZipTree(root, root, func(_, rel string) error {
				visited = append(visited, rel)

				return nil
			})
			if !errors.Is(err, errLinkEscapes) {
				t.Fatalf("err = %v, want errLinkEscapes", err)
			}

			for _, want := range []string{link, "outside", "not followed"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not mention %q", err, want)
				}
			}

			for _, rel := range visited {
				if strings.HasPrefix(rel, "node_modules") {
					t.Errorf("visited %s behind an escaping link", rel)
				}
			}
		})
	}
}

// On AWS an escaping link fails the package rather than zipping outside
// files or shipping a partial app; public/ is bounded by the project root.
func TestPackage_AWSRefusesEscapingLinks(t *testing.T) {
	for name, linkAt := range map[string]string{
		"standalone": filepath.Join(".next", "standalone", "node_modules", "leak"),
		"public":     filepath.Join("public", "leak"),
	} {
		t.Run(name, func(t *testing.T) {
			packager, projectRoot := newTestPackager(t, testPayload(nil, nil, nil))
			writePkgFile(t, filepath.Join(projectRoot, "public", "robots.txt"), "x")
			mustSymlink(t, t.TempDir(), filepath.Join(projectRoot, linkAt))

			_, err := packager.Package(targetAWS)
			if !errors.Is(err, errLinkEscapes) {
				t.Fatalf("err = %v, want errLinkEscapes", err)
			}
		})
	}
}

// Regression for #175: a Cloudflare deploy never runs the Lambda zip walk,
// so a pnpm tree (even one with a link the walk would refuse) prints no
// Lambda warning and builds no zip. Provider names match without case, as
// the config does elsewhere.
func TestPackage_CloudflareSkipsLambdaZipChecks(t *testing.T) {
	for _, target := range []string{"cloudflare", "Cloudflare"} {
		t.Run(target, func(t *testing.T) {
			packager, projectRoot := newTestPackager(t, testPayload(nil, nil, nil))
			standalone := filepath.Join(projectRoot, ".next", "standalone")
			pnpmStandalone(t, standalone)
			mustSymlink(t, t.TempDir(), filepath.Join(standalone, "node_modules", "leak"))

			var result *PackageResult

			stderr := captureStderr(t, func() {
				var err error

				result, err = packager.Package(target)
				if err != nil {
					t.Errorf("Package: %v", err)
				}
			})

			if result != nil && (result.LambdaZipPath != "" || result.SizeWarning != "") {
				t.Errorf("cloudflare ran the lambda zip: %+v", result)
			}

			if strings.Contains(strings.ToLower(stderr), "lambda") {
				t.Errorf("stderr mentions lambda: %q", stderr)
			}
		})
	}

	packager, _ := newTestPackager(t, testPayload(nil, nil, nil))

	result, err := packager.Package(" AWS ")
	if err != nil || result.LambdaZipPath == "" {
		t.Errorf("Package(AWS) = %+v, %v; want a lambda zip", result, err)
	}
}

// captureStderr runs work with os.Stderr redirected and returns what it
// wrote.
func captureStderr(t *testing.T, work func()) string {
	t.Helper()

	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	stderr := os.Stderr
	os.Stderr = writer

	type readResult struct {
		out []byte
		err error
	}

	done := make(chan readResult, 1)

	go func() {
		out, readErr := io.ReadAll(reader)
		done <- readResult{out: out, err: readErr}
	}()

	work()

	os.Stderr = stderr

	closeErr := writer.Close()
	if closeErr != nil {
		t.Fatal(closeErr)
	}

	result := <-done
	if result.err != nil {
		t.Fatal(result.err)
	}

	return string(result.out)
}

// A link to a file inside the build is zipped under the link's own path.
func TestWalkZipTree_FollowsFileLinkInsideBound(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writePkgFile(t, filepath.Join(root, "real", "config.json"), "{}")
	mustSymlink(t, filepath.Join("real", "config.json"), filepath.Join(root, "config.json"))

	var visited []string

	err := walkZipTree(root, root, func(_, rel string) error {
		visited = append(visited, filepath.ToSlash(rel))

		return nil
	})
	if err != nil {
		t.Fatalf("walkZipTree: %v", err)
	}

	if !slices.Equal(visited, []string{"config.json", "real/config.json"}) {
		t.Errorf("visited %v, want [config.json real/config.json]", visited)
	}
}

// A bound or root that doesn't exist stops the walk with an error naming it.
func TestWalkZipTree_MissingBoundOrRoot(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	missing := filepath.Join(dir, "missing")
	noVisit := func(_, _ string) error { return nil }

	for name, args := range map[string][2]string{
		"bound": {dir, missing},
		"root":  {missing, dir},
	} {
		err := walkZipTree(args[0], args[1], noVisit)

		var stop *lambdaWalkStopError
		if !errors.As(err, &stop) || stop.path != missing {
			t.Errorf("missing %s: err = %v, want a stop naming %s", name, err, missing)
		}
	}
}
