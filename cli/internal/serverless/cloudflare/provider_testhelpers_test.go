package cloudflare

import (
	"bytes"
	"crypto/md5" // #nosec G501 — the fake R2 mirrors S3's MD5 ETag scheme.
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	awsv2 "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/cloudflare/cloudflare-go/v6"
	"github.com/cloudflare/cloudflare-go/v6/option"

	"github.com/aynaash/nextdeploy/v3/shared"
	"github.com/aynaash/nextdeploy/v3/shared/config"
)

const providerTestAccountID = "acc123"

// providerFakeReply is what a fake Cloudflare route answers: an HTTP status
// and a value that is JSON-encoded as the full response body.
type providerFakeReply struct {
	status int
	body   any
}

// providerFakeRoute answers one "METHOD /path" of the fake Cloudflare API.
type providerFakeRoute func(req *http.Request, body []byte) providerFakeReply

// providerFakeCF is a table-driven fake of the Cloudflare REST API. Routes
// are keyed by "METHOD /path"; anything unmatched gets a CF-style 404.
type providerFakeCF struct {
	mu     sync.Mutex
	routes map[string]providerFakeRoute
	calls  []string
	bodies map[string][]byte
}

func newProviderFakeCF(t *testing.T, routes map[string]providerFakeRoute) (*providerFakeCF, *httptest.Server) {
	t.Helper()

	fake := &providerFakeCF{
		mu:     sync.Mutex{},
		routes: routes,
		calls:  nil,
		bodies: map[string][]byte{},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		fake.serve(t, writer, req)
	}))
	t.Cleanup(srv.Close)

	return fake, srv
}

func (fake *providerFakeCF) serve(t *testing.T, writer http.ResponseWriter, req *http.Request) {
	t.Helper()

	body, err := io.ReadAll(req.Body)
	if err != nil {
		t.Errorf("read fake CF request body: %v", err)
	}

	key := req.Method + " " + req.URL.Path

	fake.mu.Lock()
	fake.calls = append(fake.calls, key)
	fake.bodies[key] = body
	route, ok := fake.routes[key]
	fake.mu.Unlock()

	reply := providerCFError(http.StatusNotFound, 7003, "no fake route for "+key)
	if ok {
		reply = route(req, body)
	}

	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(reply.status)

	encodeErr := json.NewEncoder(writer).Encode(reply.body)
	if encodeErr != nil {
		t.Errorf("encode fake CF reply: %v", encodeErr)
	}
}

// called reports whether "METHOD /path" was requested.
func (fake *providerFakeCF) called(key string) bool {
	fake.mu.Lock()
	defer fake.mu.Unlock()

	return slices.Contains(fake.calls, key)
}

// bodyOf returns the last request body sent to "METHOD /path".
func (fake *providerFakeCF) bodyOf(key string) []byte {
	fake.mu.Lock()
	defer fake.mu.Unlock()

	return fake.bodies[key]
}

// providerCFOK wraps result in the standard success envelope.
func providerCFOK(result any) providerFakeReply {
	return providerFakeReply{status: http.StatusOK, body: map[string]any{
		"success": true, "errors": []any{}, "messages": []any{}, "result": result,
	}}
}

// providerCFError builds a CF-style error envelope with the given status.
func providerCFError(status, code int, message string) providerFakeReply {
	return providerFakeReply{status: status, body: map[string]any{
		"success":  false,
		"errors":   []any{map[string]any{"code": code, "message": message}},
		"messages": []any{},
		"result":   nil,
	}}
}

// providerStatic returns a route that always answers reply.
func providerStatic(reply providerFakeReply) providerFakeRoute {
	return func(_ *http.Request, _ []byte) providerFakeReply { return reply }
}

// newProviderTestProvider returns a provider whose SDK clients talk to srv and
// whose logs land in the returned buffer.
func newProviderTestProvider(t *testing.T, srv *httptest.Server) (*CloudflareProvider, *bytes.Buffer) {
	t.Helper()

	logs := &bytes.Buffer{}
	provider := NewCloudflareProvider()
	provider.log = shared.New(logs, "", 0, shared.LevelDebug)
	provider.accountID = providerTestAccountID

	if srv != nil {
		client := cloudflare.NewClient(
			option.WithBaseURL(srv.URL+"/"),
			option.WithAPIToken("test-token"),
			option.WithMaxRetries(0),
		)
		provider.cf = client
		provider.cfUpload = client
	}

	return provider, logs
}

// newProviderTestConfig returns a config for app "app" in environment.
func newProviderTestConfig(environment string) *config.NextDeployConfig {
	cfg := new(config.NextDeployConfig)
	cfg.App.Name = "app"
	cfg.App.Environment = environment

	return cfg
}

