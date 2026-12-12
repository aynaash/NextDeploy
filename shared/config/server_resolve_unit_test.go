package config

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

// fakeEnv is an envLookup over a fixed map; empty values count as unset,
// matching buildEnvLookup.
func fakeEnv(vars map[string]string) envLookup {
	return func(name string) (string, bool) {
		v, ok := vars[name]

		return v, ok && v != ""
	}
}

// fakeCreds is a credLoader over a fixed map that counts loads per key.
type fakeCreds struct {
	entries map[string]map[string]string
	loads   map[string]int
}

var errNoEntry = errors.New("no credstore entry")

func newFakeCreds(entries map[string]map[string]string) *fakeCreds {
	return &fakeCreds{entries: entries, loads: map[string]int{}}
}

func (f *fakeCreds) load(key string) (map[string]string, error) {
	f.loads[key]++

	entry, ok := f.entries[key]
	if !ok {
		return nil, errNoEntry
	}

	return entry, nil
}

func TestParseDotEnvLine(t *testing.T) {
	tests := []struct {
		line    string
		wantKey string
		wantVal string
		wantOK  bool
	}{
		{line: "", wantKey: "", wantVal: "", wantOK: false},
		{line: "  # comment", wantKey: "", wantVal: "", wantOK: false},
		{line: "NOEQUALS", wantKey: "", wantVal: "", wantOK: false},
		{line: "=value", wantKey: "", wantVal: "", wantOK: false},
		{line: " = value", wantKey: "", wantVal: "", wantOK: false},
		{line: "KEY=value", wantKey: "KEY", wantVal: "value", wantOK: true},
		{line: "export  KEY = spaced ", wantKey: "KEY", wantVal: "spaced", wantOK: true},
		{line: `KEY="quoted # kept"`, wantKey: "KEY", wantVal: "quoted # kept", wantOK: true},
		{line: `KEY='single'`, wantKey: "KEY", wantVal: "single", wantOK: true},
		{line: `KEY="mismatched'`, wantKey: "KEY", wantVal: `"mismatched'`, wantOK: true},
		{line: `KEY="`, wantKey: "KEY", wantVal: `"`, wantOK: true},
		{line: "KEY=203.0.113.10 # prod", wantKey: "KEY", wantVal: "203.0.113.10", wantOK: true},
		{line: "KEY=a\t# tab comment", wantKey: "KEY", wantVal: "a", wantOK: true},
		{line: "KEY=#all comment", wantKey: "KEY", wantVal: "", wantOK: true},
		{line: "KEY=pass#word", wantKey: "KEY", wantVal: "pass#word", wantOK: true},
		{line: "KEY=a=b", wantKey: "KEY", wantVal: "a=b", wantOK: true},
	}

	for _, test := range tests {
		key, val, ok := parseDotEnvLine(test.line)
		if key != test.wantKey || val != test.wantVal || ok != test.wantOK {
			t.Errorf("parseDotEnvLine(%q) = (%q, %q, %v), want (%q, %q, %v)",
				test.line, key, val, ok, test.wantKey, test.wantVal, test.wantOK)
		}
	}
}

func TestReadDotEnvFile(t *testing.T) {
	dir := t.TempDir()

	if got := readDotEnvFile(dir + "/missing.env"); len(got) != 0 {
		t.Fatalf("missing file = %v, want empty map", got)
	}

	path := dir + "/.env"
	writeDotEnv(t, path, "# header\nA=1\n\nexport B=\"two\"\nbad line\n")

	want := map[string]string{"A": "1", "B": "two"}
	if got := readDotEnvFile(path); !reflect.DeepEqual(got, want) {
		t.Fatalf("readDotEnvFile = %v, want %v", got, want)
	}
}

func TestExpandVars(t *testing.T) {
	env := fakeEnv(map[string]string{"HOST": "203.0.113.5", "EMPTY": ""})

	tests := []struct {
		name      string
		raw       string
		allowBare bool
		want      string
	}{
		{name: "empty", raw: "", allowBare: true, want: ""},
		{name: "bare set", raw: " $HOST ", allowBare: true, want: "203.0.113.5"},
		{name: "bare unset kept verbatim", raw: " $NOPE ", allowBare: true, want: " $NOPE "},
		{name: "bare not expanded without allowBare", raw: "$HOST", allowBare: false, want: "$HOST"},
		{name: "braced set", raw: "ssh://${HOST}:22", allowBare: false, want: "ssh://203.0.113.5:22"},
		{name: "braced default", raw: "${NOPE:-fallback}", allowBare: false, want: "fallback"},
		{name: "empty default", raw: "x${NOPE:-}y", allowBare: false, want: "xy"},
		{name: "empty var uses default", raw: "${EMPTY:-d}", allowBare: true, want: "d"},
		{name: "unresolved kept", raw: "${A}-${HOST}", allowBare: true, want: "${A}-203.0.113.5"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var got string
			if test.allowBare {
				got = expandVarsAllowBare(test.raw, env)
			} else {
				got = expandBracedVars(test.raw, env)
			}

			if got != test.want {
				t.Fatalf("got %q, want %q", got, test.want)
			}
		})
	}
}

