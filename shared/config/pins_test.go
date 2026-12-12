package config

import (
	"strings"
	"testing"
)

const pinsTestYAML = `app:
  name: demo # keep this comment
serverless:
  provider: cloudflare
  runtime: nodejs22.x
  cloudflare:
    compatibility_date: "2025-04-01"   # old
`

func TestFindOutdatedPins(t *testing.T) {
	pins, err := FindOutdatedPins([]byte(pinsTestYAML))
	if err != nil {
		t.Fatal(err)
	}

	if len(pins) != 2 {
		t.Fatalf("pins = %+v, want 2", pins)
	}

	if pins[0].Key != "serverless.runtime" || pins[0].Current != "nodejs22.x" ||
		pins[0].Latest != LatestLambdaNodeRuntime || pins[0].Line != 5 {
		t.Errorf("runtime pin = %+v", pins[0])
	}

	if pins[1].Key != "serverless.cloudflare.compatibility_date" || pins[1].Current != "2025-04-01" ||
		pins[1].Line != 7 || !strings.Contains(pins[1].Advice, "doctor --fix") {
		t.Errorf("date pin = %+v", pins[1])
	}
}

func TestFindOutdatedPins_Skips(t *testing.T) {
	tests := map[string]string{
		"latest":      "serverless:\n  runtime: " + LatestLambdaNodeRuntime + "\n  cloudflare:\n    compatibility_date: " + LatestCFCompatDate + "\n",
		"placeholder": "serverless:\n  cloudflare:\n    compatibility_date: ${CF_DATE}\n",
		"unset":       "app:\n  name: demo\n",
		"other key":   "app:\n  runtime: nodejs18.x\n",
		"not nodejs":  "serverless:\n  runtime: python3.13\n",
		"empty":       "",
		"sequence":    "serverless:\n  - runtime: nodejs18.x\n",
	}

	for name, raw := range tests {
		pins, err := FindOutdatedPins([]byte(raw))
		if err != nil || len(pins) != 0 {
			t.Errorf("%s: pins = %+v, err = %v", name, pins, err)
		}
	}
}

func TestFindOutdatedPins_BadYAML(t *testing.T) {
	_, err := FindOutdatedPins([]byte("serverless: [unclosed"))
	if err == nil {
		t.Fatal("want a parse error")
	}
}

func TestFixOutdatedPins_KeepsLayout(t *testing.T) {
	raw := []byte(pinsTestYAML)

	pins, err := FindOutdatedPins(raw)
	if err != nil {
		t.Fatal(err)
	}

	got := string(FixOutdatedPins(raw, pins))
	want := strings.NewReplacer(
		"nodejs22.x", LatestLambdaNodeRuntime,
		`"2025-04-01"`, `"`+LatestCFCompatDate+`"`,
	).Replace(pinsTestYAML)

	if got != want {
		t.Errorf("fixed =\n%s\nwant\n%s", got, want)
	}

	again, err := FindOutdatedPins([]byte(got))
	if err != nil || len(again) != 0 {
		t.Errorf("still outdated after fix: %+v", again)
	}
}

func TestFixOutdatedPins_SingleQuotesAndNoTrailingNewline(t *testing.T) {
	raw := []byte("serverless:\n  cloudflare:\n    compatibility_date: '2025-04-01'")

	pins, err := FindOutdatedPins(raw)
	if err != nil {
		t.Fatal(err)
	}

	got := string(FixOutdatedPins(raw, pins))
	if got != "serverless:\n  cloudflare:\n    compatibility_date: '"+LatestCFCompatDate+"'" {
		t.Errorf("fixed = %q", got)
	}
}

// A pin whose line no longer holds its value is left alone, never mangled.
func TestFixOutdatedPins_StalePin(t *testing.T) {
	raw := []byte("a: b\n")
	stale := []OutdatedPin{
		{Key: "x", Current: "2025-04-01", Latest: LatestCFCompatDate, Advice: "", Line: 1, column: 4, style: 0},
		{Key: "y", Current: "z", Latest: "w", Advice: "", Line: 9, column: 1, style: 0},
	}

	if got := string(FixOutdatedPins(raw, stale)); got != "a: b\n" {
		t.Errorf("stale pin changed the file: %q", got)
	}
}
