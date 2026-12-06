package cloudflare

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless/cloudflare/cfstate"
	"github.com/aynaash/nextdeploy/v2/shared"
	"github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/secrets"
)

// newStateSyncKeyTestProvider returns a provider with only a logger and an API
// token set, which is all the local-state code paths need.
func newStateSyncKeyTestProvider(apiToken string) *CloudflareProvider {
	provider := new(CloudflareProvider)
	provider.log = shared.PackageLogger("test", "")
	provider.apiToken = apiToken

	return provider
}

func TestMergeResourceManifests(t *testing.T) {
	t.Parallel()

	local := cfstate.New()
	local.Set("d1", "db", "local-new", "2026-11-06T10:00:00Z")
	local.Set("kv", "cache", "local-only", "2026-11-06T10:00:00Z")

	remote := cfstate.New()
	remote.Set("d1", "db", "remote-old", "2026-11-06T09:00:00Z")
	remote.Set("queue", "jobs", "remote-only", "2026-11-06T09:00:00Z")

	merged := mergeResourceManifests(local, remote)
	if record, ok := merged.Get("d1", "db"); !ok || record.ID != "local-new" {
		t.Fatalf("newer local record was not selected: %+v, %v", record, ok)
	}

	if _, ok := merged.Get("kv", "cache"); !ok {
		t.Fatal("local-only record was lost")
	}

	if _, ok := merged.Get("queue", "jobs"); !ok {
		t.Fatal("remote-only record was lost")
	}
}

func TestMergeResourceManifestsComparesFractionalTimestamps(t *testing.T) {
	t.Parallel()

	local := cfstate.New()
	local.Set("d1", "db", "later", "2026-11-06T10:00:00.100Z")

	remote := cfstate.New()
	remote.Set("d1", "db", "earlier", "2026-11-06T10:00:00Z")

	merged := mergeResourceManifests(local, remote)
	if record, _ := merged.Get("d1", "db"); record.ID != "later" {
		t.Fatalf("fractional timestamp comparison selected %q", record.ID)
	}
}

func TestMergeResourceManifests_TombstoneWinsOverOlderActive(t *testing.T) {
	t.Parallel()

	local := cfstate.New()
	local.Set("d1", "db", "id-1", "2026-11-06T09:00:00Z")
	local.Tombstone("d1", "db", "2026-11-06T10:00:00Z")

	remote := cfstate.New()
	remote.Set("d1", "db", "id-1", "2026-11-06T09:30:00Z")

	merged := mergeResourceManifests(local, remote)
	if _, ok := merged.Get("d1", "db"); ok {
		t.Fatal("newer local tombstone must beat older remote active record")
	}

	if raw, ok := merged.GetRaw("d1", "db"); !ok || !raw.IsDeleted() {
		t.Fatalf("merged manifest should retain tombstone, got %+v ok=%v", raw, ok)
	}

	// A newer active record revives an older tombstone.
	revived := cfstate.New()
	revived.Set("d1", "db", "id-2", "2026-11-06T11:00:00Z")

	merged2 := mergeResourceManifests(merged, revived)
	if rec, ok := merged2.Get("d1", "db"); !ok || rec.ID != "id-2" {
		t.Fatalf("newer active record must revive older tombstone, got %+v ok=%v", rec, ok)
	}
}

func TestCFStateObjectKeyIsAppAndEnvironmentScoped(t *testing.T) {
	t.Parallel()

	provider := new(CloudflareProvider)
	provider.environment = "preview"

	cfg := new(config.NextDeployConfig)
	cfg.App.Name = "Shop"

	if got, want := provider.cfStateObjectKey(cfg), "_nextdeploy/state/shop/cf-state.preview.json.enc"; got != want {
		t.Fatalf("cfStateObjectKey() = %q, want %q", got, want)
	}
}

