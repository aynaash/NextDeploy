package cloudflare

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	awsv2 "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/cloudflare/cloudflare-go/v6"
	"github.com/cloudflare/cloudflare-go/v6/option"

	"github.com/aynaash/nextdeploy/v3/shared"
	"github.com/aynaash/nextdeploy/v3/shared/config"
	"github.com/aynaash/nextdeploy/v3/shared/credstore"
	"github.com/aynaash/nextdeploy/v3/shared/sensitive"
)

// Client tuning for the two Cloudflare SDK clients built in Initialize.
const (
	// cfMgmtRequestTimeout bounds small idempotent management calls.
	cfMgmtRequestTimeout = 30 * time.Second
	// cfMgmtMaxRetries lets transient 429/502/503 responses recover.
	cfMgmtMaxRetries = 3
	// cfUploadRequestTimeout bounds multi-MB script/version multipart uploads.
	cfUploadRequestTimeout = 15 * time.Minute
	// cfAccountIDLength is the length of a real Cloudflare account id (hex).
	cfAccountIDLength = 32
	// r2TempCredsTTLSeconds is how long minted R2 temp credentials live.
	r2TempCredsTTLSeconds = 3600
	// cfCredstoreProvider is the credstore entry the Cloudflare creds live under.
	cfCredstoreProvider = "cloudflare"
)

var (
	errCFProviderTokenMissing = errors.New("cloudflare API token not found (set CLOUDFLARE_API_TOKEN env, " +
		"run 'nextdeploy creds set --provider cloudflare', or set cloudprovider.access_key in nextdeploy.yml)")
	errCFAccountDiscoveryFailed = errors.New("cloudflare account ID not provided and auto-discovery failed")
	errCFTokenInvalid           = errors.New("cloudflare API token is invalid")
	errCFTokenInactive          = errors.New("cloudflare API token status")
	errCFNoAccountsVisible      = errors.New("no accounts visible to this token")
	errCFAmbiguousAccount       = errors.New("cannot pick one — set CLOUDFLARE_ACCOUNT_ID explicitly")
	errCFR2ParentKeyMissing     = errors.New("R2_PARENT_ACCESS_KEY_ID not set")
	errCFR2MintRejected         = errors.New("mint r2 temp creds: api returned success=false")
	errCFR2MintEmpty            = errors.New("mint r2 temp creds: empty creds in response")
)

// cloudflareCreds is the resolved bag returned by loadCloudflareCreds.
type cloudflareCreds struct {
	apiToken      string
	accountID     string
	r2AccessKey   string
	r2SecretKey   string
	r2ParentKeyID string // permanent R2 access key id used to mint short-lived temp creds.
}

// providerAPIErrorEntry is one entry of the standard Cloudflare `errors` array.
type providerAPIErrorEntry struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// providerTokenVerifyResult is the `result` of GET /user/tokens/verify.
type providerTokenVerifyResult struct {
	ID        string `json:"id"`
	Status    string `json:"status"`
	ExpiresOn string `json:"expires_on"`
}

// providerTokenVerifyResponse is the envelope of GET /user/tokens/verify.
type providerTokenVerifyResponse struct {
	Success bool                      `json:"success"`
	Result  providerTokenVerifyResult `json:"result"`
	Errors  []providerAPIErrorEntry   `json:"errors"`
}

// providerAccountEntry is one account listed by GET /accounts.
type providerAccountEntry struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// providerAccountsResponse is the envelope of GET /accounts.
type providerAccountsResponse struct {
	Success bool                   `json:"success"`
	Result  []providerAccountEntry `json:"result"`
}

// r2TempCreds is the body returned by /accounts/:id/r2/temp-access-credentials.
// CF wraps it in the standard {"success": bool, "result": {...}} envelope.
type r2TempCreds struct {
	AccessKeyID     string `json:"accessKeyId"`
	SecretAccessKey string `json:"secretAccessKey"`
	SessionToken    string `json:"sessionToken"`
}

// r2TempCredsResponse is the envelope of the temp-access-credentials call.
type r2TempCredsResponse struct {
	Success bool                    `json:"success"`
	Result  r2TempCreds             `json:"result"`
	Errors  []providerAPIErrorEntry `json:"errors"`
}

