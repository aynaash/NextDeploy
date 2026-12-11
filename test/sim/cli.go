//go:build sim

package sim

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	appName       = "ndsim"
	appPort       = 3000
	pkgHashFile   = ".ndsim-pkg-hash"
	npmTimeout    = 10 * time.Minute
	blobChunkSize = 1 << 20
)

// AppVariant is one build of the test app.
type AppVariant struct {
	// Release is written to release.json; it becomes the build id and the
	// "sim-release:<id>" text every page prints.
	Release string
	// BlobMB adds public/blob.bin of incompressible bytes, to make the
	// tarball big enough to measure an upload.
	BlobMB int
}

// ServerEntry is one server in nextdeploy.yml.
type ServerEntry struct {
	Name string
	Addr string // host:port the CLI dials
}

// AppConfig is what the harness writes into nextdeploy.yml.
type AppConfig struct {
	BehindCloudflare bool
	// WAF is app.waf.mode; empty leaves it unset (detect).
	WAF     string
	Servers []ServerEntry
	KeyPath string
}

// App is a workdir holding one variant of test/sim/app with its
// node_modules. Workdirs persist in the cache so npm and next's build cache
// are reused between runs.
type App struct {
	Dir     string
	Variant AppVariant
	// WAF is the app.waf.mode Configure writes; empty leaves it unset.
	WAF string
}

// prepareApp syncs test/sim/app into the variant's workdir, writes
// release.json and the blob, and runs npm install when package.json changed.
func (e *Env) prepareApp(ctx context.Context, variant AppVariant) (*App, error) {
	dir := filepath.Join(e.Cache, "app-"+variant.Release)
	src := filepath.Join(e.Repo, "test", "sim", "app")

	err := syncTree(src, dir)
	if err != nil {
		return nil, err
	}

	err = writeFile(filepath.Join(dir, "release.json"),
		[]byte(`{ "release": "`+variant.Release+`" }`+"\n"), publicFilePerm)
	if err != nil {
		return nil, err
	}

	err = ensureBlob(filepath.Join(dir, "public", "blob.bin"), variant.BlobMB)
	if err != nil {
		return nil, err
	}

	err = npmInstall(ctx, dir)
	if err != nil {
		return nil, err
	}

	err = gitCommit(ctx, dir, "ndsim release "+variant.Release)
	if err != nil {
		return nil, err
	}

	return &App{Dir: dir, Variant: variant, WAF: ""}, nil
}

// gitCommit makes dir a git repository and commits any change: ship tags
// each release with its commit and refuses a directory with none.
func gitCommit(ctx context.Context, dir, message string) error {
	steps := [][]string{{"init", "-q"}, {"add", "-A"}}

	for _, args := range steps {
		err := runGit(ctx, dir, args...)
		if err != nil {
			return err
		}
	}

	// Nothing staged: the tree already matches the last commit.
	if runGit(ctx, dir, "diff", "--cached", "--quiet") == nil && runGit(ctx, dir, "rev-parse", "HEAD") == nil {
		return nil
	}

	return runGit(ctx, dir,
		"-c", "user.name=ndsim", "-c", "user.email=ndsim@example.invalid", "commit", "-q", "-m", message)
}

func runGit(ctx context.Context, dir string, args ...string) error {
	// #nosec G204 -- git with the harness's own fixed arguments.
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir

	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("git %s in %s: %w: %s", strings.Join(args, " "), dir, err, out)
	}

	return nil
}

// syncTree copies regular files from src into dst, skipping build output
// and dependencies.
func syncTree(src, dst string) error {
	err := filepath.WalkDir(src, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}

		rel, relErr := filepath.Rel(src, path)
		if relErr != nil {
			return fmt.Errorf("rel %s: %w", path, relErr)
		}

		if entry.IsDir() {
			switch entry.Name() {
			case "node_modules", ".next":
				return filepath.SkipDir
			default:
				return nil
			}
		}

		return copyIfChanged(path, filepath.Join(dst, rel))
	})
	if err != nil {
		return fmt.Errorf("sync %s: %w", src, err)
	}

	return nil
}

// copyIfChanged copies src over dst unless the contents already match, so
// unchanged files keep their mtimes and next's build cache stays warm.
func copyIfChanged(src, dst string) error {
	data, err := os.ReadFile(src) // #nosec G304 -- files under test/sim/app.
	if err != nil {
		return fmt.Errorf("read %s: %w", src, err)
	}

	have, err := os.ReadFile(dst) // #nosec G304 -- the harness's own workdir.
	if err == nil && bytes.Equal(have, data) {
		return nil
	}

	return writeFile(dst, data, publicFilePerm)
}

