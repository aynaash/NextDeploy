package caddy

import "github.com/aynaash/nextdeploy/v2/shared/config"

// HSTSFromConfig maps app.hsts from nextdeploy.yml (nil means not set).
func HSTSFromConfig(cfg *config.HSTSConfig) HSTS {
	if cfg == nil {
		return HSTS{IncludeSubdomains: false, Preload: false}
	}

	return HSTS{IncludeSubdomains: cfg.IncludeSubdomains, Preload: cfg.Preload}
}

// ClientIPSourceFromConfig maps app.behind_cloudflare from nextdeploy.yml.
func ClientIPSourceFromConfig(safe *config.SafeConfig) ClientIPSource {
	if safe != nil && safe.BehindCloudflare {
		return ClientIPCloudflare
	}

	return ClientIPDirect
}
