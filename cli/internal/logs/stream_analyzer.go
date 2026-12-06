package logs

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	// streamReadBufferSize is the read buffer for StreamCFEntries (1 MB).
	streamReadBufferSize = 1 << 20
	// maxMessagesPerRequest caps the distinct messages kept per merged request.
	maxMessagesPerRequest = 16
	// sampleRoutesPerGroup is how many routes an IssueGroup lists before "+N more".
	sampleRoutesPerGroup = 5
	// minuteKeyLen is the length of an RFC 3339 timestamp truncated to the minute
	// ("2006-01-02T15:04").
	minuteKeyLen = 16
	// unknownLabel stands in for a missing route or country in rankings.
	unknownLabel = "(unknown)"
)

// errArrayStart is returned when a JSON array export does not begin with '['.
var errArrayStart = errors.New("expected '[' array start")

// errUnterminatedArray is returned for an array export that ends before its
// first entry and has no closing ']'.
var errUnterminatedArray = errors.New("array export ends before its first entry")

// FlexTimestamp parses either an ISO-8601 string or a Unix-millisecond integer/float.
type FlexTimestamp string

// UnmarshalJSON accepts a JSON string (kept verbatim), a Unix-millisecond
// number (converted to RFC 3339 UTC), or null/non-positive (empty).
func (f *FlexTimestamp) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*f = ""

		return nil
	}

	if trimmed[0] == '"' {
		var text string

		err := json.Unmarshal(trimmed, &text)
		if err != nil {
			return fmt.Errorf("decode timestamp string: %w", err)
		}

		*f = FlexTimestamp(text)

		return nil
	}

	var millis float64

	err := json.Unmarshal(trimmed, &millis)
	if err != nil {
		return fmt.Errorf("decode timestamp milliseconds: %w", err)
	}

	if millis <= 0 {
		*f = ""

		return nil
	}

	*f = FlexTimestamp(time.UnixMilli(int64(millis)).UTC().Format(time.RFC3339Nano))

	return nil
}

// CFExportEntry is the minimal shape of a Cloudflare Workers Observability event.
// Unknown fields are skipped during streaming decode.
type CFExportEntry struct {
	Source    CFExportSource   `json:"source"`
	Timestamp FlexTimestamp    `json:"timestamp"`
	Workers   CFExportWorkers  `json:"$workers"`
	Metadata  CFExportMetadata `json:"$metadata"`
}

// CFExportSource is the "source" object of an exported event: the log level and
// the message the Worker logged.
type CFExportSource struct {
	Level   string `json:"level"`
	Message any    `json:"message"`
}

// MessageString converts Source.Message (string, array, or object) into a string.
func (s CFExportSource) MessageString() string {
	switch msg := s.Message.(type) {
	case nil:
		return ""
	case string:
		return msg
	case []any:
		parts := make([]string, 0, len(msg))
		for _, item := range msg {
			parts = append(parts, fmt.Sprint(item))
		}

		return strings.Join(parts, " ")
	default:
		raw, err := json.Marshal(msg)
		if err == nil {
			return string(raw)
		}

		return fmt.Sprint(msg)
	}
}

// CFScriptVersion identifies the deployed Worker version that served a request.
type CFScriptVersion struct {
	ID string `json:"id"`
}

// CFExportWorkers is the "$workers" object of an exported event.
type CFExportWorkers struct {
	Event         CFExportWorkersEvent `json:"event"`
	ScriptName    string               `json:"scriptName"`
	ScriptVersion CFScriptVersion      `json:"scriptVersion"`
	Outcome       string               `json:"outcome"`
	WallTimeMs    float64              `json:"wallTimeMs"`
	CPUTimeMs     float64              `json:"cpuTimeMs"`
}

// CFRequestCF holds the Cloudflare edge properties of a request.
type CFRequestCF struct {
	Colo    string `json:"colo"`
	Country string `json:"country"`
	ASN     int    `json:"asn"`
}

// CFExportRequest is the incoming request of a Worker invocation.
type CFExportRequest struct {
	URL     string            `json:"url"`
	Path    string            `json:"path"`
	Method  string            `json:"method"`
	Headers map[string]string `json:"headers"`
	CF      CFRequestCF       `json:"cf"`
}

