package cloudflare

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/cloudflare/cloudflare-go/v6/workers"

	"github.com/aynaash/nextdeploy/v2/cli/internal/logs"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

const telemetryTestPath = "/accounts/acc123/workers/observability/telemetry/query"

func TestRemarshalTelemetryJSON(t *testing.T) {
	var src logs.CFExportSource
	if !remarshalTelemetryJSON(map[string]any{"level": "warn", "message": "hi"}, &src) ||
		src.Level != "warn" || src.MessageString() != "hi" {
		t.Errorf("round trip = %+v", src)
	}

	var unused logs.CFExportSource
	if remarshalTelemetryJSON(make(chan int), &unused) {
		t.Error("unmarshalable input must fail")
	}

	var mismatched logs.CFExportSource
	if remarshalTelemetryJSON(map[string]any{"level": 7}, &mismatched) {
		t.Error("type mismatch must fail")
	}
}

func TestNextTelemetryOffset(t *testing.T) {
	page := func(ids ...string) []workers.ObservabilityTelemetryQueryResponseEventsEvent {
		events := make([]workers.ObservabilityTelemetryQueryResponseEventsEvent, len(ids))
		for idx, eventID := range ids {
			events[idx].Metadata.ID = eventID
		}

		return events
	}

	cases := []struct {
		name     string
		events   []workers.ObservabilityTelemetryQueryResponseEventsEvent
		limit    int
		offset   string
		wantNext string
		wantMore bool
	}{
		{name: "empty", events: nil, limit: 2, offset: "", wantNext: "", wantMore: false},
		{name: "short page", events: page("a"), limit: 2, offset: "", wantNext: "", wantMore: false},
		{name: "missing id", events: page("a", ""), limit: 2, offset: "", wantNext: "", wantMore: false},
		{name: "repeated offset", events: page("a", "b"), limit: 2, offset: "b", wantNext: "", wantMore: false},
		{name: "full page", events: page("a", "b"), limit: 2, offset: "", wantNext: "b", wantMore: true},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			next, more := nextTelemetryOffset(testCase.events, testCase.limit, testCase.offset)
			if next != testCase.wantNext || more != testCase.wantMore {
				t.Errorf("got %q, %v; want %q, %v", next, more, testCase.wantNext, testCase.wantMore)
			}
		})
	}
}

func TestApplyTelemetrySource(t *testing.T) {
	cases := []struct {
		name        string
		source      any
		metaLevel   string
		metaMessage string
		wantLevel   string
		wantMessage string
	}{
		{
			name: "source wins", source: map[string]any{"level": "error", "message": "boom"},
			metaLevel: "info", metaMessage: "meta", wantLevel: "error", wantMessage: "boom",
		},
		{
			name: "nil source falls back to metadata", source: nil,
			metaLevel: "info", metaMessage: "meta", wantLevel: "info", wantMessage: "meta",
		},
		{
			name: "source without level or message", source: map[string]any{"other": 1},
			metaLevel: "log", metaMessage: "", wantLevel: "log", wantMessage: "",
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			var entry logs.CFExportEntry

			meta := workers.ObservabilityTelemetryQueryResponseEventsEventsMetadata{
				Level: testCase.metaLevel, Message: testCase.metaMessage,
			}

			applyTelemetrySource(&entry, testCase.source, &meta)

			if entry.Source.Level != testCase.wantLevel || entry.Source.MessageString() != testCase.wantMessage {
				t.Errorf("source = %+v", entry.Source)
			}
		})
	}
}

func TestApplyTelemetryWorkerEvent(t *testing.T) {
	var entry logs.CFExportEntry

	applyTelemetryWorkerEvent(&entry, nil)

	if entry.Metadata.RayID != "" || entry.Workers.Event.Request.URL != "" {
		t.Errorf("nil event changed entry: %+v", entry)
	}

	applyTelemetryWorkerEvent(&entry, map[string]any{"request": "not-an-object"})

	if entry.Workers.Event.Request.URL != "" {
		t.Errorf("undecodable event changed entry: %+v", entry)
	}

	applyTelemetryWorkerEvent(&entry, map[string]any{
		"request": map[string]any{"url": "https://x.test/a", "headers": map[string]any{"cf-ray": "ray-1"}},
	})

	if entry.Workers.Event.Request.URL != "https://x.test/a" || entry.Metadata.RayID != "ray-1" {
		t.Errorf("event not applied: %+v", entry)
	}

	entry.Metadata.RayID = "kept"
	applyTelemetryWorkerEvent(&entry, map[string]any{
		"request": map[string]any{"headers": map[string]any{"cf-ray": "ray-2"}},
	})

	if entry.Metadata.RayID != "kept" {
		t.Errorf("existing ray id overwritten: %q", entry.Metadata.RayID)
	}
}

func TestTelemetryEventToExportEntry_ScriptVersion(t *testing.T) {
	var event workers.ObservabilityTelemetryQueryResponseEventsEvent

	event.Timestamp = 0
	event.Workers.ScriptVersion = map[string]any{"id": "v-123"}

	entry := telemetryEventToExportEntry(&event)
	if entry.Workers.ScriptVersion.ID != "v-123" {
		t.Errorf("script version = %+v", entry.Workers.ScriptVersion)
	}

	if string(entry.Timestamp) != time.UnixMilli(0).UTC().Format(time.RFC3339Nano) {
		t.Errorf("timestamp = %q", entry.Timestamp)
	}
}

