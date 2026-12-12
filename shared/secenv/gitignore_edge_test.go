package secenv

import "testing"

// TestGitignoreCoveredEdgeCases checks only patterns that really match the
// root .env count, and that the last matching line wins.
func TestGitignoreCoveredEdgeCases(t *testing.T) {
	for _, tcase := range []struct {
		name, gitignore string
		want            bool
	}{
		{name: "only .env.local", gitignore: "node_modules\n.env.local\n", want: false},
		{name: "only .env.*", gitignore: ".env.*\n", want: false},
		{name: "env directory only", gitignore: ".env/\n", want: false},
		{name: "nested path", gitignore: "config/.env\n", want: false},
		{name: "commented out", gitignore: "# .env\n", want: false},
		{name: "negated after", gitignore: ".env*\n!.env\n", want: false},
		{name: "escaped hash literal", gitignore: "\\#.env\n", want: false},
		{name: "plain", gitignore: ".env\n", want: true},
		{name: "anchored", gitignore: "/.env\n", want: true},
		{name: "any depth", gitignore: "**/.env\n", want: true},
		{name: "wildcard suffix", gitignore: ".env*\n", want: true},
		{name: "wildcard prefix", gitignore: "*.env\n", want: true},
		{name: "everything", gitignore: "*\n", want: true},
		{name: "crlf and trailing space", gitignore: "node_modules\r\n.env  \r\n", want: true},
		{name: "re-ignored after negation", gitignore: "!.env\n.env\n", want: true},
		{name: "negation of other file", gitignore: ".env*\n!.env.example\n", want: true},
	} {
		t.Run(tcase.name, func(t *testing.T) {
			if got := GitignoreCovered(tcase.gitignore); got != tcase.want {
				t.Errorf("GitignoreCovered(%q) = %v, want %v", tcase.gitignore, got, tcase.want)
			}
		})
	}
}
