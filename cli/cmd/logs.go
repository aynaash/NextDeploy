package cmd

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/aynaash/nextdeploy/v2/cli/internal/logs"
	"github.com/aynaash/nextdeploy/v2/cli/internal/server"
	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless"
	"github.com/aynaash/nextdeploy/v2/shared"
	"github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/palette"
	"github.com/aynaash/nextdeploy/v2/shared/sensitive"
)

const (
	// logsLoggerTag is the display name of the `logs` logger.
	logsLoggerTag = "🚀 LOGS"
	// logsOutBufSize is the write buffer for --out NDJSON files.
	logsOutBufSize = 1 << 16
	// logsMaxQueryEvents caps how many events a --since query pulls.
	logsMaxQueryEvents = 2000
	// logsDefaultTop is the default --top for triage summaries.
	logsDefaultTop = 15
	// logsSudo prefixes every remote command that reads root-owned logs.
	logsSudo = "sudo"
	// logsWrangler is the Cloudflare CLI, run directly or through bunx/npx.
	logsWrangler = "wrangler"
	// logsAWSCLI is the AWS CLI program used to tail CloudWatch.
	logsAWSCLI = "aws"
	// logsAWSLogsSubcmd and logsTailArg build `aws logs tail` / `wrangler tail`.
	logsAWSLogsSubcmd = "logs"
	logsTailArg       = "tail"
	// logsBunx and logsNpx run wrangler when it is not installed globally.
	logsBunx = "bunx"
	logsNpx  = "npx"
	// logsAuditLogPath and logsDaemonLogPath are nextdeployd's logs on the VPS.
	logsAuditLogPath  = "/var/log/nextdeployd/audit.log"
	logsDaemonLogPath = "/var/log/nextdeployd/nextdeployd.log"
)

var errLogsWranglerNotFound = errors.New("wrangler not found. Install wrangler globally " +
	"('npm i -g wrangler' or 'bun add -g wrangler') or install Node/Bun to stream Cloudflare logs")

// logsFlags holds the flags of the `logs` command.
type logsFlags struct {
	route       string
	owner       string
	errorsOnly  bool
	raw         bool
	since       time.Duration
	file        string
	out         string
	top         int
	asJSON      bool
	audit       bool
	daemon      bool
	all         bool
	environment string
	server      string
}

// logsAnalyzeFlags holds the flags of the `logs analyze` command.
type logsAnalyzeFlags struct {
	route     string
	owner     string
	out       string
	top       int
	asJSON    bool
	raw       bool
	allLevels bool
}

// logsAnalyzeOpts is everything runAnalyzeFile needs to analyze one export.
type logsAnalyzeOpts struct {
	filePath    string
	routeFilter string
	ownerFilter logs.Owner
	outPath     string
	topN        int
	asJSON      bool
	raw         bool
	allLevels   bool
}

// logsPrintOpts controls how printAnalysisOutput renders a report.
type logsPrintOpts struct {
	topN    int
	asJSON  bool
	raw     bool
	outPath string
}

// logsVPSOpts selects which VPS log streams logsVPS follows.
type logsVPSOpts struct {
	appName     string
	routeFilter string
	showAudit   bool
	showDaemon  bool
	showAll     bool
	server      string
}

type serverlessLogOpts struct {
	RouteFilter string
	OwnerFilter logs.Owner
	ErrorsOnly  bool
	Raw         bool
	Since       time.Duration
	OutPath     string
	TopN        int
	AsJSON      bool
	ShowAll     bool
}

