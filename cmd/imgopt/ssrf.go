package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"time"
)

// SSRF protection for remote images, modeled on the daemon's image sidecar
// (daemon/internal/daemon/sidecar_image.go: dialPublicImageHost and
// isPublicImageIP). The allowlist check in ImageOptConfig.allows only sees the
// text of the host, so the real guarantee lives in dialPublic: it resolves the
// host itself, refuses if ANY address is non-public, and then connects to
// exactly the addresses it checked, so a DNS answer cannot change in between.

const (
	dialTimeout   = 5 * time.Second
	dialKeepAlive = 30 * time.Second
)

var (
	errInvalidAddress   = errors.New("invalid remote image address")
	errNoAddresses      = errors.New("remote image host resolved to no addresses")
	errNonPublicAddress = errors.New("remote image host resolves to a non-public address")
	errConnectFailed    = errors.New("connect to remote image host")
)

// dialFunc is http.Transport.DialContext.
type dialFunc func(ctx context.Context, network, address string) (net.Conn, error)

// ipResolver is the part of net.Resolver dialPublic needs.
type ipResolver interface {
	LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error)
}

// dialPublic is the production dialFunc: the system resolver and a bounded
// net.Dialer.
func dialPublic(ctx context.Context, network, address string) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: dialTimeout, KeepAlive: dialKeepAlive}

	return dialPublicVia(ctx, net.DefaultResolver, dialer.DialContext, network, address)
}

// dialPublicVia resolves address's host with resolver, refuses unless every
// answer is a public address, then dials the checked IPs in turn with dial.
func dialPublicVia(
	ctx context.Context, resolver ipResolver, dial dialFunc, network, address string,
) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errInvalidAddress, err)
	}

	ips, err := resolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("resolve remote image host %s: %w", host, err)
	}

	if len(ips) == 0 {
		return nil, fmt.Errorf("%w: %s", errNoAddresses, host)
	}

	for _, resolved := range ips {
		addr, ok := netip.AddrFromSlice(resolved.IP)
		if !ok || !isPublicIP(addr) {
			return nil, fmt.Errorf("%w: %s", errNonPublicAddress, host)
		}
	}

	var lastErr error

	for _, resolved := range ips {
		conn, dialErr := dial(ctx, network, net.JoinHostPort(resolved.IP.String(), port))
		if dialErr == nil {
			return conn, nil
		}

		lastErr = dialErr
	}

	return nil, fmt.Errorf("%w %s: %w", errConnectFailed, host, lastErr)
}

// isPublicIP reports whether imgopt may connect to addr. Only globally
// routable unicast addresses pass; every special-purpose range in the IANA
// registries that the netip predicates do not already cover is refused.
func isPublicIP(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsValid() || !addr.IsGlobalUnicast() || addr.IsPrivate() || addr.IsLoopback() ||
		addr.IsLinkLocalUnicast() || addr.IsUnspecified() || addr.IsMulticast() {
		return false
	}

	if addr.Is4() {
		return !inAnyPrefix(addr, reservedIPv4Prefixes())
	}

	if !netip.MustParsePrefix("2000::/3").Contains(addr) {
		return false
	}

	return !inAnyPrefix(addr, reservedIPv6Prefixes())
}

// reservedIPv4Prefixes lists IPv4 special-purpose ranges that are not public.
// 100.64.0.0/10 (carrier-grade NAT) holds Alibaba Cloud's metadata service.
func reservedIPv4Prefixes() []string {
	return []string{
		"0.0.0.0/8",
		"100.64.0.0/10",
		"192.0.0.0/24",
		"192.0.2.0/24",
		"192.88.99.0/24",
		"198.18.0.0/15",
		"198.51.100.0/24",
		"203.0.113.0/24",
		"240.0.0.0/4",
	}
}

// reservedIPv6Prefixes lists IPv6 special-purpose ranges inside 2000::/3.
func reservedIPv6Prefixes() []string {
	return []string{
		"2001::/23",
		"2001:db8::/32",
		"2002::/16",
		"3fff::/20",
	}
}

func inAnyPrefix(addr netip.Addr, prefixes []string) bool {
	for _, raw := range prefixes {
		if netip.MustParsePrefix(raw).Contains(addr) {
			return true
		}
	}

	return false
}

// isPrivateOrLocal is the early, textual check on a URL host (port allowed).
// It catches the obvious forms (localhost and its variants, literal private
// IPs with or without brackets) so they fail fast with a clear reason; names
// that only resolve to private addresses are caught later by dialPublic.
func isPrivateOrLocal(host string) bool {
	name := hostWithoutPort(host)
	name = strings.TrimSuffix(strings.ToLower(name), ".")

	if name == "localhost" || strings.HasSuffix(name, ".localhost") {
		return true
	}

	addr, err := netip.ParseAddr(name)
	if err != nil {
		return false
	}

	return !isPublicIP(addr)
}

// hostWithoutPort strips an optional port and IPv6 brackets from a URL host:
// "a.com:80" -> "a.com", "[::1]:80" -> "::1", "[::1]" -> "::1", "::1" -> "::1".
func hostWithoutPort(host string) string {
	split, _, err := net.SplitHostPort(host)
	if err == nil {
		return split
	}

	return strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
}
