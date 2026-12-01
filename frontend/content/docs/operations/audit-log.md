---
title: Audit log and deployment provenance
lede: Cryptographically verifiable JSON audit logs that record every deployment, secret change, and system action.
status: ready
sourceRef: shared/logger.go, daemon/internal/daemon/
related:
  - title: Security Model
    href: /docs/concepts/security
  - title: Monitoring & Health
    href: /docs/operations/monitoring
---

## Overview

If you work under SOC 2, HIPAA, or ISO 27001 (common in fintech and healthcare), your deploy tooling has to leave an audit trail that can't be quietly changed and can be checked later. It should answer:
- Who started the deployment?
- Which git commit, and which model or agent, produced the code?
- Which environment variables or secrets changed?
- What did the health check return before traffic moved?

NextDeploy writes a structured JSON audit event for every operation.

---

## Event format

On a VPS, events are appended to `/var/log/nextdeploy/audit.log`. In CI they are printed to stdout as JSON:

```json
{
  "timestamp": "2026-11-23T15:37:00.124Z",
  "event_id": "aud_01HZX8M2P1Q8",
  "actor": {
    "user": "yussufhersi",
    "auth_method": "ssh_key_ed25519",
    "ip_address": "198.51.100.42"
  },
  "action": "SHIP_CUTOVER",
  "application": "my-app",
  "target": "vps",
  "provenance": {
    "git_commit": "8f3b21c",
    "git_branch": "main",
    "is_dirty": false,
    "nextjs_version": "16.0.10",
    "agent_session_id": "sess_9821"
  },
  "health_verification": {
    "tcp_port": 3004,
    "http_status": 200,
    "probe_duration_ms": 14
  },
  "status": "SUCCESS"
}
```

---

## Sending the log somewhere

Each event is one line of JSON, so any log pipeline or SIEM can read it:
- **Datadog:** point the Datadog Agent at `/var/log/nextdeploy/audit.log`.
- **AWS CloudWatch:** ship the stdout logs to a CloudWatch Log Group.
- **Grafana Loki / Promtail:** collect the logs and index them by `event_id`, `actor`, and `application`.
