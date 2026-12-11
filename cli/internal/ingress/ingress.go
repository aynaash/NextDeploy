// Package ingress manages the Cloudflare load balancer in front of a fleet
// (ingress.type: cloudflare_lb): one health monitor, one pool with every
// server as an origin, and one load balancer for the app's hostname.
// Reconcile is idempotent: run it after adding or removing a server and it
// converges.
//
// The logic is written against the API interface; cloudflare.go adapts the
// official SDK to it, and the tests use an in-memory fake plus a fake v4 API
// that the real adapter talks to.
package ingress

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// Sentinel errors. Callers match them with errors.Is.
var (
	// ErrNotFound means Cloudflare has no resource of that name yet.
	ErrNotFound = errors.New("not found")
	// ErrNoServers means nextdeploy.yml lists no server to put behind the
	// load balancer.
	ErrNoServers = errors.New("no servers to put behind the load balancer")
	// ErrNoPool means `nextdeploy ingress apply` has not created the pool.
	ErrNoPool = errors.New("no load balancer pool yet; run `nextdeploy ingress apply` first")
	// ErrUnknownServer means the server is not an origin in the pool.
	ErrUnknownServer = errors.New("server is not in the load balancer pool; " +
		"run `nextdeploy ingress apply` after adding it to nextdeploy.yml")
	// ErrNoZone means no Cloudflare zone in the account covers the hostname.
	ErrNoZone = errors.New("no Cloudflare zone in this account covers the hostname; " +
		"add the domain to Cloudflare or set ingress.zone_id")
	// ErrLastServer means draining would leave no server in rotation.
	ErrLastServer = errors.New("refusing to drain the last server in rotation: the site would go down")
)

// Origin is one server in the pool.
type Origin struct {
	Name    string `json:"name"`
	Address string `json:"address"`
	// Enabled is false while the server is drained (out of rotation).
	Enabled bool `json:"enabled"`
}

// Monitor is the health check Cloudflare runs against every origin.
type Monitor struct {
	ID          string `json:"id"`
	Description string `json:"description"`
	Path        string `json:"path"`
	// Host is the Host header the probe sends: the app's domain.
	Host string `json:"host"`
	// ProbeZone is the monitor's "Simulate Zone": the probes leave Cloudflare
	// with this zone's settings. Cloudflare documents it as what makes a
	// monitor work with Origin CA certificates, set to the load balancer's
	// own zone, rather than turning certificate checks off:
	// https://developers.cloudflare.com/load-balancing/monitors/create-monitor/
	// https://developers.cloudflare.com/load-balancing/troubleshooting/load-balancing-faq/
	// So certificates are always checked (allow_insecure stays false).
	ProbeZone string `json:"probe_zone"`
}

// Pool is the set of origins traffic is spread over.
type Pool struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	MonitorID string   `json:"monitor_id"`
	Origins   []Origin `json:"origins"`
}

// LB is the load balancer for one hostname.
type LB struct {
	ID string `json:"id"`
	// Name is the hostname.
	Name     string `json:"name"`
	PoolID   string `json:"pool_id"`
	Proxied  bool   `json:"proxied"`
	Affinity string `json:"session_affinity"`
}

// MonitorAPI is the health monitors of the account. Find returns
// ErrNotFound when there is none.
type MonitorAPI interface {
	FindMonitor(ctx context.Context, description string) (*Monitor, error)
	CreateMonitor(ctx context.Context, monitor *Monitor) (string, error)
	UpdateMonitor(ctx context.Context, monitor *Monitor) error
}

// PoolAPI is the pools of the account. Find returns ErrNotFound when there
// is none.
type PoolAPI interface {
	FindPool(ctx context.Context, name string) (*Pool, error)
	CreatePool(ctx context.Context, pool *Pool) (string, error)
	UpdatePool(ctx context.Context, pool *Pool) error
}

// LBAPI is the load balancers of the zone. Find returns ErrNotFound when
// there is none.
type LBAPI interface {
	FindLB(ctx context.Context, name string) (*LB, error)
	CreateLB(ctx context.Context, lb *LB) (string, error)
	UpdateLB(ctx context.Context, lb *LB) error
}

