---
title: CI/CD pipelines
lede: Use GitHub Actions to run nextdeploy plan on pull requests to catch drift, and nextdeploy ship on merge to deploy.
status: ready
sourceRef: cli/cmd/generate_ci.go, cli/internal/cicd/workflow.go, cli/internal/cicd/
related:
  - title: Doppler Integration
    href: /docs/secrets/doppler
  - title: CLI Reference
    href: /docs/cli/reference
---

## Generate a workflow

This writes a GitHub Actions workflow for the target in your `nextdeploy.yml`:

```bash
nextdeploy generate-ci
```

## Example workflow (Cloudflare Workers)

```yaml
name: NextDeploy CI/CD

on:
  pull_request:
    branches: [main]
  push:
    branches: [main]

jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v7
      - uses: actions/setup-node@v7
        with:
          node-version: "26"
      - run: npm ci
      - run: npm test

  plan:
    if: github.event_name == 'pull_request'
    needs: test
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v7
      - name: Install NextDeploy
        run: curl -fsSL https://nextdeploy.org/install.sh | bash
      - name: Dry-Run Plan
        run: nextdeploy plan --detailed-exitcode
        env:
          CLOUDFLARE_API_TOKEN: ${{ secrets.CLOUDFLARE_API_TOKEN }}
          CLOUDFLARE_ACCOUNT_ID: ${{ secrets.CLOUDFLARE_ACCOUNT_ID }}

  deploy:
    if: github.ref == 'refs/heads/main' && github.event_name == 'push'
    needs: test
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v7
      - name: Install NextDeploy
        run: curl -fsSL https://nextdeploy.org/install.sh | bash
      - name: Ship Application
        run: nextdeploy ship
        env:
          CLOUDFLARE_API_TOKEN: ${{ secrets.CLOUDFLARE_API_TOKEN }}
          CLOUDFLARE_ACCOUNT_ID: ${{ secrets.CLOUDFLARE_ACCOUNT_ID }}
```

For a VPS, add your `SSH_PRIVATE_KEY` to GitHub Secrets, or to Doppler with a `DOPPLER_TOKEN` secret, and run `nextdeploy ship` when you merge to `main`. Under `doppler run`, the same ship also sends your app's Doppler keys to every server (deploy credentials such as `SSH_PRIVATE_KEY` stay out); with `secrets.doppler.runtime: true`, that `DOPPLER_TOKEN` must be a service token (`dp.st.`). `nextdeploy` reads the key from the environment in memory; the workflow never writes it to a file, and the same `nextdeploy.yml` works on your laptop, where `key_path` points at the file. See [the same deploy from your laptop and from your own CI](/docs/vps/multi-server#the-same-deploy-from-your-laptop-and-from-your-own-ci). With more than one server in `nextdeploy.yml`, `generate-ci` writes `nextdeploy ship --verify --all` so every server gets the release; with one server it writes plain `nextdeploy ship --verify`. Run `generate-ci --force` again if you add or remove servers.
