package daemon

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/daemon/internal/types"
)

func TestReleasesToPrune(t *testing.T) {
	tests := []struct {
		name  string
		names []string
		keep  int
		want  []string
	}{
		{
			name:  "fewer than keep prunes nothing",
			names: []string{"100-a", "200-b"},
			keep:  5,
			want:  nil,
		},
		{
			name:  "equal to keep prunes nothing",
			names: []string{"100-a", "200-b"},
			keep:  2,
			want:  nil,
		},
		{
			name:  "keeps newest by release-id order regardless of input order",
			names: []string{"300-c", "100-a", "500-e", "200-b", "400-d"},
			keep:  2,
			want:  []string{"100-a", "200-b", "300-c"},
		},
		{
			name:  "non-conforming name sorts deterministically, not by ReadDir luck",
			names: []string{"legacy", "300-c", "100-a", "200-b"},
			keep:  2,
			// sorted: ["100-a","200-b","300-c","legacy"] -> drop all but last 2.
			want: []string{"100-a", "200-b"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := releasesToPrune(tt.names, tt.keep); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("releasesToPrune(%v, %d) = %v, want %v", tt.names, tt.keep, got, tt.want)
			}
		})
	}
}

func TestAppLocker(t *testing.T) {
	t.Parallel()

	locker := newAppLocker()

	release, acquired := locker.tryAcquire("app1")
	if !acquired {
		t.Fatal("first acquire of app1 should succeed")
	}

	_, again := locker.tryAcquire("app1")
	if again {
		t.Error("second concurrent acquire of app1 should fail fast")
	}

	// A different app is independent.
	releaseOther, otherAcquired := locker.tryAcquire("app2")
	if otherAcquired {
		releaseOther()
	} else {
		t.Error("acquire of app2 should succeed while app1 is held")
	}

	// Releasing app1 lets it be re-acquired.
	release()

	releaseAgain, reacquired := locker.tryAcquire("app1")
	if reacquired {
		releaseAgain()
	} else {
		t.Error("app1 should be re-acquirable after release")
	}
}

// portOf extracts the TCP port an httptest server is listening on.
func portOf(t *testing.T, server *httptest.Server) int {
	t.Helper()

	_, portStr, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatalf("split host port: %v", err)
	}

	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("atoi port: %v", err)
	}

	return port
}

func TestWaitForHealthy(t *testing.T) {
	t.Run("200 on / is healthy", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			writer.WriteHeader(http.StatusOK)
		}))
		defer server.Close()

		err := waitForHealthy(portOf(t, server), "/", 2*time.Second)
		if err != nil {
			t.Errorf("expected healthy, got %v", err)
		}
	})

	t.Run("custom health path is probed", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
			if req.URL.Path == "/healthz" {
				writer.WriteHeader(http.StatusOK)

				return
			}

			writer.WriteHeader(http.StatusNotFound)
		}))
		defer server.Close()

		err := waitForHealthy(portOf(t, server), "/healthz", 2*time.Second)
		if err != nil {
			t.Errorf("expected healthy on /healthz, got %v", err)
		}
	})

	t.Run("port open but 500 fails activation", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			writer.WriteHeader(http.StatusInternalServerError)
		}))
		defer server.Close()
		// Short timeout: a TCP-only gate would pass here; the HTTP gate must not.
		err := waitForHealthy(portOf(t, server), "/", 600*time.Millisecond)
		if err == nil {
			t.Error("expected health check to fail on persistent 500")
		}
	})

	t.Run("nothing listening times out", func(t *testing.T) {
		// Grab a port then release it, so the dial reliably fails.
		port := closedLoopbackPort(t)

		err := waitForHealthy(port, "/", 400*time.Millisecond)
		if err == nil {
			t.Error("expected timeout when nothing is listening")
		}

		if !errors.Is(err, errAppNotHealthy) {
			t.Errorf("err = %v, want errAppNotHealthy", err)
		}
	})

	t.Run("empty path defaults to root", func(t *testing.T) {
		var gotPath string

		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
			gotPath = req.URL.Path

			writer.WriteHeader(http.StatusOK)
		}))
		defer server.Close()

		err := waitForHealthy(portOf(t, server), "", 2*time.Second)
		if err != nil {
			t.Fatalf("expected healthy, got %v", err)
		}

		if gotPath != "/" {
			t.Errorf("empty health path should probe %q, probed %q", "/", gotPath)
		}
	})
}

func TestProcessAlive(t *testing.T) {
	tests := []struct {
		name   string
		pidStr string
		want   bool
	}{
		{"non-numeric", "abc", false},
		{"zero", "0", false},
		{"negative", "-1", false},
		{"empty", "", false},
		{"unlikely-huge-pid", strconv.Itoa(1 << 30), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := processAlive(tt.pidStr); got != tt.want {
				t.Errorf("processAlive(%q) = %v, want %v", tt.pidStr, got, tt.want)
			}
		})
	}
}

func signTestCommand(t *testing.T, secret, cmdType string, args map[string]any, nonce string) types.Command {
	t.Helper()

	cmd := types.Command{
		Type:      cmdType,
		Args:      args,
		Signature: "",
		Timestamp: time.Now().Unix(),
		Nonce:     nonce,
	}

	payload, err := json.Marshal(map[string]any{
		"type":      cmd.Type,
		"args":      cmd.Args,
		"timestamp": cmd.Timestamp,
		"nonce":     cmd.Nonce,
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}

	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)
	cmd.Signature = hex.EncodeToString(mac.Sum(nil))

	return cmd
}

