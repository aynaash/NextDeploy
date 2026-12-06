# How one image URL can leak your cloud keys: research notes

Research for the SSRF episode. Everything below was checked against the code on
`main` (3e0d64a plus the uncommitted working tree) on 2026-12-05. Line numbers are for
that state. Code cards (section E) use text anchors, not line numbers.

Files added for this research (none committed, no production code changed):

| File | What it is |
| --- | --- |
| `daemon/internal/daemon/sidecar_ssrf_test.go` | sidecar SSRF tests. All pass except one hardening gap (0.0.0.0/8). |
| `daemon/internal/daemon/sidecar_ssrf_demo_test.go` | runs the real sidecar on 127.0.0.1:8080 for filming. Skipped unless `NEXTDEPLOY_SSRF_DEMO=1`. |
| `cmd/imgopt/ssrf_gap_test.go` | imgopt Lambda gap tests. **Expected to fail**: each failure proves a gap. They will turn CI red if committed. |
| `demo/ssrf/` | fake metadata server, naive proxy, README with the on-camera commands. Its own Go module, so it never builds into anything. |

---

## The one thing to know before filming

**An image optimizer gives you a *blind* SSRF, not a readable one.** All three
optimizers in play here only send back bytes that decode as an image:

- the Go sidecar decodes the upstream and re-encodes a JPEG itself (`sidecar_image.go:126`, `:164`, `:553`)
- the imgopt Lambda runs `image.Decode` on the body (`cmd/imgopt/main.go:225`)
- Next.js 16.4.6 sniffs the bytes and throws `The requested resource isn't a valid image.` (`next/dist/server/image-optimizer/transform.js:140-144`)

So pointing `/_next/image?url=` at the metadata service does **not** print the keys
back. What it does do is make your server send the request. That still lets an attacker
hit internal GET endpoints, and map your internal network from status codes and timing.

The keys print back when an app has a **home-made image proxy**: a route handler like
`/api/image?url=...` that does `fetch(url)` and pipes the body out. That is the
`naive-fetcher` demo, and it's a very common pattern. So the story that holds up is:
"this is the bug when you write your own image proxy; this is how a real image
optimizer has to defend itself; and here is how NextDeploy's does it."

Two more facts that limit the "cloud keys" part. They're worth one sentence on screen so
security-minded viewers don't jump on you:

- **AWS IMDSv2** needs a `PUT` request with a token header first. An image fetch is a
  plain `GET`, so IMDSv2 blocks it. The classic key theft (Capital One, 2019) worked
  because the instance still allowed **IMDSv1**, which answers a plain `GET`.
- **GCP** needs a `Metadata-Flavor: Google` header and **Azure** needs `Metadata: true`.
  An image fetcher can't add headers, so those are safe from this path.

---

## A. Request path

The path for `GET /_next/image?url=...&w=...&q=...` through the Go sidecar, in the order
the checks run. "→ Node" means the sidecar hands the request to the Next.js server
unchanged. Next.js then applies its own rules (see "Claims to correct", item 6).

### Entry: `daemon/internal/daemon/sidecar.go`

| # | Where | Check | What it stops |
| --- | --- | --- | --- |
| 1 | `sidecar.go:351-357` | Request context is tied to the sidecar's lifetime | A fetch that keeps running after a deploy has shut the release down. |
| 2 | `sidecar.go:376-378` | Only `GET`/`HEAD`, no body, no preview cookie, no `Next-Action` header | Odd methods and request bodies reaching the image code; preview and Server Action requests skipping Next.js. |
| 3 | `sidecar.go:375`, `:380` | If your middleware matches `/_next/image`, Node handles it | Skipping your own middleware (auth, rate limits) by going around it. |
| 4 | `sidecar.go:381` | Image optimization must be switched on for the sidecar | The Go path running when you didn't opt in. |

### Parameters: `daemon/internal/daemon/sidecar_image.go`