// ensureBlob writes sizeMB of random bytes to path, or removes it when 0.
func ensureBlob(path string, sizeMB int) error {
	if sizeMB == 0 {
		err := os.Remove(path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("remove %s: %w", path, err)
		}

		return nil
	}

	want := int64(sizeMB) * blobChunkSize

	info, err := os.Stat(path)
	if err == nil && info.Size() == want {
		return nil
	}

	err = os.MkdirAll(filepath.Dir(path), dirPerm)
	if err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(path), err)
	}

	file, err := os.Create(path) // #nosec G304 -- the harness's own workdir.
	if err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}

	_, copyErr := io.CopyN(file, rand.Reader, want)
	closeErr := file.Close()

	if copyErr != nil || closeErr != nil {
		return fmt.Errorf("write %s: %w", path, errors.Join(copyErr, closeErr))
	}

	return nil
}

func npmInstall(ctx context.Context, dir string) error {
	pkg, err := os.ReadFile(filepath.Join(dir, "package.json")) // #nosec G304 -- harness workdir.
	if err != nil {
		return fmt.Errorf("read package.json: %w", err)
	}

	sum := sha256.Sum256(pkg)
	hash := hex.EncodeToString(sum[:])
	hashPath := filepath.Join(dir, pkgHashFile)

	have, err := os.ReadFile(hashPath) // #nosec G304 -- harness workdir.
	if err == nil && string(have) == hash {
		_, statErr := os.Stat(filepath.Join(dir, "node_modules", "next"))
		if statErr == nil {
			return nil
		}
	}

	ctx, cancel := context.WithTimeout(ctx, npmTimeout)
	defer cancel()

	cloneNodeModules(ctx, dir, hash)

	cmd := exec.CommandContext(ctx, "npm", "install", "--no-audit", "--no-fund")
	cmd.Dir = dir

	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("npm install in %s: %w\n%s", dir, err, out)
	}

	return writeFile(hashPath, []byte(hash), publicFilePerm)
}

// cloneNodeModules seeds dir's node_modules from a sibling app variant with
// the same package.json, as a copy-on-write clone (APFS clonefile, or a
// reflink on Linux), so each variant does not cost another full install on
// disk. It is only a head start: npm install still runs after it, and any
// failure here just leaves npm to do the whole install.
func cloneNodeModules(ctx context.Context, dir, hash string) {
	target := filepath.Join(dir, "node_modules")

	_, err := os.Stat(target)
	if err == nil {
		return
	}

	siblings, err := filepath.Glob(filepath.Join(filepath.Dir(dir), "app-*", pkgHashFile))
	if err != nil {
		return
	}

	for _, hashPath := range siblings {
		have, readErr := os.ReadFile(hashPath) // #nosec G304 -- harness workdir.
		source := filepath.Join(filepath.Dir(hashPath), "node_modules")

		if readErr != nil || string(have) != hash || source == target {
			continue
		}

		cloneFlag := "--reflink=auto"
		if runtime.GOOS == "darwin" {
			cloneFlag = "-c"
		}

		// #nosec G204 -- cp between the harness's own app workdirs.
		cmd := exec.CommandContext(ctx, "cp", cloneFlag, "-R", source, target)
		if cmd.Run() == nil {
			return
		}

		_ = os.RemoveAll(target) //nolint:errcheck // best effort: npm install below rebuilds it either way.

		return
	}
}

// WriteConfig writes the app's nextdeploy.yml.
func (a *App) WriteConfig(cfg AppConfig) error {
	var builder strings.Builder

	builder.WriteString("target_type: vps\n\napp:\n")
	builder.WriteString("  name: " + appName + "\n")
	builder.WriteString("  port: " + strconv.Itoa(appPort) + "\n")
	builder.WriteString("  environment: production\n")
	builder.WriteString("  domain: " + Domain + "\n")

	if cfg.BehindCloudflare {
		builder.WriteString("  behind_cloudflare: true\n")
	}

	if cfg.WAF != "" {
		builder.WriteString("  waf:\n    mode: " + cfg.WAF + "\n")
	}

	builder.WriteString("\nservers:\n")

	for _, server := range cfg.Servers {
		host, port, found := strings.Cut(server.Addr, ":")
		if !found {
			port = strconv.Itoa(sshPort)
		}

		builder.WriteString("  - name: " + server.Name + "\n")
		builder.WriteString("    host: " + host + "\n")
		builder.WriteString("    port: " + port + "\n")
		builder.WriteString("    username: root\n")
		builder.WriteString("    key_path: " + cfg.KeyPath + "\n")
	}

	return writeFile(filepath.Join(a.Dir, "nextdeploy.yml"), []byte(builder.String()), publicFilePerm)
}

