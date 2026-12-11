package fleet

import (
	"errors"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/aynaash/nextdeploy/v2/shared/caddy"
)

// codes renders findings as "level:CODE,..." for table comparisons.
func codes(findings []Finding) string {
	out := make([]string, 0, len(findings))
	for _, f := range findings {
		out = append(out, f.Level+":"+f.Code)
	}

	return strings.Join(out, ",")
}

// secretsOn gives every server the same secrets, each compared key with
// the same checksum.
func secretsOn(servers []string, names ...string) map[string]*ServerSecrets {
	out := map[string]*ServerSecrets{}

	for _, server := range servers {
		digests := map[string]string{}
		for _, name := range names {
			digests[name] = "sum-of-" + name
		}

		out[server] = &ServerSecrets{Names: names, Digests: digests}
	}

	return out
}

// input is a two-server ReadinessInput with every field set; tests change
// what they need.
func input(change func(in *ReadinessInput)) *ReadinessInput {
	two := []string{"web-01", "web-02"}
	base := &ReadinessInput{
		Servers:            two,
		ISRRoutes:          0,
		DataCacheFile:      "",
		UseCacheFile:       "",
		HasServerActions:   false,
		OutputMode:         "standalone",
		CustomCacheHandler: false,
		SharedCache:        "",
		Secrets:            secretsOn(two),
		Domain:             "",
		DNSProvider:        "",
		OriginCA:           false,
	}
	change(base)

	return base
}