// newProviderTestCloudflareConfig attaches an empty cloudflare block to cfg.
func newProviderTestCloudflareConfig(cfg *config.NextDeployConfig) *config.CloudflareConfig {
	cfg.Serverless = new(config.ServerlessConfig)
	cfg.Serverless.Cloudflare = new(config.CloudflareConfig)

	return cfg.Serverless.Cloudflare
}

// providerFakeR2 is an in-memory S3-compatible object store that speaks just
// enough of the protocol for HEAD/PUT/GET/ListObjectsV2/DeleteObjects.
type providerFakeR2 struct {
	mu       sync.Mutex
	objects  map[string][]byte // "bucket/key" → body.
	puts     []string
	heads    int
	failPuts bool
	// denyPut answers 403 to a PUT of this "bucket/key", as a token without
	// write access to it would.
	denyPut string
	// denyDeletes answers 403 to every DeleteObjects.
	denyDeletes bool
	// truncateGet sends this "bucket/key" with a Content-Length longer than
	// its body, so reading it fails half-way.
	truncateGet string
}

func newProviderFakeR2(t *testing.T) (*providerFakeR2, *s3.Client) {
	t.Helper()

	fake := &providerFakeR2{
		mu: sync.Mutex{}, objects: map[string][]byte{}, puts: nil, heads: 0, failPuts: false,
		denyPut: "", denyDeletes: false, truncateGet: "",
	}
	srv := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		fake.serve(t, writer, req)
	}))
	t.Cleanup(srv.Close)

	client := s3.New(s3.Options{
		Region:                     "auto",
		BaseEndpoint:               awsv2.String(srv.URL),
		Credentials:                credentials.NewStaticCredentialsProvider("akid", "secret", ""),
		UsePathStyle:               true,
		RequestChecksumCalculation: awsv2.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: awsv2.ResponseChecksumValidationWhenRequired,
	})

	return fake, client
}

func (fake *providerFakeR2) put(key string, body []byte) {
	fake.mu.Lock()
	defer fake.mu.Unlock()

	fake.objects[key] = body
}

func (fake *providerFakeR2) get(key string) ([]byte, bool) {
	fake.mu.Lock()
	defer fake.mu.Unlock()

	body, ok := fake.objects[key]

	return body, ok
}

func (fake *providerFakeR2) keys() []string {
	fake.mu.Lock()
	defer fake.mu.Unlock()

	out := make([]string, 0, len(fake.objects))
	for key := range fake.objects {
		out = append(out, key)
	}

	slices.Sort(out)

	return out
}

func (fake *providerFakeR2) putCount() int {
	fake.mu.Lock()
	defer fake.mu.Unlock()

	return len(fake.puts)
}

func (fake *providerFakeR2) headCount() int {
	fake.mu.Lock()
	defer fake.mu.Unlock()

	return fake.heads
}

// resetCounts clears the PUT and HEAD counters between deploys in one test.
func (fake *providerFakeR2) resetCounts() {
	fake.mu.Lock()
	defer fake.mu.Unlock()

	fake.puts = nil
	fake.heads = 0
}

func providerETag(body []byte) string {
	sum := md5.Sum(body) // #nosec G401 — mirrors S3's ETag, not security.

	return `"` + hex.EncodeToString(sum[:]) + `"`
}

func (fake *providerFakeR2) serve(t *testing.T, writer http.ResponseWriter, req *http.Request) {
	t.Helper()

	path := strings.TrimPrefix(req.URL.Path, "/")
	bucket, key, _ := strings.Cut(path, "/")
	query := req.URL.Query()

	switch {
	case req.Method == http.MethodGet && key == "" && query.Get("list-type") == "2":
		fake.serveList(t, writer, bucket, query.Get("prefix"))
	case req.Method == http.MethodPost && key == "" && query.Has("delete"):
		fake.serveDelete(t, writer, req, bucket)
	case req.Method == http.MethodHead:
		fake.mu.Lock()
		fake.heads++
		fake.mu.Unlock()

		body, ok := fake.get(path)
		if !ok {
			writer.WriteHeader(http.StatusNotFound)

			return
		}

		writer.Header().Set("ETag", providerETag(body))
		writer.WriteHeader(http.StatusOK)
	case req.Method == http.MethodPut:
		fake.servePut(t, writer, req, path)
	case req.Method == http.MethodGet:
		fake.serveGet(t, writer, path)
	default:
		t.Errorf("fake R2: unexpected %s %s", req.Method, req.URL.String())
		writer.WriteHeader(http.StatusNotImplemented)
	}
}

