package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/aynaash/nextdeploy/cli/internal/server"
	"github.com/aynaash/nextdeploy/cli/internal/serverless"
	"github.com/aynaash/nextdeploy/shared"
	"github.com/aynaash/nextdeploy/shared/config"
	"github.com/spf13/cobra"
)

var (
	statusJSONFlag    bool
	statusEnvironment string
)

var statusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show the current status of your deployed application",
	Long:  "Queries the target provider (serverless or VPS daemon) for active PID, uptime, memory, routes, and health status.",
	Run: func(cmd *cobra.Command, args []string) {
		log := shared.PackageLogger("status", "📊 STATUS")
		cfg, err := config.Load()
		if err != nil {
			log.Error("Failed to load config: %v", err)
			os.Exit(1)
		}
		if err := applyEnvironmentOverride(cfg, statusEnvironment); err != nil {
			log.Error("%v", err)
			os.Exit(1)
		}

		appName := cfg.App.Name
		log.Info("Querying status for %s...", appName)

		ctx := cmd.Context()
		if ctx == nil {
			ctx = context.Background()
		}

		target := strings.ToLower(cfg.ResolveTargetType(""))
		if target == "serverless" {
			statusServerless(ctx, log, cfg)
			return
		}

		statusVPS(ctx, log, cfg)
	},
}

func statusVPS(ctx context.Context, log *shared.Logger, cfg *config.NextDeployConfig) {
	appName := cfg.App.Name

	srv, err := server.New(server.WithConfig(), server.WithSSH())
	if err != nil {
		log.Error("Failed to initialize server connection: %v", err)
		os.Exit(1)
	}
	defer srv.CloseSSHConnection()

	deploymentServer, err := srv.GetDeploymentServer()
	if err != nil {
		log.Error("Failed to get deployment server: %v", err)
		os.Exit(1)
	}

	timeoutCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	daemonCmd := fmt.Sprintf("sudo /usr/local/bin/nextdeployd status --appName=%s", shellQuote(appName))
	output, err := srv.ExecuteCommand(timeoutCtx, deploymentServer, daemonCmd, nil)
	if err != nil {
		log.Error("Failed to query daemon: %v\nOutput: %s", err, output)
		os.Exit(1)
	}

	// Strip shell noise — only keep lines starting from "Status:" header
	output = strings.TrimSpace(output)
	if idx := strings.Index(output, "Status:"); idx >= 0 {
		output = output[idx:]
	}

	if statusJSONFlag {
		daemon := parseDaemonStatus(output)
		service := daemon["status"]
		healthy := service == "Online"
		statusDesc := service
		if statusDesc == "" {
			statusDesc = "Unknown"
		}

		liveURL := ""
		if cfg.App.Domain.Name != "" {
			liveURL = "https://" + cfg.App.Domain.Name
		}
		if healthy && liveURL != "" {
			probe := probeEndpoint(timeoutCtx, liveURL)
			switch {
			case probe.err != nil:
				statusDesc = fmt.Sprintf("Unreachable (%v)", probe.err)
				healthy = false
			case probe.statusCode >= 200 && probe.statusCode < 400:
				statusDesc = fmt.Sprintf("Online (HTTP %d - %v)", probe.statusCode, probe.duration.Round(time.Millisecond))
			default:
				statusDesc = fmt.Sprintf("Degraded (HTTP %d - %v)", probe.statusCode, probe.duration.Round(time.Millisecond))
				healthy = false
			}
		}

		out := map[string]interface{}{
			"app":         appName,
			"target":      "vps",
			"environment": cfg.App.Environment,
			"healthy":     healthy,
			"status":      statusDesc,
			"live_url":    liveURL,
			"service":     daemon,
			"raw_status":  output,
			"probed_at":   time.Now().UTC(),
		}
		data, _ := json.MarshalIndent(out, "", "  ")
		fmt.Println(string(data))
		if !healthy {
			os.Exit(1)
		}
		return
	}

	fmt.Printf("\n🚀 NextDeploy Status: %s\n", appName)
	fmt.Println("──────────────────────────────────────────────────")
	fmt.Println(output)
	fmt.Println("──────────────────────────────────────────────────")
}

