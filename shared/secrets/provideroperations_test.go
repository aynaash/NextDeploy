package secrets

import (
	"errors"
	"sync"
	"testing"
)

func TestMigrateToProvider(t *testing.T) {
	provider := newFakeProvider(nil)
	mgr := newTestManager(t, "migrate", WithProvider("fake", provider))

	err := mgr.SetSecret("PLAIN_KEY", "plain-value", false)
	if err != nil {
		t.Fatalf("SetSecret: %v", err)
	}

	err = mgr.SetSecret("ENC_KEY", "encrypted-value", true)
	if err != nil {
		t.Fatalf("SetSecret: %v", err)
	}

	broken := newSecret("garbage", 1, true)
	broken.Alg = "unknown-alg"
	mgr.secrets["BROKEN_KEY"] = broken

	err = mgr.MigrateToProvider("fake")
	if err != nil {
		t.Fatalf("MigrateToProvider: %v", err)
	}

	if provider.values["PLAIN_KEY"] != "plain-value" || provider.values["ENC_KEY"] != "encrypted-value" {
		t.Fatalf("provider values = %v", provider.values)
	}

	if _, ok := provider.values["BROKEN_KEY"]; ok {
		t.Fatal("undecryptable secret was migrated")
	}
}

func TestMigrateToProvider_Errors(t *testing.T) {
	t.Run("no providers", func(t *testing.T) {
		mgr := newTestManager(t, "migrate-none")

		err := mgr.MigrateToProvider("fake")
		if !errors.Is(err, ErrProviderNotConfigured) {
			t.Fatalf("MigrateToProvider = %v, want ErrProviderNotConfigured", err)
		}
	})

	t.Run("unknown provider", func(t *testing.T) {
		mgr := newTestManager(t, "migrate-unknown", WithProvider("fake", newFakeProvider(nil)))

		err := mgr.MigrateToProvider("other")
		if !errors.Is(err, ErrInvalidProvider) {
			t.Fatalf("MigrateToProvider = %v, want ErrInvalidProvider", err)
		}
	})

	t.Run("provider write fails", func(t *testing.T) {
		provider := newFakeProvider(nil)
		provider.setErr = errFakeProvider
		mgr := newTestManager(t, "migrate-fail", WithProvider("fake", provider))

		err := mgr.SetSecret("PLAIN_KEY", "plain-value", false)
		if err != nil {
			t.Fatalf("SetSecret: %v", err)
		}

		err = mgr.MigrateToProvider("fake")
		if !errors.Is(err, errFakeProvider) {
			t.Fatalf("MigrateToProvider = %v, want errFakeProvider", err)
		}
	})
}

// TestMigrateToProvider_ConcurrentPrepare is a regression test for a data race:
// MigrateToProvider used to read sm.manager before taking the lock while
// PrepareSecretsContext creates it under the lock. Run with -race.
func TestMigrateToProvider_ConcurrentPrepare(t *testing.T) {
	mgr := newTestManager(t, "migrate-race")

	var workers sync.WaitGroup

	workers.Go(func() {
		prepErr := mgr.PrepareSecretsContext()
		if prepErr != nil {
			t.Errorf("PrepareSecretsContext: %v", prepErr)
		}
	})
	workers.Go(func() {
		migrateErr := mgr.MigrateToProvider("fake")
		if !errors.Is(migrateErr, ErrProviderNotConfigured) && !errors.Is(migrateErr, ErrInvalidProvider) {
			t.Errorf("MigrateToProvider = %v", migrateErr)
		}
	})
	workers.Wait()
}

func TestPlaintextForMigration(t *testing.T) {
	mgr := newTestManager(t, "plaintext")

	value, found := mgr.plaintextForMigration("P", newSecret("v", 1, false))
	if !found || value != "v" {
		t.Fatalf("plain = %q, %v", value, found)
	}

	mgr.cfg.App.Name = ""

	_, found = mgr.plaintextForMigration("E", newSecret("v", 1, true))
	if found {
		t.Fatal("encrypted secret without a key reported ok")
	}
}