// Zone is a Cloudflare zone.
type Zone struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// ZoneAPI looks zones up. FindZone returns ErrNotFound when the account has
// no zone of that exact name.
type ZoneAPI interface {
	FindZone(ctx context.Context, name string) (*Zone, error)
	GetZone(ctx context.Context, id string) (*Zone, error)
}

// minZoneLabels is the shortest name ResolveZone tries: a registrable
// domain has at least two labels.
const minZoneLabels = 2

// ResolveZone is the zone the load balancer for hostname lives in. An
// explicit zoneID (ingress.zone_id, CLOUDFLARE_ZONE_ID) always wins and is
// only looked up for its name. Otherwise it tries hostname, then each parent
// (shop.example.com, example.com), and stops at two labels.
func ResolveZone(ctx context.Context, api ZoneAPI, hostname, zoneID string) (*Zone, error) {
	if zoneID != "" {
		zone, err := api.GetZone(ctx, zoneID)
		if err != nil {
			return nil, fmt.Errorf("zone %s: %w", zoneID, err)
		}

		return zone, nil
	}

	labels := strings.Split(strings.TrimSuffix(strings.ToLower(hostname), "."), ".")

	for start := 0; len(labels)-start >= minZoneLabels; start++ {
		name := strings.Join(labels[start:], ".")

		zone, err := api.FindZone(ctx, name)
		if err == nil {
			return zone, nil
		}

		if !errors.Is(err, ErrNotFound) {
			return nil, fmt.Errorf("find zone %s: %w", name, err)
		}
	}

	return nil, fmt.Errorf("%w (%s)", ErrNoZone, hostname)
}

// API is what Reconcile needs from Cloudflare.
type API interface {
	MonitorAPI
	PoolAPI
	LBAPI
}

// Desired is the state nextdeploy.yml asks for.
type Desired struct {
	App        string
	Hostname   string
	HealthPath string
	// Affinity is "none" or "cookie".
	Affinity string
	// Zone is the name of the Cloudflare zone the load balancer lives in
	// (see ResolveZone); the monitor probes as that zone.
	Zone string
	// Servers are the origins. Their Enabled field is ignored: see
	// mergeOrigins.
	Servers []Origin
}

// Change actions.
const (
	ActionCreate = "create"
	ActionUpdate = "update"
)

// Resources a Change names.
const (
	ResourceMonitor = "monitor"
	ResourcePool    = "pool"
	ResourceLB      = "load_balancer"
)

// Change is one thing Reconcile did, or would do with dryRun.
type Change struct {
	// Action is ActionCreate or ActionUpdate.
	Action string `json:"action"`
	// Resource is ResourceMonitor, ResourcePool or ResourceLB.
	Resource string `json:"resource"`
	Detail   string `json:"detail"`
}

// poolNameUnsafe is every character Cloudflare refuses in a pool name.
var poolNameUnsafe = regexp.MustCompile(`[^A-Za-z0-9_-]`)

// PoolName is the pool NextDeploy owns for an app. Cloudflare allows only
// letters, digits, - and _ in pool names.
func PoolName(app string) string { return "nextdeploy-" + poolNameUnsafe.ReplaceAllString(app, "-") }

// MonitorDescription tags the monitor NextDeploy owns for an app.
func MonitorDescription(app string) string { return "nextdeploy:" + app }

// reconciler is one Reconcile call.
type reconciler struct {
	api     API
	desired *Desired
	dryRun  bool
	changes []Change
}

func (r *reconciler) note(action, resource, detail string) {
	r.changes = append(r.changes, Change{Action: action, Resource: resource, Detail: detail})
}

// Reconcile makes Cloudflare match desired: monitor, then pool, then load
// balancer (each needs the previous one's id), each created if missing and
// updated if different. With dryRun it only reports what it would change.
//
// It only touches resources NextDeploy owns, found by name: the monitor
// described MonitorDescription(app), the pool PoolName(app) and the load
// balancer named after the hostname. Updates are PATCHes of the fields
// NextDeploy sets, so settings changed in the dashboard (notification
// emails, check regions) survive.
func Reconcile(ctx context.Context, api API, desired *Desired, dryRun bool) ([]Change, error) {
	if len(desired.Servers) == 0 {
		return nil, ErrNoServers
	}

	run := &reconciler{api: api, desired: desired, dryRun: dryRun, changes: nil}

	monitorID, err := run.monitor(ctx)
	if err != nil {
		return run.changes, err
	}

	poolID, err := run.pool(ctx, monitorID)
	if err != nil {
		return run.changes, err
	}

	err = run.loadBalancer(ctx, poolID)

	return run.changes, err
}

