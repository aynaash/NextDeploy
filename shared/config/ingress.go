package config

import (
	"errors"
	"fmt"
	"net/netip"
	"strings"
)

// IngressConfig is the `ingress:` block: what sits in front of the servers.
//
//	ingress:
//	  type: cloudflare_lb         # caddy (default) | cloudflare_lb | external
//	  health_path: /api/health    # what the load balancer probes on each server
//	  session_affinity: none      # cloudflare_lb: none or cookie
//	  drain_seconds: 10           # cloudflare_lb: ship --all waits this long after draining a server
//	  tls_challenge: origin_ca    # cloudflare_lb: http (default) or origin_ca
//	  zone_id: ...                # cloudflare_lb: optional, found from app.domain
//	  account_id: ...             # cloudflare_lb: or CLOUDFLARE_ACCOUNT_ID
//
//	ingress:
//	  type: external              # a provider load balancer (Hetzner, DigitalOcean, AWS ALB...)
//	  trusted_proxies: [10.0.0.0/16]
//	  proxy_protocol: false       # true when the load balancer sends the PROXY protocol
//
// With no block (or type: caddy) every server's Caddy is the front door, as
// on a single server.
type IngressConfig struct {
	// Type is IngressCaddy (the default), IngressCloudflareLB or IngressExternal.
	Type string `yaml:"type,omitempty"`
	// HealthPath is what the load balancer probes on every server. "/" when
	// unset.
	HealthPath string `yaml:"health_path,omitempty"`
	// SessionAffinity is "none" (the default) or "cookie" (cloudflare_lb).
	SessionAffinity string `yaml:"session_affinity,omitempty"`
	// DrainSeconds is how long `ship --all` waits after taking a server out
	// of the load balancer, for in-flight requests (cloudflare_lb). 10 when
	// unset.
	DrainSeconds int `yaml:"drain_seconds,omitempty"`
	// TLSChallenge is how each server gets its certificate: IngressTLSHTTP
	// (Caddy's own ACME certificate, the default) or IngressTLSOriginCA (one
	// Cloudflare Origin CA certificate on every server, cloudflare_lb).
	TLSChallenge string `yaml:"tls_challenge,omitempty"`
	// ZoneID and AccountID are the Cloudflare zone and account
	// (cloudflare_lb). The environment (CLOUDFLARE_ZONE_ID,
	// CLOUDFLARE_ACCOUNT_ID) wins over these. With no zone id at all the
	// zone is found from app.domain through the Cloudflare API.
	ZoneID    string `yaml:"zone_id,omitempty"`
	AccountID string `yaml:"account_id,omitempty"`
	// TrustedProxies are the load balancer's addresses (IPs or CIDRs) for
	// type external. Caddy takes the visitor IP from X-Forwarded-For only on
	// requests from them, the firewall admits 80/443 only from them, and
	// fail2ban never bans them.
	TrustedProxies []string `yaml:"trusted_proxies,omitempty"`
	// ProxyProtocol says the external load balancer sends the PROXY protocol
	// header, so Caddy reads the visitor IP from it instead of a header.
	ProxyProtocol bool `yaml:"proxy_protocol,omitempty"`
}

// Ingress types.
const (
	// IngressCaddy is the default: DNS points at the servers and each
	// server's Caddy terminates TLS.
	IngressCaddy = "caddy"
	// IngressCloudflareLB is Cloudflare Load Balancing in front of the
	// servers, managed by `nextdeploy ingress apply`.
	IngressCloudflareLB = "cloudflare_lb"
	// IngressExternal is a load balancer NextDeploy does not manage, from the
	// server provider (Hetzner, DigitalOcean, AWS ALB...).
	IngressExternal = "external"
)

// TLS challenges.
const (
	// IngressTLSHTTP is Caddy's own ACME certificate per server (HTTP-01).
	IngressTLSHTTP = "http"
	// IngressTLSOriginCA is one Cloudflare Origin CA certificate, installed on
	// every server by `nextdeploy ingress apply`.
	IngressTLSOriginCA = "origin_ca"
)

// Session affinity values (cloudflare_lb).
const (
	IngressAffinityNone   = "none"
	IngressAffinityCookie = "cookie"
)

const (
	// defaultDrainSeconds is drain_seconds when unset.
	defaultDrainSeconds = 10
	// maxDrainSeconds bounds drain_seconds: ten minutes per server is
	// already longer than any request should take.
	maxDrainSeconds = 600
	// defaultHealthPath is health_path when unset.
	defaultHealthPath = "/"
)

// ErrInvalidIngress marks an ingress: block that fails ValidateIngress.
var ErrInvalidIngress = errors.New("invalid ingress config")

