package config

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestWAFResolvedModeDefaultsToDetect(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		waf  *WAFConfig
		want string
	}{
		{name: "unset", waf: nil, want: WAFModeDetect},
		{name: "empty mode", waf: &WAFConfig{Mode: ""}, want: WAFModeDetect},
		{name: "detect", waf: &WAFConfig{Mode: WAFModeDetect}, want: WAFModeDetect},
		{name: "block", waf: &WAFConfig{Mode: WAFModeBlock}, want: WAFModeBlock},
		{name: "off", waf: &WAFConfig{Mode: WAFModeOff}, want: WAFModeOff},
		// Hand-edited metadata never turns the WAF off by accident.
		{name: "unknown", waf: &WAFConfig{Mode: "Off"}, want: WAFModeDetect},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := tt.waf.ResolvedMode(); got != tt.want {
				t.Errorf("ResolvedMode() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestValidateWAFConfig(t *testing.T) {
	t.Parallel()

	for _, ok := range []*WAFConfig{nil, {Mode: ""}, {Mode: "detect"}, {Mode: "block"}, {Mode: "off"}} {
		err := ValidateWAFConfig(ok)
		if err != nil {
			t.Errorf("ValidateWAFConfig(%+v) = %v, want nil", ok, err)
		}
	}

	for _, bad := range []string{"Block", "enforce", "on", "detection"} {
		err := ValidateWAFConfig(&WAFConfig{Mode: bad})
		if !errors.Is(err, ErrInvalidWAFMode) {
			t.Fatalf("ValidateWAFConfig(%q) = %v, want ErrInvalidWAFMode", bad, err)
		}

		msg := err.Error()
		for _, want := range []string{`"` + bad + `"`, "detect", "block", "off", "audit.log"} {
			if !strings.Contains(msg, want) {
				t.Errorf("error %q does not mention %q", msg, want)
			}
		}
	}
}

func TestLoadReadsWAFMode(t *testing.T) {
	t.Parallel()

	for _, mode := range []string{WAFModeDetect, WAFModeBlock, WAFModeOff} {
		dir := t.TempDir()
		writeConfigFile(t, dir, "app:\n  name: demo-app\n  waf:\n    mode: "+mode+"\n")

		cfg, err := LoadFromPath(filepath.Join(dir, ConfigFile))
		if err != nil {
			t.Fatal(err)
		}

		if cfg.App.WAF == nil || cfg.App.WAF.Mode != mode || cfg.App.WAF.ResolvedMode() != mode {
			t.Errorf("mode %s: app.waf = %+v", mode, cfg.App.WAF)
		}
	}

	dir := t.TempDir()
	writeConfigFile(t, dir, "app:\n  name: demo-app\n")

	cfg, err := LoadFromPath(filepath.Join(dir, ConfigFile))
	if err != nil {
		t.Fatal(err)
	}

	if cfg.App.WAF != nil || cfg.App.WAF.ResolvedMode() != WAFModeDetect {
		t.Errorf("no app.waf: got %+v, want nil resolving to detect", cfg.App.WAF)
	}
}

func TestLoadRejectsBadWAFConfig(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeConfigFile(t, dir, "app:\n  name: demo-app\n  waf:\n    mode: enforce\n")

	_, err := LoadFromPath(filepath.Join(dir, ConfigFile))
	if !errors.Is(err, ErrInvalidWAFMode) {
		t.Fatalf("err = %v, want ErrInvalidWAFMode", err)
	}

	writeConfigFile(t, dir, "app:\n  name: demo-app\n  waf:\n    engine: block\n")

	_, err = LoadFromPath(filepath.Join(dir, ConfigFile))
	if err == nil {
		t.Fatal("a typo in app.waf must not load silently")
	}
}
