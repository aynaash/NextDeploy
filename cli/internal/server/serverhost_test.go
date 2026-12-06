package server

import (
	"errors"
	"strings"
	"testing"
)

// The bug this guards: GetDeploymentServer returns the server NAME, and callers
// that need an address (dns.md's A record, the HTML report's "Server IP") used
// to pass that name straight through — telling operators to point their domain
// at the string "production". ServerHost is the resolution step; these cases
// pin the contract that it returns the host and never silently falls back to
// the name.
func TestServerHost(t *testing.T) {
	srv := newTestServer(testConfig(
		testServerConfig("production", "203.0.113.10", 0, ""),
		testServerConfig("staging", "staging.example.com", 0, ""),
		testServerConfig("hostless", "", 0, ""),
	))

	t.Run("resolves the configured host, not the name", func(t *testing.T) {
		got, err := srv.ServerHost("production")
		if err != nil {
			t.Fatalf("ServerHost(production) returned error: %v", err)
		}

		if got != "203.0.113.10" {
			t.Errorf("ServerHost(production) = %q, want the host 203.0.113.10", got)
		}
	})

	t.Run("resolves a non-first server", func(t *testing.T) {
		got, err := srv.ServerHost("staging")
		if err != nil {
			t.Fatalf("ServerHost(staging) returned error: %v", err)
		}

		if got != "staging.example.com" {
			t.Errorf("ServerHost(staging) = %q, want staging.example.com", got)
		}
	})

	t.Run("errors on an unknown server rather than echoing the name", func(t *testing.T) {
		got, err := srv.ServerHost("nope")
		if err == nil {
			t.Fatalf("ServerHost(nope) = %q, want an error", got)
		}

		if got != "" {
			t.Errorf("ServerHost(nope) returned %q alongside its error; want empty", got)
		}

		if !strings.Contains(err.Error(), "nope") {
			t.Errorf("error %q does not name the missing server", err)
		}
	})

	t.Run("errors when the entry has no host", func(t *testing.T) {
		_, err := srv.ServerHost("hostless")
		if err == nil {
			t.Fatal("ServerHost(hostless) succeeded; want an error for an empty host")
		}
	})

	t.Run("errors when no config is loaded", func(t *testing.T) {
		_, err := newTestServer(nil).ServerHost("production")
		if !errors.Is(err, errNoConfigLoaded) {
			t.Fatalf("ServerHost on a config-less ServerStruct = %v, want errNoConfigLoaded", err)
		}
	})

	t.Run("errors when host contains unresolved placeholder", func(t *testing.T) {
		unresolved := newTestServer(testConfig(testServerConfig("production", "${VPS_HOST}", 0, "")))

		_, err := unresolved.ServerHost("production")
		if err == nil {
			t.Fatal("ServerHost succeeded on unresolved ${VPS_HOST}; want error")
		}

		for _, want := range []string{"VPS_HOST", "nextdeploy creds set vps"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q missing %q", err.Error(), want)
			}
		}
	})
}

func TestWithSSH_FailsEarlyOnUnresolvedHost(t *testing.T) {
	srv := newTestServer(testConfig(testServerConfig("production", "${VPS_HOST}", 0, "/nonexistent/key")))

	err := WithSSH()(srv)
	if err == nil {
		t.Fatal("WithSSH succeeded on unresolved ${VPS_HOST}; want error")
	}

	for _, want := range []string{"VPS_HOST", "nextdeploy creds set vps"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("WithSSH error %q missing %q", err.Error(), want)
		}
	}
}
