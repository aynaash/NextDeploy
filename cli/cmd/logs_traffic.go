package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/aynaash/nextdeploy/v2/shared"
	"github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/traffic"
)

const (
	// logsTrafficLoggerTag is the display name of the `logs traffic` logger.
	logsTrafficLoggerTag = "🌍 TRAFFIC"
	// logsDay is one day, the unit of the "7d" --since suffix.
	logsDay = 24 * time.Hour
	// maxSinceDays is the most days a time.Duration can hold (about 292
	// years); a larger "<n>d" would overflow.
	maxSinceDays = uint64(math.MaxInt64 / int64(logsDay))
	// logsTrafficDefaultTop is the default --top for `logs traffic`.
	logsTrafficDefaultTop = 10
	// logsDaemonTraffic is nextdeployd's traffic subcommand.
	logsDaemonTraffic = "traffic"
)

var errLogsInvalidSince = errors.New("invalid --since")

// logsTrafficFlags holds the flags of the `logs traffic` command.
type logsTrafficFlags struct {
	since       string
	host        string
	allHosts    bool
	asJSON      bool
	top         int
	follow      bool
	noVerify    bool
	environment string
	server      string
}

// logsTrafficRequest is what buildTrafficCommand asks the daemon for.
type logsTrafficRequest struct {
	since    time.Duration
	hosts    []string
	top      int
	follow   bool
	noVerify bool
	asJSON   bool
}

// newLogsTrafficCmd returns a fresh `logs traffic` command.
func newLogsTrafficCmd() *cobra.Command {
	var flags logsTrafficFlags

	cmd := &cobra.Command{
		Use:   cmdTraffic,
		Short: "VPS: who is hitting your app — humans vs verified/fake bots vs scanners, by country and serving layer",
		Long: `Analyzes Caddy's access log on the VPS and labels every request:

  Visitor   human · verified-bot (DNS-proven Google/Bing/Apple…) · declared-bot ·
            fake-bot (claims a crawler identity its IP doesn't own) · scanner · automation
  Served by caddy-static · go-sidecar (go-html/go-rsc/go-image, HIT/STALE) ·
            node (+ why the sidecar forwarded) · node-direct · blocked · caddy-error
  Country   Cloudflare's CF-IPCountry (only when the request really came from
            Cloudflare), else the DB-IP Lite database installed by prepare.

The analysis runs on the server; only the summary (and the IPs of fake/hostile
clients) comes back over SSH.

Examples:
  nextdeploy logs traffic                 # last 24h for this app's domain
  nextdeploy logs traffic --since 7d --top 20
  nextdeploy logs traffic --follow        # live, one labeled line per request
  nextdeploy logs traffic --json          # machine-readable (agents, MCP)`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runLogsTraffic(cmd, &flags, defaultRemoteCommandDeps().withServer(flags.server))
		},
	}

	flagSet := cmd.Flags()
	flagSet.StringVar(&flags.since, "since", "24h", "How far back to analyze (e.g. 1h, 24h, 7d)")
	flagSet.StringVar(&flags.host, "host", "", "Comma-separated hosts (default: app domain + www variant)")
	flagSet.BoolVar(&flags.allHosts, "all-hosts", false, "Include every site on the server")
	flagSet.BoolVar(&flags.asJSON, "json", false, "Output JSON (report; NDJSON lines with --follow)")
	flagSet.IntVar(&flags.top, "top", logsTrafficDefaultTop, "Rows per section")
	flagSet.BoolVarP(&flags.follow, "follow", "F", false, "Stream live requests with visitor, country and serving layer")
	flagSet.BoolVar(&flags.noVerify, "no-verify", false, "Skip DNS verification of crawler identities")
	flagSet.StringVar(&flags.environment, "environment", "", "Analyze a named environment (e.g. staging)")
	addServerFlag(cmd, &flags.server)

	return cmd
}

func runLogsTraffic(cmd *cobra.Command, flags *logsTrafficFlags, deps remoteCommandDeps) error {
	log := shared.PackageLogger(cmdTraffic, logsTrafficLoggerTag)

	since, err := parseSince(flags.since)
	if err != nil {
		log.Error("%v", err)

		return exitWith(1)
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

	if strings.ToLower(cfg.ResolveTargetType("")) == targetServerless {
		log.Error("`logs traffic` reads the VPS Caddy access log. For Cloudflare use `nextdeploy logs --since 24h`.")

		return exitWith(1)
	}

	hosts := trafficHosts(flags.host, cfg.App.Domain.Name)
	if flags.allHosts {
		hosts = nil
	}

	remote := buildTrafficCommand(&logsTrafficRequest{
		since:    since,
		hosts:    hosts,
		top:      flags.top,
		follow:   flags.follow,
		noVerify: flags.noVerify,
		asJSON:   flags.asJSON || !flags.follow,
	})

	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}

	return logsTrafficRun(ctx, log, remote, flags, deps)
}

