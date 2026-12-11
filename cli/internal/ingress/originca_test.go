package ingress

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/cloudflare/cloudflare-go/v6/option"
)

func TestNewKeyAndCSR(t *testing.T) {
	key, csr, err := NewKeyAndCSR([]string{"shop.example.com", "www.shop.example.com"})
	if err != nil {
		t.Fatal(err)
	}

	block, _ := pem.Decode([]byte(csr))
	if block == nil {
		t.Fatal("CSR is not PEM")
	}

	req, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil || req.CheckSignature() != nil {
		t.Fatalf("CSR invalid: %v", err)
	}

	if !slices.Equal(req.DNSNames, []string{"shop.example.com", "www.shop.example.com"}) {
		t.Errorf("DNS names %v", req.DNSNames)
	}

	if !strings.Contains(key, "EC PRIVATE KEY") {
		t.Error("key not PEM")
	}

	_, _, err = NewKeyAndCSR(nil)
	if !errors.Is(err, ErrNoHostnames) {
		t.Errorf("no hostnames: %v", err)
	}
}

func TestCertHostnames(t *testing.T) {
	got := CertHostnames("www.shop.com")
	if !slices.Equal(got, []string{"www.shop.com", "shop.com"}) {
		t.Errorf("got %v", got)
	}

	got = CertHostnames("shop.com")
	if !slices.Equal(got, []string{"shop.com", "www.shop.com"}) {
		t.Errorf("got %v", got)
	}
}

// originCAServer is the Origin CA endpoint. It records the request body in
// body.
func originCAServer(t *testing.T, certificate string, body map[string]any) *httptest.Server {
	t.Helper()

	check := func(err error) {
		if err != nil {
			t.Errorf("fake origin CA: %v", err)
		}
	}

	return httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodPost || request.URL.Path != "/certificates" {
			t.Errorf("got %s %s", request.Method, request.URL.Path)
		}

		raw, err := io.ReadAll(request.Body)
		check(err)
		check(json.Unmarshal(raw, &body))

		writer.Header().Set("Content-Type", "application/json")

		result, err := json.Marshal(map[string]any{
			"id": "c1", "certificate": certificate, "expires_on": "2041-12-01 00:00:00 +0000 UTC",
			"hostnames": []string{"shop.example.com"}, "request_type": "origin-ecc", "csr": "x",
		})
		check(err)

		_, err = io.WriteString(writer, `{"success":true,"errors":[],"messages":[],"result":`+string(result)+`}`)
		check(err)
	}))
}

func TestIssueOriginCertSendsOnlyTheCSR(t *testing.T) {
	body := map[string]any{}

	srv := originCAServer(t, "-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n", body)
	defer srv.Close()

	api := NewCloudflare("t", "acc1", "zone1", option.WithBaseURL(srv.URL+"/"))

	cert, err := api.IssueOriginCert(context.Background(), []string{"shop.example.com", "www.shop.example.com"})
	if err != nil {
		t.Fatal(err)
	}

	if body["request_type"] != "origin-ecc" || body["requested_validity"] != float64(5475) {
		t.Errorf("request body %v", body)
	}

	csr, ok := body["csr"].(string)
	if !ok || !strings.Contains(csr, "CERTIFICATE REQUEST") {
		t.Error("CSR not sent")
	}

	raw, err := json.Marshal(body)
	if err != nil || strings.Contains(string(raw), "PRIVATE KEY") {
		t.Fatal("the private key must never be sent to Cloudflare")
	}

	if !strings.Contains(cert.KeyPEM, "PRIVATE KEY") || cert.ExpiresOn == "" {
		t.Errorf("cert %+v", cert)
	}
}

func TestIssueOriginCertRefusesAnEmptyAnswer(t *testing.T) {
	body := map[string]any{}

	srv := originCAServer(t, "", body)
	defer srv.Close()

	api := NewCloudflare("t", "acc1", "zone1", option.WithBaseURL(srv.URL+"/"))

	_, err := api.IssueOriginCert(context.Background(), []string{"shop.example.com"})
	if !errors.Is(err, ErrNoCertificate) {
		t.Fatalf("err = %v", err)
	}
}
