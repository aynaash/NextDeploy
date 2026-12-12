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
	// DistDir is the build's distDir under AppDir; empty means ".next". Its
	// manifests decide what Caddy may serve without Next (see inspectBuild).
	DistDir string
	// HSTS widens the Strict-Transport-Security default; the zero value is
	// max-age only.
	HSTS HSTS
	// WAF is how Coraza treats the OWASP CRS rules; the zero value is
	// WAFDetect.
	WAF WAFMode
	// CSP is how the Content-Security-Policy is sent and what it adds; the
	// zero value is report-only with no extra sources.
	CSP CSP
	// DNSProvider is ssl_config.dns_provider. With a supported provider and
	// DNSTokenFile set, the certificate uses a DNS-01 challenge (see dns.go).
	DNSProvider string
	// DNSTokenFile is the file holding the provider's API token, read by
	// Caddy; empty means the HTTP challenge.
	DNSTokenFile string
}

// HSTS holds the opt-in Strict-Transport-Security flags (app.hsts in
// nextdeploy.yml).
type HSTS struct {
	// IncludeSubdomains adds includeSubDomains: every subdomain must then
	// serve HTTPS too.
	IncludeSubdomains bool
	// Preload adds preload (and includeSubDomains, which the browser preload
	// list requires).
	Preload bool
}

// GenerateCaddyfile renders the site block for one app. An export build is
// served as files from AppDir/ExportDir. Any other build is proxied to Node on
// Port, or to a Go sidecar first when SidecarPort > 0.
//
// Caddy answers a request from disk only when Next would have answered it the
// same way. public/ is served from disk only when the build's router layer is
// empty (no proxy.ts/middleware, no next.config headers, redirects, rewrites,
// i18n or basePath — see inspectBuild); otherwise every request goes to Next,
// so a proxy.ts auth check or a next.config header still applies to
// /secret/report.txt. /_next/static comes from the app's shared_static
// directory, which the daemon fills from each release's <distDir>/static, so
// clients holding an older release's hashed URLs keep working; when a
// proxy/middleware matcher covers /_next/static, Next answers first and
// shared_static only fills in its 404s.
func GenerateCaddyfile(spec *SiteSpec) string {
	exportDir := spec.ExportDir
	if exportDir == "" {
		exportDir = "out"
	}

	commonHeaders := siteHeaders(spec.Features, spec.HSTS, spec.WAF, spec.CSP)
	if spec.Domain != "" && !isLocalAddress(spec.Domain) {
		commonHeaders = tlsDNSBlock(spec.DNSProvider, spec.DNSTokenFile) + commonHeaders
	}

	domainList := siteAddresses(spec.Domain)

	if spec.OutputMode == "export" {
		staticDir := filepath.Join(spec.AppDir, exportDir)

		return exportSite(domainList, commonHeaders, staticDir,
			responseHeaders(spec.Features, spec.HSTS, spec.CSP))
	}

	appParent := filepath.Dir(spec.AppDir)
	if filepath.Base(appParent) == "releases" {
		appParent = filepath.Dir(appParent)
	}

	sharedStaticDir := filepath.Join(appParent, "shared_static")
	routing := inspectBuild(spec.AppDir, spec.DistDir)

	return fmt.Sprintf(`%s {%s
	log {
		output file /var/log/caddy/access.log
		format json
	}
%s
%s
}`, domainList, commonHeaders,
		staticHandler(sharedStaticDir, upstreamOpen(spec.Port, spec.SidecarPort), routing),
		mainHandler(filepath.Join(spec.AppDir, "public"), upstreamOpen(spec.Port, spec.SidecarPort), routing))
}

// exportSite is the site block for an `output: "export"` build: files from
// staticDir, with nothing behind them. Caddy does the three things Next's
// server would otherwise do for those files:
//
//   - It refuses dotfiles: everything under a dot-segment except
//     /.well-known is a 404.
//   - It serves clean URLs. Next writes /about as about.html (or
//     about/index.html with trailingSlash) and links to /about, so try_files
//     tries the path, then path.html, then path/index.html. A directory is
//     only matched by path/index.html, so blog.html still wins over a blog/
//     directory of nested pages.
//   - It answers a missing path with the export's own 404 page and a 404
//     status. Next writes 404.html, and also 404/index.html with
//     trailingSlash. handle_errors does not inherit the site's directives, so
//     it repeats the response headers. An export without either file stays a
//     plain, empty 404.
func exportSite(domainList, commonHeaders, staticDir, errorHeaders string) string {
	return fmt.Sprintf(`%s {%s
	@hidden {
		path */.*
		not path /.well-known/*
	}
	respond @hidden 404
	root * %s
	try_files {path} {path}.html {path}/index.html
	file_server
	handle_errors 404 {%s
		root * %s
		try_files /404.html /404/index.html
		file_server
	}
}`, domainList, commonHeaders, staticDir, strings.ReplaceAll(errorHeaders, "\n", "\n\t"), staticDir)
}

