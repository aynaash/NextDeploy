package shared

import "sync"

// processLevel is the minimum level of every Logger made by DefaultLogger or
// PackageLogger that has not had SetLevel called. Debug unless a command
// quiets it: `ship` sets Info and lets -v bring Debug back.
type processLevel struct {
	mu    sync.RWMutex
	level LogLevel
}

//nolint:gochecknoglobals // one level per process: the package loggers are made at init time.
var defaultLevel = &processLevel{mu: sync.RWMutex{}, level: LevelDebug}

// DefaultLevel returns the process default log level.
func DefaultLevel() LogLevel {
	defaultLevel.mu.RLock()
	defer defaultLevel.mu.RUnlock()

	return defaultLevel.level
}

// SetDefaultLevel sets the process default log level and returns the one it
// replaces, so a caller can restore it:
//
//	defer shared.SetDefaultLevel(shared.SetDefaultLevel(shared.LevelInfo))
func SetDefaultLevel(level LogLevel) LogLevel {
	defaultLevel.mu.Lock()
	defer defaultLevel.mu.Unlock()

	previous := defaultLevel.level
	defaultLevel.level = level

	return previous
}
