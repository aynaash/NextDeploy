package serverless

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/v2/shared"
	"github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

// fastSmokeOpts returns options with short timings suitable for tests.
func fastSmokeOpts(attempts int, failOnError bool) SmokeOpts {
	return SmokeOpts{
		MaxAttempts: attempts,
		Delay:       time.Millisecond,
		Timeout:     2 * time.Second,
		FailOnError: failOnError,
		BaseURL:     "",
	}
}

// domainConfig returns a production config whose app.domain is domain.
func domainConfig(domain string) *config.NextDeployConfig {
	cfg := new(config.NextDeployConfig)
	cfg.App.Domain = config.DomainConfig{Name: domain, Provider: "", DNS: "", Zone: ""}

	return cfg
}

// statusServer serves status for every request.
func statusServer(t *testing.T, status int) *httptest.Server {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(status)
	}))
	t.Cleanup(server.Close)

	return server
}

func metaWithStaticRoutes(routes ...string) *nextcore.NextCorePayload {
	meta := new(nextcore.NextCorePayload)
	meta.RouteInfo.StaticRoutes = routes

	return meta
}

func testLogger() *shared.Logger {
	return shared.PackageLogger("test", "")
}

func TestSmokeVerify_NoDomainSkips(t *testing.T) {
	t.Parallel()

	res, err := SmokeVerify(context.Background(), testLogger(), new(config.NextDeployConfig), nil, fastSmokeOpts(1, false))
	if err != nil {
		t.Fatalf("SmokeVerify: %v", err)
	}

	if len(res.Probed) != 0 {
		t.Errorf("expected no probes without domain, got %+v", res.Probed)
	}
}

func TestSmokeVerify_PassingEndpoint(t *testing.T) {
	t.Parallel()

	server := statusServer(t, http.StatusOK)
	// Keep the http:// scheme so smokeTargets doesn't force https:// onto
	// a plain-HTTP httptest server.
	cfg := domainConfig(server.URL)

	res, err := SmokeVerify(context.Background(), testLogger(), cfg,
		metaWithStaticRoutes(), // no static routes — just root probe.
		fastSmokeOpts(1, false))
	if err != nil {
		t.Fatalf("SmokeVerify: %v", err)
	}

	if res.Passed != 1 || res.Failed != 0 {
		t.Errorf("got passed=%d failed=%d: %+v", res.Passed, res.Failed, res.Probed)
	}
}

func TestSmokeVerify_RetriesOn5xxThenSucceeds(t *testing.T) {
	t.Parallel()

	var hits atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		if req.Header.Get("User-Agent") != smokeUserAgent {
			writer.WriteHeader(http.StatusTeapot)

			return
		}

		if hits.Add(1) < 3 {
			writer.WriteHeader(http.StatusBadGateway)

			return
		}

		writer.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	res, err := SmokeVerify(context.Background(), testLogger(), domainConfig(server.URL), nil, fastSmokeOpts(3, false))
	if err != nil {
		t.Fatalf("SmokeVerify: %v", err)
	}

	if res.Passed != 1 {
		t.Errorf("expected passing after retries, got %+v", res.Probed)
	}

	if res.Probed[0].Attempts != 3 {
		t.Errorf("expected 3 attempts, got %d", res.Probed[0].Attempts)
	}
}

func TestSmokeVerify_FailOnErrorGates(t *testing.T) {
	t.Parallel()

	server := statusServer(t, http.StatusInternalServerError)

	res, err := SmokeVerify(context.Background(), testLogger(), domainConfig(server.URL), nil, fastSmokeOpts(1, true))
	if !errors.Is(err, errSmokeVerifyFailed) {
		t.Fatalf("expected FailOnError to gate on persistent 5xx, got %v", err)
	}

	if res != nil {
		t.Errorf("result must be nil alongside an error, got %+v", res)
	}
}