| # | Where | Check | What it stops |
| --- | --- | --- | --- |
| 5 | `:47-50` | `unoptimized` or a custom loader → Node | Go optimizing images your config says not to touch (behaviour match, not an attack). |
| 6 | `:51-54` | Client accepts WebP/AVIF → Node | Serving JPEG to someone who asked for WebP. **SSRF note:** this runs before the URL is looked at. See "Claims to correct" item 6. |
| 7 | `:57-60` | Exactly one `url`, exactly one `w`, at most one `q` | Parameter pollution: two layers reading different `url=` values from the same request. |
| 8 | `:61-69` | `w` must be one of your `deviceSizes`/`imageSizes` | Filling the disk and burning CPU with a new cached file for every width 1 to 99999. |
| 9 | `:70-81` | `q` is 1-100 and in `images.qualities` if you set it | Same cache and CPU flood, through quality. |
| 10 | `:84-85` | Cache file name is `sha256(url, w, q)` in hex | The URL choosing the cache file's path (no `../` into the cache directory). |
| 11 | `:101-109` | Worker semaphore, never waits: busy → `503` | A request pile-up eating all memory. The default is 2 workers (`memoryAwareImageWorkers`, `:245-255`). |

### Loading the source: `loadImageSource` (`sidecar_image.go:320`)

**Local branch**, for `url=/something` (`:321-363`):

| # | Where | Check | What it stops |
| --- | --- | --- | --- |
| 12 | `:321` | Starts with `/` but not `//` | `//evil.com/x.png` passing as local. It goes to the remote branch, which refuses it (no scheme). |
| 13 | `:322-325` | Percent-decode once, before any check | `%2e%2e` (encoded `..`) getting past the `..` check. |
| 14 | `:326-330` | Any `..` segment → refuse | Plain path traversal: `/../../etc/passwd`. |
| 15 | `:331-334` | `path.Clean` + `filepath.IsLocal` | Absolute paths, empty paths, and anything that cleans to outside the folder. |
| 16 | `:335-343` | `os.OpenRoot(public)` then `root.Open` | Symlinks inside `public/` pointing outside it. The kernel-level check refuses with `path escapes from parent`. |
| 17 | `:345-351` | Must be a regular file | Device files and pipes (think `/dev/zero`) hanging a worker. |
| 18 | `:352-361` | 20 MiB cap, by `Stat` and by `LimitReader` | Huge files, including one that grows while being read. |

**Remote branch**, for `url=http(s)://...` (`:364-390`):

