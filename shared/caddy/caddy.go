// Package caddy is the web server and reverse proxy configuration tool.
package caddy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

const (
	defaultAdminTimeout = 10 * time.Second
	configFilePerm      = 0o600

	formatJSON      = "json"
	formatCaddyfile = "caddyfile"

	headerContentType    = "Content-Type"
	contentTypeJSON      = "application/json"
	contentTypeCaddyfile = "text/caddyfile"
)

var (
	errUnexpectedStatus  = errors.New("unexpected status code")
	errUnsupportedFormat = errors.New("unsupported config format")
	errApplyFailed       = errors.New("failed to apply config")
	errValidateFailed    = errors.New("config validation failed")
	errPatchFailed       = errors.New("failed to patch config")
)

// Manager talks to a running Caddy through its admin API and reads and
// writes config files.
type Manager struct {
	adminAPI string
	client   *http.Client
}

// New returns a Manager for the Caddy admin API at adminAPI
// (e.g. http://localhost:2019).
func New(adminAPI string) *Manager {
	return &Manager{
		adminAPI: strings.TrimSuffix(adminAPI, "/"),
		client: &http.Client{
			Timeout: defaultAdminTimeout,
		},
	}
}

// Config is a Caddy config and its format: "json" or "caddyfile".
type Config struct {
	Content string
	Format  string
}

// SiteSpec describes the one app a Caddy site block is rendered for.
type SiteSpec struct {
	// Domain is the configured domain; a scheme and trailing slash are
	// stripped and the www/apex twin is added. Empty means localhost.
	Domain string
	// OutputMode is the Next.js output mode; "export" is served as files.
	OutputMode string
	// AppDir is the release (or current) directory of the app on the server.
	AppDir string
	// ExportDir is the export build's directory under AppDir; empty means "out".
	ExportDir string
	// Features drives the Content-Security-Policy; nil means none detected.
	Features *nextcore.DetectedFeatures
	// Port is the Node server's local port.
	Port int
	// SidecarPort is the Go sidecar's local port; 0 means no sidecar.
	SidecarPort int
}

// GenerateCaddyfile renders the site block for one app. An export build is
// served as files from AppDir/ExportDir. Any other build is proxied to Node on
// Port, or to a Go sidecar first when SidecarPort > 0. /_next/static and
// public/ are served from disk.
//
// The build's distDir is not needed: hashed assets are served from the app's
// shared_static directory, which the daemon fills from each release's
// <distDir>/static.
func GenerateCaddyfile(spec *SiteSpec) string {
	domain, outputMode, appDir, port := spec.Domain, spec.OutputMode, spec.AppDir, spec.Port
	features := spec.Features

	exportDir := spec.ExportDir
	if exportDir == "" {
		exportDir = "out"
	}

	commonHeaders := siteHeaders(features)

	domainList := siteAddresses(domain)

	if outputMode == "export" {
		staticDir := filepath.Join(appDir, exportDir)

		return fmt.Sprintf(`%s {%s
	root * %s
	file_server
}`, domainList, commonHeaders, staticDir)
	}

	appParent := filepath.Dir(appDir)
	if filepath.Base(appParent) == "releases" {
		appParent = filepath.Dir(appParent)
	}

	sharedStaticDir := filepath.Join(appParent, "shared_static")
	publicDir := filepath.Join(appDir, "public")
	upstream := upstreamDirective(port, spec.SidecarPort)

	// public/ is served by Caddy rather than proxied to Node.
	//
	// Next maps public/foo.png onto /foo.png, so these assets live in the ROOT
	// URL namespace alongside every page route — the handler cannot simply own
	// a prefix. The @publicAsset matcher only fires when the file actually
	// exists on disk; everything else falls through to reverse_proxy, so routes
	// are untouched. Before this, every favicon, OG image and font woke up the
	// Node process for a byte-for-byte static read.
	//
	// try_files {path} pins it to an exact match: without it the file matcher
	// resolves /  to public/index.html, which Next would never have served
	// (the app route wins). `not path */` keeps trailing-slash requests — which
	// are always route-shaped, never asset-shaped — on the proxy.
	//
	// Cache-Control mirrors what Next sends for public/: these files are NOT
	// content-hashed, so a long max-age would pin a stale logo past a deploy.
	// file_server still emits ETag/Last-Modified, so repeat hits are 304s.
	//
	// The route{} wrapper is load-bearing, not decoration. Caddy executes
	// directives in ITS OWN fixed order, not written order, and in that order
	// reverse_proxy comes before file_server. Written bare, the terminal
	// reverse_proxy would answer every request and the file_server would never
	// run — the whole handler silently reduced to a no-op. route{} preserves
	// written order, so the matched file_server gets first refusal and the
	// proxy is the fallthrough.
	return fmt.Sprintf(`%s {%s
	log {
		output file /var/log/caddy/access.log
		format json
	}
	handle_path /_next/static/* {
		root * %s
		header Cache-Control "public, max-age=31536000, immutable"
		file_server
	}
	handle {
		root * %s
		@publicAsset {
			not path */
			file {
				try_files {path}
			}
		}
		header @publicAsset Cache-Control "public, max-age=0, must-revalidate"
		route {
			file_server @publicAsset
			%s
		}
	}
}`, domainList, commonHeaders, sharedStaticDir, publicDir, upstream)
}