// CFExportResponse is the response a Worker invocation returned.
type CFExportResponse struct {
	Status int `json:"status"`
}

// CFExportWorkersEvent is the request/response pair of a Worker invocation.
type CFExportWorkersEvent struct {
	Request  CFExportRequest  `json:"request"`
	Response CFExportResponse `json:"response"`
}

// CFExportMetadata is the "$metadata" object of an exported event.
type CFExportMetadata struct {
	ID        string `json:"id"`
	RequestID string `json:"requestId"`
	RayID     string `json:"rayId"`
	TraceID   string `json:"traceId"`
	Level     string `json:"level"`
	Error     string `json:"error"`
	Message   string `json:"message"`
	Trigger   string `json:"trigger"`
	Service   string `json:"service"`
}

// ErrRecord is the compact, merged, classified representation of one failing request.
type ErrRecord struct {
	TS              string  `json:"ts"`
	RequestID       string  `json:"requestId"`
	RayID           string  `json:"rayId"`
	Method          string  `json:"method,omitempty"`
	URL             string  `json:"url"`
	Path            string  `json:"path"`
	Status          int     `json:"status"`
	Outcome         string  `json:"outcome,omitempty"`
	SegmentPrefetch string  `json:"segmentPrefetch,omitempty"`
	Colo            string  `json:"colo,omitempty"`
	Country         string  `json:"country,omitempty"`
	ASN             int     `json:"asn,omitempty"`
	ScriptVer       string  `json:"scriptVersion,omitempty"`
	Owner           Owner   `json:"owner"`
	Code            string  `json:"code"`
	Summary         string  `json:"summary"`
	Hint            string  `json:"hint"`
	Message         string  `json:"message"`
	WallTimeMs      float64 `json:"wallTimeMs,omitempty"`
	CPUTimeMs       float64 `json:"cpuTimeMs,omitempty"`
}

// CountItem holds a label and occurrence count for ranking tables.
type CountItem struct {
	Key   string `json:"key"`
	Count int    `json:"count"`
}

// IssueGroup aggregates distinct failing requests sharing the same (Owner, Code).
type IssueGroup struct {
	Owner        Owner    `json:"owner"`
	Code         string   `json:"code"`
	Summary      string   `json:"summary"`
	Hint         string   `json:"hint"`
	Count        int      `json:"count"`
	SampleRoutes []string `json:"sampleRoutes"`
	ExtraRoutes  int      `json:"extraRoutes,omitempty"`
	SampleDetail string   `json:"sampleDetail,omitempty"`
}

// AnalysisReport summarizes a log stream or exported log file.
type AnalysisReport struct {
	TotalRawEvents   int           `json:"totalRawEvents"`
	DistinctRequests int           `json:"distinctRequests"`
	Truncated        bool          `json:"truncated,omitempty"`
	ByOwner          map[Owner]int `json:"byOwner"`
	Groups           []IssueGroup  `json:"groups"`
	TopPathStatus    []CountItem   `json:"topPathStatus"`
	TopCountries     []CountItem   `json:"topCountries"`
	ByMinute         []CountItem   `json:"byMinute"`
	Records          []ErrRecord   `json:"records,omitempty"`
}

// AnalyzeOptions configures streaming filtering and optional NDJSON output.
type AnalyzeOptions struct {
	RouteFilter     string
	OwnerFilter     Owner
	AllLevels       bool
	RawNDJSONOut    io.Writer
	MergedNDJSONOut io.Writer
}

// StreamCFEntries streams a JSON array ([...]) or NDJSON stream of Cloudflare log objects
// in constant memory, tolerating a truncated tail cleanly.
func StreamCFEntries(reader io.Reader, handle func(CFExportEntry) error) (bool, error) {
	buffered := bufio.NewReaderSize(reader, streamReadBufferSize)

	firstByte, err := peekFirstNonSpace(buffered)
	if err != nil {
		if errors.Is(err, io.EOF) {
			return false, nil
		}

		return false, err
	}

	stream := &cfEntryStream{dec: json.NewDecoder(buffered), handle: handle, decodedAny: false}
	if firstByte == '[' {
		return stream.readArray()
	}

	return stream.readNDJSON()
}

