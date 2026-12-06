package daemon

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveToolFallbacks(t *testing.T) {
	binDir := t.TempDir()

	//nolint:gosec // G306: a fake tool must be executable for LookPath to find it.
	err := os.WriteFile(filepath.Join(binDir, "faketool"), []byte("#!/bin/sh\n"), 0o700)
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("PATH", binDir)

	if got := resolveTool("faketool"); got != filepath.Join(binDir, "faketool") {
		t.Errorf("resolveTool(faketool) = %q, want the PATH entry", got)
	}

	fallbacks := map[string]string{
		"tar":       "/usr/bin/tar",
		"find":      "/usr/bin/find",
		"chown":     "/usr/bin/chown",
		"chmod":     "/usr/bin/chmod",
		"systemctl": "/usr/bin/systemctl",
		"caddy":     "/usr/bin/caddy",
		"unknown":   "unknown",
	}

	for name, want := range fallbacks {
		if got := resolveTool(name); got != want {
			t.Errorf("resolveTool(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestValidateDomain(t *testing.T) {
	valid := []string{"localhost", "example.com", "a-b.example.co", "x1.io"}
	for _, domain := range valid {
		err := validateDomain(domain)
		if err != nil {
			t.Errorf("validateDomain(%q) = %v, want nil", domain, err)
		}
	}

	invalid := []string{"", "Example.com", "example", "-a.com", "a..com", "a.c", "example.com.", "a_b.com"}
	for _, domain := range invalid {
		err := validateDomain(domain)
		if !errors.Is(err, errInvalidDomainName) {
			t.Errorf("validateDomain(%q) = %v, want errInvalidDomainName", domain, err)
		}
	}
}

func TestValidateAppNameKeepsSharedMessage(t *testing.T) {
	err := validateAppName("ok-app")
	if err != nil {
		t.Fatalf("valid name rejected: %v", err)
	}

	err = validateAppName("Bad Name")
	if err == nil || !strings.HasPrefix(err.Error(), "\n╭─ INVALID app.name") {
		t.Errorf("err = %q, want the shared boxed message unchanged", err)
	}
}

func TestStringArg(t *testing.T) {
	args := map[string]any{"name": "app", "count": 3}

	value, found := StringArg(args, "name")
	if !found || value != "app" {
		t.Errorf("StringArg(name) = %q, %v", value, found)
	}

	value, found = StringArg(args, "count")
	if found || value != "" {
		t.Errorf("StringArg(count) = %q, %v; non-strings must not be found", value, found)
	}

	value, found = StringArg(args, "missing")
	if found || value != "" {
		t.Errorf("StringArg(missing) = %q, %v", value, found)
	}
}

func TestCoalesce(t *testing.T) {
	if got := Coalesce("", "b", "c"); got != "b" {
		t.Errorf("Coalesce = %q, want b", got)
	}

	if got := Coalesce("", ""); got != "" {
		t.Errorf("Coalesce of empties = %q, want empty", got)
	}
}
