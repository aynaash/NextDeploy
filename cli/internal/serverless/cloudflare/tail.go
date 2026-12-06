package cloudflare

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/cloudflare/cloudflare-go/v6"
	"github.com/cloudflare/cloudflare-go/v6/workers"
	"github.com/gorilla/websocket"

	"github.com/aynaash/nextdeploy/v2/cli/internal/logs"
	"github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/palette"
)

const (
	// tailReconnectDelay is the pause before re-opening a dropped tail session.
	tailReconnectDelay = 2 * time.Second
	// tailDeleteTimeout bounds the best-effort delete of a finished session.
	tailDeleteTimeout = 5 * time.Second
	// tailHandshakeTimeout bounds the WebSocket upgrade.
	tailHandshakeTimeout = 15 * time.Second
	// tailSubprotocol is the WebSocket subprotocol Cloudflare's tail speaks.
	tailSubprotocol = "trace-v1"

	tailDefaultMethod   = "GET"
	tailDefaultPath     = "/"
	tailOutcomeOK       = "ok"
	tailDetailIndent    = "       "
	tailPlainLogColor   = "\033[37m"
	tailPlainResetColor = "\033[0m"
	tailLevelWarn       = "warn"
	tailLevelError      = "error"
	tailLevelFatal      = "fatal"
	tailSegmentPrefetch = "next-router-segment-prefetch"
)

// CFTailMessage represents the JSON payload pushed by Cloudflare's Tail WebSocket.
type CFTailMessage struct {
	Outcome          string             `json:"outcome"`
	ScriptName       string             `json:"scriptName"`
	EventTimestampMs int64              `json:"eventTimestampMs"`
	EventType        string             `json:"eventType"`
	Logs             []CFTailLogEntry   `json:"logs"`
	Exceptions       []CFTailException  `json:"exceptions"`
	Event            *CFTailEventDetail `json:"event"`
	CPUTimeMs        float64            `json:"cpuTimeMs"`
	WallTimeMs       float64            `json:"wallTimeMs"`
}

type CFTailLogEntry struct {
	Timestamp int64  `json:"timestamp"`
	Level     string `json:"level"`
	Message   any    `json:"message"`
}

type CFTailException struct {
	Name      string `json:"name"`
	Message   string `json:"message"`
	Timestamp int64  `json:"timestamp"`
}

type CFTailEventDetail struct {
	Request  *CFTailRequest  `json:"request"`
	Response *CFTailResponse `json:"response"`
}

type CFTailRequest struct {
	URL     string            `json:"url"`
	Method  string            `json:"method"`
	Headers map[string]string `json:"headers"`
}

type CFTailResponse struct {
	Status int `json:"status"`
}

// TailOptions configures filtering, fault-ownership formatting, and NDJSON export during live tailing.
type TailOptions struct {
	RouteFilter string
	ErrorsOnly  bool
	OwnerFilter logs.Owner
	Raw         bool
	QuietAssets bool
	NDJSONOut   io.Writer
}

// TailLogs streams live logs from a Cloudflare Worker using Cloudflare's Tail WebSocket API natively.
// Automatically reconnects on connection drops or session expiration without requiring external tools like Wrangler.
func (p *CloudflareProvider) TailLogs(
	ctx context.Context, cfg *config.NextDeployConfig, routeFilter string, out io.Writer,
) error {
	return p.TailLogsWithOptions(ctx, cfg, TailOptions{
		RouteFilter: routeFilter,
		ErrorsOnly:  false,
		OwnerFilter: "",
		Raw:         false,
		QuietAssets: true,
		NDJSONOut:   nil,
	}, out)
}

// TailLogsWithOptions streams live logs from a Cloudflare Worker with fault-ownership classification and filtering.
func (p *CloudflareProvider) TailLogsWithOptions(
	ctx context.Context, cfg *config.NextDeployConfig, opts TailOptions, out io.Writer,
) error {
	return p.tailWithReconnect(ctx, p.getWorkerName(cfg), opts, out, tailReconnectDelay)
}

// errTailNotConnected marks a tail session that failed before its WebSocket
// connected.
var errTailNotConnected = errors.New("tail did not connect")

