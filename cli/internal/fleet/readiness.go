package fleet

import (
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/aynaash/nextdeploy/v2/shared/caddy"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// Env names the readiness checks look for on each server.
const (
	// RedisURLEnv is the shared cache's Redis, read by the cache handler.
	RedisURLEnv = "NEXTDEPLOY_REDIS_URL"
	// ActionsKeyEnv pins the key Next encrypts Server Action data with.
	ActionsKeyEnv = "NEXT_SERVER_ACTIONS_ENCRYPTION_KEY"
)

// Finding levels. An error stops `ship --all` before any server changes; a
// warning is printed and the deploy goes on.
const (
	LevelError = "error"
	LevelWarn  = "warn"
)

// Finding codes, in `ship --all --json` as readiness[].code. They are a
// stable contract, like the fleet report's state values.
const (
	CodeCacheNotShared       = "CACHE_NOT_SHARED"
	CodeCacheNeedsStandalone = "CACHE_NEEDS_STANDALONE"
	CodeCustomCacheHandler   = "CUSTOM_CACHE_HANDLER"
	CodeLocalCache           = "LOCAL_CACHE"
	// CodeUseCacheNotShared is no longer reported: the shared cache covers
	// "use cache" too (Next 15 and 16). An app that uses it without a shared
	// cache gets CodeCacheNotShared. Kept so older reports still parse.
	CodeUseCacheNotShared   = "USE_CACHE_NOT_SHARED"
	CodeRedisURLMissing     = "REDIS_URL_MISSING"
	CodeDNSTokenMissing     = "DNS_TOKEN_MISSING" //nolint:gosec // G101: a finding code, not a credential.
	CodeRedisURLDiffers     = "REDIS_URL_DIFFERS"
	CodeServerUnreadable    = "SECRETS_UNREADABLE"
	CodeActionsKeyPartial   = "ACTIONS_KEY_PARTIAL"
	CodeActionsKeyDiffers   = "ACTIONS_KEY_DIFFERS"
	CodeActionsKeyNotPinned = "ACTIONS_KEY_NOT_PINNED"
	CodeTLSNeedsDNS01       = "TLS_NEEDS_DNS01"
	CodeTLSDNS01Manual      = "TLS_DNS01_MANUAL"
)

const (
	// minFleet is the smallest fleet the checks apply to: one server always
	// agrees with itself.
	minFleet = 2

	// AES key sizes, in bytes, that Next accepts for the Server Actions key.
	aes128KeyBytes = 16
	aes192KeyBytes = 24
	aes256KeyBytes = 32
)

// ErrActionsKey marks a NEXT_SERVER_ACTIONS_ENCRYPTION_KEY value Next cannot use.
var ErrActionsKey = errors.New("invalid " + ActionsKeyEnv)

// Finding is one readiness problem.
type Finding struct {
	Level   string `json:"level"`
	Code    string `json:"code"`
	Message string `json:"message"`
	Fix     string `json:"fix,omitempty"`
}

// ServerSecrets is one server's secret store, read without its values.
type ServerSecrets struct {
	// Names are the secret names set for the app.
	Names []string
	// Digests holds a checksum of each compared key's value. A key that is
	// set but missing here could not be compared (an older daemon).
	Digests map[string]string
}

// ReadinessInput is everything the checks look at. The CLI gathers it
// (build output, next.config, a source scan, each server's secret names) so
// CheckReadiness itself is pure and table-tested.
type ReadinessInput struct {
	// Servers are the servers that will take the release, in config order.
	Servers []string
	// ISRRoutes counts the build's ISR routes; 0 before the build.
	ISRRoutes int
	// DataCacheFile is the first source file that revalidates or caches
	// data (revalidateTag, revalidatePath, unstable_cache, a revalidate
	// time); "" when none does.
	DataCacheFile string
	// UseCacheFile is the first source file with a "use cache" directive.
	UseCacheFile string
	// HasServerActions comes from the build's feature detection.
	HasServerActions bool
	// OutputMode is the build's output mode; "" before the build.
	OutputMode string
	// CustomCacheHandler: next.config sets its own cacheHandler.
	CustomCacheHandler bool
	// SharedCache is deployment.shared_cache.
	SharedCache string
	// Secrets maps a server to its secrets. nil means not read yet (the
	// secret checks are skipped); a server missing from a non-nil map, or
	// mapped to nil, could not be read.
	Secrets map[string]*ServerSecrets
	// Domain is app.domain; DNSProvider is ssl_config.dns_provider.
	Domain      string
	DNSProvider string
	// OriginCA is ingress.tls_challenge: origin_ca: every server serves the
	// Cloudflare Origin CA certificate `ingress apply` installed, so no ACME
	// challenge runs and the HTTP-01 race cannot happen.
	OriginCA bool
}

// CheckReadiness returns what would make this app answer differently
// depending on which server a request lands on, errors first. One server
// has nothing to disagree with, so it gets no findings.
func CheckReadiness(input *ReadinessInput) []Finding {
	if len(input.Servers) < minFleet {
		return nil
	}

	return SortedFindings(slices.Concat(
		checkCache(input), checkActionsKey(input), checkTLS(input),
	))
}

// needsSharedCache reports whether the app caches pages or data in a way a
// revalidate on one server must reach the others.
func needsSharedCache(input *ReadinessInput) bool {
	return input.ISRRoutes > 0 || input.DataCacheFile != "" || input.UseCacheFile != ""
}

func checkCache(input *ReadinessInput) []Finding {
	switch {
	case input.SharedCache == config.SharedCacheNone:
		if !needsSharedCache(input) {
			return nil
		}

		return []Finding{warn(CodeLocalCache,
			"deployment.shared_cache is none: each server keeps its own ISR and data cache, so a "+
				"revalidateTag or revalidatePath on one server does not reach the others.", "")}
	case input.CustomCacheHandler:
		return []Finding{customHandlerFinding(input)}
	case input.SharedCache == config.SharedCacheRedis:
		return checkRedisCache(input)
	case needsSharedCache(input):
		return []Finding{fail(CodeCacheNotShared,
			fmt.Sprintf("this app caches pages or data (%s), and each of the %d servers would keep its own "+
				"copy: a revalidate on one server leaves the others serving old content.",
				cacheReason(input), len(input.Servers)),
			"run `nextdeploy cache init` and follow its steps (one Redis for every server), or set "+
				"deployment.shared_cache: none to accept a separate cache per server")}
	default:
		return nil
	}
}

func customHandlerFinding(input *ReadinessInput) Finding {
	msg := "next.config sets its own cacheHandler, so NextDeploy cannot check that every server shares it."
	if input.SharedCache == config.SharedCacheRedis {
		msg = "next.config sets its own cacheHandler; Next uses it instead of NextDeploy's Redis handler " +
			"(deployment.shared_cache: redis has no effect). Make sure yours is shared by every server."
	}

	return warn(CodeCustomCacheHandler, msg,
		"remove cacheHandler from next.config to use NextDeploy's, or keep yours if it stores in a shared service")
}

func cacheReason(input *ReadinessInput) string {
	var reasons []string
	if input.ISRRoutes > 0 {
		reasons = append(reasons, fmt.Sprintf("%d ISR route(s)", input.ISRRoutes))
	}

	if input.DataCacheFile != "" {
		reasons = append(reasons, "revalidate or cache calls in "+input.DataCacheFile)
	}

	if input.UseCacheFile != "" {
		reasons = append(reasons, "\"use cache\" in "+input.UseCacheFile)
	}

	return strings.Join(reasons, ", ")
}

func checkRedisCache(input *ReadinessInput) []Finding {
	if input.OutputMode != "" && input.OutputMode != "standalone" {
		return []Finding{fail(CodeCacheNeedsStandalone,
			fmt.Sprintf("deployment.shared_cache: redis is wired into the standalone server.js, but this build's "+
				"output mode is %q, so each server keeps its own cache.", input.OutputMode),
			"set output: 'standalone' in next.config")}
	}

	return checkSharedSecret(input, &sharedSecret{
		key:         RedisURLEnv,
		missingCode: CodeRedisURLMissing,
		missingMsg:  "the shared cache handler there keeps its own cache instead.",
		missingFix:  "nextdeploy secrets set --all " + RedisURLEnv + "=redis://<private-ip>:6379",
		differsCode: CodeRedisURLDiffers,
		differsMsg:  "the servers would use different caches.",
		differsFix:  "nextdeploy secrets set --all " + RedisURLEnv + "=<one URL every server can reach>",
	})
}

// sharedSecret describes a secret that must be set, with one value, on
// every server.
type sharedSecret struct {
	key         string
	missingCode string
	missingMsg  string
	missingFix  string
	differsCode string
	differsMsg  string
	differsFix  string
}

// checkSharedSecret reports servers without the secret (an error), servers
// whose value differs (an error) and servers that could not be read (a
// warning). Before the secrets are read it reports nothing.
func checkSharedSecret(input *ReadinessInput, secret *sharedSecret) []Finding {
	if input.Secrets == nil {
		return nil
	}

	var out []Finding

	have, missing, unknown := splitBySecret(input, secret.key)
	if len(missing) > 0 {
		out = append(out, fail(secret.missingCode,
			fmt.Sprintf("%s is not set on %s; %s", secret.key, strings.Join(missing, ", "), secret.missingMsg),
			secret.missingFix))
	}

	if groups := digestGroups(input, have, secret.key); len(groups) > 1 {
		out = append(out, fail(secret.differsCode,
			fmt.Sprintf("%s has different values on different servers (%s): %s",
				secret.key, strings.Join(groups, " vs "), secret.differsMsg),
			secret.differsFix))
	}

	if len(unknown) > 0 {
		out = append(out, warn(CodeServerUnreadable,
			fmt.Sprintf("could not read the secrets on %s to check %s.", strings.Join(unknown, ", "), secret.key), ""))
	}

	return out
}

// splitBySecret sorts the servers into those that have key, those whose
// secrets were read and lack it, and those that could not be read.
func splitBySecret(input *ReadinessInput, key string) (have, missing, unknown []string) {
	for _, server := range input.Servers {
		secrets := input.Secrets[server]

		switch {
		case secrets == nil:
			unknown = append(unknown, server)
		case slices.Contains(secrets.Names, key):
			have = append(have, server)
		default:
			missing = append(missing, server)
		}
	}

	return have, missing, unknown
}

// digestGroups groups servers by the checksum of key's value ("web-01,
// web-02" vs "web-03"). It returns nil unless every server in have reported
// a checksum: an older daemon cannot be compared, which is not a mismatch.
func digestGroups(input *ReadinessInput, have []string, key string) []string {
	byDigest := map[string][]string{}

	var order []string

	for _, server := range have {
		digest := input.Secrets[server].Digests[key]
		if digest == "" {
			return nil
		}

		if _, seen := byDigest[digest]; !seen {
			order = append(order, digest)
		}

		byDigest[digest] = append(byDigest[digest], server)
	}

	groups := make([]string, 0, len(order))
	for _, digest := range order {
		groups = append(groups, strings.Join(byDigest[digest], ", "))
	}

	return groups
}

func checkActionsKey(input *ReadinessInput) []Finding {
	if !input.HasServerActions || input.Secrets == nil {
		return nil
	}

	have, missing, _ := splitBySecret(input, ActionsKeyEnv)
	if len(have) == 0 && len(missing) > 0 {
		return []Finding{warn(CodeActionsKeyNotPinned,
			"Server Actions use a key generated by this build (ship could not pin one; see the warning "+
				"before the build). Every server gets the same build, so this deploy is fine, but a form "+
				"opened before the next deploy fails after it.",
			fmt.Sprintf("nextdeploy secrets set --all %s=\"$(openssl rand -base64 32)\"", ActionsKeyEnv))}
	}

	// Servers with the variable use it; the others use the key built into
	// the release. Two keys: a form rendered by one server fails when it is
	// posted to another.
	return checkSharedSecret(input, &sharedSecret{
		key:         ActionsKeyEnv,
		missingCode: CodeActionsKeyPartial,
		missingMsg:  "those servers encrypt Server Action data with the build's own key and the others with yours.",
		missingFix:  fmt.Sprintf("nextdeploy secrets set --all %s=<the value the other servers have>", ActionsKeyEnv),
		differsCode: CodeActionsKeyDiffers,
		differsMsg:  "a form rendered by one server fails when it is posted to another.",
		differsFix:  fmt.Sprintf("nextdeploy secrets set --all %s=<one value>", ActionsKeyEnv),
	})
}

// checkTLS: with the domain's DNS pointing at several servers, each server's
// Caddy asks Let's Encrypt for the same certificate with an HTTP challenge,
// and the challenge request can land on a server that did not ask. Issuing
// and renewing then fail at random. A DNS-01 challenge does not depend on
// which server answers.
func checkTLS(input *ReadinessInput) []Finding {
	if input.Domain == "" || input.OriginCA {
		return nil
	}

	supported := strings.Join(caddy.SupportedDNSProviders(), ", ")

	if input.DNSProvider == "" {
		return []Finding{fail(CodeTLSNeedsDNS01,
			fmt.Sprintf("%s would be served by %d servers, and each one's Caddy gets its certificate with an "+
				"HTTP challenge that can land on another server, so issuing and renewing fail at random.",
				input.Domain, len(input.Servers)),
			fmt.Sprintf("use a DNS-01 challenge: set ssl_config.dns_provider (NextDeploy configures %s) and "+
				"`nextdeploy secrets set --all %s=<API token>` (see docs: VPS > Several servers), or point the "+
				"domain at one server only", supported, caddy.DNSTokenSecret))}
	}

	if !caddy.DNSProviderSupported(input.DNSProvider) {
		return []Finding{warn(CodeTLSDNS01Manual,
			fmt.Sprintf("ssl_config.dns_provider is %q, and NextDeploy configures Caddy's DNS-01 challenge for %s "+
				"only: each server's Caddy needs the %s DNS plugin and API token set up by hand, or certificates "+
				"for %s fail to renew.", input.DNSProvider, supported, input.DNSProvider, input.Domain),
			"")}
	}

	return checkDNSToken(input)
}

// checkDNSToken: with a supported provider, Caddy on each server reads the
// API token from the app's DNSTokenSecret. A server without it falls back to
// the HTTP challenge. Values may differ (one token per server is fine).
func checkDNSToken(input *ReadinessInput) []Finding {
	if input.Secrets == nil {
		return nil
	}

	_, missing, _ := splitBySecret(input, caddy.DNSTokenSecret)
	if len(missing) == 0 {
		return nil
	}

	return []Finding{fail(CodeDNSTokenMissing,
		fmt.Sprintf("ssl_config.dns_provider is %q, but %s have no %s secret, so their Caddy would fall back to "+
			"the HTTP challenge for %s.", input.DNSProvider, strings.Join(missing, ", "), caddy.DNSTokenSecret,
			input.Domain),
		fmt.Sprintf("nextdeploy secrets set --all %s=<a %s API token that can edit the zone's DNS records>",
			caddy.DNSTokenSecret, input.DNSProvider))}
}

// HasErrors reports whether any finding blocks the deploy.
func HasErrors(findings []Finding) bool {
	return slices.ContainsFunc(findings, func(f Finding) bool { return f.Level == LevelError })
}

// SortedFindings returns errors first, then warnings, each by code.
func SortedFindings(input []Finding) []Finding {
	out := slices.Clone(input)
	slices.SortStableFunc(out, func(first, second Finding) int {
		if first.Level != second.Level {
			if first.Level == LevelError {
				return -1
			}

			return 1
		}

		return strings.Compare(first.Code, second.Code)
	})

	return out
}

func fail(code, message, fix string) Finding {
	return Finding{Level: LevelError, Code: code, Message: message, Fix: fix}
}

func warn(code, message, fix string) Finding {
	return Finding{Level: LevelWarn, Code: code, Message: message, Fix: fix}
}

// ValidateActionsKey checks a NEXT_SERVER_ACTIONS_ENCRYPTION_KEY value the
// way Next uses it: base64 of a raw AES key of 16, 24 or 32 bytes. A bad
// value is accepted by the secret store and then breaks every Server Action
// on every server. The error never repeats the value.
func ValidateActionsKey(value string) error {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(value))
	if err != nil {
		return fmt.Errorf("%w: it must be base64; generate one with `openssl rand -base64 32`", ErrActionsKey)
	}

	// Next imports the decoded key as a raw AES-GCM key.
	switch len(raw) {
	case aes128KeyBytes, aes192KeyBytes, aes256KeyBytes:
		return nil
	default:
		return fmt.Errorf("%w: it decodes to %d bytes, and AES needs 16, 24 or 32; "+
			"generate one with `openssl rand -base64 32`", ErrActionsKey, len(raw))
	}
}
