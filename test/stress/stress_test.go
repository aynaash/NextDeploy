package stress

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

const (
	clusterProbeAddr = "127.0.0.1:2201"
	lbHealthURL      = "http://127.0.0.1:8080/lb-healthz"
	lbHeavyURL       = "http://127.0.0.1:8080/api/heavy-ssr"
	lbProbeTimeout   = 5 * time.Second
)

// errHostNotLoopback rejects an SSH host key from anywhere but the local
// Docker test cluster.
var errHostNotLoopback = errors.New("ssh host key accepted only from loopback test nodes")

// BenchmarkMetrics records latency and status codes during high-concurrency runs.
type BenchmarkMetrics struct {
	TotalRequests uint64
	Success200    uint64
	Errors5xx     uint64
	OtherCodes    uint64
	Latencies     []time.Duration
	NodeHits      map[string]uint64
	mu            sync.Mutex
}

// newBenchmarkMetrics returns empty metrics ready to record.
func newBenchmarkMetrics() *BenchmarkMetrics {
	return &BenchmarkMetrics{
		TotalRequests: 0,
		Success200:    0,
		Errors5xx:     0,
		OtherCodes:    0,
		Latencies:     nil,
		NodeHits:      make(map[string]uint64),
		mu:            sync.Mutex{},
	}
}

func (m *BenchmarkMetrics) Record(statusCode int, duration time.Duration, hostname string) {
	atomic.AddUint64(&m.TotalRequests, 1)

	switch {
	case statusCode == http.StatusOK:
		atomic.AddUint64(&m.Success200, 1)
	case statusCode >= http.StatusInternalServerError:
		atomic.AddUint64(&m.Errors5xx, 1)
	default:
		atomic.AddUint64(&m.OtherCodes, 1)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	m.Latencies = append(m.Latencies, duration)
	if hostname != "" {
		m.NodeHits[hostname]++
	}
}

func (m *BenchmarkMetrics) Summary() string {
	m.mu.Lock()
	defer m.mu.Unlock()

	if len(m.Latencies) == 0 {
		return "No requests recorded"
	}

	slices.Sort(m.Latencies)

	var sum time.Duration
	for _, latency := range m.Latencies {
		sum += latency
	}

	avg := sum / time.Duration(len(m.Latencies))
	p50 := m.Latencies[len(m.Latencies)*50/100]
	p95 := m.Latencies[len(m.Latencies)*95/100]
	p99 := m.Latencies[len(m.Latencies)*99/100]
	maxLatency := m.Latencies[len(m.Latencies)-1]

	return fmt.Sprintf(
		"Total: %d | 200 OK: %d (%.2f%%) | 5xx Errors: %d | Avg: %v | p50: %v | p95: %v | p99: %v | Max: %v",
		m.TotalRequests,
		m.Success200,
		float64(m.Success200)/float64(m.TotalRequests)*100,
		m.Errors5xx,
		avg,
		p50,
		p95,
		p99,
		maxLatency,
	)
}

// loopbackHostKey accepts any host key, but only from a loopback address:
// the Docker test cluster regenerates its keys on every start, so there is
// nothing to pin, and refusing non-local hosts keeps a misconfigured address
// from trusting a real machine.
func loopbackHostKey(_ string, remote net.Addr, _ ssh.PublicKey) error {
	tcpAddr, isTCP := remote.(*net.TCPAddr)
	if !isTCP || !tcpAddr.IP.IsLoopback() {
		return fmt.Errorf("%w: %v", errHostNotLoopback, remote)
	}

	return nil
}

// closeOrLog closes closer and logs, rather than fails on, an error: these
// are read-side closes after the test has its answer.
func closeOrLog(t *testing.T, closer io.Closer, what string) {
	t.Helper()

	err := closer.Close()
	if err != nil {
		t.Logf("close %s: %v", what, err)
	}
}

// getStatus GETs url and returns the status code, draining nothing.
func getStatus(ctx context.Context, client *http.Client, url string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return 0, fmt.Errorf("build request %s: %w", url, err)
	}

	resp, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("get %s: %w", url, err)
	}

	err = resp.Body.Close()
	if err != nil {
		return resp.StatusCode, fmt.Errorf("close %s body: %w", url, err)
	}

	return resp.StatusCode, nil
}

// heavyPayload is what the test app's /api/heavy-ssr route returns.
type heavyPayload struct {
	Hostname string `json:"hostname"`
	Release  string `json:"release"`
}

// decodeHostname returns the serving node from a heavy-ssr body, or "" when
// the body is not the expected JSON (an error page, say).
func decodeHostname(body []byte) string {
	var payload heavyPayload

	err := json.Unmarshal(body, &payload)
	if err != nil {
		return ""
	}

	return payload.Hostname
}

// fetchHeavy GETs url and returns the status code and the node that served it.
func fetchHeavy(ctx context.Context, client *http.Client, url string) (status int, hostname string, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return 0, "", fmt.Errorf("build request %s: %w", url, err)
	}

	resp, err := client.Do(req)
	if err != nil {
		return 0, "", fmt.Errorf("get %s: %w", url, err)
	}

	defer func() {
		closeErr := resp.Body.Close()
		if closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close %s body: %w", url, closeErr))
		}
	}()

	// A truncated body still counts by its status code; it just names no node.
	body, readErr := io.ReadAll(resp.Body)
	if readErr == nil {
		hostname = decodeHostname(body)
	}

	return resp.StatusCode, hostname, nil
}

