package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"

	"gopkg.in/yaml.v3"
)

var envPlaceholderRe = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(?::-(.*?))?\}`)

// expandConfigEnv expands `${VAR}` and `${VAR:-default}` placeholders in raw
// YAML bytes before decoding. When `VAR` is unset and no `:-default` was
// supplied, the original `${VAR}` placeholder is preserved so downstream
// validators (such as ValidateServers) can report unresolved variables clearly.
func expandConfigEnv(raw []byte) []byte {
	return envPlaceholderRe.ReplaceAllFunc(raw, func(match []byte) []byte {
		sub := envPlaceholderRe.FindSubmatch(match)

		name := string(sub[1])
		if val, ok := os.LookupEnv(name); ok && val != "" {
			return []byte(val)
		}

		if bytes.Contains(match, []byte(":-")) {
			return sub[2]
		}

		return match
	})
}

func Save(cfg *NextDeployConfig, path string) error {
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return err
	}

	return os.WriteFile(path, data, 0o600)
}

func Load() (*NextDeployConfig, error) {
	return LoadFromPath(ConfigFile)
}

// LoadFromPath reads, expands ${ENV_VAR} placeholders, strictly decodes
// (KnownFields(true)), normalizes Cloudflare shorthand bindings, and validates
// a nextdeploy.yml file.
func LoadFromPath(path string) (*NextDeployConfig, error) {
	data, err := os.ReadFile(path) // #nosec G304 — caller-supplied config file path
	if err != nil {
		return nil, fmt.Errorf("%s Config file not found: %w", EmojiWarning, err)
	}

	expanded := expandConfigEnv(data)

	var cfg NextDeployConfig

	dec := yaml.NewDecoder(bytes.NewReader(expanded))
	dec.KnownFields(true)

	if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s Invalid config format in %s: %w\nHint: check field names against nextdeploy.yml schema", EmojiWarning, path, err)
	}

	// Validate the app identifier at the earliest boundary that has it. The
	// daemon enforces the same rule, but only after a build, a multi-MB upload
	// and an SSH round-trip — by which point the error is attributed to the
	// wrong layer and the value has already been baked into an artifact.
	if err := ValidateAppName(cfg.App.Name); err != nil {
		return nil, err
	}

	normalizeCloudflareShortcuts(&cfg)

	if err := ValidateCloudflareConfig(&cfg); err != nil {
		return nil, err
	}

	resolveServers(&cfg)

	fmt.Fprintf(os.Stderr, "%s Configuration loaded successfully\n", EmojiSuccess)

	return &cfg, nil
}
