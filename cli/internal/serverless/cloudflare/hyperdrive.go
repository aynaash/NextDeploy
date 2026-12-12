package cloudflare

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"

	"golang.org/x/crypto/argon2"

	"github.com/aynaash/nextdeploy/v3/cli/internal/serverless/core"
	"github.com/aynaash/nextdeploy/v3/shared/config"
	"github.com/aynaash/nextdeploy/v3/shared/sensitive"

	"github.com/cloudflare/cloudflare-go/v6"
	"github.com/cloudflare/cloudflare-go/v6/hyperdrive"
)

const (
	hyperdriveSchemePostgres      = "postgres"
	hyperdriveSchemePostgresql    = "postgresql"
	hyperdriveSchemeMySQL         = "mysql"
	hyperdriveDefaultPostgresPort = 5432
	hyperdriveDefaultMySQLPort    = 3306
)

// Sentinel errors for Hyperdrive origin problems. Each is wrapped with the
// resource name, so the final message reads `hyperdrive "<name>": <detail>`.
var (
	errHyperdriveAccessCredsIncomplete = errors.New(
		"both access_client_id_env and access_client_secret_env must be non-empty when configured")
	errHyperdriveOriginEnvEmpty = errors.New("is empty")
	errHyperdriveOriginRequired = errors.New("origin or origin_env is required")
	errHyperdriveOriginInvalid  = errors.New("parse origin: not a valid URL " +
		"(percent-encode special characters in the user and password, e.g. % as %25, @ as %40)")
	errHyperdriveUnsupportedScheme = errors.New("unsupported scheme")
	errHyperdriveOriginMissingHost = errors.New("origin missing host")
	errHyperdriveBadPort           = errors.New("bad port")
	errHyperdriveMissingUserPass   = errors.New("origin must include user:password")
	errHyperdriveMissingDatabase   = errors.New("origin must include database name in path")
)

// ensureHyperdriveWithHash creates or updates the Hyperdrive config named by
// decl and returns its ID together with the config fingerprint that plan uses
// to detect drift.
func (p *CloudflareProvider) ensureHyperdriveWithHash(
	ctx context.Context, cfg *config.NextDeployConfig, decl *config.CFHyperdriveResource,
) (id, cfgHash string, err error) {
	parsed, err := resolveHyperdriveOriginWithConfig(ctx, decl, cfg)
	if err != nil {
		return "", "", err
	}

	sensitive.RegisterCredential(parsed.password)

	body := hyperdrive.HyperdriveParam{Name: cloudflare.F(decl.Name)}

	access, err := setHyperdriveOrigin(ctx, &body, decl, cfg, &parsed)
	if err != nil {
		return "", "", err
	}

	if decl.Caching != nil {
		body.Caching = cloudflare.F[hyperdrive.HyperdriveCachingUnionParam](hyperdriveCachingParam(decl.Caching))
	}

	existingID, err := p.findHyperdriveID(ctx, decl.Name)
	if err != nil {
		return "", "", fmt.Errorf("list hyperdrive configs: %w", err)
	}

	cfgHash = hashHyperdriveConfig(&parsed, &access, decl.Caching)

	if existingID != "" {
		id, err = p.updateHyperdriveConfig(ctx, existingID, decl.Name, &body)
	} else {
		id, err = p.createHyperdriveConfig(ctx, decl.Name, &body)
	}

	if err != nil {
		return "", "", err
	}

	return id, cfgHash, nil
}

// updateHyperdriveConfig replaces the existing config existingID with body.
func (p *CloudflareProvider) updateHyperdriveConfig(
	ctx context.Context, existingID, name string, body *hyperdrive.HyperdriveParam,
) (string, error) {
	updated, err := p.cf.Hyperdrive.Configs.Update(ctx, existingID, hyperdrive.ConfigUpdateParams{
		AccountID:  cloudflare.F(p.accountID),
		Hyperdrive: *body,
	})
	if err != nil {
		return "", fmt.Errorf("update hyperdrive %q: %w", name, err)
	}

	p.log.Info("Hyperdrive config updated: %s (id=%s)", name, updated.ID)

	return updated.ID, nil
}

// createHyperdriveConfig creates a new config from body and records that this
// run created it (so teardown knows it is owned, not adopted).
func (p *CloudflareProvider) createHyperdriveConfig(
	ctx context.Context, name string, body *hyperdrive.HyperdriveParam,
) (string, error) {
	created, err := p.cf.Hyperdrive.Configs.New(ctx, hyperdrive.ConfigNewParams{
		AccountID:  cloudflare.F(p.accountID),
		Hyperdrive: *body,
	})
	if err != nil {
		return "", fmt.Errorf("create hyperdrive %q: %w", name, err)
	}

	p.markCreated(cfResourceKindHyperdrive, name)
	p.log.Info("Hyperdrive config created: %s (id=%s)", name, created.ID)

	return created.ID, nil
}

