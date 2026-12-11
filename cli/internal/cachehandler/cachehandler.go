// Package cachehandler ships the Next.js cache handler that lets several
// servers share one cache (ISR pages, the data cache, revalidateTag) through
// Redis, and wires it into a standalone release.
//
// With deployment.shared_cache: redis, the VPS build copies the handler next
// to the standalone server.js and adds one line before server.js loads Next.
// The handler then registers itself on Next's global cache-handler hook
// (Symbol.for("@next/cache-handlers"), the one the Cloudflare engine uses),
// so next.config needs no edits and the app needs no Redis package.
package cachehandler

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	// FileName is the handler's name inside the release, next to server.js.
	FileName = "nextdeploy-cache-handler.cjs"
	// RedisURLEnv is the variable the handler reads on each server.
	RedisURLEnv = "NEXTDEPLOY_REDIS_URL"

	// marker ends the line Wire adds to server.js, so the line can be found
	// again (and removed when shared_cache is turned off).
	marker = "// nextdeploy:shared-cache"
	// nextAnchor is the line in Next's generated standalone server.js that
	// loads Next. The handler must be registered before it.
	nextAnchor = "require('next')"
	// handlerPerm is the handler file's mode: part of the app's code, read by
	// the app user like server.js itself.
	handlerPerm os.FileMode = 0o644
)

// Source is the handler, tested by nextdeploy-cache-handler.test.mjs.
//
//go:embed nextdeploy-cache-handler.cjs
var Source []byte

var (
	// ErrNoNextAnchor means server.js does not have the line that loads Next,
	// so there is no safe place to register the handler.
	ErrNoNextAnchor = errors.New("standalone server.js has no `require('next')` line to wire the shared cache before")
	// ErrRedisURL marks a NEXTDEPLOY_REDIS_URL value the handler would refuse.
	ErrRedisURL = errors.New("invalid " + RedisURLEnv)
)

// Wire makes the standalone server.js in appDir register the shared cache
// handler before it loads Next, and writes the handler beside it. namespace
// (the app name) keeps two apps on one Redis apart. Running it again
// replaces the earlier wiring, so it is safe on a reused standalone tree.
func Wire(appDir, namespace string) error {
	serverJS := filepath.Join(appDir, "server.js")

	file, err := readServerJS(serverJS)
	if err != nil {
		return err
	}

	quoted, err := json.Marshal(namespace)
	if err != nil {
		return fmt.Errorf("encode namespace: %w", err)
	}

	wired, err := insertBeforeAnchor(stripWiring(file.text),
		fmt.Sprintf("require('./%s').install({ namespace: %s }) %s", FileName, quoted, marker))
	if err != nil {
		return fmt.Errorf("%s: %w", serverJS, err)
	}

	err = os.WriteFile(filepath.Join(appDir, FileName), Source, handlerPerm)
	if err != nil {
		return fmt.Errorf("write %s: %w", FileName, err)
	}

	return writeIfChanged(serverJS, file.text, wired, file.mode)
}

// Unwire removes what Wire added, if anything. A tree that was never wired
// (or has no server.js at all) is left exactly as it is.
func Unwire(appDir string) error {
	serverJS := filepath.Join(appDir, "server.js")

	file, err := readServerJS(serverJS)

	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return err
	default:
		err = writeIfChanged(serverJS, file.text, stripWiring(file.text), file.mode)
		if err != nil {
			return err
		}
	}

	err = os.Remove(filepath.Join(appDir, FileName))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove %s: %w", FileName, err)
	}

	return nil
}

// IsWired reports whether appDir's server.js registers the handler.
func IsWired(appDir string) bool {
	file, err := readServerJS(filepath.Join(appDir, "server.js"))

	return err == nil && strings.Contains(file.text, marker)
}

// serverJSFile is server.js's text and permission bits, kept on rewrite.
type serverJSFile struct {
	text string
	mode os.FileMode
}

func readServerJS(path string) (serverJSFile, error) {
	info, err := os.Stat(path)
	if err != nil {
		return serverJSFile{text: "", mode: 0}, fmt.Errorf("read %s: %w", path, err)
	}

	// #nosec G304 -- the standalone server.js `next build` just wrote.
	raw, err := os.ReadFile(path)
	if err != nil {
		return serverJSFile{text: "", mode: 0}, fmt.Errorf("read %s: %w", path, err)
	}

	return serverJSFile{text: string(raw), mode: info.Mode().Perm()}, nil
}

func writeIfChanged(path, before, after string, mode os.FileMode) error {
	if before == after {
		return nil
	}

	err := os.WriteFile(path, []byte(after), mode)
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}

	return nil
}

// stripWiring drops every line Wire added.
func stripWiring(text string) string {
	lines := strings.SplitAfter(text, "\n")
	kept := lines[:0]

	for _, line := range lines {
		if !strings.Contains(line, marker) {
			kept = append(kept, line)
		}
	}

	return strings.Join(kept, "")
}

// insertBeforeAnchor puts line before the first line that is exactly
// nextAnchor. Both of Next's server.js flavors (CommonJS, and ESM with a
// createRequire'd require) define require by then.
func insertBeforeAnchor(text, line string) (string, error) {
	lines := strings.SplitAfter(text, "\n")
	for idx, current := range lines {
		if strings.TrimSpace(current) != nextAnchor {
			continue
		}

		out := make([]string, 0, len(lines)+1)
		out = append(out, lines[:idx]...)
		out = append(out, line+"\n")
		out = append(out, lines[idx:]...)

		return strings.Join(out, ""), nil
	}

	return "", ErrNoNextAnchor
}

// ValidateRedisURL checks a NEXTDEPLOY_REDIS_URL value the way the handler
// reads it: redis:// or rediss://, a host, an optional numeric /db. The
// error never repeats the URL, which may hold a password.
func ValidateRedisURL(raw string) error {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return fmt.Errorf("%w: not a URL (want redis://<private-ip>:6379)", ErrRedisURL)
	}

	if parsed.Scheme != "redis" && parsed.Scheme != "rediss" {
		return fmt.Errorf("%w: must start with redis:// or rediss:// (got %q)", ErrRedisURL, parsed.Scheme)
	}

	if parsed.Hostname() == "" {
		return fmt.Errorf("%w: no host (want redis://<private-ip>:6379)", ErrRedisURL)
	}

	return checkRedisPortAndDB(parsed)
}

// checkRedisPortAndDB checks the optional :port and /db of a Redis URL.
func checkRedisPortAndDB(parsed *url.URL) error {
	if port := parsed.Port(); port != "" {
		n, portErr := strconv.Atoi(port)
		if portErr != nil || n < 1 || n > 65535 {
			return fmt.Errorf("%w: port must be 1-65535", ErrRedisURL)
		}
	}

	db := strings.TrimPrefix(parsed.Path, "/")
	if db != "" {
		n, dbErr := strconv.Atoi(db)
		if dbErr != nil || n < 0 {
			return fmt.Errorf("%w: the database after the host must be a number (got /%s)", ErrRedisURL, db)
		}
	}

	return nil
}
