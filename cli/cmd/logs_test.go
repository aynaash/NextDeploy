package cmd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/v2/cli/internal/logs"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

var (
	errLogsTestWrite  = errors.New("write refused")
	errLogsTestRemote = errors.New("ssh: connection lost")
)

// logsTestNDJSON is a three-request Cloudflare Workers export: one OK, one
// app exception and one NextDeploy cache failure.
const logsTestNDJSON = `{"source":{"level":"info","message":"ok"},"timestamp":1795699980000,` +
	`"$workers":{"event":{"request":{"method":"GET","url":"https://example.com/ok","cf":{"country":"US"}},` +
	`"response":{"status":200}},"outcome":"ok"},"$metadata":{"requestId":"r1"}}
{"source":{"level":"error","message":"TypeError: boom"},"timestamp":1795699985000,` +
	`"$workers":{"event":{"request":{"method":"POST","url":"https://example.com/api/submit","cf":{"country":"DE"}},` +
	`"response":{"status":500}},"outcome":"exception"},"$metadata":{"requestId":"r2"}}
{"source":{"level":"error","message":"[nextcompile cacheHandler R2 put failed] err"},` +
	`"timestamp":"2026-11-26T13:33:16.836Z","$workers":{"event":{"request":{"method":"GET",` +
	`"url":"https://example.com/routes/isr","cf":{"country":"KE"}},"response":{"status":500}},"outcome":"ok"},` +
	`"$metadata":{"requestId":"r3"}}
`

// logsTestExportFile writes logsTestNDJSON to a temp file and returns its path.
func logsTestExportFile(t *testing.T) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "export.ndjson")

	err := os.WriteFile(path, []byte(logsTestNDJSON), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	return path
}

// logsTestFakeBins makes a PATH dir holding a shell script for each name. Each
// script appends its own name and arguments, one per line, to the returned
// args file and exits with exitCode. PATH is set to only that dir.
func logsTestFakeBins(t *testing.T, exitCode int, names ...string) (argsFile string) {
	t.Helper()

	if runtime.GOOS == "windows" {
		t.Skip("fake executables are shell scripts")
	}

	binDir := t.TempDir()
	argsFile = filepath.Join(t.TempDir(), "args.txt")

	for _, name := range names {
		script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' %q \"$@\" >> %q\nexit %d\n", name, argsFile, exitCode)

		err := os.WriteFile(filepath.Join(binDir, name), []byte(script), 0o700) //nolint:gosec // test executable
		if err != nil {
			t.Fatal(err)
		}
	}

	t.Setenv("PATH", binDir)

	return argsFile
}