func statusServerless(ctx context.Context, log *shared.Logger, cfg *config.NextDeployConfig) {
	if cfg.Serverless == nil {
		log.Error("Target is 'serverless' but 'serverless' config block is missing.")
		os.Exit(1)
	}

	appName := cfg.App.Name
	providerName := "aws"
	if cfg.Serverless.Provider != "" {
		providerName = strings.ToLower(cfg.Serverless.Provider)
	}

	p, err := serverless.New(providerName, false)
	if err != nil {
		log.Error("Failed to initialize serverless provider: %v", err)
		os.Exit(1)
	}

	timeoutCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	if err := p.Initialize(timeoutCtx, cfg); err != nil {
		log.Error("Failed to initialize provider: %v", err)
		os.Exit(1)
	}

	resMap, err := p.GetResourceMap(timeoutCtx, cfg)
	if err != nil {
		log.Error("Failed to query serverless resources: %v", err)
		os.Exit(1)
	}

	probeURL := ""
	if resMap.CustomDomain != "" {
		probeURL = resMap.CustomDomain
	} else if resMap.WorkerURL != "" {
		probeURL = resMap.WorkerURL
	} else if resMap.CloudFrontDomain != "" {
		probeURL = resMap.CloudFrontDomain
	} else if resMap.FunctionURL != "" {
		probeURL = resMap.FunctionURL
	}

	statusDesc := resMap.Status
	if statusDesc == "" {
		statusDesc = "Online"
	}

	probeFailed := false
	if probeURL != "" && resMap.Status != "Not Deployed" {
		probe := probeEndpoint(timeoutCtx, probeURL)
		if probe.err != nil {
			statusDesc = fmt.Sprintf("Unreachable (%v)", probe.err)
			probeFailed = true
		} else if probe.statusCode >= 200 && probe.statusCode < 400 {
			statusDesc = fmt.Sprintf("Online (HTTP %d - %v)", probe.statusCode, probe.duration.Round(time.Millisecond))
		} else {
			statusDesc = fmt.Sprintf("Degraded (HTTP %d - %v)", probe.statusCode, probe.duration.Round(time.Millisecond))
			probeFailed = true
		}
	}

	if statusJSONFlag {
		out := map[string]interface{}{
			"app":         appName,
			"target":      "serverless",
			"provider":    providerName,
			"environment": cfg.App.Environment,
			"healthy":     !probeFailed && resMap.Status != "Not Deployed",
			"status":      statusDesc,
			"live_url":    probeURL,
			"resources":   resMap,
			"probed_at":   time.Now().UTC(),
		}
		data, _ := json.MarshalIndent(out, "", "  ")
		fmt.Println(string(data))
		if probeFailed || resMap.Status == "Not Deployed" {
			os.Exit(1)
		}
		return
	}

	fmt.Printf("\n🚀 NextDeploy Status: %s\n", appName)
	fmt.Println("──────────────────────────────────────────────────")
	fmt.Printf("Target:        Serverless (%s)\n", providerName)
	if cfg.App.Environment != "" {
		fmt.Printf("Environment:   %s\n", cfg.App.Environment)
	}
	fmt.Printf("Status:        %s\n", statusDesc)

	if resMap.WorkerName != "" {
		if providerName == "aws" {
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

	if resMap.CustomDomain != "" {
		fmt.Printf("Domain:        https://%s\n", strings.TrimPrefix(strings.TrimPrefix(resMap.CustomDomain, "https://"), "http://"))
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
	if resMap.S3BucketName != "" {
		if providerName == "cloudflare" {
			fmt.Printf("Storage (R2):  %s\n", resMap.S3BucketName)
		} else {
			fmt.Printf("Storage (S3):  %s\n", resMap.S3BucketName)
		}
	}
	if resMap.CertificateStatus != "" {
		fmt.Printf("SSL Status:    %s\n", resMap.CertificateStatus)
	}

	if providerName == "cloudflare" {
		if len(resMap.Bindings) > 0 {
			parts := make([]string, 0, len(resMap.Bindings))
			for _, b := range resMap.Bindings {
				parts = append(parts, fmt.Sprintf("%s (%s)", b.Name, b.Type))
			}
			fmt.Printf("Bindings:      %s\n", strings.Join(parts, ", "))
		}
		if len(resMap.ProvisionedResources) > 0 {
			parts := make([]string, 0, len(resMap.ProvisionedResources))
			for _, r := range resMap.ProvisionedResources {
				parts = append(parts, fmt.Sprintf("%s:%s", r.Kind, r.Name))
			}
			fmt.Printf("Resources:     %s\n", strings.Join(parts, ", "))
		}
	}

	if !resMap.DeploymentTime.IsZero() {
		fmt.Printf("Deployed At:   %s\n", resMap.DeploymentTime.Format(time.RFC1123))
	}
	fmt.Println("──────────────────────────────────────────────────")

	if probeFailed || resMap.Status == "Not Deployed" {
		os.Exit(1)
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
		Timeout: 10 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("stopped after 10 redirects")
			}
			return nil
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return probeResult{err: err}
	}
	req.Header.Set("User-Agent", "NextDeploy-Status-Probe/"+shared.Version)

	start := time.Now()
	resp, err := client.Do(req)
	duration := time.Since(start)
	if err != nil {
		return probeResult{duration: duration, err: err}
	}
	defer resp.Body.Close()
	return probeResult{statusCode: resp.StatusCode, duration: duration}
}

func init() {
	statusCmd.Flags().BoolVar(&statusJSONFlag, "json", false, "Output machine-readable JSON status for AI agents and scripts")
	statusCmd.Flags().StringVarP(&statusEnvironment, "environment", "e", "", "Check status for a named environment (e.g. staging, pr-42)")
	rootCmd.AddCommand(statusCmd)
}

// parseDaemonStatus turns the daemon's "Key: Value" status lines
// ("Status: Online", "PID: 1234", "Memory: 52.10MB") into a map with
// lowercase keys. Unknown lines are ignored, so older daemons still parse.
func parseDaemonStatus(output string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(output, "\n") {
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
