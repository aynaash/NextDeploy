package daemon

import (
	"strings"
	"testing"
)

const lockedSecretsApp = "locked-app"

// holdDeployLock takes app's deploy lock for the rest of the test, as a
// running ship would.
func holdDeployLock(t *testing.T, handler *CommandHandler, app string) {
	t.Helper()

	release, acquired := handler.deployLocks.tryAcquire(app)
	if !acquired {
		t.Fatal("could not take the deploy lock")
	}

	t.Cleanup(release)
}

// TestSecretsChangeRefusedDuringDeploy: set and unset rewrite the env file and
// restart the app, so they must not run while a ship holds the app's lock.
func TestSecretsChangeRefusedDuringDeploy(t *testing.T) {
	t.Parallel()

	handler := newTestHandler(t, nil)

	seeded := handler.handleSecrets(map[string]any{
		"action": "set", "appName": lockedSecretsApp, "key": "KEEP", "value": "v1",
	})
	if !seeded.Success {
		t.Fatalf("seed secret: %+v", seeded)
	}

	holdDeployLock(t, handler, lockedSecretsApp)

	for _, args := range []map[string]any{
		{"action": "set", "appName": lockedSecretsApp, "key": "NEW", "value": "v2"},
		{"action": "unset", "appName": lockedSecretsApp, "key": "KEEP"},
	} {
		resp := handler.handleSecrets(args)
		if resp.Success || !strings.Contains(resp.Message, "already in progress") {
			t.Errorf("secrets %v during a deploy = %+v, want busy", args["action"], resp)
		}
	}

	stored, err := handler.loadSecrets(lockedSecretsApp)
	if err != nil {
		t.Fatal(err)
	}

	if len(stored) != 1 || stored["KEEP"] != "v1" {
		t.Errorf("store changed while the app was locked: %v", stored)
	}

	// Reads stay lock-free.
	got := handler.handleSecrets(map[string]any{"action": "get", "appName": lockedSecretsApp, "key": "KEEP"})
	if !got.Success || got.Message != "v1" {
		t.Errorf("secrets get during a deploy = %+v", got)
	}

	list := handler.handleSecrets(map[string]any{"action": "list", "appName": lockedSecretsApp})
	if !list.Success {
		t.Errorf("secrets list during a deploy = %+v", list)
	}
}

// TestSecretsChangeReleasesLock: a finished set leaves the lock free for the
// next operation.
func TestSecretsChangeReleasesLock(t *testing.T) {
	t.Parallel()

	handler := newTestHandler(t, nil)

	resp := handler.handleSecrets(map[string]any{
		"action": "set", "appName": lockedSecretsApp, "key": "K", "value": "v",
	})
	if !resp.Success {
		t.Fatalf("secrets set = %+v", resp)
	}

	resp = handler.handleSecrets(map[string]any{"action": "unset", "appName": lockedSecretsApp, "key": "K"})
	if !resp.Success {
		t.Fatalf("secrets unset = %+v", resp)
	}

	holdDeployLock(t, handler, lockedSecretsApp)
}

// TestStopRefusedDuringDeploy: stop must not race an activation of the same
// app. The managers are nil, so reaching them would panic.
func TestStopRefusedDuringDeploy(t *testing.T) {
	t.Parallel()

	handler := newTestHandler(t, nil)
	holdDeployLock(t, handler, lockedSecretsApp)

	resp := handler.handleStopApp(map[string]any{"appName": lockedSecretsApp})
	if resp.Success || !strings.Contains(resp.Message, "already in progress") {
		t.Errorf("stop during a deploy = %+v, want busy", resp)
	}
}
