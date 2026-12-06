//go:build !windows

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/v2/shared/traffic"
)

// testLogTime is the timestamp of every generated access-log line; it is
// within the default 24h window of the test clock.
func testLogTime() time.Time { return time.Date(2026, 12, 6, 11, 0, 0, 0, time.UTC) }

// caddyLine renders one Caddy JSON access-log entry.
func caddyLine(t *testing.T, host, uri string) string {
	t.Helper()

	line, err := json.Marshal(map[string]any{
		"level": "info", "ts": float64(testLogTime().UnixNano()) / 1e9, "msg": "handled request",
		"request": map[string]any{
			"remote_ip": "203.0.113.7", "client_ip": "203.0.113.7", "proto": "HTTP/2.0", "method": "GET",
			"host": host, "uri": uri,
			"headers": map[string][]string{"User-Agent": {"Mozilla/5.0 (X11; Linux x86_64) Firefox/120.0"}},
		},
		"duration": 0.012, "size": 1000, "status": 200,
		"resp_headers": map[string][]string{"Server": {"Caddy"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	return string(line) + "\n"
}

func writeAccessLog(t *testing.T, lines ...string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "access.log")

	err := os.WriteFile(path, []byte(strings.Join(lines, "")), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	return path
}

func TestTrafficReportJSON(t *testing.T) {
	logPath := writeAccessLog(t,
		caddyLine(t, "example.com", "/"),
		caddyLine(t, "example.com", "/about"),
		caddyLine(t, "other.com", "/"),
		"not json\n",
	)
	app := newTestCLI(t)

	code := app.exec("traffic", "--json", "--no-verify", "--host= example.com ,", "--log="+logPath)
	if code != exitOK {
		t.Fatalf("code=%d stderr=%q", code, app.errs.String())
	}

	var rep traffic.Report

	err := json.Unmarshal([]byte(app.out.String()), &rep)
	if err != nil {
		t.Fatalf("decode %q: %v", app.out.String(), err)
	}

	if rep.Requests != 2 || rep.ParseErrors != 1 || !reflect.DeepEqual(rep.Files, []string{logPath}) {
		t.Fatalf("requests=%d parseErrors=%d files=%q", rep.Requests, rep.ParseErrors, rep.Files)
	}
}

func TestTrafficReportText(t *testing.T) {
	logPath := writeAccessLog(t, caddyLine(t, "example.com", "/"))
	app := newTestCLI(t)
	app.openGeo = func(string) (*traffic.MMDBLookup, error) { return new(traffic.MMDBLookup), nil }

	code := app.exec("traffic", "--no-verify", "--top=3", "--log="+logPath)
	if code != exitOK || app.out.String() == "" {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, app.out.String(), app.errs.String())
	}
}

func TestTrafficErrors(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing", "access.log")

	app := newTestCLI(t)

	code := app.exec("traffic", "--no-verify", "--log="+missing)
	if code != exitFailure {
		t.Fatalf("code = %d", code)
	}

	if !strings.HasPrefix(app.errs.String(), "Error: cannot read "+missing+": ") ||
		!strings.HasSuffix(app.errs.String(), "\n(Caddy writes it once the first site is deployed.)\n") {
		t.Fatalf("stderr = %q", app.errs.String())
	}

	if badCode := newTestCLI(t).exec("traffic", "--bogus"); badCode != exitUsage {
		t.Fatalf("bad flag code = %d", badCode)
	}
}

func TestTrafficAnalyzeCanceled(t *testing.T) {
	logPath := writeAccessLog(t, caddyLine(t, "example.com", "/"))
	app := newTestCLI(t)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	// Analyze checks ctx after every entry, so one line is enough.
	err := app.runTraffic(ctx, []string{"--no-verify", "--log=" + logPath})
	if !errors.Is(err, context.Canceled) || err.Error() != "Error: context canceled" {
		t.Fatalf("err = %v, want the canceled analysis reported", err)
	}
}

func TestTrafficFollowJSON(t *testing.T) {
	logPath := writeAccessLog(t)
	app := newTestCLI(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan int, 1)

	go func() {
		done <- app.run(ctx, []string{"nextdeployd", "traffic", "--follow", "--json", "--no-verify", "--log=" + logPath})
	}()

	waitForOutput(t, app, logPath, caddyLine(t, "example.com", "/live"), "/live")
	cancel()

	if code := <-done; code != exitOK {
		t.Fatalf("code=%d stderr=%q", code, app.errs.String())
	}

	scanner := bufio.NewScanner(strings.NewReader(app.out.String()))
	if !scanner.Scan() {
		t.Fatal("no output")
	}

	var line liveLine

	err := json.Unmarshal(scanner.Bytes(), &line)
	if err != nil {
		t.Fatalf("decode %q: %v", scanner.Text(), err)
	}

	if line.Host != "example.com" || line.URI != "/live" || line.Status != http.StatusOK || line.DurationMs != 12 {
		t.Fatalf("line = %+v", line)
	}
}

func TestTrafficFollowText(t *testing.T) {
	logPath := writeAccessLog(t)
	app := newTestCLI(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan int, 1)

	go func() {
		done <- app.run(ctx, []string{"nextdeployd", "traffic", "--follow", "--no-verify", "--log=" + logPath})
	}()

	waitForOutput(t, app, logPath, caddyLine(t, "example.com", "/text"), "/text")
	cancel()

	if code := <-done; code != exitOK {
		t.Fatalf("code=%d stderr=%q", code, app.errs.String())
	}

	out := app.out.String()
	if !strings.HasPrefix(out, "Following "+logPath+" — Ctrl-C to stop\n") || !strings.Contains(out, "/text") {
		t.Fatalf("stdout = %q", out)
	}
}

// waitForOutput appends line to the log until the follower prints a
// line containing marker (Follow starts at the end of the file, so an early append can be
// missed), giving up after a few seconds.
func waitForOutput(t *testing.T, app *testCLI, logPath, line, marker string) {
	t.Helper()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		appendLine(t, logPath, line)

		if strings.Contains(app.out.String(), marker) {
			return
		}

		time.Sleep(20 * time.Millisecond)
	}

	t.Fatalf("follower printed nothing; stdout=%q stderr=%q", app.out.String(), app.errs.String())
}

func appendLine(t *testing.T, path, line string) {
	t.Helper()

	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600) // #nosec G304 -- test temp file
	if err != nil {
		t.Fatal(err)
	}

	_, err = file.WriteString(line)
	closeErr := file.Close()

	if err != nil || closeErr != nil {
		t.Fatal(errors.Join(err, closeErr))
	}
}

func TestTrafficFollowMissingLog(t *testing.T) {
	app := newTestCLI(t)
	missing := filepath.Join(t.TempDir(), "missing.log")

	code := app.exec("traffic", "--follow", "--json", "--no-verify", "--log="+missing)
	if code != exitFailure || !strings.HasPrefix(app.errs.String(), "Error: ") {
		t.Fatalf("code=%d stderr=%q", code, app.errs.String())
	}
}

func TestTrafficFollowEmitError(t *testing.T) {
	logPath := writeAccessLog(t)
	app := newTestCLI(t)
	opts := trafficOptions(&trafficFlags{
		since: 0, hosts: "", logPath: logPath, geoPath: "", top: 0, asJSON: true, follow: true, noVerify: true,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	done := make(chan error, 1)

	go func() {
		done <- app.runTrafficFollow(ctx, logPath, &opts, func(*traffic.Entry, traffic.Visitor, string, string) error {
			return errTestFake
		})
	}()

	for {
		select {
		case err := <-done:
			if !errors.Is(err, errTestFake) {
				t.Fatalf("err = %v, want the emitter's error", err)
			}

			return
		case <-ctx.Done():
			t.Fatal("follower never stopped on the emitter error")
		case <-time.After(20 * time.Millisecond):
			appendLine(t, logPath, caddyLine(t, "example.com", "/"))
		}
	}
}

func TestTrafficOptions(t *testing.T) {
	verify := trafficOptions(&trafficFlags{
		since: time.Hour, hosts: "a.com,b.com", logPath: "", geoPath: "", top: 5,
		asJSON: false, follow: false, noVerify: false,
	})
	if verify.Verifier == nil || verify.MaxVerify != 0 || verify.TopN != 5 ||
		!reflect.DeepEqual(verify.Hosts, []string{"a.com", "b.com"}) {
		t.Fatalf("verify options = %+v", verify)
	}

	skip := trafficOptions(&trafficFlags{
		since: 0, hosts: "", logPath: "", geoPath: "", top: 0, asJSON: false, follow: false, noVerify: true,
	})
	if skip.Verifier != nil || skip.MaxVerify != skipVerify || skip.Hosts != nil {
		t.Fatalf("no-verify options = %+v", skip)
	}
}

func TestSplitHosts(t *testing.T) {
	tests := []struct {
		name string
		csv  string
		want []string
	}{
		{name: "empty", csv: "", want: nil},
		{name: "one", csv: "a.com", want: []string{"a.com"}},
		{name: "spaces and blanks", csv: " a.com , ,b.com,", want: []string{"a.com", "b.com"}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := splitHosts(test.csv); !reflect.DeepEqual(got, test.want) {
				t.Fatalf("splitHosts(%q) = %q, want %q", test.csv, got, test.want)
			}
		})
	}
}

func TestNewLiveLine(t *testing.T) {
	entry := traffic.Entry{
		Time: testLogTime(), RemoteIP: "203.0.113.7", ClientIP: "203.0.113.7", Method: "GET", Host: "example.com",
		URI: "/x?y", Path: "/x", Proto: "HTTP/2.0", Status: http.StatusNotFound, Size: 10,
		Duration:   1500 * time.Microsecond,
		ReqHeaders: map[string][]string{"User-Agent": {"curl/8"}},
		ResHeaders: map[string][]string{"Server": {"Caddy"}},
	}

	got := newLiveLine(&entry, traffic.Visitor("human"), "because", "GB")
	if !got.Time.Equal(testLogTime()) || got.Host != "example.com" || got.URI != "/x?y" || got.Status != http.StatusNotFound ||
		got.DurationMs != 1.5 || got.Country != "GB" || got.Visitor != "human" || got.Reason != "because" ||
		got.UserAgent != "curl/8" || got.Layer != traffic.ClassifyServed(&entry).Layer {
		t.Fatalf("liveLine = %+v", got)
	}
}

func TestJSONLiveEmitterWriteError(t *testing.T) {
	emit := jsonLiveEmitter(failWriter{})

	var entry traffic.Entry

	err := emit(&entry, traffic.Visitor("human"), "", "")
	if !errors.Is(err, errTestFake) {
		t.Fatalf("err = %v", err)
	}
}

func TestWriteJSON(t *testing.T) {
	var out strings.Builder

	err := writeJSON(&out, map[string]int{"a": 1})
	if err != nil || out.String() != "{\n  \"a\": 1\n}\n" {
		t.Fatalf("out=%q err=%v", out.String(), err)
	}

	err = writeJSON(failWriter{}, 1)
	if !errors.Is(err, errTestFake) {
		t.Fatalf("err = %v", err)
	}
}

func TestParseAddr(t *testing.T) {
	tests := map[string]netip.Addr{
		"203.0.113.7":        netip.MustParseAddr("203.0.113.7"),
		"::ffff:203.0.113.7": netip.MustParseAddr("203.0.113.7"),
		"2001:db8::1":        netip.MustParseAddr("2001:db8::1"),
		"not-an-ip":          {},
	}

	for in, want := range tests {
		t.Run(in, func(t *testing.T) {
			if got := parseAddr(in); got != want {
				t.Fatalf("parseAddr(%q) = %v, want %v", in, got, want)
			}
		})
	}
}

func TestGeoIP(t *testing.T) {
	t.Run("usage", func(t *testing.T) {
		for _, argv := range [][]string{{"geoip"}, {"geoip", "refresh"}} {
			app := newTestCLI(t)

			code := app.exec(argv...)
			if code != exitUsage || app.errs.String() != "Usage: nextdeployd geoip update [--path=<file>]\n" {
				t.Fatalf("%q: code=%d stderr=%q", argv, code, app.errs.String())
			}
		}
	})

	t.Run("bad flag", func(t *testing.T) {
		if code := newTestCLI(t).exec("geoip", "update", "--bogus"); code != exitUsage {
			t.Fatalf("code = %d", code)
		}
	})

	t.Run("success", func(t *testing.T) {
		app := newTestCLI(t)

		var (
			gotPath string
			gotNow  time.Time
			hasDL   bool
		)

		app.updateGeoDB = func(ctx context.Context, client *http.Client, path string, now time.Time) (string, error) {
			_, hasDL = ctx.Deadline()
			gotPath, gotNow = path, now

			if client != nil {
				t.Error("expected the library's default client")
			}

			return "https://example.test/db.mmdb.gz", nil
		}

		code := app.exec("geoip", "update", "--path=/tmp/geo.mmdb")
		if code != exitOK || !hasDL || gotPath != "/tmp/geo.mmdb" || !gotNow.Equal(app.now()) {
			t.Fatalf("code=%d deadline=%v path=%q now=%v", code, hasDL, gotPath, gotNow)
		}

		want := "GeoIP database updated from https://example.test/db.mmdb.gz → /tmp/geo.mmdb\n" +
			traffic.GeoAttribution + "\n"
		if app.out.String() != want {
			t.Fatalf("stdout = %q", app.out.String())
		}
	})

	t.Run("failure", func(t *testing.T) {
		app := newTestCLI(t)
		app.updateGeoDB = func(context.Context, *http.Client, string, time.Time) (string, error) {
			return "", errTestFake
		}

		code := app.exec("geoip", "update")
		want := "GeoIP update failed (existing database, if any, is unchanged): fake failure\n"

		if code != exitFailure || app.errs.String() != want {
			t.Fatalf("code=%d stderr=%q", code, app.errs.String())
		}
	})
}