// siteHeaders returns the directives every site gets: compression, security
// headers with a CSP built from the detected features, and the Coraza WAF.
func siteHeaders(features *nextcore.DetectedFeatures) string {
	csp := nextcore.BuildCSP(features)
	// Coraza's SecDebugLogLevel below is 1 (errors only), not 3. Level 3 logs
	// every rule evaluation for every request — a dev default that fills the
	// disk in production, and a full /var takes Caddy, the daemon and the app
	// down together. Raise it temporarily when debugging a rule, then put it
	// back. Prepare provisions /var/log/caddy/debug.log and rotates all *.log
	// files in that directory.
	return fmt.Sprintf(`
	encode zstd gzip
	header {
		Strict-Transport-Security "max-age=31536000; includeSubDomains; preload"
		X-Content-Type-Options "nosniff"
		X-Frame-Options "SAMEORIGIN"
		X-XSS-Protection "1; mode=block"
		Referrer-Policy "strict-origin-when-cross-origin"
		Permissions-Policy "accelerometer=(), camera=(), geolocation=(), gyroscope=(), `+
		`magnetometer=(), microphone=(), payment=(), usb=()"
		X-Permitted-Cross-Domain-Policies "none"
		Content-Security-Policy "%s"
	}
	coraza_waf {
		load_owasp_crs
		directives "
			SecRuleEngine On
			SecRequestBodyAccess On
			SecAuditLog /var/log/caddy/audit.log
			SecAuditLogType Serial
			SecDebugLog /var/log/caddy/debug.log
			SecDebugLogLevel 1
		"
	}`, csp)
}

// siteAddresses turns the configured domain into the site address list. It
// strips the scheme and trailing slash and adds the www/apex twin, except
// for local addresses.
func siteAddresses(domain string) string {
	sDomain := domain
	sDomain = strings.TrimPrefix(sDomain, "https://")
	sDomain = strings.TrimPrefix(sDomain, "http://")
	sDomain = strings.TrimSuffix(sDomain, "/")

	if sDomain == "" {
		sDomain = "localhost"
	}

	if apex, isWWW := strings.CutPrefix(sDomain, "www."); isWWW {
		return fmt.Sprintf("%s, %s", sDomain, apex)
	}

	if isLocalAddress(sDomain) {
		return sDomain
	}

	return fmt.Sprintf("%s, www.%s", sDomain, sDomain)
}

// isLocalAddress reports whether domain names this machine, which gets no
// www twin.
func isLocalAddress(domain string) bool {
	return strings.Contains(domain, "localhost") || strings.Contains(domain, "127.0.0.1") ||
		strings.Contains(domain, "::1")
}

// upstreamDirective proxies to Node on port. When sidecarPort is positive,
// the sidecar is tried first and Node takes over whenever the sidecar's
// health check fails.
func upstreamDirective(port, sidecarPort int) string {
	if sidecarPort <= 0 {
		return "reverse_proxy " + localUpstream(port)
	}

	return "reverse_proxy " + localUpstream(sidecarPort) + " " + localUpstream(port) + ` {
			lb_policy first
			health_uri /_nextdeploy/sidecar-healthz
			health_interval 10s
			health_timeout 2s
			health_status 2xx
			max_fails 1
			fail_duration 5s
			unhealthy_status 5xx`
}

// localUpstream is the dial address of a process on this machine.
func localUpstream(port int) string {
	return fmt.Sprintf("localhost:%d", port)
}

// GetConfig fetches the running config as JSON.
func (cm *Manager) GetConfig(ctx context.Context) (*Config, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cm.adminAPI+"/config/", http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	status, body, err := cm.adminCall(req, "failed to get config")
	if err != nil {
		return nil, err
	}

	if status != http.StatusOK {
		return nil, fmt.Errorf("%w: %d", errUnexpectedStatus, status)
	}

	return &Config{
		Content: string(body),
		Format:  formatJSON,
	}, nil
}

