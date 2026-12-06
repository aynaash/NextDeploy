package config_test

import (
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

func TestLambdaRuntimeAdvice(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		runtime string
		want    []string // Substrings; nil means no advice.
	}{
		{name: "default", runtime: "", want: nil},
		{name: "latest", runtime: config.LatestLambdaNodeRuntime, want: nil},
		{name: "newer than latest", runtime: "nodejs28.x", want: nil},
		{name: "not node", runtime: "provided.al2023", want: nil},
		{name: "malformed", runtime: "nodejsXX.x", want: nil},
		{name: "no suffix", runtime: "nodejs24", want: nil},
		{name: "zero", runtime: "nodejs0.x", want: nil},
		{name: "supported but old", runtime: "nodejs24.x", want: []string{"OUTDATED", `"nodejs24.x"`, `"nodejs26.x"`, "tested"}},
		{name: "oldest supported", runtime: "nodejs22.x", want: []string{"OUTDATED", "tested"}},
		{name: "deprecated", runtime: "nodejs20.x", want: []string{"OUTDATED", "DEPRECATED", `"nodejs26.x"`}},
		{name: "ancient", runtime: "nodejs8.x", want: []string{"DEPRECATED"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := config.LambdaRuntimeAdvice(tc.runtime)
			assertAdvice(t, got, tc.want)
		})
	}
}

func TestCFCompatDateAdvice(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		date string
		want []string
	}{
		{name: "default", date: "", want: nil},
		{name: "latest", date: config.LatestCFCompatDate, want: nil},
		{name: "newer", date: "2027-01-01", want: nil},
		{name: "malformed is validation's job", date: "2025/01/01", want: nil},
		{name: "old template date", date: "2025-04-01", want: []string{"OUTDATED", `"2025-04-01"`, config.LatestCFCompatDate, "node:fs"}},
		{name: "padded", date: " 2026-05-01 ", want: []string{"OUTDATED", `"2026-05-01"`}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			assertAdvice(t, config.CFCompatDateAdvice(tc.date), tc.want)
		})
	}
}

func TestCFNodeCompatIsDefault(t *testing.T) {
	t.Parallel()

	cases := map[string]bool{
		"":                             false,
		"bad":                          false,
		"2026-08-03":                   false,
		config.CFNodeCompatDefaultDate: true,
		config.LatestCFCompatDate:      true,
		"2026-09-01":                   true,
	}

	if !config.CFNodeCompatIsDefault(" 2026-09-01 ") {
		t.Error("surrounding whitespace must be trimmed")
	}

	for date, want := range cases {
		if got := config.CFNodeCompatIsDefault(date); got != want {
			t.Errorf("CFNodeCompatIsDefault(%q) = %v, want %v", date, got, want)
		}
	}
}

func TestLatestCompatDateIsAtLeastNodeCompatDefault(t *testing.T) {
	t.Parallel()

	if !config.CFNodeCompatIsDefault(config.LatestCFCompatDate) {
		t.Fatalf("LatestCFCompatDate %q predates CFNodeCompatDefaultDate %q", config.LatestCFCompatDate, config.CFNodeCompatDefaultDate)
	}
}

func assertAdvice(t *testing.T, got string, want []string) {
	t.Helper()

	if want == nil {
		if got != "" {
			t.Fatalf("unexpected advice: %q", got)
		}

		return
	}

	for _, sub := range want {
		if !strings.Contains(got, sub) {
			t.Errorf("advice %q missing %q", got, sub)
		}
	}
}
