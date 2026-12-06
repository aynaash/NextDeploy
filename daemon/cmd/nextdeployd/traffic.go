//go:build !windows

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/aynaash/nextdeploy/v2/shared/traffic"
)

const (
	defaultTrafficWindow = 24 * time.Hour
	defaultTrafficTopN   = 10
	// geoUpdateTimeout bounds the monthly DB-IP download.
	geoUpdateTimeout = 5 * time.Minute
	// skipVerify is traffic.Options.MaxVerify's "never verify crawlers" value.
	skipVerify = -1
)

// trafficFlags are the traffic subcommand options.
type trafficFlags struct {
	since    time.Duration
	hosts    string
	logPath  string
	geoPath  string
	top      int
	asJSON   bool
	follow   bool
	noVerify bool
}

func (c *cli) parseTrafficFlags(args []string) (trafficFlags, error) {
	flagSet := newFlagSet(cmdTraffic, c.stderr)
	since := flagSet.Duration("since", defaultTrafficWindow, "Analyze this far back (e.g. 1h, 24h, 168h)")
	hosts := flagSet.String("host", "", "Comma-separated hostnames to include (default: all sites on this server)")
	asJSON := flagSet.Bool("json", false, "Emit the report as JSON (NDJSON per request with --follow)")
	top := flagSet.Int("top", defaultTrafficTopN, "Rows per section")
	follow := flagSet.Bool("follow", false, "Stream new requests live, each labeled with visitor/country/layer")
	logPath := flagSet.String("log", traffic.DefaultAccessLog, "Caddy JSON access log")
	geoPath := flagSet.String("geo-db", traffic.DefaultGeoDBPath,
		"Country .mmdb database (DB-IP Lite / GeoLite2-Country)")
	noVerify := flagSet.Bool("no-verify", false, "Skip DNS verification of crawler identities (no network lookups)")

	err := parseFlags(flagSet, args)
	if err != nil {
		return trafficFlags{
			since: 0, hosts: "", logPath: "", geoPath: "", top: 0, asJSON: false, follow: false, noVerify: false,
		}, err
	}

	return trafficFlags{
		since:    *since,
		hosts:    *hosts,
		logPath:  *logPath,
		geoPath:  *geoPath,
		top:      *top,
		asJSON:   *asJSON,
		follow:   *follow,
		noVerify: *noVerify,
	}, nil
}

// runTraffic analyzes Caddy's access log in-process on the host. It runs
// locally (not via the daemon socket) so raw visitor IPs never leave the box
// except as the suspects list the operator asked for.
func (c *cli) runTraffic(ctx context.Context, args []string) error {
	flags, err := c.parseTrafficFlags(args)
	if err != nil {
		return err
	}

	sigCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()

	opts := trafficOptions(&flags)

	geo, err := c.openGeo(flags.geoPath)
	if err == nil {
		opts.Geo = geo

		defer c.closeGeo(geo)
	}

	if flags.follow {
		return c.runTrafficFollow(sigCtx, flags.logPath, &opts, c.liveEmitter(&flags))
	}

	return c.runTrafficReport(sigCtx, &flags, &opts)
}

// trafficOptions turns the flags into analyzer options (Geo is set by the caller).
func trafficOptions(flags *trafficFlags) traffic.Options {
	opts := traffic.Options{
		Since:     time.Time{},
		Until:     time.Time{},
		Hosts:     splitHosts(flags.hosts),
		Geo:       nil,
		Verifier:  nil,
		MaxVerify: 0,
		TopN:      flags.top,
	}

	if flags.noVerify {
		opts.MaxVerify = skipVerify
	} else {
		opts.Verifier = traffic.NewDNSVerifier()
	}

	return opts
}

// splitHosts parses a comma-separated host list, dropping blanks.
func splitHosts(csv string) []string {
	var hosts []string

	for host := range strings.SplitSeq(csv, ",") {
		host = strings.TrimSpace(host)
		if host != "" {
			hosts = append(hosts, host)
		}
	}

	return hosts
}

// runTrafficReport analyzes the log and its rotated siblings over the --since window.
func (c *cli) runTrafficReport(ctx context.Context, flags *trafficFlags, opts *traffic.Options) error {
	opts.Since = c.now().Add(-flags.since)

	paths, err := traffic.DiscoverLogs(flags.logPath, opts.Since)
	if err != nil {
		return fail(err, "Error: cannot read %s: %v\n(Caddy writes it once the first site is deployed.)",
			flags.logPath, err)
	}

	src := &traffic.FileSource{Paths: paths, ParseErrors: 0}

	rep, err := traffic.Analyze(ctx, src.Source(), opts)
	if err != nil {
		return fail(err, "Error: %v", err)
	}

	rep.Files = paths
	rep.ParseErrors = src.ParseErrors

	if flags.asJSON {
		return writeJSON(c.stdout, rep)
	}

	err = traffic.Format(c.stdout, rep, flags.top)
	if err != nil {
		return fmt.Errorf("print traffic report: %w", err)
	}

	return nil
}

