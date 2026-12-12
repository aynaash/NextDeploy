//go:build mage

// Package main is the magefile: the single source of truth for building,
// testing, and releasing NextDeploy. All targets are plain exported Go
// functions — no shell scripting beyond what sh.Run invokes.
//
// Install once:        go install github.com/magefile/mage@v1.17.2
// List targets:        mage -l
// Run a target:        mage buildCLI
// Verbose + args:      mage -v testPkg ./cli/internal/serverless
//
// golangci-lint lints this file too (run.build-tags in .golangci.yml).
package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/magefile/mage/mg"
	"github.com/magefile/mage/sh"
)

// ── constants ────────────────────────────────────────────────────────────────.

const (
	modulePath = "github.com/aynaash/nextdeploy/v3"
	binDir     = "bin"
	distDir    = "dist"
	cliPkg     = "./cli"
	daemonPkg  = "./daemon/cmd/nextdeployd"

	// dirPerm is for every directory a target creates (bin/, dist/, .bench/).
	dirPerm = 0o750
	// filePerm is for every file a target writes: coverage, checksums, profiles.
	filePerm = 0o600

	envGOOS   = "GOOS"
	envGOARCH = "GOARCH"
	envCGO    = "CGO_ENABLED"
	osLinux   = "linux"
	osDarwin  = "darwin"
	osWindows = "windows"
	archAMD64 = "amd64"
	archARM64 = "arm64"

	goTest       = "test"
	raceFlag     = "-race"
	runFlag      = "-run"
	coverAtomic  = "-covermode=atomic"
	coverOutFlag = "-coverprofile=coverage.out"
	coverOut     = "coverage.out"
)

// Pinned tool versions. CI pins the same ones (.github/workflows/*.yml), so a
// new tool release cannot change or break a run until someone bumps it here.
const (
	goimportsVersion   = "v0.54.0"
	govulncheckVersion = "v1.11.0"
	sccVersion         = "v3.7.0"
	airVersion         = "v1.67.5"
)

var (
	errGofmt          = errors.New("gofmt check failed")
	errLintVersion    = errors.New("wrong golangci-lint version")
	errTestsFailed    = errors.New("tests failed")
	errHookMissing    = errors.New(".githooks/pre-commit not found")
	errPprofStatus    = errors.New("pprof answered with an error status")
	errToolNotOnPath  = errors.New("installed but still not on PATH")
	errDogfoodMissing = errors.New("dogfood dir not found — set NEXTDEPLOY_DOGFOOD_DIR")
)

// ── helpers ──────────────────────────────────────────────────────────────────.

// commandName is cmd plus its first argument ("go test"), enough to say which
// command failed without repeating a long package list.
func commandName(cmd string, args []string) string {
	if len(args) == 0 {
		return cmd
	}

	return cmd + " " + args[0]
}

// run runs a command quietly (output shown only with mage -v).
func run(cmd string, args ...string) error {
	err := sh.Run(cmd, args...)
	if err != nil {
		return fmt.Errorf("%s: %w", commandName(cmd, args), err)
	}

	return nil
}

// runV runs a command with its output shown.
func runV(cmd string, args ...string) error {
	err := sh.RunV(cmd, args...)
	if err != nil {
		return fmt.Errorf("%s: %w", commandName(cmd, args), err)
	}

	return nil
}

// runWithV runs a command with extra environment and its output shown.
func runWithV(env map[string]string, cmd string, args ...string) error {
	err := sh.RunWithV(env, cmd, args...)
	if err != nil {
		return fmt.Errorf("%s: %w", commandName(cmd, args), err)
	}

	return nil
}

// output runs a command and returns its stdout.
func output(cmd string, args ...string) (string, error) {
	out, err := sh.Output(cmd, args...)
	if err != nil {
		return out, fmt.Errorf("%s: %w", commandName(cmd, args), err)
	}

	return out, nil
}

// mkdirAll creates dir and its parents with dirPerm.
func mkdirAll(dir string) error {
	err := os.MkdirAll(dir, dirPerm)
	if err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}

	return nil
}

// removeIfExists removes a file or directory tree; a missing path is not an
// error.
func removeIfExists(path string) error {
	err := os.RemoveAll(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove %s: %w", path, err)
	}

	return nil
}

// gitQuiet runs a git command with stderr discarded. Used for diagnostic
// lookups where an absent tag or dirty state isn't an error.
func gitQuiet(args ...string) string {
	//nolint:gosec // G204: the program is always git; every caller passes literal args, argv only.
	cmd := exec.CommandContext(context.Background(), "git", args...)
	cmd.Stderr = io.Discard

	out, err := cmd.Output()
	if err != nil {
		return ""
	}

	return strings.TrimSpace(string(out))
}

func version() string {
	if v := gitQuiet("describe", "--tags", "--exact-match"); v != "" {
		return v
	}

	if v := gitQuiet("describe", "--tags"); v != "" {
		return v
	}

	return "dev"
}

func commit() string {
	return gitQuiet("rev-parse", "--short", "HEAD")
}

func buildDate() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05Z")
}

func ldflags() string {
	return fmt.Sprintf(
		`-s -w -X %s/shared.Version=%s -X %s/shared.Commit=%s -X main.commit=%s -X main.date=%s`,
		modulePath, version(), modulePath, commit(), commit(), buildDate(),
	)
}

func goBuild(goos, goarch, out, pkg string) error {
	env := map[string]string{
		envGOOS:   goos,
		envGOARCH: goarch,
		envCGO:    "0",
	}

	return runWithV(env, "go", "build",
		"-trimpath",
		"-ldflags", ldflags(),
		"-o", out,
		pkg,
	)
}

func home() string {
	dir, err := os.UserHomeDir()
	if err != nil {
		return os.Getenv("HOME")
	}

	return dir
}

func devBinDir() string {
	return filepath.Join(home(), ".nextdeploy", "bin")
}

// testPkgs returns the set of Go packages under ./... excluding vendor and the
// test-serverless-app fixture.
func testPkgs() ([]string, error) {
	out, err := output("go", "list", "./...")
	if err != nil {
		return nil, err
	}

	var pkgs []string

	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}

		if strings.Contains(line, "/test-serverless-app/") || strings.Contains(line, "/vendor/") {
			continue
		}

		pkgs = append(pkgs, line)
	}

	return pkgs, nil
}

func goBinDir() string {
	dir, err := output("go", "env", "GOBIN")
	if err == nil && strings.TrimSpace(dir) == "" {
		dir, err = output("go", "env", "GOPATH")
		if err == nil && strings.TrimSpace(dir) != "" {
			dir = filepath.Join(strings.TrimSpace(dir), "bin")
		}
	}

	if err != nil || strings.TrimSpace(dir) == "" {
		dir = filepath.Join(home(), "go", "bin")
	}

	return strings.TrimSpace(dir)
}

func prependToPath(dir string) error {
	if dir == "" {
		return nil
	}

	pathSep := string(os.PathListSeparator)

	currentPath := os.Getenv("PATH")
	if strings.Contains(pathSep+currentPath+pathSep, pathSep+dir+pathSep) {
		return nil
	}

	err := os.Setenv("PATH", dir+pathSep+currentPath)
	if err != nil {
		return fmt.Errorf("add %s to PATH: %w", dir, err)
	}

	return nil
}

