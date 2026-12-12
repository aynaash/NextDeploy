package config

import (
	"fmt"
	"os"
	"path/filepath"
)

//nolint:lll // embedded YAML template is data; its comment lines are user-facing text.
const commonHeader = `
# ==============================
# NEXTDEPLOY CONFIGURATION FILE
# ==============================
# This YAML defines everything needed to build, deploy, monitor, and scale your app on a VPS/SERVERLESS using NextDeploy.
# Think of it as your infrastructure-as-code for end-to-end delivery.

# NOTE: DO NOT ADD YOUR SECRETS AS OF NOW WE WORKING ON SECRET MANAGEMENT THIS IS HOW WE INTENT TO USE
version: "1.0" # Config file versioning for forward compatibility with future NextDeploy updates
`

const commonFooter = `
# -----
# LOGGING CONFIGURATION
# -----
logging:
  enabled: true # Enable logging system
  provider: nextdeploy # Use NextDeploy's internal logging daemon (alternatively: syslog, logtail, etc.)
  stream_logs: true # Send live container logs to dashboard (tail -f equivalent)
  log_path: /var/log/containers/example-app.log # Path on server where logs are persisted

# -----
# MONITORING & ALERTING
# -----
monitoring:
  enabled: true # Enables resource monitoring for CPU, memory, disk
  cpu_threshold: 80 # Alert if CPU usage goes over 80%
  memory_threshold: 75 # Alert if memory usage exceeds 75%
  disk_threshold: 90 # Alert if disk usage crosses 90%
  alert:
    email: ops@example.com # Email to send alerts to
    slack_webhook: https://hooks.slack.com/services/... # Slack channel webhook for real-time alerting
    notify_on:
      - crash # App/container crash
      - healthcheck_failed # Failed /api/health checks
      - high_cpu
      - high_memory

# -----
# BACKUP STRATEGY
# -----
backup:
  enabled: true # Enable automatic backups
  frequency: daily # Options: hourly | daily | weekly
  retention_days: 7 # Keep backups for 7 days
  storage:
    type: s3 # Use S3-compatible storage (AWS S3, MinIO, Wasabi, etc.)
    bucket: nextdeploy-backups # S3 bucket name
    # endpoint: https://s3.us-east-1.amazonaws.com # Optional: for MinIO, Wasabi, etc.

# -----
# WEBHOOKS AFTER DEPLOYMENT
# -----
webhook:
  on_success:
    - curl -X POST https://your-api.com/deploy/success # Notify external system (e.g., Slack, Discord, CI dashboard)
  on_failure:
    - curl -X POST https://your-api.com/deploy/failure # Used for alerting, logging, or rollback triggers
`

const vpsTemplate = `
# -----
# TARGET TYPE — choose between "vps" (traditional server) or "serverless" (AWS Lambda + S3 + CloudFront)
# -----
target_type: vps

# -----
# APP METADATA
# -----
app:
  # name: the app IDENTIFIER — a slug, NOT a domain.
  #   allowed  : lowercase letters, digits, hyphens  (^[a-z0-9]([a-z0-9-]*[a-z0-9])?$), 3-63 chars
  #   forbidden: dots, uppercase, spaces, underscores, leading or trailing hyphens
  #   Your DOMAIN goes in app.domain below — do not put it here.
  #   e.g. name: example-app  (domain: example.com)
  name: example-app # [REQUIRED] Unique app name used for identification
  environment: production # [REQUIRED] production | staging | development
  # domain can be a bare hostname, or a block recording the registrar and how
  # DNS is managed (drives 'nextdeploy ship' DNS guidance):
  #   domain:
  #     name: app.example.com
  #     provider: namecheap   # namecheap | cloudflare | other
  #     dns: manual           # auto (provider API) | manual (print records)
  #     zone: example.com
  domain: app.example.com # Public domain for your app
  port: 3000 # [REQUIRED] Internal port your app listens on

  # Optional Go sidecar for VPS deployments. Enable to serve eligible
  # prerendered pages and supported image requests without Node.js.
  # Requests requiring middleware or SSR continue to use Node.js.
  gosidecar:
    enabled: false # Opt in after reviewing the sidecar's supported request paths
    image_optimization: true
    isr_cache: true
    max_image_workers: 4

# -----
# DEPLOYMENT SERVERS
# -----
servers:
  - name: "production-01" # [REQUIRED] Friendly name for the server
    host: 203.0.113.10 # [REQUIRED] IP/hostname, or ${VPS_HOST} (or omit & run 'nextdeploy creds set vps')
    username: ubuntu # [REQUIRED] SSH user (e.g., ubuntu, debian, root)
    key_path: ~/.ssh/id_rsa  # [REQUIRED] Path to your private SSH key
    # password: "" # Optional: SSH password (key_path takes precedence)
`