func TestBuildTelemetryQueryParams(t *testing.T) {
	window := telemetryQueryWindow{workerName: "app-worker", queryID: "q-1", fromMs: 1, toMs: 2, errorsOnly: false}

	plain, err := json.Marshal(buildTelemetryQueryParams("acc", &window, 50, ""))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	for _, frag := range []string{`"queryId":"q-1"`, `"limit":50`, `"$metadata.service"`, `"value":"app-worker"`} {
		if !strings.Contains(string(plain), frag) {
			t.Errorf("params %s missing %s", plain, frag)
		}
	}

	if strings.Contains(string(plain), `"offset"`) || strings.Contains(string(plain), `"$metadata.error"`) {
		t.Errorf("first page without errors-only must not send offset or error filter: %s", plain)
	}

	window.errorsOnly = true

	paged, err := json.Marshal(buildTelemetryQueryParams("acc", &window, 10, "evt-9"))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	for _, frag := range []string{`"offset":"evt-9"`, `"$metadata.error"`, `"operation":"exists"`} {
		if !strings.Contains(string(paged), frag) {
			t.Errorf("params %s missing %s", paged, frag)
		}
	}
}

// telemetryEventsResult renders a telemetry query result with count events
// that all share lastID as their final ID.
func telemetryEventsResult(count int, lastID string) string {
	parts := make([]string, 0, count)
	for idx := range count {
		eventID := fmt.Sprintf("evt-%d", idx)
		if idx == count-1 {
			eventID = lastID
		}

		parts = append(parts, fmt.Sprintf(
			`{"$metadata":{"id":%q,"requestId":"req-%d","level":"error","service":"app"},`+
				`"dataset":"cloudflare-workers","source":{"message":"boom"},"timestamp":1700000000000,`+
				`"$workers":{"scriptName":"app","outcome":"exception"}}`, eventID, idx))
	}

	return `{"events":{"events":[` + strings.Join(parts, ",") + `]}}`
}

func queryLogsConfig() *config.NextDeployConfig {
	cfg := new(config.NextDeployConfig)
	cfg.App.Name = "app"

	return cfg
}

func queryLogsOptions(maxEvents int) QueryOptions {
	return QueryOptions{
		Since: 0, RouteFilter: "", OwnerFilter: "", ErrorsOnly: true, MaxEvents: maxEvents, NDJSONOut: nil,
	}
}

func TestQueryLogs_PagesUntilRepeatedOffset(t *testing.T) {
	stub := newCFRouteStub(t).on(http.MethodPost, telemetryTestPath, 0,
		telemetryEventsResult(observabilityPageSize, "evt-last"))
	provider := newCFRouteStubProvider(t, stub)

	report, err := provider.QueryLogs(t.Context(), queryLogsConfig(), queryLogsOptions(2*observabilityPageSize+1))
	if err != nil {
		t.Fatalf("QueryLogs: %v", err)
	}

	if report == nil || report.TotalRawEvents != 2*observabilityPageSize {
		t.Fatalf("report = %+v, want %d raw events", report, 2*observabilityPageSize)
	}

	if calls := stub.calls(http.MethodPost, telemetryTestPath); calls != 2 {
		t.Errorf("query calls = %d, want 2 (second page repeats the offset)", calls)
	}

	if body := stub.lastBody(http.MethodPost, telemetryTestPath); !strings.Contains(body, `"offset":"evt-last"`) {
		t.Errorf("second page must send the offset, body = %.200s", body)
	}
}

func TestQueryLogs_StopsOnShortOrEmptyPage(t *testing.T) {
	cases := []struct {
		name      string
		result    string
		wantTotal int
	}{
		{name: "short page", result: telemetryEventsResult(3, "evt-x"), wantTotal: 3},
		{name: "empty page", result: `{"events":{"events":[]}}`, wantTotal: 0},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			stub := newCFRouteStub(t).on(http.MethodPost, telemetryTestPath, 0, testCase.result)
			provider := newCFRouteStubProvider(t, stub)

			report, err := provider.QueryLogs(t.Context(), queryLogsConfig(), queryLogsOptions(0))
			if err != nil {
				t.Fatalf("QueryLogs: %v", err)
			}

			if report.TotalRawEvents != testCase.wantTotal || stub.calls(http.MethodPost, telemetryTestPath) != 1 {
				t.Errorf("total = %d, calls = %d", report.TotalRawEvents, stub.calls(http.MethodPost, telemetryTestPath))
			}
		})
	}
}

// errNDJSONSinkFull is the write failure failingNDJSONWriter reports.
var errNDJSONSinkFull = errors.New("disk full")

// failingNDJSONWriter rejects every write, like an NDJSON file on a full disk.
type failingNDJSONWriter struct{}

func (failingNDJSONWriter) Write([]byte) (int, error) { return 0, errNDJSONSinkFull }

func TestQueryLogs_NDJSONWriteErrorIsReturned(t *testing.T) {
	stub := newCFRouteStub(t).on(http.MethodPost, telemetryTestPath, 0, telemetryEventsResult(3, "evt-x"))
	provider := newCFRouteStubProvider(t, stub)

	opts := queryLogsOptions(0)
	opts.NDJSONOut = failingNDJSONWriter{}

	report, err := provider.QueryLogs(t.Context(), queryLogsConfig(), opts)
	if !errors.Is(err, errNDJSONSinkFull) || !strings.Contains(err.Error(), "write merged NDJSON output") {
		t.Fatalf("want the NDJSON write error, got %v", err)
	}

	if report != nil {
		t.Fatalf("no report may be returned over a failed NDJSON write, got %+v", report)
	}
}

func TestQueryLogs_APIError(t *testing.T) {
	provider := newCFRouteStubProvider(t, newCFRouteStub(t))

	_, err := provider.QueryLogs(t.Context(), queryLogsConfig(), queryLogsOptions(10))
	if err == nil || !strings.Contains(err.Error(), "cloudflare observability query failed") {
		t.Errorf("want wrapped query error, got %v", err)
	}
}
