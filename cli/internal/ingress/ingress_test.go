package ingress

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// fakeCF is Cloudflare in memory.
type fakeCF struct {
	mons   map[string]*Monitor
	pools  map[string]*Pool
	lbs    map[string]*LB
	writes int
	n      int
}

func newFake() *fakeCF {
	return &fakeCF{mons: map[string]*Monitor{}, pools: map[string]*Pool{}, lbs: map[string]*LB{}, writes: 0, n: 0}
}

func (f *fakeCF) FindMonitor(_ context.Context, description string) (*Monitor, error) {
	m, ok := f.mons[description]
	if ok {
		c := *m

		return &c, nil
	}

	return nil, ErrNotFound
}

func (f *fakeCF) CreateMonitor(_ context.Context, monitor *Monitor) (string, error) {
	f.writes++
	c := *monitor
	c.ID = f.id()
	f.mons[c.Description] = &c

	return c.ID, nil
}

func (f *fakeCF) UpdateMonitor(_ context.Context, monitor *Monitor) error {
	f.writes++
	c := *monitor
	f.mons[c.Description] = &c

	return nil
}

func (f *fakeCF) FindPool(_ context.Context, name string) (*Pool, error) {
	p, ok := f.pools[name]
	if ok {
		c := *p
		c.Origins = append([]Origin(nil), p.Origins...)

		return &c, nil
	}

	return nil, ErrNotFound
}

func (f *fakeCF) CreatePool(_ context.Context, pool *Pool) (string, error) {
	f.writes++
	c := *pool
	c.ID = f.id()
	f.pools[c.Name] = &c

	return c.ID, nil
}

func (f *fakeCF) UpdatePool(_ context.Context, pool *Pool) error {
	f.writes++
	c := *pool
	f.pools[c.Name] = &c

	return nil
}

func (f *fakeCF) FindLB(_ context.Context, name string) (*LB, error) {
	l, ok := f.lbs[name]
	if ok {
		c := *l

		return &c, nil
	}

	return nil, ErrNotFound
}

func (f *fakeCF) CreateLB(_ context.Context, balancer *LB) (string, error) {
	f.writes++
	c := *balancer
	c.ID = f.id()
	f.lbs[c.Name] = &c

	return c.ID, nil
}

func (f *fakeCF) UpdateLB(_ context.Context, balancer *LB) error {
	f.writes++
	c := *balancer
	f.lbs[c.Name] = &c

	return nil
}

func (f *fakeCF) id() string {
	f.n++

	return fmt.Sprintf("id%d", f.n)
}

func desired(servers ...string) *Desired {
	d := &Desired{App: "shop", Hostname: "shop.example.com", HealthPath: "/api/health", Affinity: "", Zone: "example.com", Servers: nil}
	for i, s := range servers {
		d.Servers = append(d.Servers, Origin{Name: s, Address: fmt.Sprintf("10.0.0.%d", i+1), Enabled: false})
	}

	return d
}

func TestReconcile_CreatesEverythingThenIsANoOp(t *testing.T) {
	fakeAPI := newFake()

	changes, err := Reconcile(context.Background(), fakeAPI, desired("web-01", "web-02"), false)
	if err != nil || len(changes) != 3 {
		t.Fatalf("first run: %v %+v", err, changes)
	}

	lb := fakeAPI.lbs["shop.example.com"]
	pool := fakeAPI.pools["nextdeploy-shop"]

	if lb == nil || pool == nil || lb.PoolID != pool.ID || !lb.Proxied || lb.Affinity != "none" {
		t.Fatalf("lb %+v pool %+v", lb, pool)
	}

	if pool.MonitorID != fakeAPI.mons["nextdeploy:shop"].ID {
		t.Error("pool must use the monitor")
	}

	writes := fakeAPI.writes

	changes, err = Reconcile(context.Background(), fakeAPI, desired("web-01", "web-02"), false)
	if err != nil || len(changes) != 0 || fakeAPI.writes != writes {
		t.Fatalf("second run should change nothing: %v %+v (writes %d -> %d)", err, changes, writes, fakeAPI.writes)
	}
}

