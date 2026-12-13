package server

import (
	"os"
	"testing"
)

// TestMain hides the developer's own ssh-agent from every test: with
// SSH_AUTH_SOCK set, a test that expects "no key" would quietly use whatever
// keys the agent holds and pass or fail depending on the machine. Tests that
// need an agent start their own (see startTestAgent).
func TestMain(m *testing.M) {
	err := os.Unsetenv(sshAuthSockEnv)
	if err != nil {
		panic(err)
	}

	m.Run()
}