// setHyperdriveOrigin sets body.Origin to a Cloudflare Access-protected tunnel
// origin when Access credentials are configured, or a public database
// otherwise. It returns the Access credentials (empty for public origins)
// because they feed the config hash.
func setHyperdriveOrigin(
	ctx context.Context, body *hyperdrive.HyperdriveParam, decl *config.CFHyperdriveResource,
	cfg *config.NextDeployConfig, parsed *hyperdriveOrigin,
) (hyperdriveAccess, error) {
	if decl.AccessClientIDEnv == "" && decl.AccessClientSecretEnv == "" {
		body.Origin = cloudflare.F[hyperdrive.HyperdriveOriginUnionParam](hyperdrive.HyperdriveOriginPublicDatabaseParam{
			Database: cloudflare.F(parsed.database),
			Host:     cloudflare.F(parsed.host),
			Password: cloudflare.F(parsed.password),
			Port:     cloudflare.F(int64(parsed.port)),
			Scheme:   cloudflare.F(hyperdrive.HyperdriveOriginPublicDatabaseScheme(parsed.scheme)),
			User:     cloudflare.F(parsed.user),
		})

		return hyperdriveAccess{clientID: "", clientSecret: ""}, nil
	}

	clientID := resolveSecretOrEnv(ctx, decl.AccessClientIDEnv, cfg)

	clientSecret := resolveSecretOrEnv(ctx, decl.AccessClientSecretEnv, cfg)
	if clientID == "" || clientSecret == "" {
		return hyperdriveAccess{clientID: "", clientSecret: ""},
			fmt.Errorf("hyperdrive %q: %w", decl.Name, errHyperdriveAccessCredsIncomplete)
	}

	sensitive.Register(clientID, clientSecret)

	scheme := hyperdrive.HyperdriveOriginAccessProtectedDatabaseBehindCloudflareTunnelScheme(parsed.scheme)
	body.Origin = cloudflare.F[hyperdrive.HyperdriveOriginUnionParam](
		hyperdrive.HyperdriveOriginAccessProtectedDatabaseBehindCloudflareTunnelParam{
			AccessClientID:     cloudflare.F(clientID),
			AccessClientSecret: cloudflare.F(clientSecret),
			Database:           cloudflare.F(parsed.database),
			Host:               cloudflare.F(parsed.host),
			Password:           cloudflare.F(parsed.password),
			Scheme:             cloudflare.F(scheme),
			User:               cloudflare.F(parsed.user),
		})

	return hyperdriveAccess{clientID: clientID, clientSecret: clientSecret}, nil
}

// hyperdriveAccess is a Cloudflare Access service token for a tunnel origin.
type hyperdriveAccess struct {
	clientID     string
	clientSecret string
}

// hyperdriveCachingParam converts the declared caching block. Zero MaxAge and
// StaleWhileRevalidate are left unset so Cloudflare keeps its defaults.
func hyperdriveCachingParam(
	caching *config.CFHyperdriveCaching,
) hyperdrive.HyperdriveCachingHyperdriveHyperdriveCachingEnabledParam {
	param := hyperdrive.HyperdriveCachingHyperdriveHyperdriveCachingEnabledParam{
		Disabled: cloudflare.F(caching.Disabled),
	}
	if caching.MaxAge > 0 {
		param.MaxAge = cloudflare.F(int64(caching.MaxAge))
	}

	if caching.StaleWhileRevalidate > 0 {
		param.StaleWhileRevalidate = cloudflare.F(int64(caching.StaleWhileRevalidate))
	}

	return param
}

// resolveSecretOrEnv returns the trimmed value of envName from the process
// environment, falling back to NextDeploy's local/managed secrets. It returns
// "" when envName is empty or the value is set nowhere.
func resolveSecretOrEnv(ctx context.Context, envName string, cfg *config.NextDeployConfig) string {
	if envName == "" {
		return ""
	}

	val := strings.TrimSpace(os.Getenv(envName))
	if val != "" {
		return val
	}

	if cfg == nil {
		cfg = new(config.NextDeployConfig)
	}

	localSecrets, err := core.LoadLocalSecrets(ctx, cfg)
	if err != nil {
		return ""
	}

	return strings.TrimSpace(localSecrets[envName])
}

