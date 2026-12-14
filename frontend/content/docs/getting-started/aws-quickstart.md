---
title: AWS Quickstart
lede: Deploy a Next.js app to your own AWS account on Lambda, S3, CloudFront, and ACM, all set up from one nextdeploy.yml.
status: ready
sourceRef: cli/internal/serverless/aws/, cli/internal/serverless/aws/provider.go
related:
  - title: Requirements
    href: /docs/getting-started/requirements
  - title: AWS Lambda
    href: /docs/aws/lambda
  - title: CloudFront
    href: /docs/aws/cloudfront
  - title: Lambda Bridge
    href: /docs/aws/lambda-bridge
  - title: DNS Configuration
    href: /docs/dns
---

## Before you start

- **AWS IAM credentials:** an IAM user or role with permissions for Lambda, S3, CloudFront, ACM, SQS, IAM, and Secrets Manager. ACM and CloudFront need `AWS_REGION="us-east-1"`.
- **Standalone output:** `output: 'standalone'` in `next.config.mjs`.
- **Access to your registrar's DNS:** you need to add ACM validation CNAME records and point your domain at CloudFront.
- **Secrets:** every `nextdeploy ship` pushes your secrets: Doppler keys (with `doppler run -- nextdeploy ship`, recommended), the files under `secrets.files`, or your root `.env` when nothing else is set up ([which sources](/docs/secrets/overview#where-ship-gets-the-secrets-it-pushes)), to AWS Secrets Manager. `nextdeploy secrets sync` does the same without a deploy.

The [Requirements guide](/docs/getting-started/requirements) has the details.

## 1. Export AWS credentials

Use credentials for an IAM user or role with Lambda, S3, CloudFront, ACM, and IAM permissions:

```bash
export AWS_ACCESS_KEY_ID="AKIA..."
export AWS_SECRET_ACCESS_KEY="..."
export AWS_REGION="us-east-1"
```

Check that they work:

```bash
nextdeploy creds
```

## 2. Configure `nextdeploy.yml`

Run `nextdeploy init` and pick **Serverless → AWS**, or create `nextdeploy.yml` yourself:

```yaml
version: "1.0"
target_type: serverless

app:
  name: cloud-store
  domain: store.example.com
  environment: production

serverless:
  provider: aws
  region: us-east-1
  memory_size: 1024
  timeout: 30
  cloudfront_id: ${CLOUDFRONT_DISTRIBUTION_ID}
```

## 3. Plan and ship

```bash
nextdeploy plan
nextdeploy ship
```

During `ship`, NextDeploy:

1. Builds `.next/standalone` and classifies every route (`static`, `ssg`, `isr`, `ssr`, `api`).
2. Uploads content-hashed `/_next/static/*` and `public/*` assets to S3 with immutable cache headers.
3. Zips the standalone server and the Lambda bridge, then updates your Lambda function and alias.
4. Creates or updates the CloudFront distribution and ACM certificate.
5. Writes the exact DNS validation and routing records to `.nextdeploy/dns.md`, and an HTML deployment report to `.nextdeploy/reports/`.

## 4. Check, monitor, or tear down

```bash
nextdeploy status
nextdeploy logs
nextdeploy destroy   # tears down provisioned AWS resources
```
