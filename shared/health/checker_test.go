package health

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

const testInterval = 5 * time.Millisecond

func TestProbe(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/down" {
			writer.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	t.Cleanup(server.Close)

	err := probe(t.Context(), server.Client(), server.URL+"/up")
	if err != nil {
		t.Errorf("probe(/up) = %v, want nil", err)
	}

	err = probe(t.Context(), server.Client(), server.URL+"/down")
	if !errors.Is(err, errUnhealthy) {
		t.Errorf("probe(/down) = %v, want errUnhealthy", err)
	}

	err = probe(t.Context(), server.Client(), "://bad")
	if err == nil {
		t.Error("probe accepted a malformed URL")
	}

	err = probe(t.Context(), server.Client(), "http://127.0.0.1:1/")
	if err == nil {
		t.Error("probe on a closed port returned nil")
	}
}

func TestPollUntilHealthy_BecomesHealthy(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		// Unhealthy for the first two probes, then healthy.
		if calls.Add(1) <= 2 {
			writer.WriteHeader(http.StatusBadGateway)
		}
	}))
	t.Cleanup(server.Close)

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()

	if !pollUntilHealthy(ctx, server.Client(), server.URL, testInterval) {
		t.Fatal("pollUntilHealthy gave up on an endpoint that recovered")
	}

	if got := calls.Load(); got != 3 {
		t.Errorf("probes = %d, want 3", got)
	}
}

func TestPollUntilHealthy_GivesUpWhenContextEnds(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(server.Close)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()

	if pollUntilHealthy(ctx, server.Client(), server.URL, testInterval) {
		t.Fatal("pollUntilHealthy reported a failing endpoint healthy")
	}
}

// The first probe waits a full pollInterval, so a shorter timeout fails
// without sending anything.
func TestCheckWithTimeout_ExpiresBeforeFirstProbe(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		calls.Add(1)
	}))
	t.Cleanup(server.Close)

	if CheckWithTimeout(server.URL, 20*time.Millisecond) {
		t.Error("CheckWithTimeout reported healthy before any probe")
	}

	if got := calls.Load(); got != 0 {
		t.Errorf("probes = %d, want 0", got)
	}
}
