//go:build !windows

// Package main is nextdeployd: the NextDeploy host daemon, plus the local
// subcommands (ship, status, rollback, traffic, security-check, ...) that
// either talk to the running daemon over its socket or run in-process.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/aynaash/nextdeploy/v2/daemon/internal/caddyban"
	daemoniclient "github.com/aynaash/nextdeploy/v2/daemon/internal/client"
	"github.com/aynaash/nextdeploy/v2/daemon/internal/config"
	"github.com/aynaash/nextdeploy/v2/daemon/internal/daemon"
	"github.com/aynaash/nextdeploy/v2/daemon/internal/prepare"
	daemonwire "github.com/aynaash/nextdeploy/v2/daemon/internal/wire"
	"github.com/aynaash/nextdeploy/v2/shared/hostsec"
	"github.com/aynaash/nextdeploy/v2/shared/traffic"
	"github.com/aynaash/nextdeploy/v2/shared/updater"
)

// Process exit codes. exitUsage matches what the flag package uses for a bad
// flag under flag.ExitOnError.
const (
	exitOK      = 0
	exitFailure = 1
	exitUsage   = 2
)

// Subcommand names. Several double as the daemon command type sent on the
// wire, so they must not change.
const (
	cmdUpdate        = "update"
	cmdPrepare       = "prepare"
	cmdShip          = "ship"
	cmdStage         = "stage"
	cmdActivate      = "activate"
	cmdSecrets       = "secrets"
	cmdStatus        = "status"
	cmdLogs          = "logs"
	cmdRollback      = "rollback"
	cmdTraffic       = "traffic"
	cmdGeoIP         = "geoip"
	cmdSecurityCheck = "security-check"
	cmdDestroy       = "destroy"
	cmdStop          = "stop"
	cmdRestart       = "restart"
	cmdRemove        = "remove"
	cmdHelp          = "help"
	cmdVersion       = "version"
)

var (
	errAppNameRequired = errors.New("--appName is required")
	errTarballRequired = errors.New("--tarball is required")
	// errStageArgsRequired and errActivateArgsRequired are the fleet halves'
	// missing-argument errors.
	errStageArgsRequired    = errors.New("--tarball and --releaseId are required")
	errActivateArgsRequired = errors.New("--appName and --releaseId are required")
	errAlreadyRunning       = errors.New("another instance of nextdeployd is already running")
	errDaemonExited         = errors.New("daemon exited")
	errUnknownCommand       = errors.New("unknown command")
	errInvalidSteps         = errors.New("--steps must be a non-negative integer")
	errDaemonRejected       = errors.New("daemon rejected the command")
	errPrepareFailed        = errors.New("prepare failed")
	errNeedsRoot            = errors.New("needs root")
	errGeoIPUsage           = errors.New("geoip: missing 'update'")
)

// subcommand runs one `nextdeployd <name>` invocation with the arguments
// that follow the name.
type subcommand func(ctx context.Context, args []string) error

// cli is one invocation of the binary. Everything a subcommand touches
// outside its own arguments (process identity, output streams, the daemon
// socket, the host) goes through a field, so tests can swap in fakes.
type cli struct {
	stdout *console
	stderr *console
	stdin  io.Reader
	// logger reproduces the standard logger (timestamped, stderr) that the
	// daemon start path has always used for its fatal errors.
	logger *log.Logger

	euid    int
	uid     int
	pid     int
	getenv  func(key string) string
	homeDir func() (string, error)
	tempDir func() string
	now     func() time.Time

	// socketPathOverride is set by --socket-path and used to reach the
	// running daemon.
	socketPathOverride string
	// geoDBPath is the country database the security check enriches logins with.
	geoDBPath string
	// followPoll is how often `traffic --follow` polls the log (0 = library default).
	followPoll time.Duration
	// lockWait is how long runDaemon retries the single-instance lock.
	lockWait time.Duration

	loadConfig  func(path string) (*daemonwire.DaemonConfig, error)
	sendCommand func(cfg *daemoniclient.ClientConfig, cmd daemonwire.Command) (*daemonwire.Response, error)
	selfUpdate  func(currentVersion string) error
	requireRoot func() error
	prepareHost func(opts prepare.Options, out io.Writer) *prepare.Report
	localSystem func() hostsec.System
	openGeo     func(path string) (*traffic.MMDBLookup, error)
	// updateGeoDB is traffic.UpdateGeoDB (nil client = the library's default).
	updateGeoDB   func(ctx context.Context, client *http.Client, path string, now time.Time) (string, error)
	executable    func() (string, error)
	startDetached func(ctx context.Context, name string, args []string, logFile *os.File) (int, <-chan error, error)
	// daemonReady reports whether the daemon with pid holds the lock (its
	// PID is in pidPath) and answers on socketPath.
	daemonReady func(pidPath, socketPath string, pid int) bool
	// startupWait is how long daemonize waits for the child to be ready.
	startupWait  time.Duration
	startMetrics func(addr string)
	startDaemon  func(configPath, socketPath string) error
	// caddyBans is the fail2ban ban store caddy-ban edits.
	caddyBans func() *caddyban.Store
}

func main() {
	os.Exit(newCLI().run(context.Background(), os.Args))
}