func TestCheckReadiness(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   *ReadinessInput
		want string
	}{
		{"one server: nothing to check", input(func(in *ReadinessInput) {
			in.Servers = []string{"web-01"}
			in.ISRRoutes, in.Domain = 3, "x.com"
		}), ""},
		{"static app on two servers", input(func(*ReadinessInput) {}), ""},
		{"ISR without a shared cache", input(func(in *ReadinessInput) { in.ISRRoutes = 2 }), "error:CACHE_NOT_SHARED"},
		{"revalidateTag in source without a shared cache", input(func(in *ReadinessInput) {
			in.DataCacheFile = "app/actions.ts"
		}), "error:CACHE_NOT_SHARED"},
		{"redis, URL on both", input(func(in *ReadinessInput) {
			in.ISRRoutes, in.SharedCache, in.Secrets = 1, "redis", secretsOn(in.Servers, RedisURLEnv)
		}), ""},
		{
			"redis without ISR is still checked", input(func(in *ReadinessInput) { in.SharedCache = "redis" }),
			"error:REDIS_URL_MISSING",
		},
		{"redis, URL on one server", input(func(in *ReadinessInput) {
			in.ISRRoutes, in.SharedCache = 1, "redis"
			in.Secrets["web-01"] = &ServerSecrets{Names: []string{RedisURLEnv}, Digests: nil}
		}), "error:REDIS_URL_MISSING"},
		{"redis, different URLs", input(func(in *ReadinessInput) {
			in.SharedCache, in.Secrets = "redis", secretsOn(in.Servers, RedisURLEnv)
			in.Secrets["web-02"].Digests[RedisURLEnv] = "other"
		}), "error:REDIS_URL_DIFFERS"},
		{"redis, an old daemon cannot compare: not a mismatch", input(func(in *ReadinessInput) {
			in.SharedCache, in.Secrets = "redis", secretsOn(in.Servers, RedisURLEnv)
			in.Secrets["web-02"].Digests = nil
		}), ""},
		{"redis, one server unreadable", input(func(in *ReadinessInput) {
			in.SharedCache, in.Secrets = "redis", secretsOn([]string{"web-01"}, RedisURLEnv)
		}), "warn:SECRETS_UNREADABLE"},
		{"redis before the secrets are read", input(func(in *ReadinessInput) {
			in.SharedCache, in.Secrets = "redis", nil
		}), ""},
		{"redis on a non-standalone build", input(func(in *ReadinessInput) {
			in.ISRRoutes, in.SharedCache, in.OutputMode = 1, "redis", "default"
		}), "error:CACHE_NEEDS_STANDALONE"},
		{"redis before the build knows the output mode", input(func(in *ReadinessInput) {
			in.SharedCache, in.OutputMode, in.Secrets = "redis", "", nil
		}), ""},
		{"shared_cache none is a warning", input(func(in *ReadinessInput) {
			in.ISRRoutes, in.SharedCache = 1, "none"
		}), "warn:LOCAL_CACHE"},
		{"shared_cache none on a static app says nothing", input(func(in *ReadinessInput) { in.SharedCache = "none" }), ""},
		{"own cacheHandler in next.config", input(func(in *ReadinessInput) {
			in.ISRRoutes, in.CustomCacheHandler = 1, true
		}), "warn:CUSTOM_CACHE_HANDLER"},
		{
			"use cache directive without a shared cache", input(func(in *ReadinessInput) { in.UseCacheFile = "app/page.tsx" }),
			"error:CACHE_NOT_SHARED",
		},
		{"use cache with shared_cache none: accepted", input(func(in *ReadinessInput) {
			in.UseCacheFile, in.SharedCache = "app/page.tsx", "none"
		}), "warn:LOCAL_CACHE"},
		{"use cache with the shared cache: covered", input(func(in *ReadinessInput) {
			in.UseCacheFile, in.SharedCache, in.OutputMode = "app/page.tsx", "redis", "standalone"
			in.Secrets = secretsOn(in.Servers, RedisURLEnv)
		}), ""},
		{
			"server actions, key nowhere", input(func(in *ReadinessInput) { in.HasServerActions = true }),
			"warn:ACTIONS_KEY_NOT_PINNED",
		},
		{"server actions, key everywhere", input(func(in *ReadinessInput) {
			in.HasServerActions, in.Secrets = true, secretsOn(in.Servers, ActionsKeyEnv)
		}), ""},
		{"server actions, key on one server", input(func(in *ReadinessInput) {
			in.HasServerActions = true
			in.Secrets["web-01"] = &ServerSecrets{Names: []string{ActionsKeyEnv}, Digests: nil}
		}), "error:ACTIONS_KEY_PARTIAL"},
		{"server actions, two different keys", input(func(in *ReadinessInput) {
			in.HasServerActions, in.Secrets = true, secretsOn(in.Servers, ActionsKeyEnv)
			in.Secrets["web-01"].Digests[ActionsKeyEnv] = "other"
		}), "error:ACTIONS_KEY_DIFFERS"},
		{"no server actions: the key does not matter", input(func(in *ReadinessInput) {
			in.Secrets["web-01"] = &ServerSecrets{Names: []string{ActionsKeyEnv}, Digests: nil}
		}), ""},
		{
			"domain without DNS-01", input(func(in *ReadinessInput) { in.Domain = "shop.example.com" }),
			"error:TLS_NEEDS_DNS01",
		},
		{"domain with a dns_provider", input(func(in *ReadinessInput) {
			in.Domain, in.DNSProvider = "shop.example.com", "route53"
		}), "warn:TLS_DNS01_MANUAL"},
		{"domain on Origin CA certificates needs no ACME challenge", input(func(in *ReadinessInput) {
			in.Domain, in.OriginCA = "shop.example.com", true
		}), ""},
		{"cloudflare DNS-01 before the build", input(func(in *ReadinessInput) {
			in.Domain, in.DNSProvider, in.Secrets = "shop.example.com", "cloudflare", nil
		}), ""},
		{"cloudflare DNS-01, token on every server", input(func(in *ReadinessInput) {
			in.Domain, in.DNSProvider = "shop.example.com", "Cloudflare"
			in.Secrets = secretsOn(in.Servers, caddy.DNSTokenSecret)
		}), ""},
		{"cloudflare DNS-01, token missing on a server", input(func(in *ReadinessInput) {
			in.Domain, in.DNSProvider = "shop.example.com", "cloudflare"
			in.Secrets = secretsOn(in.Servers, caddy.DNSTokenSecret)
			in.Secrets["web-02"] = &ServerSecrets{Names: nil, Digests: nil}
		}), "error:DNS_TOKEN_MISSING"},
		{"errors come before warnings", input(func(in *ReadinessInput) {
			in.ISRRoutes, in.HasServerActions, in.Domain = 1, true, "x.com"
		}), "error:CACHE_NOT_SHARED,error:TLS_NEEDS_DNS01,warn:ACTIONS_KEY_NOT_PINNED"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			if got := codes(CheckReadiness(test.in)); got != test.want {
				t.Errorf("got %q, want %q", got, test.want)
			}
		})
	}
}

