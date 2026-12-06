package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

// fingerprintProbeTimeout bounds each runtime probe (`node -v`, `ldd
// --version`). They normally finish in milliseconds; the limit only stops a
// wedged binary from stalling a deploy.
const fingerprintProbeTimeout = 10 * time.Second

// EnvFingerprint captures the host runtime parameters a locally-compiled
// Next.js artifact is sensitive to. The baseline is recorded on the first
// deploy and re-checked on every subsequent one, so an out-of-band host change
// (an `apt upgrade` that moves glibc, a manual Node bump) surfaces as a clear
// operator warning instead of a silent crash loop on the next restart.
//
// This is the bare-metal equivalent of Docker's image pinning — without a
// container runtime.
type EnvFingerprint struct {
	Node  string `json:"node"`  // e.g. "24.16.0".
	Bun   string `json:"bun"`   // e.g. "1.1.0" ("" if not installed).
	Glibc string `json:"glibc"` // e.g. "2.43"  (version only; distro packaging stripped).
	Arch  string `json:"arch"`  // GOARCH of the daemon == host arch.
	OS    string `json:"os"`    // GOOS.
}

// CaptureEnvFingerprint probes the host. Every probe is best-effort: a missing
// tool yields an empty field rather than an error, so a partial fingerprint is
// still useful (and Arch/OS are always present from the Go runtime).
func CaptureEnvFingerprint() *EnvFingerprint {
	ctx := context.Background()

	return &EnvFingerprint{
		Node:  parseVersionOutput(runCmdOutput(ctx, "node", "-v")),
		Bun:   parseVersionOutput(runCmdOutput(ctx, "bun", "--version")),
		Glibc: parseGlibcVersion(runCmdOutput(ctx, "ldd", "--version")),
		Arch:  runtime.GOARCH,
		OS:    runtime.GOOS,
	}
}

// runCmdOutput runs a fixed command and returns stdout, or "" on any error,
// including running past fingerprintProbeTimeout.
func runCmdOutput(ctx context.Context, name string, args ...string) string {
	probeCtx, cancel := context.WithTimeout(ctx, fingerprintProbeTimeout)
	defer cancel()

	out, err := exec.CommandContext(probeCtx, name, args...).Output() // #nosec G204 -- fixed, non-user args
	if err != nil {
		return ""
	}

	return string(out)
}

// parseVersionOutput normalizes `node -v` / `bun --version` output: first line,
// trimmed, with a leading "v" stripped. Empty input → "".
func parseVersionOutput(output string) string {
	line := firstLine(output)

	return strings.TrimPrefix(line, "v")
}

// parseGlibcVersion extracts just the glibc version number from `ldd --version`.
// The first line looks like "ldd (Ubuntu GLIBC 2.43-2ubuntu2) 2.43" — the
// trailing token is the stable version; the parenthetical distro-packaging
// string changes on every patch and would cause false drift, so we take the
// last whitespace-separated token. Empty input → "".
func parseGlibcVersion(output string) string {
	line := firstLine(output)
	if line == "" {
		return ""
	}

	fields := strings.Fields(line)

	return fields[len(fields)-1]
}

// firstLine returns the first line of text, with surrounding whitespace
// trimmed from both the text and the line.
func firstLine(text string) string {
	text = strings.TrimSpace(text)
	if before, _, found := strings.Cut(text, "\n"); found {
		return strings.TrimSpace(before)
	}

	return text
}

// Hash is a stable token over the whole fingerprint, for quick equality checks.
func (ef *EnvFingerprint) Hash() string {
	data := strings.Join([]string{ef.Node, ef.Bun, ef.Glibc, ef.Arch, ef.OS}, "|")
	h := sha256.Sum256([]byte(data))

	return hex.EncodeToString(h[:])
}

// DriftWarnings returns a human-readable description of every field that changed
// from baseline to current. An empty slice means the environments match. A
// field that was unknown ("") at baseline is not reported as drift (we only flag
// a value we actually recorded changing out from under the deploy).
func DriftWarnings(baseline, current *EnvFingerprint) []string {
	if baseline == nil || current == nil {
		return nil
	}

	var out []string

	cmp := func(field, was, now string) {
		if was != "" && was != now {
			out = append(out, fmt.Sprintf("%s changed: %q -> %q", field, was, now))
		}
	}
	cmp("node", baseline.Node, current.Node)
	cmp("bun", baseline.Bun, current.Bun)
	cmp("glibc", baseline.Glibc, current.Glibc)
	cmp("arch", baseline.Arch, current.Arch)
	cmp("os", baseline.OS, current.OS)

	return out
}

// CheckRuntimeDrift records the baseline fingerprint on first use and, on
// later deploys, returns warnings describing any host runtime drift. The caller
// surfaces them to the operator (daemon log, which streams to the CLI).
func CheckRuntimeDrift(state *StateManager) []string {
	current := CaptureEnvFingerprint()

	baseline := state.GetFingerprint()
	if baseline == nil {
		state.SetFingerprint(current)

		// The baseline stays in memory either way; a failed save only means it
		// is recorded again after the next daemon restart.
		err := state.Save()
		if err != nil {
			log.Printf("[drift] Warning: could not persist runtime baseline: %v", err)
		}

		return nil
	}

	return DriftWarnings(baseline, current)
}