// providerSubdomainResult is the `result` of GET /accounts/:id/workers/subdomain.
type providerSubdomainResult struct {
	Subdomain string `json:"subdomain"`
}

// providerSubdomainResponse is the envelope of GET /accounts/:id/workers/subdomain.
type providerSubdomainResponse struct {
	Success bool                    `json:"success"`
	Result  providerSubdomainResult `json:"result"`
}

// loadCloudflareCreds resolves credentials in the documented precedence order
// (env → credstore → yaml). Yaml usage emits a single WARN per call so leaks
// via committed config get noticed.
func loadCloudflareCreds(cfg *config.NextDeployConfig, log *shared.Logger) cloudflareCreds {
	creds := cloudflareCreds{
		apiToken:      os.Getenv("CLOUDFLARE_API_TOKEN"),
		accountID:     os.Getenv("CLOUDFLARE_ACCOUNT_ID"),
		r2AccessKey:   os.Getenv("R2_ACCESS_KEY_ID"),
		r2SecretKey:   os.Getenv("R2_SECRET_ACCESS_KEY"),
		r2ParentKeyID: os.Getenv("R2_PARENT_ACCESS_KEY_ID"),
	}

	if !creds.complete() {
		stored, err := credstore.Load(cfCredstoreProvider)
		if err == nil {
			creds.fillMissing(stored)
		}
	}

	creds.fillFromYAML(cfg, log)

	return creds
}

// complete reports whether every credential field already has a value, in
// which case the credstore does not need to be consulted.
func (creds *cloudflareCreds) complete() bool {
	return creds.apiToken != "" && creds.accountID != "" && creds.r2AccessKey != "" &&
		creds.r2SecretKey != "" && creds.r2ParentKeyID != ""
}

// fillMissing copies credstore values into fields that are still empty.
func (creds *cloudflareCreds) fillMissing(stored map[string]string) {
	setIfEmptyCred(&creds.apiToken, stored["api_token"])
	setIfEmptyCred(&creds.accountID, stored["account_id"])
	setIfEmptyCred(&creds.r2AccessKey, stored["r2_access_key_id"])
	setIfEmptyCred(&creds.r2SecretKey, stored["r2_secret_key"])
	setIfEmptyCred(&creds.r2ParentKeyID, stored["r2_parent_access_key_id"])
}

// fillFromYAML applies the legacy plaintext nextdeploy.yml fallback and warns
// when the API token came from there.
func (creds *cloudflareCreds) fillFromYAML(cfg *config.NextDeployConfig, log *shared.Logger) {
	if cfg.CloudProvider == nil {
		return
	}

	usedYaml := false

	if creds.apiToken == "" && cfg.CloudProvider.AccessKey != "" {
		creds.apiToken = cfg.CloudProvider.AccessKey
		usedYaml = true
	}

	if creds.accountID == "" && cfg.CloudProvider.AccountID != "" {
		creds.accountID = cfg.CloudProvider.AccountID
	}

	if usedYaml {
		log.Warn("⚠️  Cloudflare API token loaded from nextdeploy.yml — committing this file leaks creds.")
		log.Warn("⚠️  Recommended: 'nextdeploy creds set --provider cloudflare' (encrypted, mode 0600).")
	}
}

// setIfEmptyCred sets *dst to value when *dst is empty.
func setIfEmptyCred(dst *string, value string) {
	if *dst == "" {
		*dst = value
	}
}

// newCloudflareClients splits Cloudflare SDK clients by workload profile:
//   - mgmt (management plane): 30s timeout with 3 retries so transient
//     429/502/503 responses on small idempotent calls (KV, D1, DNS, zones,
//     queues, token verify) recover automatically.
//   - upload (script/version multipart uploads): 15-minute timeout with
//     0 retries so multi-MB bundle uploads never silently duplicate work.
//
// On a dry-run provider both send through the read-only transport. extra
// is appended to both (tests point them at a fake API with it).
func (p *CloudflareProvider) newCloudflareClients(
	apiToken string, extra ...option.RequestOption,
) (mgmt, upload *cloudflare.Client) {
	mgmt = cloudflare.NewClient(p.sdkClientOptions(append([]option.RequestOption{
		option.WithAPIToken(apiToken),
		option.WithRequestTimeout(cfMgmtRequestTimeout),
		option.WithMaxRetries(cfMgmtMaxRetries),
	}, extra...)...)...)
	upload = cloudflare.NewClient(p.sdkClientOptions(append([]option.RequestOption{
		option.WithAPIToken(apiToken),
		option.WithRequestTimeout(cfUploadRequestTimeout),
		option.WithMaxRetries(0),
	}, extra...)...)...)

	return mgmt, upload
}

