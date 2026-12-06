package logs

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// emptyOpts returns AnalyzeOptions with every field zero.
func emptyOpts() AnalyzeOptions {
	return AnalyzeOptions{
		RouteFilter:     "",
		OwnerFilter:     "",
		AllLevels:       false,
		RawNDJSONOut:    nil,
		MergedNDJSONOut: nil,
	}
}

// testRecord returns an ErrRecord with only the fields the report builder reads.
func testRecord(path, rawURL, country, timestamp, message string) ErrRecord {
	var rec ErrRecord

	rec.Path = path
	rec.URL = rawURL
	rec.Status = 500
	rec.Country = country
	rec.TS = timestamp
	rec.Message = message

	return rec
}

func TestFlexTimestamp_UnmarshalJSON(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		want    FlexTimestamp
		wantErr bool
	}{
		{"iso string kept verbatim", `"2026-11-26T13:33:16.836Z"`, "2026-11-26T13:33:16.836Z", false},
		{"unix millis converted", `1795699980000`, "2026-11-26T13:33:00Z", false},
		{"float millis converted", `1795699980000.9`, "2026-11-26T13:33:00Z", false},
		{"null is empty", `null`, "", false},
		{"blank is empty", `  `, "", false},
		{"zero is empty", `0`, "", false},
		{"negative is empty", `-1`, "", false},
		{"bool is an error", `true`, "", true},
		{"broken string is an error", `"abc`, "", true},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			got := FlexTimestamp("preset")

			err := got.UnmarshalJSON([]byte(testCase.in))
			if (err != nil) != testCase.wantErr {
				t.Fatalf("UnmarshalJSON(%s) err = %v, wantErr %v", testCase.in, err, testCase.wantErr)
			}

			if !testCase.wantErr && got != testCase.want {
				t.Errorf("UnmarshalJSON(%s) = %q, want %q", testCase.in, got, testCase.want)
			}
		})
	}
}

func TestCFExportSource_MessageString(t *testing.T) {
	cases := []struct {
		name string
		msg  any
		want string
	}{
		{"nil", nil, ""},
		{"string", "hello", "hello"},
		{"array", []any{"a", 1.5, true}, "a 1.5 true"},
		{"object", map[string]any{"k": "v"}, `{"k":"v"}`},
		{"unmarshalable falls back to Sprint", math.Inf(1), "+Inf"},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			src := CFExportSource{Level: "error", Message: testCase.msg}
			if got := src.MessageString(); got != testCase.want {
				t.Errorf("MessageString() = %q, want %q", got, testCase.want)
			}
		})
	}
}

func TestStreamCFEntries(t *testing.T) {
	cases := []struct {
		name          string
		in            string
		wantCount     int
		wantTruncated bool
		wantErr       bool
	}{
		{"empty input", "", 0, false, false},
		{"whitespace only", " \n\t\r ", 0, false, false},
		{"empty array", "[]", 0, false, false},
		{"bare open bracket is an error", "[", 0, false, true},
		{"array of two", `[{}, {}]`, 2, false, false},
		{"array missing close bracket", `[{}, {}`, 2, true, false},
		{"array cut mid-object", `[{}, {"source":`, 1, true, false},
		{"array cut after comma", `[{},`, 1, true, false},
		{"array first object cut", `[{"source":`, 0, true, false},
		{"array of numbers is an error", `[1]`, 0, false, true},
		{"array garbage after entry is truncation", `[{} x`, 1, true, false},
		{"ndjson two lines", "{}\n{}\n", 2, false, false},
		{"ndjson cut mid-object", "{}\n{\"source\":", 1, true, false},
		{"ndjson garbage after entry is truncation", "{}\ngarbage", 1, true, false},
		{"ndjson leading garbage is an error", "garbage", 0, false, true},
		{"ndjson first object cut", "{", 0, true, false},
		{"ndjson bad timestamp type is an error", `{"timestamp":true}`, 0, false, true},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			count := 0

			truncated, err := StreamCFEntries(strings.NewReader(testCase.in), func(CFExportEntry) error {
				count++

				return nil
			})
			if (err != nil) != testCase.wantErr {
				t.Fatalf("StreamCFEntries err = %v, wantErr %v", err, testCase.wantErr)
			}

			if truncated != testCase.wantTruncated || count != testCase.wantCount {
				t.Errorf("StreamCFEntries = (truncated=%v, count=%d), want (%v, %d)",
					truncated, count, testCase.wantTruncated, testCase.wantCount)
			}
		})
	}
}

