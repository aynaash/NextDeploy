package cmd

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/aynaash/nextdeploy/v3/cli/internal/buildflow"
	"github.com/aynaash/nextdeploy/v3/cli/internal/dns"
	"github.com/aynaash/nextdeploy/v3/cli/internal/server"
	"github.com/aynaash/nextdeploy/v3/cli/internal/serverless"
	"github.com/aynaash/nextdeploy/v3/shared"
	"github.com/aynaash/nextdeploy/v3/shared/agenttrace"
	"github.com/aynaash/nextdeploy/v3/shared/config"
	"github.com/aynaash/nextdeploy/v3/shared/nextcore"
)

var (
	errShipTestNoServer = errors.New("no deployment server")
	errShipTestNoHost   = errors.New("unknown host")
	errShipTestUpload   = errors.New("scp: disk full")
	errShipTestExec     = errors.New("nextdeployd: not found")
	errShipTestClose    = errors.New("already closed")
)

// shipTestRunWith is a shipRun with opts whose log and --json report go to
// the returned buffers. It does not touch os.Stdout or run git.
func shipTestRunWith(opts shipOptions) (run *shipRun, logBuf, jsonBuf *bytes.Buffer) {
	logBuf, jsonBuf = new(bytes.Buffer), new(bytes.Buffer)
	run = &shipRun{opts: opts, log: rootTestLogger(logBuf), rep: newShipReport(), start: time.Now(), jsonOut: jsonBuf, openSSH: nil, newTraffic: nil, preflighted: nil, planShip: nil, secrets: nil}

	return run, logBuf, jsonBuf
}

// shipTestVPSConfig is a VPS config for app "shop" on domain.
func shipTestVPSConfig(domain string) *config.NextDeployConfig {
	cfg := new(config.NextDeployConfig)
	cfg.TargetType = targetVPS
	cfg.App.Name = "shop"
	cfg.App.Environment = envProduction
	cfg.App.Domain.Name = domain

	return cfg
}

// shipTestResult is a fresh VPS build result for tarball.
func shipTestResult(tarball string) *buildflow.Result {
	result := new(buildflow.Result)
	result.EffectiveTarget = targetVPS
	result.TarballPath = tarball
	result.Payload.AppName = "shop"

	return result
}

// shipTestServer is a fake shipVPSServer.
type shipTestServer struct {
	nameErr   error
	hostErr   error
	uploadErr error
	execErr   error
	uploads   []string
	commands  []string
	stdins    []string
}

func (s *shipTestServer) Target() (string, error) {
	if s.nameErr != nil {
		return "", s.nameErr
	}

	return "production", nil
}

func (s *shipTestServer) ServerHost(name string) (string, error) {
	if s.hostErr != nil {
		return "", s.hostErr
	}

	return "203.0.113.7 (" + name + ")", nil
}

func (s *shipTestServer) UploadFile(_ context.Context, serverName, localPath, remotePath string) error {
	s.uploads = append(s.uploads, serverName+" "+localPath+" -> "+remotePath)

	return s.uploadErr
}

func (s *shipTestServer) ExecuteCommand(_ context.Context, serverName, command string, _ io.Writer) (string, error) {
	s.commands = append(s.commands, serverName+": "+command)

	return "daemon output", s.execErr
}

func (s *shipTestServer) ExecuteCommandWithStdin(
	ctx context.Context, serverName, command string, stdin io.Reader, stream io.Writer,
) (string, error) {
	data, err := io.ReadAll(stdin)
	if err != nil {
		return "", fmt.Errorf("fake stdin: %w", err)
	}

	s.stdins = append(s.stdins, string(data))

	return s.ExecuteCommand(ctx, serverName, command, stream)
}

func (*shipTestServer) CloseSSHConnection() error { return nil }

// shipTestFailingServer is a fake server whose steps fail with the given
// errors (nil means the step succeeds).
func shipTestFailingServer(nameErr, hostErr, uploadErr, execErr error) *shipTestServer {
	return &shipTestServer{
		nameErr: nameErr, hostErr: hostErr, uploadErr: uploadErr, execErr: execErr, uploads: nil, commands: nil,
		stdins: nil,
	}
}

// shipTestFakeServer is a fake server where every step succeeds.
func shipTestFakeServer() *shipTestServer {
	return shipTestFailingServer(nil, nil, nil, nil)
}

// shipTestNoFlags are the `ship` options with no flag set.
func shipTestNoFlags() shipOptions {
	var opts shipOptions

	return opts
}

// shipTestDeployResult is a deploy result with only the workers.dev URL set.
func shipTestDeployResult(workerURL string) *serverless.DeployResult {
	res := new(serverless.DeployResult)
	res.WorkerURL = workerURL

	return res
}

