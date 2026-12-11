package ingress

import (
	"context"
	"fmt"
	"time"

	"github.com/cloudflare/cloudflare-go/v6"
	"github.com/cloudflare/cloudflare-go/v6/load_balancers"
	"github.com/cloudflare/cloudflare-go/v6/option"
	"github.com/cloudflare/cloudflare-go/v6/zones"
)

// Health monitor settings: an HTTPS GET of the health path with the app's
// Host header every minute, 2xx expected, down after two failures in a row.
const (
	monitorInterval        = 60
	monitorTimeout         = 5
	monitorRetries         = 1
	monitorConsecutiveDown = 2
	monitorConsecutiveUp   = 2
	monitorExpectedCodes   = "2xx"
	// hostHeader is the header the probe sends the app's domain in.
	hostHeader = "Host"
	// managedDescription marks the pool and load balancer in the dashboard.
	managedDescription = "Managed by NextDeploy"
	// requestTimeout bounds each API call; maxRetries lets a transient
	// 429/5xx recover. The same as the serverless management client.
	requestTimeout = 30 * time.Second
	maxRetries     = 3
)

// Cloudflare implements API with the official SDK. Monitors and pools belong
// to the account; load balancers belong to the zone.
type Cloudflare struct {
	client    *cloudflare.Client
	accountID string
	zoneID    string
}

// NewCloudflare builds the adapter. Extra options are for tests
// (option.WithBaseURL pointing at an httptest server).
func NewCloudflare(apiToken, accountID, zoneID string, opts ...option.RequestOption) *Cloudflare {
	opts = append([]option.RequestOption{
		option.WithAPIToken(apiToken),
		option.WithMaxRetries(maxRetries),
		option.WithRequestTimeout(requestTimeout),
	}, opts...)

	return &Cloudflare{client: cloudflare.NewClient(opts...), accountID: accountID, zoneID: zoneID}
}

// FindMonitor finds the monitor with this description.
func (c *Cloudflare) FindMonitor(ctx context.Context, description string) (*Monitor, error) {
	iter := c.client.LoadBalancers.Monitors.ListAutoPaging(ctx,
		load_balancers.MonitorListParams{AccountID: cloudflare.F(c.accountID)})

	for iter.Next() {
		monitor := iter.Current()
		if monitor.Description != description {
			continue
		}

		host := ""
		if values := monitor.Header[hostHeader]; len(values) > 0 {
			host = values[0]
		}

		probeZone := monitor.ProbeZone
		if monitor.AllowInsecure {
			// Certificate checks off (set by hand): not what NextDeploy
			// wants, so make the monitor count as different.
			probeZone = ""
		}

		return &Monitor{
			ID: monitor.ID, Description: monitor.Description, Path: monitor.Path, Host: host, ProbeZone: probeZone,
		}, nil
	}

	return nil, listResult(iter.Err())
}

// CreateMonitor creates the health monitor.
func (c *Cloudflare) CreateMonitor(ctx context.Context, monitor *Monitor) (string, error) {
	res, err := c.client.LoadBalancers.Monitors.New(ctx, load_balancers.MonitorNewParams{
		AccountID:       cloudflare.F(c.accountID),
		Description:     cloudflare.F(monitor.Description),
		Type:            cloudflare.F(load_balancers.MonitorNewParamsTypeHTTPS),
		Method:          cloudflare.F("GET"),
		Path:            cloudflare.F(monitor.Path),
		Header:          cloudflare.F(map[string][]string{hostHeader: {monitor.Host}}),
		ExpectedCodes:   cloudflare.F(monitorExpectedCodes),
		Interval:        cloudflare.F(int64(monitorInterval)),
		Timeout:         cloudflare.F(int64(monitorTimeout)),
		Retries:         cloudflare.F(int64(monitorRetries)),
		ConsecutiveDown: cloudflare.F(int64(monitorConsecutiveDown)),
		ConsecutiveUp:   cloudflare.F(int64(monitorConsecutiveUp)),
		AllowInsecure:   cloudflare.F(false),
		ProbeZone:       cloudflare.F(monitor.ProbeZone),
		FollowRedirects: cloudflare.F(false),
	})
	if err != nil {
		return "", fmt.Errorf("cloudflare: %w", err)
	}

	return res.ID, nil
}