// newLogsCmd returns a fresh `logs` command with its `analyze`, `traffic`
// and `explain` subcommands.
func newLogsCmd() *cobra.Command {
	var flags logsFlags

	cmd := &cobra.Command{
		Use:   cmdLogs,
		Short: "Stream, query, and triage application logs with fault attribution",
		Long: "Streams and analyzes application logs with clear fault attribution ([APP], [NEXTDEPLOY], [PLATFORM]).\n\n" +
			"Supports live Cloudflare Workers tailing, historical Workers Observability queries (--since),\n" +
			"constant-memory triage of exported JSON/NDJSON log files (logs analyze <file> / --file),\n" +
			"CloudWatch on AWS Lambda, and systemd journal on VPS.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runLogs(cmd, &flags)
		},
	}

	flagSet := cmd.Flags()
	flagSet.StringVar(&flags.route, "route", "", "Filter logs by a specific route (e.g. /api/upload)")
	flagSet.BoolVarP(&flags.errorsOnly, "errors", "e", false, "Show only errors (4xx/5xx, exceptions, error logs)")
	flagSet.StringVar(&flags.owner, "owner", "", "Filter errors by owner: app, nextdeploy, platform, unknown")
	flagSet.BoolVar(&flags.raw, "raw", false, "Show raw uncollapsed logs and full stack traces")
	flagSet.DurationVar(&flags.since, "since", 0,
		"Query recent Cloudflare Workers logs (e.g. 15m, 1h, 24h) and print grouped triage summary")
	flagSet.StringVarP(&flags.file, "file", "f", "",
		"Analyze an exported Cloudflare JSON/NDJSON log file offline (constant-memory streaming)")
	flagSet.StringVarP(&flags.out, "out", "o", "", "Write deduplicated, classified logs to an NDJSON file")
	flagSet.IntVar(&flags.top, "top", logsDefaultTop, "Maximum rows per section in triage summary")
	flagSet.BoolVar(&flags.asJSON, "json", false, "Output triage summary as JSON")
	flagSet.BoolVar(&flags.audit, "audit", false, "Stream the daemon audit log")
	flagSet.BoolVar(&flags.daemon, "daemon", false, "Stream the daemon process log")
	flagSet.BoolVar(&flags.all, "all", false,
		"Stream everything (App + Audit + Daemon, or include non-errors with --since)")
	flagSet.StringVar(&flags.environment, "environment", "",
		"Stream or query logs for a named environment (e.g. staging, pr-42)")
	addServerFlag(cmd, &flags.server)

	cmd.AddCommand(newLogsAnalyzeCmd(), newLogsTrafficCmd())
	registerExplain(cmd, logsExplanation())

	return cmd
}

// newLogsAnalyzeCmd returns a fresh `logs analyze` command.
func newLogsAnalyzeCmd() *cobra.Command {
	var flags logsAnalyzeFlags

	cmd := &cobra.Command{
		Use:     "analyze <file>",
		Aliases: []string{"triage"},
		Short:   "Analyze an exported Cloudflare JSON/NDJSON log file in constant memory",
		Long: "Streams a Cloudflare Workers JSON array or NDJSON log export (even 100MB+ or truncated files)\n" +
			"in constant memory, merges 4x duplicate fragments by requestId, and classifies whether each failure\n" +
			"belongs to [APP] (your code), [NEXTDEPLOY] (runtime/adapter), or [PLATFORM] (Cloudflare limits).",
		Args: cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			return runLogsAnalyze(args[0], &flags)
		},
	}

	flagSet := cmd.Flags()
	flagSet.StringVar(&flags.route, "route", "", "Filter logs by a specific route (e.g. /docs)")
	flagSet.StringVar(&flags.owner, "owner", "", "Filter errors by owner: app, nextdeploy, platform, unknown")
	flagSet.StringVarP(&flags.out, "out", "o", "", "Write deduplicated, classified logs to an NDJSON file")
	flagSet.IntVar(&flags.top, "top", logsDefaultTop, "Maximum rows per section in triage summary")
	flagSet.BoolVar(&flags.asJSON, "json", false, "Output triage summary as JSON")
	flagSet.BoolVar(&flags.raw, "raw", false, "Also print individual merged request records")
	flagSet.BoolVar(&flags.allLevels, "all-levels", false, "Include non-error log events in analysis")

	return cmd
}