func TestNewShipCmdFlags(t *testing.T) {
	t.Parallel()

	cmd := newShipCmd()
	for _, flag := range []string{"verbose", "no-provision", "verify", "json", "force", "environment", "canary"} {
		if cmd.Flags().Lookup(flag) == nil {
			t.Errorf("ship is missing --%s", flag)
		}
	}

	if !cmd.HasAlias("deploy") {
		t.Error("ship must keep its deploy alias")
	}
}

func TestRunShipWithoutConfigFails(t *testing.T) {
	rootTestProject(t, "")

	cmd := newShipCmd()
	cmd.SetArgs(nil)

	var err error

	_, stderr := rootTestCaptureOutput(t, func() { err = cmd.Execute() })
	if rootTestExitCode(err) != 1 || !strings.Contains(stderr, "Failed to load config") {
		t.Errorf("err = %v, stderr = %q", err, stderr)
	}
}

func TestShipLoadConfig(t *testing.T) {
	tests := []struct {
		name      string
		yaml      string
		env       string
		wantStage string
		wantEnv   string
	}{
		{
			name: "serverless with environment",
			yaml: "target_type: serverless\napp:\n  name: shop\nserverless:\n  provider: aws\n",
			env:  "pr-42", wantStage: "", wantEnv: "pr-42",
		},
		{name: "bad environment", yaml: "app:\n  name: shop\n", env: "Bad_Env", wantStage: "config", wantEnv: ""},
		{name: "vps without servers", yaml: "target_type: vps\napp:\n  name: shop\n", env: "", wantStage: "config", wantEnv: ""},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			rootTestProject(t, tcase.yaml)

			var opts shipOptions

			opts.environment = tcase.env
			run, _, _ := shipTestRunWith(opts)

			var (
				cfg *config.NextDeployConfig
				err error
			)

			_, _ = rootTestCaptureOutput(t, func() { cfg, err = run.loadConfig() })

			if tcase.wantStage != "" {
				if rootTestExitCode(err) != 1 || run.rep.Stage != tcase.wantStage {
					t.Errorf("err = %v, stage = %q, want exit 1 at %q", err, run.rep.Stage, tcase.wantStage)
				}

				return
			}

			if err != nil {
				t.Fatalf("loadConfig: %v", err)
			}

			if cfg.App.Environment != tcase.wantEnv || run.rep.App != "shop" || run.rep.Environment != tcase.wantEnv {
				t.Errorf("env = %q, report = %+v", cfg.App.Environment, run.rep)
			}
		})
	}
}