// Hyperdrive fingerprints use argon2id. The fingerprint covers the database
// password and is stored in cfstate (synced to R2), so a fast hash like
// SHA-256 would let anyone holding the state brute-force the password
// offline. argon2id makes each guess cost hyperdriveHashMemoryKiB of memory.
const (
	hyperdriveHashPrefix    = "argon2id:"
	hyperdriveHashTime      = 1
	hyperdriveHashMemoryKiB = 64 * 1024
	hyperdriveHashThreads   = 4
	hyperdriveHashLen       = 32
)

// hashHyperdriveConfig fingerprints every field that, when changed, needs the
// remote config updated. It is deterministic so plan can compare it with the
// stored one. The non-secret origin fields salt it, so one precomputed table
// can't serve every NextDeploy user.
func hashHyperdriveConfig(
	origin *hyperdriveOrigin, access *hyperdriveAccess, caching *config.CFHyperdriveCaching,
) string {
	payload := fmt.Sprintf("%s|%s|%d|%s|%s|%s|%s",
		origin.scheme, origin.host, origin.port, origin.user, origin.password, origin.database, access.clientID)

	// Appended only when set, so a public origin keeps the hash it had
	// before the secret was covered and plan shows no spurious update.
	if access.clientSecret != "" {
		payload += "|" + access.clientSecret
	}

	if caching != nil {
		payload += fmt.Sprintf("|%v|%d|%d", caching.Disabled, caching.MaxAge, caching.StaleWhileRevalidate)
	}

	salt := fmt.Sprintf("nextdeploy-hyperdrive-v1|%s|%s|%d|%s|%s",
		origin.scheme, origin.host, origin.port, origin.user, origin.database)

	sum := argon2.IDKey([]byte(payload), []byte(salt),
		hyperdriveHashTime, hyperdriveHashMemoryKiB, hyperdriveHashThreads, hyperdriveHashLen)

	return hyperdriveHashPrefix + hex.EncodeToString(sum)
}

// computeHyperdriveConfigHash returns the fingerprint plan compares against the
// one stored in cfstate.
func (*CloudflareProvider) computeHyperdriveConfigHash(
	ctx context.Context, cfg *config.NextDeployConfig, decl *config.CFHyperdriveResource,
) (string, error) {
	parsed, err := resolveHyperdriveOriginWithConfig(ctx, decl, cfg)
	if err != nil {
		return "", err
	}

	access := hyperdriveAccess{
		clientID:     resolveSecretOrEnv(ctx, decl.AccessClientIDEnv, cfg),
		clientSecret: resolveSecretOrEnv(ctx, decl.AccessClientSecretEnv, cfg),
	}

	return hashHyperdriveConfig(&parsed, &access, decl.Caching), nil
}

// lookupStoredConfigHash returns the ConfigHash recorded for kind:name in the
// encrypted state manifest, or "" when there is no readable record.
func (p *CloudflareProvider) lookupStoredConfigHash(kind, name string) string {
	if p.apiToken == "" {
		return ""
	}

	keys, err := p.cfStateKeys()
	if err != nil {
		return ""
	}

	manifest, err := p.loadResourceManifest(p.cfStatePath(), keys)
	if err != nil {
		return ""
	}

	rec, ok := manifest.Get(kind, name)
	if !ok {
		return ""
	}

	return rec.ConfigHash
}

// findHyperdriveID returns the UUID of the Hyperdrive config with the given
// name, or "" if none exists. Returns an error only on transport / non-404
// API failures (so callers don't mistake "not found" for a real error).
func (p *CloudflareProvider) findHyperdriveID(ctx context.Context, name string) (string, error) {
	iter := p.cf.Hyperdrive.Configs.ListAutoPaging(ctx, hyperdrive.ConfigListParams{
		AccountID: cloudflare.F(p.accountID),
	})

	return findIDInCFListPager(iter, func(item hyperdrive.Hyperdrive) (string, bool) {
		return item.ID, item.Name == name
	})
}

// hyperdriveOrigin holds the parsed components of a Postgres/MySQL connection
// string. Kept unexported — only the Hyperdrive ensure/hash code consumes it.
type hyperdriveOrigin struct {
	scheme   string // "postgres" | "mysql".
	host     string
	port     int
	user     string
	password string
	database string
}