func ensureTool(name, installSpec string) error {
	// Ensure $GOBIN (or $GOPATH/bin) is on PATH before checking LookPath so
	// tools already installed by `go install` are found even when the user's
	// shell profile hasn't added ~/go/bin to PATH.
	dir := goBinDir()

	err := prependToPath(dir)
	if err != nil {
		return err
	}

	_, err = exec.LookPath(name)
	if err == nil {
		return nil
	}

	fmt.Printf("Installing %s...\n", name)

	err = run("go", "install", installSpec)
	if err != nil {
		return err
	}

	_, err = exec.LookPath(name)
	if err != nil {
		return fmt.Errorf("%s in %s: %w: %w", name, dir, errToolNotOnPath, err)
	}

	return nil
}

// ensureDevBinOnPath appends ~/.nextdeploy/bin to the user's ~/.bashrc or
// ~/.zshrc if not already present. Idempotent. Skips silently if the rc file
// can't be opened; a failed write is an error.
func ensureDevBinOnPath() (err error) {
	rcName := ".bashrc"
	if strings.Contains(os.Getenv("SHELL"), "zsh") {
		rcName = ".zshrc"
	}

	rcFile := filepath.Join(home(), rcName)

	data, readErr := os.ReadFile(filepath.Clean(rcFile))

	text := string(data)
	if readErr == nil && (strings.Contains(text, ".nextdeploy/bin") || strings.Contains(text, devBinDir())) {
		return nil
	}

	appender, openErr := os.OpenFile(filepath.Clean(rcFile), os.O_APPEND|os.O_CREATE|os.O_WRONLY, filePerm)
	if openErr != nil {
		return nil
	}

	defer func() {
		closeErr := appender.Close()
		if closeErr != nil && err == nil {
			err = fmt.Errorf("close %s: %w", rcFile, closeErr)
		}
	}()

	_, err = fmt.Fprintln(appender, `export PATH="$HOME/.nextdeploy/bin:$PATH"`)
	if err != nil {
		return fmt.Errorf("append to %s: %w", rcFile, err)
	}

	fmt.Printf("Added ~/.nextdeploy/bin to ~/%s — run 'source ~/%s' in other shells to pick it up.\n", rcName, rcName)

	return nil
}

// ── build targets ────────────────────────────────────────────────────────────.

// Clean removes local build artifacts (bin/, dist/, tmp/, coverage files).
func Clean() error {
	fmt.Println("Cleaning build artifacts...")

	paths := []string{
		binDir, distDir, "tmp", coverOut, "coverage.html",
		filepath.Join("assets", "lambda", "imgopt"),
		filepath.Join("assets", "lambda", "revalidator"),
	}

	errs := make([]error, 0, len(paths))
	for _, path := range paths {
		errs = append(errs, removeIfExists(path))
	}

	return errors.Join(errs...)
}

// CleanAll is Clean plus wiping ~/.nextdeploy/bin dev binaries.
func CleanAll() error {
	mg.Deps(Clean)

	err := errors.Join(
		removeIfExists(filepath.Join(devBinDir(), "nextdeploy")),
		removeIfExists(filepath.Join(devBinDir(), "nextdeployd")),
	)
	if err != nil {
		return err
	}

	fmt.Println("Dev binaries removed")

	return nil
}

// Deps downloads and verifies Go module dependencies.
func Deps() error {
	fmt.Println("Tidying dependencies...")

	err := run("go", "mod", "download")
	if err != nil {
		return err
	}

	return run("go", "mod", "verify")
}

// Build builds both the CLI and daemon for the current platform.
func Build() error {
	mg.Deps(BuildCLI, BuildDaemon)

	return nil
}

// BuildLambdas compiles the auxiliary AWS Lambda binaries (imgopt, revalidator)
// into assets/lambda/*/bootstrap for embedding into the CLI.
func BuildLambdas() error {
	lambdas := []struct {
		name string
		pkg  string
	}{
		{"imgopt", "./cmd/imgopt"},
		{"revalidator", "./cmd/revalidator"},
	}
	env := map[string]string{
		envGOOS:   osLinux,
		envGOARCH: archAMD64,
		envCGO:    "0",
	}

	for _, lambda := range lambdas {
		dir := filepath.Join("assets", "lambda", lambda.name)

		err := mkdirAll(dir)
		if err != nil {
			return err
		}

		out := filepath.Join(dir, "bootstrap")
		fmt.Printf("Building Lambda %s -> %s\n", lambda.name, out)

		err = runWithV(env, "go", "build", "-trimpath", "-ldflags", "-s -w", "-o", out, lambda.pkg)
		if err != nil {
			return fmt.Errorf("failed building %s lambda: %w", lambda.name, err)
		}
	}

	return nil
}

// BuildCLI builds the nextdeploy CLI binary into ./bin/.
func BuildCLI() error {
	err := mkdirAll(binDir)
	if err != nil {
		return err
	}

	out := filepath.Join(binDir, "nextdeploy")
	fmt.Printf("Building CLI -> %s (v=%s)\n", out, version())

	return goBuild(runtime.GOOS, runtime.GOARCH, out, cliPkg)
}

// BuildCLIDev builds the CLI directly into ~/.nextdeploy/bin for local dev.
func BuildCLIDev() error {
	dst := devBinDir()

	err := mkdirAll(dst)
	if err != nil {
		return err
	}

	out := filepath.Join(dst, "nextdeploy")
	fmt.Printf("Building CLI (dev) -> %s\n", out)

	err = goBuild(runtime.GOOS, runtime.GOARCH, out, cliPkg)
	if err != nil {
		return err
	}

	return ensureDevBinOnPath()
}

// BuildDaemon builds the nextdeployd daemon binary (Linux only).
func BuildDaemon() error {
	err := mkdirAll(binDir)
	if err != nil {
		return err
	}

	out := filepath.Join(binDir, "nextdeployd")
	goarch := runtime.GOARCH

	if runtime.GOOS != osLinux {
		fmt.Println("Daemon only supports Linux — cross-compiling for linux/amd64")

		goarch = archAMD64
	}

	fmt.Printf("Building Daemon -> %s (v=%s)\n", out, version())

	return goBuild(osLinux, goarch, out, daemonPkg)
}

// BuildDaemonDev builds the daemon into ~/.nextdeploy/bin for local dev.
func BuildDaemonDev() error {
	dst := devBinDir()

	err := mkdirAll(dst)
	if err != nil {
		return err
	}

	out := filepath.Join(dst, "nextdeployd")
	fmt.Printf("Building Daemon (dev) -> %s\n", out)

	return goBuild(runtime.GOOS, runtime.GOARCH, out, daemonPkg)
}

// platform is one GOOS/GOARCH pair to cross-compile for.
type platform struct{ goos, goarch string }