func TestShipTraceStartAndOutcome(t *testing.T) {
	rootTestProject(t, "")

	cfg := shipTestVPSConfig("")
	run, logBuf, _ := shipTestRunWith(shipTestNoFlags())

	// No trace dir: nothing is recorded.
	run.traceStart(cfg)
	run.traceOutcome(t.Context(), shipHandoffEvent(shipEventSuccess, targetVPS, envProduction), shipBriefSuccess, nil)

	_, err := os.Stat(agenttrace.NextDeployTraceDir)
	if !os.IsNotExist(err) {
		t.Fatalf("trace dir must not be created without an agent session: %v", err)
	}

	err = os.MkdirAll(agenttrace.NextDeployTraceDir, 0o750)
	if err != nil {
		t.Fatal(err)
	}

	checkpoint := `{"session_id":"s-1","agent":"claude","model":"m","objective":"ship it"}`

	err = os.WriteFile(filepath.Join(agenttrace.NextDeployTraceDir, agenttrace.CheckpointFile), []byte(checkpoint), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	run.traceStart(cfg)
	run.traceOutcome(t.Context(), shipHandoffEvent(shipEventSuccess, targetVPS, envProduction), shipBriefSuccess, nil)

	if !strings.Contains(logBuf.String(), "Agent Trace Active") {
		t.Errorf("log should name the active agent session: %q", logBuf.String())
	}

	entries, err := os.ReadDir(agenttrace.NextDeployTraceDir)
	if err != nil {
		t.Fatal(err)
	}

	if len(entries) < 2 {
		t.Errorf("trace dir should hold the checkpoint plus recorded events, has %d entries", len(entries))
	}
}

// TestShipTraceOutcomeAfterCancel checks that a canceled run (Ctrl-C, upload
// timeout) still writes a brief that lists the modified files.
func TestShipTraceOutcomeAfterCancel(t *testing.T) {
	_, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not installed")
	}

	rootTestProject(t, "")

	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(dir, "no-global-config"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(dir))

	out, err := exec.CommandContext(t.Context(), "git", "init", "-q").CombinedOutput()
	if err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}

	err = os.MkdirAll(agenttrace.NextDeployTraceDir, 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile("page.tsx", []byte("x"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	run, _, _ := shipTestRunWith(shipTestNoFlags())
	run.traceOutcome(ctx, shipHandoffEvent(shipEventDeployError, targetVPS, envProduction),
		shipBriefDeployFailed, context.Canceled)

	brief, err := os.ReadFile(filepath.Join(agenttrace.NextDeployTraceDir, agenttrace.TakeoverFile))
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(string(brief), "page.tsx") {
		t.Errorf("brief after cancel should still list modified files:\n%s", brief)
	}
}

func TestShipHandoffEvent(t *testing.T) {
	t.Parallel()

	event := shipHandoffEvent(shipEventBuildError, targetVPS, "staging")
	if event.Type != shipEventBuildError || event.Target != targetVPS || event.Environment != "staging" {
		t.Errorf("event = %+v", event)
	}

	if !event.Timestamp.IsZero() || event.Source != "" {
		t.Error("RecordEvent fills timestamp and source; the event must leave them empty")
	}
}

func TestShipRecordEventLogsFailure(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	// A file where the trace dir should be makes every write fail.
	err := os.WriteFile(".nextdeploy", []byte("not a dir"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	run, logBuf, _ := shipTestRunWith(shipTestNoFlags())
	run.recordEvent(shipHandoffEvent(shipEventStart, targetVPS, ""))

	if !strings.Contains(logBuf.String(), "could not record agent trace event") {
		t.Errorf("log = %q", logBuf.String())
	}
}

func TestShipCloseQuietly(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	log := rootTestLogger(&buf)
	shipCloseQuietly(log, "ok thing", func() error { return nil })
	shipCloseQuietly(log, "bad thing", func() error { return errShipTestClose })

	if strings.Contains(buf.String(), "ok thing") || !strings.Contains(buf.String(), "could not close bad thing") {
		t.Errorf("log = %q", buf.String())
	}
}

func TestShipDeployServerlessConfigErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		cfg      *config.NextDeployConfig
		canary   int
		wantText string
	}{
		{name: "no serverless block", cfg: shipTestVPSConfig(""), canary: 0, wantText: "config block is missing"},
		// --canary is checked with the other flags, before the build: a
		// bad value must not cost a full `next build` first.
		{
			name: "canary too high", cfg: logsTestServerlessConfig(providerCloudflare), canary: 100,
			wantText: "--canary must be between 1 and 99 (got 100)",
		},
		{
			name: "canary far too high", cfg: logsTestServerlessConfig(providerCloudflare), canary: 150,
			wantText: "--canary must be between 1 and 99 (got 150)",
		},
		{
			name: "canary negative", cfg: logsTestServerlessConfig(providerCloudflare), canary: -1,
			wantText: "--canary must be between 1 and 99 (got -1)",
		},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			t.Parallel()

			opts := shipTestJSONOptions()
			opts.canary = tcase.canary
			run, _, jsonBuf := shipTestRunWith(opts)

			var err error
			if tcase.canary == 0 {
				err = run.deployServerless(context.Background(), tcase.cfg, new(nextcore.NextCorePayload), nil)
			} else {
				err = run.checkServerFlags(tcase.cfg)
			}

			if rootTestExitCode(err) != 1 {
				t.Fatalf("err = %v, want exit 1", err)
			}

			var rep shipReport

			err = json.Unmarshal(jsonBuf.Bytes(), &rep)
			if err != nil {
				t.Fatalf("report: %v (%q)", err, jsonBuf.String())
			}

			if rep.Stage != "config" || !strings.Contains(rep.Error, tcase.wantText) {
				t.Errorf("report = %+v, want config stage with %q", rep, tcase.wantText)
			}
		})
	}
}

func TestShipDeployServerlessDeployFailure(t *testing.T) {
	rootTestProject(t, "")

	run, _, _ := shipTestRunWith(shipTestNoFlags())

	cfg := logsTestServerlessConfig("gcp")

	var err error

	_, _ = rootTestCaptureOutput(t, func() {
		err = run.deployServerless(context.Background(), cfg, new(nextcore.NextCorePayload), nil)
	})

	if rootTestExitCode(err) != 1 || run.rep.Stage != "deploy" || run.rep.Provider != "gcp" {
		t.Errorf("err = %v, report = %+v", err, run.rep)
	}
}

