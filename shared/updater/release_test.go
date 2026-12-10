package updater

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseReleaseBody(t *testing.T) {
	t.Run("valid", func(t *testing.T) {
		body := []byte(`{"tag_name":"v0.14.2","html_url":"https://example.test/r/v0.14.2"}`)

		got, err := parseReleaseBody(body)
		if err != nil {
			t.Fatalf("parseReleaseBody: %v", err)
		}

		if got.TagName != "v0.14.2" {
			t.Errorf("TagName = %q, want %q", got.TagName, "v0.14.2")
		}

		if got.HTMLURL != "https://example.test/r/v0.14.2" {
			t.Errorf("HTMLURL = %q", got.HTMLURL)
		}
	})

	t.Run("empty tag is a non-recoverable UpdateError", func(t *testing.T) {
		got, err := parseReleaseBody([]byte(`{"tag_name":""}`))
		if err == nil {
			t.Fatal("want error for empty tag_name")
		}

		updErr, ok := errors.AsType[*UpdateError](err)
		if !ok {
			t.Fatalf("want *UpdateError, got %T: %v", err, err)
		}

		if updErr.Stage != "api" {
			t.Errorf("Stage = %q, want %q", updErr.Stage, "api")
		}

		if updErr.Recoverable {
			t.Error("empty tag must not be marked recoverable")
		}

		if got.TagName != "" || got.HTMLURL != "" {
			t.Errorf("want zero Release on error, got %+v", got)
		}
	})

	t.Run("malformed json is a plain retryable error", func(t *testing.T) {
		_, err := parseReleaseBody([]byte(`{bad`))
		if err == nil {
			t.Fatal("want error for malformed json")
		}
		// Must NOT be an *UpdateError: LatestRelease keys off that type to decide
		// whether to abort or retry, and a truncated body is worth retrying.
		if _, ok := errors.AsType[*UpdateError](err); ok {
			t.Fatal("malformed json must stay retryable, not an *UpdateError")
		}
	})
}

func TestRateLimitWait(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)

	tests := []struct {
		name  string
		reset string
		want  time.Duration
	}{
		{"missing header", "", 0},
		{"garbage", "soon", 0},
		{"in the past", strconv.FormatInt(now.Unix()-10, 10), 0},
		{"short wait", strconv.FormatInt(now.Unix()+30, 10), 30 * time.Second},
		{"too long", strconv.FormatInt(now.Unix()+600, 10), 0},
		{"exactly the cap", strconv.FormatInt(now.Unix()+300, 10), 0},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			got := rateLimitWait(testCase.reset, now)
			if got != testCase.want {
				t.Fatalf("rateLimitWait(%q) = %v, want %v", testCase.reset, got, testCase.want)
			}
		})
	}
}

func TestBackoff(t *testing.T) {
	upd, _ := testUpdater(t, newFakeRunner(nil))
	upd.retryDelay = time.Second

	if got := upd.backoff(1); got != time.Second {
		t.Fatalf("backoff(1) = %v", got)
	}

	if got := upd.backoff(2); got != 2*time.Second {
		t.Fatalf("backoff(2) = %v", got)
	}

	if got := upd.backoff(maxRetries); got != 0 {
		t.Fatalf("no wait after the last attempt, got %v", got)
	}
}

func TestNewAPIClient_HonorsProxyEnv(t *testing.T) {
	client := newAPIClient()

	transport, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport is %T", client.Transport)
	}

	// Regression: the API client used a bare Transport, which ignores
	// HTTP(S)_PROXY, so update checks failed behind a proxy while downloads
	// (default transport) worked.
	if transport.Proxy == nil {
		t.Fatal("API client must use the proxy from the environment")
	}

	if client.Timeout != apiTimeout || transport.TLSHandshakeTimeout != tlsHandshakeTimeout {
		t.Fatalf("timeouts changed: %v / %v", client.Timeout, transport.TLSHandshakeTimeout)
	}
}

// sequenceServer answers each request with the next handler in order,
// repeating the last one.
func sequenceServer(t *testing.T, handlers ...http.HandlerFunc) (*httptest.Server, *atomic.Int32) {
	t.Helper()

	var hits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		idx := int(hits.Add(1)) - 1
		if idx >= len(handlers) {
			idx = len(handlers) - 1
		}

		handlers[idx](writer, req)
	}))
	t.Cleanup(srv.Close)

	return srv, &hits
}

