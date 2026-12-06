//go:build !windows

package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/netip"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/aynaash/nextdeploy/shared/traffic"
)

// handleTrafficSubcommand analyzes Caddy's access log in-process on the host.
// It runs locally (not via the daemon socket) so raw visitor IPs never leave
// the box except as the suspects list the operator asked for.
func handleTrafficSubcommand() {
	fs := flag.NewFlagSet("traffic", flag.ExitOnError)
	since := fs.Duration("since", 24*time.Hour, "Analyze this far back (e.g. 1h, 24h, 168h)")
	hosts := fs.String("host", "", "Comma-separated hostnames to include (default: all sites on this server)")
	asJSON := fs.Bool("json", false, "Emit the report as JSON (NDJSON per request with --follow)")
	top := fs.Int("top", 10, "Rows per section")
	follow := fs.Bool("follow", false, "Stream new requests live, each labeled with visitor/country/layer")
	logPath := fs.String("log", traffic.DefaultAccessLog, "Caddy JSON access log")
	geoPath := fs.String("geo-db", traffic.DefaultGeoDBPath, "Country .mmdb database (DB-IP Lite / GeoLite2-Country)")
	noVerify := fs.Bool("no-verify", false, "Skip DNS verification of crawler identities (no network lookups)")
	_ = fs.Parse(os.Args[2:])

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()

	opts := traffic.Options{TopN: *top}

	if *hosts != "" {
		for h := range strings.SplitSeq(*hosts, ",") {
			if h = strings.TrimSpace(h); h != "" {
				opts.Hosts = append(opts.Hosts, h)
			}
		}
	}

	if geo, err := traffic.OpenMMDB(*geoPath); err == nil {
		opts.Geo = geo
		defer geo.Close()
	}

	if *noVerify {
		opts.MaxVerify = -1
	} else {
		opts.Verifier = traffic.NewDNSVerifier()
	}

	if *follow {
		runTrafficFollow(ctx, *logPath, opts, *asJSON)

		return
	}

	opts.Since = time.Now().Add(-*since)

	paths, err := traffic.DiscoverLogs(*logPath, opts.Since)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: cannot read %s: %v\n(Caddy writes it once the first site is deployed.)\n", *logPath, err)
		os.Exit(1)
	}

	src := &traffic.FileSource{Paths: paths}

	rep, err := traffic.Analyze(ctx, src.Source(), opts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}

	rep.Files = paths
	rep.ParseErrors = src.ParseErrors

	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(rep)

		return
	}

	traffic.Format(os.Stdout, rep, *top)
}

type liveLine struct {
	Time       time.Time       `json:"time"`
	Host       string          `json:"host"`
	Method     string          `json:"method"`
	URI        string          `json:"uri"`
	Status     int             `json:"status"`
	DurationMs float64         `json:"duration_ms"`
	Country    string          `json:"country,omitempty"`
	Visitor    traffic.Visitor `json:"visitor"`
	Reason     string          `json:"reason,omitempty"`
	Layer      traffic.Layer   `json:"layer"`
	Handler    string          `json:"handler,omitempty"`
	Cache      string          `json:"cache,omitempty"`
	Fallback   string          `json:"fallback,omitempty"`
	UserAgent  string          `json:"user_agent,omitempty"`
}

func runTrafficFollow(ctx context.Context, logPath string, opts traffic.Options, asJSON bool) {
	live := traffic.NewLive(opts)
	enc := json.NewEncoder(os.Stdout)

	if !asJSON {
		fmt.Printf("Following %s — Ctrl-C to stop\n", logPath)
		fmt.Printf("%-8s  %-3s %-13s %-22s %3s %-6s %-48s %6s  %s\n", "time", "cc", "visitor", "served by", "st", "method", "uri", "dur", "user agent")
	}

	err := traffic.Follow(ctx, logPath, 0, func(e traffic.Entry) error {
		if !live.Accept(e) {
			return nil
		}

		v, reason, country := live.Classify(ctx, e)
		if asJSON {
			s := traffic.ClassifyServed(e)

			return enc.Encode(liveLine{
				Time: e.Time, Host: e.Host, Method: e.Method, URI: e.URI, Status: e.Status,
				DurationMs: float64(e.Duration) / float64(time.Millisecond), Country: country,
				Visitor: v, Reason: reason, Layer: s.Layer, Handler: s.Handler, Cache: s.Cache,
				Fallback: s.Fallback, UserAgent: e.UserAgent(),
			})
		}

		fmt.Println(traffic.FormatLive(e, v, country))

		return nil
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

// handleGeoIPSubcommand: `nextdeployd geoip update` refreshes the DB-IP Lite
// country database (run monthly by the cron job prepare installs).
func handleGeoIPSubcommand() {
	if len(os.Args) < 3 || os.Args[2] != "update" {
		fmt.Fprintln(os.Stderr, "Usage: nextdeployd geoip update [--path=<file>]")
		os.Exit(2)
	}

	fs := flag.NewFlagSet("geoip update", flag.ExitOnError)
	path := fs.String("path", traffic.DefaultGeoDBPath, "Where to write the .mmdb")
	_ = fs.Parse(os.Args[3:])

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	url, err := traffic.UpdateGeoDB(ctx, nil, *path, time.Now().UTC())
	if err != nil {
		fmt.Fprintf(os.Stderr, "GeoIP update failed (existing database, if any, is unchanged): %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("GeoIP database updated from %s → %s\n%s\n", url, *path, traffic.GeoAttribution)
}

func parseAddr(ip string) netip.Addr {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return netip.Addr{}
	}

	return a.Unmap()
}