func TestShipRecordCloudflare(t *testing.T) {
	cfg := logsTestServerlessConfig(providerCloudflare)

	tests := []struct {
		name        string
		json        bool
		res         *serverless.DeployResult
		liveURL     string
		wantURL     string
		wantPreview string
		wantStdout  []string
	}{
		{
			name: "no result", json: false, res: nil, liveURL: "", wantURL: "", wantPreview: "",
			wantStdout: []string{"NEXTDEPLOY_WORKER_NAME=shop-staging"},
		},
		{
			name: "workers.dev fallback", json: false, res: shipTestDeployResult("https://w.dev"),
			liveURL: "", wantURL: "https://w.dev", wantPreview: "https://w.dev",
			wantStdout: []string{"NEXTDEPLOY_WORKER_NAME=shop-staging", "NEXTDEPLOY_PREVIEW_URL=https://w.dev"},
		},
		{
			name: "custom domain wins, json quiet", json: true,
			res: shipTestDeployResult("https://w.dev"), liveURL: "https://shop.example",
			wantURL: "https://shop.example", wantPreview: "https://w.dev", wantStdout: nil,
		},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			var opts shipOptions

			opts.json = tcase.json
			run, _, _ := shipTestRunWith(opts)

			var got string

			stdout, _ := rootTestCaptureOutput(t, func() { got = run.recordCloudflare(cfg, tcase.res, tcase.liveURL) })

			if got != tcase.wantURL || run.rep.PreviewURL != tcase.wantPreview || run.rep.WorkerName != "shop-staging" {
				t.Errorf("url = %q, report = %+v", got, run.rep)
			}

			for _, want := range tcase.wantStdout {
				if !strings.Contains(stdout, want) {
					t.Errorf("stdout %q missing %q", stdout, want)
				}
			}

			if tcase.json && stdout != "" {
				t.Errorf("--json must keep CI lines off stdout, got %q", stdout)
			}
		})
	}
}

func TestShipLogCaddyPlan(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		app      string
		domain   string
		cfgHost  string
		wantPlan bool
	}{
		{name: "no app name", app: "", domain: "shop.example", cfgHost: "", wantPlan: false},
		{name: "no domain anywhere", app: "shop", domain: "", cfgHost: "", wantPlan: false},
		{name: "metadata domain", app: "shop", domain: "shop.example", cfgHost: "", wantPlan: true},
		{name: "config domain", app: "shop", domain: "", cfgHost: "cfg.example", wantPlan: true},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			t.Parallel()

			meta := new(nextcore.NextCorePayload)
			meta.AppName = tcase.app
			meta.Domain = tcase.domain

			var buf bytes.Buffer

			shipLogCaddyPlan(rootTestLogger(&buf), shipTestVPSConfig(tcase.cfgHost), meta)

			if got := strings.Contains(buf.String(), "Caddy Configuration Plan Preview"); got != tcase.wantPlan {
				t.Errorf("plan printed = %v, want %v: %q", got, tcase.wantPlan, buf.String())
			}
		})
	}
}

func TestShipResolveVPSTarget(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		srv      *shipTestServer
		wantErr  bool
		wantHost string
	}{
		{name: "ok", srv: shipTestFakeServer(), wantErr: false, wantHost: "203.0.113.7 (production)"},
		{name: "no server", srv: shipTestFailingServer(errShipTestNoServer, nil, nil, nil), wantErr: true, wantHost: ""},
		{name: "no host", srv: shipTestFailingServer(nil, errShipTestNoHost, nil, nil), wantErr: true, wantHost: ""},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			t.Parallel()

			run, _, _ := shipTestRunWith(shipTestNoFlags())

			target, err := run.resolveVPSTarget(tcase.srv)
			if (err != nil) != tcase.wantErr || target.host != tcase.wantHost {
				t.Errorf("target = %+v, err = %v", target, err)
			}

			if err != nil && run.rep.Stage != "connect" {
				t.Errorf("stage = %q, want connect", run.rep.Stage)
			}
		})
	}
}

func TestShipWriteDNSGuide(t *testing.T) {
	rootTestProject(t, "")

	var buf bytes.Buffer

	shipWriteDNSGuide(rootTestLogger(&buf), shipTestVPSConfig(""), "203.0.113.7")

	_, err := os.Stat(dns.GuidePath)
	if !os.IsNotExist(err) {
		t.Fatalf("no domain must mean no DNS guide: %v", err)
	}

	shipWriteDNSGuide(rootTestLogger(&buf), shipTestVPSConfig("shop.example"), "203.0.113.7")

	data, err := os.ReadFile(dns.GuidePath)
	if err != nil {
		t.Fatalf("DNS guide not written: %v", err)
	}

	if !strings.Contains(string(data), "203.0.113.7") || !strings.Contains(buf.String(), "DNS Guide Generated") {
		t.Errorf("guide = %q, log = %q", data, buf.String())
	}
}

