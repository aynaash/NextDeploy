# SSRF demo (filming only)

Three tiny servers, all bound to `127.0.0.1` only. Nothing here ships: `demo/ssrf`
is its own Go module, so the repo's `go build ./...`, tests and lint never see it.

| Server | Port | What it plays |
| --- | --- | --- |
| `fake-metadata` (Go) | 9999 | the cloud metadata service. Real servers use `169.254.169.254:80`. Credentials are fake and say so. |
| `naive-fetcher` (Node) | 3000 | a home-made image proxy with no checks. The bug. |
| real NextDeploy sidecar (test harness) | 8080 | the actual `SidecarHandler` from `daemon/internal/daemon`, run from a skipped-by-default test |

The sidecar harness lives in `daemon/internal/daemon/sidecar_ssrf_demo_test.go`. Its
allowlist has `images.example.com` and `metadata.localhost`. The second one plays
"an image domain you allowed, whose DNS now points at a private address". Go
resolves every `*.localhost` name to `127.0.0.1`, so no DNS setup is needed.

## Before recording

Open four terminal tabs at the repo root.

```sh
# tab 1: fake metadata service
cd demo/ssrf && go run ./fake-metadata

# tab 2: the naive image proxy
node demo/ssrf/naive-fetcher/server.mjs

# tab 3: the real NextDeploy image sidecar (Ctrl-C to stop)
NEXTDEPLOY_SSRF_DEMO=1 go test ./daemon/internal/daemon/ -run TestSSRFDemoServer -v -count=1 -timeout 0
```

Tab 4 is for `curl`. Keep tab 1 visible: it logs every request that reaches it, which is
the proof on screen.

## On camera

### 1. The leak (naive proxy)

```sh
curl 'http://127.0.0.1:3000/?url=http://127.0.0.1:9999/latest/meta-data/iam/security-credentials/demo'
```

Output:

```json
{
  "AccessKeyId": "FAKE-DEMO-KEY",
  "Code": "Success",
  "Expiration": "2026-12-05T19:01:14Z",
  "Note": "Fake values for a video demo. Nothing here works anywhere.",
  "SecretAccessKey": "FAKE-DEMO-SECRET-this-is-not-a-real-key",
  "Token": "FAKE-DEMO-TOKEN",
  "Type": "AWS-HMAC"
}
```

Tab 1 prints `CREDENTIALS requested by 127.0.0.1:49953 (User-Agent "node")`.

The hostname version leaks the same way, because the naive proxy never looks at where a
name points:

```sh
curl 'http://127.0.0.1:3000/?url=http://metadata.localhost:9999/latest/meta-data/iam/security-credentials/demo'
```

### 2. The sidecar refuses: a raw private address

`-H 'Accept: image/jpeg'` keeps the request on the Go path (see step 4 for why).

```sh
curl -i -H 'Accept: image/jpeg' \
  'http://127.0.0.1:8080/_next/image?url=http%3A%2F%2F127.0.0.1%3A9999%2Flatest%2Fmeta-data%2Fiam%2Fsecurity-credentials%2Fdemo&w=640&q=75'
```

```
HTTP/1.1 403 Forbidden
X-Nextdeploy-Handler: go-image
remote image host is not permitted
```

The allowlist stopped it. Tab 1 stays silent.

### 3. The sidecar refuses: an allowed name that points somewhere private

```sh
curl -i -H 'Accept: image/jpeg' \
  'http://127.0.0.1:8080/_next/image?url=http%3A%2F%2Fmetadata.localhost%3A9999%2Flatest%2Fmeta-data%2Fiam%2Fsecurity-credentials%2Fdemo&w=640&q=75'
```

```
HTTP/1.1 502 Bad Gateway
X-Nextdeploy-Handler: go-image
fetch remote image: Get "http://metadata.localhost:9999/latest/meta-data/iam/security-credentials/demo": remote image host resolves to a non-public address
```

The allowlist said yes, and the address check said no. Tab 1 stays silent: the sidecar
never opened a connection. This is the money shot.

### 4. Optional: what a browser request does

```sh
curl -i -H 'Accept: image/avif,image/webp,*/*' \
  'http://127.0.0.1:8080/_next/image?url=http%3A%2F%2Fmetadata.localhost%3A9999%2Flatest%2Fmeta-data%2Fiam%2Fsecurity-credentials%2Fdemo&w=640&q=75'
```

```
HTTP/1.1 501 Not Implemented
X-Nextdeploy-Fallback: image-format
X-Nextdeploy-Handler: node
fallback: this request went to Node.js; Next.js's own image optimizer decides here
```

The Go sidecar only encodes JPEG. Anyone who accepts WebP (every modern browser, and
plain `curl` with `Accept: */*`) is passed to Node.js before the URL is checked. In this
harness "Node" is a stub. In production it is Next.js's optimizer, which has its own
private-IP check from Next.js 16 onward. See `docs/content/ssrf-image-video.md`.

### 5. Optional: other tricks the sidecar refuses

```sh
# userinfo trick: "allowed host" before the @, real host after it -> 400 invalid remote image URL
curl -i -H 'Accept: image/jpeg' 'http://127.0.0.1:8080/_next/image?url=http%3A%2F%2Fimages.example.com%40127.0.0.1%3A9999%2F&w=640&q=75'

# decimal form of 169.254.169.254 -> 403 not permitted
curl -i -H 'Accept: image/jpeg' 'http://127.0.0.1:8080/_next/image?url=http%3A%2F%2F2852039166%2Flatest%2F&w=640&q=75'
```

## After recording

Ctrl-C all three tabs. Check that nothing is still listening:

```sh
lsof -nP -iTCP -sTCP:LISTEN | grep -E ':(3000|8080|9999)' || echo all-stopped
```