// ValidateIngress checks the ingress: block against the rest of the config.
// A nil block is valid and means type caddy.
func ValidateIngress(cfg *NextDeployConfig) error {
	ingress := cfg.Ingress
	if ingress == nil {
		return nil
	}

	switch ingress.Type {
	case "", IngressCaddy:
		return validateCaddyIngress(ingress)
	case IngressCloudflareLB:
		return validateCloudflareLB(ingress, &cfg.App)
	case IngressExternal:
		return validateExternalIngress(ingress, &cfg.App)
	default:
		return newConfigError(ErrInvalidIngress, "ingress.type must be %q, %q or %q (got %q)",
			IngressCaddy, IngressCloudflareLB, IngressExternal, ingress.Type)
	}
}

// validateCaddyIngress refuses keys that only mean something with a load
// balancer, so a forgotten `type:` is not silently ignored.
func validateCaddyIngress(ingress *IngressConfig) error {
	if key := cloudflareLBKey(ingress); key != "" {
		return newConfigError(ErrInvalidIngress, "ingress.%s needs ingress.type: %s", key, IngressCloudflareLB)
	}

	if key := externalKey(ingress); key != "" {
		return newConfigError(ErrInvalidIngress, "ingress.%s needs ingress.type: %s", key, IngressExternal)
	}

	if ingress.HealthPath != "" {
		return newConfigError(ErrInvalidIngress, "ingress.health_path needs ingress.type: %s or %s",
			IngressCloudflareLB, IngressExternal)
	}

	return nil
}

// cloudflareLBKey is the first cloudflare_lb-only key that is set, or "".
func cloudflareLBKey(ingress *IngressConfig) string {
	switch {
	case ingress.SessionAffinity != "":
		return "session_affinity"
	case ingress.DrainSeconds != 0:
		return "drain_seconds"
	case ingress.TLSChallenge != "":
		return "tls_challenge"
	case ingress.ZoneID != "":
		return "zone_id"
	case ingress.AccountID != "":
		return "account_id"
	default:
		return ""
	}
}

// externalKey is the first external-only key that is set, or "".
func externalKey(ingress *IngressConfig) string {
	switch {
	case len(ingress.TrustedProxies) > 0:
		return "trusted_proxies"
	case ingress.ProxyProtocol:
		return "proxy_protocol"
	default:
		return ""
	}
}

// validateCloudflareLB checks type cloudflare_lb. The load balancer is
// created for app.domain and is always proxied, so every request reaches the
// servers from Cloudflare: app.behind_cloudflare must say so, or Caddy would
// take Cloudflare's address for the visitor's and fail2ban would ban it.
func validateCloudflareLB(ingress *IngressConfig, app *AppConfig) error {
	if key := externalKey(ingress); key != "" {
		return newConfigError(ErrInvalidIngress, "ingress.%s is for ingress.type: %s; behind %s the proxies "+
			"are Cloudflare's, which app.behind_cloudflare already trusts", key, IngressExternal, IngressCloudflareLB)
	}

	if strings.TrimSpace(app.Domain.Name) == "" {
		return newConfigError(ErrInvalidIngress,
			"ingress.type %s needs app.domain: the load balancer is created for that hostname", IngressCloudflareLB)
	}

	if !app.BehindCloudflare {
		return newConfigError(ErrInvalidIngress, "ingress.type %s needs app.behind_cloudflare: true: the load "+
			"balancer is proxied, so every request reaches the servers from Cloudflare", IngressCloudflareLB)
	}

	return validateLBSettings(ingress)
}

// validateLBSettings checks the load balancer's own settings.
func validateLBSettings(ingress *IngressConfig) error {
	err := validateIngressHealthPath(ingress.HealthPath)
	if err != nil {
		return err
	}

	switch ingress.SessionAffinity {
	case "", IngressAffinityNone, IngressAffinityCookie:
	default:
		return newConfigError(ErrInvalidIngress, "ingress.session_affinity must be %q or %q (got %q)",
			IngressAffinityNone, IngressAffinityCookie, ingress.SessionAffinity)
	}

	if ingress.DrainSeconds < 0 || ingress.DrainSeconds > maxDrainSeconds {
		return newConfigError(ErrInvalidIngress, "ingress.drain_seconds must be between 0 and %d (got %d)",
			maxDrainSeconds, ingress.DrainSeconds)
	}

	switch ingress.TLSChallenge {
	case "", IngressTLSHTTP, IngressTLSOriginCA:
		return nil
	default:
		return newConfigError(ErrInvalidIngress, "ingress.tls_challenge must be %q or %q (got %q)",
			IngressTLSHTTP, IngressTLSOriginCA, ingress.TLSChallenge)
	}
}