func TestShipWriteDNSGuideFailureIsAWarning(t *testing.T) {
	rootTestProject(t, "")

	err := os.WriteFile(".nextdeploy", []byte("not a dir"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer

	shipWriteDNSGuide(rootTestLogger(&buf), shipTestVPSConfig("shop.example"), "203.0.113.7")

	if !strings.Contains(buf.String(), "Failed to generate DNS guide") {
		t.Errorf("log = %q", buf.String())
	}
}

func TestShipCheckArtifact(t *testing.T) {
	matching := makeTarball(t, map[string]string{"metadata.json": `{"app_name":"shop"}`})
	stale := makeTarball(t, map[string]string{"metadata.json": `{"app_name":"oldname"}`})
	bare := makeTarball(t, map[string]string{"server.js": "x"})
	garbage := filepath.Join(t.TempDir(), "garbage.tar.gz")

	err := os.WriteFile(garbage, []byte("not gzip"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name     string
		tarball  string
		wantErr  bool
		wantLogs string
	}{
		{name: "matching", tarball: matching, wantErr: false, wantLogs: "app.name : shop"},
		{name: "stale", tarball: stale, wantErr: true, wantLogs: "does not match config app.name"},
		{name: "no metadata", tarball: bare, wantErr: false, wantLogs: "artifact : " + bare},
		{name: "unreadable", tarball: garbage, wantErr: false, wantLogs: "skipping the pre-upload staleness check"},
		{
			name: "missing", tarball: filepath.Join(t.TempDir(), "nope.tar.gz"), wantErr: true,
			wantLogs: "not found",
		},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			run, logBuf, _ := shipTestRunWith(shipTestNoFlags())

			got, checkErr := run.checkArtifact(t.Context(), shipTestVPSConfig("shop.example"), shipTestResult(tcase.tarball),
				shipVPSTarget{name: "production", host: "203.0.113.7"})
			if (checkErr != nil) != tcase.wantErr {
				t.Errorf("err = %v, wantErr %v", checkErr, tcase.wantErr)
			}

			if !tcase.wantErr && got != tcase.tarball {
				t.Errorf("tarball = %q, want %q", got, tcase.tarball)
			}

			if !strings.Contains(logBuf.String(), tcase.wantLogs) {
				t.Errorf("log missing %q:\n%s", tcase.wantLogs, logBuf.String())
			}
		})
	}
}

func TestShipCheckArtifactDefaultsToAppTarball(t *testing.T) {
	rootTestProject(t, "")

	run, _, _ := shipTestRunWith(shipTestNoFlags())

	_, err := run.checkArtifact(t.Context(), shipTestVPSConfig(""), shipTestResult(""), shipVPSTarget{name: "p", host: "h"})
	if err == nil || !strings.Contains(run.rep.Error, "app.tar.gz not found") {
		t.Errorf("err = %v, report error = %q", err, run.rep.Error)
	}
}

func TestShipLogInputsCachedBuild(t *testing.T) {
	t.Parallel()

	result := shipTestResult("app.tar.gz")
	result.Skipped = true

	var buf bytes.Buffer

	shipLogInputs(t.Context(), rootTestLogger(&buf), shipTestVPSConfig("shop.example"), result,
		shipVPSTarget{name: "production", host: "203.0.113.7"}, "app.tar.gz")

	for _, want := range []string{"REUSED CACHED BUILD", "server   : production (203.0.113.7)", "domain   : shop.example"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("log missing %q:\n%s", want, buf.String())
		}
	}
}

func TestShipUploadAndActivate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		srv       *shipTestServer
		wantStage string
	}{
		{name: "ok", srv: shipTestFakeServer(), wantStage: ""},
		{name: "upload fails", srv: shipTestFailingServer(nil, nil, errShipTestUpload, nil), wantStage: "upload"},
		{name: "daemon fails", srv: shipTestFailingServer(nil, nil, nil, errShipTestExec), wantStage: "activate"},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			t.Parallel()

			run, _, _ := shipTestRunWith(shipTestNoFlags())

			err := run.uploadAndActivate(context.Background(), shipTestVPSConfig(""), tcase.srv,
				shipVPSTarget{name: "production", host: "h"}, "app.tar.gz")
			if (err != nil) != (tcase.wantStage != "") || run.rep.Stage != tcase.wantStage {
				t.Fatalf("err = %v, stage = %q, want %q", err, run.rep.Stage, tcase.wantStage)
			}

			if len(tcase.srv.uploads) != 1 ||
				!strings.HasPrefix(tcase.srv.uploads[0], "production app.tar.gz -> /opt/nextdeploy/uploads/nextdeploy_shop_") {
				t.Errorf("uploads = %q", tcase.srv.uploads)
			}

			if tcase.wantStage == "upload" {
				if len(tcase.srv.commands) != 0 {
					t.Errorf("daemon must not run after a failed upload: %q", tcase.srv.commands)
				}

				return
			}

			if len(tcase.srv.commands) != 1 ||
				!strings.Contains(tcase.srv.commands[0], "sudo /usr/local/bin/nextdeployd ship --tarball='/opt/") {
				t.Errorf("commands = %q", tcase.srv.commands)
			}
		})
	}
}