// buildPlatforms builds pkg for every platform into dist/<prefix>-<os>-<arch>
// and writes a .sha256 next to each binary.
func buildPlatforms(prefix, pkg string, platforms []platform) error {
	err := mkdirAll(distDir)
	if err != nil {
		return err
	}

	for _, target := range platforms {
		name := fmt.Sprintf("%s-%s-%s", prefix, target.goos, target.goarch)
		if target.goos == osWindows {
			name += ".exe"
		}

		out := filepath.Join(distDir, name)
		fmt.Printf("  -> %s\n", name)

		err = goBuild(target.goos, target.goarch, out, pkg)
		if err != nil {
			return fmt.Errorf("failed %s/%s: %w", target.goos, target.goarch, err)
		}

		err = sha256File(out)
		if err != nil {
			return err
		}
	}

	return nil
}

// CrossBuildCLI cross-compiles the CLI for all supported platforms into dist/.
func CrossBuildCLI() error {
	mg.Deps(BuildLambdas)

	err := buildPlatforms("nextdeploy", cliPkg, []platform{
		{osLinux, archAMD64},
		{osLinux, archARM64},
		{osDarwin, archAMD64},
		{osDarwin, archARM64},
		{osWindows, archAMD64},
	})
	if err != nil {
		return err
	}

	fmt.Println("CLI cross-compilation complete")

	return nil
}

// CrossBuildDaemon cross-compiles the daemon for supported Linux platforms.
func CrossBuildDaemon() error {
	err := buildPlatforms("nextdeployd", daemonPkg, []platform{
		{osLinux, archAMD64}, {osLinux, archARM64},
	})
	if err != nil {
		return err
	}

	fmt.Println("Daemon cross-compilation complete")

	return nil
}

// CrossBuild cross-compiles both CLI and daemon for all supported platforms.
func CrossBuild() error {
	mg.Deps(CrossBuildCLI, CrossBuildDaemon)

	return nil
}

// BuildAll runs local Build + full CrossBuild.
func BuildAll() error {
	mg.SerialDeps(Build, CrossBuild)

	return nil
}

// ── generated files ──────────────────────────────────────────────────────────.

// Schema regenerates nextdeploy.schema.json from the config types in
// shared/config (tools/schemagen). Run it after changing a config key, its
// comment, or tools/schemagen/overrides.go, and commit the result; the
// TestSchemaUpToDate test fails until you do. Usage: mage schema.
func Schema() error {
	return runV("go", "generate", "./shared/config")
}

// ── format / lint / security ─────────────────────────────────────────────────.

// Fmt formats all Go files with gofmt -s and goimports.
func Fmt() error {
	fmt.Println("Formatting Go files...")

	err := run("gofmt", "-s", "-w", ".")
	if err != nil {
		return err
	}

	err = ensureTool("goimports", "golang.org/x/tools/cmd/goimports@"+goimportsVersion)
	if err != nil {
		return err
	}

	return run("goimports", "-w", ".")
}

// FmtCheck fails if any Go file needs reformatting (CI-friendly).
func FmtCheck() error {
	out, err := output("gofmt", "-s", "-l", ".")
	if err != nil {
		return err
	}

	var bad []string

	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "vendor/") {
			continue
		}

		bad = append(bad, line)
	}

	if len(bad) > 0 {
		fmt.Println("Files need formatting:")

		for _, file := range bad {
			fmt.Println("  ", file)
		}

		return fmt.Errorf("%w: %d files need formatting", errGofmt, len(bad))
	}

	fmt.Println("Formatting OK")

	return nil
}

// golangciLintVersion must match GOLANGCI_LINT_VERSION in ci.yml.
const golangciLintVersion = "v2.15.0"

// golangciLintSpec is the `go install` spec for the pinned golangci-lint.
const golangciLintSpec = "github.com/golangci/golangci-lint/v2/cmd/golangci-lint@" + golangciLintVersion

// Lint runs golangci-lint (installing it if missing). The version is pinned to
// match GOLANGCI_LINT_VERSION in .github/workflows/ci.yml. .golangci.yml uses
// `default: all`, so a different version would turn on different linters.
func Lint() error {
	err := ensureTool("golangci-lint", golangciLintSpec)
	if err != nil {
		return err
	}

	return runV("golangci-lint", "run", "--timeout=5m")
}

// lintJSON lints the whole module the way CI does and writes lint.json for
// tools/lintratchet. It always lints as linux/amd64: some files are
// OS-specific (shared/crypto_unix.go vs crypto_windows.go, //go:build files),
// so a Mac would otherwise lint a different set of files than CI.
//
// --issues-exit-code=0 makes findings exit 0, so any non-zero exit is a real
// failure (bad config, lock, crash) and is returned as an error, never read
// as "zero findings". lintratchet separately refuses a run that type-check
// errors cut short, which golangci-lint reports with exit 0.
func lintJSON() error {
	err := ensureTool("golangci-lint", golangciLintSpec)
	if err != nil {
		return err
	}

	ver, err := output("golangci-lint", "version")
	if err != nil {
		return err
	}

	if !strings.Contains(ver, strings.TrimPrefix(golangciLintVersion, "v")+" ") {
		return fmt.Errorf("%w: the lint ratchet needs %s (the baseline is counted with it), found: %s\n"+
			"install it with: go install %s",
			errLintVersion, golangciLintVersion, ver, golangciLintSpec)
	}

	// Never read a previous run's output.
	err = removeIfExists("lint.json")
	if err != nil {
		return err
	}

	fmt.Println("==> Linting (linux/amd64)...")

	env := map[string]string{envGOOS: osLinux, envGOARCH: archAMD64}

	err = runWithV(env, "golangci-lint", "run", "--allow-parallel-runners",
		"--issues-exit-code=0", "--output.json.path=lint.json", "--output.text.path=/dev/null", "./...")
	if err != nil {
		return fmt.Errorf("golangci-lint failed, so there are no counts to check (this is not zero findings): %w", err)
	}

	return nil
}

// LintRatchet is the lint backlog gate CI runs. It fails when any (package,
// linter) pair has more findings than .lint-baseline.json, or fewer findings
// that the baseline has not been lowered to (run `mage lintBump`).
// Usage: mage lintRatchet.
func LintRatchet() error {
	err := lintJSON()
	if err != nil {
		return err
	}

	return runV("go", "run", "./tools/lintratchet", "check")
}

// LintBump lowers .lint-baseline.json to the current counts (never raises
// them). Run after fixing findings and commit the file. Usage: mage lintBump.
func LintBump() error {
	err := lintJSON()
	if err != nil {
		return err
	}

	return runV("go", "run", "./tools/lintratchet", "bump")
}

// LintRecord overwrites .lint-baseline.json with the current counts, raising
// them if needed. Only for a golangci-lint upgrade or a .golangci.yml change;
// never to make a failing lintRatchet pass. Usage: mage lintRecord.
func LintRecord() error {
	err := lintJSON()
	if err != nil {
		return err
	}

	return runV("go", "run", "./tools/lintratchet", "record")
}

