// Package envstore reads dotenv files.
package envstore

import (
	"bufio"
	"fmt"
	"os"
	"strings"

	"github.com/aynaash/nextdeploy/v2/shared"
)

// keyValueParts is the number of parts in a KEY=VALUE line.
const keyValueParts = 2

// storeLogger returns the package logger.
func storeLogger() *shared.Logger {
	return shared.PackageLogger("ENV", "🌱 ENV")
}

// ReadEnvFile parses a dotenv-format file (KEY=VALUE per line, # comments
// supported, blank lines ignored) and returns a flat map. Lines without `=`
// are skipped silently. The caller is responsible for the file path.
func ReadEnvFile(filename string) (map[string]string, error) {
	// #nosec G304
	file, err := os.Open(filename)
	if err != nil {
		// Wrapped with %w: callers test for a missing file with
		// errors.Is(err, fs.ErrNotExist), which sees through the wrap.
		return nil, fmt.Errorf("read env file: %w", err)
	}

	logger := storeLogger()
	logger.Debug("Reading env file: %v", filename)

	defer func() {
		closeErr := file.Close()
		if closeErr != nil {
			logger.Error("Failed to close env file: %v", closeErr)
		}
	}()

	env := make(map[string]string)

	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		key, value, ok := parseEnvLine(scanner.Text())
		if ok {
			env[key] = value
		}
	}

	err = scanner.Err()
	if err != nil {
		return nil, fmt.Errorf("read env file %s: %w", filename, err)
	}

	return env, nil
}

// ParseLine splits one dotenv line into its key and value the way dotenv
// (and so `next dev`) reads it. Blank lines, # comments and lines without `=`
// report ok=false.
func ParseLine(raw string) (key, value string, ok bool) {
	return parseEnvLine(raw)
}

// parseEnvLine splits one dotenv line into a key and value. It drops a
// leading `export `, strips matching single or double quotes (expanding \n,
// \", \\ inside double quotes), and drops a ` #` comment after an unquoted
// value. Blank lines, # comments and lines without `=` report ok=false.
func parseEnvLine(raw string) (key, value string, ok bool) {
	line := strings.TrimSpace(raw)
	if line == "" || strings.HasPrefix(line, "#") {
		return "", "", false
	}

	parts := strings.SplitN(line, "=", keyValueParts)
	if len(parts) != keyValueParts {
		return "", "", false
	}

	key = strings.TrimSpace(parts[0])
	if rest, exported := strings.CutPrefix(key, "export "); exported {
		key = strings.TrimSpace(rest)
	}

	return key, parseEnvValue(strings.TrimSpace(parts[1])), true
}

// parseEnvValue unquotes a trimmed dotenv value. An unterminated quote is
// kept as written.
func parseEnvValue(value string) string {
	switch {
	case strings.HasPrefix(value, `"`):
		end := closingDoubleQuote(value)
		if end < 0 {
			return value
		}

		return unescapeDoubleQuoted(value[1 : end+1])
	case strings.HasPrefix(value, "'"):
		end := strings.IndexByte(value[1:], '\'')
		if end < 0 {
			return value
		}

		return value[1 : end+1]
	default:
		return stripInlineComment(value)
	}
}

// stripInlineComment cuts an unquoted value at a # that follows whitespace.
func stripInlineComment(value string) string {
	for i := 1; i < len(value); i++ {
		if value[i] == '#' && (value[i-1] == ' ' || value[i-1] == '\t') {
			return strings.TrimSpace(value[:i])
		}
	}

	return value
}

// closingDoubleQuote returns the index, relative to value[1:], of the
// unescaped " that closes value, or -1.
func closingDoubleQuote(value string) int {
	for i := 1; i < len(value); i++ {
		switch value[i] {
		case '\\':
			i++
		case '"':
			return i - 1
		default:
		}
	}

	return -1
}

// unescapeDoubleQuoted expands \n, \r, \t, \" and \\ in a double-quoted
// value. Any other backslash is kept.
func unescapeDoubleQuoted(inner string) string {
	return strings.NewReplacer(`\n`, "\n", `\r`, "\r", `\t`, "\t", `\"`, `"`, `\\`, `\`).Replace(inner)
}