// CLIRun is one finished CLI invocation.
type CLIRun struct {
	Args     []string
	Output   string
	Duration time.Duration
	Err      error
}

// CLI runs a nextdeploy binary against an app, the way a user would: from
// the app directory, with its own HOME (so known_hosts and ~/.nextdeploy are
// the run's own) and output saved to the run's log directory.
type CLI struct {
	Bin    string
	Home   string
	LogDir string

	mu    sync.Mutex
	count int
}

// Run runs the CLI to completion.
func (c *CLI) Run(ctx context.Context, app *App, args ...string) CLIRun {
	cmd := c.command(ctx, app, args)

	var output bytes.Buffer

	cmd.Stdout = &output
	cmd.Stderr = &output

	start := time.Now()
	err := cmd.Run()
	run := CLIRun{Args: args, Output: output.String(), Duration: time.Since(start), Err: err}

	writeErr := writeFile(c.logFile(args), output.Bytes(), publicFilePerm)
	if writeErr != nil {
		run.Err = errors.Join(run.Err, writeErr)
	}

	return run
}

// Started is a CLI invocation still running.
type Started struct {
	cmd    *exec.Cmd
	output *syncBuffer
	start  time.Time
	args   []string
	log    string
}

// Start starts the CLI without waiting.
func (c *CLI) Start(ctx context.Context, app *App, args ...string) (*Started, error) {
	cmd := c.command(ctx, app, args)
	output := &syncBuffer{mu: sync.Mutex{}, buf: bytes.Buffer{}}
	cmd.Stdout = output
	cmd.Stderr = output

	err := cmd.Start()
	if err != nil {
		return nil, fmt.Errorf("start %s: %w", c.Bin, err)
	}

	return &Started{cmd: cmd, output: output, start: time.Now(), args: args, log: c.logFile(args)}, nil
}

// newCLI returns a CLI that runs bin with home as HOME, logging to logDir.
func newCLI(bin, home, logDir string) *CLI {
	return &CLI{Bin: bin, Home: home, LogDir: logDir, mu: sync.Mutex{}, count: 0}
}

// logFile returns a fresh numbered log path for args.
func (c *CLI) logFile(args []string) string {
	c.mu.Lock()
	c.count++
	seq := c.count
	c.mu.Unlock()

	name := fmt.Sprintf("cli-%02d-%s.log", seq, strings.Join(args, "_"))
	name = strings.NewReplacer("/", "_", " ", "_", "=", "-").Replace(name)

	return filepath.Join(c.LogDir, name)
}

func (c *CLI) command(ctx context.Context, app *App, args []string) *exec.Cmd {
	// #nosec G204 -- the CLI under test with the scenario's arguments.
	cmd := exec.CommandContext(ctx, c.Bin, args...)
	cmd.Dir = app.Dir

	realHome, err := os.UserHomeDir()
	if err != nil {
		realHome = c.Home
	}

	cmd.Env = append(os.Environ(),
		"HOME="+c.Home,
		"NO_COLOR=1",
		"NEXTDEPLOY_TELEMETRY=0",
		"DO_NOT_TRACK=1",
		// Keep npm's download cache warm even though HOME moved.
		"npm_config_cache="+filepath.Join(realHome, ".npm"),
	)

	return cmd
}

// Output is everything the process printed so far.
func (s *Started) Output() string { return s.output.String() }

// Interrupt sends SIGINT, like Ctrl-C.
func (s *Started) Interrupt() error {
	err := s.cmd.Process.Signal(syscall.SIGINT)
	if err != nil {
		return fmt.Errorf("interrupt: %w", err)
	}

	return nil
}

// Wait waits for the process and saves its log.
func (s *Started) Wait() CLIRun {
	err := s.cmd.Wait()
	run := CLIRun{Args: s.args, Output: s.output.String(), Duration: time.Since(s.start), Err: err}

	writeErr := writeFile(s.log, []byte(run.Output), publicFilePerm)
	if writeErr != nil {
		run.Err = errors.Join(run.Err, writeErr)
	}

	return run
}

// syncBuffer is a bytes.Buffer safe for a writer and a concurrent reader.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(data []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	written, err := b.buf.Write(data)
	if err != nil {
		return written, fmt.Errorf("buffer: %w", err)
	}

	return written, nil
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}