// SecurityScan runs the Go checks of the Security workflow: gosec, through
// golangci-lint so each reviewed //nolint:gosec exception is honored the same
// way CI's lint job honors it, then govulncheck.
func SecurityScan() error {
	err := ensureTool("golangci-lint", golangciLintSpec)
	if err != nil {
		return err
	}

	err = runV("golangci-lint", "run", "--enable-only", "gosec", "./...")
	if err != nil {
		return err
	}

	err = ensureTool("govulncheck", "golang.org/x/vuln/cmd/govulncheck@"+govulncheckVersion)
	if err != nil {
		return err
	}

	return runV("govulncheck", "./...")
}

// ── tests ────────────────────────────────────────────────────────────────────.

// Test is an alias for TestUnit.
func Test() error { return TestUnit() }

// TestUnit runs the Go unit tests (skips integration build tag). The JS
// runtime tests, bridge.test.js included, run in `mage jsCheck` and CI's
// "JS Runtime" job on the pinned Node.
func TestUnit() error {
	pkgs, err := testPkgs()
	if err != nil {
		return err
	}

	fmt.Println("Running unit tests...")

	return runV("go", slices.Concat([]string{goTest, raceFlag}, pkgs)...)
}

// TestBridge runs the Lambda bridge.js tests on the Node version in .nvmrc.
func TestBridge() error {
	fmt.Println("Running bridge.js tests...")

	node, prefix, err := pinnedNode()
	if err != nil {
		return err
	}

	return runV(node, slices.Concat(prefix, []string{"--test", "internal/packaging/runtime/bridge.test.js"})...)
}

// JS runtime targets: tests, coverage and kumo suites on the pinned Node.

// nodeBin is the Node executable name on PATH.
const nodeBin = "node"

// runSubcommand is `npm run` / `go run`: run a package.json script or a Go
// command.
const runSubcommand = "run"

// errJSChecks reports that one or more `mage jsCheck` steps failed.
var errJSChecks = errors.New("JS checks failed")

// pinnedNode returns how to run the Node version in .nvmrc: plain `node` when
// that is what PATH has, else `npx -y node@<version>`, which fetches the
// exact version once. CI's "JS Runtime" job uses the same .nvmrc, so local
// runs and CI agree (lesson 7 of md/learning/js-strict-zero/KICKOFF.md).
func pinnedNode() (cmd string, prefix []string, err error) {
	data, err := os.ReadFile(".nvmrc")
	if err != nil {
		return "", nil, fmt.Errorf("read .nvmrc: %w", err)
	}

	want := strings.TrimSpace(string(data))

	have, err := sh.Output(nodeBin, "--version")
	if err == nil && strings.TrimPrefix(strings.TrimSpace(have), "v") == want {
		return nodeBin, nil, nil
	}

	fmt.Printf("==> node on PATH is %q, .nvmrc wants %s: using npx -y node@%s\n", strings.TrimSpace(have), want, want)

	return "npx", []string{"-y", "node@" + want}, nil
}

// pinnedNpm returns how to run npm under the pinned Node: npm's own CLI script
// run by that Node, so every npm script and its children see the same version.
func pinnedNpm() (cmd string, prefix []string, err error) {
	node, nodePrefix, err := pinnedNode()
	if err != nil {
		return "", nil, err
	}

	if node == nodeBin {
		return "npm", nil, nil
	}

	npmPath, err := exec.LookPath("npm")
	if err != nil {
		return "", nil, fmt.Errorf("npm not found on PATH: %w", err)
	}

	return node, slices.Concat(nodePrefix, []string{npmPath}), nil
}

// JSCheck runs the steps of CI's "JS Runtime" job, in the same order and on
// the same Node: npm ci, lint, typecheck, lint/type ratchet, unit tests,
// workerd tests, coverage ratchet, then the kumo suites (testKumo). Every step
// runs even if an earlier one fails, and all failures are reported at the end.
// Usage: mage jsCheck.
func JSCheck() error {
	npm, prefix, err := pinnedNpm()
	if err != nil {
		return err
	}

	// npm ci and npm test are npm commands; the rest are package.json scripts.
	steps := []string{"ci", "lint", "typecheck", "ratchet", goTest, "test:workerd", "coverage:ratchet"}

	var failed []string

	for _, step := range steps {
		args := []string{step}
		if step != "ci" && step != goTest {
			args = []string{runSubcommand, step}
		}

		name := "npm " + strings.Join(args, " ")
		fmt.Println("==> " + name)

		stepErr := runV(npm, slices.Concat(prefix, args)...)
		if stepErr != nil {
			failed = append(failed, name)
		}
	}

	fmt.Println("==> mage testKumo")

	kumoErr := TestKumo()
	if kumoErr != nil {
		failed = append(failed, "mage testKumo")
	}

	if len(failed) > 0 {
		return fmt.Errorf("%w: %s", errJSChecks, strings.Join(failed, ", "))
	}

	fmt.Println("==> JS checks passed")

	return nil
}

// TestKumo starts kumo (a local AWS emulator, github.com/sivchari/kumo) once,
// runs the Go tests tagged `kumo` and the JS *.kumo.test.* suites against it,
// and always stops it. With KUMO_ENDPOINT already set (CI's service container)
// it uses that kumo instead. Go kumo tests must have "Kumo" in their name.
// Usage: mage testKumo.
func TestKumo() error {
	node, prefix, err := pinnedNode()
	if err != nil {
		return err
	}

	return runV(node, slices.Concat(prefix, []string{
		"tools/kumo/kumo.mjs",
		"--", "go", goTest, "-tags=kumo", "-count=1", runFlag, "Kumo", "./cli/...", "./internal/...",
		"--", nodeBin, "tools/jstest/jstest.mjs", "kumo",
	})...)
}

// Sim runs the multi-server simulator (test/sim, build tag `sim`): the real
// CLI and daemon against Docker VPS nodes, a Cloudflare stand-in and an
// attacker, with simulated browser tabs counting what visitors see. It needs
// Docker (colima works) and network access for npm.
// Usage: mage sim S3 | mage sim proof | mage sim all.
// Metrics JSON lands in test/sim/out; SIM_KEEP=1 keeps a failed run's containers.
func Sim(scenario string) error {
	pattern, err := simRunPattern(scenario)
	if err != nil {
		return err
	}

	start := time.Now()
	err = sh.RunV("go", "test", "-tags=sim", "-count=1", "-v", "-timeout=120m", "-run", pattern, "./test/sim/")

	fmt.Printf("==> mage sim %s took %s\n", scenario, time.Since(start).Round(time.Second))

	if err != nil {
		return fmt.Errorf("sim %s: %w", scenario, err)
	}

	return nil
}

var errUnknownScenario = errors.New("unknown scenario: want S<n>, proof, harness or all")

// simRunPattern maps a scenario name to a go test -run pattern. Scenario
// tests are named TestS<n>_..., the broken-deploy check TestProof_...
func simRunPattern(scenario string) (string, error) {
	name := strings.ToLower(strings.TrimSpace(scenario))

	switch {
	case name == "all":
		return `^Test(S[0-9]+|Proof|Harness|Unit)_`, nil
	case name == "proof", name == "harness":
		return "^Test" + strings.ToUpper(name[:1]) + name[1:] + "_", nil
	case len(name) > 1 && name[0] == 's' && strings.Trim(name[1:], "0123456789") == "":
		return "^TestS" + name[1:] + "_", nil
	default:
		return "", fmt.Errorf("%w: %q", errUnknownScenario, scenario)
	}
}

