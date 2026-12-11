package daemon

import (
	"compress/gzip"
	"net/http"
	"strings"
	"testing"
)

// The refresh cloned the visitor's headers wholesale. Its body is stored and
// served to everyone, so a visitor's Cookie or Authorization could shape a
// shared entry, and with the visitor's Accept-Encoding set by hand Go does
// not decompress: Next's gzip bytes were stored and later served as
// text/html without Content-Encoding.
func TestRevalidateRouteSendsOnlyRepresentationHeaders(t *testing.T) {
	seen := make(chan http.Header, 1)

	handler, _ := newSidecarISRFixture(t, func(writer http.ResponseWriter, req *http.Request) {
		seen <- req.Header.Clone()

		writer.Header().Set("X-Nextjs-Cache", "hit")

		// Like next start: compress when the client accepts gzip.
		if !strings.Contains(req.Header.Get("Accept-Encoding"), "gzip") {
			writeSidecarFixtureBody(t, writer, "fresh-rsc")

			return
		}

		writer.Header().Set("Content-Encoding", "gzip")

		zipper := gzip.NewWriter(writer)

		_, err := zipper.Write([]byte("fresh-rsc"))
		if err != nil {
			t.Error(err)
		}

		err = zipper.Close()
		if err != nil {
			t.Error(err)
		}
	})

	headers := make(http.Header)
	headers.Set("Accept-Encoding", "gzip, br")
	headers.Set("Cookie", "session=visitor")
	headers.Set("Authorization", "Bearer visitor")
	headers.Set(nextRSCHeader, "1")
	headers.Set(nextRouterStateTreeHeader, "tree")
	headers.Set(nextURLHeader, "/from")

	entry := new(cachedEntry)
	handler.revalidateRoute(t.Context(), "/page", entry, prerenderRSC, "/page?_rsc=abc", headers)

	if got := string(entry.variant(prerenderRSC).body); got != "fresh-rsc" {
		t.Errorf("stored body = %q, want the decoded page", got)
	}

	sent := <-seen
	for _, name := range []string{"Cookie", "Authorization"} {
		if sent.Get(name) != "" {
			t.Errorf("refresh forwarded the visitor's %s", name)
		}
	}

	for _, name := range []string{nextRSCHeader, nextRouterStateTreeHeader, nextURLHeader} {
		if sent.Get(name) != headers.Get(name) {
			t.Errorf("refresh dropped %s, which picks the representation", name)
		}
	}
}
