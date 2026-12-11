package config

import (
	"errors"
	"strings"
	"testing"
)

func selectTestServer(name, host string) ServerConfig {
	return ServerConfig{
		WebServer:     nil,
		Name:          name,
		Host:          host,
		Port:          0,
		Username:      "deploy",
		Password:      "",
		KeyPath:       "",
		SSHKey:        "",
		KeyPassphrase: "",
	}
}

func selectTestFleet() []ServerConfig {
	return []ServerConfig{
		selectTestServer("web-01", "10.0.0.11"),
		selectTestServer("web-02", "10.0.0.12"),
		selectTestServer("web-03", "10.0.0.13"),
	}
}

func byName(name string) ServerSelection { return ServerSelection{Name: name, All: false} }

func TestSelectServersPicks(t *testing.T) {
	t.Parallel()

	one := []ServerConfig{selectTestServer("web-01", "10.0.0.11")}
	three := selectTestFleet()
	halfResolved := []ServerConfig{
		selectTestServer("web-01", "10.0.0.11"),
		selectTestServer("web-02", "${VPS_HOST_2}"),
	}

	tests := []struct {
		name    string
		servers []ServerConfig
		sel     ServerSelection
		want    string
	}{
		{name: "single server, no flag", servers: one, sel: byName(""), want: "web-01"},
		{name: "single server, named", servers: one, sel: byName("web-01"), want: "web-01"},
		{name: "match by name", servers: three, sel: byName("web-02"), want: "web-02"},
		{name: "match by host", servers: three, sel: byName("10.0.0.13"), want: "web-03"},
		{name: "case-insensitive and trimmed", servers: three, sel: byName("  WEB-02 "), want: "web-02"},
		{name: "all", servers: three, sel: ServerSelection{Name: "", All: true}, want: "web-01,web-02,web-03"},
		{name: "only the selected server is validated", servers: halfResolved, sel: byName("web-01"), want: "web-01"},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			got, err := SelectServers(testCase.servers, testCase.sel)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			names := make([]string, 0, len(got))
			for i := range got {
				names = append(names, got[i].Name)
			}

			if strings.Join(names, ",") != testCase.want {
				t.Errorf("got %v, want %s", names, testCase.want)
			}
		})
	}
}

func TestSelectServersRefuses(t *testing.T) {
	t.Parallel()

	three := selectTestFleet()
	unnamed := []ServerConfig{selectTestServer("", "10.0.0.21"), selectTestServer("", "10.0.0.22")}
	unresolved := []ServerConfig{selectTestServer("bad", "${MISSING_HOST}")}

	tests := []struct {
		name     string
		servers  []ServerConfig
		sel      ServerSelection
		wantText string
		wantIs   error
	}{
		{
			name: "several servers, no flag", servers: three, sel: byName(""),
			wantText: "nextdeploy.yml lists 3 servers (web-01, web-02, web-03); choose one with --server, e.g. --server web-01",
			wantIs:   ErrServerChoiceRequired,
		},
		{
			name: "unnamed servers are offered by host", servers: unnamed, sel: byName(""),
			wantText: "--server 10.0.0.21", wantIs: ErrServerChoiceRequired,
		},
		{
			name: "unknown name lists the real ones", servers: three, sel: byName("web-09"),
			wantText: `"web-09" not found in nextdeploy.yml (configured: web-01, web-02, web-03)`,
			wantIs:   ErrServerNotFound,
		},
		{
			name: "all plus a name", servers: three, sel: ServerSelection{Name: "web-01", All: true},
			wantText: "cannot combine --all with --server", wantIs: ErrServerAllWithName,
		},
		{name: "no servers", servers: nil, sel: byName(""), wantText: "no servers configured", wantIs: ErrNoServers},
		{
			name: "selected server is validated", servers: unresolved, sel: byName(""),
			wantText: "MISSING_HOST", wantIs: ErrInvalidServerConfig,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			got, err := SelectServers(testCase.servers, testCase.sel)
			if err == nil {
				t.Fatalf("want an error, got %v", got)
			}

			if !strings.Contains(err.Error(), testCase.wantText) {
				t.Errorf("error %q does not contain %q", err, testCase.wantText)
			}

			if !errors.Is(err, testCase.wantIs) {
				t.Errorf("error %q is not %v", err, testCase.wantIs)
			}
		})
	}
}