// EvalSelfcheck checks every agent-eval scenario fails as written and passes
// with its reference fix, and runs the grader's unit tests. No API cost.
func EvalSelfcheck() error {
	err := runV("python3", "-m", "unittest", "discover", "-s", "evals")
	if err != nil {
		return err
	}

	return runV("python3", "-I", "evals/run.py", "selfcheck")
}

// EvalFixtures regenerates shared/nextbuild/testdata/build-errors from the
// eval scenarios (run after upgrading Next.js), then re-runs the parser tests.
func EvalFixtures() error {
	err := runV("python3", "-I", "evals/run.py", "fixtures")
	if err != nil {
		return err
	}

	return runV("go", goTest, "./shared/nextbuild/")
}

// EvalAgent runs Claude Code on every scenario and variant and grades it.
// Costs API credits (capped per run). Pass extra flags with EVAL_ARGS, e.g.
// EVAL_ARGS="--variants skill --repeat 3 --isolated" mage evalAgent.
func EvalAgent() error {
	args := []string{"-I", "evals/run.py", "agent"}
	if extra := strings.TrimSpace(os.Getenv("EVAL_ARGS")); extra != "" {
		args = append(args, strings.Fields(extra)...)
	}

	return runV("python3", args...)
}

// TestCover runs tests per-package to produce coverage.out (works around the
// go1.25 covdata issue where a single -coverprofile across ./... corrupts).
// Every package runs even if an earlier one fails; the coverage summary is
// printed either way, and any failing package fails the target.
func TestCover() (err error) {
	pkgs, err := testPkgs()
	if err != nil {
		return err
	}

	// Per-package profiles go to a temp dir, never the repo root, and a fresh
	// file each, so a package that writes no profile cannot reuse the last one.
	tmpDir, err := os.MkdirTemp("", "nextdeploy-cover-")
	if err != nil {
		return fmt.Errorf("create coverage temp dir: %w", err)
	}

	defer func() {
		err = errors.Join(err, removeIfExists(tmpDir))
	}()

	merged := []string{"mode: atomic"}

	var failed []string

	for i, pkg := range pkgs {
		profile := filepath.Join(tmpDir, strconv.Itoa(i)+".out")

		testErr := runV("go", goTest, raceFlag, coverAtomic, "-coverprofile="+profile, pkg)
		if testErr != nil {
			fmt.Fprintf(os.Stderr, "FAIL %s: %v\n", pkg, testErr)

			failed = append(failed, pkg)
		}

		lines, readErr := profileLines(profile)
		if readErr != nil {
			return readErr
		}

		merged = append(merged, lines...)
	}

	err = os.WriteFile(coverOut, []byte(strings.Join(merged, "\n")+"\n"), filePerm)
	if err != nil {
		return fmt.Errorf("write %s: %w", coverOut, err)
	}

	err = runV("go", "tool", "cover", "-func="+coverOut)
	if err != nil {
		return err
	}

	if len(failed) > 0 {
		return fmt.Errorf("%w in %d package(s): %s", errTestsFailed, len(failed), strings.Join(failed, ", "))
	}

	return nil
}

// profileLines returns the coverage blocks of one profile, without its
// "mode:" header. A missing profile (the package failed to build) has none.
func profileLines(profile string) ([]string, error) {
	file, err := os.Open(filepath.Clean(profile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, fmt.Errorf("open %s: %w", profile, err)
	}

	defer func() {
		// Read-only: a failed close loses nothing.
		closeErr := file.Close()
		if closeErr != nil {
			fmt.Fprintf(os.Stderr, "close %s: %v\n", profile, closeErr)
		}
	}()

	var lines []string

	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "mode:") {
			continue
		}

		lines = append(lines, line)
	}

	err = scanner.Err()
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", profile, err)
	}

	return lines, nil
}

// coverProfile runs the unit tests once and writes coverage.out.
func coverProfile() error {
	pkgs, err := testPkgs()
	if err != nil {
		return err
	}

	fmt.Println("==> Measuring coverage...")

	return run("go", slices.Concat([]string{goTest, coverAtomic, coverOutFlag}, pkgs)...)
}

// coverBase is the ref new functions are measured against (COVER_BASE, default
// origin/main).
func coverBase() string {
	if base := os.Getenv("COVER_BASE"); base != "" {
		return base
	}

	return "origin/main"
}

// CoverRatchet is the coverage gate CI runs. It fails when any package (or the
// total) loses coverage, when coverage has risen past .coverage-baseline.json
// without the baseline being raised, or when a function added since COVER_BASE
// (default origin/main) is run by no test. Usage: mage coverRatchet.
func CoverRatchet() error {
	err := coverProfile()
	if err != nil {
		return err
	}

	checkErr := runV("go", runSubcommand, "./tools/covratchet", "check")
	newErr := runV("go", runSubcommand, "./tools/covratchet", "newfuncs", "-base", coverBase())

	if checkErr != nil {
		return checkErr
	}

	return newErr
}

// CoverBump raises .coverage-baseline.json to current coverage (never lowers
// it). Run after adding tests and commit the file. Usage: mage coverBump.
func CoverBump() error {
	err := coverProfile()
	if err != nil {
		return err
	}

	return runV("go", runSubcommand, "./tools/covratchet", "bump")
}

// ScaffoldTests drops a skipped test stub into every package lacking tests.
func ScaffoldTests() error {
	return runV("bash", "scripts/scaffold-tests.sh")
}

// TestIntegration runs tests with the integration build tag (needs AWS creds).
func TestIntegration() error {
	pkgs, err := testPkgs()
	if err != nil {
		return err
	}

	fmt.Println("Running integration tests...")

	return runV("go", slices.Concat([]string{goTest, raceFlag, "-tags=integration", "-timeout=10m"}, pkgs)...)
}

// TestVerbose runs unit tests with verbose output and coverage.
func TestVerbose() error {
	pkgs, err := testPkgs()
	if err != nil {
		return err
	}

	return runV("go", slices.Concat([]string{goTest, raceFlag, "-v", coverOutFlag, coverAtomic}, pkgs)...)
}

// TestPkg runs tests for a single package. Usage: mage testPkg ./cli/internal/serverless.
func TestPkg(pkg string) error {
	return runV("go", goTest, raceFlag, "-v", pkg)
}

// Coverage runs full test suite with coverage and opens the HTML report path.
func Coverage() error {
	err := runV("go", goTest, raceFlag, coverOutFlag, coverAtomic, "./...")
	if err != nil {
		return err
	}

	err = run("go", "tool", "cover", "-html="+coverOut, "-o", "coverage.html")
	if err != nil {
		return err
	}

	fmt.Println("Coverage report: coverage.html")

	return runV("bash", "-c", "go tool cover -func=coverage.out | tail -1")
}

// ── bench / stats ────────────────────────────────────────────────────────────.

