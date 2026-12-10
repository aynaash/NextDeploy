//go:build mage
// +build mage

// Magefile is the single source of truth for building, testing, and releasing
// NextDeploy. All targets are plain exported Go functions — no shell scripting
// beyond what sh.Run invokes.
//
// Install once:        go install github.com/magefile/mage@latest
// List targets:        mage -l
// Run a target:        mage buildCLI
// Verbose + args:      mage -v testPkg ./cli/internal/serverless
// Package main is mage file that used for dev needdds
package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/magefile/mage/mg"
	"github.com/magefile/mage/sh"
)

// ── constants ────────────────────────────────────────────────────────────────

const (
	modulePath = "github.com/aynaash/nextdeploy/v2"
	binDir     = "bin"
	distDir    = "dist"
	cliPkg     = "./cli"
	daemonPkg  = "./daemon/cmd/nextdeployd"
)

// ── helpers ──────────────────────────────────────────────────────────────────

// gitQuiet runs a git command with stderr discarded. Used for diagnostic
// lookups where an absent tag or dirty state isn't an error.
func gitQuiet(args ...string) string {
	cmd := exec.Command("git", args...)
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

func goBuild(goos, goarch, output, pkg string) error {
	env := map[string]string{
		"GOOS":        goos,
		"GOARCH":      goarch,
		"CGO_ENABLED": "0",
	}
	return sh.RunWithV(env, "go", "build",
		"-trimpath",
		"-ldflags", ldflags(),
		"-o", output,
		pkg,
	)
}

func home() string {
	h, err := os.UserHomeDir()
	if err != nil {
		return os.Getenv("HOME")
	}
	return h
}

func devBinDir() string {
	return filepath.Join(home(), ".nextdeploy", "bin")
}

// testPkgs returns the set of Go packages under ./... excluding vendor and the
// test-serverless-app fixture.
func testPkgs() ([]string, error) {
	out, err := sh.Output("go", "list", "./...")
	if err != nil {
		return nil, err
	}
	var pkgs []string
	for _, line := range strings.Split(out, "\n") {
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
	binDir, err := sh.Output("go", "env", "GOBIN")
	if err == nil && strings.TrimSpace(binDir) == "" {
		binDir, err = sh.Output("go", "env", "GOPATH")
		if err == nil && strings.TrimSpace(binDir) != "" {
			binDir = filepath.Join(strings.TrimSpace(binDir), "bin")
		}
	}
	if err != nil || strings.TrimSpace(binDir) == "" {
		binDir = filepath.Join(home(), "go", "bin")
	}
	return strings.TrimSpace(binDir)
}

func prependToPath(dir string) {
	if dir == "" {
		return
	}
	pathSep := string(os.PathListSeparator)
	currentPath := os.Getenv("PATH")
	if !strings.Contains(pathSep+currentPath+pathSep, pathSep+dir+pathSep) {
		_ = os.Setenv("PATH", dir+pathSep+currentPath)
	}
}

func ensureTool(name, installSpec string) error {
	// Ensure $GOBIN (or $GOPATH/bin) is on PATH before checking LookPath so
	// tools already installed by `go install` are found even when the user's
	// shell profile hasn't added ~/go/bin to PATH.
	binDir := goBinDir()
	prependToPath(binDir)

	if _, err := exec.LookPath(name); err == nil {
		return nil
	}
	fmt.Printf("Installing %s...\n", name)
	if err := sh.Run("go", "install", installSpec); err != nil {
		return err
	}
	if _, lookErr := exec.LookPath(name); lookErr != nil {
		return fmt.Errorf("%s installed to %s but still not resolvable: %w", name, binDir, lookErr)
	}
	return nil
}

// ensureDevBinOnPath appends ~/.nextdeploy/bin to the user's ~/.bashrc or ~/.zshrc
// if not already present. Idempotent. Skips silently if the rc file can't be opened.
func ensureDevBinOnPath() {
	rcNames := []string{".bashrc"}
	if shell := os.Getenv("SHELL"); strings.Contains(shell, "zsh") {
		rcNames = []string{".zshrc"}
	}
	for _, rcName := range rcNames {
		rcFile := filepath.Join(home(), rcName)
		data, err := os.ReadFile(rcFile)
		if err == nil && (strings.Contains(string(data), ".nextdeploy/bin") || strings.Contains(string(data), devBinDir())) {
			continue
		}
		f, err := os.OpenFile(rcFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			continue
		}
		defer f.Close()
		fmt.Fprintln(f, `export PATH="$HOME/.nextdeploy/bin:$PATH"`)
		fmt.Printf("Added ~/.nextdeploy/bin to ~/%s — run 'source ~/%s' in other shells to pick it up.\n", rcName, rcName)
	}
}

// ── build targets ────────────────────────────────────────────────────────────

// Clean removes local build artifacts (bin/, dist/, tmp/, coverage files).
func Clean() error {
	fmt.Println("Cleaning build artifacts...")
	_ = sh.Rm(binDir)
	_ = sh.Rm(distDir)
	_ = sh.Rm("tmp")
	_ = os.Remove("coverage.out")
	_ = os.Remove("coverage.html")
	_ = sh.Rm(filepath.Join("assets", "lambda", "imgopt"))
	_ = sh.Rm(filepath.Join("assets", "lambda", "revalidator"))
	return nil
}

// CleanAll is Clean plus wiping ~/.nextdeploy/bin dev binaries.
func CleanAll() error {
	mg.Deps(Clean)
	_ = os.Remove(filepath.Join(devBinDir(), "nextdeploy"))
	_ = os.Remove(filepath.Join(devBinDir(), "nextdeployd"))
	fmt.Println("Dev binaries removed")
	return nil
}

// Deps downloads and verifies Go module dependencies.
func Deps() error {
	fmt.Println("Tidying dependencies...")
	if err := sh.Run("go", "mod", "download"); err != nil {
		return err
	}
	return sh.Run("go", "mod", "verify")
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
		"GOOS":        "linux",
		"GOARCH":      "amd64",
		"CGO_ENABLED": "0",
	}
	for _, l := range lambdas {
		dir := filepath.Join("assets", "lambda", l.name)
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return err
		}
		out := filepath.Join(dir, "bootstrap")
		fmt.Printf("Building Lambda %s -> %s\n", l.name, out)
		if err := sh.RunWithV(env, "go", "build", "-trimpath", "-ldflags", "-s -w", "-o", out, l.pkg); err != nil {
			return fmt.Errorf("failed building %s lambda: %w", l.name, err)
		}
	}
	return nil
}