func TestReadinessMessagesNameTheServers(t *testing.T) {
	t.Parallel()

	example := input(func(in *ReadinessInput) {
		in.Servers = []string{"web-01", "web-02", "web-03"}
		in.SharedCache, in.Secrets = "redis", secretsOn(in.Servers, RedisURLEnv)
		in.Secrets["web-03"].Digests[RedisURLEnv] = "other"
	})

	findings := CheckReadiness(example)
	if len(findings) != 1 || !strings.Contains(findings[0].Message, "(web-01, web-02 vs web-03)") {
		t.Fatalf("findings = %+v, want the two groups named", findings)
	}

	example = input(func(in *ReadinessInput) { in.ISRRoutes, in.DataCacheFile = 2, "app/a.ts" })

	findings = CheckReadiness(example)
	if len(findings) != 1 || !strings.Contains(findings[0].Message, "2 ISR route(s), revalidate or cache calls in app/a.ts") ||
		!strings.Contains(findings[0].Fix, "nextdeploy cache init") {
		t.Fatalf("findings = %+v, want the reasons and the fix", findings)
	}

	example = input(func(in *ReadinessInput) { in.CustomCacheHandler, in.SharedCache = true, "redis" })

	findings = CheckReadiness(example)
	if len(findings) != 1 || !strings.Contains(findings[0].Message, "has no effect") {
		t.Fatalf("findings = %+v, want the shared_cache redis note", findings)
	}
}

func TestHasErrors(t *testing.T) {
	t.Parallel()

	if HasErrors(nil) || HasErrors([]Finding{warn("W", "m", "")}) {
		t.Error("warnings alone are not errors")
	}

	if !HasErrors([]Finding{warn("W", "m", ""), fail("E", "m", "")}) {
		t.Error("an error finding was missed")
	}
}

func TestValidateActionsKey(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		value string
		ok    bool
	}{
		{"q6gNLbFSyCK7yL3qT1oQ2l8V1lYQmpG0yCQ3tm5Rr0o=", true}, // 32 bytes.
		{"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", true},             // 24 bytes.
		{"AAAAAAAAAAAAAAAAAAAAAA==", true},                     // 16 bytes.
		{" AAAAAAAAAAAAAAAAAAAAAA==\n", true},                  // Pasted with whitespace.
		{"c2hvcnQ=", false},                                    // 5 bytes.
		{"not base64!", false},
		{"", false},
	} {
		err := ValidateActionsKey(test.value)
		if (err == nil) != test.ok {
			t.Errorf("ValidateActionsKey(%q) = %v, want ok=%v", test.value, err, test.ok)
		}

		if err != nil && (!errors.Is(err, ErrActionsKey) || (test.value != "" && strings.Contains(err.Error(), test.value))) {
			t.Errorf("ValidateActionsKey(%q) error %q: want ErrActionsKey without the value", test.value, err)
		}
	}
}