func TestStreamCFEntries_HandlerErrorIsReturnedUnwrapped(t *testing.T) {
	for _, input := range []string{`[{}, {}]`, "{}\n{}"} {
		calls := 0

		truncated, err := StreamCFEntries(strings.NewReader(input), func(CFExportEntry) error {
			calls++

			return errTestStop
		})
		if !errors.Is(err, errTestStop) || errors.Unwrap(err) != nil || truncated || calls != 1 {
			t.Errorf("input %q: got (truncated=%v, err=%v, calls=%d), want handler error after 1 call",
				input, truncated, err, calls)
		}
	}
}

func TestStreamCFEntries_NilHandler(t *testing.T) {
	truncated, err := StreamCFEntries(strings.NewReader(`[{}]`), nil)
	if err != nil || truncated {
		t.Errorf("nil handler: got (%v, %v)", truncated, err)
	}
}

// errTestStop is returned by test handlers to stop streaming.
var errTestStop = errors.New("stop")

// errReader fails every read with errTestWrite.
type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errTestWrite }

func TestStreamCFEntries_ReadErrorIsWrapped(t *testing.T) {
	_, err := StreamCFEntries(errReader{}, nil)
	if !errors.Is(err, errTestWrite) {
		t.Fatalf("StreamCFEntries read error = %v, want wrapping errTestWrite", err)
	}
}

func TestCFEntryStream_ReadArrayRejectsNonArray(t *testing.T) {
	stream := &cfEntryStream{dec: json.NewDecoder(strings.NewReader(`{}`)), handle: nil, decodedAny: false}

	_, err := stream.readArray()
	if !errors.Is(err, errArrayStart) {
		t.Fatalf("readArray on object = %v, want errArrayStart", err)
	}
}

func TestCFEntryStream_IsTruncated(t *testing.T) {
	syntaxErr := json.Unmarshal([]byte("{x"), &struct{}{})

	cases := []struct {
		name       string
		err        error
		decodedAny bool
		want       bool
	}{
		{"eof", io.EOF, false, true},
		{"unexpected eof", io.ErrUnexpectedEOF, false, true},
		{"wrapped eof", fmt.Errorf("x: %w", io.EOF), false, true},
		{"syntax before any entry", syntaxErr, false, false},
		{"syntax after an entry", syntaxErr, true, true},
		{"other error", errTestWrite, true, false},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			stream := &cfEntryStream{dec: nil, handle: nil, decodedAny: testCase.decodedAny}
			if got := stream.isTruncated(testCase.err); got != testCase.want {
				t.Errorf("isTruncated(%v) = %v, want %v", testCase.err, got, testCase.want)
			}
		})
	}
}

func TestStreamCollector_MergesFragments(t *testing.T) {
	input := strings.Join([]string{
		`{"source":{"level":"error","message":"first"},"$workers":{"event":{"request":{"headers":{"a":"1"}},"response":{"status":0}},"scriptVersion":{"id":"v1"}},"$metadata":{"requestId":"r1"}}`,
		`{"source":{"level":"error","message":"second"},"timestamp":"2026-11-26T13:33:16Z","$workers":{"event":{"request":{"method":"POST","url":"https://x.org/api/a?b=1","headers":{"a":"overwrite","next-router-segment-prefetch":"/_tree"},"cf":{"colo":"OTP","country":"KE","asn":7}},"response":{"status":500}},"outcome":"exception","scriptVersion":{"id":"v2"},"wallTimeMs":3,"cpuTimeMs":2},"$metadata":{"requestId":"r1","rayId":"ray"}}`,
		`{"source":{"level":"error","message":"first"},"$metadata":{"requestId":"r1"}}`,
	}, "\n")

	collector := NewStreamCollector(emptyOpts())

	_, err := StreamCFEntries(strings.NewReader(input), func(e CFExportEntry) error {
		collector.Add(&e)

		return nil
	})
	if err != nil {
		t.Fatalf("StreamCFEntries: %v", err)
	}

	pending := collector.byID["r1"]
	rec := pending.rec

	if rec.TS != "2026-11-26T13:33:16Z" || rec.Method != http.MethodPost || rec.URL != "https://x.org/api/a?b=1" ||
		rec.Status != 500 || rec.Outcome != "exception" || rec.Colo != "OTP" || rec.Country != "KE" ||
		rec.ASN != 7 || rec.RayID != "ray" || rec.WallTimeMs != 3 || rec.CPUTimeMs != 2 || rec.SegmentPrefetch != "/_tree" {
		t.Errorf("missing fields not filled from later fragment: %+v", rec)
	}

	if rec.ScriptVer != "v1" {
		t.Errorf("ScriptVer = %q, want first fragment's v1", rec.ScriptVer)
	}

	if pending.headers["a"] != "1" || pending.headers["next-router-segment-prefetch"] != "/_tree" {
		t.Errorf("headers not merged without overwrite: %v", pending.headers)
	}

	if strings.Join(pending.messages, ",") != "first,second" {
		t.Errorf("messages = %q, want deduplicated first,second", pending.messages)
	}

	rep := collector.Finalize()
	if rep.DistinctRequests != 1 || rep.Records[0].Path != "/api/a" {
		t.Errorf("Finalize did not derive path from URL: %+v", rep.Records)
	}
}