// Benchmarks, profiles and fuzzing. Results go to .bench/ (gitignored).
// Tunables come from the environment so the targets keep simple signatures:
//
//	BENCH        -bench regexp           (default ".")
//	BENCH_COUNT  -count, runs per bench  (default 6, what benchstat needs)
//	BENCH_TIME   -benchtime              (default 1s)
//	BENCH_PKGS   packages, space-separated (default ./...)

const (
	benchDir = ".bench"
	// benchstatVersion pins golang.org/x/perf's benchstat. Bump it on purpose.
	benchstatVersion = "v0.0.0-20261209194708-331cfee220ce"
	// pprofReadyTimeout bounds the wait for `go tool pprof -http` to listen.
	pprofReadyTimeout = 60 * time.Second
	// pprofRequestTimeout bounds one request to the pprof web UI.
	pprofRequestTimeout = 5 * time.Second
	// pprofPollInterval is the pause between tries while pprof starts.
	pprofPollInterval = 250 * time.Millisecond
	benchFlag         = "-bench"
	noTests           = "^$"
)

var errBenchNotFound = errors.New("no such benchmark or fuzz target")

// benchEnv returns the environment value of key, or def when unset.
func benchEnv(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}

	return def
}

// benchArgs are the `go test` arguments every benchmark run shares.
func benchArgs() []string {
	return slices.Concat([]string{
		goTest, runFlag, noTests,
		benchFlag, benchEnv("BENCH", "."),
		"-benchmem",
		"-count", benchEnv("BENCH_COUNT", "6"),
		"-benchtime", benchEnv("BENCH_TIME", "1s"),
	}, strings.Fields(benchEnv("BENCH_PKGS", "./...")))
}

// runBenchTo runs the benchmarks in dir, streaming the output to the
// terminal and to outFile. A failing benchmark fails the run.
func runBenchTo(dir, outFile string) (err error) {
	err = mkdirAll(filepath.Dir(outFile))
	if err != nil {
		return err
	}

	out, err := os.Create(filepath.Clean(outFile))
	if err != nil {
		return fmt.Errorf("create %s: %w", outFile, err)
	}

	defer func() {
		closeErr := out.Close()
		if closeErr != nil && err == nil {
			err = fmt.Errorf("close %s: %w", outFile, closeErr)
		}
	}()

	//nolint:gosec // G204: the program is always go; BENCH_* env vars are the developer's own input, argv only.
	cmd := exec.CommandContext(context.Background(), "go", benchArgs()...)
	cmd.Dir = dir
	cmd.Stdout = io.MultiWriter(os.Stdout, out)
	cmd.Stderr = io.MultiWriter(os.Stderr, out)

	err = cmd.Run()
	if err != nil {
		return fmt.Errorf("benchmarks failed in %s (full output in %s): %w", dir, outFile, err)
	}

	return nil
}

// Bench runs every benchmark BENCH_COUNT times and saves the results to
// .bench/<time>.txt and .bench/latest.txt, ready for benchstat. Any failure
// fails the target.
func Bench() error {
	stamp := filepath.Join(benchDir, time.Now().Format("20060102-150405")+".txt")

	err := runBenchTo(".", stamp)
	if err != nil {
		return err
	}

	err = copyFile(stamp, filepath.Join(benchDir, "latest.txt"))
	if err != nil {
		return err
	}

	fmt.Printf("\nResults: %s (and %s/latest.txt)\nSummary: go run golang.org/x/perf/cmd/benchstat@%s %s\n",
		stamp, benchDir, benchstatVersion, stamp)

	return nil
}

// BenchCompare runs the benchmarks at baseRef (in a temporary git worktree)
// and at the working tree, then prints a benchstat comparison. Usage:
// mage benchCompare origin/main. Benchmarks that only exist on one side are
// listed without a delta.
func BenchCompare(baseRef string) (err error) {
	abs, err := filepath.Abs(benchDir)
	if err != nil {
		return fmt.Errorf("resolve %s: %w", benchDir, err)
	}

	tmp, err := os.MkdirTemp("", "nextdeploy-bench-base-")
	if err != nil {
		return fmt.Errorf("create temp dir: %w", err)
	}

	worktree := filepath.Join(tmp, "base")

	err = runV("git", "worktree", "add", "--detach", worktree, baseRef)
	if err != nil {
		return fmt.Errorf("create worktree at %s: %w", baseRef, err)
	}

	defer func() {
		rmErr := run("git", "worktree", "remove", "--force", worktree)
		if rmErr != nil {
			fmt.Fprintf(os.Stderr, "remove worktree %s: %v\n", worktree, rmErr)
		}

		err = errors.Join(err, removeIfExists(tmp))
	}()

	base := filepath.Join(abs, "base.txt")
	head := filepath.Join(abs, "head.txt")

	fmt.Printf("── benchmarks at %s ──\n", baseRef)

	err = runBenchTo(worktree, base)
	if err != nil {
		return err
	}

	fmt.Println("── benchmarks at the working tree ──")

	err = runBenchTo(".", head)
	if err != nil {
		return err
	}

	return benchstat(base, head)
}

// benchstat prints the benchstat comparison of the given result files.
func benchstat(files ...string) error {
	tool := "golang.org/x/perf/cmd/benchstat@" + benchstatVersion

	return runV("go", slices.Concat([]string{runSubcommand, tool}, files)...)
}

// Profile runs one benchmark with the CPU and memory profilers and writes
// .bench/cpu.pprof, .bench/mem.pprof and a self-contained flame graph,
// .bench/cpu-flamegraph.html. Usage: mage profile BenchmarkCreateTarball
// (a sub-benchmark works too: BenchmarkUploadFile/latency=20ms/inflight=64).
func Profile(name string) error {
	top, sub, _ := strings.Cut(name, "/")

	pkg, err := findTestFunc(top)
	if err != nil {
		return err
	}

	pattern := "^" + top + "$"
	if sub != "" {
		pattern += "/" + sub
	}

	err = mkdirAll(benchDir)
	if err != nil {
		return err
	}

	cpu := filepath.Join(benchDir, "cpu.pprof")
	mem := filepath.Join(benchDir, "mem.pprof")

	err = runV("go", goTest, runFlag, noTests, benchFlag, pattern, "-benchmem",
		"-benchtime", benchEnv("BENCH_TIME", "3s"),
		"-cpuprofile", cpu, "-memprofile", mem,
		"-o", filepath.Join(benchDir, "profiled.test"), pkg)
	if err != nil {
		return err
	}

	html := filepath.Join(benchDir, "cpu-flamegraph.html")

	err = exportFlameGraph(cpu, html)
	if err != nil {
		fmt.Fprintf(os.Stderr, "flame graph export skipped: %v\n", err)
	} else {
		fmt.Printf("Flame graph (self-contained): %s\n", html)
	}

	fmt.Printf("\nProfiles: %s, %s\n", cpu, mem)
	fmt.Printf("Flame graph: go tool pprof -http=:8080 %s   then View > Flame Graph\n", cpu)
	fmt.Printf("Allocations: go tool pprof -http=:8080 -sample_index=alloc_space %s\n", mem)
	fmt.Printf("Top functions: go tool pprof -top -cum %s\n", cpu)

	return nil
}