func runLogs(cmd *cobra.Command, flags *logsFlags) error {
	log := shared.PackageLogger(cmdLogs, logsLoggerTag)

	ownerFilter, err := logs.ParseOwner(flags.owner)
	if err != nil {
		log.Error("%v", err)

		return exitWith(1)
	}

	if flags.file != "" {
		return logsAnalyzeAndReport(log, &logsAnalyzeOpts{
			filePath:    flags.file,
			routeFilter: flags.route,
			ownerFilter: ownerFilter,
			outPath:     flags.out,
			topN:        flags.top,
			asJSON:      flags.asJSON,
			raw:         flags.raw,
			allLevels:   false,
		})
	}

	cfg, err := config.Load()
	if err != nil {
		log.Error("Failed to load config: %v", err)

		return exitWith(1)
	}

	err = applyEnvironmentOverride(cfg, flags.environment)
	if err != nil {
		log.Error("%v", err)

		return exitWith(1)
	}

	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}

	target := strings.ToLower(cfg.ResolveTargetType(""))
	if target == targetServerless {
		return logsRunServerless(ctx, log, cfg, flags, ownerFilter)
	}

	return logsVPS(ctx, log, &logsVPSOpts{
		appName:     cfg.App.Name,
		routeFilter: flags.route,
		showAudit:   flags.audit,
		showDaemon:  flags.daemon,
		showAll:     flags.all,
		server:      flags.server,
	})
}

// logsRunServerless streams or queries serverless logs from the `logs` flags.
func logsRunServerless(
	ctx context.Context, log *shared.Logger, cfg *config.NextDeployConfig, flags *logsFlags, ownerFilter logs.Owner,
) error {
	if flags.audit || flags.daemon {
		log.Warn("--audit and --daemon flags apply only to VPS daemon environments. Streaming app logs.")
	}

	return logsServerless(ctx, log, cfg, &serverlessLogOpts{
		RouteFilter: flags.route,
		OwnerFilter: ownerFilter,
		ErrorsOnly:  flags.errorsOnly,
		Raw:         flags.raw,
		Since:       flags.since,
		OutPath:     flags.out,
		TopN:        flags.top,
		AsJSON:      flags.asJSON,
		ShowAll:     flags.all,
	})
}

func runLogsAnalyze(filePath string, flags *logsAnalyzeFlags) error {
	log := shared.PackageLogger(cmdLogs, logsLoggerTag)

	ownerFilter, err := logs.ParseOwner(flags.owner)
	if err != nil {
		log.Error("%v", err)

		return exitWith(1)
	}

	return logsAnalyzeAndReport(log, &logsAnalyzeOpts{
		filePath:    filePath,
		routeFilter: flags.route,
		ownerFilter: ownerFilter,
		outPath:     flags.out,
		topN:        flags.top,
		asJSON:      flags.asJSON,
		raw:         flags.raw,
		allLevels:   flags.allLevels,
	})
}

// logsAnalyzeAndReport analyzes one export and prints a failure the way both
// `logs --file` and `logs analyze` always have.
func logsAnalyzeAndReport(log *shared.Logger, opts *logsAnalyzeOpts) error {
	err := runAnalyzeFile(log, opts)
	if err != nil {
		log.Error("Log analysis failed: %v", err)

		return exitWith(1)
	}

	return nil
}

func runAnalyzeFile(log *shared.Logger, opts *logsAnalyzeOpts) error {
	var mergedOut io.Writer

	if opts.outPath != "" {
		outFile, err := os.Create(opts.outPath) // #nosec G304 — user-requested output path
		if err != nil {
			return fmt.Errorf("create output file: %w", err)
		}

		buffered := bufio.NewWriterSize(outFile, logsOutBufSize)
		defer logsFlushAndClose(log, buffered, outFile)

		mergedOut = buffered
	}

	rep, err := logs.AnalyzeFile(opts.filePath, logs.AnalyzeOptions{
		RouteFilter:     opts.routeFilter,
		OwnerFilter:     opts.ownerFilter,
		AllLevels:       opts.allLevels,
		MergedNDJSONOut: mergedOut,
		RawNDJSONOut:    nil,
	})
	if err != nil {
		return fmt.Errorf("analyze log file: %w", err)
	}

	return printAnalysisOutput(os.Stdout, rep, &logsPrintOpts{
		topN:    opts.topN,
		asJSON:  opts.asJSON,
		raw:     opts.raw,
		outPath: opts.outPath,
	})
}