// tailWithReconnect runs tail sessions back to back until ctx is canceled,
// waiting delay after a session fails. Cancellation is a clean stop, so it
// returns nil. If the first attempt never connects, it returns that error
// (wrapping errTailNotConnected) instead of retrying.
func (p *CloudflareProvider) tailWithReconnect(
	ctx context.Context, workerName string, opts TailOptions, out io.Writer, delay time.Duration,
) error {
	connected := false

	for !tailContextDone(ctx) {
		err := p.runTailSession(ctx, workerName, opts, out)
		if tailContextDone(ctx) {
			return nil
		}

		if err == nil {
			connected = true

			continue
		}

		if !errors.Is(err, errTailNotConnected) {
			connected = true
		} else if !connected {
			// Never connected: a bad token, unknown worker or missing tail
			// permission won't fix itself. Return so the caller can fall
			// back (logs uses wrangler) instead of retrying forever.
			return err
		}

		p.log.Warn("Tail connection closed (%v). Reconnecting in %s...", err, delay)

		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil
		}
	}

	return nil
}

// tailContextDone reports whether ctx has been canceled or has expired.
func tailContextDone(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return true
	default:
		return false
	}
}

func (p *CloudflareProvider) runTailSession(
	ctx context.Context, workerName string, opts TailOptions, out io.Writer,
) error {
	p.log.Info("Creating native Cloudflare Workers tail session for %s...", workerName)

	tail, err := p.cf.Workers.Scripts.Tail.New(ctx, workerName, workers.ScriptTailNewParams{
		AccountID: cloudflare.F(p.accountID),
		Body:      map[string]any{},
	})
	if err != nil {
		return fmt.Errorf("%w: failed to create tail session: %w", errTailNotConnected, err)
	}

	defer p.deleteTailSession(ctx, workerName, tail.ID)

	conn, err := p.dialTailWebSocket(ctx, tail.URL)
	if err != nil {
		return fmt.Errorf("%w: %w", errTailNotConnected, err)
	}

	defer p.closeTailConn(conn)

	p.log.Success("Connected to %s. Streaming live logs (Ctrl+C to stop)...", workerName)

	// Stop the reader on Ctrl+C. sessionDone lets the goroutine exit when the
	// session ends for any other reason, instead of lingering until ctx ends.
	sessionDone := make(chan struct{})
	defer close(sessionDone)

	go p.closeTailConnOnCancel(ctx, sessionDone, conn)

	return p.readTailMessages(ctx, conn, opts, out)
}

// deleteTailSession removes the server-side tail session. It runs after ctx
// may already be canceled, so it uses a detached context with its own
// timeout. Failure only leaves a session that expires on its own.
func (p *CloudflareProvider) deleteTailSession(ctx context.Context, workerName, tailID string) {
	delCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tailDeleteTimeout)
	defer cancel()

	_, err := p.cf.Workers.Scripts.Tail.Delete(delCtx, workerName, tailID, workers.ScriptTailDeleteParams{
		AccountID: cloudflare.F(p.accountID),
	})
	if err != nil {
		p.log.Debug("Could not delete tail session %s: %v", tailID, err)
	}
}

// dialTailWebSocket opens the tail WebSocket at tailURL.
func (p *CloudflareProvider) dialTailWebSocket(ctx context.Context, tailURL string) (*websocket.Conn, error) {
	dialer := websocket.Dialer{
		Subprotocols:     []string{tailSubprotocol},
		HandshakeTimeout: tailHandshakeTimeout,
	}

	conn, resp, err := dialer.DialContext(ctx, tailWebSocketURL(tailURL), tailDialHeader(p.apiToken))
	if resp != nil && resp.Body != nil {
		bodyCloseErr := resp.Body.Close()
		if bodyCloseErr != nil {
			p.log.Debug("Could not close tail handshake response: %v", bodyCloseErr)
		}
	}

	if err != nil {
		if resp != nil {
			return nil, fmt.Errorf("websocket handshake failed (%d %s): %w", resp.StatusCode, resp.Status, err)
		}

		return nil, fmt.Errorf("failed to connect to tail websocket: %w", err)
	}

	return conn, nil
}

// tailWebSocketURL turns the http(s) URL Cloudflare returns into ws(s).
func tailWebSocketURL(raw string) string {
	if after, ok := strings.CutPrefix(raw, "https://"); ok {
		return "wss://" + after
	}

	if after, ok := strings.CutPrefix(raw, "http://"); ok {
		return "ws://" + after
	}

	return raw
}