// freeLocalAddr returns a 127.0.0.1 address no one is listening on right now.
func freeLocalAddr(ctx context.Context) (string, error) {
	var config net.ListenConfig

	listener, err := config.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return "", fmt.Errorf("find a free port: %w", err)
	}

	addr := listener.Addr().String()

	err = listener.Close()
	if err != nil {
		return "", fmt.Errorf("release port %s: %w", addr, err)
	}

	return addr, nil
}

// stopProcess kills a child started with cmd.Start and reaps it. The exit
// error Wait returns for the kill is expected; anything else is reported.
func stopProcess(cmd *exec.Cmd) {
	killErr := cmd.Process.Kill()
	if killErr != nil && !errors.Is(killErr, os.ErrProcessDone) {
		fmt.Fprintf(os.Stderr, "kill %s: %v\n", cmd.Path, killErr)
	}

	var exitErr *exec.ExitError

	waitErr := cmd.Wait()
	if waitErr != nil && !errors.As(waitErr, &exitErr) {
		fmt.Fprintf(os.Stderr, "wait for %s: %v\n", cmd.Path, waitErr)
	}
}

// fetchPage GETs url and returns the body of a 200 response.
func fetchPage(ctx context.Context, client *http.Client, url string) (body []byte, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GET %s: %w", url, err)
	}

	defer func() {
		closeErr := resp.Body.Close()
		if closeErr != nil && err == nil {
			err = fmt.Errorf("close body: %w", closeErr)
		}
	}()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: %s", errPprofStatus, resp.Status)
	}

	body, err = io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", url, err)
	}

	return body, nil
}

// exportFlameGraph saves pprof's flame graph page as one HTML file. The page
// inlines its scripts and data, so it opens with no server and no graphviz.
func exportFlameGraph(profile, out string) error {
	ctx := context.Background()

	addr, err := freeLocalAddr(ctx)
	if err != nil {
		return err
	}

	// Run the pprof binary itself: `go tool pprof` would start it as a
	// child that killing `go` leaves running. Stdout and stderr stay nil
	// (/dev/null), so Wait never blocks on a pipe.
	pprofBin, err := output("go", "tool", "-n", "pprof")
	if err != nil {
		return err
	}

	//nolint:gosec // G204: the pprof binary `go tool -n` names, argv only, no shell.
	cmd := exec.CommandContext(ctx, strings.TrimSpace(pprofBin), "-http="+addr, "-no_browser", profile)

	err = cmd.Start()
	if err != nil {
		return fmt.Errorf("start pprof: %w", err)
	}

	defer stopProcess(cmd)

	client := &http.Client{Timeout: pprofRequestTimeout}
	deadline := time.Now().Add(pprofReadyTimeout)

	for {
		body, getErr := fetchPage(ctx, client, "http://"+addr+"/ui/flamegraph")
		if getErr == nil {
			return writeFile(out, body)
		}

		if errors.Is(getErr, errPprofStatus) {
			return getErr
		}

		if time.Now().After(deadline) {
			return fmt.Errorf("pprof did not start: %w", getErr)
		}

		time.Sleep(pprofPollInterval)
	}
}

// Fuzz runs one fuzz target for a while. Usage: mage fuzz FuzzParseSince 2m.
// New failing inputs land in the package's testdata/fuzz/<target>/; commit
// them with the fix so they run as regression seeds in every `go test`.
func Fuzz(target, duration string) error {
	pkg, err := findTestFunc(target)
	if err != nil {
		return err
	}

	return runV("go", goTest, runFlag, noTests, "-fuzz", "^"+target+"$", "-fuzztime", duration, pkg)
}

// findTestFunc returns the package directory (./path) of the test file that
// declares func name, searching the *_test.go files git tracks or would
// track (untracked but not ignored).
func findTestFunc(name string) (string, error) {
	files, err := output("git", "ls-files", "--cached", "--others", "--exclude-standard", "*_test.go")
	if err != nil {
		return "", err
	}

	needle := "func " + name + "("

	for file := range strings.SplitSeq(files, "\n") {
		file = strings.TrimSpace(file)
		if file == "" {
			continue
		}

		data, readErr := os.ReadFile(filepath.Clean(file))
		if readErr != nil {
			continue
		}

		if strings.Contains(string(data), needle) {
			return "./" + filepath.ToSlash(filepath.Dir(file)), nil
		}
	}

	return "", fmt.Errorf("%w: %s", errBenchNotFound, name)
}

// writeFile writes data to path with filePerm.
func writeFile(path string, data []byte) error {
	//nolint:gosec // G703: paths are built by the targets (.bench/, dist/), not taken from a request.
	err := os.WriteFile(filepath.Clean(path), data, filePerm)
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}

	return nil
}

// copyFile copies src to dst.
func copyFile(src, dst string) error {
	data, err := os.ReadFile(filepath.Clean(src))
	if err != nil {
		return fmt.Errorf("read %s: %w", src, err)
	}

	return writeFile(dst, data)
}

// BenchStartup measures CLI startup time and compares against vercel/sst/wrangler.
func BenchStartup() error {
	mg.Deps(BuildCLI)

	return runV("./scripts/bench-startup.sh")
}

// Loc prints lines-of-code stats (requires scc).
func Loc() error {
	err := ensureTool("scc", "github.com/boyter/scc/v3@"+sccVersion)
	if err != nil {
		return err
	}

	return runV("scc", "--format", "wide", "--exclude-dir", "vendor,test-serverless-app,.next")
}

// Stats is an alias for Loc.
func Stats() error { return Loc() }

// ── meta workflows ───────────────────────────────────────────────────────────.

// Quality runs the full quality suite: lint + security + coverage + LOC.
func Quality() {
	mg.SerialDeps(Lint, SecurityScan, Coverage, Loc)
}

// DevCheck runs deps + lint + test + security — the local preflight.
func DevCheck() {
	mg.SerialDeps(Deps, Lint, Test, SecurityScan)
}

// ReleasePrep runs clean + DevCheck + BuildAll.
func ReleasePrep() {
	mg.SerialDeps(Clean, DevCheck, BuildAll)
}

// Install copies bin/nextdeploy and bin/nextdeployd into /usr/local/bin (sudo).
func Install() error {
	mg.Deps(Build)

	fmt.Println("Installing to /usr/local/bin/...")

	for _, name := range []string{"nextdeploy", "nextdeployd"} {
		src := filepath.Join(binDir, name)
		dst := "/usr/local/bin/" + name

		err := run("sudo", "cp", src, dst)
		if err != nil {
			return err
		}

		err = run("sudo", "chmod", "+x", dst)
		if err != nil {
			return err
		}
	}

	fmt.Println("Installed")

	return nil
}

