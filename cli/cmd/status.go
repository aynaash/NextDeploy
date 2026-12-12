package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless"
	"github.com/aynaash/nextdeploy/v2/shared"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

const (
	// statusQueryTimeout bounds the daemon query or provider calls plus the live probe.
	statusQueryTimeout = 30 * time.Second
	// statusProbeTimeout bounds a single HTTP probe of the live URL.
	statusProbeTimeout = 10 * time.Second
	// statusMaxRedirects is how many redirects a probe follows before giving up.
	statusMaxRedirects = 10

	// statusOnline is the daemon's healthy service state, and the default
	// serverless state when the provider reports none.
	statusOnline = "Online"
	// statusNotDeployed is the serverless state for an app with no deployment.
	statusNotDeployed = "Not Deployed"

	// statusRule separates the status block from the rest of the output.
	statusRule = "──────────────────────────────────────────────────"
)

var errStatusTooManyRedirects = errors.New("stopped after 10 redirects")

// statusOptions holds the `status` flag values.
type statusOptions struct {
	jsonOutput  bool
	environment string
	server      string
	// all is --all: one row per server, plus whether they share a release.
	all bool
}

// statusVPSReport is the `status --json` shape for a VPS target. Fields are in
// alphabetical key order, matching the map it replaced byte for byte; the MCP
// server reads live_url and healthy, so keys must not change.
type statusVPSReport struct {
	App         string            `json:"app"`
	Environment string            `json:"environment"`
	Healthy     bool              `json:"healthy"`
	LiveURL     string            `json:"live_url"`
	ProbedAt    time.Time         `json:"probed_at"`
	RawStatus   string            `json:"raw_status"`
	Service     map[string]string `json:"service"`
	Status      string            `json:"status"`
	Target      string            `json:"target"`
}

// statusServerlessReport is the `status --json` shape for a serverless target.
// Same key-order and stability rules as statusVPSReport.
type statusServerlessReport struct {
	App         string                            `json:"app"`
	Environment string                            `json:"environment"`
	Healthy     bool                              `json:"healthy"`
	LiveURL     string                            `json:"live_url"`
	ProbedAt    time.Time                         `json:"probed_at"`
	Provider    string                            `json:"provider"`
	Resources   *serverless.ServerlessResourceMap `json:"resources"`
	Status      string                            `json:"status"`
	Target      string                            `json:"target"`
}

// newStatusCmd returns a fresh `status` command with its own flag values.
func newStatusCmd() *cobra.Command {
	var opts statusOptions

	cmd := &cobra.Command{
		Use:   cmdStatus,
		Short: "Show the current status of your deployed application",
		Long: "Queries the target provider (serverless or VPS daemon) for active PID, uptime, memory, " +
			"routes, and health status.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runStatus(cmd.Context(), opts, defaultRemoteCommandDeps().withServer(opts.server).withAllServers(opts.all))
		},
	}

	cmd.Flags().BoolVar(&opts.jsonOutput, "json", false,
		"Output machine-readable JSON status for AI agents and scripts")
	cmd.Flags().StringVarP(&opts.environment, "environment", "e", "",
		"Check status for a named environment (e.g. staging, pr-42)")
	addServerFlag(cmd, &opts.server)
	cmd.Flags().BoolVar(&opts.all, "all", false,
		"Query every server in nextdeploy.yml: live release and service per server, and whether "+
			"they are on the same release (exits 1 unless all are reachable, online and matching)")
	registerExplain(cmd, statusExplanation())

	return cmd
}

func runStatus(ctx context.Context, opts statusOptions, deps remoteCommandDeps) error {
	log := shared.PackageLogger(cmdStatus, "📊 STATUS")

	cfg, err := config.Load()
	if err != nil {
		log.Error("Failed to load config: %v", err)

		return exitWith(1)
	}

	err = applyEnvironmentOverride(cfg, opts.environment)
	if err != nil {
		log.Error("%v", err)

		return exitWith(1)
	}

	log.Info("Querying status for %s...", cfg.App.Name)

	// Cobra's Execute always sets the command context, so ctx is never nil here.
	target := strings.ToLower(cfg.ResolveTargetType(""))
	switch {
	case target == targetServerless && opts.all:
		log.Error("%v", errFleetNeedsVPS)

		return exitWith(1)
	case target == targetServerless:
		return statusServerless(ctx, log, cfg, opts, deps)
	case opts.all:
		return statusFleet(ctx, log, cfg, opts, deps)
	default:
		return statusVPS(ctx, log, cfg, opts, deps)
	}
}