func okRelease(t *testing.T) http.HandlerFunc {
	t.Helper()

	return func(writer http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Accept") != "application/vnd.github+json" {
			t.Errorf("Accept = %q", req.Header.Get("Accept"))
		}

		if !strings.HasPrefix(req.Header.Get("User-Agent"), "nextdeploy-updater/") {
			t.Errorf("User-Agent = %q", req.Header.Get("User-Agent"))
		}

		writeBody(t, writer, `{"tag_name":"v2.0.0","html_url":"https://example.test/v2.0.0"}`)
	}
}

func status(code int) http.HandlerFunc {
	return func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(code)
	}
}

func TestLatestRelease(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		srv, hits := sequenceServer(t, okRelease(t))
		upd, _ := testUpdater(t, newFakeRunner(nil))
		upd.apiURL = srv.URL

		got, err := upd.latestRelease(context.Background())
		if err != nil || got.TagName != "v2.0.0" {
			t.Fatalf("latestRelease = %+v, %v", got, err)
		}

		if hits.Load() != 1 {
			t.Fatalf("hits = %d, want 1", hits.Load())
		}
	})

	t.Run("retries server errors with backoff", func(t *testing.T) {
		srv, hits := sequenceServer(t, status(http.StatusInternalServerError), okRelease(t))
		upd, _ := testUpdater(t, newFakeRunner(nil))
		upd.apiURL = srv.URL

		var waits []time.Duration

		upd.sleep = func(_ context.Context, d time.Duration) error {
			waits = append(waits, d)

			return nil
		}

		got, err := upd.latestRelease(context.Background())
		if err != nil || got.TagName != "v2.0.0" {
			t.Fatalf("latestRelease = %+v, %v", got, err)
		}

		if hits.Load() != 2 || len(waits) != 1 || waits[0] != upd.retryDelay {
			t.Fatalf("hits = %d, waits = %v", hits.Load(), waits)
		}
	})

	t.Run("gives up after max retries", func(t *testing.T) {
		srv, hits := sequenceServer(t, status(http.StatusInternalServerError))
		upd, _ := testUpdater(t, newFakeRunner(nil))
		upd.apiURL = srv.URL

		_, err := upd.latestRelease(context.Background())

		updErr, ok := errors.AsType[*UpdateError](err)
		if !ok || updErr.Message != "failed to fetch latest release after retries" || !updErr.Recoverable {
			t.Fatalf("want retries-exhausted UpdateError, got %v", err)
		}

		if hits.Load() != maxRetries {
			t.Fatalf("hits = %d, want %d", hits.Load(), maxRetries)
		}
	})

	t.Run("malformed body is retried", func(t *testing.T) {
		bad := func(writer http.ResponseWriter, _ *http.Request) { writeBody(t, writer, "{bad") }
		srv, hits := sequenceServer(t, bad, okRelease(t))
		upd, _ := testUpdater(t, newFakeRunner(nil))
		upd.apiURL = srv.URL

		_, err := upd.latestRelease(context.Background())
		if err != nil || hits.Load() != 2 {
			t.Fatalf("err = %v, hits = %d", err, hits.Load())
		}
	})

	t.Run("missing tag is terminal", func(t *testing.T) {
		noTag := func(writer http.ResponseWriter, _ *http.Request) { writeBody(t, writer, `{"tag_name":""}`) }
		srv, hits := sequenceServer(t, noTag)
		upd, _ := testUpdater(t, newFakeRunner(nil))
		upd.apiURL = srv.URL

		_, err := upd.latestRelease(context.Background())
		if err == nil || hits.Load() != 1 {
			t.Fatalf("err = %v, hits = %d; a missing tag must not be retried", err, hits.Load())
		}
	})

	t.Run("long rate limit fails fast", func(t *testing.T) {
		srv, hits := sequenceServer(t, status(http.StatusForbidden))
		upd, _ := testUpdater(t, newFakeRunner(nil))
		upd.apiURL = srv.URL

		_, err := upd.latestRelease(context.Background())
		if !errors.Is(err, errRateLimited) || hits.Load() != 1 {
			t.Fatalf("err = %v, hits = %d", err, hits.Load())
		}
	})

	t.Run("short rate limit waits for reset", func(t *testing.T) {
		limited := func(writer http.ResponseWriter, _ *http.Request) {
			writer.Header().Set(rateLimitHeader, strconv.FormatInt(time.Now().Add(time.Minute).Unix(), 10))
			writer.WriteHeader(http.StatusTooManyRequests)
		}
		srv, _ := sequenceServer(t, limited, okRelease(t))
		upd, out := testUpdater(t, newFakeRunner(nil))
		upd.apiURL = srv.URL

		var waited time.Duration

		upd.sleep = func(_ context.Context, d time.Duration) error {
			waited = d

			return nil
		}

		got, err := upd.latestRelease(context.Background())
		if err != nil || got.TagName != "v2.0.0" {
			t.Fatalf("latestRelease = %+v, %v", got, err)
		}

		if waited <= 0 || waited > time.Minute {
			t.Fatalf("waited %v, want up to a minute", waited)
		}

		if !strings.Contains(out.String(), "GitHub API rate limited. Waiting") {
			t.Fatalf("output:\n%s", out)
		}
	})

	t.Run("canceled wait stops retrying", func(t *testing.T) {
		srv, hits := sequenceServer(t, status(http.StatusBadGateway))
		upd, _ := testUpdater(t, newFakeRunner(nil))
		upd.apiURL = srv.URL
		upd.sleep = func(context.Context, time.Duration) error { return context.Canceled }

		_, err := upd.latestRelease(context.Background())
		if !errors.Is(err, context.Canceled) || hits.Load() != 1 {
			t.Fatalf("err = %v, hits = %d", err, hits.Load())
		}
	})

	t.Run("unreachable server", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		url := srv.URL
		srv.Close()

		upd, _ := testUpdater(t, newFakeRunner(nil))
		upd.apiURL = url

		_, err := upd.latestRelease(context.Background())
		if err == nil || !strings.Contains(err.Error(), "request failed (attempt 3/3)") {
			t.Fatalf("want request failure after retries, got %v", err)
		}
	})

	t.Run("bad url", func(t *testing.T) {
		upd, _ := testUpdater(t, newFakeRunner(nil))
		upd.apiURL = "http://bad host/"

		_, err := upd.latestRelease(context.Background())
		if err == nil || !strings.Contains(err.Error(), "failed to create request") {
			t.Fatalf("want request build failure, got %v", err)
		}
	})
}