// TestClusterConnectivity verifies that all 3 container nodes and the NGINX LB are operational.
func TestClusterConnectivity(t *testing.T) {
	keyBytes, err := os.ReadFile("test_ed25519")
	if err != nil {
		t.Skipf("Skipping live cluster test (test_ed25519 not found; run with Docker cluster active): %v", err)
	}

	// Quick check if cluster port is open before running subtests.
	dialer := &net.Dialer{Timeout: 1 * time.Second}

	conn, err := dialer.DialContext(t.Context(), "tcp", clusterProbeAddr)
	if err != nil {
		t.Skipf("Cluster nodes not running on %s (%v). Run ./scripts/run-linux-stress-test.sh to start the cluster.",
			clusterProbeAddr, err)
	}

	closeOrLog(t, conn, "cluster probe")

	signer, err := ssh.ParsePrivateKey(keyBytes)
	if err != nil {
		t.Fatalf("Failed to parse private key: %v", err)
	}

	sshConfig := &ssh.ClientConfig{
		User:            "root",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: loopbackHostKey,
		Timeout:         3 * time.Second,
	}

	for _, node := range []struct {
		name string
		port int
	}{
		{"web-01", 2201},
		{"web-02", 2202},
		{"web-03", 2203},
	} {
		t.Run(node.name, func(t *testing.T) {
			checkNodeVersion(t, sshConfig, node.name, node.port)
		})
	}

	// Verify NGINX Load Balancer health.
	t.Run("load-balancer", func(t *testing.T) {
		client := &http.Client{Timeout: lbProbeTimeout}

		status, statusErr := getStatus(t.Context(), client, lbHealthURL)
		if statusErr != nil {
			t.Fatalf("Load balancer %s unreachable: %v", lbHealthURL, statusErr)
		}

		if status != http.StatusOK {
			t.Fatalf("Load balancer health check failed with status: %d", status)
		}

		t.Log("Load balancer is healthy (HTTP 200)")
	})
}

// checkNodeVersion runs `nextdeployd version` on one cluster node over SSH.
func checkNodeVersion(t *testing.T, sshConfig *ssh.ClientConfig, name string, port int) {
	t.Helper()

	addr := fmt.Sprintf("127.0.0.1:%d", port)

	client, err := ssh.Dial("tcp", addr, sshConfig)
	if err != nil {
		t.Fatalf("SSH connection to %s (%s) failed: %v", name, addr, err)
	}

	defer closeOrLog(t, client, "ssh client "+name)

	session, err := client.NewSession()
	if err != nil {
		t.Fatalf("Failed to create SSH session on %s: %v", name, err)
	}

	defer closeOrLog(t, session, "ssh session "+name)

	output, err := session.CombinedOutput("/usr/local/bin/nextdeployd version")
	if err != nil {
		t.Fatalf("Failed to execute nextdeployd version on %s: %v\nOutput: %s", name, err, output)
	}

	t.Logf("Node %s active: %s", name, string(output))
}

// TestZeroDowntimeHighConcurrency blasts requests at the load balancer while verifying 0% 5xx errors.
func TestZeroDowntimeHighConcurrency(t *testing.T) {
	_, err := getStatus(t.Context(), &http.Client{Timeout: lbProbeTimeout}, lbHealthURL)
	if err != nil {
		t.Skip("Load balancer not running, skipping stress load test")
	}

	metrics := newBenchmarkMetrics()

	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			MaxIdleConns:        500,
			MaxIdleConnsPerHost: 200,
			IdleConnTimeout:     60 * time.Second,
		},
	}

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	concurrency := 40

	t.Logf("Firing sustained concurrency load (%d workers) at http://127.0.0.1:8080...", concurrency)

	runLoad(ctx, client, lbHeavyURL, metrics, concurrency)

	t.Log("=== STRESS BENCHMARK RESULTS ===")
	t.Logf("%s", metrics.Summary())
	t.Logf("Traffic Distribution Across Cluster Nodes: %+v", metrics.NodeHits)

	if metrics.Errors5xx > 0 {
		t.Errorf("FAIL: Encountered %d 5xx errors during high-concurrency run!", metrics.Errors5xx)
	}
}

// runLoad keeps workers requesting url until ctx ends. ctx only stops
// new requests: in-flight ones run to completion (bounded by the client
// timeout), so the end of the run is not miscounted as 5xx errors.
func runLoad(ctx context.Context, client *http.Client, url string, metrics *BenchmarkMetrics, workers int) {
	requestCtx := context.WithoutCancel(ctx)

	var group sync.WaitGroup

	for range workers {
		group.Go(func() {
			for ctx.Err() == nil {
				start := time.Now()
				status, hostname, reqErr := fetchHeavy(requestCtx, client, url)
				elapsed := time.Since(start)

				if reqErr != nil {
					metrics.Record(http.StatusInternalServerError, elapsed, "error")

					continue
				}

				metrics.Record(status, elapsed, hostname)
			}
		})
	}

	group.Wait()
}
