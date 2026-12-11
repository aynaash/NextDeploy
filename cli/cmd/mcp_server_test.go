package cmd

import (
	"strings"
	"testing"
)

// mcpServerTools are the tools that act on a VPS and so take `server`.
func mcpServerTools() []string {
	return []string{
		mcpToolShip, mcpToolStatus, mcpToolLogs, mcpToolTraffic, mcpToolSecurityCheck, mcpToolRollback,
	}
}

// Without `server`, an agent cannot use a project whose nextdeploy.yml lists
// several servers at all: every VPS command refuses to guess.
func TestMCPServerToolsAcceptServer(t *testing.T) {
	tools := map[string]mcpTool{}
	for _, tool := range getMCPTools() {
		tools[tool.Name] = tool
	}

	for _, name := range mcpServerTools() {
		schema, isMap := tools[name].InputSchema.(map[string]any)
		if !isMap {
			t.Fatalf("%s: schema is %T", name, tools[name].InputSchema)
		}

		props, hasProps := schema["properties"].(map[string]any)
		if !hasProps {
			t.Fatalf("%s: schema has no properties", name)
		}

		if _, has := props[mcpArgServer]; !has {
			t.Errorf("%s: schema has no %q property", name, mcpArgServer)
		}
	}
}

func TestMCPPassesServerThrough(t *testing.T) {
	tests := []struct {
		tool string
		args map[string]any
		want string
	}{
		{
			tool: mcpToolShip,
			args: map[string]any{mcpArgEnvironment: "pr-7", mcpArgServer: "web-02"},
			want: "ship --json --verify --environment pr-7 --server web-02",
		},
		{
			tool: mcpToolRollback,
			args: map[string]any{mcpArgEnvironment: "staging", "steps": 1, mcpArgServer: "10.0.0.12"},
			want: "rollback --steps 1 --environment staging --server 10.0.0.12",
		},
		{
			tool: mcpToolStatus,
			args: map[string]any{mcpArgServer: "2001:db8::1"},
			want: "status --json --server 2001:db8::1",
		},
		{
			tool: mcpToolSecurityCheck,
			args: map[string]any{mcpArgServer: "web-01.example.com"},
			want: "security check --json --server web-01.example.com",
		},
		{
			tool: mcpToolTraffic,
			args: map[string]any{mcpArgServer: "web-01"},
			want: "logs traffic --since 24h --json --server web-01",
		},
		{
			tool: mcpToolLogs,
			args: map[string]any{mcpArgServer: "web-01"},
			want: "logs --errors --since 15m --json --server web-01",
		},
		{
			tool: mcpToolStatus,
			args: map[string]any{},
			want: "status --json",
		},
	}

	for _, testCase := range tests {
		cli := newMCPFakeCLI(0, `{"status":"success"}`, "")
		callTool(t, cli, testCase.tool, testCase.args)

		if got := strings.Join(cli.lastArgs(), " "); got != testCase.want {
			t.Errorf("%s argv = %q, want %q", testCase.tool, got, testCase.want)
		}
	}
}

// Tool input becomes argv, so a "server" must not smuggle in a flag.
func TestMCPRejectsServerFlagInjection(t *testing.T) {
	for _, tool := range mcpServerTools() {
		for _, bad := range []string{"--all", "-v", "web 01", "web-01;rm", "$(id)"} {
			cli := newMCPFakeCLI(0, "", "")

			_, isErr := callTool(t, cli, tool, map[string]any{mcpArgEnvironment: "pr-1", mcpArgServer: bad})
			if !isErr {
				t.Errorf("%s server=%q: expected a validation error", tool, bad)
			}

			if len(cli.calls) != 0 {
				t.Errorf("%s server=%q: the CLI must not run", tool, bad)
			}
		}
	}
}
