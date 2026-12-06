# 🌐 NextDeploy DNS Setup Guide

Target Domain: **example.com**
Deployment Type: **Serverless (AWS Lambda + CloudFront)**
Generated: `2026-12-03 12:00:00 UTC`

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

## 🎯 Step 1: Point Domain to CloudFront

These records connect your domain to AWS's global edge network.

### 📍 Root Domain Record

DNS does not allow a CNAME on the root domain (`@`), so use your provider's alias type:

- **Route 53**: an Alias `A` record pointing at the CloudFront distribution
- **Cloudflare**: a `CNAME` on `@` works, because Cloudflare flattens it
- **Other providers**: an `ALIAS` or `ANAME` record

| Field | Value |
| :--- | :--- |
| **Type** | `ALIAS / ANAME` |
| **Host/Name** | `@` |
| **Value/Target** | `d111111abcdef8.cloudfront.net` |
| **TTL** | `Automatic` |

### 🔄 WWW Subdomain Record

| Field | Value |
| :--- | :--- |
| **Type** | `CNAME` |
| **Host/Name** | `www` |
| **Value/Target** | `d111111abcdef8.cloudfront.net` |
| **TTL** | `Automatic` |

## 🔒 Step 2: SSL Certificate Validation

AWS needs to verify you own `example.com` before issuing HTTPS certificates.

Add **each** of these CNAME records exactly as shown:

### Validation Record 1
**Purpose**: Validates example.com

| Field | Value |
| :--- | :--- |
| **Type** | `CNAME` |
| **Host/Name** | `_a1b2` |
| **Value/Target** | `_c3d4.acm-validations.aws` |
| **TTL** | `Automatic` |

### Validation Record 2
**Purpose**: Validates www.example.com

| Field | Value |
| :--- | :--- |
| **Type** | `CNAME` |
| **Host/Name** | `_e5f6.www` |
| **Value/Target** | `_g7h8.acm-validations.aws` |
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
# Root domain: should print CloudFront IP addresses
dig @8.8.8.8 example.com A +short

# www: should print d111111abcdef8.cloudfront.net.
dig @8.8.8.8 www.example.com CNAME +short

# Validates example.com: should print _c3d4.acm-validations.aws.
dig @8.8.8.8 _a1b2.example.com CNAME +short

# Validates www.example.com: should print _g7h8.acm-validations.aws.
dig @8.8.8.8 _e5f6.www.example.com CNAME +short
```

## Final Checklist

- [ ] All 4 records added
- [ ] Host fields don't include domain name
- [ ] No trailing dots in any fields
- [ ] Waited 10+ minutes for propagation
- [ ] Verified each record with `dig @8.8.8.8`
- [ ] Run `nextdeploy ship` to complete

---
*Need help? Visit [nextdeploy.org/docs](https://nextdeploy.org/docs) or run `nextdeploy support`*
