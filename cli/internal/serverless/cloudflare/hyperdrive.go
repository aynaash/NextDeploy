package cloudflare

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/aynaash/nextdeploy/cli/internal/serverless/core"
	"github.com/aynaash/nextdeploy/shared/config"
	"github.com/aynaash/nextdeploy/shared/sensitive"

	"github.com/cloudflare/cloudflare-go/v6"
	"github.com/cloudflare/cloudflare-go/v6/hyperdrive"
)

func (p *CloudflareProvider) ensureHyperdrive(ctx context.Context, cfg *config.NextDeployConfig, decl config.CFHyperdriveResource) (string, error) {
	id, _, err := p.ensureHyperdriveWithHash(ctx, cfg, decl)

	return id, err
}

func (p *CloudflareProvider) ensureHyperdriveWithHash(ctx context.Context, cfg *config.NextDeployConfig, decl config.CFHyperdriveResource) (string, string, error) {
	parsed, err := resolveHyperdriveOriginWithConfig(decl, cfg)
	if err != nil {
		return "", "", err
	}

	sensitive.Register(parsed.password)

	var (
		originUnion    hyperdrive.HyperdriveOriginUnionParam
		accessClientID string
	)

	if decl.AccessClientIDEnv != "" || decl.AccessClientSecretEnv != "" {
		cid := resolveSecretOrEnv(decl.AccessClientIDEnv, cfg)

		csec := resolveSecretOrEnv(decl.AccessClientSecretEnv, cfg)
		if cid == "" || csec == "" {
			return "", "", fmt.Errorf("hyperdrive %q: both access_client_id_env and access_client_secret_env must be non-empty when configured", decl.Name)
		}

		sensitive.Register(cid, csec)
		accessClientID = cid
		originUnion = hyperdrive.HyperdriveOriginAccessProtectedDatabaseBehindCloudflareTunnelParam{
			AccessClientID:     cloudflare.F(cid),
			AccessClientSecret: cloudflare.F(csec),
			Database:           cloudflare.F(parsed.database),
			Host:               cloudflare.F(parsed.host),
			Password:           cloudflare.F(parsed.password),
			Scheme:             cloudflare.F(hyperdrive.HyperdriveOriginAccessProtectedDatabaseBehindCloudflareTunnelScheme(parsed.scheme)),
			User:               cloudflare.F(parsed.user),
		}
	} else {
		originUnion = hyperdrive.HyperdriveOriginPublicDatabaseParam{
			Database: cloudflare.F(parsed.database),
			Host:     cloudflare.F(parsed.host),
			Password: cloudflare.F(parsed.password),
			Port:     cloudflare.F(int64(parsed.port)),
			Scheme:   cloudflare.F(hyperdrive.HyperdriveOriginPublicDatabaseScheme(parsed.scheme)),
			User:     cloudflare.F(parsed.user),
		}
	}

	// Find existing by name.
	existingID, err := p.findHyperdriveID(ctx, decl.Name)
	if err != nil {
		return "", "", fmt.Errorf("list hyperdrive configs: %w", err)
	}

	body := hyperdrive.HyperdriveParam{
		Name:   cloudflare.F(decl.Name),
		Origin: cloudflare.F[hyperdrive.HyperdriveOriginUnionParam](originUnion),
	}
	if decl.Caching != nil {
		cachingParam := hyperdrive.HyperdriveCachingHyperdriveHyperdriveCachingEnabledParam{
			Disabled: cloudflare.F(decl.Caching.Disabled),
		}
		if decl.Caching.MaxAge > 0 {
			cachingParam.MaxAge = cloudflare.F(int64(decl.Caching.MaxAge))
		}

		if decl.Caching.StaleWhileRevalidate > 0 {
			cachingParam.StaleWhileRevalidate = cloudflare.F(int64(decl.Caching.StaleWhileRevalidate))
		}

		body.Caching = cloudflare.F[hyperdrive.HyperdriveCachingUnionParam](cachingParam)
	}

	cfgHash := hashHyperdriveConfig(parsed, accessClientID, decl.Caching)

	if existingID != "" {
		updated, err := p.cf.Hyperdrive.Configs.Update(ctx, existingID, hyperdrive.ConfigUpdateParams{
			AccountID:  cloudflare.F(p.accountID),
			Hyperdrive: body,
		})
		if err != nil {
			return "", "", fmt.Errorf("update hyperdrive %q: %w", decl.Name, err)
		}

		p.log.Info("Hyperdrive config updated: %s (id=%s)", decl.Name, updated.ID)

		return updated.ID, cfgHash, nil
	}

	created, err := p.cf.Hyperdrive.Configs.New(ctx, hyperdrive.ConfigNewParams{
		AccountID:  cloudflare.F(p.accountID),
		Hyperdrive: body,
	})
	if err != nil {
		return "", "", fmt.Errorf("create hyperdrive %q: %w", decl.Name, err)
	}

	p.markCreated("hyperdrive", decl.Name)
	p.log.Info("Hyperdrive config created: %s (id=%s)", decl.Name, created.ID)

	return created.ID, cfgHash, nil
}

func resolveSecretOrEnv(envName string, cfg *config.NextDeployConfig) string {
	if envName == "" {
		return ""
	}

	if val := strings.TrimSpace(os.Getenv(envName)); val != "" {
		return val
	}

	if cfg == nil {
		cfg = &config.NextDeployConfig{}
	}

	if localSecrets, err := core.LoadLocalSecrets(cfg); err == nil {
		return strings.TrimSpace(localSecrets[envName])
	}

	return ""
}