func statusVPS(
	ctx context.Context,
	log *shared.Logger,
	cfg *config.NextDeployConfig,
	opts statusOptions,
	deps remoteCommandDeps,
) error {
	appName := cfg.App.Name

	srv, err := deps.openSSH(deps.server)
	if err != nil {
		log.Error("Failed to initialize server connection: %v", err)

		return exitWith(1)
	}
	defer statusCloseSSH(log, srv)

	deploymentServer, err := srv.Target()
	if err != nil {
		log.Error("Failed to get deployment server: %v", err)

		return exitWith(1)
	}

	timeoutCtx, cancel := context.WithTimeout(ctx, statusQueryTimeout)
	defer cancel()

	daemonCmd := "sudo /usr/local/bin/nextdeployd status --appName=" + shellQuote(appName)

	output, err := srv.ExecuteCommand(timeoutCtx, deploymentServer, daemonCmd, nil)
	if err != nil {
		log.Error("Failed to query daemon: %v\nOutput: %s", err, output)

		return exitWith(1)
	}

	// Strip shell noise — only keep lines starting from "Status:" header.
	output = strings.TrimSpace(output)
	if idx := strings.Index(output, "Status:"); idx >= 0 {
		output = output[idx:]
	}

	if opts.jsonOutput {
		return statusPrintVPSJSON(timeoutCtx, cfg, output)
	}

	fmt.Printf("\n🚀 NextDeploy Status: %s\n", appName)
	fmt.Println(statusRule)
	fmt.Println(output)
	fmt.Println(statusRule)

	// Exit like --json does: anything but Online is a failure, so a CI step
	// running `nextdeploy status` fails on a stopped app.
	if parseDaemonStatus(output)["status"] != statusOnline {
		return exitWith(1)
	}

	return nil
}

// statusCloseSSH closes the SSH session at the end of a VPS status query. A
// close failure doesn't change the result, so it is only logged at debug level.
func statusCloseSSH(log *shared.Logger, srv sshDeploySession) {
	err := srv.CloseSSHConnection()
	if err != nil {
		log.Debug("Failed to close SSH connection: %v", err)
	}
}

// statusPrintVPSJSON prints the VPS `status --json` report. It probes the live
// URL when the daemon says the service is online, and exits 1 when unhealthy.
func statusPrintVPSJSON(ctx context.Context, cfg *config.NextDeployConfig, output string) error {
	daemon := parseDaemonStatus(output)
	service := daemon["status"]
	healthy := service == statusOnline

	statusDesc := service
	if statusDesc == "" {
		statusDesc = "Unknown"
	}

	liveURL := ""
	if cfg.App.Domain.Name != "" {
		liveURL = "https://" + cfg.App.Domain.Name
	}

	if healthy && liveURL != "" {
		statusDesc, healthy = statusDescribeProbe(probeEndpoint(ctx, liveURL))
	}

	err := statusPrintJSON(statusVPSReport{
		App:         cfg.App.Name,
		Environment: cfg.App.Environment,
		Healthy:     healthy,
		LiveURL:     liveURL,
		ProbedAt:    time.Now().UTC(),
		RawStatus:   output,
		Service:     daemon,
		Status:      statusDesc,
		Target:      targetVPS,
	})
	if err != nil {
		return err
	}

	if !healthy {
		return exitWith(1)
	}

	return nil
}

// statusDescribeProbe turns a probe result into the status text and whether
// the endpoint counts as healthy (any 2xx or 3xx answer).
func statusDescribeProbe(probe probeResult) (desc string, healthy bool) {
	switch {
	case probe.err != nil:
		return fmt.Sprintf("Unreachable (%v)", probe.err), false
	case probe.statusCode >= 200 && probe.statusCode < 400:
		return fmt.Sprintf("Online (HTTP %d - %v)", probe.statusCode, probe.duration.Round(time.Millisecond)), true
	default:
		return fmt.Sprintf("Degraded (HTTP %d - %v)", probe.statusCode, probe.duration.Round(time.Millisecond)), false
	}
}

// statusPrintJSON prints report as indented JSON on stdout.
func statusPrintJSON(report any) error {
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return fmt.Errorf("encode status JSON: %w", err)
	}

	fmt.Println(string(data))

	return nil
}