// BuildCLI builds the nextdeploy CLI binary into ./bin/.
func BuildCLI() error {
	if err := os.MkdirAll(binDir, 0o750); err != nil {
		return err
	}
	output := filepath.Join(binDir, "nextdeploy")
	fmt.Printf("Building CLI -> %s (v=%s)\n", output, version())
	return goBuild(runtime.GOOS, runtime.GOARCH, output, cliPkg)
}

// BuildCLIDev builds the CLI directly into ~/.nextdeploy/bin for local dev.
func BuildCLIDev() error {
	dst := devBinDir()
	if err := os.MkdirAll(dst, 0o750); err != nil {
		return err
	}
	output := filepath.Join(dst, "nextdeploy")
	fmt.Printf("Building CLI (dev) -> %s\n", output)
	if err := goBuild(runtime.GOOS, runtime.GOARCH, output, cliPkg); err != nil {
		return err
	}
	ensureDevBinOnPath()
	return nil
}

// BuildDaemon builds the nextdeployd daemon binary (Linux only).
func BuildDaemon() error {
	if err := os.MkdirAll(binDir, 0o750); err != nil {
		return err
	}
	output := filepath.Join(binDir, "nextdeployd")
	goos := "linux"
	goarch := runtime.GOARCH
	if runtime.GOOS != "linux" {
		fmt.Println("Daemon only supports Linux — cross-compiling for linux/amd64")
		goarch = "amd64"
	}
	fmt.Printf("Building Daemon -> %s (v=%s)\n", output, version())
	return goBuild(goos, goarch, output, daemonPkg)
}

// BuildDaemonDev builds the daemon into ~/.nextdeploy/bin for local dev.
func BuildDaemonDev() error {
	dst := devBinDir()
	if err := os.MkdirAll(dst, 0o750); err != nil {
		return err
	}
	output := filepath.Join(dst, "nextdeployd")
	fmt.Printf("Building Daemon (dev) -> %s\n", output)
	return goBuild(runtime.GOOS, runtime.GOARCH, output, daemonPkg)
}

