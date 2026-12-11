package cachehandler

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestWireCannotWriteTheHandler leaves server.js untouched when the handler
// file can't be written beside it.
func TestWireCannotWriteTheHandler(t *testing.T) {
	t.Parallel()

	dir := writeApp(t, cjsServerJS, `{}`)

	err := os.Mkdir(filepath.Join(dir, FileName), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = Wire(dir, "shop")
	if err == nil || !strings.Contains(err.Error(), "write "+FileName) {
		t.Fatalf("err = %v", err)
	}

	if readFile(t, filepath.Join(dir, "server.js")) != cjsServerJS {
		t.Error("server.js changed although the handler was not written")
	}
}

// TestUnwireFailures reports a server.js it can't read and a handler it
// can't remove, instead of claiming the tree is clean.
func TestUnwireFailures(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	err := os.Mkdir(filepath.Join(dir, "server.js"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = Unwire(dir)
	if err == nil || !strings.HasPrefix(err.Error(), "read ") {
		t.Errorf("server.js is a directory: %v", err)
	}

	dir = writeApp(t, cjsServerJS, `{}`)

	err = os.MkdirAll(filepath.Join(dir, FileName, "child"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = Unwire(dir)
	if err == nil || !strings.Contains(err.Error(), "remove "+FileName) {
		t.Errorf("handler can't be removed: %v", err)
	}
}

func TestWriteIfChangedReportsAFailedWrite(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "missing", "server.js")

	err := writeIfChanged(path, "a", "b", 0o600)
	if !errors.Is(err, os.ErrNotExist) || !strings.HasPrefix(err.Error(), "write ") {
		t.Errorf("err = %v", err)
	}

	// Nothing to change: nothing is written, so no error.
	err = writeIfChanged(path, "a", "a", 0o600)
	if err != nil {
		t.Errorf("unchanged: %v", err)
	}
}

// TestValidateRedisURLNotAURL never echoes the value, which may hold a password.
func TestValidateRedisURLNotAURL(t *testing.T) {
	t.Parallel()

	err := ValidateRedisURL("redis://:s3cret@%zz")
	if !errors.Is(err, ErrRedisURL) || !strings.Contains(err.Error(), "not a URL") || strings.Contains(err.Error(), "s3cret") {
		t.Errorf("err = %v", err)
	}
}
