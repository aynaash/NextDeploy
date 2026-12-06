package cloudflare

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/cli/internal/serverless/cloudflare/cfstate"
	"github.com/aynaash/nextdeploy/shared"
	"github.com/aynaash/nextdeploy/shared/config"
	"github.com/aynaash/nextdeploy/shared/secrets"
)

func TestResolveAdopted(t *testing.T) {
	owned := cfstate.Record{Kind: "d1", Name: "db"}
	adopted := cfstate.Record{Kind: "d1", Name: "db", Adopted: true}

	cases := []struct {
		name     string
		kind     string
		created  bool
		prior    cfstate.Record
		hadPrior bool
		want     bool
	}{
		{"created this run", "d1", true, cfstate.Record{}, false, false},
		{"found by name, never recorded", "d1", false, cfstate.Record{}, false, true},
		{"found, previously recorded as owned", "d1", false, owned, true, false},
		{"found, previously recorded as adopted", "d1", false, adopted, true, true},
		{"recreated after being adopted", "d1", true, adopted, true, false},
		{"untracked kind is never adopted", "queue_consumer", false, cfstate.Record{}, false, false},
		{"workflow is never adopted", "workflow", false, cfstate.Record{}, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveAdopted(tc.kind, tc.created, &tc.prior, tc.hadPrior); got != tc.want {
				t.Fatalf("resolveAdopted = %v, want %v", got, tc.want)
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

	return &CloudflareProvider{log: shared.PackageLogger("test", ""), apiToken: "test-token"}
}

func loadState(t *testing.T, p *CloudflareProvider) *cfstate.Manifest {
	t.Helper()

	key, err := p.cfStateEncryptionKey()
	if err != nil {
		t.Fatal(err)
	}

	m, err := cfstate.Load(p.cfStatePath(), key)
	if err != nil {
		t.Fatal(err)
	}

	return m
}

func TestPersistResourceState_RecordsAdoption(t *testing.T) {
	p := stateTestProvider(t)
	ctx := context.Background()
	cfg := &config.NextDeployConfig{}

	// Run 1: "shared-db" already existed (found by name); "app-db" was created.
	p.provisioned = newResourceMap()
	p.provisioned.set("d1", "shared-db", "uuid-shared")
	p.provisioned.set("d1", "app-db", "uuid-app")
	p.provisioned.markCreated("d1", "app-db")
	p.provisioned.set("workflow", "wf", "wf")

	err := p.persistResourceState(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}

	m := loadState(t, p)
	assertAdopted := func(kind, name string, want bool) {
		t.Helper()

		rec, ok := m.Get(kind, name)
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
	p.provisioned = newResourceMap()
	p.provisioned.set("d1", "shared-db", "uuid-shared")
	p.provisioned.set("d1", "app-db", "uuid-app")

	err = p.persistResourceState(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}

	m = loadState(t, p)

	assertAdopted("d1", "shared-db", true)
	assertAdopted("d1", "app-db", false)
}

func TestTeardown_LeavesAdoptedResourcesInPlace(t *testing.T) {
	t.Setenv(cfStateKeyEnv, "")
	t.Chdir(t.TempDir())

	mock := &teardownMock{}
	p := newTeardownTestProvider(t, mock)
	p.apiToken = "test-token"

	key, err := p.cfStateEncryptionKey()
	if err != nil {
		t.Fatal(err)
	}

	m := cfstate.New()
	m.SetRecord(cfstate.Record{Kind: "d1", Name: "shared-db", ID: "uuid-shared", Adopted: true, UpdatedAt: "2026-12-01T00:00:00Z"})
	m.SetRecord(cfstate.Record{Kind: "kv", Name: "app-kv", ID: "ns-app", UpdatedAt: "2026-12-01T00:00:00Z"})

	if err := cfstate.Save(p.cfStatePath(), m, key); err != nil {
		t.Fatal(err)
	}

	failed := p.teardownProvisionedResources(context.Background(), &config.NextDeployConfig{})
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

	mock := &teardownMock{}
	p := newTeardownTestProvider(t, mock)
	p.apiToken = "rotated-token"

	// State written under an older token: the current token can't decrypt it.
	oldKey, err := secrets.DeriveKey("old-token")
	if err != nil {
		t.Fatal(err)
	}

	m := cfstate.New()
	m.Set("d1", "app-db", "uuid-app", "2026-12-01T00:00:00Z")

	if err := cfstate.Save(p.cfStatePath(), m, oldKey); err != nil {
		t.Fatal(err)
	}

	failed := p.teardownProvisionedResources(context.Background(), &config.NextDeployConfig{})
	if len(failed) == 0 || !strings.Contains(strings.Join(failed, " "), "unreadable resource state") {
		t.Fatalf("expected an unreadable-state problem, got %v", failed)
	}

	if mock.hit("DELETE") {
		t.Fatalf("nothing should be deleted from an unreadable manifest; requests=%v", mock.requests)
	}

	// A later run (new process) still sees the quarantined file and still refuses.
	failed = p.teardownProvisionedResources(context.Background(), &config.NextDeployConfig{})
	if len(failed) == 0 {
		t.Fatal("expected the quarantined backup to keep blocking a clean destroy on re-run")
	}

	if backups, _ := filepath.Glob(filepath.Join(".nextdeploy", "*"+unreadableStateSuffix+"*")); len(backups) != 1 {
		t.Fatalf("expected exactly one preserved backup, got %v", backups)
	}

	if _, err := os.Stat(p.cfStatePath()); !os.IsNotExist(err) {
		t.Fatalf("unreadable state should have been moved aside, stat err = %v", err)
	}
}