// logsTestReadArgs returns the lines a fake executable recorded.
func logsTestReadArgs(t *testing.T, argsFile string) []string {
	t.Helper()

	data, err := os.ReadFile(filepath.Clean(argsFile))
	if err != nil {
		t.Fatalf("fake executable never ran: %v", err)
	}

	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

// logsTestNoCloudflareCreds makes sure no real Cloudflare token can be found,
// so provider initialization fails before any network call.
func logsTestNoCloudflareCreds(t *testing.T) {
	t.Helper()

	t.Setenv("HOME", t.TempDir())

	for _, name := range []string{
		"CLOUDFLARE_API_TOKEN", "CLOUDFLARE_ACCOUNT_ID", "R2_ACCESS_KEY_ID", "R2_SECRET_ACCESS_KEY",
		"R2_PARENT_ACCESS_KEY_ID",
	} {
		t.Setenv(name, "")
	}
}

// logsTestServerlessConfig is a config for provider with the given app name.
func logsTestServerlessConfig(provider string) *config.NextDeployConfig {
	cfg := new(config.NextDeployConfig)
	cfg.TargetType = targetServerless
	cfg.App.Name = "Shop"
	cfg.App.Environment = "staging"
	cfg.Serverless = new(config.ServerlessConfig)
	cfg.Serverless.Provider = provider

	return cfg
}

// logsTestOpts are serverless log options with only the route set.
func logsTestOpts(route string) *serverlessLogOpts {
	return &serverlessLogOpts{
		RouteFilter: route, OwnerFilter: "", ErrorsOnly: false, Raw: false, Since: 0,
		OutPath: "", TopN: logsDefaultTop, AsJSON: false, ShowAll: false,
	}
}

func TestNewLogsCmdShape(t *testing.T) {
	t.Parallel()

	cmd := newLogsCmd()

	for _, flag := range []string{
		"route", "errors", "owner", "raw", "since", "file", "out", "top", "json",
		"audit", "daemon", "all", "environment",
	} {
		if cmd.Flags().Lookup(flag) == nil {
			t.Errorf("logs is missing --%s", flag)
		}
	}

	subs := make([]string, 0, len(cmd.Commands()))
	for _, sub := range cmd.Commands() {
		subs = append(subs, sub.Name())
	}

	for _, want := range []string{"analyze", "traffic", "explain"} {
		if !slices.Contains(subs, want) {
			t.Errorf("logs is missing subcommand %q (have %v)", want, subs)
		}
	}
}

func TestLogsAnalyzeCmdJSON(t *testing.T) {
	export := logsTestExportFile(t)

	cmd := newLogsAnalyzeCmd()
	cmd.SetArgs([]string{export, "--json"})

	stdout, _ := rootTestCaptureOutput(t, func() {
		err := cmd.Execute()
		if err != nil {
			t.Errorf("logs analyze --json: %v", err)
		}
	})

	var rep logs.AnalysisReport

	err := json.Unmarshal([]byte(stdout), &rep)
	if err != nil {
		t.Fatalf("stdout is not a JSON report: %v\n%s", err, stdout)
	}

	if rep.DistinctRequests != 2 {
		t.Errorf("DistinctRequests = %d, want 2 (the two errors)", rep.DistinctRequests)
	}
}

func TestRunLogsAnalyzeWritesOutAndRaw(t *testing.T) {
	export := logsTestExportFile(t)
	outPath := filepath.Join(t.TempDir(), "merged.ndjson")

	flags := &logsAnalyzeFlags{
		route: "", owner: "app", out: outPath, top: 5, asJSON: false, raw: true, allLevels: false,
	}

	stdout, _ := rootTestCaptureOutput(t, func() {
		err := runLogsAnalyze(export, flags)
		if err != nil {
			t.Errorf("runLogsAnalyze: %v", err)
		}
	})

	if !strings.Contains(stdout, "MERGED REQUEST RECORDS") || !strings.Contains(stdout, "r2") {
		t.Errorf("--raw output missing the merged records:\n%s", stdout)
	}

	if !strings.Contains(stdout, "Wrote 1 classified records to "+outPath) {
		t.Errorf("output does not report the --out file:\n%s", stdout)
	}

	data, err := os.ReadFile(filepath.Clean(outPath))
	if err != nil {
		t.Fatal(err)
	}

	if lines := strings.Count(strings.TrimSpace(string(data)), "\n") + 1; lines != 1 {
		t.Errorf("--out has %d records, want 1 (owner=app):\n%s", lines, data)
	}
}

func TestRunLogsAnalyzeFailures(t *testing.T) {
	export := logsTestExportFile(t)

	tests := []struct {
		name     string
		file     string
		owner    string
		out      string
		wantLogs string
	}{
		{name: "bad owner", file: export, owner: "martians", out: "", wantLogs: "invalid owner"},
		{
			name: "missing file", file: filepath.Join(t.TempDir(), "nope.json"), owner: "", out: "",
			wantLogs: "Log analysis failed",
		},
		{
			name: "bad out dir", file: export, owner: "", out: filepath.Join(t.TempDir(), "missing", "out.ndjson"),
			wantLogs: "create output file",
		},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			flags := &logsAnalyzeFlags{
				route: "", owner: tcase.owner, out: tcase.out, top: 5, asJSON: false, raw: false, allLevels: false,
			}

			var err error

			_, stderr := rootTestCaptureOutput(t, func() { err = runLogsAnalyze(tcase.file, flags) })
			if rootTestExitCode(err) != 1 {
				t.Errorf("err = %v, want exit 1", err)
			}

			if !strings.Contains(stderr, tcase.wantLogs) {
				t.Errorf("stderr = %q, want it to contain %q", stderr, tcase.wantLogs)
			}
		})
	}
}