// immutableCacheControl is what Next sends for content-hashed /_next/static
// files.
const immutableCacheControl = `header Cache-Control "public, max-age=31536000, immutable"`

// crsAllowedContentTypes sets CRS's tx.allowed_request_content_type (the
// 900220 setting crs-setup leaves commented out) to CRS 4's default list plus
// text/plain, which Next.js Server Actions are posted with. It sits inside
// the Caddyfile's quoted directives, hence the escaped quotes.
const crsAllowedContentTypes = `SecAction \"id:900220,phase:1,pass,nolog,t:none,` +
	`setvar:'tx.allowed_request_content_type=|application/x-www-form-urlencoded| ` +
	`|multipart/form-data| |multipart/related| |text/xml| |application/xml| |application/soap+xml| ` +
	`|application/json| |application/cloudevents+json| |application/cloudevents-batch+json| |text/plain|'\"`

// staticHandler serves /_next/static. Without a proxy/middleware matcher on
// that prefix, Caddy serves it from shared_static alone. With one, Next goes
// first so the proxy runs; an asset Next does not have (an older release's
// chunk) is then served from shared_static, which keeps version skew
// protection.
func staticHandler(sharedStaticDir, upstream string, routing buildRouting) string {
	if !routing.staticViaNode {
		return fmt.Sprintf(`	handle_path /_next/static/* {
		root * %s
		%s
		file_server
	}`, sharedStaticDir, immutableCacheControl)
	}

	return fmt.Sprintf(`	handle /_next/static/* {
		%s
			@staleAsset status 404
			handle_response @staleAsset {
				root * %s
				uri strip_prefix /_next/static
				%s
				file_server
			}
		}
	}`, upstream, sharedStaticDir, immutableCacheControl)
}

// mainHandler proxies everything else to Next. When routing.publicFromDisk, an
// existing public/ file is served by Caddy first.
//
// Next maps public/foo.png onto /foo.png, so these assets live in the ROOT
// URL namespace alongside every page route — the handler cannot simply own a
// prefix. The @publicAsset matcher only fires when the file actually exists
// on disk; everything else falls through to reverse_proxy.
//
// try_files {path} pins it to an exact match: without it the file matcher
// resolves / to public/index.html, which Next would never have served.
// `not path */` keeps trailing-slash requests on the proxy. `not path */.*`
// sends every dot-segment path (/.env, /%2e%65nv, /.git/config,
// /.well-known/…) to Next, which refuses dotfiles and serves .well-known; the
// file_server's `hide .*` refuses them again if the matcher ever lets one by.
//
// Cache-Control mirrors what Next sends for public/: these files are NOT
// content-hashed, so a long max-age would pin a stale logo past a deploy.
//
// The route{} wrapper is load-bearing. Caddy executes directives in its own
// fixed order, where reverse_proxy comes before file_server; route{} keeps
// the written order so the matched file_server gets first refusal.
func mainHandler(publicDir, upstream string, routing buildRouting) string {
	if !routing.publicFromDisk {
		return fmt.Sprintf(`	handle {
		%s
		}
	}`, upstream)
	}

	return fmt.Sprintf(`	handle {
		root * %s
		@publicAsset {
			not path */
			not path */.*
			file {
				try_files {path}
			}
		}
		header @publicAsset Cache-Control "public, max-age=0, must-revalidate"
		route {
			file_server @publicAsset {
				hide .*
			}
			%s
			}
		}
	}`, publicDir, upstream)
}

// siteHeaders returns the directives every site gets: compression, security
// headers, and the Coraza WAF (none when waf is WAFOff).
//
// Every header is a default (`?`): Caddy sets it only when the response has
// none, so an app's own X-Frame-Options or CSP is never overwritten or
// doubled. No CSP is added at all when the app defines one in next.config
// headers() — two CSP headers are both enforced, so ours would only narrow
// the app's. The generated CSP is sent as Content-Security-Policy-Report-Only
// unless app.csp.mode is enforce (see CSP).
//
// import nextdeploy_bans pulls in fail2ban's bans (see BanSnippet). Caddy
// orders directives by kind, not position: its invoke runs before every
// handle in the block.
func siteHeaders(features *nextcore.DetectedFeatures, hsts HSTS, waf WAFMode, policy CSP) string {
	return `
	import ` + BanSnippetName + responseHeaders(features, hsts, policy) + corazaWAF(waf)
}