// CrossBuildCLI cross-compiles the CLI for all supported platforms into dist/.
func CrossBuildCLI() error {
	mg.Deps(BuildLambdas)
	if err := os.MkdirAll(distDir, 0o750); err != nil {
		return err
	}
	platforms := []struct{ os, arch string }{
		{"linux", "amd64"},
		{"linux", "arm64"},
		{"darwin", "amd64"},
		{"darwin", "arm64"},
		{"windows", "amd64"},
	}
	for _, p := range platforms {
		name := fmt.Sprintf("nextdeploy-%s-%s", p.os, p.arch)
		if p.os == "windows" {
			name += ".exe"
		}
		output := filepath.Join(distDir, name)
		fmt.Printf("  -> %s\n", name)
		if err := goBuild(p.os, p.arch, output, cliPkg); err != nil {
			return fmt.Errorf("failed %s/%s: %w", p.os, p.arch, err)
		}
		sha256File(output)
	}
	fmt.Println("CLI cross-compilation complete")
	return nil
}

// CrossBuildDaemon cross-compiles the daemon for supported Linux platforms.
func CrossBuildDaemon() error {
	if err := os.MkdirAll(distDir, 0o750); err != nil {
		return err
	}
	platforms := []struct{ os, arch string }{
		{"linux", "amd64"}, {"linux", "arm64"},
	}
	for _, p := range platforms {
		name := fmt.Sprintf("nextdeployd-%s-%s", p.os, p.arch)
		output := filepath.Join(distDir, name)
		fmt.Printf("  -> %s\n", name)
		if err := goBuild(p.os, p.arch, output, daemonPkg); err != nil {
			return fmt.Errorf("failed %s/%s: %w", p.os, p.arch, err)
		}
		sha256File(output)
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

// ── format / lint / security ─────────────────────────────────────────────────

// Fmt formats all Go files with gofmt -s and goimports.
func Fmt() error {
	fmt.Println("Formatting Go files...")
	if err := sh.Run("gofmt", "-s", "-w", "."); err != nil {
		return err
	}
	if err := ensureTool("goimports", "golang.org/x/tools/cmd/goimports@latest"); err != nil {
		return err
	}
	return sh.Run("goimports", "-w", ".")
}

// FmtCheck fails if any Go file needs reformatting (CI-friendly).
func FmtCheck() error {
	out, err := sh.Output("gofmt", "-s", "-l", ".")
	if err != nil {
		return err
	}
	var bad []string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "vendor/") {
			continue
		}
		bad = append(bad, line)
	}
	if len(bad) > 0 {
		fmt.Println("Files need formatting:")
		for _, f := range bad {
			fmt.Println("  ", f)
		}
		return fmt.Errorf("gofmt check failed: %d files need formatting", len(bad))
	}
	fmt.Println("Formatting OK")
	return nil
}

// Lint runs golangci-lint (installing it if missing). The version is pinned to
// match GOLANGCI_LINT_VERSION in .github/workflows/ci.yml. .golangci.yml uses
// `default: all`, so a different version would turn on different linters.
func Lint() error {
	if err := ensureTool("golangci-lint", "github.com/golangci/golangci-lint/v2/cmd/golangci-lint@"+golangciLintVersion); err != nil {
		return err
	}
	return sh.RunV("golangci-lint", "run", "--timeout=5m")
}

// golangciLintVersion must match GOLANGCI_LINT_VERSION in ci.yml.
const golangciLintVersion = "v2.15.0"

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
	if err := ensureTool("golangci-lint", "github.com/golangci/golangci-lint/v2/cmd/golangci-lint@"+golangciLintVersion); err != nil {
		return err
	}
	version, err := sh.Output("golangci-lint", "version")
	if err != nil {
		return err
	}
	if !strings.Contains(version, strings.TrimPrefix(golangciLintVersion, "v")+" ") {
		return fmt.Errorf("lint ratchet needs golangci-lint %s (the baseline is counted with it), found: %s\n"+
			"install it with: go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@%s",
			golangciLintVersion, version, golangciLintVersion)
	}
	_ = os.Remove("lint.json") // never read a previous run's output
	fmt.Println("==> Linting (linux/amd64)...")
	env := map[string]string{"GOOS": "linux", "GOARCH": "amd64"}
	if err := sh.RunWith(env, "golangci-lint", "run", "--allow-parallel-runners",
		"--issues-exit-code=0", "--output.json.path=lint.json", "--output.text.path=/dev/null", "./..."); err != nil {
		return fmt.Errorf("golangci-lint failed, so there are no counts to check (this is not zero findings): %w", err)
	}
	return nil
}

// LintRatchet is the lint backlog gate CI runs. It fails when any (package,
// linter) pair has more findings than .lint-baseline.json, or fewer findings
// that the baseline has not been lowered to (run `mage lintBump`).
// Usage: mage lintRatchet
func LintRatchet() error {
	if err := lintJSON(); err != nil {
		return err
	}
	return sh.RunV("go", "run", "./tools/lintratchet", "check")
}