// logsTestFlags are the `logs` flags with the defaults cobra would set.
func logsTestFlags() *logsFlags {
	flags := new(logsFlags)
	flags.top = logsDefaultTop

	return flags
}

func TestRunLogsFileFlag(t *testing.T) {
	flags := logsTestFlags()
	flags.file = logsTestExportFile(t)
	flags.asJSON = true

	stdout, _ := rootTestCaptureOutput(t, func() {
		err := runLogs(newLogsCmd(), flags)
		if err != nil {
			t.Errorf("runLogs --file: %v", err)
		}
	})

	if !strings.Contains(stdout, `"distinctRequests": 2`) {
		t.Errorf("--file --json output:\n%s", stdout)
	}
}

func TestRunLogsEarlyFailures(t *testing.T) {
	tests := []struct {
		name     string
		yaml     string
		mutate   func(*logsFlags)
		wantLogs string
	}{
		{name: "bad owner", yaml: "", mutate: func(f *logsFlags) { f.owner = "x" }, wantLogs: "invalid owner"},
		{name: "no config", yaml: "", mutate: func(*logsFlags) {}, wantLogs: "Failed to load config"},
		{
			name: "bad environment", yaml: "app:\n  name: shop\n",
			mutate: func(f *logsFlags) { f.environment = "Not_Valid" }, wantLogs: "lowercase letters",
		},
		{
			name: "missing serverless block", yaml: "target_type: serverless\napp:\n  name: shop\n",
			mutate: func(*logsFlags) {}, wantLogs: "'serverless' config block is missing",
		},
		{
			name: "unsupported provider", yaml: "target_type: serverless\napp:\n  name: shop\nserverless:\n  provider: gcp\n",
			mutate: func(f *logsFlags) { f.audit = true }, wantLogs: `serverless.provider "gcp" is not valid: use aws or cloudflare`,
		},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			rootTestProject(t, tcase.yaml)

			flags := logsTestFlags()
			tcase.mutate(flags)

			var err error

			_, stderr := rootTestCaptureOutput(t, func() { err = runLogs(newLogsCmd(), flags) })
			if rootTestExitCode(err) != 1 {
				t.Errorf("err = %v, want exit 1", err)
			}

			if !strings.Contains(stderr, tcase.wantLogs) {
				t.Errorf("stderr = %q, want it to contain %q", stderr, tcase.wantLogs)
			}
		})
	}
}

func TestLogsAWSRunsAWSCLI(t *testing.T) {
	tests := []struct {
		name       string
		region     string
		cloudRegon string
		route      string
		wantArgs   []string
	}{
		{
			name: "serverless region and route", region: "eu-west-1", cloudRegon: "", route: "/api",
			wantArgs: []string{
				"aws", "logs", "tail", "/aws/lambda/shop-staging", "--follow", "--filter-pattern", "/api",
				"--region", "eu-west-1",
			},
		},
		{
			name: "cloud provider region", region: "", cloudRegon: "us-east-2", route: "",
			wantArgs: []string{"aws", "logs", "tail", "/aws/lambda/shop-staging", "--follow", "--region", "us-east-2"},
		},
		{
			name: "no region", region: "", cloudRegon: "", route: "",
			wantArgs: []string{"aws", "logs", "tail", "/aws/lambda/shop-staging", "--follow"},
		},
	}

	// One fake binary for every case: macOS scans each new executable on its
	// first run, which costs about half a second.
	argsFile := logsTestFakeBins(t, 0, "aws")

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			t.Cleanup(func() {
				err := os.Remove(argsFile)
				if err != nil {
					t.Error(err)
				}
			})

			cfg := logsTestServerlessConfig(providerAWS)
			cfg.Serverless.Region = tcase.region

			if tcase.cloudRegon != "" {
				cfg.CloudProvider = new(config.CloudProviderStruct)
				cfg.CloudProvider.Region = tcase.cloudRegon
			}

			var buf bytes.Buffer

			err := logsServerless(context.Background(), rootTestLogger(&buf), cfg, logsTestOpts(tcase.route))
			if err != nil {
				t.Fatalf("logsServerless(aws): %v\n%s", err, buf.String())
			}

			if got := logsTestReadArgs(t, argsFile); !slices.Equal(got, tcase.wantArgs) {
				t.Errorf("aws argv = %q, want %q", got, tcase.wantArgs)
			}
		})
	}
}

