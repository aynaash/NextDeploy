package daemon

import (
	"os"
	"strings"
	"testing"
)

// auditLines returns the audit entries written so far, or none if the log
// does not exist yet.
func auditLines(t *testing.T, logger *AuditLogger) []AuditEntry {
	t.Helper()

	_, err := os.Stat(logger.path)
	if os.IsNotExist(err) {
		return nil
	}

	_, entries := readAuditEntries(t, logger.path)

	return entries
}

// requireOneRejection asserts exactly one new audit line, a failure whose
// details carry reason.
func requireOneRejection(t *testing.T, handler *CommandHandler, before int, reason string) AuditEntry {
	t.Helper()

	entries := auditLines(t, handler.auditLogger)
	if len(entries) != before+1 {
		t.Fatalf("audit lines = %d, want %d (one for the %q rejection)", len(entries), before+1, reason)
	}

	last := entries[len(entries)-1]
	if last.Result != "false" || !strings.Contains(last.ErrorDetails, reason) {
		t.Fatalf("audit entry = %+v, want a failure mentioning %q", last, reason)
	}

	return last
}

func TestHandleCommandAuditsBadSignature(t *testing.T) {
	t.Parallel()

	handler := newTestHandler(t, nil)
	cmd := signTestCommand(t, "wrong-secret", "secrets", map[string]any{"value": "s3cret"}, "nonce-bad-sig")

	resp := handler.HandleCommand(cmd, localSocketIdentity, TransportUnix)
	if resp.Success {
		t.Fatal("a forged command was accepted")
	}

	entry := requireOneRejection(t, handler, 0, "invalid command signature")
	if entry.Args != nil {
		t.Errorf("unsigned command args were recorded: %#v", entry.Args)
	}
}

func TestHandleCommandAuditsReplay(t *testing.T) {
	t.Parallel()

	handler := newTestHandler(t, nil)
	cmd := signTestCommand(t, "test-secret", "status", map[string]any{}, "nonce-replayed")

	// The first send is dispatched (and audited) whatever status answers.
	handler.HandleCommand(cmd, localSocketIdentity, TransportUnix)

	before := len(auditLines(t, handler.auditLogger))

	replayed := handler.HandleCommand(cmd, localSocketIdentity, TransportUnix)
	if replayed.Success {
		t.Fatal("a replayed command was accepted")
	}

	requireOneRejection(t, handler, before, "replay protection")
}

func TestHandleCommandAuditsRateLimit(t *testing.T) {
	t.Parallel()

	handler := newTestHandler(t, nil)
	handler.rateLimiter = NewRateLimiter(0, 0)

	cmd := signTestCommand(t, "test-secret", "secrets",
		map[string]any{"action": "set", "appName": "a", "key": "K", "value": "s3cret"}, "nonce-rate")

	resp := handler.HandleCommand(cmd, localSocketIdentity, TransportUnix)
	if resp.Success {
		t.Fatal("an over-limit command was accepted")
	}

	entry := requireOneRejection(t, handler, 0, "rate limit exceeded")

	args, ok := entry.Args.(map[string]any)
	if !ok || args["key"] != "K" {
		t.Errorf("signed rejection args = %#v, want the sanitized args", entry.Args)
	}

	if _, leaked := args["value"]; leaked {
		t.Errorf("rejection audit recorded a secret value: %#v", args)
	}
}

func TestHandleCommandAuditsIPRejection(t *testing.T) {
	t.Parallel()

	handler := newTestHandler(t, []string{"203.0.113.0/24"})
	cmd := signedCommand(t, "test-secret", "nonce-ip")

	resp := handler.HandleCommand(cmd, "198.51.100.7:40000", TransportTCP)
	if resp.Success {
		t.Fatal("a command from outside the allow-list was accepted")
	}

	entry := requireOneRejection(t, handler, 0, "IP not whitelisted")
	if entry.ClientIdentity != "198.51.100.7:40000" {
		t.Errorf("client identity = %q", entry.ClientIdentity)
	}
}

// TestLogRejectionLimitsFlood: unsigned junk from one peer is written up to
// the burst, then counted, and the count is reported on the next line
// written. Signed rejections keep their own budget.
func TestLogRejectionLimitsFlood(t *testing.T) {
	t.Parallel()

	logger := NewAuditLogger(t.TempDir() + "/audit.log")
	longType := strings.Repeat("x", 500)

	for range rejectionAuditBurstPerHost + 5 {
		logger.LogRejection(longType, localSocketIdentity, "invalid command signature")
	}

	entries := auditLines(t, logger)
	if len(entries) != rejectionAuditBurstPerHost {
		t.Fatalf("audit lines = %d, want the burst %d", len(entries), rejectionAuditBurstPerHost)
	}

	if got := len(entries[0].CommandType); got > unverifiedCommandTypeMax+3 {
		t.Errorf("unverified command type kept %d bytes", got)
	}

	logger.LogSignedRejection("status", localSocketIdentity, "rate limit exceeded", nil)

	entries = auditLines(t, logger)

	last := entries[len(entries)-1]
	if !strings.Contains(last.ErrorDetails, "5 earlier rejections not logged") {
		t.Errorf("signed rejection details = %q, want the suppressed count", last.ErrorDetails)
	}
}

func TestRejectionAuditKey(t *testing.T) {
	t.Parallel()

	if rejectionAuditKey("unsigned", "198.51.100.7:1") != rejectionAuditKey("unsigned", "198.51.100.7:2") {
		t.Error("two ports of one host got different rejection budgets")
	}

	if rejectionAuditKey("signed", localSocketIdentity) == rejectionAuditKey("unsigned", localSocketIdentity) {
		t.Error("signed and unsigned rejections share a budget")
	}
}

// TestLogRejectionWithoutLogger: a handler built without a logger (as some
// tests build one) still rejects instead of crashing.
func TestLogRejectionWithoutLogger(t *testing.T) {
	t.Parallel()

	var logger *AuditLogger

	logger.LogRejection("status", localSocketIdentity, "invalid command signature")
	logger.LogSignedRejection("status", localSocketIdentity, "rate limit exceeded", nil)
	new(AuditLogger).LogRejection("status", localSocketIdentity, "invalid command signature")
}
