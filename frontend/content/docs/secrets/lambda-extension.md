---
title: AWS Secrets Manager Lambda extension
lede: Load secrets into memory at Lambda cold start instead of putting them in plaintext environment variables.
status: ready
sourceRef: cli/internal/serverless/aws/secrets.go, shared/config/types.go
related:
  - title: Secrets Overview
    href: /docs/secrets/overview
  - title: AWS Lambda Compute
    href: /docs/aws/lambda
---

## The problem with environment variables

A lot of serverless setups put secrets straight into Lambda environment variables (`process.env.DATABASE_URL`). That leaks them in a few places:
- Anyone with read-only IAM access can see them in plaintext in the AWS Management Console.
- They can end up logged in AWS CloudTrail API event history (`GetFunction`, `UpdateFunctionConfiguration`).
- They stay in every published Lambda version, which can't be changed afterwards.

NextDeploy avoids this by using the AWS Parameters and Secrets Lambda Extension.

---

## How the pieces connect

```mermaid
flowchart LR
    SM["AWS Secrets Manager"] -->|"SigV4 Fetch at Cold Start"| Ext["AWS Secrets Lambda Extension Layer"]
    Ext -->|"Local In-Memory Cache"| Daemon["Local HTTP Daemon (http://localhost:2773)"]
    Daemon -->|"Local Fast Path 1ms"| NextApp["Next.js Server / Bridge"]
```

---

## How it works

1. Layer: when you deploy with `serverless.provider: aws`, NextDeploy attaches the AWS-managed Secrets Manager Extension ARN for your architecture (`arm64` or `x86_64`) and region.
2. Local HTTP daemon: the extension runs as a separate process inside the Lambda execution environment, listening on `http://localhost:2773`.
3. In-memory cache: at cold start, the NextDeploy bridge fetches the app's secrets with a loopback HTTP call (`GET http://localhost:2773/systemsmanager/parameters/get/?name=...`). The extension keeps them in memory for the life of the Lambda instance.
4. Warm invocations: after the cold start, requests read secrets from memory, with 0ms of outbound network latency.

---

## Configuration

In `nextdeploy.yml`:

```yaml

serverless:
  provider: aws
  region: us-east-1
  kms_key_id: "alias/production-secrets-key" # Optional custom customer KMS key
  allow_secrets_in_env: false # Defaults to false for strict security
```

> [!WARNING]
> Only set `allow_secrets_in_env: true` if your deployment IAM role lacks `lambda:GetLayerVersion` permissions and you explicitly accept that secrets will be persisted in published Lambda versions.
