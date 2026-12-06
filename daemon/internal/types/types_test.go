package types_test

import (
	"encoding/json"
	"testing"

	"github.com/aynaash/nextdeploy/daemon/internal/types"
)

// The JSON field names are the CLI-daemon wire protocol. These tests pin
// them so a rename shows up as a failing test rather than a broken deploy.

func TestCommandWireFormat(t *testing.T) {
	t.Parallel()

	cmd := types.Command{
		Type:      types.CommandTypeSwitch,
		Args:      map[string]any{"app": "shop"},
		Signature: "sig",
		Timestamp: 1700000000,
		Nonce:     "n1",
	}

	got, err := json.Marshal(cmd)
	if err != nil {
		t.Fatal(err)
	}

	want := `{"type":"switch","args":{"app":"shop"},"signature":"sig","timestamp":1700000000,"nonce":"n1"}`
	if string(got) != want {
		t.Fatalf("Command JSON =\n%s\nwant\n%s", got, want)
	}

	unsigned := types.Command{Type: types.CommandTypePull, Args: nil, Signature: "", Timestamp: 0, Nonce: ""}

	got, err = json.Marshal(unsigned)
	if err != nil {
		t.Fatal(err)
	}

	if string(got) != `{"type":"pull","args":null}` {
		t.Fatalf("unsigned Command JSON = %s", got)
	}
}

func TestCommandTypeValues(t *testing.T) {
	t.Parallel()

	if types.CommandTypePull != "pull" || types.CommandTypeSwitch != "switch" || types.CommandTypeCaddy != "caddy" {
		t.Fatal("command type strings are part of the wire protocol and must not change")
	}
}

func TestResponseWireFormat(t *testing.T) {
	t.Parallel()

	var resp types.Response

	err := json.Unmarshal([]byte(`{"success":true,"message":"ok","data":{"n":1}}`), &resp)
	if err != nil {
		t.Fatal(err)
	}

	if !resp.Success || resp.Message != "ok" || resp.Data == nil {
		t.Fatalf("Response = %+v", resp)
	}

	got, err := json.Marshal(types.Response{Success: false, Message: "no", Data: nil})
	if err != nil {
		t.Fatal(err)
	}

	if string(got) != `{"success":false,"message":"no"}` {
		t.Fatalf("Response JSON = %s", got)
	}
}

func TestDaemonConfigFieldNames(t *testing.T) {
	t.Parallel()

	raw := `{
		"socket_path": "/run/nd.sock", "socket_mode": "0660", "docker_socket": "/var/run/docker.sock",
		"container_prefix": "nd-", "log_level": "info", "log_dir": "/var/log/nd",
		"log_max_size": 10, "log_max_backups": 3, "config_path": "/etc/nd.json",
		"security_secret": "s", "ip_whitelist": ["10.0.0.1"], "rate_limit_rate": 1.5,
		"rate_limit_burst": 4, "tls_cert_file": "c", "tls_key_file": "k", "tls_ca_file": "ca",
		"tcp_listen_addr": ":9443"
	}`

	var cfg types.DaemonConfig

	err := json.Unmarshal([]byte(raw), &cfg)
	if err != nil {
		t.Fatal(err)
	}

	if cfg.SocketPath != "/run/nd.sock" || cfg.SocketMode != "0660" || cfg.DockerSocket == "" ||
		cfg.ContainerPrefix != "nd-" || cfg.LogLevel != "info" || cfg.LogDir == "" ||
		cfg.LogMaxSize != 10 || cfg.LogMaxBackups != 3 || cfg.ConfigPath == "" ||
		cfg.SecuritySecret != "s" || len(cfg.IPWhitelist) != 1 || cfg.RateLimitRate != 1.5 ||
		cfg.RateLimitBurst != 4 || cfg.TLSCertFile != "c" || cfg.TLSKeyFile != "k" ||
		cfg.TLSCAFile != "ca" || cfg.TCPListenAddr != ":9443" {
		t.Fatalf("DaemonConfig did not pick up every field: %+v", cfg)
	}
}

func TestLoggerAndContainerFieldNames(t *testing.T) {
	t.Parallel()

	var logCfg types.LoggerConfig

	err := json.Unmarshal([]byte(`{"log_dir":"d","log_file_name":"f","max_file_size":5,"max_backups":2}`), &logCfg)
	if err != nil {
		t.Fatal(err)
	}

	if logCfg != (types.LoggerConfig{LogDir: "d", LogFileName: "f", MaxFileSize: 5, MaxBackups: 2}) {
		t.Fatalf("LoggerConfig = %+v", logCfg)
	}

	var info types.ContainerInfo

	err = json.Unmarshal([]byte(`{"name":"n","status":"up","image":"i","ports":["80"],"created":"c"}`), &info)
	if err != nil {
		t.Fatal(err)
	}

	if info.Name != "n" || info.Status != "up" || info.Image != "i" || len(info.Ports) != 1 || info.Created != "c" {
		t.Fatalf("ContainerInfo = %+v", info)
	}
}
