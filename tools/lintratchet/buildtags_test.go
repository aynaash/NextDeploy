package main

import (
	"bufio"
	"go/build/constraint"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// platformTags are build tags set by GOOS, GOARCH, cgo or the Go version
// rather than by -tags, so .golangci.yml must not list them.
var platformTags = []string{ //nolint:gochecknoglobals // read-only lookup table for one test
	"aix", "android", "darwin", "dragonfly", "freebsd", "illumos", "ios", "js",
	"linux", "netbsd", "openbsd", "plan9", "solaris", "unix", "wasip1", "windows",
	"386", "amd64", "arm", "arm64", "loong64", "mips", "mips64", "mips64le",
	"mipsle", "ppc64", "ppc64le", "riscv64", "s390x", "wasm",
	"cgo", "ignore",
}

// golangciRun is the run: section of .golangci.yml.
type golangciRun struct {
	BuildTags []string `yaml:"build-tags"`
}

// golangciConfig is the part of .golangci.yml these tests read.
type golangciConfig struct {
	Run golangciRun `yaml:"run"`
}

// golangciBuildTags returns run.build-tags from the .golangci.yml at path.
func golangciBuildTags(t *testing.T, path string) []string {
	t.Helper()

	data, err := os.ReadFile(filepath.Clean(path))
	must(t, err)

	var cfg golangciConfig

	must(t, yaml.Unmarshal(data, &cfg))

	return cfg.Run.BuildTags
}

// fileBuildTags returns the tags in path's //go:build line, if it has one.
func fileBuildTags(t *testing.T, path string) []string {
	t.Helper()

	file, err := os.Open(filepath.Clean(path))
	must(t, err)

	defer func() { must(t, file.Close()) }()

	var tags []string

	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "package ") {
			break
		}

		if !constraint.IsGoBuild(line) {
			continue
		}

		expr, parseErr := constraint.Parse(line)
		must(t, parseErr)

		tags = append(tags, exprTags(expr)...)
	}

	must(t, scanner.Err())

	return tags
}

// exprTags returns every tag in a build constraint. Eval would short-circuit
// `a || b` and skip b, so the tree is walked instead.
func exprTags(expr constraint.Expr) []string {
	switch node := expr.(type) {
	case *constraint.TagExpr:
		return []string{node.Tag}
	case *constraint.NotExpr:
		return exprTags(node.X)
	case *constraint.AndExpr:
		return slices.Concat(exprTags(node.X), exprTags(node.Y))
	case *constraint.OrExpr:
		return slices.Concat(exprTags(node.X), exprTags(node.Y))
	default:
		return nil
	}
}

// repoBuildTags returns every custom build tag used by a .go file of the root
// module (nested modules such as demo/ssrf are linted on their own).
func repoBuildTags(t *testing.T, root string) map[string]string {
	t.Helper()

	found := map[string]string{} // tag -> first file using it.

	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}

		if entry.IsDir() {
			return skipDir(root, path, entry.Name())
		}

		if !strings.HasSuffix(path, ".go") {
			return nil
		}

		for _, tag := range fileBuildTags(t, path) {
			if slices.Contains(platformTags, tag) || strings.HasPrefix(tag, "go1.") {
				continue
			}

			if _, ok := found[tag]; !ok {
				found[tag] = path
			}
		}

		return nil
	})
	must(t, err)

	return found
}

// skipDir skips directories golangci-lint never lints from the root module.
func skipDir(root, path, name string) error {
	if path == root {
		return nil
	}

	if name == ".git" || name == "node_modules" || name == "vendor" || name == "testdata" {
		return filepath.SkipDir
	}

	_, err := os.Stat(filepath.Join(path, "go.mod"))
	if err == nil {
		return filepath.SkipDir
	}

	return nil
}

// TestGolangciBuildTagsCoverRepo fails when a //go:build tag in the module is
// missing from run.build-tags in .golangci.yml: golangci-lint would silently
// skip every file behind it.
func TestGolangciBuildTagsCoverRepo(t *testing.T) {
	t.Parallel()

	root := filepath.Join("..", "..")
	configured := golangciBuildTags(t, filepath.Join(root, ".golangci.yml"))

	for tag, file := range repoBuildTags(t, root) {
		if !slices.Contains(configured, tag) {
			t.Errorf("build tag %q (first used in %s) is not in run.build-tags in .golangci.yml, "+
				"so golangci-lint never lints the files behind it", tag, file)
		}
	}
}

func TestFileBuildTags(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "x.go")

	must(t, os.WriteFile(path, []byte("//go:build (kumo && !windows) || integration\n\npackage x\n"), 0o600))

	got := fileBuildTags(t, path)
	if !slices.Equal(got, []string{"kumo", "windows", "integration"}) {
		t.Errorf("tags = %v, want [kumo windows integration]", got)
	}
}