func (r *reconciler) monitor(ctx context.Context) (string, error) {
	want := Monitor{
		ID: "", Description: MonitorDescription(r.desired.App), Path: r.desired.HealthPath,
		Host: r.desired.Hostname, ProbeZone: r.desired.Zone,
	}

	have, err := r.api.FindMonitor(ctx, want.Description)
	if errors.Is(err, ErrNotFound) {
		r.note(ActionCreate, ResourceMonitor, fmt.Sprintf("GET https://%s%s on every server", want.Host, want.Path))

		if r.dryRun {
			return "", nil
		}

		id, createErr := r.api.CreateMonitor(ctx, &want)
		if createErr != nil {
			return "", fmt.Errorf("create monitor: %w", createErr)
		}

		return id, nil
	}

	if err != nil {
		return "", fmt.Errorf("find monitor: %w", err)
	}

	if have.Path == want.Path && have.Host == want.Host && have.ProbeZone == want.ProbeZone {
		return have.ID, nil
	}

	want.ID = have.ID
	r.note(ActionUpdate, ResourceMonitor, fmt.Sprintf("GET https://%s%s (was https://%s%s)", want.Host, want.Path,
		have.Host, have.Path))

	if !r.dryRun {
		err = r.api.UpdateMonitor(ctx, &want)
		if err != nil {
			return "", fmt.Errorf("update monitor: %w", err)
		}
	}

	return have.ID, nil
}

func (r *reconciler) pool(ctx context.Context, monitorID string) (string, error) {
	name := PoolName(r.desired.App)

	have, err := r.api.FindPool(ctx, name)
	if errors.Is(err, ErrNotFound) {
		origins := mergeOrigins(nil, r.desired.Servers)
		r.note(ActionCreate, ResourcePool, fmt.Sprintf("%s with %s", name, originList(origins)))

		if r.dryRun {
			return "", nil
		}

		id, createErr := r.api.CreatePool(ctx, &Pool{ID: "", Name: name, MonitorID: monitorID, Origins: origins})
		if createErr != nil {
			return "", fmt.Errorf("create pool: %w", createErr)
		}

		return id, nil
	}

	if err != nil {
		return "", fmt.Errorf("find pool: %w", err)
	}

	origins := mergeOrigins(have.Origins, r.desired.Servers)
	if have.MonitorID == monitorID && slices.Equal(have.Origins, origins) {
		return have.ID, nil
	}

	r.note(ActionUpdate, ResourcePool, fmt.Sprintf("%s: %s -> %s", name, originList(have.Origins), originList(origins)))

	if !r.dryRun {
		err = r.api.UpdatePool(ctx, &Pool{ID: have.ID, Name: name, MonitorID: monitorID, Origins: origins})
		if err != nil {
			return "", fmt.Errorf("update pool: %w", err)
		}
	}

	return have.ID, nil
}

func (r *reconciler) loadBalancer(ctx context.Context, poolID string) error {
	want := LB{ID: "", Name: r.desired.Hostname, PoolID: poolID, Proxied: true, Affinity: affinity(r.desired.Affinity)}

	have, err := r.api.FindLB(ctx, want.Name)
	if errors.Is(err, ErrNotFound) {
		r.note(ActionCreate, ResourceLB, want.Name+" (proxied, session affinity "+want.Affinity+")")

		if r.dryRun {
			return nil
		}

		_, err = r.api.CreateLB(ctx, &want)
		if err != nil {
			return fmt.Errorf("create load balancer: %w", err)
		}

		return nil
	}

	if err != nil {
		return fmt.Errorf("find load balancer: %w", err)
	}

	if have.PoolID == poolID && have.Proxied && have.Affinity == want.Affinity {
		return nil
	}

	want.ID = have.ID
	r.note(ActionUpdate, ResourceLB, want.Name+" (proxied, session affinity "+want.Affinity+")")

	if r.dryRun {
		return nil
	}

	err = r.api.UpdateLB(ctx, &want)
	if err != nil {
		return fmt.Errorf("update load balancer: %w", err)
	}

	return nil
}