// PreCommitInstall wires .githooks/pre-commit as the active git hook.
func PreCommitInstall() error {
	const (
		hook     = ".githooks/pre-commit"
		hookPerm = 0o700
	)

	_, err := os.Stat(hook)
	if err != nil {
		return fmt.Errorf("%w: %w", errHookMissing, err)
	}

	err = run("git", "config", "core.hooksPath", ".githooks")
	if err != nil {
		return err
	}

	// A hook must be executable to run; owner-only is enough.
	err = os.Chmod(hook, hookPerm)
	if err != nil {
		return fmt.Errorf("make %s executable: %w", hook, err)
	}

	fmt.Println("Pre-commit hook installed (git core.hooksPath = .githooks)")

	return nil
}

// ── dev / watch / feedback ───────────────────────────────────────────────────.

// Check runs the rapid feedback preflight (compile, test, runtime, ratchet).
func Check() error {
	return runV("./scripts/dev-feedback.sh", "--all")
}

// Loop starts the continuous developer feedback loop watching for changes.
func Loop() error {
	return runV("./scripts/dev-feedback.sh", "--watch")
}

// Dev is an alias for DevCLI — watch CLI source and rebuild on change.
func Dev() error { return DevCLI() }

// DevCLI watches CLI source with air, rebuilding ~/.nextdeploy/bin/nextdeploy
// on every change. Run `nextdeploy <cmd>` in a second terminal.
func DevCLI() error {
	err := ensureTool("air", "github.com/air-verse/air@"+airVersion)
	if err != nil {
		return err
	}

	err = mkdirAll(devBinDir())
	if err != nil {
		return err
	}

	err = ensureDevBinOnPath()
	if err != nil {
		return err
	}

	fmt.Println("Watching cli/, shared/, internal/, and assets/ — rebuilds ~/.nextdeploy/bin/nextdeploy on change.")

	return runV("air", "-c", ".air.cli.toml")
}

// DevDaemon watches daemon source with air and restarts it on change.
func DevDaemon() error {
	err := ensureTool("air", "github.com/air-verse/air@"+airVersion)
	if err != nil {
		return err
	}

	return runV("air", "-c", ".air.daemon.toml")
}

// ── dogfood ──────────────────────────────────────────────────────────────────.

// dogfoodDir is the real app NextDeploy deploys to dogfood itself. Override with
// NEXTDEPLOY_DOGFOOD_DIR (default: ../nextdeployfrontend, a sibling checkout).
func dogfoodDir() string {
	if dir := os.Getenv("NEXTDEPLOY_DOGFOOD_DIR"); dir != "" {
		return dir
	}

	return filepath.Join("..", "nextdeployfrontend")
}

// runInDir runs cmd+args in dir, streaming stdio (so interactive prompts and
// live deploy logs pass straight through).
func runInDir(dir, cmd string, args ...string) error {
	//nolint:gosec // G204: dev tooling; cmd and args come from the Dogfood target, argv only.
	child := exec.CommandContext(context.Background(), cmd, args...)
	child.Dir = dir
	child.Stdout, child.Stderr, child.Stdin = os.Stdout, os.Stderr, os.Stdin

	err := child.Run()
	if err != nil {
		return fmt.Errorf("%s in %s: %w", commandName(cmd, args), dir, err)
	}

	return nil
}

// Dogfood builds the CLI from the current source and ships dogfoodDir() with it
// — the inner-loop "does my change actually deploy a real app?" check.
//
//	mage dogfood                               # ship ../nextdeployfrontend
//	NEXTDEPLOY_DOGFOOD_DIR=../myapp mage dogfood
//
// Secrets go through `doppler run` when doppler is on PATH (matching how the app
// ships in practice); set NEXTDEPLOY_DOGFOOD_NO_DOPPLER=1 to skip it.
func Dogfood() error {
	const shipCmd = "ship"

	mg.Deps(BuildCLIDev)

	absBin, err := filepath.Abs(filepath.Join(devBinDir(), "nextdeploy"))
	if err != nil {
		return fmt.Errorf("resolve the dev binary: %w", err)
	}

	dir := dogfoodDir()

	_, err = os.Stat(dir)
	if err != nil {
		return fmt.Errorf("%w: %q: %w", errDogfoodMissing, dir, err)
	}

	cmd, args := absBin, []string{shipCmd}

	if os.Getenv("NEXTDEPLOY_DOGFOOD_NO_DOPPLER") == "" {
		_, lookErr := exec.LookPath("doppler")
		if lookErr == nil {
			cmd, args = "doppler", []string{runSubcommand, "--", absBin, shipCmd}
		}
	}

	fmt.Printf("Dogfood: shipping %s with %s\n", dir, absBin)

	return runInDir(dir, cmd, args...)
}

// ── docker ───────────────────────────────────────────────────────────────────.

// DockerBuild builds a local Docker image tagged with the current version.
func DockerBuild() error {
	tag := version()

	err := runV("docker", "build", "-t", "nextdeploy:"+tag, ".")
	if err != nil {
		return err
	}

	return runV("docker", "build", "-t", "nextdeploy:latest", ".")
}

// DockerBuildx builds a multi-platform image (linux/amd64 + linux/arm64).
func DockerBuildx() error {
	tag := version()

	return runV("docker", "buildx", "build",
		"--platform", "linux/amd64,linux/arm64",
		"-t", "nextdeploy:"+tag,
		"-t", "nextdeploy:latest",
		".")
}

// ── diagnostics ──────────────────────────────────────────────────────────────.

// HealthCheck pings the daemon's expvar endpoint and prints key metrics.
func HealthCheck() error {
	const metricsURL = "http://localhost:6060/debug/vars"

	out, err := output("curl", "-sf", metricsURL)
	if err != nil {
		return fmt.Errorf("daemon metrics endpoint unreachable at %s: %w", metricsURL, err)
	}

	fmt.Println("━━━ nextdeployd metrics ━━━")

	for line := range strings.SplitSeq(out, "\n") {
		for _, key := range []string{"requests_total", "commands_handled", "goroutines", "memstats"} {
			if strings.Contains(line, key) {
				fmt.Println(" ", strings.TrimSpace(line))
			}
		}
	}

	return nil
}

// Info prints the current build metadata.
func Info() {
	fmt.Println("Build Information")
	fmt.Println("=================")
	fmt.Printf("Version   : %s\n", version())
	fmt.Printf("Commit    : %s\n", commit())
	fmt.Printf("Build date: %s\n", buildDate())
	fmt.Printf("Go version: %s\n", runtime.Version())
	fmt.Printf("GOOS/ARCH : %s/%s\n", runtime.GOOS, runtime.GOARCH)
}

// ── internal ─────────────────────────────────────────────────────────────────.

// sha256File writes path.sha256 next to a release binary. Without sha256sum on
// PATH (macOS) it skips: goreleaser writes the real release checksums.
func sha256File(path string) error {
	_, err := exec.LookPath("sha256sum")
	if err != nil {
		return nil //nolint:nilerr // documented: no sha256sum means no local checksum file
	}

	out, err := output("sha256sum", path)
	if err != nil {
		return err
	}

	err = writeFile(path+".sha256", []byte(out+"\n"))
	if err != nil {
		return err
	}

	fmt.Printf("    sha256: %s.sha256\n", filepath.Base(path))

	return nil
}