// resolveAccountID returns configured when it looks like a real account id,
// and otherwise auto-discovers the single account the token can see.
func (p *CloudflareProvider) resolveAccountID(ctx context.Context, configured string) (string, error) {
	if looksLikeCloudflareAccountID(configured) {
		return configured, nil
	}

	if configured != "" {
		p.log.Warn("Ignoring CLOUDFLARE_ACCOUNT_ID=%q — doesn't look like a real account id "+
			"(expect 32 hex chars). Will try auto-discovery.", configured)
	}

	discovered, err := p.discoverAccountID(ctx)
	if err != nil {
		return "", fmt.Errorf("%w: %w (set CLOUDFLARE_ACCOUNT_ID env or cloudprovider.account_id in nextdeploy.yml)",
			errCFAccountDiscoveryFailed, err)
	}

	p.log.Info("Auto-discovered account ID: %s", discovered)

	return discovered, nil
}

// verifyToken hits /user/tokens/verify and returns a clear error if the token
// is invalid or expired. The endpoint confirms the token is alive but does
// not enumerate scopes — scope failures will surface as 403s on the first
// API call that needs the missing permission. The error here lists the
// scopes a typical end-to-end deploy needs so users can sanity-check
// their token in the CF dashboard.
//
// The response also carries the token's `id`. Per Cloudflare's docs, that
// id is also the R2 S3-compat access-key-id half when the token's secret
// half is hashed via SHA-256. We stash the id on the provider so
// DeployStatic can derive R2 credentials from the API token alone — no
// separate R2 dashboard click required.
func (p *CloudflareProvider) verifyToken(ctx context.Context) error {
	var verify providerTokenVerifyResponse

	err := p.cf.Get(ctx, "/user/tokens/verify", nil, &verify)
	if err != nil {
		return fmt.Errorf("cloudflare token verification failed: %w\n\n%s", err, requiredScopesHint())
	}

	if !verify.Success {
		if len(verify.Errors) > 0 {
			return fmt.Errorf("%w: %s (code %d)\n\n%s",
				errCFTokenInvalid, verify.Errors[0].Message, verify.Errors[0].Code, requiredScopesHint())
		}

		return fmt.Errorf("%w\n\n%s", errCFTokenInvalid, requiredScopesHint())
	}

	if verify.Result.Status != "" && verify.Result.Status != "active" {
		return fmt.Errorf("%w is %q (need \"active\")", errCFTokenInactive, verify.Result.Status)
	}

	p.apiTokenID = verify.Result.ID

	return nil
}

// looksLikeCloudflareAccountID accepts what Cloudflare actually issues
// (32 lowercase hex characters) and rejects everything else, including
// the obvious placeholder strings that get pasted from sample configs:
// "YOUR_CLOUDFLARE_ACCOUNT_ID", "<account-id>", "REPLACE_ME", empty,
// dashboard URLs the user accidentally pasted, etc.
//
// Treating those as "no account id" lets the auto-discovery path kick
// in instead of letting them flow through to a 404 from /accounts/<bad>.
func looksLikeCloudflareAccountID(s string) bool {
	if len(s) != cfAccountIDLength {
		return false
	}

	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}

	return true
}

// deriveR2CredsFromAPIToken returns the (accessKeyId, secretAccessKey)
// pair that R2's S3 endpoint accepts for a given Cloudflare API token,
// without any extra dashboard step or API call.
//
// Per Cloudflare's R2 docs:
//
//	The Access Key ID corresponds to the API token's `id`,
//	and the Secret Access Key is the SHA-256 hash of the API token `value`.
//
// id is captured from /user/tokens/verify in verifyToken. value is the
// raw bearer string the user already exported as CLOUDFLARE_API_TOKEN.
//
// This is the zero-config path: a token with the right scopes
// (Workers R2 Storage: Edit) Just Works for both bucket management *and*
// object PUT, the same way an AWS IAM key handles both planes.
func deriveR2CredsFromAPIToken(tokenID, tokenValue string) (akid, secret string, ok bool) {
	if tokenID == "" || tokenValue == "" {
		return "", "", false
	}

	sum := sha256.Sum256([]byte(tokenValue))

	return tokenID, hex.EncodeToString(sum[:]), true
}