func hashHyperdriveConfig(o hyperdriveOrigin, accessClientID string, caching *config.CFHyperdriveCaching) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s|%s|%d|%s|%s|%s|%s", o.scheme, o.host, o.port, o.user, o.password, o.database, accessClientID)

	if caching != nil {
		fmt.Fprintf(h, "|%v|%d|%d", caching.Disabled, caching.MaxAge, caching.StaleWhileRevalidate)
	}

	return hex.EncodeToString(h.Sum(nil))
}

func (p *CloudflareProvider) computeHyperdriveConfigHash(cfg *config.NextDeployConfig, decl config.CFHyperdriveResource) (string, error) {
	parsed, err := resolveHyperdriveOriginWithConfig(decl, cfg)
	if err != nil {
		return "", err
	}

	accessClientID := resolveSecretOrEnv(decl.AccessClientIDEnv, cfg)

	return hashHyperdriveConfig(parsed, accessClientID, decl.Caching), nil
}

func (p *CloudflareProvider) lookupStoredConfigHash(kind, name string) string {
	if p.apiToken == "" {
		return ""
	}

	key, err := p.cfStateEncryptionKey()
	if err != nil {
		return ""
	}

	manifest, err := p.loadResourceManifest(p.cfStatePath(), key)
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
	for iter.Next() {
		h := iter.Current()
		if h.Name == name {
			return h.ID, nil
		}
	}

	err := iter.Err()
	if err != nil {
		var apiErr *cloudflare.Error
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
			return "", nil
		}

		return "", err
	}

	return "", nil
}

// hyperdriveOrigin holds the parsed components of a Postgres/MySQL connection
// string. Kept unexported — only ensureHyperdrive consumes it.
type hyperdriveOrigin struct {
	scheme   string // "postgres" | "mysql".
	host     string
	port     int
	user     string
	password string
	database string
}

// resolveHyperdriveOrigin pulls the connection string out of decl and parses
// it. decl.Origin (literal) takes precedence over decl.OriginEnv (env var).
// Errors are descriptive — connection-string mistakes are the #1 user pain.
func resolveHyperdriveOrigin(decl config.CFHyperdriveResource) (hyperdriveOrigin, error) {
	return resolveHyperdriveOriginWithConfig(decl, nil)
}

// resolveHyperdriveOriginWithConfig resolves decl.Origin or decl.OriginEnv,
// checking os.Getenv first and falling back to NextDeploy's local/managed
// secrets (.env, secrets.files, Doppler, .nextdeploy/.env) when unset.
func resolveHyperdriveOriginWithConfig(decl config.CFHyperdriveResource, cfg *config.NextDeployConfig) (hyperdriveOrigin, error) {
	raw := strings.TrimSpace(decl.Origin)
	if raw == "" && decl.OriginEnv != "" {
		raw = strings.TrimSpace(os.Getenv(decl.OriginEnv))
		if raw == "" {
			if cfg == nil {
				cfg = &config.NextDeployConfig{}
			}

			if localSecrets, err := core.LoadLocalSecrets(cfg); err == nil {
				raw = strings.TrimSpace(localSecrets[decl.OriginEnv])
			}
		}

		if raw == "" {
			return hyperdriveOrigin{}, fmt.Errorf("hyperdrive %q: env var %s is empty (export %s or run `nextdeploy secrets set %s <url>`)", decl.Name, decl.OriginEnv, decl.OriginEnv, decl.OriginEnv)
		}
	}

	if raw == "" {
		return hyperdriveOrigin{}, fmt.Errorf("hyperdrive %q: origin or origin_env is required", decl.Name)
	}

	// The origin carries the database password. Register it for log redaction
	// before parsing, and never echo parser output: *url.Error embeds the whole
	// URL, and even its inner error quotes the offending escape (e.g. "%zz"),
	// which is part of the password.
	sensitive.Register(raw)

	u, err := url.Parse(raw)
	if err != nil {
		return hyperdriveOrigin{}, fmt.Errorf("hyperdrive %q: parse origin: not a valid URL "+
			"(percent-encode special characters in the user and password, e.g. %% as %%25, @ as %%40)", decl.Name)
	}

	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "postgres", "postgresql":
		scheme = "postgres"
	case "mysql":
		// mysql kept as-is; CF accepts both.
	default:
		return hyperdriveOrigin{}, fmt.Errorf("hyperdrive %q: unsupported scheme %q (want postgres/postgresql/mysql)", decl.Name, u.Scheme)
	}

	host := u.Hostname()
	if host == "" {
		return hyperdriveOrigin{}, fmt.Errorf("hyperdrive %q: origin missing host", decl.Name)
	}

	port := 5432
	if scheme == "mysql" {
		port = 3306
	}

	if ps := u.Port(); ps != "" {
		n, err := strconv.Atoi(ps)
		if err != nil {
			return hyperdriveOrigin{}, fmt.Errorf("hyperdrive %q: bad port %q", decl.Name, ps)
		}

		port = n
	}

	user := u.User.Username()

	password, _ := u.User.Password()
	if user == "" || password == "" {
		return hyperdriveOrigin{}, fmt.Errorf("hyperdrive %q: origin must include user:password (got user=%q)", decl.Name, user)
	}

	database := strings.TrimPrefix(u.Path, "/")
	if database == "" {
		return hyperdriveOrigin{}, fmt.Errorf("hyperdrive %q: origin must include database name in path", decl.Name)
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