// liveLine is one NDJSON record of `traffic --follow --json`.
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

// liveEmitter writes one classified request of `traffic --follow`.
type liveEmitter func(entry *traffic.Entry, visitor traffic.Visitor, reason, country string) error

// liveEmitter picks NDJSON or the text table (printing the table header).
func (c *cli) liveEmitter(flags *trafficFlags) liveEmitter {
	if flags.asJSON {
		return jsonLiveEmitter(c.stdout)
	}

	c.stdout.printf("Following %s — Ctrl-C to stop\n", flags.logPath)
	c.stdout.printf("%-8s  %-3s %-13s %-22s %3s %-6s %-48s %6s  %s\n",
		"time", "cc", "visitor", "served by", "st", "method", "uri", "dur", "user agent")

	return c.textLiveEmitter
}

func (c *cli) textLiveEmitter(entry *traffic.Entry, visitor traffic.Visitor, _, country string) error {
	c.stdout.printf("%s\n", traffic.FormatLive(entry, visitor, country))

	return nil
}

func jsonLiveEmitter(out io.Writer) liveEmitter {
	enc := json.NewEncoder(out)

	return func(entry *traffic.Entry, visitor traffic.Visitor, reason, country string) error {
		err := enc.Encode(newLiveLine(entry, visitor, reason, country))
		if err != nil {
			return fmt.Errorf("encode live line: %w", err)
		}

		return nil
	}
}

func newLiveLine(entry *traffic.Entry, visitor traffic.Visitor, reason, country string) liveLine {
	served := traffic.ClassifyServed(entry)

	return liveLine{
		Time:       entry.Time,
		Host:       entry.Host,
		Method:     entry.Method,
		URI:        entry.URI,
		Status:     entry.Status,
		DurationMs: float64(entry.Duration) / float64(time.Millisecond),
		Country:    country,
		Visitor:    visitor,
		Reason:     reason,
		Layer:      served.Layer,
		Handler:    served.Handler,
		Cache:      served.Cache,
		Fallback:   served.Fallback,
		UserAgent:  entry.UserAgent(),
	}
}

// runTrafficFollow streams new log entries until ctx is canceled.
func (c *cli) runTrafficFollow(ctx context.Context, logPath string, opts *traffic.Options, emit liveEmitter) error {
	live := traffic.NewLive(opts)

	err := traffic.Follow(ctx, logPath, c.followPoll, func(entry traffic.Entry) error {
		if !live.Accept(&entry) {
			return nil
		}

		visitor, reason, country := live.Classify(ctx, &entry)

		return emit(&entry, visitor, reason, country)
	})
	if err != nil {
		return fail(err, "Error: %v", err)
	}

	return nil
}

// runGeoIP is `nextdeployd geoip update`: it refreshes the DB-IP Lite
// country database (run monthly by the cron job prepare installs).
func (c *cli) runGeoIP(ctx context.Context, args []string) error {
	if len(args) == 0 || args[0] != cmdUpdate {
		return &exitError{
			cause: errGeoIPUsage,
			text:  "Usage: nextdeployd geoip update [--path=<file>]",
			code:  exitUsage,
		}
	}

	flagSet := newFlagSet("geoip update", c.stderr)
	path := flagSet.String("path", traffic.DefaultGeoDBPath, "Where to write the .mmdb")

	err := parseFlags(flagSet, args[1:])
	if err != nil {
		return err
	}

	updateCtx, cancel := context.WithTimeout(ctx, geoUpdateTimeout)
	defer cancel()

	url, err := c.updateGeoDB(updateCtx, nil, *path, c.now().UTC())
	if err != nil {
		return fail(err, "GeoIP update failed (existing database, if any, is unchanged): %v", err)
	}

	c.stdout.printf("GeoIP database updated from %s → %s\n%s\n", url, *path, traffic.GeoAttribution)

	return nil
}

// writeJSON writes v as indented JSON, the format of every --json report.
func writeJSON(out io.Writer, v any) error {
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")

	err := enc.Encode(v)
	if err != nil {
		return fail(err, "Error: encode JSON: %v", err)
	}

	return nil
}

func parseAddr(ip string) netip.Addr {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return netip.Addr{}
	}

	return addr.Unmap()
}
