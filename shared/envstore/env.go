// Package envstore reads dotenv files.
package envstore

import (
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/aynaash/nextdeploy/v3/shared"
)

// dotenvLineRE is the LINE pattern of the dotenv package (v16), which
// @next/env uses to load .env files for `next dev` and `next build`. Reading
// files the same way keeps the values deployed as secrets identical to the
// ones the app saw locally. Group 1 is the key, group 2 the raw value.
var dotenvLineRE = regexp.MustCompile(
	`(?m)^\s*(?:export\s+)?([\w.-]+)(?:\s*=\s*?|:\s+?)` +
		`(\s*'(?:\\'|[^'])*'|\s*"(?:\\"|[^"])*"|\s*` + "`(?:\\\\`|[^`])*`" + `|[^#\r\n]+)?` +
		`\s*(?:#.*)?$`)

// dotenvGroups is the number of submatches dotenvLineRE returns: the whole
// match, the key and the value.
const dotenvGroups = 3

// storeLogger returns the package logger.
func storeLogger() *shared.Logger {
	return shared.PackageLogger("ENV", "🌱 ENV")
}

// ReadEnvFile parses a dotenv-format file the way Next.js does and returns a
// flat map: `export` prefixes are dropped, quotes are removed (a quoted
// value may span lines), double-quoted values expand \n and \r, and an
// unquoted value ends at a # comment. Lines that are not assignments are
// skipped. The caller is responsible for the file path.
func ReadEnvFile(filename string) (map[string]string, error) {
	storeLogger().Debug("Reading env file: %v", filename)

	// #nosec G304
	data, err := os.ReadFile(filename)
	if err != nil {
		// Wrapped with %w: callers test for a missing file with
		// errors.Is(err, fs.ErrNotExist), which sees through the wrap.
		return nil, fmt.Errorf("read env file: %w", err)
	}

	return parseDotenv(string(data)), nil
}

// parseDotenv is dotenv's parse(): later assignments of a key win.
func parseDotenv(src string) map[string]string {
	pairs := Pairs(src)

	env := make(map[string]string, len(pairs))
	for _, pair := range pairs {
		env[pair[0]] = pair[1]
	}

	return env
}

// Pairs returns the assignments in dotenv source src as key, value pairs in
// file order, read the way Next.js reads .env files (see ReadEnvFile). A key
// assigned twice appears once, where it was first assigned, with its last
// value, as dotenv keeps it. Parse the whole file, not line by line: a
// quoted value may span lines (a PEM key).
func Pairs(src string) [][2]string {
	src = strings.ReplaceAll(src, "\r\n", "\n")
	src = strings.ReplaceAll(src, "\r", "\n")

	var pairs [][2]string

	index := make(map[string]int)

	for _, match := range dotenvLineRE.FindAllStringSubmatch(src, -1) {
		if len(match) != dotenvGroups {
			continue
		}

		key, value := match[1], dotenvValue(match[2])
		if i, seen := index[key]; seen {
			pairs[i][1] = value

			continue
		}

		index[key] = len(pairs)
		pairs = append(pairs, [2]string{key, value})
	}

	return pairs
}

// dotenvValue trims a raw value, removes matching surrounding quotes, and
// expands \n and \r escapes in a double-quoted value.
func dotenvValue(raw string) string {
	value := strings.TrimSpace(raw)
	if len(value) < len(`""`) {
		return value
	}

	quote := value[0]
	if !strings.ContainsRune("'\"`", rune(quote)) || value[len(value)-1] != quote {
		return value
	}

	value = value[1 : len(value)-1]
	if quote == '"' {
		value = strings.NewReplacer(`\n`, "\n", `\r`, "\r").Replace(value)
	}

	return value
}
