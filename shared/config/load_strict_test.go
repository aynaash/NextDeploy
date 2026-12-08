package config

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// Regression: KnownFields(true) does not reach inside DomainConfig's custom
// UnmarshalYAML (yaml.v3 decodes the node with a fresh, lenient decoder), so a
// typo like `dsn: auto` in a block-form app.domain used to load silently and
// leave DNS at its default.
func TestLoadFromPath_RejectsUnknownDomainKey(t *testing.T) {
	dir := t.TempDir()
	writeConfigFile(t, dir, "app:\n  name: demo-app\n  domain:\n    name: example.com\n    dsn: auto\n")

	_, err := LoadFromPath(filepath.Join(dir, ConfigFile))
	if err == nil {
		t.Fatal("want error for unknown app.domain key")
	}

	if !errors.Is(err, ErrUnknownField) {
		t.Fatalf("error %v does not wrap ErrUnknownField", err)
	}

	for _, want := range []string{"line 5", "dsn", "app.domain", "Invalid config format"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q missing %q", err.Error(), want)
		}
	}
}

func TestCheckDomainKeys(t *testing.T) {
	tests := []struct {
		name    string
		doc     string
		wantErr bool
	}{
		{name: "empty document", doc: "", wantErr: false},
		{name: "no app", doc: "version: 1\n", wantErr: false},
		{name: "app not a mapping", doc: "app: [1]\n", wantErr: false},
		{name: "scalar domain", doc: "app:\n  domain: example.com\n", wantErr: false},
		{name: "all known keys", doc: "app:\n  domain: {name: a, provider: b, dns: c, zone: d}\n", wantErr: false},
		{name: "merge key allowed", doc: "x: &d {name: a}\napp:\n  domain:\n    <<: *d\n    zone: z\n", wantErr: false},
		{name: "unknown key", doc: "app:\n  domain: {name: a, registrar: b}\n", wantErr: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var root yaml.Node

			err := yaml.Unmarshal([]byte(test.doc), &root)
			if err != nil {
				t.Fatal(err)
			}

			err = checkDomainKeys(&root)
			if (err != nil) != test.wantErr {
				t.Fatalf("checkDomainKeys = %v, wantErr %v", err, test.wantErr)
			}
		})
	}
}

// yaml.v3 still collects a type error inside the domain block together with
// the rest of the document instead of aborting at the first one.
func TestDomainTypeErrorIsCollected(t *testing.T) {
	var cfg NextDeployConfig

	err := yaml.Unmarshal([]byte("app:\n  domain:\n    name: [1]\n  port: nope\n"), &cfg)

	var typeErr *yaml.TypeError
	if !errors.As(err, &typeErr) || len(typeErr.Errors) != 2 {
		t.Fatalf("want one *yaml.TypeError with 2 entries, got %v", err)
	}
}

func TestValidateAppNameErrors(t *testing.T) {
	err := ValidateAppName("ab")
	if !errors.Is(err, ErrInvalidAppName) {
		t.Fatalf("ValidateAppName(ab) = %v, want ErrInvalidAppName", err)
	}

	if !strings.Contains(err.Error(), "problem: must be 3–63 characters (got 2)") {
		t.Fatalf("length error text changed: %s", err)
	}
}

func TestSlugifyAppNameTruncates(t *testing.T) {
	// 62 letters, then a separator that lands on the cut: the trailing hyphen
	// must be trimmed after truncation.
	input := strings.Repeat("a", AppNameMaxLen-1) + ".bbbb"

	got := SlugifyAppName(input)
	if got != strings.Repeat("a", AppNameMaxLen-1) {
		t.Fatalf("SlugifyAppName = %q (len %d)", got, len(got))
	}
}

// secrets.doppler.include/exclude are real fields: strict loading accepts
// them, and a misspelling is still rejected.
func TestLoadFromPath_DopplerIncludeExclude(t *testing.T) {
	dir := t.TempDir()
	writeConfigFile(t, dir, "app:\n  name: demo-app\nsecrets:\n  doppler:\n"+
		"    include: [\"STRIPE_*\", GITHUB_TOKEN]\n    exclude: [\"DEBUG_*\"]\n")

	cfg, err := LoadFromPath(filepath.Join(dir, ConfigFile))
	if err != nil {
		t.Fatalf("LoadFromPath: %v", err)
	}

	doppler := cfg.Secrets.Doppler
	if doppler == nil || strings.Join(doppler.Include, ",") != "STRIPE_*,GITHUB_TOKEN" ||
		strings.Join(doppler.Exclude, ",") != "DEBUG_*" {
		t.Fatalf("secrets.doppler = %+v", doppler)
	}

	writeConfigFile(t, dir, "app:\n  name: demo-app\nsecrets:\n  doppler:\n    includes: [X]\n")

	_, err = LoadFromPath(filepath.Join(dir, ConfigFile))
	if err == nil || !strings.Contains(err.Error(), "field includes not found") {
		t.Fatalf("misspelled secrets.doppler.includes: err = %v, want a strict unknown-field error", err)
	}
}
