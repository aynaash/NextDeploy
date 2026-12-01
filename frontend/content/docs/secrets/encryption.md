---
title: Local authenticated encryption
lede: How NextDeploy encrypts secrets with ChaCha20-Poly1305 or AES-256-GCM, and how the vault file and keys work.
status: ready
sourceRef: shared/secrets/crypto.go, shared/crypto.go
related:
  - title: Secrets Overview
    href: /docs/secrets/overview
  - title: Doppler Integration
    href: /docs/secrets/doppler
---

## Primitives

NextDeploy uses authenticated encryption with associated data (AEAD), so stored secrets stay private and any tampering is detected:

1. Primary cipher: `ChaCha20-Poly1305` (RFC 8439).
   - Fast on ARM64 and x86_64 machines without hardware AES acceleration.
   - Not vulnerable to cache-timing attacks.
2. Alternative cipher: `AES-256-GCM` (NIST SP 800-38D).
   - Meets strict FIPS requirements.
3. Key derivation function (KDF): `Argon2id` (RFC 9106) with:
   - Memory: 64 MB (`memory = 64 * 1024`)
   - Iterations: 3
   - Parallelism: 4
   - Salt: 16 random bytes from `crypto/rand`.

---

## Vault file format (`.secrets`)

`nextdeploy secrets set` encrypts the secret into a binary vault file:

```
┌──────────────────────────────────────────────────────────────┐
│                    VAULT BINARY LAYOUT                       │
├──────────────┬──────────────┬──────────────┬─────────────────┤
│ Magic (4B)   │ Version (1B) │ Salt (16B)   │ Nonce (12B)     │
├──────────────┴──────────────┴──────────────┴─────────────────┤
│ Ciphertext + Poly1305 / GCM Authentication Tag (Variable)    │
└──────────────────────────────────────────────────────────────┘
```

1. Magic bytes: `0x4E 0x44 0x53 0x43` (`NDSC` for NextDeploy Secret Container).
2. Version: the format version (`0x01`).
3. Salt: a random salt for Argon2id key derivation.
4. Nonce: a 96-bit (12-byte) random initialization vector. Every write gets a new one.
5. Tag: a 128-bit authentication tag. If anything has been tampered with, even one flipped bit, decryption fails.

---

## Keys and environment variables

NextDeploy looks for the master encryption key in this order:

1. Environment variable: `NEXTDEPLOY_ENCRYPTION_KEY` (64-character hexadecimal string).
2. Local key file: `~/.nextdeploy/master.key` (permission `0600`).
3. Generated key: if neither exists, NextDeploy generates a random 256-bit key and saves it to `~/.nextdeploy/master.key`.

### The key in CI/CD
In CI/CD (GitHub Actions, GitLab CI), add `NEXTDEPLOY_ENCRYPTION_KEY` to your repository secrets. During a deploy the CLI uses it to decrypt secrets in memory and inject them into your target.

---

## Updating and syncing secrets

To update keys or re-sync encrypted values to your targets:

```bash
# Load updated variables from a secure .env file
nextdeploy secrets load .env.production

# Synchronize secrets to the active target
nextdeploy secrets sync
```
NextDeploy writes the secrets into memory or the provider's vault and updates the remote daemon or worker.
