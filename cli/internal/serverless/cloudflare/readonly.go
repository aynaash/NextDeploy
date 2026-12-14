package cloudflare

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/cloudflare/cloudflare-go/v6/option"
)

// dryRunRefusedStatus is the status a refused request answers with. 405
// is not retried by the Cloudflare or the AWS SDK, so a refusal is one
// request, not four with backoff.
const dryRunRefusedStatus = http.StatusMethodNotAllowed

// dryRunRefusedPrefix starts the message of every refused request.
const dryRunRefusedPrefix = "nextdeploy dry run: refused "

// errDryRunReadBody is returned when a request body can't be read to check it.
var errDryRunReadBody = errors.New("dry run: read request body")

// d1QueryPath matches the D1 query endpoint, the one POST a dry run may
// send: the pending-migration check reads the migrations table with it.
var d1QueryPath = regexp.MustCompile(`/accounts/[^/]+/d1/database/[^/]+/query$`)

// readOnlyTransport is the HTTP transport of every client a dry-run
// provider builds: the Cloudflare SDK clients, the R2 S3 client and the
// raw upload clients. It sends reads (GET, HEAD) and refuses everything
// else without sending it, so a dry run can't change anything even when
// a code path forgets it is a dry run. The one exception is a single
// SELECT statement sent to the D1 query endpoint, which reads the
// migrations table. Every refused request is recorded.
type readOnlyTransport struct {
	base    http.RoundTripper
	mu      sync.Mutex
	refused []string
}

// newReadOnlyTransport wraps http.DefaultTransport.
func newReadOnlyTransport() *readOnlyTransport {
	return &readOnlyTransport{base: http.DefaultTransport, mu: sync.Mutex{}, refused: nil}
}

// RoundTrip sends req when it only reads, and otherwise answers 405
// without sending anything.
func (t *readOnlyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	allowed, out, err := readOnlyRequest(req)
	if err != nil {
		return nil, err
	}

	if allowed {
		resp, sendErr := t.base.RoundTrip(out)
		if sendErr != nil {
			return nil, fmt.Errorf("dry run read %s %s: %w", out.Method, out.URL.Path, sendErr)
		}

		return resp, nil
	}

	call := req.Method + " " + req.URL.EscapedPath()

	t.mu.Lock()
	t.refused = append(t.refused, call)
	t.mu.Unlock()

	return refusedResponse(req, call), nil
}

// Refused returns every request the transport refused, as "METHOD /path".
func (t *readOnlyTransport) Refused() []string {
	t.mu.Lock()
	defer t.mu.Unlock()

	return slices.Clone(t.refused)
}

// readOnlyRequest reports whether req only reads. It returns the request to
// send: req itself, or a copy with the body put back after checking it.
func readOnlyRequest(req *http.Request) (allowed bool, out *http.Request, err error) {
	switch req.Method {
	case http.MethodGet, http.MethodHead:
		return true, req, nil
	case http.MethodPost:
		if !d1QueryPath.MatchString(req.URL.Path) {
			return false, req, nil
		}
	default:
		return false, req, nil
	}

	body, err := readRequestBody(req)
	if err != nil {
		return false, req, err
	}

	if !isSingleSelect(body) {
		return false, req, nil
	}

	out = req.Clone(req.Context())
	out.Body = io.NopCloser(bytes.NewReader(body))
	out.ContentLength = int64(len(body))

	return true, out, nil
}

// readRequestBody reads and closes req's body.
func readRequestBody(req *http.Request) ([]byte, error) {
	if req.Body == nil {
		return nil, nil
	}

	body, err := io.ReadAll(req.Body)

	closeErr := req.Body.Close()
	if err != nil || closeErr != nil {
		return nil, fmt.Errorf("%w: %w", errDryRunReadBody, errors.Join(err, closeErr))
	}

	return body, nil
}

// isSingleSelect reports whether body is a D1 single query whose SQL is
// one SELECT statement. A batch, a second statement or anything but a
// SELECT is a write as far as a dry run is concerned.
func isSingleSelect(body []byte) bool {
	var query struct {
		SQL string `json:"sql"`
	}

	err := json.Unmarshal(body, &query)
	if err != nil {
		return false
	}

	sql := strings.TrimRight(strings.TrimSpace(query.SQL), "; \t\r\n")
	if strings.Contains(sql, ";") {
		return false
	}

	fields := strings.Fields(sql)

	return len(fields) > 1 && strings.EqualFold(fields[0], "SELECT")
}

// refusedResponse is what a refused request gets: a Cloudflare-style error
// envelope, so SDK callers see a normal API error naming the dry run.
func refusedResponse(req *http.Request, call string) *http.Response {
	message := dryRunRefusedPrefix + call + " (a dry run changes nothing)"

	// call is a method token and an escaped path: printable ASCII without
	// quotes or backslashes, so the quoted message is a valid JSON string.
	body := []byte(fmt.Sprintf(`{"success":false,"errors":[{"code":%d,"message":%s}],"messages":[],"result":null}`,
		dryRunRefusedStatus, strconv.Quote(message)))

	header := http.Header{}
	header.Set("Content-Type", "application/json")
	header.Set("X-Should-Retry", "false")

	return &http.Response{
		Status:        fmt.Sprintf("%d %s", dryRunRefusedStatus, http.StatusText(dryRunRefusedStatus)),
		StatusCode:    dryRunRefusedStatus,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        header,
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)),
		Request:       req,
	}
}

// EnableDryRun makes the provider read-only. Call it before Initialize:
// every client built from then on (Cloudflare SDK, R2, raw uploads) sends
// reads only, and remote state sync is skipped.
func (p *CloudflareProvider) EnableDryRun() {
	if p.readOnly == nil {
		p.readOnly = newReadOnlyTransport()
	}
}

// DryRun reports whether EnableDryRun was called.
func (p *CloudflareProvider) DryRun() bool {
	return p.readOnly != nil
}

// RefusedWrites lists the write requests the dry-run guard refused. Any
// entry is a code path that forgot it was a dry run: nothing was sent.
func (p *CloudflareProvider) RefusedWrites() []string {
	if p.readOnly == nil {
		return nil
	}

	return p.readOnly.Refused()
}

// httpClient returns an HTTP client with timeout that, on a dry-run
// provider, goes through the read-only transport.
func (p *CloudflareProvider) httpClient(timeout time.Duration) *http.Client {
	client := &http.Client{Timeout: timeout}
	if p.readOnly != nil {
		client.Transport = p.readOnly
	}

	return client
}

// sdkClientOptions are the options every Cloudflare SDK client of p gets
// on top of extra: on a dry run, the read-only HTTP client.
func (p *CloudflareProvider) sdkClientOptions(extra ...option.RequestOption) []option.RequestOption {
	if p.readOnly == nil {
		return extra
	}

	return append(slices.Clone(extra), option.WithHTTPClient(p.httpClient(0)))
}

// guardR2 returns client, or on a dry run a copy of it whose requests go
// through the read-only transport. Nil stays nil.
func (p *CloudflareProvider) guardR2(client *s3.Client) *s3.Client {
	if client == nil || p.readOnly == nil {
		return client
	}

	opts := client.Options()
	opts.HTTPClient = p.httpClient(0)

	return s3.New(opts)
}