// requiredScopesHint lists the token permissions a full nextdeploy CF deploy
// uses. Surfaced in error messages so users know what to check when a deep
// API call fails 403.
func requiredScopesHint() string {
	return "Required token scopes (Account):\n" +
		"  • Workers Scripts: Edit\n" +
		"  • Workers Routes: Edit\n" +
		"  • Workers KV Storage: Edit (if using KV)\n" +
		"  • Workers R2 Storage: Edit\n" +
		"  • Workers Tail: Read\n" +
		"  • Account Settings: Read\n" +
		"  • D1: Edit (if using D1)\n" +
		"  • Hyperdrive: Edit (if using Hyperdrive)\n" +
		"  • Vectorize: Edit (if using Vectorize)\n" +
		"  • AI Gateway: Edit (if using AI Gateway)\n" +
		"Required token scopes (Zone, on each zone you deploy to):\n" +
		"  • Zone: Read\n" +
		"  • DNS: Edit\n" +
		"  • Cache Purge: Purge"
}

// discoverAccountID lists the accounts the API token can see. Returns the
// account ID if exactly one is visible. If multiple are visible, returns an
// error listing them so the user can pick one explicitly.
func (p *CloudflareProvider) discoverAccountID(ctx context.Context) (string, error) {
	var resp providerAccountsResponse

	err := p.cf.Get(ctx, "/accounts", nil, &resp)
	if err != nil {
		return "", fmt.Errorf("list accounts: %w", err)
	}

	if !resp.Success || len(resp.Result) == 0 {
		return "", errCFNoAccountsVisible
	}

	if len(resp.Result) == 1 {
		return resp.Result[0].ID, nil
	}

	names := make([]string, 0, len(resp.Result))
	for _, account := range resp.Result {
		names = append(names, fmt.Sprintf("  %s  (%s)", account.ID, account.Name))
	}

	return "", fmt.Errorf("token sees %d accounts, %w:\n%s",
		len(resp.Result), errCFAmbiguousAccount, strings.Join(names, "\n"))
}

// newR2S3Client builds an S3 client configured against the R2 S3-compatible
// endpoint. Returns nil if R2 credentials are not present; callers must check
// before issuing object PUTs.
//
// sessionToken is the third element of an STS-style triple, set when the
// (akid, secret) pair was minted via /r2/temp-access-credentials. Pass ""
// for permanent R2 access keys.
//
// UsePathStyle MUST be true for the default R2 endpoint. R2's TLS cert is
// a wildcard *.r2.cloudflarestorage.com that only matches one subdomain
// level, so virtual-hosted-style URLs (bucket.account.r2.cloudflarestorage.com)
// fail TLS handshake. Path-style (account.r2.cloudflarestorage.com/bucket/key)
// matches the cert and works. Custom-domain buckets can opt back into
// virtual-hosted later, but that's out of scope here.
func newR2S3Client(accountID, akid, secret, sessionToken string) *s3.Client {
	if akid == "" || secret == "" {
		return nil
	}

	endpoint := fmt.Sprintf("https://%s.r2.cloudflarestorage.com", accountID)

	// RequestChecksumCalculation and ResponseChecksumValidation must be set to
	// WhenRequired for Cloudflare R2: aws-sdk-go-v2/service/s3 v1.73+ defaults
	// to WhenSupported, which sends CRC32/aws-chunked trailing checksums on
	// PutObject that R2's S3-compatible endpoint rejects with 500 InternalError.
	return s3.New(s3.Options{
		Region:                     "auto",
		BaseEndpoint:               awsv2.String(endpoint),
		Credentials:                credentials.NewStaticCredentialsProvider(akid, secret, sessionToken),
		UsePathStyle:               true,
		RequestChecksumCalculation: awsv2.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: awsv2.ResponseChecksumValidationWhenRequired,
	})
}

