package daemon

import (
	"context"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// newSidecarISRFixture returns a handler wired to a Node.js stand-in served
// by respond, plus the handler's log sink.
func newSidecarISRFixture(t *testing.T, respond http.HandlerFunc) (*SidecarHandler, *synchronizedBuffer) {
	t.Helper()

	node := httptest.NewServer(respond)
	t.Cleanup(node.Close)

	transport := new(http.Transport)
	t.Cleanup(transport.CloseIdleConnections)

	logs := new(synchronizedBuffer)

	handler := new(SidecarHandler)
	handler.nodeOrigin = mustParseSidecarFixtureURL(t, node.URL)
	handler.nodeTransport = transport
	handler.logger = log.New(logs, "", 0)

	return handler, logs
}

func TestPrerenderKindLabels(t *testing.T) {
	if prerenderHTML.contentType() != "text/html; charset=utf-8" || prerenderHTML.handlerLabel() != "go-html" {
		t.Fatal("HTML labels changed")
	}

	if prerenderRSC.contentType() != "text/x-component" || prerenderRSC.handlerLabel() != "go-rsc" {
		t.Fatal("RSC labels changed")
	}
}

func TestCachedVariantStale(t *testing.T) {
	now := time.Now()

	for name, test := range map[string]struct {
		variant cachedVariant
		want    bool
	}{
		"no ttl":      {variant: cachedVariant{body: nil, lastUpdated: now.Add(-time.Hour), ttl: 0}, want: false},
		"fresh":       {variant: cachedVariant{body: nil, lastUpdated: now, ttl: time.Minute}, want: false},
		"exactly ttl": {variant: cachedVariant{body: nil, lastUpdated: now.Add(-time.Minute), ttl: time.Minute}, want: true},
		"past ttl":    {variant: cachedVariant{body: nil, lastUpdated: now.Add(-time.Hour), ttl: time.Minute}, want: true},
	} {
		if got := test.variant.stale(now); got != test.want {
			t.Errorf("%s: stale = %v, want %v", name, got, test.want)
		}
	}
}

func TestCachedEntryVariantStoreAndFlags(t *testing.T) {
	entry := new(cachedEntry)
	entry.revalidate = time.Minute
	updated := time.Now()

	entry.store(prerenderHTML, []byte("html"), updated)
	entry.store(prerenderRSC, []byte("rsc"), updated.Add(time.Second))

	html := entry.variant(prerenderHTML)
	rsc := entry.variant(prerenderRSC)

	if string(html.body) != "html" || !html.lastUpdated.Equal(updated) || html.ttl != time.Minute {
		t.Fatalf("HTML variant = %+v", html)
	}

	if string(rsc.body) != "rsc" || !rsc.lastUpdated.Equal(updated.Add(time.Second)) {
		t.Fatalf("RSC variant = %+v", rsc)
	}

	html.body[0] = 'X'
	if string(entry.variant(prerenderHTML).body) != "html" {
		t.Fatal("variant body aliases the cached bytes")
	}

	if entry.revalidating(prerenderHTML) == entry.revalidating(prerenderRSC) {
		t.Fatal("HTML and RSC share one in-flight flag")
	}
}

func TestMatchesETag(t *testing.T) {
	const etag = `"abc"`

	for header, want := range map[string]bool{
		"":           false,
		`"abc"`:      true,
		`"x", "abc"`: true,
		` "abc" `:    true,
		"*":          true,
		`"abcd"`:     false,
		`W/"abc"`:    false,
	} {
		if got := matchesETag(header, etag); got != want {
			t.Errorf("matchesETag(%q) = %v, want %v", header, got, want)
		}
	}
}

func TestServePrerenderedEdgeCases(t *testing.T) {
	handler := new(SidecarHandler)

	empty := new(cachedEntry)
	if handler.servePrerendered(httptest.NewRecorder(), newSidecarFixtureRequest(t, http.MethodGet, "/"), "/", empty, prerenderHTML) {
		t.Fatal("an entry without a body was served")
	}

	staleRSC := new(cachedEntry)
	staleRSC.rscBody = []byte("rsc")
	staleRSC.rscUpdated = time.Now().Add(-time.Hour)
	staleRSC.revalidate = time.Second

	if handler.servePrerendered(httptest.NewRecorder(), newSidecarFixtureRequest(t, http.MethodGet, "/"), "/", staleRSC, prerenderRSC) {
		t.Fatal("a stale RSC payload was served instead of falling through to Node.js")
	}

	fresh := new(cachedEntry)
	fresh.htmlBody = []byte("hello")

	recorder := httptest.NewRecorder()
	if !handler.servePrerendered(recorder, newSidecarFixtureRequest(t, http.MethodHead, "/"), "/", fresh, prerenderHTML) {
		t.Fatal("HEAD for a fresh page was not served")
	}

	if recorder.Body.Len() != 0 || recorder.Header().Get("Content-Length") != strconv.Itoa(len("hello")) {
		t.Fatalf("HEAD response body=%q length=%q", recorder.Body.String(), recorder.Header().Get("Content-Length"))
	}

	if recorder.Header().Get("ETag") != prerenderETag([]byte("hello")) || recorder.Header().Get("Vary") != nextPrerenderVary {
		t.Fatalf("HEAD headers = %v", recorder.Header())
	}

	if handler.stats.snapshot().HTMLHits != 1 {
		t.Fatalf("HTML hits = %d, want 1", handler.stats.snapshot().HTMLHits)
	}
}

// failingSidecarResponseWriter accepts headers but fails every body write.
type failingSidecarResponseWriter struct {
	header http.Header
	status int
}

var errSidecarFixtureWriteFailed = errors.New("client went away")

func (w *failingSidecarResponseWriter) Header() http.Header { return w.header }

func (w *failingSidecarResponseWriter) WriteHeader(status int) { w.status = status }

func (*failingSidecarResponseWriter) Write([]byte) (int, error) {
	return 0, errSidecarFixtureWriteFailed
}

func TestWritePrerenderedBodyLogsWriteFailure(t *testing.T) {
	var logs synchronizedBuffer

	handler := new(SidecarHandler)
	handler.logger = log.New(&logs, "", 0)

	writer := &failingSidecarResponseWriter{header: make(http.Header), status: 0}
	handler.writePrerenderedBody(writer, newSidecarFixtureRequest(t, http.MethodGet, "/a"), "/a", http.StatusOK, []byte("body"))

	if writer.status != http.StatusOK || !strings.Contains(logs.String(), `write prerendered route "/a": client went away`) {
		t.Fatalf("status = %d, logs = %q", writer.status, logs.String())
	}
}

func TestRevalidateRouteCountsUnconfirmedResponses(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		state   string
		wantLog string
	}{
		{name: "node error", status: http.StatusInternalServerError, state: "", wantLog: "node.js returned HTTP 500"},
		{name: "unknown cache state", status: http.StatusOK, state: "", wantLog: `x-nextjs-cache=""`},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			handler, logs := newSidecarISRFixture(t, func(writer http.ResponseWriter, _ *http.Request) {
				if test.state != "" {
					writer.Header().Set("X-Nextjs-Cache", test.state)
				}

				writer.WriteHeader(test.status)
				writeSidecarFixtureBody(t, writer, "body")
			})

			entry := new(cachedEntry)
			entry.htmlBody = []byte("old")

			handler.revalidateRoute(t.Context(), "/page", entry, prerenderHTML, "/page", make(http.Header))

			if handler.stats.snapshot().RevalidationFailures != 1 || !strings.Contains(logs.String(), test.wantLog) {
				t.Fatalf("failures = %d, logs = %q", handler.stats.snapshot().RevalidationFailures, logs.String())
			}

			if string(entry.variant(prerenderHTML).body) != "old" {
				t.Fatal("an unconfirmed response replaced the cached page")
			}
		})
	}
}