func TestExtractUnresolvedVars(t *testing.T) {
	tests := map[string][]string{
		"":                       nil,
		"   ":                    nil,
		"literal":                nil,
		"$BARE":                  {"BARE"},
		" ${A} ${B:-x} ${A} ":    {"A", "B"},
		"prefix-$NOT_WHOLE-tail": nil,
	}

	for input, want := range tests {
		if got := ExtractUnresolvedVars(input); !reflect.DeepEqual(got, want) {
			t.Errorf("ExtractUnresolvedVars(%q) = %v, want %v", input, got, want)
		}
	}
}

func TestServerKeys(t *testing.T) {
	credKeys := map[string]string{
		"":                "",
		" -- ":            "",
		"Production":      "vps-production",
		"EU West / box_1": "vps-eu-west-box_1",
	}
	for input, want := range credKeys {
		if got := ServerCredstoreKey(input); got != want {
			t.Errorf("ServerCredstoreKey(%q) = %q, want %q", input, got, want)
		}
	}

	suffixes := map[string]string{
		"":                "",
		"production":      "PRODUCTION",
		"eu-west / box_1": "EU_WEST_BOX_1",
	}
	for input, want := range suffixes {
		if got := serverEnvSuffix(input); got != want {
			t.Errorf("serverEnvSuffix(%q) = %q, want %q", input, got, want)
		}
	}
}

// sshKeyServer is a fully set server entry whose ssh_key is ${SSH_PRIVATE_KEY}.
func sshKeyServer(keyPath, passphrase string) ServerConfig {
	return ServerConfig{
		WebServer: nil, Name: "web-01", Host: "203.0.113.11", Port: 0, Username: "deploy", Password: "",
		KeyPath: keyPath, SSHKey: "${SSH_PRIVATE_KEY}", KeyPassphrase: passphrase,
	}
}

