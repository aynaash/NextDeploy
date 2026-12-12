package cmd

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestMCPIngressToolsBuildArgv(t *testing.T) {
	tests := []struct {
		name string
		tool string
		args map[string]any
		want string
	}{
		{name: "status", tool: mcpToolIngressStatus, args: map[string]any{}, want: "ingress status --json"},
		{
			name: "dry run", tool: mcpToolIngressApply, args: map[string]any{mcpArgDryRun: true},
			want: "ingress apply --json --dry-run",
		},
		{
			name: "confirmed apply", tool: mcpToolIngressApply,
			args: map[string]any{mcpArgDryRun: false, mcpArgConfirm: true, mcpArgRotateCert: true},
			want: "ingress apply --json --rotate-cert",
		},
		{
			name: "drain", tool: mcpToolDrain, args: map[string]any{mcpArgServer: "web-02", mcpArgConfirmProduction: true},
			want: "drain --json -- web-02",
		},
		{
			name: "undrain by host", tool: mcpToolUndrain,
			args: map[string]any{mcpArgServer: "2001:db8::2", mcpArgConfirmProduction: true},
			want: "undrain --json -- 2001:db8::2",
		},
	}

	for _, testCase := range tests {
		cli := newMCPFakeCLI(0, `{"server":"web-02","in_rotation":false}`, "")

		_, isErr := callToolTrusted(t, cli, testCase.tool, testCase.args)
		if isErr {
			t.Errorf("%s: unexpected tool error", testCase.name)
		}

		if got := strings.Join(cli.lastArgs(), " "); got != testCase.want {
			t.Errorf("%s: argv = %q, want %q", testCase.name, got, testCase.want)
		}
	}
}

// Nothing that changes the load balancer runs without an explicit yes, and
// no server value can smuggle in a flag.
func TestMCPIngressToolsRefuse(t *testing.T) {
	tests := []struct {
		name string
		tool string
		args map[string]any
		want string
	}{
		{name: "apply without dry_run", tool: mcpToolIngressApply, args: map[string]any{}, want: "dry_run is required"},
		{
			name: "dry_run as a string", tool: mcpToolIngressApply, args: map[string]any{mcpArgDryRun: "false"},
			want: "dry_run is required",
		},
		{
			name: "apply without confirm", tool: mcpToolIngressApply, args: map[string]any{mcpArgDryRun: false},
			want: "confirm=true",
		},
		{
			name: "drain without server", tool: mcpToolDrain, args: map[string]any{mcpArgConfirmProduction: true},
			want: "server is required",
		},
		{
			name: "drain without confirm", tool: mcpToolDrain, args: map[string]any{mcpArgServer: "web-01"},
			want: "confirm_production=true",
		},
		{
			name: "undrain without confirm", tool: mcpToolUndrain, args: map[string]any{mcpArgServer: "web-01"},
			want: "confirm_production=true",
		},
	}

	for _, testCase := range tests {
		cli := newMCPFakeCLI(0, "{}", "")

		payload, isErr := callTool(t, cli, testCase.tool, testCase.args)
		if !isErr || !strings.Contains(payloadText(payload), testCase.want) {
			t.Errorf("%s: payload %v (isErr %v), want an error with %q", testCase.name, payload, isErr, testCase.want)
		}

		if len(cli.calls) != 0 {
			t.Errorf("%s: the CLI must not run", testCase.name)
		}
	}

	for _, tool := range []string{mcpToolDrain, mcpToolUndrain} {
		for _, bad := range []string{"--all", "-v", "web 01", "web-01;rm", "$(id)"} {
			cli := newMCPFakeCLI(0, "", "")

			_, isErr := callTool(t, cli, tool, map[string]any{mcpArgServer: bad, mcpArgConfirmProduction: true})
			if !isErr || len(cli.calls) != 0 {
				t.Errorf("%s server=%q: expected a validation error and no CLI run", tool, bad)
			}
		}
	}
}

// A failed apply still returns its report, flagged as an error; a failed
// drain returns the CLI output.
func TestMCPIngressToolsReportFailures(t *testing.T) {
	cli := newMCPFakeCLI(1, `{"dry_run":false,"changes":[],"error":"cloudflare: 403"}`, "")

	payload, isErr := callToolTrusted(t, cli, mcpToolIngressApply, map[string]any{mcpArgDryRun: false, mcpArgConfirm: true})
	if !isErr || !strings.Contains(payloadText(payload), "cloudflare: 403") {
		t.Errorf("apply failure: %v %v", payload, isErr)
	}

	cli = newMCPFakeCLI(1, "", "drain: would leave no server in rotation")

	payload, isErr = callToolTrusted(t, cli, mcpToolDrain,
		map[string]any{mcpArgServer: "web-01", mcpArgConfirmProduction: true})
	if !isErr || !strings.Contains(payloadText(payload), "no server in rotation") {
		t.Errorf("drain failure: %v %v", payload, isErr)
	}

	cli = newMCPFakeCLI(1, "", "not cloudflare_lb")

	_, isErr = callTool(t, cli, mcpToolIngressStatus, map[string]any{})
	if !isErr {
		t.Error("status failure must be a tool error")
	}
}

// payloadText is the whole payload as JSON, for substring checks.
func payloadText(payload map[string]any) string {
	data, err := json.Marshal(payload)
	if err != nil {
		return err.Error()
	}

	return string(data)
}
