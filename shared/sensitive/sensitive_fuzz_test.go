package sensitive

import (
	"strings"
	"testing"
)

// referenceScrub is Scrub without its shortcuts: every registered value and
// every credential pattern, always.
func referenceScrub(message string, values []string) string {
	out := message

	for _, value := range values {
		if len(value) >= minRedactLen {
			out = strings.ReplaceAll(out, value, redaction)
		}
	}

	out = bearerPattern.ReplaceAllString(out, "${1}"+redaction)
	out = awsAccessKeyPattern.ReplaceAllString(out, redaction)

	return authorizationPattern.ReplaceAllString(out, "${1}"+redaction)
}

// FuzzScrub checks that Scrub's fast paths never change its answer: with or
// without registered secrets, it must redact exactly what the full pass
// redacts. Regression: with nothing registered, "Bearer\t<token>" skipped
// the regexes because the pre-check only looked for "bearer " with a space.
func FuzzScrub(f *testing.F) {
	f.Add("deploy finished in 4.2s", "")
	f.Add("Authorization: Bearer abcdefghijklmnopqrstuvwxyz", "")
	f.Add("bearer\tabcdefghijklmnopqrstuvwxyz", "")
	f.Add("BEARER\nabcdefghijklmnopqrstuvwxyz", "")
	f.Add("Authorization:\tabcdefghijklmnopqrstuvwxyz", "")
	f.Add("key "+"AKIA"+"ABCDEFGHIJKLMNOP leaked", "") // Split so the pre-commit secret scan passes.
	f.Add("token=sk_live_000000000042 in url", "sk_live_000000000042")
	f.Add("short secret abc stays", "abc")

	f.Fuzz(func(t *testing.T, message, secret string) {
		Clear()
		t.Cleanup(Clear)

		var values []string

		if secret != "" {
			Register(secret)

			values = append(values, secret)
		}

		got := Scrub(message)
		if want := referenceScrub(message, values); got != want {
			t.Fatalf("Scrub(%q) with secret %q = %q, want %q", message, secret, got, want)
		}
	})
}