func TestSmokeVerify_WarnOnlyReportsFailures(t *testing.T) {
	t.Parallel()

	server := statusServer(t, http.StatusInternalServerError)

	res, err := SmokeVerify(context.Background(), testLogger(), domainConfig(server.URL), nil, fastSmokeOpts(2, false))
	if err != nil {
		t.Fatalf("warn-only smoke must not error: %v", err)
	}

	if res.Failed != 1 || res.Probed[0].StatusCode != http.StatusInternalServerError || res.Probed[0].Attempts != 2 {
		t.Errorf("unexpected result %+v", res.Probed)
	}
}

func TestSmokeVerify_ConsidersAuthGuarded401Healthy(t *testing.T) {
	t.Parallel()

	server := statusServer(t, http.StatusUnauthorized)

	res, err := SmokeVerify(context.Background(), testLogger(), domainConfig(server.URL), nil, fastSmokeOpts(1, true))
	if err != nil {
		t.Fatalf("expected 401 to pass smoke check, got err: %v", err)
	}

	if res.Passed != 1 || res.Failed != 0 {
		t.Errorf("expected 401 to count as passed, got %+v", res.Probed)
	}
}

func TestSmokeVerify_BaseURLOverridesPreviewDomain(t *testing.T) {
	t.Parallel()

	server := statusServer(t, http.StatusOK)

	cfg := domainConfig("prod.example.invalid")
	cfg.App.Environment = "preview"

	opts := fastSmokeOpts(1, true)
	opts.BaseURL = server.URL + "/"

	res, err := SmokeVerify(context.Background(), testLogger(), cfg, nil, opts)
	if err != nil {
		t.Fatalf("SmokeVerify: %v", err)
	}

	if len(res.Probed) != 1 || res.Probed[0].URL != server.URL+"/" {
		t.Errorf("expected only the override URL to be probed, got %+v", res.Probed)
	}
}

func TestSmokeProber_TransportErrorRetries(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.NotFoundHandler())
	deadURL := server.URL
	server.Close() // connections to deadURL are now refused.

	prober := &smokeProber{client: &http.Client{Timeout: time.Second}, opts: fastSmokeOpts(2, false), log: testLogger()}

	out := prober.probe(context.Background(), deadURL)
	if out.Err == "" || out.Attempts != 2 || out.StatusCode != 0 {
		t.Errorf("expected 2 failed attempts with an error, got %+v", out)
	}

	logProbeOutcome(testLogger(), &out) // exercises the transport-error log line.
}

func TestSmokeProber_InvalidURL(t *testing.T) {
	t.Parallel()

	prober := &smokeProber{client: &http.Client{Timeout: time.Second}, opts: fastSmokeOpts(3, false), log: testLogger()}

	out := prober.probe(context.Background(), "http://bad host/")
	if out.Err == "" || out.Attempts != 1 {
		t.Errorf("an unbuildable request should stop after one attempt, got %+v", out)
	}
}

func TestSmokeProber_CanceledContextStopsRetrying(t *testing.T) {
	t.Parallel()

	server := statusServer(t, http.StatusInternalServerError)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	opts := fastSmokeOpts(3, false)
	opts.Delay = time.Hour // would hang if cancellation were ignored.

	prober := &smokeProber{client: &http.Client{Timeout: time.Second}, opts: opts, log: testLogger()}

	out := prober.probe(ctx, server.URL)
	if out.Attempts != 1 || out.Err == "" {
		t.Errorf("canceled context should stop after the first attempt, got %+v", out)
	}
}

