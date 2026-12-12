package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless"
	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless/core"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

const statusTestDaemonOutput = "Warning: noise\nStatus: Online\nPID: 1234\nMemory: 52.10MB\n"

func statusTestOptions(jsonOutput bool, environment string) statusOptions {
	return statusOptions{jsonOutput: jsonOutput, environment: environment, server: "", all: false}
}

func TestRunStatusConfigErrors(t *testing.T) {
	tests := []struct {
		name        string
		yaml        string
		environment string
	}{
		{name: "no nextdeploy.yml", yaml: "", environment: ""},
		{name: "invalid environment name", yaml: remoteTestVPSYAML, environment: "Bad_Env"},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			chdirWithNextDeployYAML(t, testCase.yaml)

			var err error

			_, stderr := captureCmdStreams(t, func() {
				err = runStatus(context.Background(), statusTestOptions(false, testCase.environment), failingRemoteDeps(t))
			})

			wantExitCode(t, err, 1)

			if stderr == "" {
				t.Error("the failure must be logged")
			}
		})
	}
}

// TestRunStatusVPSTextExitsNonZeroWhenNotOnline: `status explain` promises a
// non-zero exit on any failure, so a CI step running plain `nextdeploy status`
// must fail on a stopped app, as --json already does.
func TestRunStatusVPSTextExitsNonZeroWhenNotOnline(t *testing.T) {
	for _, output := range []string{"Status: Offline\n", "no status here\n"} {
		chdirWithNextDeployYAML(t, remoteTestVPSYAML)

		session := newFakeSSHSession()
		session.output = output

		var err error

		stdout, _ := captureCmdStreams(t, func() {
			err = runStatus(context.Background(), statusTestOptions(false, ""), sshDeps(t, session))
		})

		wantExitCode(t, err, 1)

		if !strings.Contains(stdout, strings.TrimSpace(output)) {
			t.Errorf("the daemon status must still be printed:\n%s", stdout)
		}
	}
}

func TestRunStatusVPSPrintsDaemonStatus(t *testing.T) {
	chdirWithNextDeployYAML(t, remoteTestVPSYAML)

	session := newFakeSSHSession()
	session.output = statusTestDaemonOutput

	var err error

	stdout, _ := captureCmdStreams(t, func() {
		err = runStatus(context.Background(), statusTestOptions(false, ""), sshDeps(t, session))
	})

	wantExitCode(t, err, 0)

	if strings.Contains(stdout, "Warning: noise") {
		t.Errorf("shell noise before Status: must be stripped:\n%s", stdout)
	}

	if !strings.Contains(stdout, "Status: Online") || !strings.Contains(stdout, "NextDeploy Status: demo") {
		t.Errorf("stdout missing the status block:\n%s", stdout)
	}

	if len(session.commands) != 1 || session.commands[0] != "sudo /usr/local/bin/nextdeployd status --appName='demo'" {
		t.Errorf("daemon command = %q", session.commands)
	}

	if session.closed != 1 {
		t.Errorf("SSH connection closed %d times, want 1", session.closed)
	}
}

func TestRunStatusVPSJSON(t *testing.T) {
	tests := []struct {
		name        string
		output      string
		wantHealthy bool
		wantStatus  string
		wantCode    int
	}{
		{name: "online", output: statusTestDaemonOutput, wantHealthy: true, wantStatus: "Online", wantCode: 0},
		{name: "stopped", output: "Status: Stopped\n", wantHealthy: false, wantStatus: "Stopped", wantCode: 1},
		{name: "no status line", output: "garbage", wantHealthy: false, wantStatus: "Unknown", wantCode: 1},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			chdirWithNextDeployYAML(t, remoteTestVPSYAML)

			session := newFakeSSHSession()
			session.output = testCase.output

			var err error

			stdout, _ := captureCmdStreams(t, func() {
				err = runStatus(context.Background(), statusTestOptions(true, ""), sshDeps(t, session))
			})

			wantExitCode(t, err, testCase.wantCode)

			var report map[string]any

			jsonErr := json.Unmarshal([]byte(stdout), &report)
			if jsonErr != nil {
				t.Fatalf("stdout is not JSON: %v\n%s", jsonErr, stdout)
			}

			if report["healthy"] != testCase.wantHealthy || report["status"] != testCase.wantStatus {
				t.Errorf("report = %v", report)
			}

			if report["target"] != targetVPS || report["app"] != "demo" || report["live_url"] != "" {
				t.Errorf("report identity fields wrong: %v", report)
			}
		})
	}
}