func TestLogsAWSFailures(t *testing.T) {
	cfg := logsTestServerlessConfig(providerAWS)

	t.Run("aws not installed", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())

		var buf bytes.Buffer

		err := logsAWS(context.Background(), rootTestLogger(&buf), cfg, "")
		if rootTestExitCode(err) != 1 || !strings.Contains(buf.String(), "AWS CLI ('aws') not found") {
			t.Errorf("err = %v, log = %q", err, buf.String())
		}
	})

	t.Run("aws exits non-zero", func(t *testing.T) {
		logsTestFakeBins(t, 3, "aws")

		var buf bytes.Buffer

		err := logsAWS(context.Background(), rootTestLogger(&buf), cfg, "")
		if rootTestExitCode(err) != 1 || !strings.Contains(buf.String(), "aws logs tail exited with error") {
			t.Errorf("err = %v, log = %q", err, buf.String())
		}
	})
}

func TestFindWranglerCommand(t *testing.T) {
	tests := []struct {
		name    string
		bins    []string
		want    string
		wantErr bool
	}{
		{name: "wrangler wins", bins: []string{"wrangler", "bunx", "npx"}, want: "wrangler", wantErr: false},
		{name: "bunx before npx", bins: []string{"bunx", "npx"}, want: "bunx", wantErr: false},
		{name: "npx last", bins: []string{"npx"}, want: "npx", wantErr: false},
		{name: "nothing", bins: nil, want: "", wantErr: true},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			logsTestFakeBins(t, 0, tcase.bins...)

			got, err := findWranglerCommand()
			if got != tcase.want || (err != nil) != tcase.wantErr {
				t.Errorf("findWranglerCommand() = %q, %v; want %q, err %v", got, err, tcase.want, tcase.wantErr)
			}

			if tcase.wantErr && !errors.Is(err, errLogsWranglerNotFound) {
				t.Errorf("err = %v, want errLogsWranglerNotFound", err)
			}
		})
	}
}

func TestLogsWranglerExec(t *testing.T) {
	t.Parallel()

	tests := []struct {
		runner string
		want   []string
	}{
		{runner: "wrangler", want: []string{"wrangler", "tail", "w"}},
		{runner: "bunx", want: []string{"bunx", "wrangler", "tail", "w"}},
		{runner: "npx", want: []string{"npx", "wrangler", "tail", "w"}},
	}

	for _, tcase := range tests {
		cmd := logsWranglerExec(context.Background(), tcase.runner, []string{"tail", "w"})
		if !slices.Equal(cmd.Args, tcase.want) {
			t.Errorf("runner %s: argv = %q, want %q", tcase.runner, cmd.Args, tcase.want)
		}
	}
}

func TestLogsAttachStdio(t *testing.T) {
	t.Parallel()

	cmd := logsWranglerExec(context.Background(), "wrangler", nil)
	logsAttachStdio(cmd)

	if cmd.Stdout != os.Stdout || cmd.Stderr != os.Stderr || cmd.Stdin != os.Stdin || len(cmd.Env) == 0 {
		t.Error("logsAttachStdio must hand the terminal and environment to the child")
	}
}