// Regression: uploads were named by Unix seconds, so two ships of one app in
// the same second shared a path and the second truncated the first. The
// stamp must differ for the same instant and stay digits only, which the
// daemon's isAppUpload requires to sweep and destroy the upload.
func TestUploadRemotePath(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_700_000_000, 123_456_789)
	pattern := regexp.MustCompile(`^/opt/nextdeploy/uploads/nextdeploy_shop_(\d+)\.tar\.gz$`)

	first, err := uploadRemotePath("shop", now, bytes.NewReader([]byte{0, 0, 1}))
	if err != nil {
		t.Fatalf("uploadRemotePath: %v", err)
	}

	second, err := uploadRemotePath("shop", now, bytes.NewReader([]byte{0, 0, 2}))
	if err != nil {
		t.Fatalf("uploadRemotePath: %v", err)
	}

	if first == second {
		t.Errorf("two uploads at the same instant share the path %s", first)
	}

	random, err := uploadRemotePath("shop", now, rand.Reader)
	if err != nil {
		t.Fatalf("uploadRemotePath: %v", err)
	}

	for _, remotePath := range []string{first, second, random} {
		match := pattern.FindStringSubmatch(remotePath)
		if match == nil {
			t.Fatalf("%s does not match %s", remotePath, pattern)
		}

		wantPrefix := strconv.FormatInt(now.UnixNano(), 10)
		if !strings.HasPrefix(match[1], wantPrefix) || len(match[1]) != len(wantPrefix)+uploadStampRandomDigits {
			t.Errorf("stamp %s, want %s followed by %d random digits", match[1], wantPrefix, uploadStampRandomDigits)
		}
	}

	_, err = uploadRemotePath("shop", now, iotest.ErrReader(errShipTestUpload))
	if !errors.Is(err, errShipTestUpload) {
		t.Errorf("uploadRemotePath with a failing random source = %v, want errShipTestUpload", err)
	}
}

// After a dead network forced the connection closed, the partial upload
// could not be removed. The error must say where it is and when it goes.
func TestShipUploadPartialFileLeft(t *testing.T) {
	t.Parallel()

	uploadErr := fmt.Errorf("upload canceled: %w", server.ErrPartialUploadLeft)
	srv := shipTestFailingServer(nil, nil, uploadErr, nil)
	run, _, _ := shipTestRunWith(shipTestNoFlags())

	err := run.uploadAndActivate(context.Background(), shipTestVPSConfig(""), srv,
		shipVPSTarget{name: "production", host: "h"}, "app.tar.gz")
	if err == nil || run.rep.Stage != "upload" {
		t.Fatalf("err = %v, stage = %q, want an upload failure", err, run.rep.Stage)
	}

	for _, want := range []string{
		"The partial file is still on the server at production:/opt/nextdeploy/uploads/nextdeploy_shop_",
		"The next ship of shop removes it once it is an hour old.",
	} {
		if !strings.Contains(run.rep.Error, want) {
			t.Errorf("report error missing %q:\n%s", want, run.rep.Error)
		}
	}
}

func TestShipDeployVPSTo(t *testing.T) {
	rootTestProject(t, "")

	tarball := makeTarball(t, map[string]string{"metadata.json": `{"app_name":"shop"}`})
	srv := shipTestFakeServer()
	run, logBuf, _ := shipTestRunWith(shipTestNoFlags())

	err := run.deployVPSTo(context.Background(), shipTestVPSConfig("shop.example"), shipTestResult(tarball), srv)
	if err != nil {
		t.Fatalf("deployVPSTo: %v\n%s", err, logBuf.String())
	}

	if run.rep.LiveURL != "https://shop.example" || run.rep.Server != "production" || run.rep.Verified {
		t.Errorf("report = %+v", run.rep)
	}

	if !strings.Contains(logBuf.String(), "VPS DEPLOYMENT REPORT READY") {
		t.Errorf("log should point at the VPS report:\n%s", logBuf.String())
	}

	reports, err := filepath.Glob(filepath.Join(".nextdeploy", "reports", "shop-vps-*.html"))
	if err != nil || len(reports) == 0 {
		t.Errorf("no VPS report written: %v", err)
	}
}