func TestRunStatusVPSFailures(t *testing.T) {
	tests := []struct {
		name      string
		openErr   error
		serverErr error
		execErr   error
		wantClose int
	}{
		{name: "ssh connect fails", openErr: errRemoteTestSSH, serverErr: nil, execErr: nil, wantClose: 0},
		{name: "no deployment server", openErr: nil, serverErr: errRemoteTestServer, execErr: nil, wantClose: 1},
		{name: "daemon query fails", openErr: nil, serverErr: nil, execErr: errRemoteTestExec, wantClose: 1},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			chdirWithNextDeployYAML(t, remoteTestVPSYAML)

			session := newFakeSSHSession()
			session.serverErr = testCase.serverErr
			session.execErr = testCase.execErr
			session.closeErr = errRemoteTestClose

			deps := failingRemoteDeps(t)
			deps.openSSH = func(string) (sshDeploySession, error) {
				if testCase.openErr != nil {
					return nil, testCase.openErr
				}

				return session, nil
			}

			var err error

			captureCmdStreams(t, func() {
				err = runStatus(context.Background(), statusTestOptions(false, ""), deps)
			})

			wantExitCode(t, err, 1)

			if session.closed != testCase.wantClose {
				t.Errorf("closed = %d, want %d", session.closed, testCase.wantClose)
			}
		})
	}
}

func TestRunStatusServerlessMissingBlock(t *testing.T) {
	chdirWithNextDeployYAML(t, "version: \"1\"\ntarget_type: serverless\napp:\n  name: demo\n")

	var err error

	_, stderr := captureCmdStreams(t, func() {
		err = runStatus(context.Background(), statusTestOptions(false, ""), failingRemoteDeps(t))
	})

	wantExitCode(t, err, 1)

	if !strings.Contains(stderr, "'serverless' config block is missing") {
		t.Errorf("stderr = %q", stderr)
	}
}

func TestRunStatusServerlessProviderFailures(t *testing.T) {
	tests := []struct {
		name     string
		buildErr error
		initErr  error
		resErr   error
	}{
		{name: "unknown provider", buildErr: errRemoteTestProvider, initErr: nil, resErr: nil},
		{name: "initialize fails", buildErr: nil, initErr: errRemoteTestProvider, resErr: nil},
		{name: "resource map fails", buildErr: nil, initErr: nil, resErr: errRemoteTestProvider},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			chdirWithNextDeployYAML(t, remoteTestCloudflareYAML)

			provider := newFakeServerlessProvider()
			provider.initErr = testCase.initErr
			provider.resErr = testCase.resErr

			deps := failingRemoteDeps(t)
			deps.newProvider = func(name string, _ bool) (serverless.Provider, error) {
				if name != providerCloudflare {
					t.Errorf("provider name = %q, want cloudflare", name)
				}

				if testCase.buildErr != nil {
					return nil, testCase.buildErr
				}

				return provider, nil
			}

			var err error

			captureCmdStreams(t, func() {
				err = runStatus(context.Background(), statusTestOptions(false, ""), deps)
			})

			wantExitCode(t, err, 1)
		})
	}
}

func TestRunStatusServerlessProbesLiveURL(t *testing.T) {
	var gotUserAgent string

	live := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		gotUserAgent = req.Header.Get("User-Agent")

		writer.WriteHeader(http.StatusNoContent)
	}))
	defer live.Close()

	chdirWithNextDeployYAML(t, remoteTestCloudflareYAML)

	provider := newFakeServerlessProvider()
	provider.resMap.WorkerURL = live.URL
	provider.resMap.WorkerName = "demo-worker"

	var err error

	stdout, _ := captureCmdStreams(t, func() {
		err = runStatus(context.Background(), statusTestOptions(true, ""), providerDeps(t, provider))
	})

	wantExitCode(t, err, 0)

	if !strings.HasPrefix(gotUserAgent, "NextDeploy-Status-Probe/") {
		t.Errorf("probe User-Agent = %q", gotUserAgent)
	}

	var report statusServerlessReport

	jsonErr := json.Unmarshal([]byte(stdout), &report)
	if jsonErr != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", jsonErr, stdout)
	}

	if !report.Healthy || report.LiveURL != live.URL || report.Provider != providerCloudflare ||
		!strings.HasPrefix(report.Status, "Online (HTTP 204") {
		t.Errorf("report = %+v", report)
	}
}

