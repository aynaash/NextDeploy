package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

var errImgTestRead = errors.New("body read failed")

func TestValidate_UnparsableURLIsInvalid(t *testing.T) {
	t.Parallel()

	opt := nextConfigOptimizer(t)

	_, msg := opt.validate(map[string]string{"url": "/%zz.png", "w": "640", "q": "75"})
	if msg != msgURLInvalid {
		t.Fatalf("validate(/%%zz.png) = %q, want %q", msg, msgURLInvalid)
	}
}

// internalTo points an optimizer's APP_ORIGIN at handler.
func internalTo(t *testing.T, handler http.HandlerFunc) *optimizer {
	t.Helper()

	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	opt := nextConfigOptimizer(t)
	setAppOrigin(t, opt, server.URL)

	return opt
}

func TestFetchInternal_Failures(t *testing.T) {
	t.Parallel()

	empty := internalTo(t, func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusOK)
	})

	// The app promises more bytes than it sends, so reading the body fails.
	short := internalTo(t, func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Length", strconv.Itoa(1024))
		writer.WriteHeader(http.StatusOK)

		_, err := writer.Write([]byte("partial"))
		if err != nil {
			t.Error(err)
		}
	})

	down := nextConfigOptimizer(t)
	setAppOrigin(t, down, "http://"+closedAddress(t))

	for _, testCase := range []struct {
		name string
		opt  *optimizer
		want string
	}{
		{"empty body", empty, errEmptyImage.Error()},
		{"short body", short, "unexpected EOF"},
		{"app unreachable", down, "fetch internal image: "},
	} {
		_, err := testCase.opt.fetchInternal(context.Background(), mustURL(t, "/pub.png"))
		if err == nil || !strings.Contains(err.Error(), testCase.want) {
			t.Errorf("%s: err = %v, want it to mention %q", testCase.name, err, testCase.want)
		}
	}
}

// readErrObjects returns an object whose body fails mid-read.
type readErrObjects struct{}

func (readErrObjects) GetObject(
	context.Context, *s3.GetObjectInput, ...func(*s3.Options),
) (*s3.GetObjectOutput, error) {
	return &s3.GetObjectOutput{Body: io.NopCloser(errReader{err: errImgTestRead})}, nil
}

func TestFetchFromBucket_ReadFailure(t *testing.T) {
	t.Parallel()

	opt := newBucketOptimizer(readErrObjects{})

	_, err := opt.fetchFromBucket(context.Background(), "_next/static/a.png")
	if !errors.Is(err, errImgTestRead) {
		t.Fatalf("err = %v, want the body read error", err)
	}
}

func TestLocalAllowed_NoPatternsAllowsEverything(t *testing.T) {
	t.Parallel()

	cfg := testConfig()
	if !cfg.localAllowed(mustURL(t, "/any/where.png?v=1")) {
		t.Fatal("no localPatterns must allow every local image, as Next does")
	}
}

func TestURLPathname_EmptyIsRoot(t *testing.T) {
	t.Parallel()

	if got := urlPathname(&url.URL{}); got != "/" {
		t.Fatalf("urlPathname(empty) = %q, want /", got)
	}
}

func TestGlobstar_EdgeCases(t *testing.T) {
	t.Parallel()

	noDot := globber{dot: false}

	// A trailing "**" also matches the parent itself.
	if !noDot.match("/a/**", "/a") {
		t.Error(`"/a/**" did not match "/a"`)
	}

	if noDot.match("/**/x", "/a") {
		t.Error(`"/**/x" matched "/a"`)
	}

	// "**" must not step over a hidden segment when dot is off.
	if noDot.match("/**/x", "/.git/x") {
		t.Error(`"**" matched across ".git" with dot off`)
	}
}

// env is a fixed getenv for optimizerFromEnv.
func env(values map[string]string) func(string) string {
	return func(key string) string { return values[key] }
}

func TestOptimizerFromEnv(t *testing.T) {
	t.Parallel()

	working := func(context.Context) (aws.Config, error) { return aws.Config{Region: "us-east-1"}, nil }
	failing := func(context.Context) (aws.Config, error) { return aws.Config{}, errFakeConfig }

	var logs strings.Builder

	opt := optimizerFromEnv(env(map[string]string{
		envSourceBucket: "src", envAppOrigin: "http://127.0.0.1:3000/", envOriginGuard: "guard",
	}), working, &logs)
	if opt.appOrigin == nil || opt.appOrigin.String() != "http://127.0.0.1:3000" {
		t.Errorf("appOrigin = %v, want http://127.0.0.1:3000", opt.appOrigin)
	}

	if opt.originSecret != "guard" || opt.objects == nil {
		t.Errorf("originSecret = %q, objects = %v; want guard and an S3 client", opt.originSecret, opt.objects)
	}

	// An invalid APP_ORIGIN turns local images off; a config error leaves
	// objects nil rather than a typed nil client.
	if strings.Contains(logs.String(), envOriginGuard) {
		t.Errorf("a configured origin secret must not warn: %s", logs.String())
	}

	opt = optimizerFromEnv(env(map[string]string{envAppOrigin: "http://app/base"}), failing, io.Discard)
	if opt.appOrigin != nil || opt.objects != nil {
		t.Errorf("appOrigin = %v, objects = %v; want both nil", opt.appOrigin, opt.objects)
	}

	logs.Reset()

	opt = optimizerFromEnv(env(nil), failing, &logs)
	if opt.appOrigin != nil {
		t.Errorf("appOrigin = %v with APP_ORIGIN unset, want nil", opt.appOrigin)
	}

	// With no origin secret every request is served, so say so loudly.
	if !strings.Contains(logs.String(), envOriginGuard+" is not set") {
		t.Errorf("a missing origin secret must warn, logs: %q", logs.String())
	}
}