// LintBump lowers .lint-baseline.json to the current counts (never raises
// them). Run after fixing findings and commit the file. Usage: mage lintBump
func LintBump() error {
	if err := lintJSON(); err != nil {
		return err
	}
	return sh.RunV("go", "run", "./tools/lintratchet", "bump")
}

// LintRecord overwrites .lint-baseline.json with the current counts, raising
// them if needed. Only for a golangci-lint upgrade or a .golangci.yml change;
// never to make a failing lintRatchet pass. Usage: mage lintRecord
func LintRecord() error {
	if err := lintJSON(); err != nil {
		return err
	}
	return sh.RunV("go", "run", "./tools/lintratchet", "record")
}

// SecurityScan runs gosec and govulncheck.
func SecurityScan() error {
	if err := ensureTool("gosec", "github.com/securego/gosec/v2/cmd/gosec@latest"); err != nil {
		return err
	}
	if err := sh.RunV("gosec", "./..."); err != nil {
		return err
	}
	if err := ensureTool("govulncheck", "golang.org/x/vuln/cmd/govulncheck@latest"); err != nil {
		return err
	}
	return sh.RunV("govulncheck", "./...")
}

// ── tests ────────────────────────────────────────────────────────────────────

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
	args := append([]string{"test", "-race"}, pkgs...)
	return sh.RunV("go", args...)
}

// TestBridge runs the Lambda bridge.js tests on the Node version in .nvmrc.
func TestBridge() error {
	fmt.Println("Running bridge.js tests...")

	node, prefix, err := pinnedNode()
	if err != nil {
		return err
	}

	return runV(node, slices.Concat(prefix, []string{"--test", "internal/packaging/runtime/bridge.test.js"}))
}

// JS runtime targets: tests, coverage and kumo suites on the pinned Node.

// nodeBin is the Node executable name on PATH.
const nodeBin = "node"

// npmRun is the npm subcommand that runs a package.json script.
const npmRun = "run"

// errJSChecks reports that one or more `mage jsCheck` steps failed.
var errJSChecks = errors.New("JS checks failed")

// runV runs a command with output shown and wraps its error with the command.
func runV(cmd string, args []string) error {
	err := sh.RunV(cmd, args...)
	if err != nil {
		return fmt.Errorf("%s %s: %w", cmd, strings.Join(args, " "), err)
	}

	return nil
}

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
	steps := []string{"ci", "lint", "typecheck", "ratchet", "test", "test:workerd", "coverage:ratchet"}

	var failed []string

	for _, step := range steps {
		args := []string{step}
		if step != "ci" && step != "test" {
			args = []string{npmRun, step}
		}

		name := "npm " + strings.Join(args, " ")
		fmt.Println("==> " + name)

		stepErr := runV(npm, slices.Concat(prefix, args))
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
		"--", "go", "test", "-tags=kumo", "-count=1", "-run", "Kumo", "./cli/...", "./internal/...",
		"--", nodeBin, "tools/jstest/jstest.mjs", "kumo",
	}))
}

// EvalSelfcheck checks every agent-eval scenario fails as written and passes
// with its reference fix, and runs the grader's unit tests. No API cost.
func EvalSelfcheck() error {
	if err := sh.RunV("python3", "-m", "unittest", "discover", "-s", "evals"); err != nil {
		return err
	}
	return sh.RunV("python3", "-I", "evals/run.py", "selfcheck")
}

// EvalFixtures regenerates shared/nextbuild/testdata/build-errors from the
// eval scenarios (run after upgrading Next.js), then re-runs the parser tests.
func EvalFixtures() error {
	if err := sh.RunV("python3", "-I", "evals/run.py", "fixtures"); err != nil {
		return err
	}
	return sh.RunV("go", "test", "./shared/nextbuild/")
}

// EvalAgent runs Claude Code on every scenario and variant and grades it.
// Costs API credits (capped per run). Pass extra flags with EVAL_ARGS, e.g.
// EVAL_ARGS="--variants skill --repeat 3 --isolated" mage evalAgent
func EvalAgent() error {
	args := []string{"-I", "evals/run.py", "agent"}
	if extra := strings.TrimSpace(os.Getenv("EVAL_ARGS")); extra != "" {
		args = append(args, strings.Fields(extra)...)
	}
	return sh.RunV("python3", args...)
}

