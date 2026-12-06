// Package core defines the shared serverless provider contract, types, and local secret loading.
package core

import (
	"context"
	"time"

	"github.com/aynaash/nextdeploy/v2/cli/internal/dns"
	"github.com/aynaash/nextdeploy/v2/internal/packaging"
	"github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

// RollbackOptions controls how a rollback selects its target deployment.
// Steps and ToCommit are mutually exclusive; ToCommit wins if both are set.
type RollbackOptions struct {
	// Steps is the number of deployments to walk back from the current
	// active one (1 = previous deployment). Defaults to 1 when zero.
	Steps int
	// ToCommit is a git commit hash (full or short prefix) to roll back to.
	// Resolved against the deployment history; errors if not found within
	// the retention window.
	ToCommit string
}

// SecretStore reads and writes an application's secrets on the provider.
type SecretStore interface {
	// GetSecrets retrieves all secrets for the application.
	GetSecrets(ctx context.Context, appName string) (map[string]string, error)

	// SetSecret sets a single secret for the application.
	SetSecret(ctx context.Context, appName, key, value string) error

	// UnsetSecret removes a single secret from the application.
	UnsetSecret(ctx context.Context, appName, key string) error

	// UpdateSecrets securely injects/syncs a batch of secrets.
	UpdateSecrets(ctx context.Context, appName string, secrets map[string]string) error
}

// Provider defines the interface for deploying to various serverless platforms
// (e.g., AWS, Cloudflare, GCP, Azure). Its method set is unchanged by grouping
// the secret methods into SecretStore.
type Provider interface {
	// Initialize validates credentials and prepares the environment.
	Initialize(ctx context.Context, cfg *config.NextDeployConfig) error

	// DeployStatic uploads static assets (public/, .next/static/) to a CDN/Storage bucket.
	DeployStatic(
		ctx context.Context, pkg *packaging.PackageResult, cfg *config.NextDeployConfig, meta *nextcore.NextCorePayload,
	) error

	// SecretStore manages the application's secrets.
	SecretStore

	// DeployCompute packages the standalone build and updates the compute layer
	// (e.g., AWS Lambda + Web Adapter, Cloudflare Workers).
	DeployCompute(
		ctx context.Context, pkg *packaging.PackageResult, cfg *config.NextDeployConfig, meta *nextcore.NextCorePayload,
	) error

	// InvalidateCache clears the CDN cache to ensure fresh assets are served.
	InvalidateCache(ctx context.Context, cfg *config.NextDeployConfig) error

	// Rollback reverts the compute layer to a previous version and
	// invalidates the CDN cache so the old version is served immediately.
	// Opts.Steps (default 1) walks N deployments back; Opts.ToCommit pins
	// rollback to a specific git commit (prefix match supported).
	Rollback(ctx context.Context, cfg *config.NextDeployConfig, opts RollbackOptions) error

	// Destroy removes all application resources from the cloud provider.
	Destroy(ctx context.Context, cfg *config.NextDeployConfig) error

	// GetResourceMap returns a summary of all provisioned cloud resources.
	GetResourceMap(ctx context.Context, cfg *config.NextDeployConfig) (ServerlessResourceMap, error)
}

// BindingSummary describes one declared Worker binding for reports and status.
type BindingSummary struct {
	Type   string
	Name   string
	Target string
}

// ResourceSummary describes one provisioned cloud resource for reports and status.
type ResourceSummary struct {
	Kind string
	Name string
	ID   string
}

// ServerlessResourceMap holds the metadata for the visual report.
type ServerlessResourceMap struct {
	Provider             string // "cloudflare" | "aws".
	AppName              string
	Environment          string
	Region               string
	WorkerName           string
	WorkerURL            string // e.g. https://<worker>.<subdomain>.workers.dev
	ActiveVersion        string
	Status               string // "Online", "Deploying", "Not Deployed", etc.
	BundleSizeKB         int64
	BundleGzipKB         int64
	PlacementMode        string
	Bindings             []BindingSummary
	ProvisionedResources []ResourceSummary
	LambdaARN            string
	FunctionURL          string
	S3BucketName         string
	CloudFrontID         string
	CloudFrontDomain     string
	CustomDomain         string
	CertificateARN       string
	CertificateStatus    string // "PENDING_VALIDATION", "ISSUED", "FAILED".
	ValidationRecords    []dns.ValidationRecord
	DeploymentTime       time.Time
	DNSProvider          string // "namecheap", "cloudflare", "godaddy", "route53", "other".
}
