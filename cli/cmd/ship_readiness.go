package cmd

import (
	"context"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aynaash/nextdeploy/v2/cli/internal/buildflow"
	"github.com/aynaash/nextdeploy/v2/cli/internal/fleet"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

const (
	// readinessSecretsTimeout bounds reading one server's secret names.
	readinessSecretsTimeout = 20 * time.Second

	// keyChecksumPrefix and keyChecksumAbsent are the daemon's answers to
	// `secrets --action=checksum --key=K`. A daemon from before --key
	// answers with the whole-file checksum, which has neither form.
	keyChecksumPrefix = "key-sha256:"
	keyChecksumAbsent = "key-absent"
)

// readinessKeys are the secrets whose values must match on every server.
func readinessKeys() []string {
	return []string{fleet.RedisURLEnv, fleet.ActionsKeyEnv}
}

// nextConfigNames are the next.config files Next reads, in its order.
func nextConfigNames() []string {
	return []string{"next.config.ts", "next.config.mts", "next.config.mjs", "next.config.js", "next.config.cjs"}
}

// findNextConfig returns the project's next.config file name, or "".
func findNextConfig() string {
	for _, name := range nextConfigNames() {
		_, err := os.Stat(name)
		if err == nil {
			return name
		}
	}

	return ""
}

// staticReadiness is what can be checked before the build and before any
// server is contacted: nextdeploy.yml, next.config and the source.
func staticReadiness(cfg *config.NextDeployConfig, servers []string) *fleet.ReadinessInput {
	readiness := &fleet.ReadinessInput{
		Servers:            servers,
		ISRRoutes:          0,
		DataCacheFile:      "",
		UseCacheFile:       "",
		HasServerActions:   false,
		OutputMode:         "",
		CustomCacheHandler: false,
		SharedCache:        cfg.Deployment.Cache(),
		Secrets:            nil,
		Domain:             cfg.App.Domain.Name,
		DNSProvider:        cfg.DNSProviderName(),
		OriginCA:           cfg.Ingress.OriginCA(),
	}

	if name := findNextConfig(); name != "" {
		// #nosec G304 -- next.config in the project being shipped.
		text, err := os.ReadFile(name)
		if err == nil {
			readiness.CustomCacheHandler = fleet.ConfigSetsCacheHandler(string(text))
		}
	}

	scan, err := fleet.ScanSource(os.DirFS("."))
	if err == nil {
		readiness.DataCacheFile, readiness.UseCacheFile = scan.DataCacheFile, scan.UseCacheFile
	}

	return readiness
}

// configServerNames lists every server in nextdeploy.yml, in order.
func configServerNames(cfg *config.NextDeployConfig) []string {
	names := make([]string, 0, len(cfg.Servers))
	for i := range cfg.Servers {
		names = append(names, config.ServerLabel(&cfg.Servers[i]))
	}

	return names
}

// fleetReadinessBeforeBuild refuses, in seconds and before connecting, an
// app that cannot run on several servers as configured. Warnings wait for
// the full check after the build, so they print once.
func (r *shipRun) fleetReadinessBeforeBuild(cfg *config.NextDeployConfig) error {
	findings := fleet.CheckReadiness(staticReadiness(cfg, configServerNames(cfg)))
	if !fleet.HasErrors(findings) {
		return nil
	}

	r.rep.Server = shipServerAll

	return r.reportReadiness(findings, len(cfg.Servers))
}

// fleetReadiness runs every check once the build and the servers can be
// read: ISR routes and Server Actions from the build, each server's secret
// names. It logs every finding and refuses on an error.
func (r *shipRun) fleetReadiness(
	ctx context.Context, cfg *config.NextDeployConfig, result *buildflow.Result, nodes []*sshNode,
) error {
	targets := r.readinessTargets(nodes)

	readiness := staticReadiness(cfg, nodeNames(targets))
	readiness.ISRRoutes = len(result.Payload.RouteInfo.ISRRoutes)
	readiness.OutputMode = string(result.Payload.OutputMode)
	readiness.HasServerActions = buildHasServerActions(result)
	readiness.Secrets = readFleetSecrets(ctx, targets)

	findings := fleet.CheckReadiness(readiness)
	if len(findings) == 0 {
		return nil
	}

	return r.reportReadiness(findings, len(targets))
}

// oneServerReadiness is for `ship --server <name>` on a config with several
// servers: the app still runs on all of them, so the same checks run (the
// project, the build, and every server's secret names and key checksums,
// read-only, where reachable), but only as warnings. Deploying one server
// doesn't make a fleet problem worse, and refusing would block the fix.
func (r *shipRun) oneServerReadiness(ctx context.Context, cfg *config.NextDeployConfig, result *buildflow.Result) {
	if r.opts.all || len(cfg.Servers) <= 1 {
		return
	}

	deps := defaultRemoteCommandDeps()
	deps.openSSH = r.fleetOpener()

	nodes, err := fleetNodes(cfg, deps, config.ServerSelection{Name: "", All: true})
	if err != nil {
		return
	}
	defer closeNodes(nodes)

	readiness := staticReadiness(cfg, nodeNames(nodes))
	readiness.ISRRoutes = len(result.Payload.RouteInfo.ISRRoutes)
	readiness.OutputMode = string(result.Payload.OutputMode)
	readiness.HasServerActions = buildHasServerActions(result)
	readiness.Secrets = readFleetSecrets(ctx, nodes)

	findings := fleet.CheckReadiness(readiness)
	if len(findings) == 0 {
		return
	}

	for i := range findings {
		findings[i].Level = fleet.LevelWarn
	}

	r.log.Warn("This app runs on %d servers; `ship --server` deploys one, so these are warnings here "+
		"(`ship --all` refuses the errors among them):", len(nodes))

	r.logReadiness(findings)
}

// reportReadiness records and logs findings, and refuses on an error.
func (r *shipRun) reportReadiness(findings []fleet.Finding, servers int) error {
	r.logReadiness(findings)

	if !fleet.HasErrors(findings) {
		return nil
	}

	return r.failf("config", "This app is not ready to run on %d servers; nothing was changed. "+
		"Fix the errors above (`readiness` in --json) and run `nextdeploy ship --all` again.", servers)
}

// logReadiness records findings in the report and logs each with its fix.
func (r *shipRun) logReadiness(findings []fleet.Finding) {
	r.rep.Readiness = findings

	for _, finding := range findings {
		line := "[" + finding.Code + "] " + finding.Message
		if finding.Fix != "" {
			line += "\n    fix: " + finding.Fix
		}

		if finding.Level == fleet.LevelError {
			r.log.Error("%s", line)
		} else {
			r.log.Warn("%s", line)
		}
	}
}

// readinessTargets are the nodes that will take the release: every node
// except those the preflight skipped as unreachable (--allow-partial).
func (r *shipRun) readinessTargets(nodes []*sshNode) []*sshNode {
	skipped := map[string]bool{}

	if r.rep.Fleet != nil {
		for _, node := range r.rep.Fleet.Nodes {
			skipped[node.Server] = node.Skipped
		}
	}

	targets := make([]*sshNode, 0, len(nodes))
	for _, node := range nodes {
		if !skipped[node.name] {
			targets = append(targets, node)
		}
	}

	return targets
}

func nodeNames(nodes []*sshNode) []string {
	names := make([]string, 0, len(nodes))
	for _, node := range nodes {
		names = append(names, node.name)
	}

	return names
}

// buildHasServerActions is the build's own answer (nextcore reads Next's
// server-reference-manifest.json).
func buildHasServerActions(result *buildflow.Result) bool {
	features := result.Payload.DetectedFeatures

	return features != nil && features.HasServerActions
}

// readFleetSecrets reads every node's secret names and the checksums of
// the keys that must match, in parallel. A node that cannot be read is
// left out of the map (reported as unreadable).
func readFleetSecrets(ctx context.Context, nodes []*sshNode) map[string]*fleet.ServerSecrets {
	found := make([]*fleet.ServerSecrets, len(nodes))

	var group sync.WaitGroup
	for idx, node := range nodes {
		group.Go(func() {
			nodeCtx, cancel := context.WithTimeout(ctx, readinessSecretsTimeout)
			defer cancel()

			found[idx] = node.secrets(nodeCtx)
		})
	}

	group.Wait()

	out := make(map[string]*fleet.ServerSecrets, len(nodes))

	for idx, node := range nodes {
		if found[idx] != nil {
			out[node.name] = found[idx]
		}
	}

	return out
}

// secrets lists the app's secret names on the server (never values) and the
// checksum of each readiness key it has. nil when the names can't be read.
func (n *sshNode) secrets(ctx context.Context) *fleet.ServerSecrets {
	out, err := n.run(ctx, secretsDaemonCmd(secretsActionList, n.app))
	if err != nil {
		return nil
	}

	names := parseSecretNames(out)
	digests := map[string]string{}

	for _, key := range readinessKeys() {
		if !slices.Contains(names, key) {
			continue
		}

		sum, sumErr := n.run(ctx, secretsDaemonKeyCmd(secretsActionChecksum, n.app, key))
		if digest, ok := parseKeyChecksum(sum); sumErr == nil && ok {
			digests[key] = digest
		}
	}

	return &fleet.ServerSecrets{Names: names, Digests: digests}
}

// parseKeyChecksum reads the daemon's one-key checksum. ok is false for an
// older daemon's whole-file checksum (or anything else), which cannot be
// compared per key, and for an absent key.
func parseKeyChecksum(out string) (string, bool) {
	line := strings.TrimSpace(out)
	if line == keyChecksumAbsent {
		return "", false
	}

	digest, ok := strings.CutPrefix(line, keyChecksumPrefix)
	if !ok || digest == "" {
		return "", false
	}

	return digest, true
}

// parseSecretNames reads `nextdeployd secrets --action=list` output: one
// name per line. Anything that is not an environment variable name is
// ignored.
func parseSecretNames(out string) []string {
	var names []string

	for line := range strings.SplitSeq(out, "\n") {
		name := strings.TrimSpace(line)
		if isEnvName(name) {
			names = append(names, name)
		}
	}

	return names
}

// isEnvName reports whether s is a POSIX environment variable name.
func isEnvName(s string) bool {
	if s == "" {
		return false
	}

	for i, r := range s {
		switch {
		case r == '_', r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z':
		case r >= '0' && r <= '9' && i > 0:
		default:
			return false
		}
	}

	return true
}
