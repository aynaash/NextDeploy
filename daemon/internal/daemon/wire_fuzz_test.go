package daemon

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/daemon/internal/wire"
)

// fuzzSecret signs the commands the wire fuzzers build.
const fuzzSecret = "fuzz-secret-0123456789abcdef"

// signLikeClient signs cmd as daemon/internal/client does: over its
// canonical (JSON round-tripped) form, which it then sends.
func signLikeClient(tb testing.TB, cmd *wire.Command) {
	tb.Helper()

	canonical, err := wire.Canonical(*cmd)
	if err != nil {
		tb.Fatal(err)
	}

	*cmd = canonical

	payload, err := json.Marshal(map[string]any{
		"type":      cmd.Type,
		"args":      cmd.Args,
		"timestamp": cmd.Timestamp,
		"nonce":     cmd.Nonce,
	})
	if err != nil {
		tb.Fatal(err)
	}

	mac := hmac.New(sha256.New, []byte(fuzzSecret))
	mac.Write(payload)
	cmd.Signature = hex.EncodeToString(mac.Sum(nil))
}

// decodeLikeSocket decodes one command the way handleConnection does.
func decodeLikeSocket(raw []byte) (wire.Command, error) {
	var cmd wire.Command

	err := json.NewDecoder(bytes.NewReader(raw)).Decode(&cmd)
	if err != nil {
		return cmd, fmt.Errorf("decode command: %w", err)
	}

	return cmd, nil
}

// FuzzSignedCommandRoundTrip checks that a command the client signs still
// verifies after the wire: the daemon rebuilds the signed payload from the
// decoded JSON (numbers become float64, strings are re-escaped), so any
// value whose re-encoding differs would make a legitimate command fail auth.
func FuzzSignedCommandRoundTrip(f *testing.F) {
	f.Add("rollback", "shop-web", "1765000000-abc1234", "6f1c0f6e2b8a4d2e", int64(1765000000), 2.0)
	f.Add("stage", "<app>&\"quotes\"", "  ", "", int64(0), 0.0)
	f.Add("status", "\xff\xfe invalid utf8", "tab\there", "nonce", int64(-1), 1e21)
	f.Add("logs", "", "", "", int64(math.MaxInt64), math.MaxFloat64)

	f.Fuzz(func(t *testing.T, cmdType, appName, releaseID, nonce string, timestamp int64, steps float64) {
		if math.IsNaN(steps) || math.IsInf(steps, 0) {
			t.Skip("JSON has no NaN or Inf; the client cannot send them")
		}

		cmd := wire.Command{
			Type:      cmdType,
			Args:      map[string]any{"appName": appName, "toRelease": releaseID, "steps": steps},
			Signature: "",
			Timestamp: timestamp,
			Nonce:     nonce,
		}
		signLikeClient(t, &cmd)

		raw, err := json.Marshal(cmd)
		if err != nil {
			t.Fatal(err)
		}

		decoded, err := decodeLikeSocket(raw)
		if err != nil {
			t.Fatalf("decode %s: %v", raw, err)
		}

		payload, err := commandSignaturePayload(decoded)
		if err != nil {
			t.Fatal(err)
		}

		if !VerifySignature(payload, decoded.Signature, fuzzSecret) {
			t.Fatalf("a correctly signed command failed verification after the wire:\nsent %s\nrebuilt payload %s", raw, payload)
		}

		if VerifySignature(payload, decoded.Signature, fuzzSecret+"x") {
			t.Fatal("the signature verified under a different secret")
		}
	})
}

// FuzzDecodeCommand feeds arbitrary bytes to the socket decoder. Whatever
// decodes must rebuild a signed payload without error, never verify without
// the secret, and keep the same payload through a second encode/decode, so
// signing is stable however the JSON was spelled.
func FuzzDecodeCommand(f *testing.F) {
	f.Add([]byte(`{"type":"status","args":{"appName":"shop-web"},"timestamp":1765000000,"nonce":"abc"}`))
	f.Add([]byte(`{"type":"rollback","args":{"appName":"a","steps":1e0},"signature":"00","timestamp":1,"nonce":"n"}`))
	f.Add([]byte(`{"type":"ship","args":null}`))
	f.Add([]byte(`{"type":"x","args":{"nested":{"a":[1,2,{"b":null}]}},"timestamp":-5}`))
	f.Add([]byte(`{"type":"status","args":{"k":"\ud800"}}`))
	f.Add([]byte(`{"args":{"n":12345678901234567890}}`))
	f.Add([]byte(`[]`))
	f.Add([]byte(`{"type":1}`))

	f.Fuzz(func(t *testing.T, raw []byte) {
		cmd, err := decodeLikeSocket(raw)
		if err != nil {
			return
		}

		payload, err := commandSignaturePayload(cmd)
		if err != nil {
			t.Fatalf("decoded command %q has no signed payload: %v", raw, err)
		}

		if VerifySignature(payload, cmd.Signature, fuzzSecret) {
			t.Fatalf("unsigned input %q verified", raw)
		}

		again, err := json.Marshal(cmd)
		if err != nil {
			t.Fatal(err)
		}

		redecoded, err := decodeLikeSocket(again)
		if err != nil {
			t.Fatalf("re-decode %s: %v", again, err)
		}

		payloadAgain, err := commandSignaturePayload(redecoded)
		if err != nil || !bytes.Equal(payload, payloadAgain) {
			t.Fatalf("signed payload changed through a round trip (%v):\n%s\n%s", err, payload, payloadAgain)
		}
	})
}

// FuzzValidateReleaseID checks that every release id the daemon accepts is
// one plain directory name under releases/: it is joined onto the releases
// directory to stage, activate and roll back.
func FuzzValidateReleaseID(f *testing.F) {
	for _, seed := range []string{
		"1765000000-abc1234", "1765000000-nogit", "../../etc/passwd", "1765000000-abc1234/..",
		"1765000000-ABC1234", "1765000000-abc1234\n", "12345678-abc", "1234567890123-abc",
		"1765000000-" + strings.Repeat("a", 41), "١٧٦٥٠٠٠٠٠٠-abc",
	} {
		f.Add(seed)
	}

	releases := filepath.Join(string(filepath.Separator), "opt", "nextdeploy", "apps", "demo", "releases")

	f.Fuzz(func(t *testing.T, releaseID string) {
		err := validateReleaseID(releaseID)
		if err != nil {
			if !errors.Is(err, errInvalidReleaseID) {
				t.Fatalf("validateReleaseID(%q) error %v is not errInvalidReleaseID", releaseID, err)
			}

			return
		}

		joined := filepath.Join(releases, releaseID)
		if filepath.Dir(joined) != releases || filepath.Base(joined) != releaseID {
			t.Fatalf("accepted %q leaves the releases directory: %s", releaseID, joined)
		}
	})
}