func TestStreamCollector_AddKeepsNoReferenceToEntry(t *testing.T) {
	raw := `{"source":{"level":"error","message":"boom"},` +
		`"$workers":{"event":{"request":{"headers":{"a":"1"}},"response":{"status":500}}},"$metadata":{"requestId":"r1"}}`

	var entry CFExportEntry

	err := json.Unmarshal([]byte(raw), &entry)
	if err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	collector := NewStreamCollector(emptyOpts())
	collector.Add(&entry)

	var zero CFExportEntry

	entry.Workers.Event.Request.Headers["a"] = "changed"
	entry = zero

	pending := collector.byID["r1"]
	if pending == nil || pending.rec.Status != 500 || pending.headers["a"] != "1" {
		t.Fatalf("collector changed after the caller reused its entry: %+v", pending)
	}
}

func TestStreamCollector_LevelFilterAndAnonymousIDs(t *testing.T) {
	info := `{"source":{"level":"info","message":"fine"},"$workers":{"event":{"response":{"status":200}},"outcome":"ok"}}`
	errEntry := `{"source":{"level":"error","message":"boom"}}`
	input := strings.Join([]string{info, errEntry, errEntry}, "\n")

	rep, err := AnalyzeReader(strings.NewReader(input), emptyOpts())
	if err != nil {
		t.Fatalf("AnalyzeReader: %v", err)
	}

	if rep.TotalRawEvents != 2 || rep.DistinctRequests != 2 {
		t.Errorf("errors-only: raw=%d distinct=%d, want 2 and 2", rep.TotalRawEvents, rep.DistinctRequests)
	}

	if rep.Records[0].RequestID != "_anon_1" || rep.Records[1].RequestID != "_anon_2" {
		t.Errorf("anonymous ids = %q, %q", rep.Records[0].RequestID, rep.Records[1].RequestID)
	}

	opts := emptyOpts()
	opts.AllLevels = true

	allRep, err := AnalyzeReader(strings.NewReader(input), opts)
	if err != nil {
		t.Fatalf("AnalyzeReader AllLevels: %v", err)
	}

	if allRep.TotalRawEvents != 3 {
		t.Errorf("AllLevels raw = %d, want 3", allRep.TotalRawEvents)
	}
}

func TestPendingRequest_AddMessageCap(t *testing.T) {
	var entry CFExportEntry

	pending := newPendingRequest(&entry, "r")
	pending.addMessage("")

	for i := range maxMessagesPerRequest + 5 {
		pending.addMessage(fmt.Sprintf("msg-%d", i))
	}

	pending.addMessage("msg-0")

	if len(pending.messages) != maxMessagesPerRequest || pending.messages[0] != "msg-0" {
		t.Errorf("kept %d messages, want cap %d", len(pending.messages), maxMessagesPerRequest)
	}

	if pending.headers != nil || pending.rec.RequestID != "r" {
		t.Errorf("newPendingRequest = %+v", pending)
	}
}

func TestIsErrorEntry(t *testing.T) {
	cases := []struct {
		name string
		json string
		want bool
	}{
		{"source error level", `{"source":{"level":"ERROR"}}`, true},
		{"metadata fatal level", `{"$metadata":{"level":"fatal"}}`, true},
		{"4xx status", `{"$workers":{"event":{"response":{"status":404}}}}`, true},
		{"non-ok outcome", `{"$workers":{"outcome":"exceededCpu"}}`, true},
		{"metadata error", `{"$metadata":{"error":"x"}}`, true},
		{"info ok 200", `{"source":{"level":"info"},"$workers":{"outcome":"ok","event":{"response":{"status":200}}}}`, false},
		{"empty", `{}`, false},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			var entry CFExportEntry

			err := json.Unmarshal([]byte(testCase.json), &entry)
			if err != nil {
				t.Fatalf("unmarshal: %v", err)
			}

			if got := isErrorEntry(&entry); got != testCase.want {
				t.Errorf("isErrorEntry(%s) = %v, want %v", testCase.json, got, testCase.want)
			}
		})
	}
}

