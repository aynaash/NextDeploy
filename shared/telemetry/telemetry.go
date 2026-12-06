// Package telemetry sends a single anonymous "a project shipped" event on a
// successful deploy. It powers the public "apps shipped" counter on the
// NextDeploy site.
//
// It is opt-out and deliberately minimal: it never collects identifying
// information — no project name, domain, repo, file paths, env, or secrets.
// The entire payload is a random per-install UUID, the deploy target, the
// nextdeploy version, and OS/arch.
//
// Disable it with any of:
//   - DO_NOT_TRACK=1            (the cross-tool standard)
//   - NEXTDEPLOY_TELEMETRY=0
//   - nextdeploy telemetry off  (writes a local marker)
package telemetry

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	defaultEndpoint = "https://nextdeploy.org/api/telemetry"
	sendTimeout     = 1500 * time.Millisecond

	disabledMarker = "telemetry-disabled"
	noticeMarker   = "telemetry-notice"
	idFile         = "telemetry-id"

	// configDirPerm and configFilePerm keep the telemetry ID and markers
	// private to the current user.
	configDirPerm  = 0o700
	configFilePerm = 0o600

	// idBytes is the number of random bytes in an install ID or nonce.
	idBytes = 16

	targetCloudflare = "cloudflare"
	targetAWS        = "aws"
	targetVPS        = "vps"
	targetOther      = "other"
)

// errBadEndpoint means NEXTDEPLOY_TELEMETRY_URL is not an absolute http(s) URL.
var errBadEndpoint = errors.New("telemetry endpoint must be an absolute http(s) URL")

// Event is the entire telemetry payload. Anonymous by construction.
type Event struct {
	ID      string `json:"id"`      // random per-install UUID — not identifying.
	Event   string `json:"event"`   // e.g. "ship.success".
	Target  string `json:"target"`  // vps | aws | cloudflare | other.
	Version string `json:"version"` // nextdeploy version.
	OS      string `json:"os"`      // runtime.GOOS.
	Arch    string `json:"arch"`    // runtime.GOARCH.
	TS      int64  `json:"ts"`      // unix seconds.
	Nonce   string `json:"nonce"`   // random per-event — replay protection / dedup.
}

// signingKeyB64 is a base64-encoded Ed25519 private key (seed or full key),
// injected at build time via:
//
//	-ldflags "-X github.com/aynaash/nextdeploy/v2/shared/telemetry.signingKeyB64=<base64>"
//
// It is intentionally absent from the source tree (it ships only inside
// official release binaries). Builds without it send unsigned events, which the
// server is expected to reject — so only official builds increment the counter.
var signingKeyB64 string //nolint:gochecknoglobals // set by -ldflags -X at release build time; must be a package var

// canonical is the exact byte sequence that gets signed/verified. It is derived
// from the typed fields (not the raw JSON) so client and server agree
// regardless of JSON formatting/key order.
func canonical(ev *Event) string {
	return fmt.Sprintf("%s|%s|%s|%s|%s|%s|%d|%s",
		ev.ID, ev.Event, ev.Target, ev.Version, ev.OS, ev.Arch, ev.TS, ev.Nonce)
}

// sign returns an Ed25519 signature over the canonical message, base64-encoded,
// or "" if no signing key is built in.
func sign(event *Event) string {
	if signingKeyB64 == "" {
		return ""
	}

	raw, err := base64.StdEncoding.DecodeString(signingKeyB64)
	if err != nil {
		return ""
	}

	var priv ed25519.PrivateKey

	switch len(raw) {
	case ed25519.SeedSize:
		priv = ed25519.NewKeyFromSeed(raw)
	case ed25519.PrivateKeySize:
		priv = ed25519.PrivateKey(raw)
	default:
		return ""
	}

	return base64.StdEncoding.EncodeToString(ed25519.Sign(priv, []byte(canonical(event))))
}

// RecordShipSuccess reports one successful deploy. It resolves opt-out, prints
// the one-time disclosure, and sends the event synchronously with a short
// timeout. Every failure is swallowed: telemetry must never affect a deploy.
func RecordShipSuccess(target, version string) {
	if !Enabled() {
		return
	}

	maybePrintNotice()

	sendErr := send(&Event{
		ID:      installID(),
		Event:   "ship.success",
		Target:  normalizeTarget(target),
		Version: version,
		OS:      runtime.GOOS,
		Arch:    runtime.GOARCH,
		TS:      time.Now().Unix(),
		Nonce:   randomID(),
	})
	if sendErr != nil {
		return // telemetry must never affect a deploy.
	}
}

// Enabled reports whether telemetry should run. Opt-out model: on unless the
// user turned it off via env or the local marker.
func Enabled() bool {
	switch strings.ToLower(os.Getenv("DO_NOT_TRACK")) {
	case "1", "true", "yes":
		return false
	}

	switch strings.ToLower(os.Getenv("NEXTDEPLOY_TELEMETRY")) {
	case "0", "false", "off", "no":
		return false
	}

	dir, err := configDir()
	if err != nil {
		return true
	}

	_, statErr := os.Stat(filepath.Join(dir, disabledMarker))

	return statErr != nil
}