func TestRevalidateRouteStopsWhenContextEndsDuringStaleRetry(t *testing.T) {
	var requests atomic.Int32

	// The deadline lands inside the first retry pause (300ms), well after the
	// loopback request has completed.
	ctx, cancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
	defer cancel()

	handler, _ := newSidecarISRFixture(t, func(writer http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		writer.Header().Set("X-Nextjs-Cache", "STALE")
		writeSidecarFixtureBody(t, writer, "stale")
	})

	entry := new(cachedEntry)
	entry.htmlBody = []byte("old")

	handler.revalidateRoute(ctx, "/page", entry, prerenderHTML, "/page", make(http.Header))

	if requests.Load() != 1 || handler.stats.snapshot().RevalidationFailures != 0 {
		t.Fatalf("requests = %d, failures = %d", requests.Load(), handler.stats.snapshot().RevalidationFailures)
	}
}

func TestRevalidateRoutePublishesRSCRepresentation(t *testing.T) {
	handler, _ := newSidecarISRFixture(t, func(writer http.ResponseWriter, req *http.Request) {
		if req.Header.Get("If-None-Match") != "" || req.Header.Get("If-Modified-Since") != "" {
			t.Error("revalidation forwarded conditional headers")
		}

		writer.Header().Set("X-Nextjs-Cache", "hit")
		writeSidecarFixtureBody(t, writer, "fresh-rsc")
	})

	headers := make(http.Header)
	headers.Set("If-None-Match", `"x"`)
	headers.Set("If-Modified-Since", "yesterday")

	entry := new(cachedEntry)
	handler.revalidateRoute(t.Context(), "/page", entry, prerenderRSC, "/page?x=1", headers)

	if string(entry.variant(prerenderRSC).body) != "fresh-rsc" || entry.variant(prerenderHTML).body != nil {
		t.Fatal("RSC refresh did not land in the RSC representation only")
	}
}

func TestWaitForRevalidationRetryHonorsCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if waitForRevalidationRetry(ctx) {
		t.Fatal("retry wait ignored a canceled context")
	}
}

func TestRequestNodeForRevalidationErrors(t *testing.T) {
	handler, _ := newSidecarISRFixture(t, func(http.ResponseWriter, *http.Request) {})

	_, _, err := handler.requestNodeForRevalidation(t.Context(), "relative", make(http.Header))
	if err == nil || !strings.Contains(err.Error(), "parse revalidation request URI") {
		t.Fatalf("bad URI err = %v", err)
	}

	origin, err := sidecarNodeOrigin(freeSidecarFixturePort(t))
	if err != nil {
		t.Fatal(err)
	}

	handler.nodeOrigin = origin

	_, _, err = handler.requestNodeForRevalidation(t.Context(), "/page", make(http.Header))
	if err == nil || !strings.Contains(err.Error(), "request Node.js") {
		t.Fatalf("unreachable Node.js err = %v", err)
	}
}

func TestTriggerBackgroundRevalidationGuards(t *testing.T) {
	var requests atomic.Int32

	handler, _ := newSidecarISRFixture(t, func(writer http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		writer.Header().Set("X-Nextjs-Cache", "HIT")
		writeSidecarFixtureBody(t, writer, "fresh")
	})

	inFlight := new(cachedEntry)
	inFlight.htmlReval.Store(true)
	handler.triggerBackgroundRevalidation(newSidecarFixtureRequest(t, http.MethodGet, "/page"), "/page", inFlight, prerenderHTML)
	handler.revalidations.Wait()

	if requests.Load() != 0 {
		t.Fatal("a second refresh started while one was in flight")
	}

	handler.Close()

	closed := new(cachedEntry)
	handler.triggerBackgroundRevalidation(newSidecarFixtureRequest(t, http.MethodGet, "/page"), "/page", closed, prerenderHTML)

	if requests.Load() != 0 || closed.htmlReval.Load() {
		t.Fatal("refresh after Close ran or left the in-flight flag set")
	}
}