func statusServerless(
	ctx context.Context,
	log *shared.Logger,
	cfg *config.NextDeployConfig,
	opts statusOptions,
	deps remoteCommandDeps,
) error {
	if cfg.Serverless == nil {
		log.Error("Target is 'serverless' but 'serverless' config block is missing.")

		return exitWith(1)
	}

	providerName := providerAWS
	if cfg.Serverless.Provider != "" {
		providerName = strings.ToLower(cfg.Serverless.Provider)
	}

	timeoutCtx, cancel := context.WithTimeout(ctx, statusQueryTimeout)
	defer cancel()

	resMap, err := statusFetchResources(timeoutCtx, log, cfg, providerName, deps)
	if err != nil {
		return err
	}

	probeURL := statusServerlessProbeURL(resMap)
	statusDesc, healthy := statusServerlessHealth(timeoutCtx, probeURL, resMap)

	if opts.jsonOutput {
		err = statusPrintJSON(statusServerlessReport{
			App:         cfg.App.Name,
			Environment: cfg.App.Environment,
			Healthy:     healthy,
			LiveURL:     probeURL,
			ProbedAt:    time.Now().UTC(),
			Provider:    providerName,
			Resources:   resMap,
			Status:      statusDesc,
			Target:      targetServerless,
		})
		if err != nil {
			return err
		}
	} else {
		statusPrintServerlessTable(cfg, providerName, statusDesc, resMap)
	}

	if !healthy {
		return exitWith(1)
	}

	return nil
}

// statusFetchResources asks the serverless provider for the app's resource
// map. Failures are printed here and returned as exit code 1.
func statusFetchResources(
	ctx context.Context,
	log *shared.Logger,
	cfg *config.NextDeployConfig,
	providerName string,
	deps remoteCommandDeps,
) (*serverless.ServerlessResourceMap, error) {
	provider, err := deps.newProvider(providerName, false)
	if err != nil {
		log.Error("Failed to initialize serverless provider: %v", err)

		return nil, exitWith(1)
	}

	err = provider.Initialize(ctx, cfg)
	if err != nil {
		log.Error("Failed to initialize provider: %v", err)

		return nil, exitWith(1)
	}

	resMap, err := provider.GetResourceMap(ctx, cfg)
	if err != nil {
		log.Error("Failed to query serverless resources: %v", err)

		return nil, exitWith(1)
	}

	return &resMap, nil
}

// statusServerlessHealth returns the status text and health of a serverless
// app. A deployed app with a URL is probed; "Not Deployed" is never healthy.
func statusServerlessHealth(
	ctx context.Context,
	probeURL string,
	resMap *serverless.ServerlessResourceMap,
) (statusDesc string, healthy bool) {
	statusDesc = resMap.Status
	if statusDesc == "" {
		statusDesc = statusOnline
	}

	if resMap.Status == statusNotDeployed {
		return statusDesc, false
	}

	if probeURL == "" {
		return statusDesc, true
	}

	return statusDescribeProbe(probeEndpoint(ctx, probeURL))
}

// statusServerlessProbeURL picks the URL to probe: the custom domain first,
// then the worker URL, CloudFront domain, and function URL.
func statusServerlessProbeURL(resMap *serverless.ServerlessResourceMap) string {
	switch {
	case resMap.CustomDomain != "":
		return resMap.CustomDomain
	case resMap.WorkerURL != "":
		return resMap.WorkerURL
	case resMap.CloudFrontDomain != "":
		return resMap.CloudFrontDomain
	case resMap.FunctionURL != "":
		return resMap.FunctionURL
	default:
		return ""
	}
}

// statusPrintServerlessTable prints the human-readable serverless status block.
func statusPrintServerlessTable(
	cfg *config.NextDeployConfig,
	providerName, statusDesc string,
	resMap *serverless.ServerlessResourceMap,
) {
	fmt.Printf("\n🚀 NextDeploy Status: %s\n", cfg.App.Name)
	fmt.Println(statusRule)
	fmt.Printf("Target:        Serverless (%s)\n", providerName)

	if cfg.App.Environment != "" {
		fmt.Printf("Environment:   %s\n", cfg.App.Environment)
	}

	fmt.Printf("Status:        %s\n", statusDesc)

	statusPrintComputeLines(providerName, resMap)
	statusPrintEndpointLines(resMap)
	statusPrintStorageLines(providerName, resMap)

	if providerName == providerCloudflare {
		statusPrintCloudflareLines(resMap)
	}

	if !resMap.DeploymentTime.IsZero() {
		fmt.Printf("Deployed At:   %s\n", resMap.DeploymentTime.Format(time.RFC1123))
	}

	fmt.Println(statusRule)
}

// statusPrintComputeLines prints the function/worker identity and active version.
func statusPrintComputeLines(providerName string, resMap *serverless.ServerlessResourceMap) {
	if resMap.WorkerName != "" {
		if providerName == providerAWS {
			fmt.Printf("Function:      %s\n", resMap.WorkerName)
		} else {
			fmt.Printf("Worker:        %s\n", resMap.WorkerName)
		}
	} else if resMap.LambdaARN != "" {
		fmt.Printf("Function ARN:  %s\n", resMap.LambdaARN)
	}

	if resMap.ActiveVersion != "" {
		fmt.Printf("Active Ver:    %s\n", resMap.ActiveVersion)
	}
}

