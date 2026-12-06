package cloudflare

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/cli/internal/serverless/cloudflare/cfstate"
	"github.com/aynaash/nextdeploy/shared/config"
	"github.com/aynaash/nextdeploy/shared/secrets"
)

// stateSafetyRecord builds a cfstate.Record with every field spelled out.
func stateSafetyRecord(kind, name, resourceID string, adopted bool) cfstate.Record {
	return cfstate.Record{
		Kind:         kind,
		Name:         name,
		ID:           resourceID,
		UpdatedAt:    "2026-12-01T00:00:00Z",
		DeletedAt:    "",
		ConfigHash:   "",
		Protected:    false,
		Adopted:      adopted,
		Jurisdiction: "",
	}
}

func TestResolveAdopted(t *testing.T) {
	t.Parallel()

	owned := stateSafetyRecord("d1", "db", "", false)
	adopted := stateSafetyRecord("d1", "db", "", true)
	none := stateSafetyRecord("", "", "", false)

	cases := []struct {
		name     string
		kind     string
		created  bool
		prior    cfstate.Record
		hadPrior bool
		want     bool
	}{
		{"created this run", "d1", true, none, false, false},
		{"found by name, never recorded", "d1", false, none, false, true},
		{"found, previously recorded as owned", "d1", false, owned, true, false},
		{"found, previously recorded as adopted", "d1", false, adopted, true, true},
		{"recreated after being adopted", "d1", true, adopted, true, false},
		{"untracked kind is never adopted", "queue_consumer", false, none, false, false},
		{"workflow is never adopted", "workflow", false, none, false, false},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			got := resolveAdopted(testCase.kind, testCase.created, &testCase.prior, testCase.hadPrior)
			if got != testCase.want {
				t.Fatalf("resolveAdopted = %v, want %v", got, testCase.want)
			}
		})
	}
}

// stateTestProvider returns a provider whose state lives in a fresh temp CWD
// (cfStatePath is relative) and is keyed by the API token.
func stateTestProvider(t *testing.T) *CloudflareProvider {
	t.Helper()
	t.Setenv(cfStateKeyEnv, "")
	t.Chdir(t.TempDir())

	return newApplySliceProvider(nil, "test-token")
}

func loadState(t *testing.T, provider *CloudflareProvider) *cfstate.Manifest {
	t.Helper()

	key, err := provider.cfStateEncryptionKey()
	if err != nil {
		t.Fatal(err)
	}

	manifest, err := cfstate.Load(provider.cfStatePath(), key)
	if err != nil {
		t.Fatal(err)
	}

	return manifest
}

func TestPersistResourceState_RecordsAdoption(t *testing.T) {
	provider := stateTestProvider(t)
	ctx := context.Background()
	cfg := new(config.NextDeployConfig)

	// Run 1: "shared-db" already existed (found by name); "app-db" was created.
	provider.provisioned = newResourceMap()
	provider.provisioned.set("d1", "shared-db", "uuid-shared")
	provider.provisioned.set("d1", "app-db", "uuid-app")
	provider.provisioned.markCreated("d1", "app-db")
	provider.provisioned.set("workflow", "wf", "wf")

	err := provider.persistResourceState(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}

	manifest := loadState(t, provider)

	assertAdopted := func(kind, name string, want bool) {
		t.Helper()

		rec, ok := manifest.Get(kind, name)
		if !ok {
			t.Fatalf("%s:%s missing from state", kind, name)
		}

		if rec.Adopted != want {
			t.Fatalf("%s:%s Adopted = %v, want %v", kind, name, rec.Adopted, want)
		}
	}

	assertAdopted("d1", "shared-db", true)
	assertAdopted("d1", "app-db", false)
	assertAdopted("workflow", "wf", false)

	// Run 2: both are now found by name. Ownership must carry over from state,
	// not flip "app-db" to adopted just because it already exists.
	provider.provisioned = newResourceMap()
	provider.provisioned.set("d1", "shared-db", "uuid-shared")
	provider.provisioned.set("d1", "app-db", "uuid-app")

	err = provider.persistResourceState(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}

	manifest = loadState(t, provider)

	assertAdopted("d1", "shared-db", true)
	assertAdopted("d1", "app-db", false)
}

func TestTeardown_LeavesAdoptedResourcesInPlace(t *testing.T) {
	t.Setenv(cfStateKeyEnv, "")
	t.Chdir(t.TempDir())

	mock := new(teardownMock)
	provider := newTeardownTestProvider(t, mock)
	provider.apiToken = "test-token"

	key, err := provider.cfStateEncryptionKey()
	if err != nil {
		t.Fatal(err)
	}

	manifest := cfstate.New()
	manifest.SetRecord(new(stateSafetyRecord("d1", "shared-db", "uuid-shared", true)))
	manifest.SetRecord(new(stateSafetyRecord("kv", "app-kv", "ns-app", false)))

	err = cfstate.Save(provider.cfStatePath(), manifest, key)
	if err != nil {
		t.Fatal(err)
	}

	failed := provider.teardownProvisionedResources(context.Background(), new(config.NextDeployConfig))
	if len(failed) != 0 {
		t.Fatalf("unexpected teardown problems: %v", failed)
	}

	if mock.hit("uuid-shared") {
		t.Fatalf("adopted D1 database was deleted; requests=%v", mock.requests)
	}

	if !mock.hit("DELETE") || !mock.hit("/storage/kv/namespaces/ns-app") {
		t.Fatalf("owned KV namespace was not deleted; requests=%v", mock.requests)
	}
}

func TestTeardown_RefusesCleanSuccessWithUnreadableState(t *testing.T) {
	t.Setenv(cfStateKeyEnv, "")
	t.Chdir(t.TempDir())

	mock := new(teardownMock)
	provider := newTeardownTestProvider(t, mock)
	provider.apiToken = "rotated-token"

	// State written under an older token: the current token can't decrypt it.
	oldKey, err := secrets.DeriveKey("old-token")
	if err != nil {
		t.Fatal(err)
	}

	manifest := cfstate.New()
	manifest.Set("d1", "app-db", "uuid-app", "2026-12-01T00:00:00Z")

	err = cfstate.Save(provider.cfStatePath(), manifest, oldKey)
	if err != nil {
		t.Fatal(err)
	}

	failed := provider.teardownProvisionedResources(context.Background(), new(config.NextDeployConfig))
	if len(failed) == 0 || !strings.Contains(strings.Join(failed, " "), "unreadable resource state") {
		t.Fatalf("expected an unreadable-state problem, got %v", failed)
	}

	if mock.hit("DELETE") {
		t.Fatalf("nothing should be deleted from an unreadable manifest; requests=%v", mock.requests)
	}

	// A later run (new process) still sees the quarantined file and still refuses.
	failed = provider.teardownProvisionedResources(context.Background(), new(config.NextDeployConfig))
	if len(failed) == 0 {
		t.Fatal("expected the quarantined backup to keep blocking a clean destroy on re-run")
	}

	backups, err := filepath.Glob(filepath.Join(".nextdeploy", "*"+unreadableStateSuffix+"*"))
	if err != nil {
		t.Fatalf("glob backups: %v", err)
	}

	if len(backups) != 1 {
		t.Fatalf("expected exactly one preserved backup, got %v", backups)
	}

	_, err = os.Stat(provider.cfStatePath())
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("unreadable state should have been moved aside, stat err = %v", err)
	}
}
