---
title: Google Cloud (Compute Engine)
lede: "A Compute Engine VM is a Linux VPS, so the VPS target runs on it as it is. This page covers the Google Cloud parts: a static IP, the firewall, and an SSH user."
status: ready
sourceRef: cli/cmd/prepare.go, cli/cmd/ship.go, daemon/internal/prepare/firewall_web.go, cli/internal/server/auth.go
related:
  - title: VPS Quickstart
    href: /docs/getting-started/vps-quickstart
  - title: Requirements
    href: /docs/getting-started/requirements
  - title: From one server to several
    href: /docs/vps/multi-server
  - title: Azure (Virtual Machines)
    href: /docs/vps/azure
---

## Before you start

NextDeploy has no Google Cloud provider of its own. It doesn't need one for a VM: Compute Engine gives you an Ubuntu server, and `nextdeploy prepare` and `nextdeploy ship` treat it like any other VPS. You need:

- The [gcloud CLI](https://cloud.google.com/sdk/docs/install), logged in, with a project that has billing on.
- An SSH key pair, for example `~/.ssh/id_ed25519`. Make one with `ssh-keygen -t ed25519` if you don't have it.
- A domain you can add an `A` record to.

The commands below use `us-central1`. Use any region you like, and keep the zone inside it.

## 1. Reserve a static IP

A VM's default external IP changes when it stops. Your DNS record needs one that doesn't:

```bash
gcloud compute addresses create web-01-ip --region=us-central1
IP=$(gcloud compute addresses describe web-01-ip --region=us-central1 --format='value(address)')
echo "$IP"
```

## 2. Create the VM

Find the current Ubuntu 24.04 image family, since Google names them by release:

```bash
gcloud compute images list --project=ubuntu-os-cloud --filter="family~ubuntu-2404" --format="value(family)" | sort -u
```

Then create the VM with that family. The `ssh-keys` metadata creates a `deploy` user that logs in with your key:

```bash
gcloud compute instances create web-01 \
  --zone=us-central1-a \
  --machine-type=e2-small \
  --image-project=ubuntu-os-cloud \
  --image-family=<family from the list above> \
  --address="$IP" \
  --tags=nextdeploy-web \
  --metadata=enable-oslogin=FALSE,ssh-keys="deploy:$(cat ~/.ssh/id_ed25519.pub)"
```

`enable-oslogin=FALSE` matters. With OS Login on, Google ignores SSH keys in metadata and your key won't work. Setting it on the VM overrides a project-wide setting. `e2-small` (2 GB) is fine for one small app; pick a bigger type for more.

## 3. Open ports 80 and 443

Google's firewall sits in front of the VM. The default network already allows SSH on port 22, but not the web:

```bash
gcloud compute firewall-rules create nextdeploy-web \
  --allow=tcp:80,tcp:443 \
  --target-tags=nextdeploy-web
```

`nextdeploy prepare` sets up the server's own firewall (`ufw`) as well, so both layers end up allowing 22, 80 and 443. If your project uses its own network instead of `default`, add a rule for `tcp:22` too.

## 4. Check SSH and sudo

```bash
ssh -i ~/.ssh/id_ed25519 deploy@"$IP" "sudo -n true && echo OK"
```

It should print `OK`. Google gives users from `ssh-keys` metadata `sudo`. If it asks for a password instead, set up passwordless sudo as the [Requirements](/docs/getting-started/requirements) page shows.

## 5. Point DNS and deploy

Add an `A` record for your domain pointing at `$IP`. Then put the server in `nextdeploy.yml`:

```yaml
servers:
  - name: web-01
    host: 203.0.113.11 # the IP from step 1
    username: deploy
    key_path: ~/.ssh/id_ed25519
```

From here it's the normal VPS flow:

```bash
nextdeploy prepare
nextdeploy ship
```

## Several VMs and CI

For more than one VM, repeat steps 1 to 4 for `web-02` and so on, then follow [From one server to several](/docs/vps/multi-server). Every VM can use the same SSH key: keep it in Doppler or a GitHub secret as `SSH_PRIVATE_KEY`, and the same `nextdeploy.yml` deploys from your laptop and from your own GitHub Actions.