| # | Where | Check | What it stops |
| --- | --- | --- | --- |
| 19 | `:364-367` | Must parse; scheme `http` or `https`; **no userinfo**; host not empty | `file://`, `gopher://` and the `allowed.com@169.254.169.254` trick (refused outright with `400`). |
| 20 | `:368-370` → `:462-491` | `remoteImageAllowed`: your `remotePatterns` and `domains` | Fetching any host you didn't list. |
| 21 | `sidecar.go:188` | Transport `Proxy: nil` | An `HTTP_PROXY` env var sending the request through a proxy. The IP check would then inspect the proxy's address, not the image host's. |
| 22 | `sidecar.go:189` → `sidecar_image.go:393-421` | `dialPublicImageHost`: resolve, refuse if **any** answer is non-public, then dial those same IPs | A hostname that points at `169.254.169.254`, and DNS rebinding (the answer changing between check and connect). |
| 23 | `:423-460` | `isPublicImageIP`: the list of refused ranges | Metadata, loopback, private, carrier-grade NAT (`100.64.0.0/10`, which is where Alibaba Cloud's metadata `100.100.100.200` lives), documentation and reserved ranges, all IPv6 outside `2000::/3`. |
| 24 | `sidecar.go:190-196` | TLS handshake 5s, response headers 10s, whole exchange 15s (`Client.Timeout` includes reading the body) | Slow upstreams holding a worker forever. The 15s covers slow-drip bodies. |
| 25 | `sidecar.go:197-202` | `CheckRedirect`: every redirect target goes back through `remoteImageAllowed`; at most 5 requests in total | An allowed host redirecting you to an unlisted one. The redirect's address also goes through check 22, because each hop dials again. |
| 26 | `:380-382` | Only `200` is accepted | Using error pages from the upstream as content. |
| 27 | `:383-389` | 20 MiB cap on the body | Memory exhaustion from a huge response. |

### Decoding and output (`sidecar_image.go`)

| # | Where | Check | What it stops |
| --- | --- | --- | --- |
| 28 | `:126-134` | Read only the header first; refuse over 12 million pixels | Decompression bombs: a tiny file that says it's 50,000 × 50,000. |
| 29 | `:135-151` | JPEG/PNG only; EXIF, ICC, transparency, CMYK → Node | Wrong output (behaviour match). Non-image bodies (JSON from a metadata service) fail here → Node. |
| 30 | `:152-159` | Output at most 4096 px a side and 8 million pixels | Huge output allocations. |
| 31 | `:163-171` | Encoded output capped at 20 MiB | Same, on the way out. |
| 32 | `:173`, `:523-549` | Cache written to a temp file, then renamed | Serving a half-written file to the next request. |
| 33 | `:551-565` | Always `Content-Type: image/jpeg`, re-encoded pixels | Upstream bytes going out as-is. Only pixels Go drew ever leave. |

---

## B. Gaps found

### Your hunch about imgopt: confirmed

`cmd/imgopt/main.go` is the **AWS Lambda** image optimizer, not the VPS sidecar.
`isPrivateOrLocal` (`main.go:229-249`) only reads the text of the host. It never looks
at what a hostname resolves to.

| Test (in `cmd/imgopt/ssrf_gap_test.go`) | Result | What it shows |
| --- | --- | --- |
| `TestSSRFGap_AllowedHostnameResolvingToPrivateIPIsFetched` | **FAIL** (gap confirmed) | An allowlisted name that resolves to loopback was fetched: `internal server received 1 request(s)`. The fetch fully succeeded (`err=<nil>`). Loopback stands in for `169.254.169.254`, which a test can't bind without root. The code path is the same. |
| `TestSSRFGap_PrivateHostFormsMissedByIsPrivateOrLocal` | **FAIL** on 6 of 6 cases | `[::1]`, `[::ffff:169.254.169.254]` and `[fd00:ec2::254]`: with no port, `SplitHostPort` errors, the brackets stay on, and `ParseIP` returns nil. `localhost.` (trailing dot) and `metadata.localhost` aren't equal to `"localhost"`. `100.100.100.200` is carrier-grade NAT, which Go's `IsPrivate` doesn't cover. |
| `TestSSRFGap_ControlsAlreadyRefused` | PASS (8 of 8) | These are already refused: literal `169.254.169.254`, `127.0.0.1:80`, `[::1]:80`, `LOCALHOST`, the userinfo trick, `allowed.com.evil.example`, decimal `2852039166`, `file://`. |
| `TestSSRFGap_SlowDripIsOnlyBoundedByLambdaTimeout` | **FAIL** (gap confirmed) | The fetch kept reading a slow-drip body for 3.8s. The `http.Client` at `main.go:192` has no `Timeout`, and `image.Decode(resp.Body)` at `:225` has no size limit. Only the Lambda's 30s limit (`cli/internal/serverless/aws/lambda.go:931`) stops it. |

How much this matters in practice:

- **The allowlist is still in front.** Each of these gaps needs the hostname to be on
  your allowlist first. The real-world risk is the first test: an allowed domain whose
  DNS someone else controls, or one you let expire.
- **Lambda has no EC2 metadata service at `169.254.169.254`.** It gets its keys through
  environment variables. So on Lambda, the gap is a blind SSRF into whatever the
  function's network can reach, not a key grab. Please check this against the AWS docs
  before saying it on camera; I didn't test it on a live Lambda.
- **No pixel limit.** `image.Decode` runs with no `DecodeConfig` check first, so a
  decompression bomb can run the 512 MB Lambda out of memory. Found by reading the code;
  no test written, because a real bomb would hurt the test machine.
- **The allowlist is flattened.** The deployer sends only hostnames
  (`lambda.go:205-225`). Protocol, port, path and search from `remotePatterns` are
  dropped, so imgopt allows any path on any port of an allowed host. A wildcard like
  `*.example.com` is compared as exact text, so it matches nothing (that fails closed).
- **A dormant trap.** `isAllowedDomain` treats a remote pattern with no hostname as
  "allow everything" (`main.go:268-276`). The deployer never fills `remote_patterns`
  today, so nothing can reach it yet.

### The tricks you listed

| Trick | Go sidecar | imgopt Lambda |
| --- | --- | --- |
| Hostname resolving to `169.254.169.254` | **Refused** after resolving (test: `...DialRefusesNamesAndFormsThatResolvePrivate`, `...AllowlistedHostResolvingToLoopbackIsRefused`) | **Fetched** (gap above) |
| IPv4-mapped `::ffff:169.254.169.254` | **Refused**: `ip.Unmap()` at `sidecar_image.go:407` | **Not caught** when there's no port (bracket bug) |
| Decimal/octal/hex (`2852039166`) | Not on the allowlist → `403`. Even if it were, the resolved address is checked. | Not on the allowlist → refused |
| Trailing dot (`images.example.com.`) | Treated as the same host (`:494-495`), then the IP check runs. Safe. | `localhost.` slips past the literal check; other trailing-dot names fail the allowlist |
| Userinfo (`allowed.com@169.254.169.254`) | **Refused outright** (`:365`, `400`) | The real host is the part after `@`, which the literal check catches. The URL is rebuilt without the userinfo. Safe. |
| Uppercase scheme (`HTTP://`) | `url.Parse` lowercases the scheme. No trick. | Same |
| Uppercase host | Lowercased before matching. Works. | Case-sensitive, so it's refused (fails closed). |
| Ports | Enforced when a pattern sets `port`. But see "port: ''" below. | Any port on an allowed host |
| Slow drip | 15s `Client.Timeout` covers the body. 2 workers, then `503`. | No timeout of its own (gap) |
| Size | 20 MiB in, 12 MP decode, 8 MP out, 20 MiB out | No limit (gap) |

A side note on decimal IPs: whether `2852039166` resolves depends on the machine. On
macOS, the system resolver turns it into `169.254.169.254` (and `0x7f000001` into
`127.0.0.1`). Go's own resolver, which Linux builds with `CGO_ENABLED=0` use, says
`no such host`. That's another reason to check the address you actually connect to,
not the text you were given.

### Gaps in the Go sidecar

1. **Browser requests skip the Go checks** (most important). See "Claims to correct",
   item 6.
2. **`0.0.0.0/8` counts as public.** `TestSidecarSSRFGap_ThisNetworkRange` **FAILS**:
   `isPublicImageIP(0.1.2.3) = true`. Only `0.0.0.0` itself is refused. Next.js's
   check (ipaddr.js) treats the whole `/8` as unspecified. It's a small hardening fix:
   add `0.0.0.0/8` to the reserved list. I haven't tested what Linux does when you
   connect to `0.1.2.3`, so treat it as hardening, not a proven exploit.
3. **`port: ''` means "any port" in the sidecar but "no explicit port" in Next.js.**
   Next.js checks `pattern.port !== undefined && pattern.port !== url.port`
   (`next/dist/shared/lib/match-remote-pattern.js`). The Next.js docs' own example uses
   `port: ''`. `nextconfig.go:120` reads a missing port and an empty one both as `""`,
   so the sidecar can't tell them apart. The IP check still runs; this only widens which
   ports of an allowed public host you'll fetch from.
4. **Error text is echoed to the client** (`sidecar_image.go:117-123`). The body includes
   Go's error, for example the resolved IP and port on a failed connect. Next.js returns
   generic messages. It's a small information leak, limited to hosts that passed the
   allowlist.
5. **`images.dangerouslyAllowLocalIP: true` is ignored.** It isn't parsed, so the Go path
   always refuses private addresses. That fails safe. The only cost: someone who
   deliberately opted in gets a `502` from Go instead of the image.
6. **Slow-drip DoS of the Go optimizer.** With 2 workers and a 15s timeout, two
   slow-drip requests make Go answer `503` for about 15s. That needs a slow host on your
   allowlist, so it's low risk.

---

## C. Test runs

Machine: macOS (darwin/arm64), go1.27.4.

### Existing sidecar image tests

```
$ go test -count=1 -v -run 'TestSidecar(ImageOptimization|RejectsUnlisted|JPEGFallback|ImageLimits|ImageCacheHit|OnlyOptimizes)' ./daemon/internal/daemon/
--- PASS: TestSidecarImageOptimizationResizesLocalAsset (0.01s)
--- PASS: TestSidecarRejectsUnlistedRemoteImageHosts (0.00s)
--- PASS: TestSidecarJPEGFallbackRespectsConfiguredFormats (0.00s)
--- PASS: TestSidecarImageLimitsAndQualities (0.00s)
--- PASS: TestSidecarImageCacheHitDoesNotUseOptimizationSemaphore (0.00s)
--- PASS: TestSidecarOnlyOptimizesSourcesWithSupportedSemantics (0.00s)
PASS
ok  	github.com/aynaash/nextdeploy/daemon/internal/daemon	0.270s
```

(Subtest lines of `JPEGFallbackRespectsConfiguredFormats` are left out; all 9 pass.)

### Race detector, whole package

The new gap test is skipped so the run shows the race result alone. It includes the new
passing SSRF tests.

```
$ go test -race -count=1 -skip TestSidecarSSRFGap ./daemon/internal/daemon/
ok  	github.com/aynaash/nextdeploy/daemon/internal/daemon	3.249s
```

No races.

### New sidecar SSRF tests

```
$ go test -count=1 -v -run 'SidecarSSRF' ./daemon/internal/daemon/
--- PASS: TestSidecarSSRFDialRefusesNamesAndFormsThatResolvePrivate (0.00s)
    --- PASS: .../localhost:80
    --- PASS: .../localhost.:80
    --- PASS: .../metadata.localhost:80
    --- PASS: .../169.254.169.254:80
    --- PASS: .../[::ffff:169.254.169.254]:80
    --- PASS: .../[fd00:ec2::254]:80
    --- PASS: .../[64:ff9b::a9fe:a9fe]:80
    --- PASS: .../2852039166:80
    --- PASS: .../100.100.100.200:80
    sidecar_ssrf_test.go:52: isPublicImageIP(0.1.2.3) = true; 0.0.0.0/8 is not a public range
--- FAIL: TestSidecarSSRFGap_ThisNetworkRange (0.00s)
--- PASS: TestSidecarSSRFRedirectBudget (0.00s)
--- PASS: TestSidecarSSRFAllowlistedHostResolvingToLoopbackIsRefused (0.00s)
--- PASS: TestSidecarSSRFLocalImagePathCannotEscapePublic (0.00s)
    --- PASS: .../../secret.env                 refused: invalid local image path
    --- PASS: .../%2e%2e/secret.env             refused: invalid local image path
    --- PASS: .../..%2Fsecret.env               refused: invalid local image path
    --- PASS: .../logo.png (symlink to outside)  refused: open local image: openat logo.png: path escapes from parent
    --- PASS: ...//evil.example/x.png           refused: invalid remote image URL
FAIL
```

All nine dial refusals log `remote image host resolves to a non-public address`. So each
one was stopped by the IP check, not by a DNS error.

### imgopt gap tests

```
$ go test -count=1 -v -run SSRFGap ./cmd/imgopt/
--- FAIL: TestSSRFGap_AllowedHostnameResolvingToPrivateIPIsFetched (0.01s)
    ssrf_gap_test.go:77: internal server received 1 request(s); a hostname resolving to a private IP must be refused before connecting (fetch err=<nil>)
--- FAIL: TestSSRFGap_PrivateHostFormsMissedByIsPrivateOrLocal (0.00s)
    --- FAIL: .../[::1]
    --- FAIL: .../[::ffff:169.254.169.254]
    --- FAIL: .../[fd00:ec2::254]
    --- FAIL: .../localhost.
    --- FAIL: .../metadata.localhost
    --- FAIL: .../100.100.100.200
--- PASS: TestSSRFGap_ControlsAlreadyRefused (0.00s)   (8/8 subtests pass)
--- FAIL: TestSSRFGap_SlowDripIsOnlyBoundedByLambdaTimeout (3.83s)
    ssrf_gap_test.go:142: fetchImage kept reading a slow-drip body for 3.8s; it has no client timeout of its own
FAIL	github.com/aynaash/nextdeploy/cmd/imgopt	4.083s
```

---

## D. Demo

Everything is in `demo/ssrf/`. The full on-camera script, with real output from a dry
run, is in `demo/ssrf/README.md`. In short:

| Step | Command target | Result on screen |
| --- | --- | --- |
| 1 | naive proxy `:3000` → fake metadata `:9999` | Fake keys printed. The metadata log shows `CREDENTIALS requested by ... (User-Agent "node")`. |
| 2 | sidecar `:8080`, `url=http://127.0.0.1:9999/...` | `403 remote image host is not permitted` |
| 3 | sidecar `:8080`, `url=http://metadata.localhost:9999/...` (allowlisted) | `502 ... remote image host resolves to a non-public address`. **The metadata log stays silent.** |
| 4 | same as 3 with a browser `Accept` | `X-Nextdeploy-Fallback: image-format`: handed to Node |

The sidecar in step 3 is the real `SidecarHandler`, started from a test that's skipped
by default (`sidecar_ssrf_demo_test.go`). It isn't a copy.

Safety: all three servers bind `127.0.0.1`, never `0.0.0.0`. The keys are literally
`FAKE-DEMO-KEY` and come with a `Note` saying they're fake. `127.0.0.1:9999` plays the
part of `169.254.169.254:80`.

---

## E. Code cards

Anchors are exact line text, leading whitespace included (tabs in Go). Each first line
is unique in its file, and so is each last line. Cards 2 and 4 end inside a block, so
the closing braces after the last anchor aren't part of the card.

### Card 1: the bug

- **File:** `demo/ssrf/naive-fetcher/server.mjs` (10 lines)
- **First line:** `// naive-fetcher: an "image proxy" with NO checks. This is the bug. Demo only.`
- **Last line:** `}).listen(3000, '127.0.0.1', () => console.log('naive image proxy on http://127.0.0.1:3000 (localhost only)'))`
- **Highlight:** `searchParams.get('url')`, `fetch(url)`, `res.end(Buffer.from(await upstream.arrayBuffer()))`
- **Caption:** Whatever URL you send, the server fetches it and hands you the answer, including from addresses only the server can reach.

### Card 2: check every address the name points to

- **File:** `daemon/internal/daemon/sidecar_image.go` (11 lines)
- **First line:** `	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)`
- **Last line:** `			return nil, fmt.Errorf("remote image host resolves to a non-public address")`
- **Highlight:** `LookupIPAddr`, `ip.Unmap()`, `isPublicImageIP`, `non-public address`
- **Caption:** Before connecting, the sidecar looks up the name and refuses if even one answer is a private address.

### Card 3: connect to exactly those addresses

- **File:** `daemon/internal/daemon/sidecar_image.go` (10 lines)
- **First line:** `	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}`
- **Last line:** `	return nil, fmt.Errorf("connect to remote image host: %w", lastErr)`
- **Highlight:** `resolved.IP.String()`, `net.JoinHostPort`
- **Caption:** It dials the IPs it just checked, not the name, so DNS can't swap in a different address between the check and the connection.

### Card 4: no proxy, and every redirect is checked again

- **File:** `daemon/internal/daemon/sidecar.go` (13 lines)
- **First line:** `	h.imageTransport = &http.Transport{`
- **Last line:** `				return fmt.Errorf("image redirect is not allowed")`
- **Highlight:** `Proxy:                 nil`, `DialContext:           dialPublicImageHost`, `Timeout:   15 * time.Second`, `len(via) >= 5`, `!h.remoteImageAllowed(req.URL)`
- **Caption:** Every connection goes through the address check, the whole fetch has 15 seconds, and a redirect has to pass the allowlist again.

(Gofmt pads `Proxy:` and `DialContext:` with spaces for alignment. Your highlight
matcher needs to keep that run of spaces.)

---

## Claims to correct

1. **`dialPublicImageHost`: correct.** It resolves, refuses if any address isn't public,
   then dials only those addresses. One detail worth knowing: the check runs on every
   new connection. A reused keep-alive connection was already checked when it opened.

2. **`isPublicImageIP`: correct, with two details.**
   - The IPv4-mapped handling is done by the caller (`ip.Unmap()` in
     `dialPublicImageHost`), not by `isPublicImageIP` itself.
   - It's stricter than your list for IPv6: anything outside `2000::/3` (real
     internet IPv6) is refused, which includes the NAT64 form of the metadata address.
   - It's missing `0.0.0.0/8` (only `0.0.0.0` is refused).
   - If you want a crowd-pleaser: carrier-grade NAT (`100.64.0.0/10`) is refused, which
     covers Alibaba Cloud's metadata address `100.100.100.200`. Go's `IsPrivate`
     doesn't cover that range; the reserved list does.

