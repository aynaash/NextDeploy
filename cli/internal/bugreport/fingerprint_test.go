package bugreport

import (
	"strings"
	"testing"
)

func TestFingerprintIgnoresRunSpecificDetails(t *testing.T) {
	first := Fingerprint("ship/deploy",
		"2026-12-01T10:00:00Z building\npanic: nil map in /home/a/app/x.go:12 release 1765000000-abc1234 0xdeadbeef",
		"v3.4.1")
	second := Fingerprint("Ship/Deploy ",
		"2026-12-14 09:30:12.5+01:00 building\npanic: nil map in /Users/b/site/x.go:99 release 1765999999-fed9876 0xc0ffee12",
		"3.4.9")

	if first != second {
		t.Fatalf("fingerprints differ for the same bug: %s vs %s", first, second)
	}

	if !strings.HasPrefix(first, FingerprintPrefix) || len(first) != len(FingerprintPrefix)+fingerprintHexLen {
		t.Fatalf("fingerprint %q has the wrong shape", first)
	}

	for name, other := range map[string]string{
		"step":    Fingerprint("ship/build", "panic: nil map", "v3.4.1"),
		"version": Fingerprint("ship/deploy", "panic: nil map", "v3.5.0"),
		"error":   Fingerprint("ship/deploy", "panic: index out of range", "v3.4.1"),
	} {
		if other == first {
			t.Errorf("a different %s gave the same fingerprint", name)
		}
	}
}

func TestErrorLineFallsBackToFirstLine(t *testing.T) {
	if got := errorLine("\n  first line\nsecond line\n"); got != "first line" {
		t.Errorf("errorLine = %q, want the first non-blank line", got)
	}

	if got := errorLine(""); got != "" {
		t.Errorf("errorLine(empty) = %q", got)
	}
}

func TestMajorMinor(t *testing.T) {
	for in, want := range map[string]string{"v3.4.1": "3.4", "3.4": "3.4", "dev": "dev", "v10.2.0-rc1\n": "10.2"} {
		if got := majorMinor(in); got != want {
			t.Errorf("majorMinor(%q) = %q, want %q", in, got, want)
		}
	}
}