// TestCover runs tests per-package to produce coverage.out (works around the
// go1.25 covdata issue where a single -coverprofile across ./... corrupts).
func TestCover() error {
	pkgs, err := testPkgs()
	if err != nil {
		return err
	}
	_ = os.Remove("coverage.out")
	if err := os.WriteFile("coverage.out", []byte("mode: atomic\n"), 0o644); err != nil {
		return err
	}
	for _, p := range pkgs {
		tmp := "cover.tmp"
		_ = sh.Run("go", "test", "-race", "-covermode=atomic", "-coverprofile="+tmp, p)
		if data, err := os.ReadFile(tmp); err == nil {
			scanner := bufio.NewScanner(strings.NewReader(string(data)))
			var lines []string
			first := true
			for scanner.Scan() {
				if first {
					first = false
					continue // skip "mode: atomic" header
				}
				lines = append(lines, scanner.Text())
			}
			if len(lines) > 0 {
				f, err := os.OpenFile("coverage.out", os.O_APPEND|os.O_WRONLY, 0o644)
				if err == nil {
					fmt.Fprintln(f, strings.Join(lines, "\n"))
					f.Close()
				}
			}
			_ = os.Remove(tmp)
		}
	}
	return sh.RunV("go", "tool", "cover", "-func=coverage.out")
}

// coverProfile runs the unit tests once and writes coverage.out.
func coverProfile() error {
	pkgs, err := testPkgs()
	if err != nil {
		return err
	}
	fmt.Println("==> Measuring coverage...")
	args := append([]string{"test", "-covermode=atomic", "-coverprofile=coverage.out"}, pkgs...)
	return sh.Run("go", args...)
}

// coverBase is the ref new functions are measured against (COVER_BASE, default
// origin/main).
func coverBase() string {
	if b := os.Getenv("COVER_BASE"); b != "" {
		return b
	}
	return "origin/main"
}

// CoverRatchet is the coverage gate CI runs. It fails when any package (or the
// total) loses coverage, when coverage has risen past .coverage-baseline.json
// without the baseline being raised, or when a function added since COVER_BASE
// (default origin/main) is run by no test. Usage: mage coverRatchet
func CoverRatchet() error {
	if err := coverProfile(); err != nil {
		return err
	}
	checkErr := sh.RunV("go", "run", "./tools/covratchet", "check")
	newErr := sh.RunV("go", "run", "./tools/covratchet", "newfuncs", "-base", coverBase())
	if checkErr != nil {
		return checkErr
	}
	return newErr
}

// CoverBump raises .coverage-baseline.json to current coverage (never lowers
// it). Run after adding tests and commit the file. Usage: mage coverBump
func CoverBump() error {
	if err := coverProfile(); err != nil {
		return err
	}
	return sh.RunV("go", "run", "./tools/covratchet", "bump")
}

// ScaffoldTests drops a skipped test stub into every package lacking tests.
func ScaffoldTests() error {
	return sh.RunV("bash", "scripts/scaffold-tests.sh")
}

// TestIntegration runs tests with the integration build tag (needs AWS creds).
func TestIntegration() error {
	pkgs, err := testPkgs()
	if err != nil {
		return err
	}
	fmt.Println("Running integration tests...")
	args := append([]string{"test", "-race", "-tags=integration", "-timeout=10m"}, pkgs...)
	return sh.RunV("go", args...)
}

// TestVerbose runs unit tests with verbose output and coverage.
func TestVerbose() error {
	pkgs, err := testPkgs()
	if err != nil {
		return err
	}
	args := append([]string{"test", "-race", "-v", "-coverprofile=coverage.out", "-covermode=atomic"}, pkgs...)
	return sh.RunV("go", args...)
}

// TestPkg runs tests for a single package. Usage: mage testPkg ./cli/internal/serverless
func TestPkg(pkg string) error {
	return sh.RunV("go", "test", "-race", "-v", pkg)
}

// Coverage runs full test suite with coverage and opens the HTML report path.
func Coverage() error {
	if err := sh.RunV("go", "test", "-race", "-coverprofile=coverage.out", "-covermode=atomic", "./..."); err != nil {
		return err
	}
	if err := sh.Run("go", "tool", "cover", "-html=coverage.out", "-o", "coverage.html"); err != nil {
		return err
	}
	fmt.Println("Coverage report: coverage.html")
	return sh.RunV("bash", "-c", "go tool cover -func=coverage.out | tail -1")
}