func TestRunStatusServerlessTableAndHealth(t *testing.T) {
	tests := []struct {
		name     string
		yaml     string
		status   string
		wantCode int
		wantText string
	}{
		{
			name: "not deployed is unhealthy", yaml: remoteTestCloudflareYAML, status: statusNotDeployed,
			wantCode: 1, wantText: "Status:        Not Deployed",
		},
		{
			name: "deployed without URL is healthy", yaml: remoteTestAWSYAML, status: "",
			wantCode: 0, wantText: "Target:        Serverless (aws)",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			chdirWithNextDeployYAML(t, testCase.yaml)

			provider := newFakeServerlessProvider()
			provider.resMap.Status = testCase.status

			var err error

			stdout, _ := captureCmdStreams(t, func() {
				err = runStatus(context.Background(), statusTestOptions(false, ""), providerDeps(t, provider))
			})

			wantExitCode(t, err, testCase.wantCode)

			if !strings.Contains(stdout, testCase.wantText) {
				t.Errorf("stdout missing %q:\n%s", testCase.wantText, stdout)
			}
		})
	}
}

func statusTestFullResourceMap() *serverless.ServerlessResourceMap {
	var resMap serverless.ServerlessResourceMap

	resMap.WorkerName = "demo-worker"
	resMap.ActiveVersion = "v42"
	resMap.CustomDomain = "https://example.com"
	resMap.WorkerURL = "https://demo.workers.dev"
	resMap.PlacementMode = "smart"
	resMap.BundleSizeKB = 900
	resMap.BundleGzipKB = 300
	resMap.CloudFrontDomain = "d1.cloudfront.net"
	resMap.FunctionURL = "https://fn.lambda-url.aws"
	resMap.S3BucketName = "demo-assets"
	resMap.CertificateStatus = "ISSUED"
	resMap.Bindings = []core.BindingSummary{{Type: "kv", Name: "CACHE", Target: "abc"}}
	resMap.ProvisionedResources = []core.ResourceSummary{{Kind: "d1", Name: "db", ID: "1"}}
	resMap.DeploymentTime = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	return &resMap
}

func TestStatusPrintServerlessTable(t *testing.T) {
	var cfg config.NextDeployConfig

	cfg.App.Name = "demo"
	cfg.App.Environment = "staging"

	t.Run("cloudflare", func(t *testing.T) {
		stdout, _ := captureCmdStreams(t, func() {
			statusPrintServerlessTable(&cfg, providerCloudflare, "Online", statusTestFullResourceMap())
		})

		for _, want := range []string{
			"Environment:   staging", "Worker:        demo-worker", "Active Ver:    v42",
			"Domain:        https://example.com\n", "Worker URL:    https://demo.workers.dev",
			"Placement:     smart", "Bundle Size:   900 KB raw (300 KB gzip)", "CloudFront:    d1.cloudfront.net",
			"Function URL:  https://fn.lambda-url.aws", "Storage (R2):  demo-assets", "SSL Status:    ISSUED",
			"Bindings:      CACHE (kv)", "Resources:     d1:db", "Deployed At:   Fri, 02 Jan 2026 03:04:05 UTC",
		} {
			if !strings.Contains(stdout, want) {
				t.Errorf("table missing %q:\n%s", want, stdout)
			}
		}
	})

	t.Run("aws", func(t *testing.T) {
		resMap := statusTestFullResourceMap()

		stdout, _ := captureCmdStreams(t, func() {
			statusPrintServerlessTable(&cfg, providerAWS, "Online", resMap)
		})

		for _, want := range []string{"Function:      demo-worker", "Storage (S3):  demo-assets"} {
			if !strings.Contains(stdout, want) {
				t.Errorf("table missing %q:\n%s", want, stdout)
			}
		}

		if strings.Contains(stdout, "Bindings:") {
			t.Errorf("AWS output must not list Cloudflare bindings:\n%s", stdout)
		}
	})

	t.Run("lambda ARN without worker name", func(t *testing.T) {
		var resMap serverless.ServerlessResourceMap

		resMap.LambdaARN = "arn:aws:lambda:fn"

		stdout, _ := captureCmdStreams(t, func() {
			statusPrintComputeLines(providerAWS, &resMap)
		})

		if !strings.Contains(stdout, "Function ARN:  arn:aws:lambda:fn") {
			t.Errorf("stdout = %q", stdout)
		}
	})
}