// UpdateMonitor PATCHes the path, Host header, probe zone and certificate
// check only.
func (c *Cloudflare) UpdateMonitor(ctx context.Context, monitor *Monitor) error {
	_, err := c.client.LoadBalancers.Monitors.Edit(ctx, monitor.ID, load_balancers.MonitorEditParams{
		AccountID:     cloudflare.F(c.accountID),
		Path:          cloudflare.F(monitor.Path),
		Header:        cloudflare.F(map[string][]string{hostHeader: {monitor.Host}}),
		AllowInsecure: cloudflare.F(false),
		ProbeZone:     cloudflare.F(monitor.ProbeZone),
	})
	if err != nil {
		return fmt.Errorf("cloudflare: %w", err)
	}

	return nil
}

// UseZone sets the zone the load balancer calls go to (see ResolveZone).
func (c *Cloudflare) UseZone(zoneID string) { c.zoneID = zoneID }

// FindZone finds the account's zone of exactly this name.
func (c *Cloudflare) FindZone(ctx context.Context, name string) (*Zone, error) {
	iter := c.client.Zones.ListAutoPaging(ctx, zones.ZoneListParams{
		Name:    cloudflare.F(name),
		Account: cloudflare.F(zones.ZoneListParamsAccount{ID: cloudflare.F(c.accountID)}),
	})

	for iter.Next() {
		zone := iter.Current()
		if zone.Name == name {
			return &Zone{ID: zone.ID, Name: zone.Name}, nil
		}
	}

	return nil, listResult(iter.Err())
}

// GetZone reads one zone by id.
func (c *Cloudflare) GetZone(ctx context.Context, id string) (*Zone, error) {
	zone, err := c.client.Zones.Get(ctx, zones.ZoneGetParams{ZoneID: cloudflare.F(id)})
	if err != nil {
		return nil, fmt.Errorf("cloudflare: %w", err)
	}

	return &Zone{ID: zone.ID, Name: zone.Name}, nil
}

// FindPool finds the pool with this name.
func (c *Cloudflare) FindPool(ctx context.Context, name string) (*Pool, error) {
	iter := c.client.LoadBalancers.Pools.ListAutoPaging(ctx,
		load_balancers.PoolListParams{AccountID: cloudflare.F(c.accountID)})

	for iter.Next() {
		pool := iter.Current()
		if pool.Name != name {
			continue
		}

		out := &Pool{ID: pool.ID, Name: pool.Name, MonitorID: pool.Monitor, Origins: nil}
		for idx := range pool.Origins {
			origin := &pool.Origins[idx]
			out.Origins = append(out.Origins, Origin{Name: origin.Name, Address: origin.Address, Enabled: origin.Enabled})
		}

		return out, nil
	}

	return nil, listResult(iter.Err())
}

func originParams(origins []Origin) []load_balancers.OriginParam {
	out := make([]load_balancers.OriginParam, len(origins))

	for i, origin := range origins {
		out[i] = load_balancers.OriginParam{
			Name:    cloudflare.F(origin.Name),
			Address: cloudflare.F(origin.Address),
			Enabled: cloudflare.F(origin.Enabled),
			Weight:  cloudflare.F(1.0),
		}
	}

	return out
}

// CreatePool creates the pool.
func (c *Cloudflare) CreatePool(ctx context.Context, pool *Pool) (string, error) {
	res, err := c.client.LoadBalancers.Pools.New(ctx, load_balancers.PoolNewParams{
		AccountID:   cloudflare.F(c.accountID),
		Name:        cloudflare.F(pool.Name),
		Description: cloudflare.F(managedDescription),
		Monitor:     cloudflare.F(pool.MonitorID),
		Origins:     cloudflare.F(originParams(pool.Origins)),
	})
	if err != nil {
		return "", fmt.Errorf("cloudflare: %w", err)
	}

	return res.ID, nil
}