func TestResolveServersWith(t *testing.T) {
	t.Run("ssh_key reads ${SSH_PRIVATE_KEY}, so one nextdeploy.yml serves laptop and CI", func(t *testing.T) {
		// Resolution copies the value verbatim; parsing it is the SSH client's job.
		const pemKey = "line one\nline two\n"

		servers := []ServerConfig{sshKeyServer("", "")}

		resolveServersWith(servers, fakeEnv(map[string]string{"SSH_PRIVATE_KEY": pemKey}), newFakeCreds(nil).load)

		if servers[0].SSHKey != pemKey {
			t.Fatalf("ssh_key = %q, want the variable's value", servers[0].SSHKey)
		}
	})

	t.Run("an unset ${SSH_PRIVATE_KEY} stays a placeholder", func(t *testing.T) {
		servers := []ServerConfig{sshKeyServer("", "")}

		resolveServersWith(servers, fakeEnv(nil), newFakeCreds(nil).load)

		if servers[0].SSHKey != "${SSH_PRIVATE_KEY}" {
			t.Fatalf("ssh_key = %q, want the placeholder left alone", servers[0].SSHKey)
		}
	})

	t.Run("an ssh_key placeholder alone triggers resolution", func(t *testing.T) {
		servers := []ServerConfig{sshKeyServer("~/.ssh/id", " ")}

		if !needsServerResolution(servers) {
			t.Fatal("a ${VAR} in ssh_key did not trigger resolution")
		}
	})

	t.Run("single server fills every field from env and creds", func(t *testing.T) {
		creds := newFakeCreds(map[string]map[string]string{
			"vps": {"key_passphrase": "from-creds"},
		})
		env := fakeEnv(map[string]string{
			"VPS_HOST":                "203.0.113.9",
			"VPS_USERNAME_PRODUCTION": "per-server-user",
			"VPS_SSH_KEY_PATH":        "~/.ssh/fallback",
			"PASS":                    "secret",
		})

		servers := make([]ServerConfig, 1)
		servers[0].Name = "production"
		servers[0].Password = "${PASS}"

		resolveServersWith(servers, env, creds.load)

		got := servers[0]
		if got.Host != "203.0.113.9" || got.Username != "per-server-user" || got.KeyPath != "~/.ssh/fallback" {
			t.Fatalf("resolved = %+v", got)
		}

		if got.KeyPassphrase != "from-creds" || got.Password != "secret" {
			t.Fatalf("passphrase/password = %q/%q", got.KeyPassphrase, got.Password)
		}

		if creds.loads["vps-production"] != 1 || creds.loads["vps"] != 1 {
			t.Fatalf("credstore loads = %v, want each key loaded once", creds.loads)
		}
	})

	t.Run("multi server: generic creds never fill a host without a placeholder", func(t *testing.T) {
		creds := newFakeCreds(map[string]map[string]string{
			"vps":   {"host": "192.0.2.1", "username": "generic-user"},
			"vps-b": {"username": "b-user"},
		})

		servers := make([]ServerConfig, 2)
		servers[0].Name = "a"
		servers[1].Name = "b"
		servers[1].Host = "${VPS_HOST}"

		resolveServersWith(servers, fakeEnv(nil), creds.load)

		if servers[0].Host != "" {
			t.Fatalf("server a host = %q, want empty (generic creds must not clobber)", servers[0].Host)
		}

		if servers[1].Host != "192.0.2.1" {
			t.Fatalf("server b host = %q, want generic creds via ${VPS_HOST}", servers[1].Host)
		}

		if servers[0].Username != "generic-user" {
			t.Fatalf("username = %q, want generic creds", servers[0].Username)
		}

		if servers[1].Username != "b-user" {
			t.Fatalf("server b username = %q, want its own credstore entry", servers[1].Username)
		}
	})

	t.Run("passphrase of spaces is a real value", func(t *testing.T) {
		creds := newFakeCreds(map[string]map[string]string{"vps": {"key_passphrase": "creds"}})

		servers := make([]ServerConfig, 1)
		servers[0].Name = "x"
		servers[0].KeyPassphrase = "  "

		resolveServersWith(servers, fakeEnv(nil), creds.load)

		if servers[0].KeyPassphrase != "  " {
			t.Fatalf("passphrase = %q, want untouched", servers[0].KeyPassphrase)
		}
	})
}

func TestResolveServers_SkipsWhenNothingToResolve(t *testing.T) {
	resolveServers(nil)
	resolveServers(new(NextDeployConfig))

	cfg := new(NextDeployConfig)
	cfg.Servers = make([]ServerConfig, 1)
	cfg.Servers[0] = ServerConfig{
		WebServer:     nil,
		Name:          "prod",
		Host:          "203.0.113.1",
		Port:          22,
		Username:      "ubuntu",
		Password:      "",
		KeyPath:       "~/.ssh/id",
		SSHKey:        "",
		KeyPassphrase: "pw",
	}
	want := cfg.Servers[0]

	resolveServers(cfg)

	if cfg.Servers[0] != want {
		t.Fatalf("fully specified server changed: %+v", cfg.Servers[0])
	}
}

func TestServerErrorsWrapSentinels(t *testing.T) {
	err := ValidateServers(nil)
	if !errors.Is(err, ErrNoServers) {
		t.Fatalf("ValidateServers(nil) = %v, want ErrNoServers", err)
	}

	var empty ServerConfig

	err = ValidateServerConfig(&empty)
	if !errors.Is(err, ErrInvalidServerConfig) {
		t.Fatalf("ValidateServerConfig(empty) = %v, want ErrInvalidServerConfig", err)
	}
}

func TestServerEnvNames(t *testing.T) {
	t.Parallel()

	for server, want := range map[string]string{
		"web-01":  "SSH_PRIVATE_KEY_WEB_01,SSH_PRIVATE_KEY",
		"Prod.EU": "SSH_PRIVATE_KEY_PROD_EU,SSH_PRIVATE_KEY",
		"":        "SSH_PRIVATE_KEY",
		"---":     "SSH_PRIVATE_KEY",
	} {
		got := strings.Join(ServerEnvNames(server, "SSH_PRIVATE_KEY"), ",")
		if got != want {
			t.Errorf("ServerEnvNames(%q) = %s, want %s", server, got, want)
		}
	}
}