func TestReconcile_DryRunWritesNothing(t *testing.T) {
	fakeAPI := newFake()

	changes, err := Reconcile(context.Background(), fakeAPI, desired("web-01"), true)
	if err != nil || len(changes) != 3 || fakeAPI.writes != 0 {
		t.Fatalf("%v %+v writes=%d", err, changes, fakeAPI.writes)
	}

	for i, resource := range []string{ResourceMonitor, ResourcePool, ResourceLB} {
		if changes[i].Action != ActionCreate || changes[i].Resource != resource {
			t.Errorf("change %d = %+v", i, changes[i])
		}
	}
}

func TestReconcile_NoServers(t *testing.T) {
	_, err := Reconcile(context.Background(), newFake(), desired(), false)
	if !errors.Is(err, ErrNoServers) {
		t.Fatalf("err = %v", err)
	}
}

// Re-running apply during maintenance must not send traffic to the server
// being fixed: mergeOrigins keeps each existing origin's enabled flag.
func TestReconcile_AddingAServerKeepsADrainedOneDrained(t *testing.T) {
	fakeAPI := newFake()
	ctx := context.Background()

	_, err := Reconcile(ctx, fakeAPI, desired("web-01", "web-02"), false)
	if err != nil {
		t.Fatal(err)
	}

	err = SetServerEnabled(ctx, fakeAPI, "shop", "web-02", false)
	if err != nil {
		t.Fatal(err)
	}

	changes, err := Reconcile(ctx, fakeAPI, desired("web-01", "web-02", "web-03"), false)
	if err != nil || len(changes) != 1 || changes[0].Resource != ResourcePool || !strings.Contains(changes[0].Detail, "web-02 (drained)") {
		t.Fatalf("%v %+v", err, changes)
	}

	got := fakeAPI.pools["nextdeploy-shop"].Origins
	if !got[0].Enabled || got[1].Enabled || !got[2].Enabled {
		t.Errorf("want web-01 on, web-02 still drained, web-03 on; got %+v", got)
	}
}

func TestReconcile_RemovedServerLeavesThePool(t *testing.T) {
	fakeAPI := newFake()
	ctx := context.Background()

	_, err := Reconcile(ctx, fakeAPI, desired("web-01", "web-02"), false)
	if err != nil {
		t.Fatal(err)
	}

	_, err = Reconcile(ctx, fakeAPI, desired("web-01"), false)
	if err != nil {
		t.Fatal(err)
	}

	o := fakeAPI.pools["nextdeploy-shop"].Origins
	if len(o) != 1 || o[0].Name != "web-01" {
		t.Errorf("got %+v", o)
	}
}

func TestReconcile_UpdatesWhatChanged(t *testing.T) {
	fakeAPI := newFake()
	ctx := context.Background()

	_, err := Reconcile(ctx, fakeAPI, desired("web-01"), false)
	if err != nil {
		t.Fatal(err)
	}

	changed := desired("web-01")
	changed.HealthPath = "/healthz"

	changes, err := Reconcile(ctx, fakeAPI, changed, false)
	if err != nil || len(changes) != 1 || changes[0].Resource != ResourceMonitor || fakeAPI.mons["nextdeploy:shop"].Path != "/healthz" {
		t.Fatalf("health path: %v %+v", err, changes)
	}

	changed.Affinity = "cookie"

	changes, err = Reconcile(ctx, fakeAPI, changed, false)
	if err != nil || len(changes) != 1 || changes[0].Resource != ResourceLB || fakeAPI.lbs["shop.example.com"].Affinity != "cookie" {
		t.Fatalf("affinity: %v %+v", err, changes)
	}

	// Someone switched proxying off in the dashboard: apply turns it back on.
	fakeAPI.lbs["shop.example.com"].Proxied = false

	changes, err = Reconcile(ctx, fakeAPI, changed, false)
	if err != nil || len(changes) != 1 || !fakeAPI.lbs["shop.example.com"].Proxied {
		t.Fatalf("proxied: %v %+v", err, changes)
	}
}

