package fleet

import (
	"errors"
	"testing"
	"time"
)

func TestNewReleaseID(t *testing.T) {
	t.Parallel()

	now := time.Unix(1765000000, 0)

	for commit, want := range map[string]string{
		"ABC1234DEF5678": "1765000000-abc1234",
		"abc12":          "1765000000-abc12",
		"":               "1765000000-nogit",
		"not a sha!":     "1765000000-nogit",
	} {
		got := NewReleaseID(now, commit)
		if got != want {
			t.Errorf("NewReleaseID(%q) = %q, want %q", commit, got, want)
		}

		err := ValidateReleaseID(got)
		if err != nil {
			t.Errorf("the daemon would reject %q: %v", got, err)
		}
	}
}

func TestValidateReleaseID(t *testing.T) {
	t.Parallel()

	for _, bad := range []string{"", "latest", "1765000000", "1765000000-ABC", "1765000000-abc;rm", "../x"} {
		err := ValidateReleaseID(bad)
		if !errors.Is(err, ErrInvalidReleaseID) {
			t.Errorf("ValidateReleaseID(%q) = %v", bad, err)
		}
	}
}