func TestAnalyzeReader_RawNDJSONOutput(t *testing.T) {
	var raw bytes.Buffer

	opts := emptyOpts()
	opts.RawNDJSONOut = &raw

	input := "{\"source\":{\"level\":\"error\",\"message\":\"a\"},\"$metadata\":{\"requestId\":\"r\"}}\n" +
		"{\"source\":{\"level\":\"error\"},\"$metadata\":{\"requestId\":\"r\",\"error\":\"b\"}}"

	_, err := AnalyzeReader(strings.NewReader(input), opts)
	if err != nil {
		t.Fatalf("AnalyzeReader: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(raw.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("raw NDJSON lines = %d, want one per raw event:\n%s", len(lines), raw.String())
	}

	var second ErrRecord

	err = json.Unmarshal([]byte(lines[1]), &second)
	if err != nil || second.Message != "b" || second.RequestID != "r" {
		t.Errorf("second raw record = %+v (err %v)", second, err)
	}
}

// TestAnalyzeReader_NDJSONWriteErrorIsReported is the regression test for NDJSON
// write errors that used to be dropped, leaving a silently truncated --out file.
func TestAnalyzeReader_NDJSONWriteErrorIsReported(t *testing.T) {
	input := "{\"source\":{\"level\":\"error\",\"message\":\"a\"},\"$metadata\":{\"requestId\":\"r1\"}}\n" +
		"{\"source\":{\"level\":\"error\",\"message\":\"b\"},\"$metadata\":{\"requestId\":\"r2\"}}"

	for _, target := range []string{"merged", "raw"} {
		t.Run(target, func(t *testing.T) {
			writer := &failingWriter{allowed: 0, calls: 0}

			opts := emptyOpts()
			if target == "raw" {
				opts.RawNDJSONOut = writer
			} else {
				opts.MergedNDJSONOut = writer
			}

			rep, err := AnalyzeReader(strings.NewReader(input), opts)
			if !errors.Is(err, errTestWrite) || rep != nil {
				t.Fatalf("AnalyzeReader = (%v, %v), want nil report and errTestWrite", rep, err)
			}

			if writer.calls != 1 {
				t.Errorf("writer called %d times, want writes to stop after the first failure", writer.calls)
			}
		})
	}
}

func TestStreamCollector_ErrNilWithoutSinks(t *testing.T) {
	collector := NewStreamCollector(emptyOpts())

	err := collector.Err()
	if err != nil {
		t.Errorf("Err() = %v, want nil", err)
	}
}

func TestAnalyzeFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "export.json")

	err := os.WriteFile(path, []byte(sampleCFExportWithTruncatedTail), 0o600)
	if err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	rep, err := AnalyzeFile(path, emptyOpts())
	if err != nil {
		t.Fatalf("AnalyzeFile: %v", err)
	}

	if rep.DistinctRequests != 2 || !rep.Truncated {
		t.Errorf("AnalyzeFile report = %+v", rep)
	}

	_, err = AnalyzeFile(filepath.Join(t.TempDir(), "missing.json"), emptyOpts())
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("AnalyzeFile(missing) err = %v, want os.ErrNotExist", err)
	}
}

func TestReportBuilder_GroupsAndRankings(t *testing.T) {
	builder := newReportBuilder(10, true)
	app := Diagnosis{Owner: OwnerApp, Code: "app_x", Summary: "s", Hint: "h"}
	platform := Diagnosis{Owner: OwnerPlatform, Code: "platform_y", Summary: "s2", Hint: "h2"}

	for idx := range 7 {
		message := "detail"
		if idx == 0 {
			message = ""
		}

		rec := testRecord(fmt.Sprintf("/r%d", idx), "", "KE", "2026-11-26T13:3"+strconv.Itoa(idx%2)+":00Z", message)
		builder.add(&rec, &app)
	}

	short := testRecord("", "https://x.org/u", "", "short", "")
	builder.add(&short, &platform)

	rep := builder.build()

	if rep.TotalRawEvents != 10 || !rep.Truncated || rep.DistinctRequests != 8 {
		t.Errorf("report header = %+v", rep)
	}

	if len(rep.Groups) != 2 || rep.Groups[0].Code != "app_x" || rep.Groups[0].Count != 7 {
		t.Fatalf("groups not sorted by count: %+v", rep.Groups)
	}

	appGroup := rep.Groups[0]
	if len(appGroup.SampleRoutes) != sampleRoutesPerGroup || appGroup.ExtraRoutes != 2 || appGroup.SampleDetail != "detail" {
		t.Errorf("app group = %+v", appGroup)
	}

	if rep.Groups[1].SampleRoutes[0] != "https://x.org/u" {
		t.Errorf("route label should fall back to URL: %+v", rep.Groups[1])
	}

	if len(rep.ByMinute) != 2 || rep.ByMinute[0].Key != "2026-11-26T13:30" {
		t.Errorf("ByMinute = %+v (short timestamps must be skipped)", rep.ByMinute)
	}

	if rep.TopCountries[0] != (CountItem{Key: "KE", Count: 7}) || rep.TopCountries[1].Key != unknownLabel {
		t.Errorf("TopCountries = %+v", rep.TopCountries)
	}
}

