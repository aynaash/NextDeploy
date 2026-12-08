package daemon

import (
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/daemon/internal/wire"
)

// Every unix-socket peer shares one identity, and any nextdeploy-group
// process (the app itself) can connect. Unsigned junk used to drain that
// shared bucket before the signature was checked, locking the operator out of
// a signed rollback. Unsigned commands are now refused before they count.
func TestUnsignedFloodDoesNotLockOutSignedCommands(t *testing.T) {
	handler := newTestHandler(t, nil)
	handler.rateLimiter = NewRateLimiter(commandRateLimits(new(wire.DaemonConfig)))

	unsigned := wire.Command{Type: "status", Args: nil, Signature: "", Timestamp: 0, Nonce: ""}

	for range 200 {
		resp := handler.HandleCommand(unsigned, localSocketIdentity, TransportUnix)
		if resp.Success || resp.Message != "invalid command signature" {
			t.Fatalf("unsigned command = {%v %q}", resp.Success, resp.Message)
		}
	}

	resp := handler.HandleCommand(signedCommand(t, "test-secret", "nonce-operator"), localSocketIdentity, TransportUnix)
	if strings.Contains(resp.Message, "rate limit") {
		t.Fatalf("signed command after an unsigned flood: %q", resp.Message)
	}
}