// validateExternalIngress checks type external. trusted_proxies is required:
// without it Caddy sees the load balancer as the visitor, and fail2ban would
// ban the load balancer and lock every visitor out.
func validateExternalIngress(ingress *IngressConfig, app *AppConfig) error {
	if key := cloudflareLBKey(ingress); key != "" {
		return newConfigError(ErrInvalidIngress, "ingress.%s is for ingress.type: %s", key, IngressCloudflareLB)
	}

	if app.BehindCloudflare {
		return newConfigError(ErrInvalidIngress, "ingress.type %s cannot be combined with app.behind_cloudflare: "+
			"Caddy would have to trust visitor-IP headers from two kinds of proxy, and the load balancer passes "+
			"on any CF-Connecting-IP a visitor sends", IngressExternal)
	}

	if len(ingress.TrustedProxies) == 0 {
		return newConfigError(ErrInvalidIngress, "ingress.type %s needs ingress.trusted_proxies: the load "+
			"balancer's addresses (CIDRs). Without them every request seems to come from the load balancer, "+
			"and fail2ban would ban it", IngressExternal)
	}

	for _, entry := range ingress.TrustedProxies {
		err := validateTrustedProxy(entry)
		if err != nil {
			return err
		}
	}

	return validateIngressHealthPath(ingress.HealthPath)
}

// validateTrustedProxy accepts an IP or a CIDR. A range that covers a whole
// address family would trust every visitor's X-Forwarded-For.
func validateTrustedProxy(entry string) error {
	prefix, err := ParseTrustedProxy(entry)
	if err != nil {
		return newConfigError(ErrInvalidIngress, "ingress.trusted_proxies: %q is not an IP or CIDR", entry)
	}

	if prefix.Bits() == 0 {
		return newConfigError(ErrInvalidIngress, "ingress.trusted_proxies: %q trusts every address, so any "+
			"visitor could set their own IP; list the load balancer's addresses only", entry)
	}

	return nil
}

// ParseTrustedProxy parses an IP or CIDR from ingress.trusted_proxies. An IP
// is the single-address prefix.
func ParseTrustedProxy(entry string) (netip.Prefix, error) {
	entry = strings.TrimSpace(entry)
	if strings.Contains(entry, "/") {
		prefix, err := netip.ParsePrefix(entry)
		if err != nil {
			return netip.Prefix{}, fmt.Errorf("parse CIDR: %w", err)
		}

		return prefix.Masked(), nil
	}

	addr, err := netip.ParseAddr(entry)
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("parse IP: %w", err)
	}

	return netip.PrefixFrom(addr, addr.BitLen()), nil
}

// FormatTrustedProxy is the canonical form of a trusted proxy: the bare
// address for a single host (ufw and firewalld print a /32 or /128 that
// way, so the firewall's rules compare equal), the CIDR otherwise.
func FormatTrustedProxy(prefix netip.Prefix) string {
	if prefix.IsSingleIP() {
		return prefix.Addr().String()
	}

	return prefix.String()
}

// validateIngressHealthPath applies deployment.health_path's rules to the
// path the load balancer's monitor probes.
func validateIngressHealthPath(healthPath string) error {
	if healthPath == "" {
		return nil
	}

	why := healthPathProblem(healthPath)
	if why == "" {
		return nil
	}

	return newConfigError(ErrInvalidIngress,
		"ingress.health_path %s (got %q); use a path like /api/health", why, healthPath)
}

// LoadBalanced reports whether the config asks for a Cloudflare load
// balancer that NextDeploy manages. It is safe on a nil block.
func (in *IngressConfig) LoadBalanced() bool {
	return in != nil && in.Type == IngressCloudflareLB
}

// External reports whether a provider load balancer sits in front of the
// servers. It is safe on a nil block.
func (in *IngressConfig) External() bool {
	return in != nil && in.Type == IngressExternal
}

// OriginCA reports whether every server gets one Cloudflare Origin CA
// certificate. It is safe on a nil block.
func (in *IngressConfig) OriginCA() bool {
	return in.LoadBalanced() && in.TLSChallenge == IngressTLSOriginCA
}

// Health returns health_path, "/" when unset. It is safe on a nil block.
func (in *IngressConfig) Health() string {
	if in == nil || in.HealthPath == "" {
		return defaultHealthPath
	}

	return in.HealthPath
}

// Drain returns drain_seconds, 10 when unset. It is safe on a nil block.
func (in *IngressConfig) Drain() int {
	if in == nil || in.DrainSeconds == 0 {
		return defaultDrainSeconds
	}

	return in.DrainSeconds
}

// Affinity returns session_affinity, "none" when unset. It is safe on a nil
// block.
func (in *IngressConfig) Affinity() string {
	if in == nil || in.SessionAffinity == "" {
		return IngressAffinityNone
	}

	return in.SessionAffinity
}

// Proxies returns trusted_proxies in canonical form (FormatTrustedProxy)
// for type external, nil otherwise. ValidateIngress has already refused an entry that does not
// parse; such an entry is dropped here rather than trusted.
func (in *IngressConfig) Proxies() []string {
	if !in.External() {
		return nil
	}

	out := make([]string, 0, len(in.TrustedProxies))

	for _, entry := range in.TrustedProxies {
		prefix, err := ParseTrustedProxy(entry)
		if err == nil {
			out = append(out, FormatTrustedProxy(prefix))
		}
	}

	return out
}