func TestStatusServerlessProbeURL(t *testing.T) {
	tests := []struct {
		name string
		set  func(*serverless.ServerlessResourceMap)
		want string
	}{
		{name: "custom domain wins", set: func(m *serverless.ServerlessResourceMap) {
			m.CustomDomain, m.WorkerURL = "example.com", "w.dev"
		}, want: "example.com"},
		{name: "worker url", set: func(m *serverless.ServerlessResourceMap) {
			m.WorkerURL, m.CloudFrontDomain = "w.dev", "cf.net"
		}, want: "w.dev"},
		{name: "cloudfront", set: func(m *serverless.ServerlessResourceMap) {
			m.CloudFrontDomain, m.FunctionURL = "cf.net", "fn.aws"
		}, want: "cf.net"},
		{name: "function url", set: func(m *serverless.ServerlessResourceMap) { m.FunctionURL = "fn.aws" }, want: "fn.aws"},
		{name: "nothing", set: func(*serverless.ServerlessResourceMap) {}, want: ""},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			var resMap serverless.ServerlessResourceMap

			testCase.set(&resMap)

			got := statusServerlessProbeURL(&resMap)
			if got != testCase.want {
				t.Errorf("statusServerlessProbeURL() = %q, want %q", got, testCase.want)
			}
		})
	}
}

func TestStatusDescribeProbe(t *testing.T) {
	tests := []struct {
		name        string
		probe       probeResult
		wantPrefix  string
		wantHealthy bool
	}{
		{
			name: "error", probe: probeResult{statusCode: 0, duration: 0, err: errRemoteTestExec},
			wantPrefix: "Unreachable (remote command failed)", wantHealthy: false,
		},
		{
			name: "2xx", probe: probeResult{statusCode: 200, duration: 1500 * time.Microsecond, err: nil},
			wantPrefix: "Online (HTTP 200 - 2ms)", wantHealthy: true,
		},
		{
			name: "3xx", probe: probeResult{statusCode: 301, duration: 0, err: nil},
			wantPrefix: "Online (HTTP 301", wantHealthy: true,
		},
		{
			name: "5xx", probe: probeResult{statusCode: 502, duration: 0, err: nil},
			wantPrefix: "Degraded (HTTP 502", wantHealthy: false,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			desc, healthy := statusDescribeProbe(testCase.probe)
			if !strings.HasPrefix(desc, testCase.wantPrefix) || healthy != testCase.wantHealthy {
				t.Errorf("statusDescribeProbe() = %q, %v; want prefix %q, %v", desc, healthy, testCase.wantPrefix, testCase.wantHealthy)
			}
		})
	}
}

func TestParseDaemonStatusSkipsMalformedPairs(t *testing.T) {
	got := parseDaemonStatus("Status: Online\nPID: 1234\nMemory: 52.10MB\nnot a pair\nTwo Words: x\nEmpty:\n: value")

	want := map[string]string{"status": "Online", "pid": "1234", "memory": "52.10MB"}
	if len(got) != len(want) {
		t.Fatalf("parseDaemonStatus() = %v, want %v", got, want)
	}

	for key, value := range want {
		if got[key] != value {
			t.Errorf("%s = %q, want %q", key, got[key], value)
		}
	}
}

func TestProbeEndpointAddsSchemeAndStopsRedirectLoops(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	loop := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		http.Redirect(writer, req, "/again", http.StatusFound)
	}))
	defer loop.Close()

	res := probeEndpoint(ctx, loop.URL)
	if !errors.Is(res.err, errStatusTooManyRedirects) {
		t.Errorf("redirect loop err = %v, want errStatusTooManyRedirects", res.err)
	}

	// No scheme: https:// is added, so a plain-HTTP listener can't answer it.
	bare := probeEndpoint(ctx, strings.TrimPrefix(loop.URL, "http://"))
	if bare.err == nil {
		t.Error("a bare host must be probed over https")
	}

	bad := probeEndpoint(ctx, "http://bad host")
	if bad.err == nil {
		t.Error("an invalid URL must fail")
	}
}

func TestStatusCloseSSHLogsFailure(t *testing.T) {
	session := newFakeSSHSession()
	session.closeErr = errRemoteTestClose

	captureCmdStreams(t, func() {
		statusCloseSSH(newCmdTestLogger(), session)
	})

	if session.closed != 1 {
		t.Errorf("closed = %d, want 1", session.closed)
	}
}

func TestNewStatusCmdFlags(t *testing.T) {
	cmd := newStatusCmd()
	for _, name := range []string{"json", "environment"} {
		if cmd.Flags().Lookup(name) == nil {
			t.Errorf("flag --%s missing", name)
		}
	}
}
