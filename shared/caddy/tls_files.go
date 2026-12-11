package caddy

import "strings"

// WithTLSFiles makes the site block serve a certificate from disk instead of
// asking Let's Encrypt for one. Behind a load balancer every server must
// present the same certificate, and an ACME HTTP challenge can land on a
// server other than the one that asked; a Cloudflare Origin CA certificate
// installed on every server (`nextdeploy ingress apply`, ingress.tls_challenge:
// origin_ca) avoids both.
//
// It adds `tls <cert> <key>` as the first directive of the site block. A
// fragment that already has a tls directive, or no site block, is returned
// unchanged.
func WithTLSFiles(caddyfile, certPath, keyPath string) string {
	if certPath == "" || keyPath == "" || strings.Contains(caddyfile, "\n\ttls ") {
		return caddyfile
	}

	head, body, found := strings.Cut(caddyfile, "{\n")
	if !found {
		return caddyfile
	}

	return head + "{\n\ttls " + certPath + " " + keyPath + "\n" + body
}
