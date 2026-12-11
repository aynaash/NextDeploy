package wire_test

import (
	"bytes"
	"encoding/json"
	"math"
	"testing"

	"github.com/aynaash/nextdeploy/v2/daemon/internal/wire"
)

// TestSignIsStableThroughTheWire checks that a signed command encodes to
// the same bytes after a second round trip, so it signs the same, the
// property the daemon's verification relies on. Invalid UTF-8 is the case that broke it on Go 1.26: the first encode
// writes "�", the re-encode of the decoded string writes the raw rune.
func TestSignIsStableThroughTheWire(t *testing.T) {
	t.Parallel()

	cmd := wire.Command{
		Type:      "status",
		Args:      map[string]any{"appName": "\xff\xfe bad utf8", "steps": 2},
		Signature: "",
		Timestamp: 1765000000,
		Nonce:     "n",
	}

	first, err := wire.Sign(cmd, "k")
	if err != nil {
		t.Fatal(err)
	}

	second, err := wire.Sign(first, "k")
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
		t.Fatalf("signed command changed in a second round trip:\n%s\n%s", firstJSON, secondJSON)
	}

	if got := first.Args["appName"]; got != "�� bad utf8" {
		t.Errorf("appName = %q, want invalid bytes replaced by U+FFFD", got)
	}

	if got, ok := first.Args["steps"].(float64); !ok || got != 2 {
		t.Errorf("steps = %#v, want float64(2) as the daemon decodes it", first.Args["steps"])
	}
}

// TestSignRejectsWhatJSONCannotCarry checks a value JSON cannot encode
// is an error, not a silently different command.
func TestSignRejectsWhatJSONCannotCarry(t *testing.T) {
	t.Parallel()

	_, err := wire.Sign(wire.Command{
		Type:      "status",
		Args:      map[string]any{"steps": math.NaN()},
		Signature: "",
		Timestamp: 0,
		Nonce:     "",
	}, "k")
	if err == nil {
		t.Fatal("Sign accepted NaN, which JSON cannot carry")
	}
}