func readAuditEntries(t *testing.T, path string) ([]byte, []AuditEntry) {
	t.Helper()

	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatalf("read audit log %s: %v", path, err)
	}

	lines := strings.Split(strings.TrimSpace(string(data)), "\n")

	entries := make([]AuditEntry, 0, len(lines))
	for _, line := range lines {
		if line == "" {
			continue
		}

		var entry AuditEntry

		unmarshalErr := json.Unmarshal([]byte(line), &entry)
		if unmarshalErr != nil {
			t.Fatalf("unmarshal audit entry %q: %v", line, unmarshalErr)
		}

		entries = append(entries, entry)
	}

	return data, entries
}

func TestSanitizeAuditArgs(t *testing.T) {
	t.Parallel()

	//nolint:gosec // G101: fake fixture values the test proves are redacted.
	input := map[string]any{
		"action":       "set",
		"appName":      "myapp",
		"key":          "DATABASE_URL",
		"tarball":      "/opt/nextdeploy/uploads/app.tar.gz",
		"value":        "postgres://secret",
		"dopplerToken": "dp.st.secret",
	}

	got := sanitizeAuditArgs(input)

	want := map[string]any{
		"action":  "set",
		"appName": "myapp",
		"key":     "DATABASE_URL",
		"tarball": "/opt/nextdeploy/uploads/app.tar.gz",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("sanitizeAuditArgs() = %#v, want %#v", got, want)
	}

	if input["value"] != "postgres://secret" || input["dopplerToken"] != "dp.st.secret" {
		t.Errorf("sanitizeAuditArgs mutated input map in place: %#v", input)
	}

	if sanitizeAuditArgs(nil) != nil {
		t.Error("sanitizeAuditArgs(nil) should return nil")
	}
}

func TestHandleCommandAuditRedactsSecrets(t *testing.T) {
	handler := newTestHandler(t, nil)
	handler.secretsDir = t.TempDir()

	const storedValue = "postgres://fixture-host:5432/appdb"

	// 1. secrets set: raw value must not be logged in args or message.
	setCmd := signTestCommand(t, "test-secret", "secrets", map[string]any{
		"action":  "set",
		"appName": "audit-test-app",
		"key":     "DATABASE_URL",
		"value":   storedValue,
	}, "nonce-set")

	setResp := handler.HandleCommand(setCmd, localSocketIdentity, TransportUnix)
	if !setResp.Success {
		t.Fatalf("secrets set failed: %+v", setResp)
	}

	raw, entries := readAuditEntries(t, handler.auditLogger.path)
	if strings.Contains(string(raw), storedValue) {
		t.Fatalf("audit log leaked secret value on secrets set: %s", string(raw))
	}

	last := entries[len(entries)-1]

	argsMap, ok := last.Args.(map[string]any)
	if !ok {
		t.Fatalf("expected Args map in audit entry, got %T", last.Args)
	}

	if argsMap["key"] != "DATABASE_URL" || argsMap["action"] != "set" {
		t.Errorf("unexpected audit Args: %#v", argsMap)
	}

	if _, hasValue := argsMap["value"]; hasValue {
		t.Errorf("audit Args still contained 'value': %#v", argsMap)
	}

	// 2. secrets get: CLI response must return the secret, audit log must redact it.
	getCmd := signTestCommand(t, "test-secret", "secrets", map[string]any{
		"action":  "get",
		"appName": "audit-test-app",
		"key":     "DATABASE_URL",
	}, "nonce-get")

	getResp := handler.HandleCommand(getCmd, localSocketIdentity, TransportUnix)
	if !getResp.Success || getResp.Message != storedValue {
		t.Fatalf("secrets get = %+v, want success with secret value", getResp)
	}

	raw, entries = readAuditEntries(t, handler.auditLogger.path)
	if strings.Contains(string(raw), storedValue) {
		t.Fatalf("audit log leaked secret value on secrets get: %s", string(raw))
	}

	last = entries[len(entries)-1]
	if last.ErrorDetails != "secret value retrieved" {
		t.Errorf("secrets get ErrorDetails = %q, want %q", last.ErrorDetails, "secret value retrieved")
	}

	// 3. secrets list: CLI gets key list, audit log gets fixed summary.
	listCmd := signTestCommand(t, "test-secret", "secrets", map[string]any{
		"action":  "list",
		"appName": "audit-test-app",
	}, "nonce-list")

	listResp := handler.HandleCommand(listCmd, localSocketIdentity, TransportUnix)
	if !listResp.Success || listResp.Message != "DATABASE_URL" {
		t.Fatalf("secrets list = %+v, want success with DATABASE_URL", listResp)
	}

	_, entries = readAuditEntries(t, handler.auditLogger.path)

	last = entries[len(entries)-1]
	if last.ErrorDetails != "secret keys listed" {
		t.Errorf("secrets list ErrorDetails = %q, want %q", last.ErrorDetails, "secret keys listed")
	}

	// 4. secrets get for missing key: failure details are preserved.
	missingCmd := signTestCommand(t, "test-secret", "secrets", map[string]any{
		"action":  "get",
		"appName": "audit-test-app",
		"key":     "DOES_NOT_EXIST",
	}, "nonce-missing")

	missingResp := handler.HandleCommand(missingCmd, localSocketIdentity, TransportUnix)
	if missingResp.Success {
		t.Fatalf("expected missing secret lookup to fail, got %+v", missingResp)
	}

	_, entries = readAuditEntries(t, handler.auditLogger.path)

	last = entries[len(entries)-1]
	if last.Result != "false" || !strings.Contains(last.ErrorDetails, "not found") {
		t.Errorf("missing secret audit entry = %+v, want Result=false and ErrorDetails containing 'not found'", last)
	}
}