// newCLI wires a cli to the real process and host.
func newCLI() *cli {
	stderr := &console{out: os.Stderr, err: nil}

	return &cli{
		stdout:             &console{out: os.Stdout, err: nil},
		stderr:             stderr,
		stdin:              os.Stdin,
		logger:             log.New(stderr, "", log.LstdFlags),
		euid:               os.Geteuid(),
		uid:                os.Getuid(),
		pid:                os.Getpid(),
		getenv:             os.Getenv,
		homeDir:            os.UserHomeDir,
		tempDir:            os.TempDir,
		now:                time.Now,
		socketPathOverride: "",
		geoDBPath:          traffic.DefaultGeoDBPath,
		followPoll:         0,
		lockWait:           daemonLockWait,
		loadConfig:         config.LoadConfig,
		sendCommand:        daemoniclient.SendCommand,
		selfUpdate:         updater.SelfUpdateDaemon,
		requireRoot:        prepare.RequireRoot,
		prepareHost:        prepareRealHost,
		localSystem:        hostsec.LocalSystem,
		openGeo:            traffic.OpenMMDB,
		updateGeoDB:        traffic.UpdateGeoDB,
		executable:         os.Executable,
		startDetached:      startDetached,
		daemonReady:        daemonAnswering,
		startupWait:        daemonStartupWait,
		startMetrics:       daemon.StartMetricsServer,
		startDaemon:        startNextDeployDaemon,
		caddyBans:          realCaddyBans,
	}
}

// run executes one invocation (args[0] is the program name) and returns the
// process exit code.
func (c *cli) run(ctx context.Context, args []string) int {
	err := c.dispatch(ctx, args)
	if err == nil && c.stdout.err != nil {
		err = fail(c.stdout.err, "Error: write output: %v", c.stdout.err)
	}

	return c.exitCode(err)
}

// dispatch picks the subcommand named by args[1]. Anything starting with
// "-" that is not a known alias is a flag for the daemon itself.
func (c *cli) dispatch(ctx context.Context, args []string) error {
	if len(args) > 1 {
		handler, ok := c.subcommands()[args[1]]
		if ok {
			return handler(ctx, args[2:])
		}

		if !strings.HasPrefix(args[1], "-") {
			return fail(errUnknownCommand, "Unknown command: %s\nRun 'nextdeployd help' for usage.", args[1])
		}
	}

	return c.runDaemonCommand(ctx, args)
}

func (c *cli) subcommands() map[string]subcommand {
	return map[string]subcommand{
		cmdVersion:       c.runVersion,
		"--version":      c.runVersion,
		"-v":             c.runVersion,
		cmdUpdate:        c.runUpdate,
		cmdPrepare:       c.runPrepare,
		cmdShip:          c.runShip,
		cmdStage:         c.runStage,
		cmdActivate:      c.runActivate,
		cmdSecrets:       c.runSecrets,
		cmdStatus:        c.runStatus,
		cmdLogs:          c.runLogs,
		cmdRollback:      c.runRollback,
		cmdTraffic:       c.runTraffic,
		cmdGeoIP:         c.runGeoIP,
		cmdSecurityCheck: c.runSecurityCheck,
		cmdCaddyBan:      c.runCaddyBan,
		cmdDestroy:       c.runDestroy,
		cmdStop:          c.runStop,
		cmdRestart:       c.runRestart,
		cmdRemove:        c.runDestroy, // remove is an alias for destroy.
		cmdHelp:          c.runHelp,
		"--help":         c.runHelp,
		"-h":             c.runHelp,
	}
}

// exitCode prints err for the user and maps it to an exit status.
func (c *cli) exitCode(err error) int {
	if err == nil {
		return exitOK
	}

	var exitErr *exitError
	if !errors.As(err, &exitErr) {
		c.stderr.printf("Error: %v\n", err)

		return exitFailure
	}

	if exitErr.text != "" {
		c.stderr.printf("%s\n", exitErr.text)
	}

	return exitErr.code
}

// exitError is an error meant for the person at the terminal: text is
// printed to stderr verbatim (nothing when empty) and code becomes the exit
// status. cause keeps the underlying error for errors.Is in tests.
type exitError struct {
	cause error
	text  string
	code  int
}

func (e *exitError) Error() string {
	if e.text != "" {
		return e.text
	}

	return e.cause.Error()
}

func (e *exitError) Unwrap() error { return e.cause }

// fail returns an exit-status-1 error whose stderr text is format applied to
// args. Each call site keeps the exact wording the binary has always printed.
func fail(cause error, format string, args ...any) error {
	return &exitError{cause: cause, text: fmt.Sprintf(format, args...), code: exitFailure}
}

// fatal replaces log.Fatalf: it logs the same timestamped line, then returns
// an error that exits with status 1 after deferred cleanup has run.
func (c *cli) fatal(cause error, format string, args ...any) error {
	c.logger.Printf(format, args...)

	return &exitError{cause: cause, text: "", code: exitFailure}
}

// newFlagSet returns a flag set that reports errors instead of exiting, so
// deferred cleanup runs; parseFlags restores flag.ExitOnError's exit codes.
func newFlagSet(name string, output io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(output)

	return fs
}

// parseFlags parses args like flag.ExitOnError would: -h/--help exits 0,
// any other flag error exits 2. The flag package has already printed the
// message and usage, so the returned error prints nothing more.
func parseFlags(fs *flag.FlagSet, args []string) error {
	err := fs.Parse(args)
	if err == nil {
		return nil
	}

	if errors.Is(err, flag.ErrHelp) {
		return &exitError{cause: err, text: "", code: exitOK}
	}

	return &exitError{cause: err, text: "", code: exitUsage}
}

// console is an io.Writer for user-facing output that remembers the first
// write error, so a command can print many lines and check once at the end
// (the errWriter pattern from https://go.dev/blog/errors-are-values).
type console struct {
	out io.Writer
	err error
}

func (c *console) Write(buf []byte) (int, error) {
	if c.err != nil {
		return 0, c.err
	}

	var n int

	n, c.err = c.out.Write(buf)

	return n, c.err
}

func (c *console) printf(format string, args ...any) {
	if c.err == nil {
		_, c.err = fmt.Fprintf(c.out, format, args...)
	}
}