//nolint:lll // embedded YAML template is data; its comment lines are user-facing text.
const serverlessTemplate = `
# -----
# TARGET TYPE — choose between "vps" (traditional server) or "serverless" (AWS Lambda + S3 + CloudFront)
# -----
target_type: serverless

# -----
# APP METADATA
# -----
app:
  # name: the app IDENTIFIER — a slug, NOT a domain.
  #   allowed  : lowercase letters, digits, hyphens  (^[a-z0-9]([a-z0-9-]*[a-z0-9])?$), 3-63 chars
  #   forbidden: dots, uppercase, spaces, underscores, leading or trailing hyphens
  #   Your DOMAIN goes in app.domain below — do not put it here.
  #   e.g. name: example-app  (domain: example.com)
  name: example-app # [REQUIRED] Unique app name used for identification
  environment: production # [REQUIRED] production | staging | development
  # domain can be a bare hostname, or a block recording the registrar and how
  # DNS is managed (drives 'nextdeploy ship' DNS guidance):
  #   domain:
  #     name: app.example.com
  #     provider: namecheap   # namecheap | cloudflare | other
  #     dns: manual           # auto (provider API) | manual (print records)
  #     zone: example.com
  domain: app.example.com # Public domain for your app
  port: 3000 # [REQUIRED] Internal port your app listens on

# -----
# CLOUD PROVIDER — RECOMMENDED: USE LOCAL AWS PROFILE
# -----
CloudProvider:
  name: aws
  region: us-east-1
  # access_key: "YOUR_ACCESS_KEY" # Optional: overridden by profile if set
  # secret_key: "YOUR_SECRET_KEY" # Optional: overridden by profile if set
  profile: "default"            # Recommended: uses credentials from aws configure

# -----
# SERVERLESS CONFIGURATION
# -----
serverless:
  provider: aws
  region: us-east-1
  profile: "default"           # AWS CLI profile name
  isr_revalidation: true       # Enable ISR cache listener Lambda via SQS
  image_optimization: true     # next/image: a Go Lambda that resizes like Next's optimizer (off: Next's own, in the app Lambda)
  warmer: true                 # Keep the Lambda warm
  cloudfront_id: "" # [OPTIONAL] If provided, NextDeploy will trigger an invalidation after deploy
  # iam_role: "arn:aws:iam::ACCOUNT_ID:role/nextdeploy-serverless-role" # [OPTIONAL] Created automatically if not provided
  # handler: "server.handler" # [OPTIONAL] Lambda handler (defaults to server.handler)
  # runtime: "` + LatestLambdaNodeRuntime + `"    # [OPTIONAL] Lambda runtime (defaults to ` + LatestLambdaNodeRuntime + `; older values warn on deploy)
  # memory_size: 1024        # [OPTIONAL] Memory in MB (defaults to 1024)
  # timeout: 30              # [OPTIONAL] Timeout in seconds (defaults to 30)
  # alarm_sns_topic_arn: "arn:aws:sns:us-east-1:ACCOUNT_ID:alerts" # [OPTIONAL] SNS topic the error-rate alarm notifies (unset: it notifies no one)
`

const cloudflareTemplate = `
# -----
# TARGET TYPE — "serverless" covers both AWS (Lambda + CloudFront) and Cloudflare (Workers + R2)
# -----
target_type: serverless

# -----
# APP METADATA
# -----
app:
  # name: the app IDENTIFIER — a slug, NOT a domain.
  #   allowed  : lowercase letters, digits, hyphens  (^[a-z0-9]([a-z0-9-]*[a-z0-9])?$), 3-63 chars
  #   forbidden: dots, uppercase, spaces, underscores, leading or trailing hyphens
  #   Your DOMAIN goes in app.domain below — do not put it here.
  #   e.g. name: example-app  (domain: example.com)
  name: example-app # [REQUIRED] Unique app name used for identification
  environment: production # [REQUIRED] production | staging | development
  # domain can be a bare hostname, or a block recording the registrar and how
  # DNS is managed (drives 'nextdeploy ship' DNS guidance):
  #   domain:
  #     name: app.example.com
  #     provider: namecheap   # namecheap | cloudflare | other
  #     dns: manual           # auto (provider API) | manual (print records)
  #     zone: example.com
  domain: "" # optional custom domain, e.g. example.com — attached automatically on ship
  port: 3000 # [REQUIRED] Internal port your app listens on (used locally; Workers ignore this)

# -----
# SERVERLESS CONFIGURATION (Cloudflare Workers)
# Credentials are read from env vars (recommended) or ~/.nextdeploy/credstore
# (` + "`nextdeploy creds set --provider cloudflare`" + `):
#   CLOUDFLARE_API_TOKEN  — required (account ID auto-discovers when unset)
#   CLOUDFLARE_ACCOUNT_ID — optional
# -----
serverless:
  provider: cloudflare
  cloudflare:
    compatibility_date: "` + LatestCFCompatDate + `"  # older dates warn on deploy
    # Node.js compatibility is on by default from ` + CFNodeCompatDefaultDate + `; no flag needed.
    # custom_domains:
    #   - hostname: app.example.com
    # triggers:
    #   crons:
    #     - "0 * * * *"
    # bindings:
    #   r2:
    #     - name: ASSETS
    # Full schema: bindings (r2, d1, kv, hyperdrive, queues, vectorize, ai, durable_objects, secrets_store),
    # migrations, protection, and resources (d1, kv, hyperdrive, queues, vectorize, ai_gateway, dns, zone_settings).
`

// GetSampleConfigTemplate returns the commented sample nextdeploy.yml for
// targetType: "serverless" (AWS), "cloudflare", or anything else for VPS.
func GetSampleConfigTemplate(targetType string) string {
	switch targetType {
	case TargetServerless:
		return commonHeader + serverlessTemplate + commonFooter
	case ProviderCloudflare:
		return commonHeader + cloudflareTemplate + commonFooter
	default:
		return commonHeader + vpsTemplate + commonFooter
	}
}

// GenerateSampleConfig writes the VPS sample config to nextdeploy.yml in the
// current directory.
func GenerateSampleConfig() error {
	path := filepath.Join(".", "nextdeploy.yml")

	err := os.WriteFile(path, []byte(GetSampleConfigTemplate("vps")), configFileMode)
	if err != nil {
		return fmt.Errorf("write sample config %s: %w", path, err)
	}

	return nil
}