// mintR2TempCreds asks Cloudflare for a short-lived R2 credential triple
// scoped to a single bucket. The returned creds are good for ttl seconds
// (clamped to [60, 36*3600] by the API; we ask for one hour).
//
// The endpoint is authenticated via the API token (Bearer) — the parent
// access key id is the *authority* for the temp creds, but the call itself
// rides the API token. So callers don't need the parent key's *secret*,
// only the id.
//
// permission is one of:
//
//	"object-read-only", "object-read-write",
//	"admin-read-only", "admin-read-write",
//	"admin-object-only-read-only", "admin-object-only-read-write".
//
// We use "object-read-write" — uploads but no bucket-level admin.
func (p *CloudflareProvider) mintR2TempCreds(ctx context.Context, bucket string) (r2TempCreds, error) {
	if p.r2ParentKeyID == "" {
		return r2TempCreds{}, errCFR2ParentKeyMissing
	}

	body := map[string]any{
		"bucket":            bucket,
		"parentAccessKeyId": p.r2ParentKeyID,
		"permission":        "object-read-write",
		"ttlSeconds":        r2TempCredsTTLSeconds,
	}

	var resp r2TempCredsResponse

	path := fmt.Sprintf("/accounts/%s/r2/temp-access-credentials", p.accountID)

	err := p.cf.Post(ctx, path, body, &resp)
	if err != nil {
		return r2TempCreds{}, fmt.Errorf("mint r2 temp creds: %w", err)
	}

	if !resp.Success {
		if len(resp.Errors) > 0 {
			return r2TempCreds{}, fmt.Errorf("%w (%s, code %d)",
				errCFR2MintRejected, resp.Errors[0].Message, resp.Errors[0].Code)
		}

		return r2TempCreds{}, errCFR2MintRejected
	}

	if resp.Result.AccessKeyID == "" || resp.Result.SecretAccessKey == "" {
		return r2TempCreds{}, errCFR2MintEmpty
	}

	sensitive.Register(resp.Result.AccessKeyID, resp.Result.SecretAccessKey, resp.Result.SessionToken)

	return resp.Result, nil
}

// uploadClient returns the long-timeout, no-retry client used for multipart
// script uploads, falling back to the management client when unset.
func (p *CloudflareProvider) uploadClient() *cloudflare.Client {
	if p.cfUpload != nil {
		return p.cfUpload
	}

	return p.cf
}

// resolveWorkersSubdomain queries GET /accounts/:id/workers/subdomain once per
// session so preview URLs use the real `https://<worker>.<subdomain>.workers.dev`
// hostname instead of the invalid `https://<worker>.workers.dev`.
func (p *CloudflareProvider) resolveWorkersSubdomain(ctx context.Context) string {
	if p.cf == nil || p.accountID == "" {
		return ""
	}

	var resp providerSubdomainResponse

	path := fmt.Sprintf("/accounts/%s/workers/subdomain", p.accountID)

	err := p.cf.Get(ctx, path, nil, &resp)
	if err == nil && resp.Success {
		return strings.TrimSpace(resp.Result.Subdomain)
	}

	return ""
}

// warnDeployCredentialSecrets names each secret about to be pushed whose
// value is this deploy's own Cloudflare credential. Values are compared in
// memory and never logged.
func (p *CloudflareProvider) warnDeployCredentialSecrets(secrets map[string]string) {
	for _, name := range p.deployCredentialSecrets(secrets) {
		p.log.Warn("Worker secret %s holds this deploy's Cloudflare credential, so the running app could "+
			"change your account. Keep the deploy token for deploys only (`nextdeploy creds set --provider "+
			"cloudflare`) and give the app its own narrower runtime token.", name)
	}
}

// deployCredentialSecrets returns, sorted, the names of the secrets whose
// value is the API token or R2 secret key this deploy authenticates with,
// whatever the secret is called.
func (p *CloudflareProvider) deployCredentialSecrets(secrets map[string]string) []string {
	var names []string

	for name, value := range secrets {
		if value != "" && (value == p.apiToken || value == p.r2SecretKey) {
			names = append(names, name)
		}
	}

	slices.Sort(names)

	return names
}