func TestCFStateEncryptionKeyUsesSharedSecret(t *testing.T) {
	sharedKey := strings.Repeat("x", 32)
	t.Setenv(cfStateKeyEnv, sharedKey)

	got, err := newStateSyncKeyTestProvider("account-token").cfStateEncryptionKey()
	if err != nil {
		t.Fatal(err)
	}

	want, err := secrets.DeriveKey(sharedKey)
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(got, want) {
		t.Fatal("state key was not derived from the configured shared secret")
	}
}

func TestCFStateEncryptionKeyFallsBackToAPIToken(t *testing.T) {
	t.Setenv(cfStateKeyEnv, "")

	got, err := newStateSyncKeyTestProvider("account-token").cfStateEncryptionKey()
	if err != nil {
		t.Fatal(err)
	}

	want, err := secrets.DeriveKey("account-token")
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(got, want) {
		t.Fatal("state key was not derived from the API token")
	}
}

func TestCFStateEncryptionKeyRequiresStrongSharedSecret(t *testing.T) {
	t.Setenv(cfStateKeyEnv, "too-short")

	_, err := newStateSyncKeyTestProvider("account-token").cfStateEncryptionKey()
	if !errors.Is(err, errCFStateKeyTooShort) {
		t.Fatalf("expected errCFStateKeyTooShort, got %v", err)
	}

	if want := "NEXTDEPLOY_CF_STATE_KEY must contain at least 32 bytes"; err.Error() != want {
		t.Errorf("error text = %q, want %q", err.Error(), want)
	}
}

func TestRemoteStateIsOptIn(t *testing.T) {
	t.Setenv(cfStateKeyEnv, "")

	if new(CloudflareProvider).remoteStateEnabled() {
		t.Fatal("remote state should stay disabled without its shared secret")
	}
}

func TestLoadResourceManifest_InvalidatesCacheOnTokenRotationWithoutRemoteKey(t *testing.T) {
	t.Setenv(cfStateKeyEnv, "")

	oldToken := "old-token-from-doppler"

	oldKey, err := secrets.DeriveKey(oldToken)
	if err != nil {
		t.Fatal(err)
	}

	stateDir := t.TempDir()
	statePath := filepath.Join(stateDir, "cf-state.json.enc")

	manifest := cfstate.New()
	manifest.Set("d1", "app-db", "old-uuid", "2026-11-06T10:00:00Z")

	err = cfstate.Save(statePath, manifest, oldKey)
	if err != nil {
		t.Fatal(err)
	}

	// Provider initialized with rotated token.
	newToken := "new-rotated-token"

	newKey, err := secrets.DeriveKey(newToken)
	if err != nil {
		t.Fatal(err)
	}

	provider := newStateSyncKeyTestProvider(newToken)

	// Loading state with rotated token should not return an error, but invalidate cache.
	got, err := provider.loadResourceManifest(statePath, newKey)
	if err != nil {
		t.Fatalf("expected nil error on token rotation fallback, got: %v", err)
	}

	if len(got.Resources) != 0 {
		t.Fatalf("expected empty manifest after cache invalidation, got %d resources", len(got.Resources))
	}

	// The unreadable file must be preserved, not left in place to be overwritten.
	_, err = os.Stat(statePath)
	if !os.IsNotExist(err) {
		t.Fatalf("expected unreadable state to be moved aside, stat err = %v", err)
	}

	backups := unreadableStateBackups(statePath)
	if len(backups) != 1 {
		t.Fatalf("expected one quarantined backup, got %v", backups)
	}

	recovered, err := cfstate.Load(backups[0], oldKey)
	if err != nil {
		t.Fatalf("backup should still decrypt with the old token: %v", err)
	}

	if rec, ok := recovered.Get("d1", "app-db"); !ok || rec.ID != "old-uuid" {
		t.Fatalf("backup lost the original record: %+v ok=%v", rec, ok)
	}
}

