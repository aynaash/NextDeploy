// Package daemon is the main daemon at vps.
package daemon

import (
	"encoding/json"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"
)

const (
	// auditLogDirPerm and auditLogFilePerm keep the audit trail readable by
	// root (and the daemon's group for the directory) only.
	auditLogDirPerm  = 0o750
	auditLogFilePerm = 0o600

	// Rejected commands are written at most this fast, per peer host and
	// overall. An unsigned rejection costs the sender nothing, and the app
	// user can reach the Unix socket, so without a limit junk could fill the
	// disk the audit log is on.
	rejectionAuditRatePerHost  = 1
	rejectionAuditBurstPerHost = 30
	rejectionAuditRateTotal    = 10
	rejectionAuditBurstTotal   = 200
	// unverifiedCommandTypeMax bounds the command type recorded for a command
	// whose signature was not checked: it is whatever the sender wrote.
	unverifiedCommandTypeMax = 64
)

type AuditEntry struct {
	Timestamp      time.Time `json:"timestamp"`
	CommandType    string    `json:"command_type"`
	ClientIdentity string    `json:"client_identity"`
	Result         string    `json:"result"`
	ErrorDetails   string    `json:"error_details,omitempty"`
	Args           any       `json:"args,omitempty"`
}

type AuditLogger struct {
	path string
	// rejectionsPerHost and rejectionsTotal limit LogRejection; suppressed
	// counts the rejections they dropped since the last one written.
	rejectionsPerHost *RateLimiter
	rejectionsTotal   *RateLimiter
	suppressed        atomic.Int64
}

func NewAuditLogger(path string) *AuditLogger {
	// Ensure log directory exists. A failure here is not fatal: Log reports
	// each write it cannot make.
	err := os.MkdirAll(filepath.Dir(path), auditLogDirPerm)
	if err != nil {
		log.Printf("[audit] Error creating audit log directory: %v", err)
	}

	return &AuditLogger{
		path:              path,
		rejectionsPerHost: NewRateLimiter(rejectionAuditRatePerHost, rejectionAuditBurstPerHost),
		rejectionsTotal:   NewRateLimiter(rejectionAuditRateTotal, rejectionAuditBurstTotal),
		suppressed:        atomic.Int64{},
	}
}

// LogRejection records a command refused before its signature was verified
// (IP allow-list or signature). Its args are not recorded and its command
// type, whatever the sender wrote, is truncated. Rejections beyond the
// rejection rate limit are counted, not written, and the count is added to
// the next one that is written.
func (al *AuditLogger) LogRejection(cmdType, clientIdentity, reason string) {
	if len(cmdType) > unverifiedCommandTypeMax {
		cmdType = cmdType[:unverifiedCommandTypeMax] + "..."
	}

	al.writeRejection(rejectionAuditKey("unsigned", clientIdentity), cmdType, clientIdentity, reason, nil)
}

// LogSignedRejection records a signed command refused before it ran (rate
// limit or replay), with its sanitized args. Signed rejections have their
// own budget, so unsigned junk cannot crowd them out.
func (al *AuditLogger) LogSignedRejection(cmdType, clientIdentity, reason string, args map[string]any) {
	al.writeRejection(rejectionAuditKey("signed", clientIdentity), cmdType, clientIdentity, reason,
		sanitizeAuditArgs(args))
}

// rejectionAuditKey buckets rejections by kind and peer host: a TCP peer's
// port changes on every connection.
func rejectionAuditKey(kind, clientIdentity string) string {
	host := clientIdentity

	splitHost, _, err := net.SplitHostPort(clientIdentity)
	if err == nil {
		host = splitHost
	}

	return kind + "|" + host
}

// Log appends one JSON line to the audit log. Audit failures are logged, not
// returned: they must never block the command they describe. A zero
// Timestamp is stamped with the current time in the written record only; the
// caller's entry is not modified.
func (al *AuditLogger) Log(entry *AuditEntry) {
	record := *entry
	if record.Timestamp.IsZero() {
		record.Timestamp = time.Now()
	}

	data, err := json.Marshal(&record)
	if err != nil {
		log.Printf("[audit] Error marshaling audit entry: %v", err)

		return
	}

	al.appendLine(append(data, '\n'))
}

// writeRejection writes one rejection under the rate limit for key.
func (al *AuditLogger) writeRejection(key, cmdType, clientIdentity, reason string, args map[string]any) {
	// A logger not built by NewAuditLogger (a bare handler in a test) has
	// nowhere to write and no limits.
	if al == nil || al.rejectionsPerHost == nil || al.rejectionsTotal == nil {
		return
	}

	if !al.rejectionsPerHost.Allow(key) || !al.rejectionsTotal.Allow("") {
		al.suppressed.Add(1)

		return
	}

	details := "rejected: " + reason
	if dropped := al.suppressed.Swap(0); dropped > 0 {
		details += fmt.Sprintf(" (%d earlier rejections not logged: rejection audit rate limit)", dropped)
	}

	var recorded any
	if args != nil {
		recorded = args
	}

	al.Log(&AuditEntry{
		Timestamp:      time.Time{},
		CommandType:    cmdType,
		ClientIdentity: clientIdentity,
		Result:         "false",
		ErrorDetails:   details,
		Args:           recorded,
	})
}

// appendLine writes one record with O_APPEND so history is kept.
func (al *AuditLogger) appendLine(line []byte) {
	// #nosec G304 -- the audit path comes from daemon config, not from clients.
	file, err := os.OpenFile(al.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, auditLogFilePerm)
	if err != nil {
		log.Printf("[audit] Error opening audit log: %v", err)

		return
	}

	_, writeErr := file.Write(line)
	if writeErr != nil {
		log.Printf("[audit] Error writing audit log: %v", writeErr)
	}

	closeErr := file.Close()
	if closeErr != nil {
		log.Printf("[audit] Error closing audit log: %v", closeErr)
	}
}
