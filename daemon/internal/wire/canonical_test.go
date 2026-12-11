package wire_test

import (
	"bytes"
	"encoding/json"
	"math"
	"testing"

	"github.com/aynaash/nextdeploy/v2/daemon/internal/wire"
)

// TestCanonicalIsWhatTheDaemonDecodes checks that the canonical form encodes
// to the same bytes after a second round trip, the property signing relies
// on. Invalid UTF-8 is the case that broke it on Go 1.26: the first encode
// writes "�", the re-encode of the decoded string writes the raw rune.
func TestCanonicalIsWhatTheDaemonDecodes(t *testing.T) {
	t.Parallel()

	cmd := wire.Command{
		Type:      "status",
		Args:      map[string]any{"appName": "\xff\xfe bad utf8", "steps": 2},
		Signature: "",
		Timestamp: 1765000000,
		Nonce:     "n",
	}

	first, err := wire.Canonical(cmd)
	if err != nil {
		t.Fatal(err)
	}

	second, err := wire.Canonical(first)
	if err != nil {
		t.Fatal(err)
	}

	firstJSON, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}

	secondJSON, err := json.Marshal(second)
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(firstJSON, secondJSON) {
		t.Fatalf("canonical form changed in a second round trip:\n%s\n%s", firstJSON, secondJSON)
	}

	if got := first.Args["appName"]; got != "�� bad utf8" {
		t.Errorf("appName = %q, want invalid bytes replaced by U+FFFD", got)
	}

	if got, ok := first.Args["steps"].(float64); !ok || got != 2 {
		t.Errorf("steps = %#v, want float64(2) as the daemon decodes it", first.Args["steps"])
	}
}

// TestCanonicalRejectsWhatJSONCannotCarry checks a value JSON cannot encode
// is an error, not a silently different command.
func TestCanonicalRejectsWhatJSONCannotCarry(t *testing.T) {
	t.Parallel()

	_, err := wire.Canonical(wire.Command{
		Type:      "status",
		Args:      map[string]any{"steps": math.NaN()},
		Signature: "",
		Timestamp: 0,
		Nonce:     "",
	})
	if err == nil {
		t.Fatal("Canonical accepted NaN, which JSON cannot carry")
	}
}