func TestLoadResourceManifest_ErrorsWhenSharedSecretKeyMismatch(t *testing.T) {
	sharedKey := strings.Repeat("x", 32)
	t.Setenv(cfStateKeyEnv, sharedKey)

	otherKeyBytes, err := secrets.DeriveKey(strings.Repeat("y", 32))
	if err != nil {
		t.Fatal(err)
	}

	stateDir := t.TempDir()
	statePath := filepath.Join(stateDir, "cf-state.json.enc")

	manifest := cfstate.New()
	manifest.Set("d1", "app-db", "uuid", "2026-11-06T10:00:00Z")

	err = cfstate.Save(statePath, manifest, otherKeyBytes)
	if err != nil {
		t.Fatal(err)
	}

	key, err := secrets.DeriveKey(sharedKey)
	if err != nil {
		t.Fatal(err)
	}

	_, err = newStateSyncKeyTestProvider("some-token").loadResourceManifest(statePath, key)
	if err == nil {
		t.Fatal("expected error when shared secret cannot decrypt state manifest")
	}
}

func TestRefResolverWithFallback_FindsLiveResourceWhenNotInManifest(t *testing.T) {
	// Not parallel: the fallback reads NEXTDEPLOY_CF_STATE_KEY and the
	// working directory's state file.
	mock := new(d1Mock)
	mock.existingDBs = []map[string]string{{"uuid": "live-db-uuid", "name": "app-db"}}

	provider := newD1TestProvider(t, mock)
	provider.apiToken = "test-token"

	resolve := provider.refResolverWithFallback(t.Context())

	dbID, ok := resolve("d1", "app-db")
	if !ok {
		t.Fatal("expected ref to resolve live from Cloudflare")
	}

	if dbID != "live-db-uuid" {
		t.Fatalf("got id %q, want live-db-uuid", dbID)
	}
}

func TestRefResolverWithFallback_CanceledContextSkipsLiveLookup(t *testing.T) {
	// Not parallel: the fallback reads NEXTDEPLOY_CF_STATE_KEY and the
	// working directory's state file.
	mock := new(d1Mock)
	mock.existingDBs = []map[string]string{{"uuid": "live-db-uuid", "name": "app-db"}}

	provider := newD1TestProvider(t, mock)
	provider.apiToken = "test-token"

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if id, ok := provider.refResolverWithFallback(ctx)("d1", "app-db"); ok {
		t.Fatalf("a canceled ctx must stop the live Cloudflare lookup, got id %q", id)
	}
}

func TestStateSyncBackoff_Bounds(t *testing.T) {
	t.Parallel()

	for attempt := range stateSyncMaxAttempts + 2 {
		delay := stateSyncBackoff(attempt)
		minWait := 50 * time.Millisecond << min(attempt, stateSyncBackoffMaxShift)

		maxWait := minWait + minWait/2
		if delay < minWait || delay >= maxWait {
			t.Fatalf("attempt %d: backoff %v outside [%v, %v)", attempt, delay, minWait, maxWait)
		}
	}
}

func TestQuarantineUnreadableState_MissingFile(t *testing.T) {
	t.Parallel()

	_, err := quarantineUnreadableState(filepath.Join(t.TempDir(), "absent.enc"))
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("want os.ErrNotExist, got %v", err)
	}
}

func TestUnreadableStateBackups_BadPattern(t *testing.T) {
	t.Parallel()

	if got := unreadableStateBackups("[bad"); got != nil {
		t.Errorf("malformed glob should yield nil, got %v", got)
	}
}

func TestStateRecordTimestamp_IsRFC3339UTC(t *testing.T) {
	t.Parallel()

	stamp := stateRecordTimestamp()

	parsed, err := time.Parse(time.RFC3339Nano, stamp)
	if err != nil {
		t.Fatalf("not RFC 3339: %q (%v)", stamp, err)
	}

	if parsed.Location() != time.UTC || !strings.HasSuffix(stamp, "Z") {
		t.Errorf("timestamp %q is not UTC", stamp)
	}
}