// logsFlushAndClose flushes and closes an --out file. Today a failure here is
// only logged at debug level; the caller has already reported success.
func logsFlushAndClose(log *shared.Logger, buffered *bufio.Writer, file *os.File) {
	err := buffered.Flush()
	if err != nil {
		log.Debug("flush %s: %v", file.Name(), err)
	}

	err = file.Close()
	if err != nil {
		log.Debug("close %s: %v", file.Name(), err)
	}
}

func printAnalysisOutput(out io.Writer, rep *logs.AnalysisReport, opts *logsPrintOpts) error {
	if opts.asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")

		err := enc.Encode(rep)
		if err != nil {
			return fmt.Errorf("encode report: %w", err)
		}

		return nil
	}

	logs.FormatReport(out, rep, opts.topN)

	if opts.raw && len(rep.Records) > 0 {
		err := logsPrintRecords(out, rep)
		if err != nil {
			return err
		}
	}

	if opts.outPath != "" {
		_, err := fmt.Fprintf(out, "Wrote %d classified records to %s\n", len(rep.Records), opts.outPath)
		if err != nil {
			return fmt.Errorf("write report: %w", err)
		}
	}

	return nil
}

// logsPrintRecords prints every merged request record (--raw).
func logsPrintRecords(out io.Writer, rep *logs.AnalysisReport) error {
	_, err := fmt.Fprintln(out, palette.Bold()+"MERGED REQUEST RECORDS (--raw)"+palette.Reset())
	if err != nil {
		return fmt.Errorf("write report: %w", err)
	}

	for i := range rep.Records {
		rec := &rep.Records[i]

		_, err = fmt.Fprintf(out, "  %s %s %s %s %d (%s) %s\n",
			rec.TS, logs.OwnerBadge(rec.Owner), rec.Method, rec.Path, rec.Status, rec.RequestID, rec.Message)
		if err != nil {
			return fmt.Errorf("write report: %w", err)
		}
	}

	_, err = fmt.Fprintln(out)
	if err != nil {
		return fmt.Errorf("write report: %w", err)
	}

	return nil
}

func logsServerless(
	ctx context.Context, log *shared.Logger, cfg *config.NextDeployConfig, opts *serverlessLogOpts,
) error {
	if cfg.Serverless == nil {
		log.Error("Target is 'serverless' but 'serverless' config block is missing.")

		return exitWith(1)
	}

	provider := providerAWS
	if cfg.Serverless.Provider != "" {
		provider = strings.ToLower(cfg.Serverless.Provider)
	}

	switch provider {
	case providerCloudflare:
		return logsCloudflare(ctx, log, cfg, opts)
	case providerAWS:
		return logsAWS(ctx, log, cfg, opts.RouteFilter)
	default:
		log.Error("Unsupported serverless provider for logs: %s", provider)

		return exitWith(1)
	}
}

func logsCloudflare(
	ctx context.Context, log *shared.Logger, cfg *config.NextDeployConfig, opts *serverlessLogOpts,
) error {
	workerName := serverless.CloudflareWorkerName(cfg.App.Name, cfg.App.Environment)

	var ndjsonWriter io.Writer

	if opts.OutPath != "" {
		outFile, err := os.Create(opts.OutPath) // #nosec G304 — user-requested output path
		if err != nil {
			log.Error("Failed to create output file %s: %v", opts.OutPath, err)

			return exitWith(1)
		}

		buffered := bufio.NewWriterSize(outFile, logsOutBufSize)
		defer logsFlushAndClose(log, buffered, outFile)

		ndjsonWriter = buffered
	}

	if opts.Since > 0 {
		return logsCloudflareQuery(ctx, log, cfg, workerName, ndjsonWriter, opts)
	}

	log.Info("Streaming Cloudflare Workers logs for %s (%s)...", cfg.App.Name, workerName)

	// Try native Go WebSocket tailing first (zero dependencies, native formatting, fault ownership badges).
	if logsCloudflareNativeTail(ctx, log, cfg, ndjsonWriter, opts) {
		return nil
	}

	return logsWranglerTail(ctx, log, workerName, opts.RouteFilter)
}