// cfEntryStream decodes CFExportEntry values and remembers whether any entry
// decoded, which decides if a later syntax error counts as a truncated tail.
type cfEntryStream struct {
	dec        *json.Decoder
	handle     func(CFExportEntry) error
	decodedAny bool
}

// readArray consumes a JSON array export.
func (s *cfEntryStream) readArray() (bool, error) {
	tok, err := s.dec.Token()
	if err != nil {
		return s.classifyDecodeErr(err, "read array start")
	}

	delim, ok := tok.(json.Delim)
	if !ok || delim != '[' {
		return false, fmt.Errorf("%w, got %v", errArrayStart, tok)
	}

	for s.dec.More() {
		var entry CFExportEntry

		decodeErr := s.dec.Decode(&entry)
		if decodeErr != nil {
			return s.classifyDecodeErr(decodeErr, "decode log entry")
		}

		emitErr := s.emit(&entry)
		if emitErr != nil {
			return false, emitErr
		}
	}

	return s.readArrayEnd()
}

// readArrayEnd consumes the closing ']'. A missing bracket after at least one
// entry is a truncated tail. Before any entry it is an error: "[" alone is
// not an export. Go 1.27's Decoder.More reports true at EOF inside an array,
// so Decode catches that case first; Go 1.26 reports false and lands here.
func (s *cfEntryStream) readArrayEnd() (bool, error) {
	_, err := s.dec.Token()
	if err == nil {
		return false, nil
	}

	if !s.decodedAny {
		return false, fmt.Errorf("read array end: %w: %w", errUnterminatedArray, err)
	}

	return s.classifyDecodeErr(err, "read array end")
}

// readNDJSON consumes line-delimited JSON objects until a clean EOF.
func (s *cfEntryStream) readNDJSON() (bool, error) {
	for {
		var entry CFExportEntry

		err := s.dec.Decode(&entry)
		if errors.Is(err, io.EOF) {
			return false, nil
		}

		if err != nil {
			return s.classifyDecodeErr(err, "decode log entry")
		}

		err = s.emit(&entry)
		if err != nil {
			return false, err
		}
	}
}

// emit marks an entry as decoded and passes it to the handler. Handler errors
// are returned unwrapped so callers can match their own sentinels.
func (s *cfEntryStream) emit(entry *CFExportEntry) error {
	s.decodedAny = true

	if s.handle == nil {
		return nil
	}

	return s.handle(*entry)
}

// classifyDecodeErr turns a truncated-tail error into (true, nil) and wraps
// anything else with what was being read.
func (s *cfEntryStream) classifyDecodeErr(err error, what string) (bool, error) {
	if s.isTruncated(err) {
		return true, nil
	}

	return false, fmt.Errorf("%s: %w", what, err)
}

// isTruncated reports whether err means the input ended mid-JSON. Before any
// entry has decoded only EOF counts; afterwards a syntax error does too.
func (s *cfEntryStream) isTruncated(err error) bool {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}

	if !s.decodedAny {
		return false
	}

	_, isSyntax := errors.AsType[*json.SyntaxError](err)

	return isSyntax
}

func peekFirstNonSpace(reader *bufio.Reader) (byte, error) {
	for {
		next, err := reader.ReadByte()
		if err != nil {
			return 0, fmt.Errorf("read log stream: %w", err)
		}

		switch next {
		case ' ', '\t', '\r', '\n':
			continue
		default:
			err = reader.UnreadByte()
			if err != nil {
				return 0, fmt.Errorf("unread log stream byte: %w", err)
			}

			return next, nil
		}
	}
}

type pendingRequest struct {
	rec      ErrRecord
	headers  map[string]string
	messages []string
	seenMsg  map[string]struct{}
}

// addMessage records msg once, up to maxMessagesPerRequest distinct messages.
func (p *pendingRequest) addMessage(msg string) {
	if msg == "" || len(p.messages) >= maxMessagesPerRequest {
		return
	}

	if _, seen := p.seenMsg[msg]; seen {
		return
	}

	p.seenMsg[msg] = struct{}{}
	p.messages = append(p.messages, msg)
}