// UpdatePool PATCHes the monitor and origins only, so settings changed by
// hand in the dashboard (notifications, check regions) stay.
func (c *Cloudflare) UpdatePool(ctx context.Context, pool *Pool) error {
	params := load_balancers.PoolEditParams{
		AccountID: cloudflare.F(c.accountID),
		Origins:   cloudflare.F(originParams(pool.Origins)),
	}

	if pool.MonitorID != "" {
		params.Monitor = cloudflare.F(pool.MonitorID)
	}

	_, err := c.client.LoadBalancers.Pools.Edit(ctx, pool.ID, params)
	if err != nil {
		return fmt.Errorf("cloudflare: %w", err)
	}

	return nil
}

// FindLB finds the load balancer for this hostname. Its PoolID is set only
// when the pool is its single default and fallback pool, the shape
// NextDeploy creates; anything else counts as different and is updated.
func (c *Cloudflare) FindLB(ctx context.Context, name string) (*LB, error) {
	iter := c.client.LoadBalancers.ListAutoPaging(ctx,
		load_balancers.LoadBalancerListParams{ZoneID: cloudflare.F(c.zoneID)})

	for iter.Next() {
		balancer := iter.Current()
		if balancer.Name != name {
			continue
		}

		out := &LB{
			ID: balancer.ID, Name: balancer.Name, PoolID: "", Proxied: balancer.Proxied,
			Affinity: string(balancer.SessionAffinity),
		}

		if len(balancer.DefaultPools) == 1 && balancer.FallbackPool == balancer.DefaultPools[0] {
			out.PoolID = balancer.FallbackPool
		}

		if out.Affinity == "" {
			out.Affinity = affinityNone
		}

		return out, nil
	}

	return nil, listResult(iter.Err())
}

// CreateLB creates the proxied load balancer with the pool as its only
// default and fallback pool.
func (c *Cloudflare) CreateLB(ctx context.Context, balancer *LB) (string, error) {
	res, err := c.client.LoadBalancers.New(ctx, load_balancers.LoadBalancerNewParams{
		ZoneID:          cloudflare.F(c.zoneID),
		Name:            cloudflare.F(balancer.Name),
		Description:     cloudflare.F(managedDescription),
		DefaultPools:    cloudflare.F([]string{balancer.PoolID}),
		FallbackPool:    cloudflare.F(balancer.PoolID),
		Proxied:         cloudflare.F(balancer.Proxied),
		SteeringPolicy:  cloudflare.F(load_balancers.SteeringPolicyOff),
		SessionAffinity: cloudflare.F(load_balancers.SessionAffinity(balancer.Affinity)),
	})
	if err != nil {
		return "", fmt.Errorf("cloudflare: %w", err)
	}

	return res.ID, nil
}

// UpdateLB PATCHes the pools, proxying and session affinity only.
func (c *Cloudflare) UpdateLB(ctx context.Context, balancer *LB) error {
	_, err := c.client.LoadBalancers.Edit(ctx, balancer.ID, load_balancers.LoadBalancerEditParams{
		ZoneID:          cloudflare.F(c.zoneID),
		DefaultPools:    cloudflare.F([]string{balancer.PoolID}),
		FallbackPool:    cloudflare.F(balancer.PoolID),
		Proxied:         cloudflare.F(balancer.Proxied),
		SessionAffinity: cloudflare.F(load_balancers.SessionAffinity(balancer.Affinity)),
	})
	if err != nil {
		return fmt.Errorf("cloudflare: %w", err)
	}

	return nil
}

// listResult is a Find's error when nothing matched: the listing's own
// error, or ErrNotFound.
func listResult(err error) error {
	if err != nil {
		return fmt.Errorf("cloudflare: %w", err)
	}

	return ErrNotFound
}
