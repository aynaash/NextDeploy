package config

import (
	"testing"
)

// TestValidateServerConfig_ErrorText pins the exact guidance each failure
// prints; it is what a user reads when `ship` stops before SSH.
func TestValidateServerConfig_ErrorText(t *testing.T) {
	tests := []struct {
		name     string
		srvName  string
		host     string
		username string
		keyPath  string
		want     string
	}{
		{
			name:     "empty host, unnamed server",
			srvName:  "  ",
			host:     " ",
			username: "",
			keyPath:  "",
			want: `server "unnamed" has no host configured; set servers[].host in nextdeploy.yml, ` +
				`export VPS_HOST=203.0.113.10, add VPS_HOST=... to .nextdeploy/.env or .env, ` +
				`or run 'nextdeploy creds set vps'`,
		},
		{
			name:     "unresolved host",
			srvName:  "prod",
			host:     "${PROD_HOST}",
			username: "",
			keyPath:  "",
			want: `server "prod" host "${PROD_HOST}" references unset environment variable PROD_HOST; ` +
				`export PROD_HOST=203.0.113.10, add PROD_HOST=... to .nextdeploy/.env or .env, ` +
				`or run 'nextdeploy creds set vps'`,
		},
		{
			name:     "unresolved username",
			srvName:  "prod",
			host:     "203.0.113.1",
			username: "$DEPLOY_USER",
			keyPath:  "",
			want: `server "prod" username "$DEPLOY_USER" references unset environment variable DEPLOY_USER; ` +
				`export DEPLOY_USER=<user>, add DEPLOY_USER=... to .nextdeploy/.env or .env, ` +
				`or run 'nextdeploy creds set vps'`,
		},
		{
			name:     "unresolved key path",
			srvName:  "prod",
			host:     "203.0.113.1",
			username: "ubuntu",
			keyPath:  "~/.ssh/${KEY}",
			want: `server "prod" key_path "~/.ssh/${KEY}" references unset environment variable KEY; ` +
				`export KEY=<path>, add KEY=... to .nextdeploy/.env or .env, ` +
				`or run 'nextdeploy creds set vps'`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			srv := new(ServerConfig)
			srv.Name = test.srvName
			srv.Host = test.host
			srv.Username = test.username
			srv.KeyPath = test.keyPath

			err := ValidateServerConfig(*srv)
			if err == nil {
				t.Fatalf("want error %q, got nil", test.want)
			}

			if err.Error() != test.want {
				t.Fatalf("error text:\n got %q\nwant %q", err.Error(), test.want)
			}
		})
	}
}

func TestValidateServers_EmptyAndValid(t *testing.T) {
	err := ValidateServers(nil)
	if err == nil || err.Error() != "no servers configured in nextdeploy.yml" {
		t.Fatalf("ValidateServers(nil) = %v", err)
	}

	srv := new(ServerConfig)
	srv.Name = "prod"
	srv.Host = "203.0.113.1"
	srv.Username = "ubuntu"
	srv.KeyPath = "~/.ssh/id"

	err = ValidateServers([]ServerConfig{*srv})
	if err != nil {
		t.Fatalf("ValidateServers(valid) = %v", err)
	}
}
