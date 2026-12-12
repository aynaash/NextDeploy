package sensitive

import (
	"fmt"
	"strings"
	"testing"
)

// benchLogLine is a typical deploy log line: no secret, but long enough
// that every registered value is searched for across it.
const benchLogLine = "[deploy] uploaded release 1765000000-abc1234 to web-1 (203.0.113.10) " +
	"in 4.2s; health check GET /api/health -> 200 after 3 attempts; caddy reloaded"

// BenchmarkScrub measures the redaction every logger line passes through,
// with an empty registry (the fast path), with as many registered secrets as
// a Doppler-backed app has env vars, and on a line that holds a bearer token.
func BenchmarkScrub(b *testing.B) {
	cases := []struct {
		name    string
		line    string
		secrets int
	}{
		{name: "secrets=0", line: benchLogLine, secrets: 0},
		{name: "secrets=10", line: benchLogLine, secrets: 10},
		{name: "secrets=100", line: benchLogLine, secrets: 100},
		{name: "secrets=100/with-match", line: benchLogLine + " token=" + benchSecret(42), secrets: 100},
		{name: "secrets=100/bearer", line: benchLogLine + " Authorization: Bearer abcdefghijklmnopqrstuvwxyz012345", secrets: 100},
	}

	for _, testCase := range cases {
		b.Run(testCase.name, func(b *testing.B) {
			Clear()
			b.Cleanup(Clear)

			for i := range testCase.secrets {
				Register(benchSecret(i))
			}

			b.SetBytes(int64(len(testCase.line)))
			b.ReportAllocs()

			for b.Loop() {
				out := Scrub(testCase.line)
				if testCase.name != "secrets=0" && testCase.name != "secrets=10" &&
					testCase.name != "secrets=100" && !strings.Contains(out, redaction) {
					b.Fatalf("nothing redacted in %q", out)
				}
			}
		})
	}
}

// benchSecret is a distinct secret-shaped value.
func benchSecret(i int) string {
	return fmt.Sprintf("sk_live_%024d", i)
}