// ── bench / stats ────────────────────────────────────────────────────────────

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
	args := []string{
		"test", "-run", "^$",
		"-bench", benchEnv("BENCH", "."),
		"-benchmem",
		"-count", benchEnv("BENCH_COUNT", "6"),
		"-benchtime", benchEnv("BENCH_TIME", "1s"),
	}
	return append(args, strings.Fields(benchEnv("BENCH_PKGS", "./..."))...)
}

// runBenchTo runs the benchmarks in dir, streaming the output to the
// terminal and to outFile. A failing benchmark fails the run.
func runBenchTo(dir, outFile string) error {
	if err := os.MkdirAll(filepath.Dir(outFile), 0o750); err != nil {
		return err
	}
	out, err := os.Create(outFile)
	if err != nil {
		return err
	}
	defer out.Close()

	cmd := exec.Command("go", benchArgs()...)
	cmd.Dir = dir
	cmd.Stdout = io.MultiWriter(os.Stdout, out)
	cmd.Stderr = io.MultiWriter(os.Stderr, out)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("benchmarks failed in %s (full output in %s): %w", dir, outFile, err)
	}
	return nil
}

// Bench runs every benchmark BENCH_COUNT times and saves the results to
// .bench/<time>.txt and .bench/latest.txt, ready for benchstat. Any failure
// fails the target.
func Bench() error {
	stamp := filepath.Join(benchDir, time.Now().Format("20060102-150405")+".txt")
	if err := runBenchTo(".", stamp); err != nil {
		return err
	}
	if err := copyFile(stamp, filepath.Join(benchDir, "latest.txt")); err != nil {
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
func BenchCompare(baseRef string) error {
	abs, err := filepath.Abs(benchDir)
	if err != nil {
		return err
	}
	tmp, err := os.MkdirTemp("", "nextdeploy-bench-base-")
	if err != nil {
		return err
	}
	worktree := filepath.Join(tmp, "base")
	if err := sh.RunV("git", "worktree", "add", "--detach", worktree, baseRef); err != nil {
		return fmt.Errorf("create worktree at %s: %w", baseRef, err)
	}
	defer func() {
		if rmErr := sh.Run("git", "worktree", "remove", "--force", worktree); rmErr != nil {
			fmt.Fprintf(os.Stderr, "remove worktree %s: %v\n", worktree, rmErr)
		}
		os.RemoveAll(tmp)
	}()

	base := filepath.Join(abs, "base.txt")
	head := filepath.Join(abs, "head.txt")
	fmt.Printf("── benchmarks at %s ──\n", baseRef)
	if err := runBenchTo(worktree, base); err != nil {
		return err
	}
	fmt.Println("── benchmarks at the working tree ──")
	if err := runBenchTo(".", head); err != nil {
		return err
	}
	return benchstat(base, head)
}

// benchstat prints the benchstat comparison of the given result files.
func benchstat(files ...string) error {
	args := append([]string{"run", "golang.org/x/perf/cmd/benchstat@" + benchstatVersion}, files...)
	return sh.RunV("go", args...)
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
	if err := os.MkdirAll(benchDir, 0o750); err != nil {
		return err
	}
	cpu := filepath.Join(benchDir, "cpu.pprof")
	mem := filepath.Join(benchDir, "mem.pprof")
	err = sh.RunV("go", "test", "-run", "^$", "-bench", pattern, "-benchmem",
		"-benchtime", benchEnv("BENCH_TIME", "3s"),
		"-cpuprofile", cpu, "-memprofile", mem,
		"-o", filepath.Join(benchDir, "profiled.test"), pkg)
	if err != nil {
		return err
	}

	html := filepath.Join(benchDir, "cpu-flamegraph.html")
	if err := exportFlameGraph(cpu, html); err != nil {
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

// exportFlameGraph saves pprof's flame graph page as one HTML file. The page
// inlines its scripts and data, so it opens with no server and no graphviz.
func exportFlameGraph(profile, out string) error {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	addr := listener.Addr().String()
	listener.Close()

	// Run the pprof binary itself: `go tool pprof` would start it as a
	// child that killing `go` leaves running. Stdout and stderr stay nil
	// (/dev/null), so Wait never blocks on a pipe.
	pprofBin, err := sh.Output("go", "tool", "-n", "pprof")
	if err != nil {
		return err
	}
	cmd := exec.Command(strings.TrimSpace(pprofBin), "-http="+addr, "-no_browser", profile)
	if err := cmd.Start(); err != nil {
		return err
	}
	defer func() {
		cmd.Process.Kill()
		cmd.Wait()
	}()

	client := &http.Client{Timeout: 5 * time.Second}
	deadline := time.Now().Add(pprofReadyTimeout)
	for {
		resp, getErr := client.Get("http://" + addr + "/ui/flamegraph")
		if getErr == nil {
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return fmt.Errorf("pprof answered %s", resp.Status)
			}
			body, readErr := io.ReadAll(resp.Body)
			if readErr != nil {
				return readErr
			}
			return os.WriteFile(out, body, 0o600)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("pprof did not start: %w", getErr)
		}
		time.Sleep(250 * time.Millisecond)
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
	return sh.RunV("go", "test", "-run", "^$", "-fuzz", "^"+target+"$", "-fuzztime", duration, pkg)
}

// findTestFunc returns the package directory (./path) of the test file that
// declares func name, searching the *_test.go files git tracks or would
// track (untracked but not ignored).
func findTestFunc(name string) (string, error) {
	files, err := sh.Output("git", "ls-files", "--cached", "--others", "--exclude-standard", "*_test.go")
	if err != nil {
		return "", err
	}
	needle := "func " + name + "("
	for _, file := range strings.Split(files, "\n") {
		file = strings.TrimSpace(file)
		if file == "" {
			continue
		}
		data, readErr := os.ReadFile(file)
		if readErr != nil {
			continue
		}
		if strings.Contains(string(data), needle) {
			return "./" + filepath.ToSlash(filepath.Dir(file)), nil
		}
	}
	return "", fmt.Errorf("%w: %s", errBenchNotFound, name)
}

// copyFile copies src to dst.
func copyFile(src, dst string) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, data, 0o600)
}

// BenchStartup measures CLI startup time and compares against vercel/sst/wrangler.
func BenchStartup() error {
	mg.Deps(BuildCLI)
	return sh.RunV("./scripts/bench-startup.sh")
}

// Loc prints lines-of-code stats (requires scc).
func Loc() error {
	if err := ensureTool("scc", "github.com/boyter/scc/v3@latest"); err != nil {
		return err
	}
	return sh.RunV("scc", "--format", "wide", "--exclude-dir", "vendor,test-serverless-app,.next")
}

// Stats is an alias for Loc.
func Stats() error { return Loc() }

// ── meta workflows ───────────────────────────────────────────────────────────

// Quality runs the full quality suite: lint + security + coverage + LOC.
func Quality() error {
	mg.SerialDeps(Lint, SecurityScan, Coverage, Loc)
	return nil
}

// DevCheck runs deps + lint + test + security — the local preflight.
func DevCheck() error {
	mg.SerialDeps(Deps, Lint, Test, SecurityScan)
	return nil
}

// ReleasePrep runs clean + DevCheck + BuildAll.
func ReleasePrep() error {
	mg.SerialDeps(Clean, DevCheck, BuildAll)
	return nil
}

// Install copies bin/nextdeploy and bin/nextdeployd into /usr/local/bin (sudo).
func Install() error {
	mg.Deps(Build)
	fmt.Println("Installing to /usr/local/bin/...")
	for _, b := range []string{"nextdeploy", "nextdeployd"} {
		src := filepath.Join(binDir, b)
		dst := filepath.Join("/usr/local/bin", b)
		if err := sh.Run("sudo", "cp", src, dst); err != nil {
			return err
		}
		if err := sh.Run("sudo", "chmod", "+x", dst); err != nil {
			return err
		}
	}
	fmt.Println("Installed")
	return nil
}

// PreCommitInstall wires .githooks/pre-commit as the active git hook.
func PreCommitInstall() error {
	if _, err := os.Stat(".githooks/pre-commit"); err != nil {
		return fmt.Errorf(".githooks/pre-commit not found")
	}
	if err := sh.Run("git", "config", "core.hooksPath", ".githooks"); err != nil {
		return err
	}
	if err := os.Chmod(".githooks/pre-commit", 0o755); err != nil {
		return err
	}
	fmt.Println("Pre-commit hook installed (git core.hooksPath = .githooks)")
	return nil
}

// ── dev / watch / feedback ───────────────────────────────────────────────────

// Check runs the rapid feedback preflight (compile, test, runtime, ratchet).
func Check() error {
	return sh.RunV("./scripts/dev-feedback.sh", "--all")
}

// Loop starts the continuous developer feedback loop watching for changes.
func Loop() error {
	return sh.RunV("./scripts/dev-feedback.sh", "--watch")
}

// Dev is an alias for DevCLI — watch CLI source and rebuild on change.
func Dev() error { return DevCLI() }

// DevCLI watches CLI source with air, rebuilding ~/.nextdeploy/bin/nextdeploy
// on every change. Run `nextdeploy <cmd>` in a second terminal.
func DevCLI() error {
	if err := ensureTool("air", "github.com/air-verse/air@latest"); err != nil {
		return err
	}
	if err := os.MkdirAll(devBinDir(), 0o750); err != nil {
		return err
	}
	ensureDevBinOnPath()
	fmt.Println("Watching cli/, shared/, internal/, and assets/ — rebuilds ~/.nextdeploy/bin/nextdeploy on change.")
	return sh.RunV("air", "-c", ".air.cli.toml")
}

// DevDaemon watches daemon source with air and restarts it on change.
func DevDaemon() error {
	if err := ensureTool("air", "github.com/air-verse/air@latest"); err != nil {
		return err
	}
	return sh.RunV("air", "-c", ".air.daemon.toml")
}

// ── dogfood ──────────────────────────────────────────────────────────────────

// dogfoodDir is the real app NextDeploy deploys to dogfood itself. Override with
// NEXTDEPLOY_DOGFOOD_DIR (default: ../nextdeployfrontend, a sibling checkout).
func dogfoodDir() string {
	if d := os.Getenv("NEXTDEPLOY_DOGFOOD_DIR"); d != "" {
		return d
	}
	return filepath.Join("..", "nextdeployfrontend")
}

// runInDir runs cmd+args in dir, streaming stdio (so interactive prompts and
// live deploy logs pass straight through).
func runInDir(dir, cmd string, args ...string) error {
	c := exec.Command(cmd, args...) // #nosec G204 -- dev tooling; cmd/args are workflow-controlled
	c.Dir = dir
	c.Stdout, c.Stderr, c.Stdin = os.Stdout, os.Stderr, os.Stdin
	return c.Run()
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
	mg.Deps(BuildCLIDev)
	absBin, err := filepath.Abs(filepath.Join(devBinDir(), "nextdeploy"))
	if err != nil {
		return err
	}
	dir := dogfoodDir()
	if _, err := os.Stat(dir); err != nil {
		return fmt.Errorf("dogfood dir %q not found — set NEXTDEPLOY_DOGFOOD_DIR: %w", dir, err)
	}

	cmd, args := absBin, []string{"ship"}
	if os.Getenv("NEXTDEPLOY_DOGFOOD_NO_DOPPLER") == "" {
		if _, lookErr := exec.LookPath("doppler"); lookErr == nil {
			cmd, args = "doppler", []string{"run", "--", absBin, "ship"}
		}
	}
	fmt.Printf("Dogfood: shipping %s with %s\n", dir, absBin)
	return runInDir(dir, cmd, args...)
}

// ── docker ───────────────────────────────────────────────────────────────────

// DockerBuild builds a local Docker image tagged with the current version.
func DockerBuild() error {
	tag := version()
	if err := sh.RunV("docker", "build", "-t", "nextdeploy:"+tag, "."); err != nil {
		return err
	}
	return sh.RunV("docker", "build", "-t", "nextdeploy:latest", ".")
}

// DockerBuildx builds a multi-platform image (linux/amd64 + linux/arm64).
func DockerBuildx() error {
	tag := version()
	return sh.RunV("docker", "buildx", "build",
		"--platform", "linux/amd64,linux/arm64",
		"-t", "nextdeploy:"+tag,
		"-t", "nextdeploy:latest",
		".")
}

// ── diagnostics ──────────────────────────────────────────────────────────────

// HealthCheck pings the daemon's expvar endpoint and prints key metrics.
func HealthCheck() error {
	const metricsURL = "http://localhost:6060/debug/vars"
	out, err := sh.Output("curl", "-sf", metricsURL)
	if err != nil {
		return fmt.Errorf("daemon metrics endpoint unreachable at %s: %w", metricsURL, err)
	}
	fmt.Println("━━━ nextdeployd metrics ━━━")
	for _, line := range strings.Split(out, "\n") {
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

// ── internal ─────────────────────────────────────────────────────────────────

func sha256File(path string) {
	if _, err := exec.LookPath("sha256sum"); err != nil {
		return
	}
	out, err := sh.Output("sha256sum", path)
	if err != nil {
		return
	}
	base := filepath.Base(path)
	_ = os.WriteFile(path+".sha256", []byte(out+"\n"), 0o644)
	fmt.Printf("    sha256: %s.sha256\n", base)
}