// ApplyConfig replaces the running config. A caddyfile is sent to /load,
// JSON to /config/.
func (cm *Manager) ApplyConfig(ctx context.Context, config *Config) error {
	endpoint, contentType, err := formatRoute(config.Format, "/config/", "/load")
	if err != nil {
		return err
	}

	return cm.sendConfig(ctx, &configRequest{
		method: http.MethodPut, endpoint: endpoint, contentType: contentType, content: config.Content,
		action: "failed to apply config", rejected: errApplyFailed,
	})
}

// ValidateConfig asks Caddy to check config. A caddyfile goes to /adapt.
// JSON goes to /load, so a valid JSON config is also applied.
func (cm *Manager) ValidateConfig(ctx context.Context, config *Config) error {
	endpoint, contentType, err := formatRoute(config.Format, "/load", "/adapt")
	if err != nil {
		return err
	}

	return cm.sendConfig(ctx, &configRequest{
		method: http.MethodPost, endpoint: endpoint, contentType: contentType, content: config.Content,
		action: "failed to validate config", rejected: errValidateFailed,
	})
}

// PatchConfig sends config as JSON to PATCH the admin API at path.
func (cm *Manager) PatchConfig(ctx context.Context, path string, config any) error {
	jsonData, err := json.Marshal(config)
	if err != nil {
		return fmt.Errorf("failed to marshal config: %w", err)
	}

	return cm.sendConfig(ctx, &configRequest{
		method: http.MethodPatch, endpoint: path, contentType: contentTypeJSON, content: string(jsonData),
		action: "failed to patch config", rejected: errPatchFailed,
	})
}

// formatRoute picks the admin endpoint and Content-Type for a config format.
func formatRoute(format, jsonEndpoint, caddyfileEndpoint string) (endpoint, contentType string, err error) {
	switch format {
	case formatJSON:
		return jsonEndpoint, contentTypeJSON, nil
	case formatCaddyfile:
		return caddyfileEndpoint, contentTypeCaddyfile, nil
	default:
		return "", "", fmt.Errorf("%w: %s", errUnsupportedFormat, format)
	}
}

// LoadConfig reads a config file. Files ending in .json are JSON; anything
// else is treated as a Caddyfile.
func (*Manager) LoadConfig(filePath string) (*Config, error) {
	// #nosec G304
	content, err := os.ReadFile(filePath)
	if err != nil {
		return nil, fmt.Errorf("failed to read config file: %w", err)
	}

	format := formatCaddyfile
	if strings.HasSuffix(filePath, ".json") {
		format = formatJSON
	}

	return &Config{
		Content: string(content),
		Format:  format,
	}, nil
}

// SaveConfig writes config to filePath atomically (temp file, then rename).
func (*Manager) SaveConfig(config *Config, filePath string) error {
	tmp := filePath + ".tmp"

	err := os.WriteFile(tmp, []byte(config.Content), configFilePerm)
	if err != nil {
		return fmt.Errorf("write config %s: %w", tmp, err)
	}

	err = os.Rename(tmp, filePath)
	if err != nil {
		return fmt.Errorf("move config into place at %s: %w", filePath, err)
	}

	return nil
}

// configRequest describes one config upload to the admin API.
type configRequest struct {
	method      string
	endpoint    string
	contentType string
	content     string
	action      string // Prefix for transport failures, e.g. "failed to apply config".
	rejected    error  // Sentinel for a non-200 answer.
}

// sendConfig sends a config to the admin API. A transport failure is reported
// as "<action>: <err>"; a non-200 answer as "<rejected> (status N): <body>".
func (cm *Manager) sendConfig(ctx context.Context, cfgReq *configRequest) error {
	req, err := http.NewRequestWithContext(ctx, cfgReq.method, cm.adminAPI+cfgReq.endpoint,
		strings.NewReader(cfgReq.content))
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set(headerContentType, cfgReq.contentType)

	status, body, err := cm.adminCall(req, cfgReq.action)
	if err != nil {
		return err
	}

	if status != http.StatusOK {
		return fmt.Errorf("%w (status %d): %s", cfgReq.rejected, status, string(body))
	}

	return nil
}

// adminCall performs req against the admin API and returns the status code
// and full body. A transport failure is wrapped with action (e.g. "failed to
// apply config"); a failure to read or close the body is reported too.
func (cm *Manager) adminCall(req *http.Request, action string) (status int, body []byte, err error) {
	resp, err := cm.client.Do(req) // #nosec G704 -- the admin API URL comes from the operator's config.
	if err != nil {
		return 0, nil, fmt.Errorf("%s: %w", action, err)
	}

	defer func() {
		closeErr := resp.Body.Close()
		if closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close response body: %w", closeErr))
		}
	}()

	body, err = io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, nil, fmt.Errorf("failed to read response body: %w", err)
	}

	return resp.StatusCode, body, nil
}
