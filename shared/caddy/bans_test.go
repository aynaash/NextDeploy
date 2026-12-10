package caddy

import (
	"net/netip"
	"strings"
	"testing"
)

func TestBanSnippetSortsAndDeduplicates(t *testing.T) {
	t.Parallel()

	got := BanSnippet([]netip.Addr{
		netip.MustParseAddr("203.0.113.9"),
		netip.MustParseAddr("::ffff:198.51.100.1"),
		netip.MustParseAddr("203.0.113.9"),
		{},
	})

	want := "\t@nextdeploy_banned client_ip 198.51.100.1 203.0.113.9\n"
	if !strings.Contains(got, want) {
		t.Fatalf("BanSnippet = %q, want the line %q", got, want)
	}
}

func TestBanSnippetWithNoAddressesDefinesAnEmptySnippet(t *testing.T) {
	t.Parallel()

	got := BanSnippet([]netip.Addr{{}})
	if !strings.Contains(got, "(nextdeploy_bans) {\n}\n") || strings.Contains(got, "client_ip") {
		t.Fatalf("BanSnippet(none) = %q, want an empty nextdeploy_bans snippet", got)
	}
}

func TestEnsureBanImportGoesBeforeTheFragments(t *testing.T) {
	t.Parallel()

	ban := BanImportDirective(BanFilePath)
	fragments := "import /etc/caddy/nextdeploy.d/*.caddy\n"

	cases := map[string]struct{ in, want string }{
		"before fragments": {
			in:   "{\n}\n\n" + fragments,
			want: "{\n}\n\n" + ban + fragments,
		},
		"already there": {
			in:   "{\n}\n" + ban + fragments,
			want: "{\n}\n" + ban + fragments,
		},
		"no fragment import yet": {
			in:   "{\n}",
			want: "{\n}\n" + ban,
		},
		"empty": {
			in:   "",
			want: ban,
		},
	}

	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got := EnsureBanImport(testCase.in, ban, fragments)
			if got != testCase.want {
				t.Fatalf("EnsureBanImport(%q) = %q, want %q", testCase.in, got, testCase.want)
			}
		})
	}
}