// failingCF fails one call, to check each step's error is named.
type failingCF struct {
	*fakeCF

	fail string
}

var errInjected = errors.New("injected")

func (f *failingCF) FindMonitor(ctx context.Context, description string) (*Monitor, error) {
	err := f.err("FindMonitor")
	if err != nil {
		return nil, err
	}

	return f.fakeCF.FindMonitor(ctx, description)
}

func (f *failingCF) CreatePool(ctx context.Context, pool *Pool) (string, error) {
	err := f.err("CreatePool")
	if err != nil {
		return "", err
	}

	return f.fakeCF.CreatePool(ctx, pool)
}

func (f *failingCF) FindLB(ctx context.Context, name string) (*LB, error) {
	err := f.err("FindLB")
	if err != nil {
		return nil, err
	}

	return f.fakeCF.FindLB(ctx, name)
}

func (f *failingCF) err(call string) error {
	if f.fail == call {
		return errInjected
	}

	return nil
}

func TestReconcile_ErrorsNameTheStep(t *testing.T) {
	for call, want := range map[string]string{
		"FindMonitor": "find monitor", "CreatePool": "create pool", "FindLB": "find load balancer",
	} {
		fakeAPI := &failingCF{fakeCF: newFake(), fail: call}

		_, err := Reconcile(context.Background(), fakeAPI, desired("web-01"), false)
		if !errors.Is(err, errInjected) || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v", call, err)
		}
	}
}

func TestSetServerEnabled(t *testing.T) {
	fakeAPI := newFake()
	ctx := context.Background()

	err := SetServerEnabled(ctx, fakeAPI, "shop", "web-01", false)
	if !errors.Is(err, ErrNoPool) {
		t.Errorf("no pool yet: %v", err)
	}

	_, err = Reconcile(ctx, fakeAPI, desired("web-01", "web-02"), false)
	if err != nil {
		t.Fatal(err)
	}

	err = SetServerEnabled(ctx, fakeAPI, "shop", "web-09", false)
	if !errors.Is(err, ErrUnknownServer) {
		t.Errorf("unknown server: %v", err)
	}

	err = SetServerEnabled(ctx, fakeAPI, "shop", "web-01", false)
	if err != nil {
		t.Fatal(err)
	}

	err = SetServerEnabled(ctx, fakeAPI, "shop", "web-02", false)
	if !errors.Is(err, ErrLastServer) {
		t.Errorf("draining the last server: %v", err)
	}

	writes := fakeAPI.writes

	err = SetServerEnabled(ctx, fakeAPI, "shop", "web-01", false)
	if err != nil || fakeAPI.writes != writes {
		t.Error("draining an already drained server is a no-op")
	}

	err = SetServerEnabled(ctx, fakeAPI, "shop", "web-01", true)
	if err != nil || !fakeAPI.pools["nextdeploy-shop"].Origins[0].Enabled {
		t.Errorf("undrain: %v", err)
	}
}

