package cloudflare

import (
	"slices"
	"testing"
)

// SmokePaths hands the deploy the stub-affected pages the last bundle found,
// and nothing before a bundle has run.
func TestSmokePathsReturnsStubAffectedPages(t *testing.T) {
	t.Parallel()

	provider := newOfflineCFTestProvider()
	if got := provider.SmokePaths(); len(got) != 0 {
		t.Fatalf("SmokePaths() before a bundle = %v, want none", got)
	}

	provider.stubSmokePaths = []string{"/admin/agent", "/rss.xml"}

	if got := provider.SmokePaths(); !slices.Equal(got, []string{"/admin/agent", "/rss.xml"}) {
		t.Errorf("SmokePaths() = %v, want [/admin/agent /rss.xml]", got)
	}
}
