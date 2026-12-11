package ingress

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"

	"github.com/cloudflare/cloudflare-go/v6"
	"github.com/cloudflare/cloudflare-go/v6/origin_ca_certificates"
	"github.com/cloudflare/cloudflare-go/v6/shared"
	"github.com/cloudflare/cloudflare-go/v6/ssl"
)

var (
	// ErrNoHostnames means there is nothing to put on the certificate.
	ErrNoHostnames = errors.New("no hostnames for the certificate")
	// ErrNoCertificate means Cloudflare answered without a PEM certificate.
	ErrNoCertificate = errors.New("origin CA returned no certificate")
)

// OriginCert is a certificate for the servers behind the load balancer and
// its private key, both PEM.
type OriginCert struct {
	CertPEM   string
	KeyPEM    string
	ExpiresOn string
}

// NewKeyAndCSR makes an ECDSA P-256 key and a CSR for hostnames. The key is
// generated here and never sent to Cloudflare; only the CSR is.
func NewKeyAndCSR(hostnames []string) (keyPEM, csrPEM string, err error) {
	if len(hostnames) == 0 {
		return "", "", ErrNoHostnames
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", "", fmt.Errorf("generate key: %w", err)
	}

	request := new(x509.CertificateRequest)
	request.Subject = pkix.Name{CommonName: hostnames[0]}
	request.DNSNames = hostnames

	der, err := x509.CreateCertificateRequest(rand.Reader, request, key)
	if err != nil {
		return "", "", fmt.Errorf("create CSR: %w", err)
	}

	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return "", "", fmt.Errorf("encode key: %w", err)
	}

	keyPEM = string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Headers: nil, Bytes: keyDER}))
	csrPEM = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Headers: nil, Bytes: der}))

	return keyPEM, csrPEM, nil
}

// CertHostnames is what the certificate covers: the app's hostname and the
// www/apex twin Caddy also serves (see caddy.GenerateCaddyfile).
func CertHostnames(domain string) []string {
	if root, ok := strings.CutPrefix(domain, "www."); ok {
		return []string{domain, root}
	}

	return []string{domain, "www." + domain}
}

// IssueOriginCert asks Cloudflare's Origin CA for a 15-year certificate.
// Cloudflare trusts it when the zone's SSL mode is Full (strict); browsers
// never see it, because they talk to Cloudflare, not to the servers.
func (c *Cloudflare) IssueOriginCert(ctx context.Context, hostnames []string) (*OriginCert, error) {
	keyPEM, csrPEM, err := NewKeyAndCSR(hostnames)
	if err != nil {
		return nil, err
	}

	res, err := c.client.OriginCACertificates.New(ctx, origin_ca_certificates.OriginCACertificateNewParams{
		Csr:               cloudflare.F(csrPEM),
		Hostnames:         cloudflare.F(hostnames),
		RequestType:       cloudflare.F(shared.CertificateRequestTypeOriginECC),
		RequestedValidity: cloudflare.F(ssl.RequestValidity5475),
	})
	if err != nil {
		return nil, fmt.Errorf("origin CA: %w", err)
	}

	if !strings.Contains(res.Certificate, "BEGIN CERTIFICATE") {
		return nil, ErrNoCertificate
	}

	return &OriginCert{CertPEM: res.Certificate, KeyPEM: keyPEM, ExpiresOn: res.ExpiresOn}, nil
}
