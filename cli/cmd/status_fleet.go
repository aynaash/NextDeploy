package cmd

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aynaash/nextdeploy/v2/shared"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// statusFleetServer is one server's row in `status --all --json`.
type statusFleetServer struct {
	Server string `json:"server"`
	// Reachable is false when SSH failed; Error says why.
	Reachable bool `json:"reachable"`
	// Release is the live release id ("" when nothing is deployed).
	Release string `json:"release"`
	// Service is the daemon's Status line ("Online", "Offline", ...).
	Service string            `json:"service"`
	Detail  map[string]string `json:"detail,omitempty"`
	Error   string            `json:"error,omitempty"`
}

// statusFleetReport is the `status --all --json` shape. Healthy is true only
// when every server is reachable, Online and on the same release (and the
// live URL answers, when there is a domain).
type statusFleetReport struct {
	App           string              `json:"app"`
	Environment   string              `json:"environment"`
	Healthy       bool                `json:"healthy"`
	LiveURL       string              `json:"live_url"`
	MixedReleases bool                `json:"mixed_releases"`
	ProbedAt      time.Time           `json:"probed_at"`
	Releases      []string            `json:"releases"`
	Servers       []statusFleetServer `json:"servers"`
	Status        string              `json:"status"`
	Target        string              `json:"target"`
}

// statusFleet queries every server in parallel and prints one row each.
// It exits 1 when the fleet is not healthy, in text and JSON mode alike.
func statusFleet(
	ctx context.Context, log *shared.Logger, cfg *config.NextDeployConfig, opts statusOptions, deps remoteCommandDeps,
) error {
	nodes, err := fleetNodes(cfg, deps, deps.selection())
	if err != nil {
		log.Error("%v", err)

		return exitWith(1)
	}
	defer closeNodes(nodes)

	timeoutCtx, cancel := context.WithTimeout(ctx, statusQueryTimeout)
	defer cancel()

	servers := make([]statusFleetServer, len(nodes))

	var group sync.WaitGroup
	for idx, node := range nodes {
		group.Go(func() { servers[idx] = statusOfNode(timeoutCtx, node, cfg.App.Name) })
	}

	group.Wait()

	rep := summarizeFleetStatus(cfg, servers)
	if rep.Healthy && rep.LiveURL != "" {
		rep.Status, rep.Healthy = statusDescribeProbe(probeEndpoint(timeoutCtx, rep.LiveURL))
	}

	if opts.jsonOutput {
		err = statusPrintJSON(rep)
		if err != nil {
			return err
		}
	} else {
		statusPrintFleet(&rep)
	}

	if !rep.Healthy {
		return exitWith(1)
	}

	return nil
}

// statusOfNode reads one server's live release and daemon status.
func statusOfNode(ctx context.Context, node *sshNode, app string) statusFleetServer {
	row := statusFleetServer{
		Server: node.Name(), Reachable: false, Release: "", Service: "", Detail: nil, Error: "",
	}

	release, err := node.ActiveRelease(ctx, app)
	if err != nil {
		row.Error = err.Error()

		return row
	}

	row.Reachable, row.Release = true, release

	output, err := node.run(ctx, "sudo /usr/local/bin/nextdeployd status --appName="+shellQuote(app))
	if err != nil {
		row.Error = err.Error()

		return row
	}

	if idx := strings.Index(output, "Status:"); idx >= 0 {
		output = output[idx:]
	}

	row.Detail = parseDaemonStatus(output)
	row.Service = row.Detail["status"]

	return row
}

// summarizeFleetStatus rolls the rows up into the report.
func summarizeFleetStatus(cfg *config.NextDeployConfig, servers []statusFleetServer) statusFleetReport {
	healthy := true
	releases := []string{}

	for idx := range servers {
		row := &servers[idx]
		if !row.Reachable || row.Service != statusOnline {
			healthy = false
		}

		if row.Reachable && !slices.Contains(releases, row.Release) {
			releases = append(releases, row.Release)
		}
	}

	slices.Sort(releases)

	mixed := len(releases) > 1
	status := fleetStatusText(releases, healthy)

	liveURL := ""
	if cfg.App.Domain.Name != "" {
		liveURL = "https://" + cfg.App.Domain.Name
	}

	return statusFleetReport{
		App: cfg.App.Name, Environment: cfg.App.Environment, Healthy: healthy && !mixed,
		LiveURL: liveURL, MixedReleases: mixed, ProbedAt: time.Now().UTC(),
		Releases: releases, Servers: servers, Status: status, Target: targetVPS,
	}
}

// fleetStatusText is the one-line fleet status.
func fleetStatusText(releases []string, healthy bool) string {
	switch {
	case len(releases) > 1:
		return "Mixed releases (" + strings.Join(releases, ", ") + ")"
	case !healthy:
		return "Degraded (not every server is reachable and online)"
	default:
		return statusOnline
	}
}

// statusPrintFleet prints the human table.
func statusPrintFleet(rep *statusFleetReport) {
	fmt.Printf("\n🚀 NextDeploy Status: %s (%d servers)\n", rep.App, len(rep.Servers))
	fmt.Println(statusRule)

	for idx := range rep.Servers {
		row := &rep.Servers[idx]
		switch {
		case !row.Reachable:
			fmt.Printf("  %-16s UNREACHABLE  %s\n", row.Server, row.Error)
		case row.Error != "":
			fmt.Printf("  %-16s %-22s %s\n", row.Server, orNone(row.Release), row.Error)
		default:
			fmt.Printf("  %-16s %-22s %s\n", row.Server, orNone(row.Release), row.Service)
		}
	}

	fmt.Println(statusRule)
	fmt.Printf("  Fleet: %s\n", rep.Status)
}