// resolveHyperdriveOriginWithConfig resolves decl.Origin or decl.OriginEnv,
// checking os.Getenv first and falling back to NextDeploy's local/managed
// secrets (.env, secrets.files, Doppler, .nextdeploy/.env) when unset.
// decl.Origin (literal) takes precedence over decl.OriginEnv (env var).
// Errors are descriptive — connection-string mistakes are the #1 user pain.
func resolveHyperdriveOriginWithConfig(
	ctx context.Context, decl *config.CFHyperdriveResource, cfg *config.NextDeployConfig,
) (hyperdriveOrigin, error) {
	raw, err := rawHyperdriveOrigin(ctx, decl, cfg)
	if err != nil {
		return hyperdriveOrigin{}, err
	}

	// The origin carries the database password. Register it for log redaction
	// before parsing, and never echo parser output: *url.Error embeds the whole
	// URL, and even its inner error quotes the offending escape (e.g. "%zz"),
	// which is part of the password.
	sensitive.Register(raw)

	return parseHyperdriveOrigin(decl.Name, raw)
}

// rawHyperdriveOrigin returns the trimmed connection string: the literal
// decl.Origin if set, else the value of decl.OriginEnv from the environment or
// local secrets.
func rawHyperdriveOrigin(
	ctx context.Context, decl *config.CFHyperdriveResource, cfg *config.NextDeployConfig,
) (string, error) {
	raw := strings.TrimSpace(decl.Origin)
	if raw != "" {
		return raw, nil
	}

	if decl.OriginEnv == "" {
		return "", fmt.Errorf("hyperdrive %q: %w", decl.Name, errHyperdriveOriginRequired)
	}

	raw = resolveSecretOrEnv(ctx, decl.OriginEnv, cfg)
	if raw == "" {
		return "", fmt.Errorf("hyperdrive %q: env var %s %w (export %s or run `nextdeploy secrets set %s <url>`)",
			decl.Name, decl.OriginEnv, errHyperdriveOriginEnvEmpty, decl.OriginEnv, decl.OriginEnv)
	}

	return raw, nil
}

// parseHyperdriveOrigin splits a postgres:// or mysql:// URL into the fields
// Hyperdrive needs, applying the scheme's default port.
func parseHyperdriveOrigin(name, raw string) (hyperdriveOrigin, error) {
	parsedURL, err := url.Parse(raw)
	if err != nil {
		// Deliberately drops err: it would echo the password (see caller).
		return hyperdriveOrigin{}, fmt.Errorf("hyperdrive %q: %w", name, errHyperdriveOriginInvalid)
	}

	scheme, ok := normalizeHyperdriveScheme(parsedURL.Scheme)
	if !ok {
		return hyperdriveOrigin{}, fmt.Errorf("hyperdrive %q: %w %q (want postgres/postgresql/mysql)",
			name, errHyperdriveUnsupportedScheme, parsedURL.Scheme)
	}

	host := parsedURL.Hostname()
	if host == "" {
		return hyperdriveOrigin{}, fmt.Errorf("hyperdrive %q: %w", name, errHyperdriveOriginMissingHost)
	}

	port, err := hyperdrivePort(scheme, parsedURL.Port())
	if err != nil {
		return hyperdriveOrigin{}, fmt.Errorf("hyperdrive %q: %w", name, err)
	}

	user := parsedURL.User.Username()

	password, _ := parsedURL.User.Password()
	if user == "" || password == "" {
		return hyperdriveOrigin{}, fmt.Errorf("hyperdrive %q: %w (got user=%q)", name, errHyperdriveMissingUserPass, user)
	}

	database := strings.TrimPrefix(parsedURL.Path, "/")
	if database == "" {
		return hyperdriveOrigin{}, fmt.Errorf("hyperdrive %q: %w", name, errHyperdriveMissingDatabase)
	}

	return hyperdriveOrigin{
		scheme:   scheme,
		host:     host,
		port:     port,
		user:     user,
		password: password,
		database: database,
	}, nil
}

// normalizeHyperdriveScheme maps a URL scheme to the one Hyperdrive expects
// ("postgresql" becomes "postgres") and reports whether it is supported.
func normalizeHyperdriveScheme(scheme string) (string, bool) {
	switch strings.ToLower(scheme) {
	case hyperdriveSchemePostgres, hyperdriveSchemePostgresql:
		return hyperdriveSchemePostgres, true
	case hyperdriveSchemeMySQL:
		// mysql kept as-is; CF accepts both.
		return hyperdriveSchemeMySQL, true
	default:
		return "", false
	}
}

// hyperdrivePort returns the explicit port from the URL, or the scheme's
// default when the URL has none.
func hyperdrivePort(scheme, portStr string) (int, error) {
	if portStr == "" {
		if scheme == hyperdriveSchemeMySQL {
			return hyperdriveDefaultMySQLPort, nil
		}

		return hyperdriveDefaultPostgresPort, nil
	}

	port, err := strconv.Atoi(portStr)
	if err != nil {
		return 0, fmt.Errorf("%w %q", errHyperdriveBadPort, portStr)
	}

	return port, nil
}