// SwitchServer reports the server's rotation before the call, so a fleet
// deploy can leave a server drained by hand out; InRotation lists the
// enabled origins.
func TestSwitchServerAndInRotation(t *testing.T) {
	fakeAPI := newFake()
	ctx := context.Background()

	_, err := InRotation(ctx, fakeAPI, "shop")
	if !errors.Is(err, ErrNoPool) {
		t.Errorf("no pool yet: %v", err)
	}

	_, err = Reconcile(ctx, fakeAPI, desired("web-01", "web-02", "web-03"), false)
	if err != nil {
		t.Fatal(err)
	}

	wasIn, err := SwitchServer(ctx, fakeAPI, "shop", "web-02", false)
	if err != nil || !wasIn {
		t.Errorf("first drain: was in %v, err %v", wasIn, err)
	}

	wasIn, err = SwitchServer(ctx, fakeAPI, "shop", "web-02", false)
	if err != nil || wasIn {
		t.Errorf("second drain: was in %v, err %v; want already out", wasIn, err)
	}

	enabled, err := InRotation(ctx, fakeAPI, "shop")
	if err != nil || strings.Join(enabled, ",") != "web-01,web-03" {
		t.Errorf("InRotation = %v, %v", enabled, err)
	}

	_, err = SwitchServer(ctx, fakeAPI, "shop", "web-09", false)
	if !errors.Is(err, ErrUnknownServer) {
		t.Errorf("unknown server: %v", err)
	}
}

// zoneFake is an account with the zones example.com and example.co.uk.
type zoneFake struct {
	lookups []string
	fail    error
}

func (z *zoneFake) FindZone(_ context.Context, name string) (*Zone, error) {
	z.lookups = append(z.lookups, name)
	if z.fail != nil {
		return nil, z.fail
	}

	switch name {
	case "example.com", "example.co.uk":
		return &Zone{ID: "id-" + name, Name: name}, nil
	default:
		return nil, ErrNotFound
	}
}

func (z *zoneFake) GetZone(_ context.Context, id string) (*Zone, error) {
	z.lookups = append(z.lookups, "get "+id)

	return &Zone{ID: id, Name: "explicit.example"}, nil
}

func TestResolveZoneWalksUpToTheRegistrableDomain(t *testing.T) {
	zones := &zoneFake{lookups: nil, fail: nil}

	zone, err := ResolveZone(context.Background(), zones, "Shop.EU.example.com.", "")
	if err != nil || zone.ID != "id-example.com" {
		t.Fatalf("zone %+v, err %v", zone, err)
	}

	if got := strings.Join(zones.lookups, ","); got != "shop.eu.example.com,eu.example.com,example.com" {
		t.Errorf("lookups = %s", got)
	}

	zones.lookups = nil

	_, err = ResolveZone(context.Background(), zones, "shop.other.org", "")
	if !errors.Is(err, ErrNoZone) || strings.Join(zones.lookups, ",") != "shop.other.org,other.org" {
		t.Errorf("no zone: %v after %v", err, zones.lookups)
	}

	zones.lookups = nil

	zone, err = ResolveZone(context.Background(), zones, "shop.example.com", "zone-9")
	if err != nil || zone.Name != "explicit.example" || strings.Join(zones.lookups, ",") != "get zone-9" {
		t.Errorf("an explicit zone id must win: %+v %v %v", zone, err, zones.lookups)
	}

	zones.fail = errInjected

	_, err = ResolveZone(context.Background(), zones, "shop.example.com", "")
	if !errors.Is(err, errInjected) {
		t.Errorf("API errors stop the walk: %v", err)
	}
}

func TestReconcile_MonitorProbesAsTheZone(t *testing.T) {
	fakeAPI := newFake()

	_, err := Reconcile(context.Background(), fakeAPI, desired("web-01"), false)
	if err != nil || fakeAPI.mons["nextdeploy:shop"].ProbeZone != "example.com" {
		t.Fatalf("%v %+v", err, fakeAPI.mons["nextdeploy:shop"])
	}

	moved := desired("web-01")
	moved.Zone = "example.org"

	changes, err := Reconcile(context.Background(), fakeAPI, moved, false)
	if err != nil || len(changes) != 1 || changes[0].Resource != ResourceMonitor {
		t.Errorf("a new probe zone updates the monitor: %v %+v", err, changes)
	}
}

func TestPoolName(t *testing.T) {
	got := PoolName("my.shop app")
	if got != "nextdeploy-my-shop-app" {
		t.Errorf("got %q", got)
	}
}