// ndjsonSink encodes records to an optional writer and keeps the first error;
// once a write fails, later records are skipped.
type ndjsonSink struct {
	enc *json.Encoder
	err error
}

func newNDJSONSink(out io.Writer) *ndjsonSink {
	if out == nil {
		return nil
	}

	return &ndjsonSink{enc: json.NewEncoder(out), err: nil}
}

func (s *ndjsonSink) write(rec *ErrRecord) {
	if s == nil || s.err != nil {
		return
	}

	err := s.enc.Encode(rec)
	if err != nil {
		s.err = fmt.Errorf("write NDJSON record: %w", err)
	}
}

func (s *ndjsonSink) failure() error {
	if s == nil {
		return nil
	}

	return s.err
}

// StreamCollector merges multi-fragment Cloudflare log events by requestId and produces an AnalysisReport.
type StreamCollector struct {
	opts           AnalyzeOptions
	totalRawEvents int
	truncated      bool
	syntheticSeq   int
	order          []string
	byID           map[string]*pendingRequest
	rawOut         *ndjsonSink
	mergedOut      *ndjsonSink
}

// NewStreamCollector constructs a StreamCollector with the provided AnalyzeOptions.
func NewStreamCollector(opts AnalyzeOptions) *StreamCollector {
	return &StreamCollector{
		opts:           opts,
		totalRawEvents: 0,
		truncated:      false,
		syntheticSeq:   0,
		order:          nil,
		byID:           make(map[string]*pendingRequest),
		rawOut:         newNDJSONSink(opts.RawNDJSONOut),
		mergedOut:      newNDJSONSink(opts.MergedNDJSONOut),
	}
}

// SetTruncated marks whether the underlying input stream terminated mid-JSON.
func (c *StreamCollector) SetTruncated(t bool) {
	c.truncated = t
}

// Err returns the first error writing RawNDJSONOut or MergedNDJSONOut, if any.
func (c *StreamCollector) Err() error {
	return errors.Join(c.rawOut.failure(), c.mergedOut.failure())
}

// Add ingests a single CFExportEntry into the collector. The entry is only
// read; nothing keeps a reference to it after Add returns.
func (c *StreamCollector) Add(e *CFExportEntry) {
	c.ingest(e)
}

// Finalize classifies all merged requests, applies filters, emits MergedNDJSONOut, and returns the report.
func (c *StreamCollector) Finalize() *AnalysisReport {
	builder := newReportBuilder(c.totalRawEvents, c.truncated)

	for _, id := range c.order {
		rec, diag, ok := c.classifyPending(c.byID[id])
		if !ok {
			continue
		}

		c.mergedOut.write(&rec)
		builder.add(&rec, &diag)
	}

	return builder.build()
}

func (c *StreamCollector) ingest(entry *CFExportEntry) {
	if !c.opts.AllLevels && !isErrorEntry(entry) {
		return
	}

	c.totalRawEvents++

	reqID := c.requestID(entry)
	msg := firstNonEmpty(entry.Source.MessageString(), entry.Metadata.Error, entry.Metadata.Message)

	if c.rawOut != nil {
		flat := newErrRecord(entry, reqID)
		flat.Message = msg
		c.rawOut.write(&flat)
	}

	pending, exists := c.byID[reqID]
	if exists {
		mergePending(pending, entry, reqID)
	} else {
		pending = newPendingRequest(entry, reqID)
		c.byID[reqID] = pending
		c.order = append(c.order, reqID)
	}

	pending.addMessage(msg)
}

// requestID returns the entry's request id, or a synthetic "_anon_N" id so
// entries without one are still reported individually.
func (c *StreamCollector) requestID(entry *CFExportEntry) string {
	reqID := firstNonEmpty(entry.Metadata.RequestID, entry.Workers.RequestIDCompat())
	if reqID != "" {
		return reqID
	}

	c.syntheticSeq++

	return "_anon_" + strconv.Itoa(c.syntheticSeq)
}

