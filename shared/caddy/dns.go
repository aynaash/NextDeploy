package caddy

import (
	"fmt"
	"slices"
	"strings"
)

// DNS-01 certificates for an app served by several servers.
//
// With the domain's DNS pointing at several servers, each server's Caddy asks
// Let's Encrypt for the same certificate with an HTTP challenge, and the
// challenge request can land on a server that did not ask. A DNS-01 challenge
// proves control of the domain through a TXT record instead, so it does not
// matter which server answers. Caddy needs its DNS provider's module (prepare
// installs it) and an API token.
//
// The token is the app's DNSTokenSecret secret. The daemon keeps it out of the
// app's environment and writes it to DNSTokenDir/<app>.token, root:caddy 0640, which
// the site block reads with a {file.*} placeholder. The Caddyfile on disk never
// holds the token itself.

const (
	// DNSTokenSecret is the app secret holding the DNS provider's API token.
	DNSTokenSecret = "NEXTDEPLOY_DNS_API_TOKEN" //nolint:gosec // G101: the secret's name, not a credential.
	// DNSTokenDir holds one token file per app.
	DNSTokenDir = "/etc/caddy/nextdeploy-dns" //nolint:gosec // G101: a directory path, not a credential.
)

// dnsProvider is one ssl_config.dns_provider NextDeploy configures in Caddy.
type dnsProvider struct {
	// plugin is the Go package Caddy's download API builds in.
	plugin string
	// moduleID is what `caddy list-modules` prints for it.
	moduleID string
}

// dnsProviders are the providers with a Caddy module NextDeploy installs,
// by their ssl_config.dns_provider name.
func dnsProviders() map[string]dnsProvider {
	return map[string]dnsProvider{
		"cloudflare": {plugin: "github.com/caddy-dns/cloudflare", moduleID: "dns.providers.cloudflare"},
	}
}

// DNSProviderSupported reports whether NextDeploy configures DNS-01 for name.
func DNSProviderSupported(name string) bool {
	_, ok := dnsProviders()[normalizeProvider(name)]

	return ok
}

// SupportedDNSProviders lists the supported ssl_config.dns_provider values.
func SupportedDNSProviders() []string {
	names := make([]string, 0, len(dnsProviders()))
	for name := range dnsProviders() {
		names = append(names, name)
	}

	slices.Sort(names)

	return names
}

// DNSPlugins are the Go packages prepare asks Caddy's download API for, in a
// stable order.
func DNSPlugins() []string {
	plugins := make([]string, 0, len(dnsProviders()))
	for _, name := range SupportedDNSProviders() {
		plugins = append(plugins, dnsProviders()[name].plugin)
	}

	return plugins
}

// DNSModuleIDs are the module IDs `caddy list-modules` prints for them.
func DNSModuleIDs() []string {
	ids := make([]string, 0, len(dnsProviders()))
	for _, name := range SupportedDNSProviders() {
		ids = append(ids, dnsProviders()[name].moduleID)
	}

	return ids
}

func normalizeProvider(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

// tlsDNSBlock is the site block's tls directive for a DNS-01 challenge, or ""
// without a supported provider and a token file.
func tlsDNSBlock(provider, tokenFile string) string {
	if !DNSProviderSupported(provider) || tokenFile == "" {
		return ""
	}

	return fmt.Sprintf("\n\ttls {\n\t\tdns %s {file.%s}\n\t}", normalizeProvider(provider), tokenFile)
}