func TestLogsCloudflareFallsBackToWrangler(t *testing.T) {
	logsTestNoCloudflareCreds(t)
	argsFile := logsTestFakeBins(t, 0, "bunx")

	cfg := logsTestServerlessConfig(providerCloudflare)
	opts := logsTestOpts("/api")
	opts.OutPath = filepath.Join(t.TempDir(), "tail.ndjson")

	var buf bytes.Buffer

	_, _ = rootTestCaptureOutput(t, func() {
		err := logsServerless(context.Background(), rootTestLogger(&buf), cfg, opts)
		if err != nil {
			t.Errorf("logsServerless(cloudflare): %v\n%s", err, buf.String())
		}
	})

	want := []string{"bunx", "wrangler", "tail", "shop-staging", "--search", "/api"}
	if got := logsTestReadArgs(t, argsFile); !slices.Equal(got, want) {
		t.Errorf("argv = %q, want %q", got, want)
	}

	_, err := os.Stat(opts.OutPath)
	if err != nil {
		t.Errorf("--out file was not created: %v", err)
	}
}

func TestLogsCloudflareFailures(t *testing.T) {
	logsTestNoCloudflareCreds(t)

	cfg := logsTestServerlessConfig(providerCloudflare)

	t.Run("since needs the provider", func(t *testing.T) {
		opts := logsTestOpts("")
		opts.Since = time.Hour

		var buf bytes.Buffer

		_, _ = rootTestCaptureOutput(t, func() {
			err := logsCloudflare(context.Background(), rootTestLogger(&buf), cfg, opts)
			if rootTestExitCode(err) != 1 {
				t.Errorf("err = %v, want exit 1", err)
			}
		})

		if !strings.Contains(buf.String(), "Failed to initialize Cloudflare provider") {
			t.Errorf("log = %q", buf.String())
		}
	})

	t.Run("bad out path", func(t *testing.T) {
		opts := logsTestOpts("")
		opts.OutPath = filepath.Join(t.TempDir(), "missing", "x.ndjson")

		var buf bytes.Buffer

		err := logsCloudflare(context.Background(), rootTestLogger(&buf), cfg, opts)
		if rootTestExitCode(err) != 1 || !strings.Contains(buf.String(), "Failed to create output file") {
			t.Errorf("err = %v, log = %q", err, buf.String())
		}
	})

	t.Run("no wrangler", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())

		var buf bytes.Buffer

		_, _ = rootTestCaptureOutput(t, func() {
			err := logsCloudflare(context.Background(), rootTestLogger(&buf), cfg, logsTestOpts(""))
			if rootTestExitCode(err) != 1 {
				t.Errorf("err = %v, want exit 1", err)
			}
		})

		if !strings.Contains(buf.String(), "wrangler not found") {
			t.Errorf("log = %q", buf.String())
		}
	})

	t.Run("wrangler fails", func(t *testing.T) {
		logsTestFakeBins(t, 1, "wrangler")

		var buf bytes.Buffer

		err := logsWranglerTail(context.Background(), rootTestLogger(&buf), "w", "")
		if rootTestExitCode(err) != 1 || !strings.Contains(buf.String(), "wrangler tail exited with error") {
			t.Errorf("err = %v, log = %q", err, buf.String())
		}
	})
}

// logsTestFailWriter refuses every write.
type logsTestFailWriter struct{}

func (logsTestFailWriter) Write([]byte) (int, error) { return 0, errLogsTestWrite }

// logsTestReport is a report with one merged record.
func logsTestReport() *logs.AnalysisReport {
	rep := new(logs.AnalysisReport)
	rec := new(logs.ErrRecord)
	rec.RequestID = "req-1"
	rec.Path = "/x"
	rep.Records = []logs.ErrRecord{*rec}

	return rep
}

func TestPrintAnalysisOutputWriteErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		opts *logsPrintOpts
	}{
		{name: "json", opts: &logsPrintOpts{topN: 1, asJSON: true, raw: false, outPath: ""}},
		{name: "raw", opts: &logsPrintOpts{topN: 1, asJSON: false, raw: true, outPath: ""}},
		{name: "out path", opts: &logsPrintOpts{topN: 1, asJSON: false, raw: false, outPath: "x.ndjson"}},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			t.Parallel()

			err := printAnalysisOutput(logsTestFailWriter{}, logsTestReport(), tcase.opts)
			if !errors.Is(err, errLogsTestWrite) {
				t.Errorf("err = %v, want the write error", err)
			}
		})
	}
}

// logsTestNthWriter accepts okWrites writes, then refuses every write.
type logsTestNthWriter struct {
	okWrites int
}

func (w *logsTestNthWriter) Write(data []byte) (int, error) {
	if w.okWrites == 0 {
		return 0, errLogsTestWrite
	}

	w.okWrites--

	return len(data), nil
}

func TestLogsPrintRecordsWriteErrors(t *testing.T) {
	t.Parallel()

	// Writes: header, one record line, trailing blank line.
	for okWrites := range 3 {
		err := logsPrintRecords(&logsTestNthWriter{okWrites: okWrites}, logsTestReport())
		if !errors.Is(err, errLogsTestWrite) {
			t.Errorf("after %d writes: err = %v, want the write error", okWrites, err)
		}
	}

	var buf bytes.Buffer

	err := logsPrintRecords(&buf, logsTestReport())
	if err != nil || !strings.Contains(buf.String(), "req-1") {
		t.Errorf("err = %v, out = %q", err, buf.String())
	}
}

func TestLogsFlushAndCloseLogsFailures(t *testing.T) {
	t.Parallel()

	file, err := os.Create(filepath.Join(t.TempDir(), "out.ndjson"))
	if err != nil {
		t.Fatal(err)
	}

	buffered := bufio.NewWriter(file)

	_, err = buffered.WriteString("pending")
	if err != nil {
		t.Fatal(err)
	}

	err = file.Close()
	if err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer

	logsFlushAndClose(rootTestLogger(&buf), buffered, file)

	if !strings.Contains(buf.String(), "flush") || !strings.Contains(buf.String(), "close") {
		t.Errorf("both failures should be logged at debug level: %q", buf.String())
	}
}

// logsTestRunner is a fake logsRemoteRunner that records each command and
// writes a canned line to the stream.
type logsTestRunner struct {
	mu       sync.Mutex
	commands []string
	answer   string
	err      error
}

func (r *logsTestRunner) ExecuteCommand(_ context.Context, server, command string, stream io.Writer) (string, error) {
	r.mu.Lock()
	r.commands = append(r.commands, server+": "+command)
	r.mu.Unlock()

	if stream != nil {
		_, err := io.WriteString(stream, "line from "+command+"\n")
		if err != nil {
			return "", fmt.Errorf("fake stream: %w", err)
		}
	}

	return r.answer, r.err
}

func (r *logsTestRunner) sorted() []string {
	r.mu.Lock()
	defer r.mu.Unlock()

	out := slices.Clone(r.commands)
	slices.Sort(out)

	return out
}

// logsTestVPS is the VPS stream selection for app "shop".
func logsTestVPS(route string, audit, daemon, all bool) *logsVPSOpts {
	return &logsVPSOpts{appName: "shop", routeFilter: route, showAudit: audit, showDaemon: daemon, showAll: all, server: ""}
}

