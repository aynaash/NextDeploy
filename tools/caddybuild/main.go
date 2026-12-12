// Command caddybuild builds the Caddy that every NextDeploy release ships:
// Caddy with the Coraza WAF and the supported DNS provider modules, for
// linux/amd64 and linux/arm64, packed as
// caddy-coraza_<version>_linux_<arch>.tar.gz. GoReleaser runs it as a
// before hook and lists the archives in checksums.txt, so the release
// signature covers them; prepare installs the one matching its own version.
//
//	go run ./tools/caddybuild -version 2.2.0 -out build/caddy -mtime 1797000000
//
// Every version is pinned in shared/config/versions.go. The build installs
// xcaddy at config.XcaddyVersion with `go install`, so CI needs only the Go
// toolchain, and passes -trimpath, -buildvcs=false and an empty build ID so
// the same inputs give the same binary. The archives carry fixed owners and
// the commit's timestamp, so they are reproducible too.
package main

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"time"

	"github.com/aynaash/nextdeploy/v2/shared/caddy"
	"github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/updater"
)

const (
	exitOK    = 0
	exitFail  = 1
	exitUsage = 2

	caddyModule = "github.com/caddyserver/caddy/v2"
	xcaddyPkg   = "github.com/caddyserver/xcaddy/cmd/xcaddy"
	// goBuildFlags makes the build reproducible: no local paths, no VCS
	// stamp, no build ID, no symbol table. xcaddy splits it shell-style.
	goBuildFlags = `-trimpath -buildvcs=false -ldflags="-s -w -buildid="`

	// argsPerModule is "--with" and "module@version".
	argsPerModule = 2
	// archiveOwner owns every archive entry, whoever ran the build.
	archiveOwner = "root"

	binPerm     = 0o755
	licensePerm = 0o644
	dirPerm     = 0o755
	buildTime   = 30 * time.Minute
)

// arches are the release's Linux architectures, the ones nextdeployd ships.
func arches() []string { return []string{"amd64", "arm64"} }

var (
	errUnpinnedModule = errors.New("a Caddy module has no pinned version in config.CaddyModules")
	errNoLicense      = errors.New("could not locate Caddy's LICENSE in the module cache")
)

// runner runs a command with extra environment and returns its stdout.
type runner func(ctx context.Context, env []string, name string, args ...string) ([]byte, error)

// execRunner runs real commands, streaming their stderr.
func execRunner(ctx context.Context, env []string, name string, args ...string) ([]byte, error) {
	// #nosec G204 -- fixed go/xcaddy invocations built from pinned constants.
	cmd := exec.CommandContext(ctx, name, args...)

	cmd.Env = append(os.Environ(), env...)
	cmd.Stderr = os.Stderr

	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("%s %v: %w", name, args, err)
	}

	return out, nil
}

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), buildTime)
	code := run(ctx, os.Args[1:], execRunner, os.Stderr)

	cancel()
	os.Exit(code)
}

// run parses the flags and builds every arch's archive into -out.
func run(ctx context.Context, args []string, runCmd runner, stderr io.Writer) int {
	flags := flag.NewFlagSet("caddybuild", flag.ContinueOnError)
	flags.SetOutput(stderr)
	version := flags.String("version", "", "NextDeploy release version the archives are named for")
	out := flags.String("out", "build/caddy", "directory for the archives (emptied first)")
	mtime := flags.Int64("mtime", 0, "modification time stamped on archive entries (unix seconds)")

	if flags.Parse(args) != nil || *version == "" {
		writeLine(stderr, "usage: caddybuild -version VERSION [-out DIR] [-mtime UNIX]")

		return exitUsage
	}

	err := build(ctx, buildSpec{version: *version, out: *out, mtime: time.Unix(*mtime, 0)}, runCmd)
	if err != nil {
		writeLine(stderr, "caddybuild: "+err.Error())

		return exitFail
	}

	return exitOK
}

// buildSpec is one caddybuild run.
type buildSpec struct {
	version string
	out     string
	mtime   time.Time
}

// build writes one archive per arch into spec.out.
func build(ctx context.Context, spec buildSpec, runCmd runner) error {
	withArgs, err := moduleArgs(config.CaddyModules(), caddy.DNSPlugins())
	if err != nil {
		return err
	}

	err = os.RemoveAll(spec.out)
	if err != nil {
		return fmt.Errorf("empty %s: %w", spec.out, err)
	}

	err = os.MkdirAll(spec.out, dirPerm)
	if err != nil {
		return fmt.Errorf("create %s: %w", spec.out, err)
	}

	license, err := caddyLicense(ctx, runCmd)
	if err != nil {
		return err
	}

	tools, err := os.MkdirTemp("", "caddybuild-xcaddy-*")
	if err != nil {
		return fmt.Errorf("temp dir: %w", err)
	}
	defer removeAll(tools)

	// xcaddy is built for this machine once, outside the cross-compile
	// environment: with GOOS/GOARCH set, `go run` would build it for the
	// target and fail to exec it.
	_, err = runCmd(ctx, []string{"GOBIN=" + tools}, "go", "install", xcaddyPkg+"@"+config.XcaddyVersion)
	if err != nil {
		return fmt.Errorf("install xcaddy: %w", err)
	}

	xcaddy := filepath.Join(tools, "xcaddy")

	for _, arch := range arches() {
		err = buildArch(ctx, spec, &archBuild{arch: arch, xcaddy: xcaddy, withArgs: withArgs, license: license}, runCmd)
		if err != nil {
			return err
		}
	}

	return nil
}