func TestScanSource(t *testing.T) {
	t.Parallel()

	hits := []string{
		"revalidateTag('posts')",
		"import { revalidatePath } from 'next/cache'; revalidatePath('/')",
		"export const revalidate = 60",
		"fetch(url, { next: { revalidate: 30 } })",
		"const getUser = unstable_cache(async () => 1)",
		"return { props: {}, revalidate: 10 }",
		"updateTag('cart')",
	}
	for _, src := range hits {
		scan, err := ScanSource(fstest.MapFS{"app/page.tsx": {Data: []byte(src)}})
		if err != nil || scan.DataCacheFile != "app/page.tsx" {
			t.Errorf("%q: got %+v, %v", src, scan, err)
		}
	}

	misses := fstest.MapFS{
		"app/page.tsx":               {Data: []byte("export default function P() { return null }")},
		"app/dynamic.tsx":            {Data: []byte("export const revalidate = 0")},
		"app/fetch.ts":               {Data: []byte("fetch(u, { next: { revalidate: 0 } })")},
		"node_modules/next/cache.js": {Data: []byte("revalidateTag(x); 'use cache'")},
		".next/server/app/page.js":   {Data: []byte("revalidatePath(y)")},
		"README.md":                  {Data: []byte("call revalidateTag('x')")},
		"lib/revalidate.ts":          {Data: []byte("// we no longer revalidate here")},
		"big.ts":                     {Data: []byte(strings.Repeat(" ", maxScanFileBytes) + "revalidateTag('x')")},
	}

	scan, err := ScanSource(misses)
	if err != nil || scan.DataCacheFile != "" || scan.UseCacheFile != "" {
		t.Errorf("false positive: %+v, %v", scan, err)
	}

	scan, err = ScanSource(fstest.MapFS{
		"app/a.tsx": {Data: []byte("'use cache'\nexport async function A() {}")},
		"app/b.tsx": {Data: []byte("export async function B() {\n  \"use cache: remote\"\n}")},
		"app/c.tsx": {Data: []byte("export async function C() {\n  'use cache: private'\n}")},
	})
	if err != nil || scan.UseCacheFile != "app/a.tsx" || scan.DataCacheFile != "" {
		t.Errorf("use cache: got %+v, %v", scan, err)
	}

	// "use cache: private" stays per request: nothing to share.
	scan, err = ScanSource(fstest.MapFS{
		"app/c.tsx": {Data: []byte("export async function C() {\n  'use cache: private'\n}")},
	})
	if err != nil || scan.UseCacheFile != "" {
		t.Errorf("use cache: private: got %+v, %v", scan, err)
	}

	scan, err = ScanSource(fstest.MapFS{
		"app/d.tsx": {Data: []byte("'use cache: private'\nexport async function D() {\n  'use cache: remote'\n}")},
	})
	if err != nil || scan.UseCacheFile != "app/d.tsx" {
		t.Errorf("private then remote in one file: got %+v, %v", scan, err)
	}
}

func TestScanSourceNeedsTheProject(t *testing.T) {
	t.Parallel()

	sub, err := fs.Sub(fstest.MapFS{"x": {Data: nil}}, "missing")
	if err != nil {
		t.Fatal(err)
	}

	_, err = ScanSource(sub)
	if err == nil {
		t.Fatal("scanning a missing project = nil error")
	}
}

func TestConfigSetsCacheHandler(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		config string
		want   bool
	}{
		{"module.exports = { cacheHandler: require.resolve('./h.js'), cacheMaxMemorySize: 0 }", true},
		{"const nextConfig = {\n  cacheHandler: path.join(__dirname, 'h.mjs'),\n}", true},
		{"export default { cacheHandlers: { default: x } }", false},
		{"export default {\n  // cacheHandler: './h.mjs',\n}", false},
		{"", false},
	} {
		if got := ConfigSetsCacheHandler(test.config); got != test.want {
			t.Errorf("ConfigSetsCacheHandler(%q) = %v, want %v", test.config, got, test.want)
		}
	}
}