// mergeOrigins builds the pool's origins from the configured servers,
// keeping each existing origin's enabled flag. Re-running apply must never
// put a drained server back into rotation; new servers start enabled.
func mergeOrigins(existing, servers []Origin) []Origin {
	enabled := make(map[string]bool, len(existing))
	for _, origin := range existing {
		enabled[origin.Name] = origin.Enabled
	}

	out := make([]Origin, 0, len(servers))

	for _, server := range servers {
		isEnabled, seen := enabled[server.Name]
		if !seen {
			isEnabled = true
		}

		out = append(out, Origin{Name: server.Name, Address: server.Address, Enabled: isEnabled})
	}

	return out
}

func originList(origins []Origin) string {
	parts := make([]string, len(origins))

	for i, origin := range origins {
		parts[i] = origin.Name
		if !origin.Enabled {
			parts[i] += " (drained)"
		}
	}

	return "[" + strings.Join(parts, ", ") + "]"
}

// Session affinity values Cloudflare takes.
const (
	affinityNone   = "none"
	affinityCookie = "cookie"
)

func affinity(value string) string {
	if value == affinityCookie {
		return value
	}

	return affinityNone
}

// SetServerEnabled takes one server out of rotation (drain) or puts it back
// (undrain). Only that origin changes; the others keep their state. It is a
// read-modify-write of the whole pool, so callers in one process must not
// run two at once (fleet serializes them); two operators draining at the
// same moment can still overwrite each other.
func SetServerEnabled(ctx context.Context, api PoolAPI, app, server string, enabled bool) error {
	_, err := SwitchServer(ctx, api, app, server, enabled)

	return err
}

// SwitchServer is SetServerEnabled that also reports whether the server was
// in rotation before the call. A fleet deploy uses it to tell a server it
// drained from one an operator drained by hand, which it must leave out.
func SwitchServer(ctx context.Context, api PoolAPI, app, server string, enabled bool) (wasEnabled bool, err error) {
	pool, err := findAppPool(ctx, api, app)
	if err != nil {
		return false, err
	}

	origins := slices.Clone(pool.Origins)

	index := slices.IndexFunc(origins, func(origin Origin) bool { return origin.Name == server })
	if index < 0 {
		return false, fmt.Errorf("%q: %w %s", server, ErrUnknownServer, pool.Name)
	}

	wasEnabled = origins[index].Enabled
	changed := wasEnabled != enabled
	origins[index].Enabled = enabled

	if !changed {
		return wasEnabled, nil
	}

	// Only a drain can leave nobody in rotation: an undrained origin is on.
	if !slices.ContainsFunc(origins, func(origin Origin) bool { return origin.Enabled }) {
		return wasEnabled, ErrLastServer
	}

	pool.Origins = origins

	err = api.UpdatePool(ctx, pool)
	if err != nil {
		return wasEnabled, fmt.Errorf("update pool: %w", err)
	}

	return wasEnabled, nil
}

// InRotation returns the servers the app's pool sends traffic to: its
// enabled origins, in pool order.
func InRotation(ctx context.Context, api PoolAPI, app string) ([]string, error) {
	pool, err := findAppPool(ctx, api, app)
	if err != nil {
		return nil, err
	}

	enabled := make([]string, 0, len(pool.Origins))

	for _, origin := range pool.Origins {
		if origin.Enabled {
			enabled = append(enabled, origin.Name)
		}
	}

	return enabled, nil
}

// findAppPool reads the app's pool, ErrNoPool when there is none.
func findAppPool(ctx context.Context, api PoolAPI, app string) (*Pool, error) {
	pool, err := api.FindPool(ctx, PoolName(app))
	if errors.Is(err, ErrNotFound) {
		return nil, fmt.Errorf("%w (pool %s)", ErrNoPool, PoolName(app))
	}

	if err != nil {
		return nil, fmt.Errorf("find pool: %w", err)
	}

	return pool, nil
}
