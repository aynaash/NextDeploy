package aws

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/acm"
	"github.com/aws/aws-sdk-go-v2/service/cloudfront"
)

// fakeAWSRequest is one HTTP call the SDK made against the fake endpoint.
// Key identifies the operation: the X-Amz-Target operation name for JSON
// protocols, the Action form value for query protocols, the last path segment
// for rpcv2-cbor, and "METHOD /path" for REST protocols.
type fakeAWSRequest struct {
	Key    string
	Method string
	Path   string
	Query  url.Values
	Header http.Header
	Body   string
}

// fakeAWSResponse is what a route answers with. Zero Status means 200.
type fakeAWSResponse struct {
	Status  int
	Headers map[string]string
	Body    string
}

type fakeAWSRoute func(req fakeAWSRequest) fakeAWSResponse

// fakeAWSPrefixRoute answers every key that starts with prefix.
type fakeAWSPrefixRoute struct {
	prefix string
	route  fakeAWSRoute
}

// fakeAWSEndpoint is a hermetic stand-in for every AWS service the provider
// talks to. All SDK clients built from its Config point at an httptest server
// on 127.0.0.1, so nothing ever leaves the machine.
type fakeAWSEndpoint struct {
	t      *testing.T
	server *httptest.Server

	mu       sync.Mutex
	routes   map[string]fakeAWSRoute
	prefixes []fakeAWSPrefixRoute
	requests []fakeAWSRequest
}

func newFakeAWSEndpoint(t *testing.T) *fakeAWSEndpoint {
	t.Helper()

	endpoint := &fakeAWSEndpoint{
		t:        t,
		server:   nil,
		mu:       sync.Mutex{},
		routes:   map[string]fakeAWSRoute{},
		prefixes: nil,
		requests: nil,
	}
	endpoint.server = httptest.NewServer(http.HandlerFunc(endpoint.serveHTTP))
	t.Cleanup(endpoint.server.Close)

	return endpoint
}

// config returns an aws.Config that sends every request to the fake server
// with static credentials and no retries.
func (e *fakeAWSEndpoint) config() aws.Config {
	return aws.Config{
		Region:       "us-east-1",
		Credentials:  credentials.NewStaticCredentialsProvider("AKIDFAKE", "SECRETFAKE", ""),
		BaseEndpoint: aws.String(e.server.URL),
		HTTPClient:   e.server.Client(),
		Retryer:      func() aws.Retryer { return aws.NopRetryer{} },
	}
}

// provider returns an AWSProvider wired to the fake endpoint with quiet logs.
func (e *fakeAWSEndpoint) provider() *AWSProvider {
	prov := NewAWSProvider(false)
	prov.log.SetOutput(io.Discard)
	prov.cfg = e.config()
	prov.accountID = "123456789012"

	return prov
}

// cloudfrontClient builds a CloudFront client from the provider config.
func cloudfrontClient(prov *AWSProvider) *cloudfront.Client {
	return cloudfront.NewFromConfig(prov.cfg)
}

// acmClient builds an ACM client from the provider config.
func acmClient(prov *AWSProvider) *acm.Client {
	return acm.NewFromConfig(prov.cfg)
}

// handle registers a route for an operation key.
func (e *fakeAWSEndpoint) handle(key string, route fakeAWSRoute) {
	e.mu.Lock()
	defer e.mu.Unlock()

	e.routes[key] = route
}

// handlePrefix registers a route for every key starting with prefix. Exact
// routes win over prefix routes, and later prefixes win over earlier ones.
func (e *fakeAWSEndpoint) handlePrefix(prefix string, route fakeAWSRoute) {
	e.mu.Lock()
	defer e.mu.Unlock()

	e.prefixes = append(e.prefixes, fakeAWSPrefixRoute{prefix: prefix, route: route})
}

// lookupLocked finds the route for key. The caller holds e.mu.
func (e *fakeAWSEndpoint) lookupLocked(key string) (fakeAWSRoute, bool) {
	if route, ok := e.routes[key]; ok {
		return route, true
	}

	// Later registrations win, so a test can override a shared setup.
	for _, candidate := range slices.Backward(e.prefixes) {
		if strings.HasPrefix(key, candidate.prefix) {
			return candidate.route, true
		}
	}

	return nil, false
}

// sequence registers a route that answers with each response in turn and then
// keeps repeating the last one.
func (e *fakeAWSEndpoint) sequence(key string, responses ...fakeAWSResponse) {
	var (
		sequenceMu sync.Mutex
		index      int
	)

	e.handle(key, func(fakeAWSRequest) fakeAWSResponse {
		sequenceMu.Lock()
		defer sequenceMu.Unlock()

		resp := responses[min(index, len(responses)-1)]
		index++

		return resp
	})
}

// calls returns the recorded requests whose key matches.
func (e *fakeAWSEndpoint) calls(key string) []fakeAWSRequest {
	e.mu.Lock()
	defer e.mu.Unlock()

	var matched []fakeAWSRequest

	for i := range e.requests {
		if e.requests[i].Key == key {
			matched = append(matched, e.requests[i])
		}
	}

	return matched
}

// keys returns the operation keys of every recorded request, in order.
func (e *fakeAWSEndpoint) keys() []string {
	e.mu.Lock()
	defer e.mu.Unlock()

	out := make([]string, 0, len(e.requests))
	for i := range e.requests {
		out = append(out, e.requests[i].Key)
	}

	return out
}