func TestShipDeployVPSToStopsEarly(t *testing.T) {
	rootTestProject(t, "")

	tarball := makeTarball(t, map[string]string{"metadata.json": `{"app_name":"shop"}`})

	tests := []struct {
		name      string
		srv       *shipTestServer
		tarball   string
		verify    bool
		domain    string
		wantStage string
	}{
		{name: "no server", srv: shipTestFailingServer(errShipTestNoServer, nil, nil, nil), tarball: tarball, verify: false, domain: "", wantStage: "connect"},
		{name: "no artifact", srv: shipTestFakeServer(), tarball: "missing.tar.gz", verify: false, domain: "", wantStage: "build"},
		{name: "upload", srv: shipTestFailingServer(nil, nil, errShipTestUpload, nil), tarball: tarball, verify: false, domain: "", wantStage: "upload"},
		{name: "verify without domain", srv: shipTestFakeServer(), tarball: tarball, verify: true, domain: "", wantStage: "verify"},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			var opts shipOptions

			opts.verify = tcase.verify
			run, _, _ := shipTestRunWith(opts)

			err := run.deployVPSTo(context.Background(), shipTestVPSConfig(tcase.domain), shipTestResult(tcase.tarball),
				tcase.srv)
			if rootTestExitCode(err) != 1 || run.rep.Stage != tcase.wantStage {
				t.Errorf("err = %v, stage = %q, want %q", err, run.rep.Stage, tcase.wantStage)
			}
		})
	}
}

func TestShipDeployVPSNeedsServerConfig(t *testing.T) {
	rootTestProject(t, "")

	run, _, _ := shipTestRunWith(shipTestNoFlags())

	err := run.deployVPS(context.Background(), shipTestVPSConfig(""), shipTestResult("app.tar.gz"))
	if rootTestExitCode(err) != 1 || run.rep.Stage != "connect" {
		t.Errorf("err = %v, stage = %q", err, run.rep.Stage)
	}
}

func TestShipVerifyVPS(t *testing.T) {
	t.Parallel()

	okServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(okServer.Close)

	t.Run("passes", func(t *testing.T) {
		t.Parallel()

		run, _, _ := shipTestRunWith(shipTestNoFlags())

		err := run.verifyVPS(context.Background(), shipTestVPSConfig(""), okServer.URL)
		if err != nil || !run.rep.Verified {
			t.Errorf("err = %v, verified = %v", err, run.rep.Verified)
		}
	})

	t.Run("needs a URL", func(t *testing.T) {
		t.Parallel()

		run, _, _ := shipTestRunWith(shipTestNoFlags())

		err := run.verifyVPS(context.Background(), shipTestVPSConfig(""), "")
		if rootTestExitCode(err) != 1 || !strings.Contains(run.rep.Error, "needs app.domain") {
			t.Errorf("err = %v, report = %+v", err, run.rep)
		}
	})

	t.Run("canceled", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		run, _, _ := shipTestRunWith(shipTestNoFlags())

		err := run.verifyVPS(ctx, shipTestVPSConfig(""), okServer.URL)
		if rootTestExitCode(err) != 1 || run.rep.Stage != "verify" || run.rep.Verified ||
			!strings.Contains(run.rep.Error, "`nextdeploy rollback` if needed") {
			t.Errorf("err = %v, report = %+v", err, run.rep)
		}
	})

	// After a fleet deploy a bare `rollback` is refused (several servers),
	// so the hint must name the flag that reaches all of them.
	for _, test := range []struct {
		name   string
		all    bool
		server string
		want   string
	}{
		{name: "fleet", all: true, server: "", want: "`nextdeploy rollback --all`"},
		{name: "one server", all: false, server: "web-02", want: "`nextdeploy rollback --server web-02`"},
	} {
		t.Run("hint for "+test.name, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithCancel(context.Background())
			cancel()

			opts := shipTestNoFlags()
			opts.all, opts.server = test.all, test.server
			run, _, _ := shipTestRunWith(opts)

			err := run.verifyVPS(ctx, shipTestVPSConfig(""), okServer.URL)
			if rootTestExitCode(err) != 1 || !strings.Contains(run.rep.Error, test.want) {
				t.Errorf("error = %q, want %s", run.rep.Error, test.want)
			}
		})
	}
}