// responseHeaders is the compression and security-header part of
// siteHeaders. A handle_errors route does not inherit the site's directives,
// so the export block repeats these in its error route: the 404 page gets
// the same headers as every other page.
func responseHeaders(features *nextcore.DetectedFeatures, hsts HSTS, policy CSP) string {
	csp := ""
	if features == nil || !features.UserDefinedCSP {
		csp = fmt.Sprintf("\n\t\t?%s %q", policy.headerName(), policy.value(features))
	}

	return fmt.Sprintf(`
	encode zstd gzip
	header {
		?Strict-Transport-Security %q
		?X-Content-Type-Options "nosniff"
		?X-Frame-Options "SAMEORIGIN"
		?X-XSS-Protection "1; mode=block"
		?Referrer-Policy "strict-origin-when-cross-origin"
		?Permissions-Policy "accelerometer=(), camera=(), geolocation=(), gyroscope=(), `+
		`magnetometer=(), microphone=(), payment=(), usb=()"
		?X-Permitted-Cross-Domain-Policies "none"%s
	}`, hsts.value(), csp)
}

// corazaWAF is the site's coraza_waf block for the mode; empty for WAFOff.
// The global `order coraza_waf first` stays either way: ordering a directive
// no site uses is harmless.
//
// load_owasp_crs only makes the embedded rule files available; the three
// Includes are what load them. Without them Coraza runs with no rules and
// lets every attack through (checked against a real Caddy with coraza-caddy
// v2: /?q=<script> was 200 before, 403 after).
//
// The SecAction between crs-setup and the rules adds text/plain to the
// content types CRS allows (rule 920420). Next.js posts every Server Action
// called from client code with Content-Type text/plain;charset=UTF-8;
// without it CRS answers each one 403 in block mode (found by the
// simulator, test/sim S3). The rest of the list is CRS 4's default.
//
// SecRuleEngine is DetectionOnly unless the mode is block. In DetectionOnly
// Coraza still evaluates every rule and writes each matching request to
// audit.log — one "Coraza: Warning." line per rule that scored, including
// "Inbound Anomaly Score Exceeded" — but answers it normally, and never
// writes the "Coraza: Access denied" line fail2ban's caddy-waf jail bans on.
// So detect logs attacks and bans no one.
//
// SecDebugLogLevel is 1 (errors only), not 3. Level 3 logs every rule
// evaluation for every request — a dev default that fills the disk in
// production, and a full /var takes Caddy, the daemon and the app down
// together. Raise it temporarily when debugging a rule, then put it back.
// Prepare provisions /var/log/caddy/debug.log and rotates all *.log files in
// that directory.
func corazaWAF(waf WAFMode) string {
	if waf == WAFOff {
		return ""
	}

	return fmt.Sprintf(`
	coraza_waf {
		load_owasp_crs
		directives "
			Include @coraza.conf-recommended
			Include @crs-setup.conf.example
			`+crsAllowedContentTypes+`
			Include @owasp_crs/*.conf
			SecRuleEngine %s
			SecRequestBodyAccess On
			SecAuditLog /var/log/caddy/audit.log
			SecAuditLogType Serial
			SecDebugLog /var/log/caddy/debug.log
			SecDebugLogLevel 1
		"
	}`, waf.ruleEngine())
}

// value is the Strict-Transport-Security header. max-age alone is safe for
// any domain; includeSubDomains and preload commit every subdomain (and, for
// preload, the browsers' built-in list) to HTTPS, so they are opt-in.
func (h HSTS) value() string {
	value := "max-age=31536000"
	if h.IncludeSubdomains || h.Preload {
		value += "; includeSubDomains"
	}

	if h.Preload {
		value += "; preload"
	}

	return value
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

// upstreamOpen opens a reverse_proxy block to Node on port; the caller adds
// any directives and closes the block. When sidecarPort is positive, the
// sidecar is tried first and Node takes over whenever the sidecar's health
// check fails.
func upstreamOpen(port, sidecarPort int) string {
	if sidecarPort <= 0 {
		return "reverse_proxy " + localUpstream(port) + " {"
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

// localUpstream is the dial address of a process on this machine. It is the
// IPv4 loopback literal, not "localhost": Node binds 127.0.0.1 only, and a
// resolver that returns ::1 first would dial a closed port.
func localUpstream(port int) string {
	return fmt.Sprintf("127.0.0.1:%d", port)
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