// classifyPending resolves one merged request into a classified record. It
// returns false when the route or owner filter excludes the request.
func (c *StreamCollector) classifyPending(pending *pendingRequest) (ErrRecord, Diagnosis, bool) {
	rec := pending.rec

	if rec.Path == "" && rec.URL != "" {
		rec.Path = extractPathFromURL(rec.URL)
	}

	if !c.matchesRoute(&rec) {
		return rec, Diagnosis{Owner: "", Code: "", Summary: "", Hint: ""}, false
	}

	deduped := DedupeMessages(pending.messages)
	diag := Classify(&Signal{
		Method:     rec.Method,
		Path:       rec.Path,
		URL:        rec.URL,
		Status:     rec.Status,
		Outcome:    rec.Outcome,
		Headers:    pending.headers,
		Messages:   deduped,
		Exceptions: nil,
	})

	if c.opts.OwnerFilter != "" && diag.Owner != c.opts.OwnerFilter {
		return rec, diag, false
	}

	rec.Owner = diag.Owner
	rec.Code = diag.Code
	rec.Summary = diag.Summary
	rec.Hint = diag.Hint

	rec.Message = BestDetail(deduped)
	if rec.Message == "" && len(deduped) > 0 {
		rec.Message = deduped[0]
	}

	return rec, diag, true
}

func (c *StreamCollector) matchesRoute(rec *ErrRecord) bool {
	filter := c.opts.RouteFilter
	if filter == "" {
		return true
	}

	return strings.Contains(rec.URL, filter) || strings.Contains(rec.Path, filter)
}

// RequestIDCompat returns an empty string (Workers metadata requestId lives under $metadata.requestId in exports).
func (*CFExportWorkers) RequestIDCompat() string {
	return ""
}

// newErrRecord builds the request fields of an ErrRecord from one entry; the
// classification fields and Message are left empty.
func newErrRecord(entry *CFExportEntry, reqID string) ErrRecord {
	req := &entry.Workers.Event.Request

	return ErrRecord{
		TS:              string(entry.Timestamp),
		RequestID:       reqID,
		RayID:           entry.Metadata.RayID,
		Method:          req.Method,
		URL:             req.URL,
		Path:            req.Path,
		Status:          entry.Workers.Event.Response.Status,
		Outcome:         entry.Workers.Outcome,
		SegmentPrefetch: headerLookup(req.Headers, nextRouterSegmentPrefetch),
		Colo:            req.CF.Colo,
		Country:         req.CF.Country,
		ASN:             req.CF.ASN,
		ScriptVer:       entry.Workers.ScriptVersion.ID,
		Owner:           "",
		Code:            "",
		Summary:         "",
		Hint:            "",
		Message:         "",
		WallTimeMs:      entry.Workers.WallTimeMs,
		CPUTimeMs:       entry.Workers.CPUTimeMs,
	}
}

func newPendingRequest(entry *CFExportEntry, reqID string) *pendingRequest {
	return &pendingRequest{
		rec:      newErrRecord(entry, reqID),
		headers:  copyHeaders(entry.Workers.Event.Request.Headers),
		messages: nil,
		seenMsg:  make(map[string]struct{}),
	}
}

// mergePending fills fields the pending request is still missing from a later
// fragment of the same request, and adds headers it has not seen yet.
func mergePending(pending *pendingRequest, entry *CFExportEntry, reqID string) {
	incoming := newErrRecord(entry, reqID)
	fillMissingFields(&pending.rec, &incoming)
	pending.headers = mergeMissingHeaders(pending.headers, entry.Workers.Event.Request.Headers)
}

// fillMissingFields copies each request field of src into dst when dst's is
// still zero. ScriptVer is deliberately not merged: the first fragment's value
// (possibly empty) is kept, as before this was refactored.
func fillMissingFields(dst, src *ErrRecord) {
	fillIfZero(&dst.TS, src.TS)
	fillIfZero(&dst.RayID, src.RayID)
	fillIfZero(&dst.URL, src.URL)
	fillIfZero(&dst.Path, src.Path)
	fillIfZero(&dst.Method, src.Method)
	fillIfZero(&dst.Status, src.Status)
	fillIfZero(&dst.Outcome, src.Outcome)
	fillIfZero(&dst.Colo, src.Colo)
	fillIfZero(&dst.Country, src.Country)
	fillIfZero(&dst.ASN, src.ASN)
	fillIfZero(&dst.WallTimeMs, src.WallTimeMs)
	fillIfZero(&dst.CPUTimeMs, src.CPUTimeMs)
	fillIfZero(&dst.SegmentPrefetch, src.SegmentPrefetch)
}