func logsCloudflareQuery(
	ctx context.Context,
	log *shared.Logger,
	cfg *config.NextDeployConfig,
	workerName string,
	ndjsonWriter io.Writer,
	opts *serverlessLogOpts,
) error {
	log.Info("Querying Cloudflare Workers telemetry for %s (%s) over last %s...", cfg.App.Name, workerName, opts.Since)

	prov, err := serverless.New(providerCloudflare, false)
	if err != nil {
		log.Error("Failed to create Cloudflare provider: %v", err)

		return exitWith(1)
	}

	err = prov.Initialize(ctx, cfg)
	if err != nil {
		log.Error("Failed to initialize Cloudflare provider: %v", err)

		return exitWith(1)
	}

	cfProvider, ok := prov.(*serverless.CloudflareProvider)
	if !ok {
		log.Error("Unexpected Cloudflare provider type")

		return exitWith(1)
	}

	rep, err := cfProvider.QueryLogs(ctx, cfg, serverless.QueryOptions{
		Since:       opts.Since,
		RouteFilter: opts.RouteFilter,
		OwnerFilter: opts.OwnerFilter,
		ErrorsOnly:  opts.ErrorsOnly || !opts.ShowAll,
		MaxEvents:   logsMaxQueryEvents,
		NDJSONOut:   ndjsonWriter,
	})
	if err != nil {
		log.Error("Cloudflare telemetry query failed: %v", err)

		return exitWith(1)
	}

	err = printAnalysisOutput(os.Stdout, rep, &logsPrintOpts{
		topN:    opts.TopN,
		asJSON:  opts.AsJSON,
		raw:     opts.Raw,
		outPath: opts.OutPath,
	})
	if err != nil {
		log.Error("Failed to write output: %v", err)

		return exitWith(1)
	}

	return nil
}

// logsCloudflareNativeTail tails through the Cloudflare Tail API. It reports
// true when the stream is done (ended cleanly or was canceled) and false when
// the caller should fall back to wrangler.
func logsCloudflareNativeTail(
	ctx context.Context,
	log *shared.Logger,
	cfg *config.NextDeployConfig,
	ndjsonWriter io.Writer,
	opts *serverlessLogOpts,
) bool {
	prov, err := serverless.New(providerCloudflare, false)
	if err != nil {
		return false
	}

	err = prov.Initialize(ctx, cfg)
	if err != nil {
		return false
	}

	cfProvider, ok := prov.(*serverless.CloudflareProvider)
	if !ok {
		return false
	}

	err = cfProvider.TailLogsWithOptions(ctx, cfg, serverless.TailOptions{
		RouteFilter: opts.RouteFilter,
		ErrorsOnly:  opts.ErrorsOnly,
		OwnerFilter: opts.OwnerFilter,
		Raw:         opts.Raw,
		QuietAssets: !opts.Raw,
		NDJSONOut:   ndjsonWriter,
	}, os.Stdout)
	if err == nil || ctx.Err() != nil {
		return true
	}

	log.Warn("Native tail stream encountered an issue: %v. Falling back to wrangler...", err)

	return false
}

func logsWranglerTail(ctx context.Context, log *shared.Logger, workerName, routeFilter string) error {
	runner, err := findWranglerCommand()
	if err != nil {
		log.Error("%v", err)

		return exitWith(1)
	}

	args := []string{logsTailArg, workerName}
	if routeFilter != "" {
		args = append(args, "--search", routeFilter)
	}

	cmd := logsWranglerExec(ctx, runner, args)
	logsAttachStdio(cmd)

	err = cmd.Run()
	if err != nil && ctx.Err() == nil {
		log.Error("wrangler tail exited with error: %v", err)

		return exitWith(1)
	}

	return nil
}