3. **Redirects: "max 5 hops" is off by one.** `len(via) >= 5` counts requests already
   made. So the limit is 5 requests in total: the original plus **4 redirects**
   (`TestSidecarSSRFRedirectBudget`). Say "at most four redirects", or "five requests".
   `Proxy: nil` and the re-check on every redirect are both correct.

4. **"Matches Next.js `remotePatterns`/`domains` semantics": imprecise.** It matches the
   Next.js *docs*. Measured against Next.js 16.4.6's *code*:
   - `*.example.com`: Next.js's matcher (picomatch) **does** match `a.b.example.com`. I
     checked it with the bundled picomatch. The sidecar allows one level only, so it's
     stricter.
   - Wildcards mid-name (`img-*.example.com`) work in Next.js. The sidecar doesn't
     support them, so it refuses them (stricter).
   - `**.example.com`: the sidecar also matches the bare `example.com`; Next.js doesn't.
     Same owner, so it's harmless.
   - `port: ''`: Next.js reads it as "no explicit port"; the sidecar reads it as "any
     port" (looser; Gap 3).
   - Redirects: the sidecar re-checks the allowlist on each redirect. **Next.js 16.4.6
     doesn't.** Its redirect loop only re-checks for private IPs, not `remotePatterns`.

   A wording that holds up: "the sidecar reads the same `remotePatterns` and `domains`
   from your `next.config`."

