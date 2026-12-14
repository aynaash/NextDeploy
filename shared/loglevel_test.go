package shared

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

// The process level is global, so these tests don't run in parallel.

// A package logger made before the command picks its level (at init time)
// still follows it, and so do its Indent and WithPrefix children.
func TestDefaultLevel_FollowedByPackageLoggers(t *testing.T) {
	var buf bytes.Buffer

	log := PackageLogger("loglevel-test", "LVL")
	log.SetOutput(&buf)

	children := []*Logger{log, log.Indent(), log.WithPrefix("child")}

	previous := SetDefaultLevel(LevelInfo)
	defer SetDefaultLevel(previous)

	for _, child := range children {
		child.SetOutput(&buf)
		child.Debug("hidden-detail")
		child.Info("shown-step")
	}

	if strings.Contains(buf.String(), "hidden-detail") {
		t.Errorf("debug line written at the Info default:\n%s", buf.String())
	}

	if got := strings.Count(buf.String(), "shown-step"); got != len(children) {
		t.Errorf("%d info lines, want %d:\n%s", got, len(children), buf.String())
	}

	buf.Reset()
	SetDefaultLevel(LevelDebug)

	log.Debug("verbose-detail")

	if !strings.Contains(buf.String(), "verbose-detail") {
		t.Errorf("debug line missing at the Debug default:\n%s", buf.String())
	}
}

// SetDefaultLevel returns the level it replaced, so a command can restore it.
func TestSetDefaultLevel_ReturnsPrevious(t *testing.T) {
	previous := SetDefaultLevel(LevelWarn)
	defer SetDefaultLevel(previous)

	if got := SetDefaultLevel(LevelError); got != LevelWarn {
		t.Errorf("SetDefaultLevel returned %v, want %v", got, LevelWarn)
	}

	if got := DefaultLevel(); got != LevelError {
		t.Errorf("DefaultLevel = %v, want %v", got, LevelError)
	}
}

// A logger with its own level (New, or after SetLevel) ignores the default.
func TestDefaultLevel_ExplicitLevelWins(t *testing.T) {
	var buf bytes.Buffer

	previous := SetDefaultLevel(LevelError)
	defer SetDefaultLevel(previous)

	New(&buf, "", 0, LevelDebug).Debug("own-level")

	pinned := DefaultLogger()
	pinned.SetOutput(&buf)
	pinned.SetLevel(LevelDebug)
	pinned.Debug("pinned-level")

	if !strings.Contains(buf.String(), "own-level") || !strings.Contains(buf.String(), "pinned-level") {
		t.Errorf("explicit level overridden by the default:\n%s", buf.String())
	}

	if DefaultLogger().logger.Writer() != os.Stderr {
		t.Error("DefaultLogger must write to stderr")
	}
}
