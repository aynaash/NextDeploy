//go:build sim

package sim

import (
	"fmt"
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "ndsim-")
	if err != nil {
		writeStderr(fmt.Sprintf("sim: temp dir: %v", err))
		os.Exit(1)
	}

	SetupEnv(dir)

	m.Run()

	err = os.RemoveAll(dir)
	if err != nil {
		writeStderr(fmt.Sprintf("sim: remove %s: %v", dir, err))
	}
}

func writeStderr(line string) {
	_, err := fmt.Fprintln(os.Stderr, line)
	if err != nil {
		return
	}
}