// logsTrafficRun runs the remote traffic analysis over SSH and prints it.
func logsTrafficRun(
	ctx context.Context, log *shared.Logger, remote string, flags *logsTrafficFlags, deps remoteCommandDeps,
) error {
	srv, err := deps.openSSH(deps.server)
	if err != nil {
		log.Error("Failed to initialize server connection: %v", err)

		return exitWith(1)
	}

	defer func() {
		cerr := srv.CloseSSHConnection()
		if cerr != nil {
			log.Error("Failed to close ssh connection %v:", cerr)
		}
	}()

	target, err := srv.Target()
	if err != nil {
		log.Error("Failed to get deployment server: %v", err)

		return exitWith(1)
	}

	if flags.follow {
		// The server formats live lines (or NDJSON with --json); stream as-is.
		_, followErr := srv.ExecuteCommand(ctx, target, remote, os.Stdout)
		if followErr != nil && ctx.Err() == nil {
			explainTrafficError(log, followErr)

			return exitWith(1)
		}

		return nil
	}

	out, err := srv.ExecuteCommand(ctx, target, remote, nil)
	if err != nil {
		explainTrafficError(log, err)

		return exitWith(1)
	}

	if flags.asJSON {
		fmt.Print(out)

		return nil
	}

	return printTrafficReport(log, os.Stdout, out, flags.top)
}

// printTrafficReport decodes the server's JSON report and renders it to writer.
func printTrafficReport(log *shared.Logger, writer io.Writer, body string, top int) error {
	var rep traffic.Report

	err := json.Unmarshal([]byte(body), &rep)
	if err != nil {
		log.Error("Unexpected response from the server (is nextdeployd up to date?): %v", err)

		return exitWith(1)
	}

	err = traffic.Format(writer, &rep, top)
	if err != nil {
		log.Error("%v", err)

		return exitWith(1)
	}

	return nil
}

// parseSince accepts Go durations plus a "d" day suffix ("7d").
func parseSince(value string) (time.Duration, error) {
	if value == "" {
		return logsDay, nil
	}

	if days, ok := strings.CutSuffix(value, "d"); ok {
		// ParseUint in base 10 takes digits only: no sign, no trailing
		// junk. fmt.Sscanf("%d") stopped at the first non-digit, so "3xd"
		// meant 3 days. The bound keeps count days inside time.Duration.
		count, err := strconv.ParseUint(days, 10, 64)
		if err != nil || count == 0 || count > maxSinceDays {
			return 0, fmt.Errorf("%w %q", errLogsInvalidSince, value)
		}

		return time.Duration(count) * logsDay, nil
	}

	dur, err := time.ParseDuration(value)
	if err != nil || dur <= 0 {
		return 0, fmt.Errorf("%w %q (use e.g. 1h, 24h, 7d)", errLogsInvalidSince, value)
	}

	return dur, nil
}

// trafficHosts mirrors the Caddy site block, which serves both the apex and
// the www variant of the configured domain.
func trafficHosts(flag, domain string) []string {
	if flag != "" {
		var out []string

		for h := range strings.SplitSeq(flag, ",") {
			if h = strings.ToLower(strings.TrimSpace(h)); h != "" {
				out = append(out, h)
			}
		}

		return out
	}

	domain = strings.ToLower(strings.TrimSpace(domain))
	if domain == "" {
		return nil
	}

	if root, ok := strings.CutPrefix(domain, "www."); ok {
		return []string{domain, root}
	}

	return []string{domain, "www." + domain}
}

func buildTrafficCommand(req *logsTrafficRequest) string {
	args := []string{logsSudo, "/usr/local/bin/nextdeployd", logsDaemonTraffic}
	if req.follow {
		args = append(args, "--follow")
	} else {
		args = append(args, "--since="+req.since.String())
	}

	if len(req.hosts) > 0 {
		args = append(args, shellQuote("--host="+strings.Join(req.hosts, ",")))
	}

	if req.top > 0 {
		args = append(args, fmt.Sprintf("--top=%d", req.top))
	}

	if req.noVerify {
		args = append(args, "--no-verify")
	}

	if req.asJSON {
		args = append(args, "--json")
	}

	return strings.Join(args, " ")
}

func explainTrafficError(log *shared.Logger, err error) {
	msg := err.Error()
	if strings.Contains(msg, "Unknown command: traffic") {
		log.Error("The server's nextdeployd predates `traffic`. Run `nextdeploy upgrade-daemon`, then retry.")

		return
	}

	log.Error("Traffic analysis failed: %v", err)
}
