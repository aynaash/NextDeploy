// Package daemon is the main daemon at vps.
package daemon

import (
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"time"
)

const (
	// auditLogDirPerm and auditLogFilePerm keep the audit trail readable by
	// root (and the daemon's group for the directory) only.
	auditLogDirPerm  = 0o750
	auditLogFilePerm = 0o600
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
}

func NewAuditLogger(path string) *AuditLogger {
	// Ensure log directory exists. A failure here is not fatal: Log reports
	// each write it cannot make.
	err := os.MkdirAll(filepath.Dir(path), auditLogDirPerm)
	if err != nil {
		log.Printf("[audit] Error creating audit log directory: %v", err)
	}

	return &AuditLogger{path: path}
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
