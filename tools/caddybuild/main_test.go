package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/v2/shared/caddy"
	"github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/updater"
)

var errFakeBuild = errors.New("fake build failed")

// fakeGo answers `go mod download -json` with a module dir holding a
// LICENSE, `go install xcaddy` with nothing, and `xcaddy build ... --output
// PATH` by writing a fake binary there. It records every call.
type fakeGo struct {
	modDir string
	calls  [][]string
	envs   [][]string
	fail   string // substring of a call to fail.
}

func newFakeGo(t *testing.T) *fakeGo {
	t.Helper()

	dir := t.TempDir()

	err := os.WriteFile(filepath.Join(dir, "LICENSE"), []byte("Apache License 2.0"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	return &fakeGo{modDir: dir, calls: nil, envs: nil, fail: ""}
}

func (f *fakeGo) run(_ context.Context, env []string, name string, args ...string) ([]byte, error) {
	call := append([]string{name}, args...)
	f.calls = append(f.calls, call)
	f.envs = append(f.envs, env)

	if f.fail != "" && strings.Contains(strings.Join(call, " "), f.fail) {
		return nil, errFakeBuild
	}

	if slices.Contains(args, "download") {
		return []byte(`{"Path":"github.com/caddyserver/caddy/v2","Dir":"` + f.modDir + `"}`), nil
	}

	if slices.Contains(args, "install") {
		return nil, nil
	}

	out := args[slices.Index(args, "--output")+1]

	err := os.WriteFile(out, []byte("ELF caddy for "+strings.Join(env, " ")), 0o600)
	if err != nil {
		return nil, fmt.Errorf("fake xcaddy: %w", err)
	}

	return nil, nil
}

func TestModuleArgsPinsEveryModulePrepareNeeds(t *testing.T) {
	t.Parallel()

	args, err := moduleArgs(config.CaddyModules(), caddy.DNSPlugins())
	if err != nil {
		t.Fatal(err)
	}

	joined := strings.Join(args, " ")
	for _, module := range append([]string{config.CorazaCaddyModule}, caddy.DNSPlugins()...) {
		if !strings.Contains(joined, "--with "+module+"@v") {
			t.Errorf("xcaddy args lack a pinned %s: %s", module, joined)
		}
	}

	_, err = moduleArgs(map[string]string{config.CorazaCaddyModule: "v1"}, []string{"github.com/caddy-dns/other"})
	if !errors.Is(err, errUnpinnedModule) || !strings.Contains(err.Error(), "caddy-dns/other") {
		t.Fatalf("unpinned DNS plugin err = %v", err)
	}
}

func TestBuildWritesReproducibleArchivesPerArch(t *testing.T) {
	t.Parallel()

	fake := newFakeGo(t)
	out := filepath.Join(t.TempDir(), "caddy")

	// A stale archive from an earlier run must not survive into the release.
	err := os.MkdirAll(out, 0o750)
	if err != nil {
		t.Fatal(err)
	}

	stale := filepath.Join(out, "caddy-coraza_0.0.1_linux_amd64.tar.gz")

	err = os.WriteFile(stale, []byte("old"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	var stderr bytes.Buffer

	code := run(context.Background(), []string{"-version", "2.2.0", "-out", out, "-mtime", "1797000000"}, fake.run, &stderr)
	if code != exitOK {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}

	_, err = os.Stat(stale)
	if !os.IsNotExist(err) {
		t.Error("stale archive survived the build")
	}

	for _, arch := range []string{"amd64", "arm64"} {
		archive := filepath.Join(out, updater.CaddyArchiveName("2.2.0", arch))
		entries := readArchive(t, archive)

		if !strings.Contains(entries["caddy"], "GOARCH="+arch) || entries["LICENSE"] != "Apache License 2.0" {
			t.Errorf("%s holds %v", archive, entries)
		}
	}

	install := strings.Join(fake.calls[1], " ")
	if install != "go install github.com/caddyserver/xcaddy/cmd/xcaddy@"+config.XcaddyVersion ||
		slices.ContainsFunc(fake.envs[1], func(env string) bool { return strings.HasPrefix(env, "GOARCH=") }) {
		t.Errorf("xcaddy install = %q env %v; want a host build of the pinned xcaddy", install, fake.envs[1])
	}

	build := strings.Join(fake.calls[2], " ")
	if !strings.Contains(build, "/xcaddy build "+config.CaddyVersion+" --output ") {
		t.Errorf("xcaddy call %q does not build the pinned Caddy", build)
	}

	if !slices.Contains(fake.envs[2], "XCADDY_GO_BUILD_FLAGS="+goBuildFlags) || !slices.Contains(fake.envs[2], "CGO_ENABLED=0") {
		t.Errorf("build env %v is not reproducible", fake.envs[2])
	}

	// Same inputs, same bytes.
	first := sha256File(t, filepath.Join(out, updater.CaddyArchiveName("2.2.0", "amd64")))

	code = run(context.Background(), []string{"-version", "2.2.0", "-out", out, "-mtime", "1797000000"}, fake.run, &stderr)
	if code != exitOK || sha256File(t, filepath.Join(out, updater.CaddyArchiveName("2.2.0", "amd64"))) != first {
		t.Error("a rebuild from the same inputs produced a different archive")
	}
}

func TestRunFailures(t *testing.T) {
	t.Parallel()

	var stderr bytes.Buffer

	if code := run(context.Background(), nil, newFakeGo(t).run, &stderr); code != exitUsage {
		t.Errorf("no -version: exit %d", code)
	}

	for _, fail := range []string{"download", "install", "--output"} {
		fake := newFakeGo(t)
		fake.fail = fail

		stderr.Reset()

		code := run(context.Background(), []string{"-version", "2.2.0", "-out", filepath.Join(t.TempDir(), "o")}, fake.run, &stderr)
		if code != exitFail || !strings.Contains(stderr.String(), "caddybuild: ") {
			t.Errorf("failing %q: exit %d, %s", fail, code, stderr.String())
		}
	}

	noLicense := newFakeGo(t)
	noLicense.modDir = filepath.Join(t.TempDir(), "missing")

	stderr.Reset()

	code := run(context.Background(), []string{"-version", "2.2.0", "-out", filepath.Join(t.TempDir(), "o")}, noLicense.run, &stderr)
	if code != exitFail || !strings.Contains(stderr.String(), errNoLicense.Error()) {
		t.Errorf("missing LICENSE: exit %d, %s", code, stderr.String())
	}

	err := writeArchive(filepath.Join(t.TempDir(), "no", "dir.tar.gz"), time.Unix(0, 0), nil)
	if err == nil {
		t.Error("writeArchive into a missing directory succeeded")
	}
}

func readArchive(t *testing.T, path string) map[string]string {
	t.Helper()

	file, err := os.Open(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }() //nolint:errcheck // read-only test file

	gzReader, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}

	entries := map[string]string{}
	reader := tar.NewReader(gzReader)

	for {
		header, nextErr := reader.Next()
		if errors.Is(nextErr, io.EOF) {
			return entries
		}

		if nextErr != nil {
			t.Fatal(nextErr)
		}

		if header.Uid != 0 || header.Uname != "root" || header.ModTime.Unix() != 1797000000 {
			t.Errorf("%s: owner %d/%s mtime %v", header.Name, header.Uid, header.Uname, header.ModTime)
		}

		data, readErr := io.ReadAll(reader)
		if readErr != nil {
			t.Fatal(readErr)
		}

		entries[header.Name] = string(data)
	}
}

func sha256File(t *testing.T, path string) [32]byte {
	t.Helper()

	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}

	return sha256.Sum256(data)
}

func TestExecRunner(t *testing.T) {
	t.Parallel()

	out, err := execRunner(context.Background(), []string{"CADDYBUILD_TEST=1"}, "go", "env", "GOVERSION")
	if err != nil || !strings.HasPrefix(string(out), "go1.") {
		t.Fatalf("go env GOVERSION = %q, %v", out, err)
	}

	_, err = execRunner(context.Background(), nil, "go", "no-such-subcommand")
	if err == nil || !strings.Contains(err.Error(), "no-such-subcommand") {
		t.Fatalf("failing command err = %v", err)
	}
}
