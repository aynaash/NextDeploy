package sensitive

import (
	"strings"
	"testing"
)

// TestScrubOverlappingSecretsLeaveNoTail registers a secret that is a prefix
// of another. Replacing the short one first would leave the long one's tail
// in the output; map iteration order is random, so scrub many times.
func TestScrubOverlappingSecretsLeaveNoTail(t *testing.T) {
	Clear()
	t.Cleanup(Clear)

	short := "abcdefghijkl"
	long := short + "TAILSECRET99"
	inner := "xx" + long + "yy"

	Register(short, inner, long)

	for range 200 {
		got := Scrub("token=" + long + " other=" + short + " wrapped=" + inner)
		if strings.Contains(got, "TAILSECRET") || strings.Contains(got, "xx") {
			t.Fatalf("Scrub leaked part of a longer secret: %q", got)
		}

		if got != "token=*** other=*** wrapped=***" {
			t.Fatalf("Scrub = %q, want every secret fully redacted", got)
		}
	}
}

// TestRegisterKeepsOrderedUniqueLongestFirst checks the scrub order: no
// duplicates, longest first, equal lengths sorted.
func TestRegisterKeepsOrderedUniqueLongestFirst(t *testing.T) {
	Clear()
	t.Cleanup(Clear)

	Register("bbbbbbbbbbbb", "aaaaaaaaaaaaaaa", "aaaaaaaaaaaa", "bbbbbbbbbbbb", "short")

	want := []string{"aaaaaaaaaaaaaaa", "aaaaaaaaaaaa", "bbbbbbbbbbbb"}
	if strings.Join(secrets.ordered, ",") != strings.Join(want, ",") {
		t.Fatalf("ordered = %v, want %v", secrets.ordered, want)
	}
}