// moduleArgs is xcaddy's --with list: every pinned module, in a stable
// order. Every DNS plugin prepare relies on must be pinned.
func moduleArgs(pins map[string]string, dnsPlugins []string) ([]string, error) {
	for _, plugin := range append([]string{config.CorazaCaddyModule}, dnsPlugins...) {
		if pins[plugin] == "" {
			return nil, fmt.Errorf("%w: %s", errUnpinnedModule, plugin)
		}
	}

	modules := make([]string, 0, len(pins))
	for module := range pins {
		modules = append(modules, module)
	}

	slices.Sort(modules)

	args := make([]string, 0, argsPerModule*len(modules))
	for _, module := range modules {
		args = append(args, "--with", module+"@"+pins[module])
	}

	return args, nil
}

// caddyLicense returns Caddy's LICENSE (Apache-2.0), which must travel with
// the binary.
func caddyLicense(ctx context.Context, runCmd runner) ([]byte, error) {
	out, err := runCmd(ctx, nil, "go", "mod", "download", "-json", caddyModule+"@"+config.CaddyVersion)
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", caddyModule, err)
	}

	var module struct {
		Dir string `json:"Dir"`
	}

	err = json.Unmarshal(out, &module)
	if err != nil || module.Dir == "" {
		return nil, fmt.Errorf("%w: %q", errNoLicense, out)
	}

	license, err := os.ReadFile(filepath.Join(module.Dir, "LICENSE")) // #nosec G304 -- the Go module cache.
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errNoLicense, err)
	}

	return license, nil
}

// archBuild is one architecture's build: the xcaddy to run, its --with
// arguments and the LICENSE to pack.
type archBuild struct {
	arch     string
	xcaddy   string
	withArgs []string
	license  []byte
}

// buildArch builds Caddy for linux/arch with xcaddy and packs the archive.
func buildArch(ctx context.Context, spec buildSpec, job *archBuild, runCmd runner) error {
	tmp, err := os.MkdirTemp("", "caddybuild-*")
	if err != nil {
		return fmt.Errorf("temp dir: %w", err)
	}
	defer removeAll(tmp)

	binary := filepath.Join(tmp, "caddy")
	args := append([]string{"build", config.CaddyVersion, "--output", binary}, job.withArgs...)
	env := []string{"GOOS=linux", "GOARCH=" + job.arch, "CGO_ENABLED=0", "XCADDY_GO_BUILD_FLAGS=" + goBuildFlags}

	_, err = runCmd(ctx, env, job.xcaddy, args...)
	if err != nil {
		return fmt.Errorf("build caddy for linux/%s: %w", job.arch, err)
	}

	data, err := os.ReadFile(binary) // #nosec G304 -- the binary xcaddy just built in our temp dir.
	if err != nil {
		return fmt.Errorf("read built caddy: %w", err)
	}

	archive := filepath.Join(spec.out, updater.CaddyArchiveName(spec.version, job.arch))

	return writeArchive(archive, spec.mtime, []archiveEntry{
		{name: "caddy", mode: binPerm, data: data},
		{name: "LICENSE", mode: licensePerm, data: job.license},
	})
}

// archiveEntry is one file in a release archive.
type archiveEntry struct {
	name string
	mode int64
	data []byte
}

// writeArchive writes a reproducible tar.gz: fixed owner, the given mtime,
// no gzip name or time.
func writeArchive(path string, mtime time.Time, entries []archiveEntry) (err error) {
	file, err := os.Create(filepath.Clean(path))
	if err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}

	defer func() { err = errors.Join(err, file.Close()) }()

	gzWriter := gzip.NewWriter(file)
	tarWriter := tar.NewWriter(gzWriter)

	for _, entry := range entries {
		header := &tar.Header{
			Typeflag: tar.TypeReg, Name: entry.name, Mode: entry.mode, Size: int64(len(entry.data)),
			ModTime: mtime.UTC(), Uid: 0, Gid: 0, Uname: archiveOwner, Gname: archiveOwner, Format: tar.FormatPAX,
		}

		err = tarWriter.WriteHeader(header)
		if err != nil {
			return fmt.Errorf("write %s header: %w", entry.name, err)
		}

		_, err = tarWriter.Write(entry.data)
		if err != nil {
			return fmt.Errorf("write %s: %w", entry.name, err)
		}
	}

	err = errors.Join(tarWriter.Close(), gzWriter.Close())
	if err != nil {
		return fmt.Errorf("finish %s: %w", path, err)
	}

	return nil
}

// removeAll deletes a temp dir; a leftover one in the CI runner's temp dir
// is harmless.
func removeAll(dir string) {
	err := os.RemoveAll(dir)
	if err != nil {
		return
	}
}

// writeLine writes msg and a newline; a failed write to stderr has nowhere
// else to go.
func writeLine(w io.Writer, msg string) {
	_, err := fmt.Fprintln(w, msg)
	if err != nil {
		return
	}
}