func (e *fakeAWSEndpoint) serveHTTP(writer http.ResponseWriter, httpReq *http.Request) {
	raw, err := io.ReadAll(httpReq.Body)
	if err != nil {
		e.t.Errorf("fake aws: read body: %v", err)
	}

	req := fakeAWSRequest{
		Key:    fakeAWSOperationKey(httpReq, string(raw)),
		Method: httpReq.Method,
		Path:   httpReq.URL.Path,
		Query:  httpReq.URL.Query(),
		Header: httpReq.Header.Clone(),
		Body:   string(raw),
	}

	e.mu.Lock()
	e.requests = append(e.requests, req)
	route, ok := e.lookupLocked(req.Key)
	e.mu.Unlock()

	if !ok {
		e.t.Logf("fake aws: no route for %q", req.Key)
		writer.Header().Set("Content-Type", "application/x-amz-json-1.1")
		writer.Header().Set("X-Amzn-Errortype", "UnknownOperationException")
		writer.WriteHeader(http.StatusNotFound)
		e.write(writer, `{"__type":"UnknownOperationException","message":"no fake route"}`)

		return
	}

	resp := route(req)
	for name, value := range resp.Headers {
		writer.Header().Set(name, value)
	}

	status := resp.Status
	if status == 0 {
		status = http.StatusOK
	}

	writer.WriteHeader(status)
	e.write(writer, resp.Body)
}

func (e *fakeAWSEndpoint) write(writer io.Writer, body string) {
	_, err := io.WriteString(writer, body)
	if err != nil {
		e.t.Errorf("fake aws: write response: %v", err)
	}
}

func fakeAWSOperationKey(httpReq *http.Request, body string) string {
	if target := httpReq.Header.Get("X-Amz-Target"); target != "" {
		return target[strings.LastIndex(target, ".")+1:]
	}

	if httpReq.Header.Get("Smithy-Protocol") != "" {
		return httpReq.URL.Path[strings.LastIndex(httpReq.URL.Path, "/")+1:]
	}

	if strings.HasPrefix(httpReq.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
		form, err := url.ParseQuery(body)
		if err == nil && form.Get("Action") != "" {
			return form.Get("Action")
		}
	}

	return httpReq.Method + " " + httpReq.URL.Path
}

// unusedAWSResponse marks a route a test case never expects to be hit.
func unusedAWSResponse() fakeAWSResponse {
	return fakeAWSResponse{Status: http.StatusTeapot, Headers: nil, Body: ""}
}

// jsonAWSError builds an awsJson-protocol error response.
func jsonAWSError(errType, message string) fakeAWSResponse {
	return fakeAWSResponse{
		Status: http.StatusBadRequest,
		Headers: map[string]string{
			"Content-Type":     "application/x-amz-json-1.1",
			"X-Amzn-Errortype": errType,
		},
		Body: `{"__type":"` + errType + `","message":"` + message + `"}`,
	}
}

// restJSONError builds a restJson-protocol error response (Lambda).
func restJSONError(status int, errType, message string) fakeAWSResponse {
	return fakeAWSResponse{
		Status: status,
		Headers: map[string]string{
			"Content-Type":     "application/json",
			"X-Amzn-Errortype": errType,
		},
		Body: `{"Type":"User","Message":"` + message + `"}`,
	}
}

// queryAWSError builds an awsQuery / restXml error response (IAM, STS, S3,
// CloudFront all accept this envelope).
func queryAWSError(status int, code, message string) fakeAWSResponse {
	return fakeAWSResponse{
		Status:  status,
		Headers: map[string]string{"Content-Type": "text/xml"},
		Body: `<ErrorResponse><Error><Type>Sender</Type><Code>` + code + `</Code><Message>` + message +
			`</Message></Error><RequestId>req-1</RequestId></ErrorResponse>`,
	}
}

func TestFakeAWSOperationKey(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		method  string
		target  string
		proto   string
		ctype   string
		path    string
		body    string
		wantKey string
	}{
		{"json target", http.MethodPost, "secretsmanager.GetSecretValue", "", "", "/", "", "GetSecretValue"},
		{"cbor", http.MethodPost, "", "rpc-v2-cbor", "", "/service/X/operation/PutMetricAlarm", "", "PutMetricAlarm"},
		{"query", http.MethodPost, "", "", "application/x-www-form-urlencoded", "/", "Action=GetRole&Version=1", "GetRole"},
		{"query without action", http.MethodPost, "", "", "application/x-www-form-urlencoded", "/", "x=1", "POST /"},
		{"rest", http.MethodGet, "", "", "", "/2015-03-31/functions/fn", "", "GET /2015-03-31/functions/fn"},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			req := httptest.NewRequestWithContext(t.Context(), testCase.method, testCase.path, strings.NewReader(testCase.body))
			if testCase.target != "" {
				req.Header.Set("X-Amz-Target", testCase.target)
			}

			if testCase.proto != "" {
				req.Header.Set("Smithy-Protocol", testCase.proto)
			}

			if testCase.ctype != "" {
				req.Header.Set("Content-Type", testCase.ctype)
			}

			if got := fakeAWSOperationKey(req, testCase.body); got != testCase.wantKey {
				t.Errorf("key = %q, want %q", got, testCase.wantKey)
			}
		})
	}
}
