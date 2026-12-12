package caddy

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	exportPageDirPerm  = 0o755
	exportPageFilePerm = 0o644
	caddyStartTimeout  = 15 * time.Second
	caddyPollInterval  = 100 * time.Millisecond
	exportHTTPTimeout  = 5 * time.Second
)

// TestExportSiteServesCleanURLsAndThe404Page pins the export block's shape:
// clean URLs are tried as .html and /index.html, and a 404 is answered from
// the export's own 404 page. TestExportSiteAgainstRealCaddy proves the same
// against a running Caddy.
func TestExportSiteServesCleanURLsAndThe404Page(t *testing.T) {
	t.Parallel()

	got := GenerateCaddyfile(&SiteSpec{
		Domain:       "example.com",
		OutputMode:   "export",
		CSP:          CSP{Enforce: false, Allow: nil},
		AppDir:       testAppDir,
		ExportDir:    "out",
		Features:     nil,
		Port:         3000,
		SidecarPort:  0,
		DistDir:      "",
		HSTS:         HSTS{IncludeSubdomains: false, Preload: false},
		WAF:          WAFDetect,
		DNSProvider:  "",
		DNSTokenFile: "",
	})

	for _, want := range []string{
		"try_files {path} {path}.html {path}/index.html\n\tfile_server",
		"handle_errors 404 {",
		"try_files /404.html /404/index.html",
		"\t\t\t?Content-Security-Policy",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("export block is missing %q:\n%s", want, got)
		}
	}
}

// exportResponse is what one request to the export site must return.
type exportResponse struct {
	path   string
	status int
	body   string
}

// TestExportSiteAgainstRealCaddy runs the generated export block in a real
// Caddy against a temp export directory. It needs a caddy binary on PATH and
// is skipped without one. The WAF is off so a stock Caddy (no coraza module)
// can run it.
func TestExportSiteAgainstRealCaddy(t *testing.T) {
	t.Parallel()

	caddyBin, err := exec.LookPath("caddy")
	if err != nil {
		t.Skip("caddy binary not on PATH; skipping the real-Caddy export test " +
			"(install Caddy to run it)")
	}

	pages := map[string]string{
		"index.html":      "home",
		"about.html":      "about",
		"blog.html":       "blog list",
		"blog/post.html":  "blog post",
		"docs/index.html": "docs",
	}

	cleanURLs := []exportResponse{
		{path: "/", status: http.StatusOK, body: "home"},
		{path: "/about", status: http.StatusOK, body: "about"},
		{path: "/about.html", status: http.StatusOK, body: "about"},
		{path: "/blog", status: http.StatusOK, body: "blog list"},
		{path: "/blog/post", status: http.StatusOK, body: "blog post"},
		{path: "/docs/", status: http.StatusOK, body: "docs"},
		{path: "/.env", status: http.StatusNotFound, body: ""},
	}

	cases := []struct {
		name     string
		notFound map[string]string
		missing  string
	}{
		{name: "404.html", notFound: map[string]string{"404.html": "custom 404"}, missing: "custom 404"},
		{
			name:     "trailingSlash 404/index.html",
			notFound: map[string]string{"404/index.html": "slash 404"},
			missing:  "slash 404",
		},
		{name: "no 404 page", notFound: map[string]string{}, missing: ""},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			appDir := t.TempDir()
			writeExport(t, filepath.Join(appDir, "out"), pages)
			writeExport(t, filepath.Join(appDir, "out"), testCase.notFound)

			base := startExportCaddy(t, caddyBin, appDir)

			want := append([]exportResponse{
				{path: "/missing", status: http.StatusNotFound, body: testCase.missing},
				{path: "/blog/missing", status: http.StatusNotFound, body: testCase.missing},
			}, cleanURLs...)

			for _, check := range want {
				status, body := fetchExport(t, base+check.path)
				if status != check.status || body != check.body {
					t.Errorf("GET %s = %d %q; want %d %q", check.path, status, body, check.status, check.body)
				}
			}
		})
	}
}

