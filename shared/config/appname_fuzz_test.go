package config

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

// FuzzValidateAppName checks the app-name rule from both sides. An accepted
// name becomes a DNS label, a systemd unit and a directory, so it must be
// 3–63 bytes of [a-z0-9-] and stay a single path element. And the name
// SlugifyAppName suggests in the error must itself be accepted, or the fix
// the message gives would fail too.
func FuzzValidateAppName(f *testing.F) {
	for _, seed := range []string{
		"", "a", "ab", "abc", "my-app", "shop-web", "My App", "my_app", "example.com",
		"../etc", "a/b", "-ab", "ab-", "---", "ünïcode", "app\x00name", "ＡＢＣ",
		strings.Repeat("a", AppNameMaxLen), strings.Repeat("a", AppNameMaxLen+1),
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, name string) {
		err := ValidateAppName(name)
		if err != nil && !errors.Is(err, ErrInvalidAppName) {
			t.Fatalf("ValidateAppName(%q) error %v is not ErrInvalidAppName", name, err)
		}

		if err == nil {
			if problem := acceptedAppNameProblem(name); problem != "" {
				t.Fatalf("accepted %q, %s", name, problem)
			}
		}

		slug := SlugifyAppName(name)

		slugErr := ValidateAppName(slug)
		if slugErr != nil {
			t.Fatalf("SlugifyAppName(%q) = %q, which is rejected: %v", name, slug, slugErr)
		}
	})
}

// acceptedAppNameProblem says why an accepted name breaks the rule, or "".
func acceptedAppNameProblem(name string) string {
	switch {
	case len(name) < AppNameMinLen || len(name) > AppNameMaxLen:
		return "whose length is out of range"
	case strings.Trim(name, "abcdefghijklmnopqrstuvwxyz0123456789-") != "":
		return "which has characters outside [a-z0-9-]"
	case !filepath.IsLocal(name) || filepath.Base(name) != name:
		return "which is not a single path element"
	default:
		return ""
	}
}