func TestUpdateNotice(t *testing.T) {
	t.Run("newer release prints notice", func(t *testing.T) {
		srv, _ := sequenceServer(t, okRelease(t))
		upd, out := testUpdater(t, newFakeRunner(nil))
		upd.apiURL = srv.URL

		out.WriteString(upd.updateNotice(context.Background(), "v1.0.0"))

		for _, want := range []string{"Update available: v1.0.0 -> v2.0.0", "Run: nextdeploy update", "https://example.test/v2.0.0"} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("output missing %q:\n%s", want, out)
			}
		}
	})

	t.Run("current release is silent", func(t *testing.T) {
		srv, _ := sequenceServer(t, okRelease(t))
		upd, out := testUpdater(t, newFakeRunner(nil))
		upd.apiURL = srv.URL

		out.WriteString(upd.updateNotice(context.Background(), "v2.0.0"))

		if out.Len() != 0 {
			t.Fatalf("want no output, got %q", out)
		}
	})

	t.Run("errors are silent", func(t *testing.T) {
		srv, _ := sequenceServer(t, status(http.StatusForbidden))
		upd, out := testUpdater(t, newFakeRunner(nil))
		upd.apiURL = srv.URL

		out.WriteString(upd.updateNotice(context.Background(), "v1.0.0"))

		if out.Len() != 0 {
			t.Fatalf("want no output, got %q", out)
		}
	})

	t.Run("dev build never calls out", func(t *testing.T) {
		upd, out := testUpdater(t, newFakeRunner(nil))
		upd.apiURL = "http://bad host/"

		out.WriteString(upd.updateNotice(context.Background(), "dev"))

		if out.Len() != 0 {
			t.Fatalf("want no output, got %q", out)
		}
	})
}

func TestWritef(t *testing.T) {
	var buf bytes.Buffer

	writef(&buf, "%s=%d", "a", 1)

	if buf.String() != "a=1" {
		t.Fatalf("got %q", buf.String())
	}
}