// findWranglerCommand returns the first available way to run wrangler:
// wrangler itself, else bunx, else npx.
func findWranglerCommand() (string, error) {
	for _, runner := range []string{logsWrangler, logsBunx, logsNpx} {
		_, err := exec.LookPath(runner)
		if err == nil {
			return runner, nil
		}
	}

	return "", errLogsWranglerNotFound
}

// logsWranglerExec builds the wrangler command for a runner from
// findWranglerCommand. Program names are fixed; args are passed as argv.
func logsWranglerExec(ctx context.Context, runner string, args []string) *exec.Cmd {
	viaRunner := append([]string{logsWrangler}, args...)

	switch runner {
	case logsBunx:
		return exec.CommandContext(ctx, logsBunx, viaRunner...) //nolint:gosec // fixed program; args are argv, no shell
	case logsNpx:
		return exec.CommandContext(ctx, logsNpx, viaRunner...) //nolint:gosec // fixed program; args are argv, no shell
	default:
		return exec.CommandContext(ctx, logsWrangler, args...) //nolint:gosec // fixed program; args are argv, no shell
	}
}

// logsAttachStdio hands the terminal and environment to a streaming child.
func logsAttachStdio(cmd *exec.Cmd) {
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Stdin = os.Stdin
	cmd.Env = os.Environ()
}

func logsAWS(ctx context.Context, log *shared.Logger, cfg *config.NextDeployConfig, routeFilter string) error {
	functionName := strings.ToLower(fmt.Sprintf("%s-%s", cfg.App.Name, cfg.App.Environment))
	logGroup := "/aws/lambda/" + functionName
	log.Info("Streaming CloudWatch logs for %s (%s)...", cfg.App.Name, logGroup)

	_, err := exec.LookPath(logsAWSCLI)
	if err != nil {
		log.Error("AWS CLI ('aws') not found on PATH. " +
			"Install AWS CLI to stream CloudWatch logs: https://aws.amazon.com/cli/")

		return exitWith(1)
	}

	args := []string{logsAWSLogsSubcmd, logsTailArg, logGroup, "--follow"}
	if routeFilter != "" {
		args = append(args, "--filter-pattern", routeFilter)
	}

	if cfg.Serverless.Region != "" {
		args = append(args, "--region", cfg.Serverless.Region)
	} else if cfg.CloudProvider != nil && cfg.CloudProvider.Region != "" {
		args = append(args, "--region", cfg.CloudProvider.Region)
	}

	cmd := exec.CommandContext(ctx, logsAWSCLI, args...) //nolint:gosec // fixed program; args are argv, no shell
	logsAttachStdio(cmd)

	err = cmd.Run()
	if err != nil && ctx.Err() == nil {
		log.Error("aws logs tail exited with error: %v", err)

		return exitWith(1)
	}

	return nil
}

func logsVPS(ctx context.Context, log *shared.Logger, opts *logsVPSOpts) error {
	srv, err := server.New(server.WithConfig(), server.WithTargetContext(ctx, opts.server))
	if err != nil {
		log.Error("Failed to initialize server connection: %v", err)

		return exitWith(1)
	}
	defer logsCloseSSH(log, srv)

	deploymentServer, err := srv.Target()
	if err != nil {
		log.Error("Failed to get deployment server: %v", err)

		return exitWith(1)
	}

	logsVPSStream(ctx, log, srv, deploymentServer, opts)

	return nil
}

// logsRemoteRunner runs a command on a named server and streams its output to
// stream. *server.ServerStruct satisfies it; tests pass a fake.
type logsRemoteRunner interface {
	ExecuteCommand(ctx context.Context, serverName, command string, stream io.Writer) (string, error)
}