// statusPrintEndpointLines prints the domain, URLs, placement, and bundle size.
func statusPrintEndpointLines(resMap *serverless.ServerlessResourceMap) {
	if resMap.CustomDomain != "" {
		fmt.Printf("Domain:        https://%s\n",
			strings.TrimPrefix(strings.TrimPrefix(resMap.CustomDomain, "https://"), "http://"))
	}

	if resMap.WorkerURL != "" {
		fmt.Printf("Worker URL:    %s\n", resMap.WorkerURL)
	}

	if resMap.PlacementMode != "" {
		fmt.Printf("Placement:     %s\n", resMap.PlacementMode)
	}

	if resMap.BundleSizeKB > 0 {
		fmt.Printf("Bundle Size:   %d KB raw (%d KB gzip)\n", resMap.BundleSizeKB, resMap.BundleGzipKB)
	}

	if resMap.CloudFrontDomain != "" {
		fmt.Printf("CloudFront:    %s\n", resMap.CloudFrontDomain)
	}

	if resMap.FunctionURL != "" {
		fmt.Printf("Function URL:  %s\n", resMap.FunctionURL)
	}
}

// statusPrintStorageLines prints the asset bucket and certificate status.
func statusPrintStorageLines(providerName string, resMap *serverless.ServerlessResourceMap) {
	if resMap.S3BucketName != "" {
		if providerName == providerCloudflare {
			fmt.Printf("Storage (R2):  %s\n", resMap.S3BucketName)
		} else {
			fmt.Printf("Storage (S3):  %s\n", resMap.S3BucketName)
		}
	}

	if resMap.CertificateStatus != "" {
		fmt.Printf("SSL Status:    %s\n", resMap.CertificateStatus)
	}
}

// statusPrintCloudflareLines prints the Worker bindings and provisioned resources.
func statusPrintCloudflareLines(resMap *serverless.ServerlessResourceMap) {
	if len(resMap.Bindings) > 0 {
		parts := make([]string, 0, len(resMap.Bindings))
		for _, binding := range resMap.Bindings {
			parts = append(parts, fmt.Sprintf("%s (%s)", binding.Name, binding.Type))
		}

		fmt.Printf("Bindings:      %s\n", strings.Join(parts, ", "))
	}

	if len(resMap.ProvisionedResources) > 0 {
		parts := make([]string, 0, len(resMap.ProvisionedResources))
		for _, resource := range resMap.ProvisionedResources {
			parts = append(parts, fmt.Sprintf("%s:%s", resource.Kind, resource.Name))
		}

		fmt.Printf("Resources:     %s\n", strings.Join(parts, ", "))
	}
}

type probeResult struct {
	statusCode int
	duration   time.Duration
	err        error
}

func probeEndpoint(ctx context.Context, rawURL string) probeResult {
	if !strings.HasPrefix(rawURL, "http://") && !strings.HasPrefix(rawURL, "https://") {
		rawURL = "https://" + rawURL
	}

	client := &http.Client{
		Timeout: statusProbeTimeout,
		CheckRedirect: func(_ *http.Request, via []*http.Request) error {
			if len(via) >= statusMaxRedirects {
				return errStatusTooManyRedirects
			}

			return nil
		},
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, http.NoBody)
	if err != nil {
		return probeResult{statusCode: 0, duration: 0, err: err}
	}

	req.Header.Set("User-Agent", "NextDeploy-Status-Probe/"+shared.Version)

	start := time.Now()

	resp, err := client.Do(req)

	duration := time.Since(start)
	if err != nil {
		return probeResult{statusCode: 0, duration: duration, err: err}
	}

	// The status code has already arrived, so a failure to close the unread
	// body can't change the probe result; it is only logged at debug level.
	closeErr := resp.Body.Close()
	if closeErr != nil {
		shared.PackageLogger(cmdStatus, "📊 STATUS").Debug("close probe response body: %v", closeErr)
	}

	return probeResult{statusCode: resp.StatusCode, duration: duration, err: nil}
}

// parseDaemonStatus turns the daemon's "Key: Value" status lines
// ("Status: Online", "PID: 1234", "Memory: 52.10MB") into a map with
// lowercase keys. Unknown lines are ignored, so older daemons still parse.
func parseDaemonStatus(output string) map[string]string {
	out := map[string]string{}

	for line := range strings.SplitSeq(output, "\n") {
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}

		key = strings.ToLower(strings.TrimSpace(key))

		value = strings.TrimSpace(value)
		if key == "" || value == "" || strings.Contains(key, " ") {
			continue
		}

		out[key] = value
	}

	return out
}