func TestRankCounts(t *testing.T) {
	counts := map[string]int{"b": 2, "a": 2, "c": 5, "d": 1}

	got := rankCounts(counts, 0)

	want := []CountItem{{Key: "c", Count: 5}, {Key: "a", Count: 2}, {Key: "b", Count: 2}, {Key: "d", Count: 1}}
	if !slices.Equal(got, want) {
		t.Errorf("rankCounts = %+v, want %+v", got, want)
	}

	if limited := rankCounts(counts, 2); len(limited) != 2 || limited[1].Key != "a" {
		t.Errorf("rankCounts limit 2 = %+v", limited)
	}

	chrono := rankMinutesChrono(map[string]int{"2026-01-02T00:01": 1, "2026-01-01T23:59": 9})
	if chrono[0].Key != "2026-01-01T23:59" {
		t.Errorf("rankMinutesChrono = %+v", chrono)
	}
}

func TestExtractPathFromURL(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"https://x.org/a/b?c=1", "/a/b"},
		{"https://x.org/a/b", "/a/b"},
		{"https://x.org", "/"},
		{"https://x.org?q=1", "/"},
		{"/rel/path?x=1", "/rel/path"},
		{"/rel/path", "/rel/path"},
		{"", ""},
	}

	for _, testCase := range cases {
		if got := extractPathFromURL(testCase.in); got != testCase.want {
			t.Errorf("extractPathFromURL(%q) = %q, want %q", testCase.in, got, testCase.want)
		}
	}
}

func TestHeaderHelpers(t *testing.T) {
	headers := map[string]string{"Content-Type": "text/plain"}

	if got := headerLookup(headers, "content-type"); got != "text/plain" {
		t.Errorf("headerLookup case-insensitive = %q", got)
	}

	if got := headerLookup(headers, "Content-Type"); got != "text/plain" {
		t.Errorf("headerLookup exact = %q", got)
	}

	if headerLookup(nil, "x") != "" || headerLookup(headers, "missing") != "" {
		t.Error("headerLookup should return empty for missing headers")
	}

	if copyHeaders(nil) != nil || copyHeaders(map[string]string{}) != nil {
		t.Error("copyHeaders of empty map should be nil")
	}

	clone := copyHeaders(headers)
	clone["Content-Type"] = "changed"

	if headers["Content-Type"] != "text/plain" {
		t.Error("copyHeaders must not alias the source map")
	}

	merged := mergeMissingHeaders(nil, map[string]string{"a": "1"})
	merged = mergeMissingHeaders(merged, map[string]string{"a": "2", "b": "3"})

	if merged["a"] != "1" || merged["b"] != "3" {
		t.Errorf("mergeMissingHeaders = %v", merged)
	}

	if mergeMissingHeaders(nil, nil) != nil {
		t.Error("mergeMissingHeaders(nil, nil) should stay nil")
	}
}

func TestFillIfZeroAndFirstNonEmpty(t *testing.T) {
	text := ""
	fillIfZero(&text, "x")
	fillIfZero(&text, "y")

	num := 0
	fillIfZero(&num, 0)
	fillIfZero(&num, 4)

	if text != "x" || num != 4 {
		t.Errorf("fillIfZero: text=%q num=%d", text, num)
	}

	if got := firstNonEmpty("", "  ", "b", "c"); got != "b" {
		t.Errorf("firstNonEmpty = %q", got)
	}

	if got := firstNonEmpty(" "); got != "" {
		t.Errorf("firstNonEmpty(blank) = %q", got)
	}
}

func TestRequestIDCompat(t *testing.T) {
	var workers CFExportWorkers
	if got := workers.RequestIDCompat(); got != "" {
		t.Errorf("RequestIDCompat() = %q", got)
	}
}