5. **`TestSidecarRejectsUnlistedRemoteImageHosts` "proves it": partly.** It shows that
   the allowlist logic works, a redirect off the allowed path is refused, `127.0.0.1` is
   refused at dial time, and some reserved IPs are refused. It does **not** exercise a
   hostname that resolves to a private address, IPv4-mapped addresses, `169.254.x`, or
   a full request through `ServeHTTP`. The new tests in `sidecar_ssrf_test.go` cover
   those. `TestSidecarSSRFAllowlistedHostResolvingToLoopbackIsRefused` is the one to
   name on screen.

6. **Missing from the script, and the most important point: the Go check only guards
   requests the Go path handles.** Before it looks at the URL, the sidecar hands the
   request to Node.js whenever the client accepts WebP (`sidecar_image.go:51-54`, test
   `TestSidecarJPEGFallbackRespectsConfiguredFormats`). That's every modern browser,
   and plain `curl`, which sends `Accept: */*`. An attacker picks the `Accept` header,
   so they can always choose the Node path.
   - On the Node path, **Next.js's own image optimizer** decides. In Next.js 16.4.6
     (the version in `frontend/`), it resolves the name, refuses private addresses, and
     pins the checked addresses for the connection. That's the same idea as the
     sidecar.
   - In the Next.js repo, the private-IP refusal (`images.dangerouslyAllowLocalIP`,
     default `false`) landed in `15.6.0-canary.54` (PR #84676, Oct 2025) as a breaking
     change. DNS pinning (PR #99477) landed in `16.4.0-canary.53`. Check the first
     stable version numbers against the release notes before you say them on camera.
   - So: an app on an older Next.js, deployed with the sidecar, gets the Go protection
     only for non-WebP requests.

   A fair line for the script: "NextDeploy's sidecar checks the resolved address on
   every image it fetches itself. When it hands a request to Next.js, Next.js 16 runs
   the same kind of check." Also worth knowing: the sidecar never had the
   check-then-connect gap. Next.js closed it in 16.4.

7. **About the title.** As explained at the top: the image optimizer itself won't
   print keys, because the response has to be an image. The keys leak through
   home-made image proxies and through IMDSv1. Use "can leak" (which your title
   already does) and show the naive proxy as the leaking app.