func TestWithSmokeDefaults(t *testing.T) {
	t.Parallel()

	defaults := defaultSmokeOpts()

	got := withSmokeDefaults(SmokeOpts{MaxAttempts: 0, Delay: 0, Timeout: 0, FailOnError: true, BaseURL: "x"})
	if got.MaxAttempts != defaults.MaxAttempts || got.Delay != defaults.Delay || got.Timeout != defaults.Timeout {
		t.Errorf("unset options should take defaults, got %+v", got)
	}

	if !got.FailOnError || got.BaseURL != "x" {
		t.Errorf("caller options must be kept, got %+v", got)
	}

	custom := withSmokeDefaults(SmokeOpts{MaxAttempts: 0, Delay: time.Second, Timeout: time.Minute, FailOnError: false, BaseURL: ""})
	if custom.Delay != time.Second || custom.Timeout != time.Minute {
		t.Errorf("explicit delay/timeout must be kept, got %+v", custom)
	}

	explicit := SmokeOpts{MaxAttempts: 1, Delay: 0, Timeout: 0, FailOnError: false, BaseURL: ""}
	if withSmokeDefaults(explicit) != explicit {
		t.Error("an explicit MaxAttempts leaves options untouched")
	}
}

func TestSmokeTargets_PrefersRootPlusFewStatics(t *testing.T) {
	t.Parallel()

	meta := metaWithStaticRoutes("/", "/_global-error", "/_not-found", "/404", "/500",
		"/about", "/contact", "/docs", "/pricing")

	urls := smokeTargets(domainConfig("example.com"), meta)

	want := []string{
		"https://example.com/",
		"https://example.com/about",
		"https://example.com/contact",
		"https://example.com/docs",
	}
	if !slices.Equal(urls, want) {
		t.Errorf("got %v, want %v", urls, want)
	}
}

func TestSmokeBaseURL(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		domain   string
		env      string
		override string
		want     string
	}{
		{"production domain", "example.com", "", "", "https://example.com"},
		{"prod alias", "example.com", " PROD ", "", "https://example.com"},
		{"preview never uses prod domain", "example.com", "staging", "", ""},
		{"override wins", "example.com", "staging", " https://w.workers.dev/ ", "https://w.workers.dev"},
		{"keeps http scheme", "http://127.0.0.1:8080/", "production", "", "http://127.0.0.1:8080"},
		{"nothing configured", "", "", "", ""},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			cfg := domainConfig(testCase.domain)
			cfg.App.Environment = testCase.env

			if got := smokeBaseURL(cfg, testCase.override); got != testCase.want {
				t.Errorf("smokeBaseURL = %q, want %q", got, testCase.want)
			}
		})
	}
}

func TestSmokeStaticPaths_NilMeta(t *testing.T) {
	t.Parallel()

	if got := smokeStaticPaths(nil); got != nil {
		t.Errorf("nil meta should yield no paths, got %v", got)
	}
}

func TestIsSkippableSmokeRoute(t *testing.T) {
	t.Parallel()

	tests := map[string]bool{
		"":           true,
		"/":          true,
		"/_error":    true,
		"/404":       true,
		"/500":       true,
		"/about":     false,
		"/blog/post": false,
	}
	for path, want := range tests {
		if got := isSkippableSmokeRoute(path); got != want {
			t.Errorf("isSkippableSmokeRoute(%q) = %v, want %v", path, got, want)
		}
	}
}

func TestIsHealthyStatus(t *testing.T) {
	t.Parallel()

	tests := map[int]bool{
		0:                              false,
		http.StatusOK:                  true,
		http.StatusFound:               true,
		http.StatusBadRequest:          false,
		http.StatusUnauthorized:        true,
		http.StatusForbidden:           true,
		http.StatusNotFound:            false,
		http.StatusInternalServerError: false,
	}
	for code, want := range tests {
		if got := isHealthyStatus(code); got != want {
			t.Errorf("isHealthyStatus(%d) = %v, want %v", code, got, want)
		}
	}
}

func TestWaitOrDone(t *testing.T) {
	t.Parallel()

	if !waitOrDone(context.Background(), time.Millisecond) {
		t.Error("an elapsed delay should report true")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if waitOrDone(ctx, time.Hour) {
		t.Error("a done context should report false")
	}
}