func writeExport(t *testing.T, outDir string, files map[string]string) {
	t.Helper()

	for name, body := range files {
		path := filepath.Join(outDir, name)

		err := os.MkdirAll(filepath.Dir(path), exportPageDirPerm)
		if err != nil {
			t.Fatal(err)
		}

		err = os.WriteFile(path, []byte(body), exportPageFilePerm)
		if err != nil {
			t.Fatal(err)
		}
	}
}

// startExportCaddy serves appDir's export on a free local port over plain
// HTTP and returns its base URL. Caddy's state goes to a temp HOME.
func startExportCaddy(t *testing.T, caddyBin, appDir string) string {
	t.Helper()

	addr := freeLocalAddr(t)

	site := GenerateCaddyfile(&SiteSpec{
		Domain:       "localhost",
		OutputMode:   "export",
		CSP:          CSP{Enforce: false, Allow: nil},
		AppDir:       appDir,
		ExportDir:    "",
		Features:     nil,
		Port:         0,
		SidecarPort:  0,
		DistDir:      "",
		HSTS:         HSTS{IncludeSubdomains: false, Preload: false},
		WAF:          WAFOff,
		DNSProvider:  "",
		DNSTokenFile: "",
	})

	served := strings.Replace(site, "localhost {", "http://"+addr+" {", 1)
	if served == site {
		t.Fatalf("export block does not open with the localhost address:\n%s", site)
	}

	config := "{\n\tadmin off\n\tauto_https off\n}\n" + BanSnippet(nil) + served
	configPath := filepath.Join(t.TempDir(), "Caddyfile")

	err := os.WriteFile(configPath, []byte(config), configFilePerm)
	if err != nil {
		t.Fatal(err)
	}

	home := t.TempDir()

	var output bytes.Buffer

	// t.Context is canceled when the test ends, which kills Caddy.
	cmd := exec.CommandContext(t.Context(), caddyBin, //nolint:gosec // G204: caddy from PATH on a test-generated config.
		"run", "--config", configPath, "--adapter", "caddyfile")

	cmd.Env = append(os.Environ(), "HOME="+home, "XDG_CONFIG_HOME="+home, "XDG_DATA_HOME="+home)
	cmd.Stdout = &output
	cmd.Stderr = &output

	err = cmd.Start()
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		waitErr := cmd.Wait()
		if waitErr != nil && t.Context().Err() == nil {
			t.Logf("caddy exited: %v\n%s", waitErr, output.String())
		}
	})

	base := "http://" + addr
	deadline := time.Now().Add(caddyStartTimeout)

	for time.Now().Before(deadline) {
		if exportReachable(t, base) {
			return base
		}

		time.Sleep(caddyPollInterval)
	}

	t.Fatalf("caddy did not start serving %s:\n%s", base, output.String())

	return ""
}

func freeLocalAddr(t *testing.T) string {
	t.Helper()

	var listenConfig net.ListenConfig

	listener, err := listenConfig.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	addr, ok := listener.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("listener address %v is not TCP", listener.Addr())
	}

	err = listener.Close()
	if err != nil {
		t.Fatal(err)
	}

	return "127.0.0.1:" + strconv.Itoa(addr.Port)
}

func exportReachable(t *testing.T, url string) bool {
	t.Helper()

	resp, err := exportGet(t, url)
	if err != nil {
		return false
	}

	closeErr := resp.Body.Close()
	if closeErr != nil {
		t.Logf("close %s: %v", url, closeErr)
	}

	return true
}

func fetchExport(t *testing.T, url string) (status int, body string) {
	t.Helper()

	resp, err := exportGet(t, url)
	if err != nil {
		t.Fatal(err)
	}

	raw, readErr := io.ReadAll(resp.Body)
	closeErr := resp.Body.Close()

	err = errors.Join(readErr, closeErr)
	if err != nil {
		t.Fatal(err)
	}

	return resp.StatusCode, string(raw)
}

func exportGet(t *testing.T, url string) (*http.Response, error) {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}

	client := &http.Client{
		Transport: nil,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Jar:     nil,
		Timeout: exportHTTPTimeout,
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("get %s: %w", url, err)
	}

	return resp, nil
}