// fillIfZero sets *dst to src when *dst is the zero value.
func fillIfZero[T comparable](dst *T, src T) {
	var zero T
	if *dst == zero {
		*dst = src
	}
}

// mergeMissingHeaders adds the src headers dst does not already have,
// allocating dst when needed.
func mergeMissingHeaders(dst, src map[string]string) map[string]string {
	if len(src) == 0 {
		return dst
	}

	if dst == nil {
		dst = make(map[string]string, len(src))
	}

	for key, value := range src {
		if _, ok := dst[key]; !ok {
			dst[key] = value
		}
	}

	return dst
}

func isErrorEntry(entry *CFExportEntry) bool {
	lvl := strings.ToLower(firstNonEmpty(entry.Source.Level, entry.Metadata.Level))
	if lvl == "error" || lvl == "fatal" {
		return true
	}

	if entry.Workers.Event.Response.Status >= statusClientErrorMin {
		return true
	}

	if entry.Workers.Outcome != "" && entry.Workers.Outcome != "ok" {
		return true
	}

	return entry.Metadata.Error != ""
}

// groupAcc accumulates one IssueGroup and the routes it was seen on.
type groupAcc struct {
	group      IssueGroup
	routeCount map[string]int
}

// reportBuilder accumulates classified records into an AnalysisReport.
type reportBuilder struct {
	rep        *AnalysisReport
	groups     map[string]*groupAcc
	pathStatus map[string]int
	countries  map[string]int
	minutes    map[string]int
}

func newReportBuilder(totalRawEvents int, truncated bool) *reportBuilder {
	return &reportBuilder{
		rep: &AnalysisReport{
			TotalRawEvents:   totalRawEvents,
			DistinctRequests: 0,
			Truncated:        truncated,
			ByOwner:          make(map[Owner]int),
			Groups:           nil,
			TopPathStatus:    nil,
			TopCountries:     nil,
			ByMinute:         nil,
			Records:          nil,
		},
		groups:     make(map[string]*groupAcc),
		pathStatus: make(map[string]int),
		countries:  make(map[string]int),
		minutes:    make(map[string]int),
	}
}

func (b *reportBuilder) add(rec *ErrRecord, diag *Diagnosis) {
	b.rep.Records = append(b.rep.Records, *rec)
	b.rep.DistinctRequests++
	b.rep.ByOwner[diag.Owner]++

	routeLabel := firstNonEmpty(rec.Path, rec.URL, unknownLabel)
	b.groupFor(diag, rec.Message).addRoute(routeLabel, rec.Message)

	b.pathStatus[fmt.Sprintf("%s %d", routeLabel, rec.Status)]++
	b.countries[firstNonEmpty(rec.Country, unknownLabel)]++

	if len(rec.TS) >= minuteKeyLen {
		b.minutes[rec.TS[:minuteKeyLen]]++
	}
}

// groupFor returns the accumulator for diag's (Owner, Code), creating it with
// sampleDetail as its first detail line.
func (b *reportBuilder) groupFor(diag *Diagnosis, sampleDetail string) *groupAcc {
	key := string(diag.Owner) + "|" + diag.Code

	acc, ok := b.groups[key]
	if ok {
		return acc
	}

	acc = &groupAcc{
		group: IssueGroup{
			Owner:        diag.Owner,
			Code:         diag.Code,
			Summary:      diag.Summary,
			Hint:         diag.Hint,
			Count:        0,
			SampleRoutes: nil,
			ExtraRoutes:  0,
			SampleDetail: sampleDetail,
		},
		routeCount: make(map[string]int),
	}
	b.groups[key] = acc

	return acc
}