// tailDialHeader authenticates the WebSocket upgrade with the API token.
func tailDialHeader(apiToken string) http.Header {
	header := http.Header{}
	if apiToken != "" {
		header.Set("Authorization", "Bearer "+apiToken)
	}

	return header
}

// tailConnCloser is the part of *websocket.Conn used to end a session.
type tailConnCloser interface {
	WriteMessage(messageType int, data []byte) error
	Close() error
}

// closeTailConn closes conn when the session ends. The cancel goroutine may
// have closed it already, so a second close's error is only logged at debug.
func (p *CloudflareProvider) closeTailConn(conn tailConnCloser) {
	err := conn.Close()
	if err != nil {
		p.log.Debug("Tail websocket close: %v", err)
	}
}

// closeTailConnOnCancel sends a close frame and closes conn when ctx is
// canceled, which unblocks the pending ReadMessage. It returns without
// touching conn once sessionDone is closed.
func (p *CloudflareProvider) closeTailConnOnCancel(
	ctx context.Context, sessionDone <-chan struct{}, conn tailConnCloser,
) {
	select {
	case <-sessionDone:
		return
	case <-ctx.Done():
	}

	closeFrame := websocket.FormatCloseMessage(websocket.CloseNormalClosure, "bye")
	writeErr := conn.WriteMessage(websocket.CloseMessage, closeFrame)

	err := errors.Join(writeErr, conn.Close())
	if err != nil {
		p.log.Debug("Tail websocket shutdown: %v", err)
	}
}

// tailMessageReader is the part of *websocket.Conn the read loop uses.
type tailMessageReader interface {
	ReadMessage() (messageType int, data []byte, err error)
}

// readTailMessages prints every tail event until the connection fails. A
// failure caused by cancellation is a clean stop and returns nil. Frames that
// are not tail events are skipped.
func (p *CloudflareProvider) readTailMessages(
	ctx context.Context, conn tailMessageReader, opts TailOptions, out io.Writer,
) error {
	for {
		_, msgBytes, err := conn.ReadMessage()
		if err != nil {
			if tailContextDone(ctx) {
				return nil
			}

			return fmt.Errorf("read error: %w", err)
		}

		var event CFTailMessage

		unmarshalErr := json.Unmarshal(msgBytes, &event)
		if unmarshalErr != nil {
			continue
		}

		formatErr := formatTailEvent(out, &event, opts)
		if formatErr != nil {
			p.log.Warn("Could not write tail event: %v", formatErr)
		}
	}
}

// tailEventView is the flattened, display-ready form of a CFTailMessage.
type tailEventView struct {
	event       *CFTailMessage
	when        time.Time
	method      string
	reqPath     string
	rawURL      string
	status      int
	headers     map[string]string
	logLines    []string // rendered log messages, in order.
	exceptions  []string // "Name: Message", in order.
	hasErrorLog bool
}

func newTailEventView(event *CFTailMessage) tailEventView {
	view := tailEventView{
		event:       event,
		when:        time.Now(),
		method:      tailDefaultMethod,
		reqPath:     tailDefaultPath,
		rawURL:      "",
		status:      http.StatusOK,
		headers:     nil,
		logLines:    make([]string, 0, len(event.Logs)),
		exceptions:  make([]string, 0, len(event.Exceptions)),
		hasErrorLog: false,
	}
	if event.EventTimestampMs > 0 {
		view.when = time.UnixMilli(event.EventTimestampMs)
	}

	if event.Event != nil {
		view.applyRequest(event.Event.Request)

		if event.Event.Response != nil && event.Event.Response.Status != 0 {
			view.status = event.Event.Response.Status
		}
	}

	for _, entry := range event.Logs {
		if strings.EqualFold(entry.Level, tailLevelError) || strings.EqualFold(entry.Level, tailLevelFatal) {
			view.hasErrorLog = true
		}

		view.logLines = append(view.logLines, tailLogMessageText(entry.Message))
	}

	for _, exception := range event.Exceptions {
		view.exceptions = append(view.exceptions, exception.Name+": "+exception.Message)
	}

	return view
}