func (fake *providerFakeR2) servePut(t *testing.T, writer http.ResponseWriter, req *http.Request, path string) {
	t.Helper()

	body, err := io.ReadAll(req.Body)
	if err != nil {
		t.Errorf("fake R2: read PUT body: %v", err)
	}

	fake.mu.Lock()
	fail := fake.failPuts
	denied := fake.denyPut == path
	fake.puts = append(fake.puts, path)
	fake.mu.Unlock()

	if fail {
		writer.WriteHeader(http.StatusInternalServerError)

		return
	}

	if denied {
		providerWriteAccessDenied(t, writer)

		return
	}

	fake.put(path, body)
	writer.Header().Set("ETag", providerETag(body))
	writer.WriteHeader(http.StatusOK)
}

func (fake *providerFakeR2) serveGet(t *testing.T, writer http.ResponseWriter, path string) {
	t.Helper()

	body, ok := fake.get(path)
	if !ok {
		writer.Header().Set("Content-Type", "application/xml")
		writer.WriteHeader(http.StatusNotFound)
		providerWriteString(t, writer, `<Error><Code>NoSuchKey</Code><Message>missing</Message></Error>`)

		return
	}

	fake.mu.Lock()
	truncate := fake.truncateGet == path
	fake.mu.Unlock()

	writer.Header().Set("ETag", providerETag(body))

	if truncate {
		// net/http closes the connection when the handler writes less than
		// the declared length; the client's read ends in an unexpected EOF.
		writer.Header().Set("Content-Length", strconv.Itoa(len(body)+1024))
	}

	writer.WriteHeader(http.StatusOK)
	providerWriteString(t, writer, string(body))
}

func (fake *providerFakeR2) serveList(t *testing.T, writer http.ResponseWriter, bucket, prefix string) {
	t.Helper()

	var contents strings.Builder

	count := 0

	for _, full := range fake.keys() {
		key, found := strings.CutPrefix(full, bucket+"/")
		if !found || !strings.HasPrefix(key, prefix) {
			continue
		}

		count++

		fmt.Fprintf(&contents, "<Contents><Key>%s</Key><Size>1</Size></Contents>", key)
	}

	writer.Header().Set("Content-Type", "application/xml")
	providerWriteString(t, writer, fmt.Sprintf(
		`<?xml version="1.0" encoding="UTF-8"?>`+
			`<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`+
			`<Name>%s</Name><Prefix>%s</Prefix><KeyCount>%d</KeyCount><MaxKeys>1000</MaxKeys>`+
			`<IsTruncated>false</IsTruncated>%s</ListBucketResult>`,
		bucket, prefix, count, contents.String()))
}

// providerFakeDeleteObject is one <Object> of a DeleteObjects request.
type providerFakeDeleteObject struct {
	Key string `xml:"Key"`
}

// providerFakeDeleteRequest is the DeleteObjects XML request body.
type providerFakeDeleteRequest struct {
	Objects []providerFakeDeleteObject `xml:"Object"`
}

func (fake *providerFakeR2) serveDelete(t *testing.T, writer http.ResponseWriter, req *http.Request, bucket string) {
	t.Helper()

	var parsed providerFakeDeleteRequest

	decodeErr := xml.NewDecoder(req.Body).Decode(&parsed)
	if decodeErr != nil {
		t.Errorf("fake R2: decode DeleteObjects: %v", decodeErr)
	}

	fake.mu.Lock()
	denied := fake.denyDeletes
	fake.mu.Unlock()

	if denied {
		providerWriteAccessDenied(t, writer)

		return
	}

	fake.mu.Lock()
	for _, obj := range parsed.Objects {
		delete(fake.objects, bucket+"/"+obj.Key)
	}
	fake.mu.Unlock()

	writer.Header().Set("Content-Type", "application/xml")
	providerWriteString(t, writer,
		`<?xml version="1.0" encoding="UTF-8"?><DeleteResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"></DeleteResult>`)
}

// providerWriteAccessDenied answers like R2 does to a token without access.
func providerWriteAccessDenied(t *testing.T, writer http.ResponseWriter) {
	t.Helper()

	writer.Header().Set("Content-Type", "application/xml")
	writer.WriteHeader(http.StatusForbidden)
	providerWriteString(t, writer, `<Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`)
}

func providerWriteString(t *testing.T, writer io.Writer, body string) {
	t.Helper()

	_, err := io.WriteString(writer, body)
	if err != nil {
		t.Errorf("write fake response: %v", err)
	}
}
