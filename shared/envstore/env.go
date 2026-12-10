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

// parseEnvLine splits one dotenv line into a trimmed key and value. Blank
// lines, # comments and lines without `=` report ok=false.
func parseEnvLine(raw string) (key, value string, ok bool) {
	line := strings.TrimSpace(raw)
	if line == "" || strings.HasPrefix(line, "#") {
		return "", "", false
	}

	parts := strings.SplitN(line, "=", keyValueParts)
	if len(parts) != keyValueParts {
		return "", "", false
	}

	return strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1]), true
}