// applyRequest copies the request line and headers, preferring the parsed
// request URI and falling back to the raw URL when it does not parse.
func (v *tailEventView) applyRequest(req *CFTailRequest) {
	if req == nil {
		return
	}

	if req.Method != "" {
		v.method = req.Method
	}

	v.rawURL = req.URL
	v.headers = req.Headers

	parsed, err := url.Parse(req.URL)
	if err == nil && parsed.RequestURI() != "" {
		v.reqPath = parsed.RequestURI()
	} else if req.URL != "" {
		v.reqPath = req.URL
	}
}

// outcomeFailed reports a non-"ok" Worker outcome such as exceededCpu.
func (v *tailEventView) outcomeFailed() bool {
	return v.event.Outcome != "" && v.event.Outcome != tailOutcomeOK
}

func (v *tailEventView) isError() bool {
	return v.status >= http.StatusBadRequest || v.outcomeFailed() || len(v.exceptions) > 0 || v.hasErrorLog
}

// filteredOut applies every filter that can be decided before classifying.
func (v *tailEventView) filteredOut(opts *TailOptions) bool {
	if opts.RouteFilter != "" &&
		!strings.Contains(v.rawURL, opts.RouteFilter) && !strings.Contains(v.reqPath, opts.RouteFilter) {
		return true
	}

	if v.isError() {
		return false
	}

	if opts.ErrorsOnly || opts.OwnerFilter != "" {
		return true
	}

	return !opts.Raw && opts.QuietAssets && opts.RouteFilter == "" && isQuietAssetPath(v.reqPath)
}

// detailSources lists exceptions then log lines, the order BestDetail scans.
func (v *tailEventView) detailSources() []string {
	sources := make([]string, 0, len(v.exceptions)+len(v.logLines))
	sources = append(sources, v.exceptions...)

	return append(sources, v.logLines...)
}

func (v *tailEventView) diagnose() logs.Diagnosis {
	return logs.Classify(&logs.Signal{
		Method:     v.method,
		Path:       v.reqPath,
		URL:        v.rawURL,
		Status:     v.status,
		Outcome:    v.event.Outcome,
		Headers:    v.headers,
		Messages:   logs.DedupeMessages(v.logLines),
		Exceptions: v.exceptions,
	})
}

// statusColor is sage for success, warn for 4xx, and error for 5xx, failed
// outcomes or exceptions.
func (v *tailEventView) statusColor() string {
	switch {
	case v.status >= http.StatusBadRequest && v.status < http.StatusInternalServerError:
		return palette.Warn.FG()
	case v.status >= http.StatusInternalServerError || v.outcomeFailed() || len(v.exceptions) > 0:
		return palette.Error.FG()
	default:
		return palette.Sage.FG()
	}
}

// tailPrinter writes formatted lines and keeps the first write error, so
// callers check once at the end instead of after every line.
type tailPrinter struct {
	out io.Writer
	err error
}

func (w *tailPrinter) printf(format string, args ...any) {
	if w.err != nil {
		return
	}

	_, w.err = fmt.Fprintf(w.out, format, args...)
}

// summaryLine prints "time [OWNER] METHOD path status (duration) [outcome]".
// diag is nil for events that were not classified (successes).
func (w *tailPrinter) summaryLine(view *tailEventView, diag *logs.Diagnosis) {
	durationStr := ""
	if view.event.WallTimeMs > 0 {
		durationStr = " " + palette.Muted.Wrap(fmt.Sprintf("(%.1fms)", view.event.WallTimeMs))
	}

	outcomeLabel := ""
	if view.outcomeFailed() {
		outcomeLabel = " " + palette.Error.Wrap(fmt.Sprintf("[%s]", view.event.Outcome))
	}

	ownerPrefix := ""
	if diag != nil {
		ownerPrefix = " " + logs.OwnerBadge(diag.Owner)
	}

	w.printf("%s%s %s%-6s%s %s %s%d%s%s%s\n",
		palette.Muted.Wrap(view.when.Format(time.TimeOnly)), ownerPrefix,
		palette.Amber.BoldFG(), view.method, palette.Reset(),
		view.reqPath,
		view.statusColor(), view.status, palette.Reset(),
		durationStr, outcomeLabel)
}

