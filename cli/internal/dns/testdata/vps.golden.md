# 🌐 NextDeploy DNS Setup Guide

Target Domain: **example.com**
Deployment Type: **VPS (Direct Server)**
Generated: `2026-12-03 12:00:00 UTC`

Server IP: **203.0.113.7**

> [!IMPORTANT]
> This guide contains **exact** values for your domain. Copy them precisely.
> DNS changes can take 5-60 minutes to propagate worldwide.
> 📚 [Full Documentation](https://nextdeploy.org/docs)

### ⏱️ DNS Propagation Timeline

| DNS Server | Typical Time |
| :--- | :--- |
| Your DNS provider | ⚡ Instant (once saved) |
| Google (8.8.8.8) | 5-30 minutes |
| Cloudflare (1.1.1.1) | 5-30 minutes |
| Worldwide | 24-48 hours max |

## 📍 Step 1: Root Domain A Record

Points your main domain directly to your server.

| Field | Value |
| :--- | :--- |
| **Type** | `A` |
| **Host/Name** | `@` |
| **Value/Target** | `203.0.113.7` |
| **TTL** | `Automatic` |

## 🔄 Step 2: WWW Subdomain

Ensures `www.example.com` works properly.

| Field | Value |
| :--- | :--- |
| **Type** | `CNAME` |
| **Host/Name** | `www` |
| **Value/Target** | `example.com` |
| **TTL** | `Automatic` |

## 📋 Provider-Specific Instructions

### Namecheap

| Do | Don't |
| :--- | :--- |
| ✅ Use `@` for root domain | ❌ Never include `.example.com` in Host field |
| ✅ For www SSL: `_hash.www` in Host | ❌ Don't add trailing dots |
| ✅ Copy values exactly as shown | ❌ Don't add extra spaces |

### Cloudflare

⚠️ **Critical**: For SSL validation records, ensure the cloud icon is **gray** (DNS only)

| Record Type | Proxy Status |
| :--- | :--- |
| SSL Validation Records | ⚪ Gray cloud (DNS only) |
| Root/WWW (after SSL) | 🟠 Orange cloud (proxied) optional |

### GoDaddy

- Use **@** for root domain
- Points to field should NOT have trailing dot
- TTL can be left as 1 hour

## ⚠️ Common Pitfalls to Avoid

| ❌ Wrong | ✅ Correct | Why |
| :--- | :--- | :--- |
| `_hash.example.com` | `_hash` | Host field should NOT include your domain name |
| `_hash.www.example.com` | `_hash.www` | For www SSL records, stop at '.www' |
| `value.acm-validations.aws.` | `value.acm-validations.aws` | Most providers don't want trailing dots in the Value field |
| `Waiting 2 minutes and giving up` | `Waiting 30+ minutes for propagation` | DNS propagation takes time - be patient! |

## 🔍 How to Verify Records

After adding records, check them against Google's resolver:

```bash
# Root domain: should print 203.0.113.7
dig @8.8.8.8 example.com A +short

# www: should print example.com.
dig @8.8.8.8 www.example.com CNAME +short
```

## 🚀 Final Steps

1. ✅ Save both records in your DNS panel
2. ⏱️ Wait 5-10 minutes for propagation
3. 🔒 SSL will be automatically provisioned by Caddy on first visit
4. 🌐 Visit https://example.com to test

---
*Need help? Visit [nextdeploy.org/docs](https://nextdeploy.org/docs) or run `nextdeploy support`*