func TestShipWriteVPSReportPortAndDNS(t *testing.T) {
	rootTestProject(t, "")

	tests := []struct {
		name string
		cfg  func() *config.NextDeployConfig
		port int
	}{
		{name: "defaults", cfg: func() *config.NextDeployConfig { return shipTestVPSConfig("shop.example") }, port: 0},
		{
			name: "ssl_config provider", port: 4000,
			cfg: func() *config.NextDeployConfig {
				cfg := shipTestVPSConfig("shop.example")
				cfg.SSLConfig = new(config.SSLConfig)
				cfg.SSLConfig.DNSProvider = "cloudflare"

				return cfg
			},
		},
		{
			name: "ssl provider and app port", port: 0,
			cfg: func() *config.NextDeployConfig {
				cfg := shipTestVPSConfig("shop.example")
				cfg.SSL = new(config.SSL)
				cfg.SSL.DNSProvider = "route53"
				cfg.App.Port = 8080

				return cfg
			},
		},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			meta := new(nextcore.NextCorePayload)
			meta.Config.Port = tcase.port

			var buf bytes.Buffer

			shipWriteVPSReport(rootTestLogger(&buf), tcase.cfg(), meta, "203.0.113.7")

			if !strings.Contains(buf.String(), "Location: ") {
				t.Errorf("log = %q", buf.String())
			}
		})
	}

	err := os.RemoveAll(".nextdeploy")
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(".nextdeploy", []byte("not a dir"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer

	shipWriteVPSReport(rootTestLogger(&buf), shipTestVPSConfig(""), new(nextcore.NextCorePayload), "h")

	if !strings.Contains(buf.String(), "Failed to generate visual report") {
		t.Errorf("log = %q", buf.String())
	}
}

func TestShipBuildFailureRecordsReport(t *testing.T) {
	// No nextdeploy.yml: the build flow fails at metadata generation, before
	// any `next build` could start.
	rootTestProject(t, "")

	run, _, _ := shipTestRunWith(shipTestNoFlags())

	var err error

	_, _ = rootTestCaptureOutput(t, func() {
		_, err = run.build(context.Background(), shipTestVPSConfig(""))
	})

	if rootTestExitCode(err) != 1 || run.rep.Stage != "build" {
		t.Errorf("err = %v, report = %+v", err, run.rep)
	}

	if !strings.Contains(run.rep.Error, "Build flow failed") {
		t.Errorf("report error = %q", run.rep.Error)
	}
}

func TestVerifyLiveURLRetriesOnHTTPError(t *testing.T) {
	t.Parallel()

	failing := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(failing.Close)

	// Cancel once the first failed attempt is logged, so the wait before the
	// second attempt is what ends. A fixed deadline raced the first request
	// itself and failed on a busy machine.
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	out := &cancelOnWrite{buf: bytes.Buffer{}, needle: "Smoke check 1/6", cancel: cancel}

	err := verifyLiveURL(ctx, shared.New(out, "", 0, shared.LevelDebug), failing.URL)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want the canceled wait", err)
	}

	if !strings.Contains(out.buf.String(), "Smoke check 1/6") || !strings.Contains(out.buf.String(), "HTTP 502") {
		t.Errorf("log should report the failed attempt: %q", out.buf.String())
	}
}

// VPS targets have no serverless preflight.
func TestShipPreflightSkipsVPS(t *testing.T) {
	t.Parallel()

	run, _, _ := shipTestRunWith(shipTestNoFlags())

	pre, err := run.preflight(context.Background(), shipTestVPSConfig(""))
	if err != nil || pre != nil {
		t.Fatalf("preflight = %v, %v; want nothing for VPS", pre, err)
	}
}

// A serverless deploy that can't start fails at the preflight stage, before
// the build.
func TestShipPreflightFailureStopsBeforeBuild(t *testing.T) {
	rootTestProject(t, "")

	run, _, _ := shipTestRunWith(shipTestNoFlags())

	var err error

	_, _ = rootTestCaptureOutput(t, func() {
		_, err = run.preflight(context.Background(), logsTestServerlessConfig("gcp"))
	})

	if rootTestExitCode(err) != 1 || run.rep.Stage != "preflight" {
		t.Errorf("err = %v, report = %+v", err, run.rep)
	}
}

// cancelOnWrite records log output and calls cancel once needle appears.
type cancelOnWrite struct {
	buf    bytes.Buffer
	needle string
	cancel context.CancelFunc
}

func (w *cancelOnWrite) Write(p []byte) (int, error) {
	n, err := w.buf.Write(p)
	if strings.Contains(w.buf.String(), w.needle) {
		w.cancel()
	}

	return n, err //nolint:wrapcheck // bytes.Buffer.Write never fails; the error is passed through unchanged for io.Writer.
}
