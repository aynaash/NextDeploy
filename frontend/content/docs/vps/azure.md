---
title: Azure (Virtual Machines)
lede: "An Azure VM is a Linux VPS, so the VPS target runs on it as it is. This page covers the Azure parts: the VM, its public IP, the network security group, and sudo."
status: ready
sourceRef: cli/cmd/prepare.go, cli/cmd/ship.go, daemon/internal/prepare/firewall_web.go, cli/internal/server/auth.go
related:
  - title: VPS Quickstart
    href: /docs/getting-started/vps-quickstart
  - title: Requirements
    href: /docs/getting-started/requirements
  - title: From one server to several
    href: /docs/vps/multi-server
  - title: Google Cloud (Compute Engine)
    href: /docs/vps/google-cloud
---

## Before you start

NextDeploy has no Azure provider of its own. It doesn't need one for a VM: Azure gives you an Ubuntu server, and `nextdeploy prepare` and `nextdeploy ship` treat it like any other VPS. You need:

- The [Azure CLI](https://learn.microsoft.com/cli/azure/install-azure-cli), logged in with `az login`.
- An SSH key pair, for example `~/.ssh/id_ed25519`.
- A domain you can add an `A` record to.

About the key type: Azure's support for Ed25519 keys on Linux VMs is still in preview. If `az vm create` rejects your Ed25519 key, make an RSA key for the server instead. NextDeploy works with either:

```bash
ssh-keygen -t rsa -b 4096 -f ~/.ssh/nextdeploy_rsa
```

Then use `~/.ssh/nextdeploy_rsa` wherever this page says `~/.ssh/id_ed25519`.

## 1. Create the VM

```bash
az group create --name nextdeploy --location eastus

az vm create \
  --resource-group nextdeploy \
  --name web-01 \
  --image Ubuntu2404 \
  --size Standard_B2s \
  --admin-username deploy \
  --ssh-key-values ~/.ssh/id_ed25519.pub \
  --public-ip-sku Standard \
  --public-ip-address-allocation static
```

The static public IP keeps your DNS record working when the VM restarts. Azure also creates a network security group for the VM, with SSH on port 22 already open.

## 2. Open ports 80 and 443

```bash
az vm open-port --resource-group nextdeploy --name web-01 --port 80,443
```

`nextdeploy prepare` sets up the server's own firewall (`ufw`) as well, so both layers end up allowing 22, 80 and 443.

## 3. Check SSH and sudo

```bash
IP=$(az vm show -d --resource-group nextdeploy --name web-01 --query publicIps -o tsv)
ssh -i ~/.ssh/id_ed25519 deploy@"$IP" "sudo -n true && echo OK"
```

It should print `OK`. If it asks for a password instead, set up passwordless sudo for `deploy` as the [Requirements](/docs/getting-started/requirements) page shows. `prepare` needs it.

## 4. Point DNS and deploy

Add an `A` record for your domain pointing at `$IP`. Then put the server in `nextdeploy.yml`:

```yaml
servers:
  - name: web-01
    host: 203.0.113.11 # the IP from step 3
    username: deploy
    key_path: ~/.ssh/id_ed25519
```

From here it's the normal VPS flow:

```bash
nextdeploy prepare
nextdeploy ship
```

## Several VMs and CI

For more than one VM, repeat steps 1 to 3 for `web-02` and so on (same resource group), then follow [From one server to several](/docs/vps/multi-server). Every VM can use the same SSH key: keep it in Doppler or a GitHub secret as `SSH_PRIVATE_KEY`, and the same `nextdeploy.yml` deploys from your laptop and from your own GitHub Actions.
