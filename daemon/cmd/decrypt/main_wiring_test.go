package main

import (
	"io"
	"os"
	"path/filepath"
	"testing"
)

// TestMain_WiresRealDependencies runs main end to end in an empty directory
// with a home that holds no master key: it must use the real secret manager
// and os.UserHomeDir, and print the missing-key failure to stdout.
//
// Not parallel: it changes the working directory, HOME and os.Stdout.
func TestMain_WiresRealDependencies(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Chdir(t.TempDir())

	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	orig := os.Stdout
	os.Stdout = writer

	t.Cleanup(func() { os.Stdout = orig })

	main()

	os.Stdout = orig

	err = writer.Close()
	if err != nil {
		t.Fatal(err)
	}

	got, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}

	keyPath := filepath.Join(home, "app", ".nextdeploykeys", "master.key")
	want := "Failed to read encryption key from " + keyPath + ": open " + keyPath + ": no such file or directory\n"

	if string(got) != want {
		t.Fatalf("main printed %q, want %q", got, want)
	}
}