func TestLogsVPSStream(t *testing.T) {
	const (
		appQuery  = "prod: sudo /usr/local/bin/nextdeployd logs --appName='shop'"
		appTail   = "prod: sudo journalctl -u 'shop.service' -f -n 50"
		auditTail = "prod: sudo tail -f -n 50 /var/log/nextdeployd/audit.log"
		daemon50  = "prod: sudo tail -f -n 50 /var/log/nextdeployd/nextdeployd.log"
	)

	tests := []struct {
		name   string
		opts   *logsVPSOpts
		answer string
		want   []string
	}{
		{
			name: "app logs", opts: logsTestVPS("", false, false, false), answer: "shop.service\n",
			want: []string{appQuery, appTail},
		},
		{
			name: "app logs with route", opts: logsTestVPS("/a'b", false, false, false), answer: "shop.service",
			want: []string{appQuery, appTail + ` | grep --line-buffered -F -- '/a'\''b'`},
		},
		{
			name: "not deployed", opts: logsTestVPS("", false, false, false), answer: "APP_NOT_DEPLOYED",
			want: []string{appQuery},
		},
		{name: "audit", opts: logsTestVPS("", true, false, false), answer: "", want: []string{auditTail}},
		{name: "daemon", opts: logsTestVPS("", false, true, false), answer: "", want: []string{daemon50}},
		{
			name: "all", opts: logsTestVPS("", false, false, true), answer: "shop.service",
			want: []string{
				appQuery, appTail,
				"prod: sudo tail -f -n 20 /var/log/nextdeployd/audit.log",
				"prod: sudo tail -f -n 20 /var/log/nextdeployd/nextdeployd.log",
			},
		},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			runner := &logsTestRunner{mu: sync.Mutex{}, commands: nil, answer: tcase.answer, err: nil}

			var buf bytes.Buffer

			stdout, _ := rootTestCaptureOutput(t, func() {
				logsVPSStream(context.Background(), rootTestLogger(&buf), runner, "prod", tcase.opts)
			})

			want := slices.Clone(tcase.want)
			slices.Sort(want)

			if got := runner.sorted(); !slices.Equal(got, want) {
				t.Errorf("commands = %q, want %q", got, want)
			}

			if !strings.Contains(stdout, "NextDeploy Unified Log Stream: shop") {
				t.Errorf("stdout missing the stream header: %q", stdout)
			}

			if tcase.answer == "APP_NOT_DEPLOYED" && !strings.Contains(stdout, "No logs found.") {
				t.Errorf("stdout should explain the app is not deployed: %q", stdout)
			}
		})
	}
}

func TestLogsVPSStreamRemoteErrors(t *testing.T) {
	runner := &logsTestRunner{mu: sync.Mutex{}, commands: nil, answer: "", err: errLogsTestRemote}

	var buf bytes.Buffer

	_, stderr := rootTestCaptureOutput(t, func() {
		logsVPSStream(context.Background(), rootTestLogger(&buf), runner, "prod", logsTestVPS("", false, false, false))
		logsVPSStream(context.Background(), rootTestLogger(&buf), runner, "prod",
			logsTestVPS("", true, false, false))
	})

	if !strings.Contains(stderr, "Error querying app logs") {
		t.Errorf("stderr = %q, want the query error", stderr)
	}

	if !strings.Contains(buf.String(), "remote stream") {
		t.Errorf("a tail that ends should be logged at debug level: %q", buf.String())
	}
}

func TestLogsVPSNeedsConfig(t *testing.T) {
	rootTestProject(t, "")

	var buf bytes.Buffer

	err := logsVPS(context.Background(), rootTestLogger(&buf), logsTestVPS("", false, false, false))
	if rootTestExitCode(err) != 1 || !strings.Contains(buf.String(), "Failed to initialize server connection") {
		t.Errorf("err = %v, log = %q", err, buf.String())
	}
}

func TestLogsCloseSSHLogsFailure(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	logsCloseSSH(rootTestLogger(&buf), upgradeTestCloser{err: nil})
	logsCloseSSH(rootTestLogger(&buf), upgradeTestCloser{err: errLogsTestRemote})

	if strings.Count(buf.String(), "close ssh connection") != 1 {
		t.Errorf("only the failed close should be logged: %q", buf.String())
	}
}
