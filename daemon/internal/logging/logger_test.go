package logging

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/daemon/internal/types"
)

func loggerConfig(dir string) types.LoggerConfig {
	return types.LoggerConfig{LogDir: dir, LogFileName: "daemon.log", MaxFileSize: 0, MaxBackups: 0}
}

func TestSetupLogger_WritesToLogFile(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "logs")
	cfg := loggerConfig(dir)

	logger := SetupLogger(cfg)
	LogInfo(logger, cfg, "deploy started")
	LogError(logger, cfg, "deploy failed")

	path := filepath.Join(dir, "daemon.log")

	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatalf("read log file: %v", err)
	}

	for _, want := range []string{"NEXTDEPLOY: ", "INFO: deploy started", "ERROR: deploy failed"} {
		if !strings.Contains(string(data), want) {
			t.Errorf("log file missing %q:\n%s", want, data)
		}
	}

	for _, check := range []struct {
		path string
		want os.FileMode
	}{
		{path: dir, want: logDirMode},
		{path: path, want: logFileMode},
	} {
		info, statErr := os.Stat(check.path)
		if statErr != nil {
			t.Fatalf("stat %s: %v", check.path, statErr)
		}

		// The umask may narrow the mode further, never widen it.
		if got := info.Mode().Perm(); got&^check.want != 0 {
			t.Errorf("%s mode = %o, wider than %o", check.path, got, check.want)
		}
	}
}

func TestLogWriter_FallsBackToStdout(t *testing.T) {
	t.Parallel()

	// A regular file where the log directory should be: MkdirAll fails.
	blocker := filepath.Join(t.TempDir(), "not-a-dir")

	err := os.WriteFile(blocker, []byte("x"), 0o600)
	if err != nil {
		t.Fatalf("write blocker: %v", err)
	}

	if got := logWriter(loggerConfig(filepath.Join(blocker, "logs"))); got != os.Stdout {
		t.Errorf("unusable log dir: writer = %T, want os.Stdout", got)
	}

	// The log file name is an existing directory: OpenFile fails.
	dir := t.TempDir()

	err = os.Mkdir(filepath.Join(dir, "daemon.log"), 0o750)
	if err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	if got := logWriter(loggerConfig(dir)); got != os.Stdout {
		t.Errorf("unopenable log file: writer = %T, want os.Stdout", got)
	}
}

func TestLogLevels(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	logger := log.New(&buf, "", 0)
	cfg := loggerConfig("")

	LogInfo(logger, cfg, "a")
	LogError(logger, cfg, "b")

	if got := buf.String(); got != "INFO: a\nERROR: b\n" {
		t.Errorf("log output = %q", got)
	}
}