func (b *reportBuilder) build() *AnalysisReport {
	for _, acc := range b.groups {
		b.rep.Groups = append(b.rep.Groups, acc.finish())
	}

	slices.SortFunc(b.rep.Groups, func(left, right IssueGroup) int {
		return cmp.Or(cmp.Compare(right.Count, left.Count), cmp.Compare(left.Code, right.Code))
	})

	b.rep.TopPathStatus = rankCounts(b.pathStatus, 0)
	b.rep.TopCountries = rankCounts(b.countries, 0)
	b.rep.ByMinute = rankMinutesChrono(b.minutes)

	return b.rep
}

func (g *groupAcc) addRoute(routeLabel, detail string) {
	g.group.Count++
	if g.group.SampleDetail == "" && detail != "" {
		g.group.SampleDetail = detail
	}

	g.routeCount[routeLabel]++
}

// finish fills SampleRoutes (most frequent first) and ExtraRoutes.
func (g *groupAcc) finish() IssueGroup {
	routes := rankCounts(g.routeCount, sampleRoutesPerGroup)

	sample := make([]string, len(routes))
	for i, route := range routes {
		sample[i] = route.Key
	}

	g.group.SampleRoutes = sample
	if len(g.routeCount) > len(routes) {
		g.group.ExtraRoutes = len(g.routeCount) - len(routes)
	}

	return g.group
}

// AnalyzeReader streams JSON/NDJSON Cloudflare logs from r and returns an AnalysisReport.
// It fails if writing RawNDJSONOut or MergedNDJSONOut fails.
func AnalyzeReader(reader io.Reader, opts AnalyzeOptions) (*AnalysisReport, error) {
	col := NewStreamCollector(opts)

	truncated, err := StreamCFEntries(reader, func(e CFExportEntry) error {
		col.Add(&e)

		return nil
	})
	if err != nil {
		return nil, err
	}

	col.SetTruncated(truncated)
	rep := col.Finalize()

	err = col.Err()
	if err != nil {
		return nil, err
	}

	return rep, nil
}

// AnalyzeFile opens path and analyzes it in constant streaming memory.
func AnalyzeFile(path string, opts AnalyzeOptions) (rep *AnalysisReport, err error) {
	file, err := os.Open(path) // #nosec G304 — user-requested log file path
	if err != nil {
		return nil, fmt.Errorf("open log file: %w", err)
	}

	defer func() {
		closeErr := file.Close()
		if closeErr != nil && err == nil {
			err = fmt.Errorf("close log file: %w", closeErr)
			rep = nil
		}
	}()

	return AnalyzeReader(file, opts)
}

func rankCounts(counts map[string]int, limit int) []CountItem {
	out := make([]CountItem, 0, len(counts))
	for key, count := range counts {
		out = append(out, CountItem{Key: key, Count: count})
	}

	slices.SortFunc(out, func(left, right CountItem) int {
		return cmp.Or(cmp.Compare(right.Count, left.Count), cmp.Compare(left.Key, right.Key))
	})

	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}

	return out
}

func rankMinutesChrono(counts map[string]int) []CountItem {
	out := make([]CountItem, 0, len(counts))
	for key, count := range counts {
		out = append(out, CountItem{Key: key, Count: count})
	}

	slices.SortFunc(out, func(left, right CountItem) int {
		return cmp.Compare(left.Key, right.Key)
	})

	return out
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}

	return ""
}

func headerLookup(headers map[string]string, name string) string {
	if len(headers) == 0 {
		return ""
	}

	if v, ok := headers[name]; ok {
		return v
	}

	want := strings.ToLower(name)
	for k, v := range headers {
		if strings.EqualFold(k, want) {
			return v
		}
	}

	return ""
}

func copyHeaders(headers map[string]string) map[string]string {
	if len(headers) == 0 {
		return nil
	}

	cp := make(map[string]string, len(headers))
	maps.Copy(cp, headers)

	return cp
}

func extractPathFromURL(raw string) string {
	if _, rest, hasScheme := strings.Cut(raw, "://"); hasScheme {
		slash := strings.IndexByte(rest, '/')
		if slash < 0 {
			return "/"
		}

		raw = rest[slash:]
	}

	before, _, _ := strings.Cut(raw, "?")

	return before
}
