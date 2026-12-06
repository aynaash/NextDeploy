// Package logging builds the daemon's logger, which writes to stdout and,
// when the log directory is usable, to a log file as well.
package logging

import (
	"io"
	"log"
	"os"
	"path/filepath"

	"github.com/aynaash/nextdeploy/daemon/internal/types"
)

const (
	// logDirMode lets the daemon's group read logs; others get nothing.
	logDirMode = 0o750
	// logFileMode keeps the log file owner-only: it can carry deploy details.
	logFileMode = 0o600
)

// SetupLogger returns a logger writing to stdout and, if possible, to
// config.LogDir/config.LogFileName. When the file cannot be opened it logs a
// warning and falls back to stdout only.
func SetupLogger(config types.LoggerConfig) *log.Logger {
	return log.New(logWriter(config), "NEXTDEPLOY: ", log.LstdFlags|log.Lshortfile)
}

// logWriter returns stdout teed into the log file, or stdout alone when the
// log directory or file is unusable.
func logWriter(config types.LoggerConfig) io.Writer {
	err := os.MkdirAll(config.LogDir, logDirMode)
	if err != nil {
		log.Printf("Warning: failed to create log directory %q: %v — logging to stdout only\n", config.LogDir, err)

		return os.Stdout
	}

	logFilePath := filepath.Join(config.LogDir, config.LogFileName)

	// #nosec G304
	logFile, err := os.OpenFile(logFilePath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, logFileMode)
	if err != nil {
		log.Printf("Warning: failed to open log file %q: %v — logging to stdout only\n", logFilePath, err)

		return os.Stdout
	}

	return io.MultiWriter(os.Stdout, logFile)
}

// LogInfo logs message at INFO level.
func LogInfo(logger *log.Logger, _ types.LoggerConfig, message string) {
	logger.Println("INFO:", message)
}

// LogError logs message at ERROR level.
func LogError(logger *log.Logger, _ types.LoggerConfig, message string) {
	logger.Println("ERROR:", message)
}