// logsVPSStream prints the stream header and follows the log streams opts
// selects until they end or ctx is canceled.
func logsVPSStream(
	ctx context.Context, log *shared.Logger, srv logsRemoteRunner, deploymentServer string, opts *logsVPSOpts,
) {
	agg := logs.NewAggregator(os.Stdout, opts.appName)

	fmt.Printf("\n%sNextDeploy Unified Log Stream: %s%s\n", palette.Amber.BoldFG(), opts.appName, palette.Reset())
	fmt.Println(palette.Muted.Wrap("──────────────────────────────────────────────────"))

	switch {
	case opts.showAll:
		var streams sync.WaitGroup

		// 1. App Logs.
		streams.Go(func() {
			streamAppLogs(ctx, log, srv, deploymentServer, opts, agg.GetWriter(logs.SourceApp))
		})

		// 2. Audit Logs.
		streams.Go(func() {
			logsRemoteTail(ctx, log, srv, deploymentServer, "tail -f -n 20 "+logsAuditLogPath,
				agg.GetWriter(logs.SourceAudit))
		})

		// 3. Daemon Logs.
		streams.Go(func() {
			logsRemoteTail(ctx, log, srv, deploymentServer, "tail -f -n 20 "+logsDaemonLogPath,
				agg.GetWriter(logs.SourceDaemon))
		})

		streams.Wait()
	case opts.showAudit:
		logsRemoteTail(ctx, log, srv, deploymentServer, "tail -f -n 50 "+logsAuditLogPath,
			agg.GetWriter(logs.SourceAudit))
	case opts.showDaemon:
		logsRemoteTail(ctx, log, srv, deploymentServer, "tail -f -n 50 "+logsDaemonLogPath,
			agg.GetWriter(logs.SourceDaemon))
	default:
		streamAppLogs(ctx, log, srv, deploymentServer, opts, agg.GetWriter(logs.SourceApp))
	}
}

// logsCloseSSH closes the SSH connection; a failure is only logged at debug
// level, as before.
func logsCloseSSH(log *shared.Logger, srv interface{ CloseSSHConnection() error }) {
	err := srv.CloseSSHConnection()
	if err != nil {
		log.Debug("close ssh connection: %v", err)
	}
}

// logsRemoteTail runs a streaming tail under sudo until ctx is canceled. The
// stream's end is not an error for the user, so it is only logged at debug.
func logsRemoteTail(
	ctx context.Context, log *shared.Logger, srv logsRemoteRunner, serverName, remoteCmd string, out io.Writer,
) {
	_, err := srv.ExecuteCommand(ctx, serverName, logsSudo+" "+remoteCmd, out)
	if err != nil {
		log.Debug("remote stream %q ended: %v", remoteCmd, err)
	}
}

func streamAppLogs(
	ctx context.Context,
	log *shared.Logger,
	srv logsRemoteRunner,
	serverName string,
	opts *logsVPSOpts,
	out io.Writer,
) {
	daemonCmd := logsSudo + " /usr/local/bin/nextdeployd logs --appName=" + shellQuote(opts.appName)

	serviceName, err := srv.ExecuteCommand(ctx, serverName, daemonCmd, nil)
	if err != nil {
		_, writeErr := sensitive.Fprintf(os.Stderr, "%sError querying app logs: %v%s\n",
			palette.Error.FG(), err, palette.Reset())
		if writeErr != nil {
			log.Debug("write to stderr: %v", writeErr)
		}

		return
	}

	serviceName = strings.TrimSpace(serviceName)

	if serviceName == "APP_NOT_DEPLOYED" {
		fmt.Printf("%sNo logs found.%s The application '%s' is not currently running or has been decommissioned.\n",
			palette.Warn.FG(), palette.Reset(), opts.appName)

		return
	}

	journalCmd := fmt.Sprintf("journalctl -u %s -f -n 50", shellQuote(serviceName))
	if opts.routeFilter != "" {
		// --route is user/agent input running under sudo on the server:
		// quote it and match it as a fixed string, never as shell or regex.
		journalCmd += " | grep --line-buffered -F -- " + shellQuote(opts.routeFilter)
	}

	logsRemoteTail(ctx, log, srv, serverName, journalCmd, out)
}
