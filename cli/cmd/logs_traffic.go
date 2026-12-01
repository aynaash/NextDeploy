package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/aynaash/nextdeploy/cli/internal/server"
	"github.com/aynaash/nextdeploy/shared"
	"github.com/aynaash/nextdeploy/shared/config"
	"github.com/aynaash/nextdeploy/shared/traffic"
	"github.com/spf13/cobra"
)

var logsTrafficCmd = &cobra.Command{
	Use:   "traffic",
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
  nextdeploy logs traffic --follow        # live, one labelled line per request
  nextdeploy logs traffic --json          # machine-readable (agents, MCP)`,
	Run: func(cmd *cobra.Command, args []string) {
		log := shared.PackageLogger("traffic", "🌍 TRAFFIC")
		sinceStr, _ := cmd.Flags().GetString("since")
		hostFlag, _ := cmd.Flags().GetString("host")
		allHosts, _ := cmd.Flags().GetBool("all-hosts")
		asJSON, _ := cmd.Flags().GetBool("json")
		top, _ := cmd.Flags().GetInt("top")
		follow, _ := cmd.Flags().GetBool("follow")
		noVerify, _ := cmd.Flags().GetBool("no-verify")
		envFlag, _ := cmd.Flags().GetString("environment")

		since, err := parseSince(sinceStr)
		if err != nil {
			log.Error("%v", err)
			os.Exit(1)
		}
		cfg, err := config.Load()
		if err != nil {
			log.Error("Failed to load config: %v", err)
			os.Exit(1)
		}
		if err := applyEnvironmentOverride(cfg, envFlag); err != nil {
			log.Error("%v", err)
			os.Exit(1)
		}
		if strings.ToLower(cfg.ResolveTargetType("")) == "serverless" {
			log.Error("`logs traffic` reads the VPS Caddy access log. For Cloudflare use `nextdeploy logs --since 24h`.")
			os.Exit(1)
		}

		hosts := trafficHosts(hostFlag, cfg.App.Domain.Name)
		if allHosts {
			hosts = nil
		}
		remote := buildTrafficCommand(since, hosts, top, follow, noVerify, asJSON || !follow)

		ctx := cmd.Context()
		if ctx == nil {
			ctx = context.Background()
		}
		srv, err := server.New(server.WithConfig(), server.WithSSH())
		if err != nil {
			log.Error("Failed to initialize server connection: %v", err)
			os.Exit(1)
		}
		defer srv.CloseSSHConnection()
		target, err := srv.GetDeploymentServer()
		if err != nil {
			log.Error("Failed to get deployment server: %v", err)
			os.Exit(1)
		}

		if follow {
			// The server formats live lines (or NDJSON with --json); stream as-is.
			if _, err := srv.ExecuteCommand(ctx, target, remote, os.Stdout); err != nil && ctx.Err() == nil {
				explainTrafficError(log, err)
				os.Exit(1)
			}
			return
		}

		out, err := srv.ExecuteCommand(ctx, target, remote, nil)
		if err != nil {
			explainTrafficError(log, err)
			os.Exit(1)
		}
		if asJSON {
			fmt.Print(out)
			return
		}
		var rep traffic.Report
		if err := json.Unmarshal([]byte(out), &rep); err != nil {
			log.Error("Unexpected response from the server (is nextdeployd up to date?): %v", err)
			os.Exit(1)
		}
		traffic.Format(os.Stdout, &rep, top)
	},
}

// parseSince accepts Go durations plus a "d" day suffix ("7d").
func parseSince(s string) (time.Duration, error) {
	if s == "" {
		return 24 * time.Hour, nil
	}
	if d, ok := strings.CutSuffix(s, "d"); ok {
		var n int
		if _, err := fmt.Sscanf(d, "%d", &n); err != nil || n <= 0 {
			return 0, fmt.Errorf("invalid --since %q", s)
		}
		return time.Duration(n) * 24 * time.Hour, nil
	}
	dur, err := time.ParseDuration(s)
	if err != nil || dur <= 0 {
		return 0, fmt.Errorf("invalid --since %q (use e.g. 1h, 24h, 7d)", s)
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

func buildTrafficCommand(since time.Duration, hosts []string, top int, follow, noVerify, asJSON bool) string {
	args := []string{"sudo", "/usr/local/bin/nextdeployd", "traffic"}
	if follow {
		args = append(args, "--follow")
	} else {
		args = append(args, "--since="+since.String())
	}
	if len(hosts) > 0 {
		args = append(args, shellQuote("--host="+strings.Join(hosts, ",")))
	}
	if top > 0 {
		args = append(args, fmt.Sprintf("--top=%d", top))
	}
	if noVerify {
		args = append(args, "--no-verify")
	}
	if asJSON {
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

func init() {
	logsTrafficCmd.Flags().String("since", "24h", "How far back to analyze (e.g. 1h, 24h, 7d)")
	logsTrafficCmd.Flags().String("host", "", "Comma-separated hosts (default: app domain + www variant)")
	logsTrafficCmd.Flags().Bool("all-hosts", false, "Include every site on the server")
	logsTrafficCmd.Flags().Bool("json", false, "Output JSON (report; NDJSON lines with --follow)")
	logsTrafficCmd.Flags().Int("top", 10, "Rows per section")
	logsTrafficCmd.Flags().BoolP("follow", "F", false, "Stream live requests with visitor, country and serving layer")
	logsTrafficCmd.Flags().Bool("no-verify", false, "Skip DNS verification of crawler identities")
	logsTrafficCmd.Flags().String("environment", "", "Analyze a named environment (e.g. staging)")
	logsCmd.AddCommand(logsTrafficCmd)
}