// Disable writes the local opt-out marker.
func Disable() error {
	dir, err := configDir()
	if err != nil {
		return err
	}

	return writePrivateFile(dir, disabledMarker, []byte("disabled\n"))
}

// Enable removes the local opt-out marker (no-op if absent).
func Enable() error {
	dir, err := configDir()
	if err != nil {
		return err
	}

	err = os.Remove(filepath.Join(dir, disabledMarker))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove telemetry opt-out marker: %w", err)
	}

	return nil
}

// writePrivateFile creates dir (0700) if needed and writes name inside it with
// 0600 permissions.
func writePrivateFile(dir, name string, data []byte) error {
	err := os.MkdirAll(dir, configDirPerm)
	if err != nil {
		return fmt.Errorf("create telemetry config dir: %w", err)
	}

	err = os.WriteFile(filepath.Join(dir, name), data, configFilePerm)
	if err != nil {
		return fmt.Errorf("write telemetry file %s: %w", name, err)
	}

	return nil
}

// StatusLine returns a human-readable on/off summary for `telemetry status`.
func StatusLine() string {
	if Enabled() {
		return "telemetry is ON (anonymous). Disable with: nextdeploy telemetry off"
	}

	return "telemetry is OFF."
}

func normalizeTarget(target string) string {
	switch strings.ToLower(strings.TrimSpace(target)) {
	case targetCloudflare, "cf":
		return targetCloudflare
	case targetAWS, "aws_lambda", "lambda":
		return targetAWS
	case targetVPS:
		return targetVPS
	default:
		return targetOther
	}
}

func configDir() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("locate user config dir: %w", err)
	}

	return filepath.Join(dir, "nextdeploy"), nil
}

// installID returns a stable random ID for this install, creating it on first
// use. If it can't be persisted, a fresh random ID is returned (still anonymous).
func installID() string {
	dir, err := configDir()
	if err != nil {
		return randomID()
	}

	stored, readErr := os.ReadFile(filepath.Clean(filepath.Join(dir, idFile)))
	if readErr == nil {
		existing := strings.TrimSpace(string(stored))
		if existing != "" {
			return existing
		}
	}

	fresh := randomID()

	writeErr := writePrivateFile(dir, idFile, []byte(fresh))
	if writeErr != nil {
		return fresh // not persisted; a fresh random ID is still anonymous.
	}

	return fresh
}

func randomID() string {
	buf := make([]byte, idBytes)

	_, err := rand.Read(buf)
	if err != nil {
		return "unknown"
	}

	return hex.EncodeToString(buf)
}

const noticeText = `
NextDeploy collects anonymous deploy telemetry to power the public "apps
shipped" counter. It records only a random ID, the deploy target, and version —
never your code, project name, domain, or secrets.
Opt out any time:  nextdeploy telemetry off   (or set DO_NOT_TRACK=1)
`

func maybePrintNotice() {
	dir, err := configDir()
	if err != nil {
		return
	}

	_, statErr := os.Stat(filepath.Join(dir, noticeMarker))
	if statErr == nil {
		return // already shown.
	}

	fmt.Fprint(os.Stderr, noticeText)

	writeErr := writePrivateFile(dir, noticeMarker, []byte(time.Now().UTC().Format(time.RFC3339)))
	if writeErr != nil {
		return // marker not saved; the notice shows again next time.
	}
}

// send posts the event to the telemetry endpoint. Callers ignore the error;
// it exists so tests can see why a send did not happen.
func send(event *Event) error {
	body, err := json.Marshal(event)
	if err != nil {
		return fmt.Errorf("marshal telemetry event: %w", err)
	}

	endpoint, err := telemetryEndpoint()
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), sendTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build telemetry request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "nextdeploy-telemetry/"+event.Version)

	sig := sign(event)
	if sig != "" {
		req.Header.Set("X-Nextdeploy-Signature", "ed25519="+sig)
	}

	client := &http.Client{Timeout: sendTimeout}

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("post telemetry event: %w", err)
	}

	err = resp.Body.Close()
	if err != nil {
		return fmt.Errorf("close telemetry response: %w", err)
	}

	return nil
}

// telemetryEndpoint returns NEXTDEPLOY_TELEMETRY_URL when set, else the
// default. Only absolute http(s) URLs are accepted.
func telemetryEndpoint() (string, error) {
	endpoint := os.Getenv("NEXTDEPLOY_TELEMETRY_URL")
	if endpoint == "" {
		return defaultEndpoint, nil
	}

	parsed, err := url.Parse(endpoint)
	if err != nil {
		return "", fmt.Errorf("parse NEXTDEPLOY_TELEMETRY_URL: %w", err)
	}

	if (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return "", fmt.Errorf("%w: %q", errBadEndpoint, endpoint)
	}

	return endpoint, nil
}