// diagnosis prints the Cause / Hint / Detail block for a classified error.
func (w *tailPrinter) diagnosis(view *tailEventView, diag *logs.Diagnosis) {
	w.printf(tailDetailIndent+"%s  %s\n", palette.Muted.Wrap("Cause:"), diag.Summary)

	if diag.Hint != "" {
		w.printf(tailDetailIndent+"%s   %s\n", palette.Sage.Wrap("Hint:"), diag.Hint)
	}

	detail := logs.BestDetail(view.detailSources())
	if detail != "" {
		w.printf(tailDetailIndent+"%s %s\n", palette.Muted.Wrap("Detail:"), detail)
	}
}

// rawLogs prints every log entry and exception verbatim.
func (w *tailPrinter) rawLogs(event *CFTailMessage) {
	for _, entry := range event.Logs {
		w.printf(tailDetailIndent+"%s[%s]"+tailPlainResetColor+" %s\n",
			tailLogLevelColor(entry.Level), entry.Level, tailLogMessageText(entry.Message))
	}

	for _, exception := range event.Exceptions {
		w.printf(tailDetailIndent+"%s[exception]%s %s: %s\n",
			palette.Error.BoldFG(), palette.Reset(), exception.Name, exception.Message)
	}
}

// tailLogLevelColor colors exactly "warn" and "error" (case-sensitive, as the
// tail payload sends them); every other level is plain white.
func tailLogLevelColor(level string) string {
	switch level {
	case tailLevelWarn:
		return palette.Warn.FG()
	case tailLevelError:
		return palette.Error.FG()
	default:
		return tailPlainLogColor
	}
}

func formatTailEvent(out io.Writer, event *CFTailMessage, opts TailOptions) error {
	if event == nil {
		return nil
	}

	view := newTailEventView(event)
	if view.filteredOut(&opts) {
		return nil
	}

	var (
		diag       logs.Diagnosis
		classified *logs.Diagnosis // nil unless the event is an error.
	)

	if view.isError() {
		diag = view.diagnose()
		if opts.OwnerFilter != "" && diag.Owner != opts.OwnerFilter {
			return nil
		}

		classified = &diag
	}

	printer := &tailPrinter{out: out, err: nil}
	printer.summaryLine(&view, classified)

	if classified != nil && !opts.Raw {
		printer.diagnosis(&view, classified)
	} else {
		printer.rawLogs(event)
	}

	var textErr error
	if printer.err != nil {
		textErr = fmt.Errorf("write tail event: %w", printer.err)
	}

	if opts.NDJSONOut == nil {
		return textErr
	}

	return errors.Join(textErr, writeTailNDJSON(opts.NDJSONOut, &view, &diag))
}

// writeTailNDJSON appends one machine-readable record for the event.
func writeTailNDJSON(out io.Writer, view *tailEventView, diag *logs.Diagnosis) error {
	rec := logs.ErrRecord{
		TS:              view.when.UTC().Format(time.RFC3339Nano),
		RequestID:       "",
		RayID:           "",
		Method:          view.method,
		URL:             view.rawURL,
		Path:            view.reqPath,
		Status:          view.status,
		Outcome:         view.event.Outcome,
		SegmentPrefetch: tailHeaderLookup(view.headers, tailSegmentPrefetch),
		Colo:            "",
		Country:         "",
		ASN:             0,
		ScriptVer:       "",
		Owner:           diag.Owner,
		Code:            diag.Code,
		Summary:         diag.Summary,
		Hint:            diag.Hint,
		Message:         logs.BestDetail(view.detailSources()),
		WallTimeMs:      view.event.WallTimeMs,
		CPUTimeMs:       view.event.CPUTimeMs,
	}

	err := json.NewEncoder(out).Encode(rec)
	if err != nil {
		return fmt.Errorf("write tail ndjson record: %w", err)
	}

	return nil
}

func tailLogMessageText(msg any) string {
	if arr, ok := msg.([]any); ok {
		parts := make([]string, 0, len(arr))
		for _, part := range arr {
			parts = append(parts, fmt.Sprintf("%v", part))
		}

		return strings.Join(parts, " ")
	}

	if msg == nil {
		return ""
	}

	return fmt.Sprintf("%v", msg)
}

func isQuietAssetPath(reqPath string) bool {
	path, _, _ := strings.Cut(reqPath, "?")

	if strings.HasPrefix(path, "/_next/static/") || strings.HasPrefix(path, "/_next/image") {
		return true
	}

	return path == "/favicon.ico" || path == "/robots.txt"
}

func tailHeaderLookup(headers map[string]string, name string) string {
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
