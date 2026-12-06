package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const logsCovTelemetryRoute = "POST /client/v4/accounts/" + cfFakeAccountID + "/workers/observability/telemetry/query"

func TestLogsCloudflareQuery(t *testing.T) {
	emptyEvents := map[string]cfFakeReply{
		logsCovTelemetryRoute: {status: http.StatusOK, result: map[string]any{"events": map[string]any{"events": []any{}}}},
	}

	tests := []struct {
		name     string
		routes   map[string]cfFakeReply
		wantCode int
		wantLog  string
	}{
		{name: "empty window", routes: emptyEvents, wantCode: -1, wantLog: "Querying Cloudflare Workers telemetry"},
		{name: "query rejected", routes: nil, wantCode: 1, wantLog: "Cloudflare telemetry query failed"},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			fake := cfFakeStart(t, tcase.routes)

			opts := logsTestOpts("")
			opts.Since = time.Hour
			opts.AsJSON = true

			var (
				err error
				buf bytes.Buffer
			)

			stdout, _ := rootTestCaptureOutput(t, func() {
				err = logsCloudflare(context.Background(), rootTestLogger(&buf),
					logsTestServerlessConfig(providerCloudflare), opts)
			})

			if got := rootTestExitCode(err); got != tcase.wantCode || !strings.Contains(buf.String(), tcase.wantLog) {
				t.Fatalf("exit %d, want %d with %q:\n%s", got, tcase.wantCode, tcase.wantLog, buf.String())
			}

			if !fake.called(logsCovTelemetryRoute) {
				t.Error("the telemetry API was never queried")
			}

			if tcase.wantCode == -1 && !json.Valid([]byte(strings.TrimSpace(stdout))) {
				t.Errorf("--json output is not JSON: %q", stdout)
			}
		})
	}
}

func TestLogsCloudflareFallsBackToWranglerWhenTailNeverConnects(t *testing.T) {
	// The tail session can't be created (the fake has no tails route). A tail
	// that never connects won't fix itself, so logs hands over to wrangler
	// instead of retrying forever.
	fake := cfFakeStart(t, nil)

	bin := t.TempDir()
	argsFile := filepath.Join(bin, "args")
	script := "#!/bin/sh\necho \"$@\" > '" + argsFile + "'\n"

	err := os.WriteFile(filepath.Join(bin, "wrangler"), []byte(script), 0o700) //nolint:gosec // G306: the fake wrangler must be executable.
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("PATH", bin)

	var buf bytes.Buffer

	_, _ = rootTestCaptureOutput(t, func() {
		err = logsCloudflare(t.Context(), rootTestLogger(&buf), logsTestServerlessConfig(providerCloudflare), logsTestOpts(""))
	})
	if err != nil {
		t.Fatalf("logsCloudflare: %v\n%s", err, buf.String())
	}

	if !fake.called("POST /client/v4/accounts/" + cfFakeAccountID + "/workers/scripts/shop-staging/tails") {
		t.Error("no tail session was requested")
	}

	if !strings.Contains(buf.String(), "Falling back to wrangler") {
		t.Errorf("no fallback warning:\n%s", buf.String())
	}

	args, err := os.ReadFile(filepath.Clean(argsFile))
	if err != nil || strings.TrimSpace(string(args)) != "tail shop-staging" {
		t.Errorf("wrangler args = %q, %v; want \"tail shop-staging\"", args, err)
	}
}

func TestLogsCommandRunsAndRoutesVPS(t *testing.T) {
	rootTestProject(t, "")

	cmd := newLogsCmd()
	cmd.SetArgs(nil)

	var err error

	_, logs := rootTestCaptureOutput(t, func() { err = cmd.Execute() })
	if rootTestExitCode(err) != 1 || !strings.Contains(logs, "Failed to load config") {
		t.Errorf("logs without config: exit %d\n%s", rootTestExitCode(err), logs)
	}

	rootTestProject(t, "target_type: vps\napp:\n  name: shop\n")

	_, logs = rootTestCaptureOutput(t, func() { err = runLogs(newLogsCmd(), logsTestFlags()) })
	if rootTestExitCode(err) != 1 || !strings.Contains(logs, "Failed to") {
		t.Errorf("logs on a VPS without servers: exit %d\n%s", rootTestExitCode(err), logs)
	}
}
