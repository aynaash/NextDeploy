package stress

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestBenchmarkMetrics_RecordBucketsStatusCodes(t *testing.T) {
	t.Parallel()

	metrics := newBenchmarkMetrics()
	metrics.Record(http.StatusOK, time.Millisecond, "web-01")
	metrics.Record(http.StatusOK, 2*time.Millisecond, "web-02")
	metrics.Record(http.StatusBadGateway, 3*time.Millisecond, "")
	metrics.Record(http.StatusNotFound, 4*time.Millisecond, "web-01")

	if metrics.TotalRequests != 4 || metrics.Success200 != 2 || metrics.Errors5xx != 1 || metrics.OtherCodes != 1 {
		t.Errorf("counts = total %d, 200 %d, 5xx %d, other %d; want 4/2/1/1",
			metrics.TotalRequests, metrics.Success200, metrics.Errors5xx, metrics.OtherCodes)
	}

	if metrics.NodeHits["web-01"] != 2 || metrics.NodeHits["web-02"] != 1 {
		t.Errorf("node hits = %v", metrics.NodeHits)
	}

	if _, counted := metrics.NodeHits[""]; counted {
		t.Error("an empty hostname must not be counted as a node")
	}
}

func TestBenchmarkMetrics_Summary(t *testing.T) {
	t.Parallel()

	if got := newBenchmarkMetrics().Summary(); got != "No requests recorded" {
		t.Errorf("empty Summary() = %q", got)
	}

	metrics := newBenchmarkMetrics()
	for i := range 4 {
		metrics.Record(http.StatusOK, time.Duration(4-i)*time.Millisecond, "")
	}

	got := metrics.Summary()
	for _, want := range []string{"Total: 4", "200 OK: 4 (100.00%)", "Avg: 2.5ms", "Max: 4ms"} {
		if !strings.Contains(got, want) {
			t.Errorf("Summary() = %q, missing %q", got, want)
		}
	}
}

func TestLoopbackHostKey(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name    string
		remote  net.Addr
		wantErr bool
	}{
		{name: "ipv4 loopback", remote: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 2201}, wantErr: false},
		{name: "ipv6 loopback", remote: &net.TCPAddr{IP: net.IPv6loopback, Port: 2201}, wantErr: false},
		{name: "remote host", remote: &net.TCPAddr{IP: net.IPv4(203, 0, 113, 7), Port: 22}, wantErr: true},
		{name: "not tcp", remote: &net.UnixAddr{Name: "/tmp/sock", Net: "unix"}, wantErr: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			err := loopbackHostKey("node", testCase.remote, nil)
			if (err != nil) != testCase.wantErr {
				t.Fatalf("loopbackHostKey(%v) error = %v, wantErr %v", testCase.remote, err, testCase.wantErr)
			}

			if err != nil && !errors.Is(err, errHostNotLoopback) {
				t.Errorf("error %v does not wrap errHostNotLoopback", err)
			}
		})
	}
}

func TestDecodeHostname(t *testing.T) {
	t.Parallel()

	if got := decodeHostname([]byte(`{"hostname":"web-02","release":"r1"}`)); got != "web-02" {
		t.Errorf("decodeHostname(json) = %q, want web-02", got)
	}

	if got := decodeHostname([]byte("<html>502</html>")); got != "" {
		t.Errorf("decodeHostname(html) = %q, want empty", got)
	}
}

func newStressServer(t *testing.T) *httptest.Server {
	t.Helper()

	mux := http.NewServeMux()
	mux.HandleFunc("/ok", func(writer http.ResponseWriter, _ *http.Request) {
		_, err := writer.Write([]byte(`{"hostname":"web-03"}`))
		if err != nil {
			t.Errorf("write: %v", err)
		}
	})
	mux.HandleFunc("/boom", func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusServiceUnavailable)
	})

	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	return server
}

func TestGetStatus(t *testing.T) {
	t.Parallel()

	server := newStressServer(t)

	status, err := getStatus(t.Context(), server.Client(), server.URL+"/boom")
	if err != nil || status != http.StatusServiceUnavailable {
		t.Errorf("getStatus(/boom) = %d, %v; want 503, nil", status, err)
	}

	_, err = getStatus(t.Context(), server.Client(), "http://127.0.0.1:1/unreachable")
	if err == nil {
		t.Error("getStatus on a closed port returned no error")
	}

	_, err = getStatus(t.Context(), server.Client(), "://bad")
	if err == nil {
		t.Error("getStatus on a malformed URL returned no error")
	}
}

func TestFetchHeavy(t *testing.T) {
	t.Parallel()

	server := newStressServer(t)

	status, hostname, err := fetchHeavy(t.Context(), server.Client(), server.URL+"/ok")
	if err != nil || status != http.StatusOK || hostname != "web-03" {
		t.Errorf("fetchHeavy(/ok) = %d, %q, %v; want 200, web-03, nil", status, hostname, err)
	}

	status, hostname, err = fetchHeavy(t.Context(), server.Client(), server.URL+"/boom")
	if err != nil || status != http.StatusServiceUnavailable || hostname != "" {
		t.Errorf("fetchHeavy(/boom) = %d, %q, %v; want 503, \"\", nil", status, hostname, err)
	}

	_, _, err = fetchHeavy(t.Context(), server.Client(), "://bad")
	if err == nil {
		t.Error("fetchHeavy on a malformed URL returned no error")
	}

	_, _, err = fetchHeavy(t.Context(), server.Client(), "http://127.0.0.1:1/unreachable")
	if err == nil {
		t.Error("fetchHeavy on a closed port returned no error")
	}
}

func TestRunLoad_StopsWhenContextEnds(t *testing.T) {
	t.Parallel()

	server := newStressServer(t)
	metrics := newBenchmarkMetrics()

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	runLoad(ctx, server.Client(), server.URL+"/ok", metrics, 2)

	if metrics.TotalRequests == 0 {
		t.Fatal("runLoad recorded no requests")
	}

	if metrics.Errors5xx != 0 {
		t.Errorf("runLoad recorded %d 5xx against a healthy server", metrics.Errors5xx)
	}
}
