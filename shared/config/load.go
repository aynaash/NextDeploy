package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"

	"gopkg.in/yaml.v3"
)

// configFileMode keeps nextdeploy.yml private: it can hold server credentials.
const configFileMode os.FileMode = 0o600

// targetServerless is the target_type for AWS Lambda and Cloudflare Workers.
const targetServerless = "serverless"

// invalidFormatMsg wraps every decode-time schema error with the file path and
// a hint; args are the warning emoji, the path, and the cause.
const invalidFormatMsg = "%s Invalid config format in %s: %w\n" +
	"Hint: check field names against nextdeploy.yml schema"

// yamlPairLen is the stride of a mapping node's Content: key node, value node.
const yamlPairLen = 2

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

// Save writes cfg to path as YAML with owner-only permissions. It is
// SaveConfig with the arguments the other way round.
func Save(cfg *NextDeployConfig, path string) error {
	return SaveConfig(path, cfg)
}

// Load reads and validates nextdeploy.yml from the current directory.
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

	cfg, err := decodeStrict(expandConfigEnv(data), path)
	if err != nil {
		return nil, err
	}

	// Validate the app identifier at the earliest boundary that has it. The
	// daemon enforces the same rule, but only after a build, a multi-MB upload
	// and an SSH round-trip — by which point the error is attributed to the
	// wrong layer and the value has already been baked into an artifact.
	err = ValidateAppName(cfg.App.Name)
	if err != nil {
		return nil, err
	}

	err = ValidateWAFConfig(cfg.App.WAF)
	if err != nil {
		return nil, err
	}

	normalizeCloudflareShortcuts(cfg)

	err = ValidateCloudflareConfig(cfg)
	if err != nil {
		return nil, err
	}

	err = ValidateDeployment(cfg.Deployment)
	if err != nil {
		return nil, err
	}

	err = ValidateIngress(cfg)
	if err != nil {
		return nil, err
	}

	resolveServers(cfg)

	fmt.Fprintf(os.Stderr, "%s Configuration loaded successfully\n", EmojiSuccess)

	return cfg, nil
}

// decodeStrict decodes doc rejecting unknown keys. An empty document decodes
// to the zero config. path only labels errors.
func decodeStrict(doc []byte, path string) (*NextDeployConfig, error) {
	var cfg NextDeployConfig

	dec := yaml.NewDecoder(bytes.NewReader(doc))
	dec.KnownFields(true)

	err := dec.Decode(&cfg)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf(invalidFormatMsg, EmojiWarning, path, err)
	}

	// KnownFields does not reach inside custom unmarshalers (yaml.v3's
	// Node.Decode starts a fresh, lenient decoder), so app.domain's block form
	// is checked by hand. The bytes just decoded, so this parse cannot fail.
	var root yaml.Node
	if yaml.Unmarshal(doc, &root) == nil {
		err = checkDomainKeys(&root)
		if err != nil {
			return nil, fmt.Errorf(invalidFormatMsg, EmojiWarning, path, err)
		}
	}

	return &cfg, nil
}

// checkDomainKeys rejects unknown keys in a block-form app.domain.
func checkDomainKeys(root *yaml.Node) error {
	if root.Kind == yaml.DocumentNode && len(root.Content) > 0 {
		root = root.Content[0]
	}

	domain := mappingValue(mappingValue(root, "app"), "domain")
	if domain == nil || domain.Kind != yaml.MappingNode {
		return nil
	}

	for i := 0; i+1 < len(domain.Content); i += yamlPairLen {
		key := domain.Content[i]
		if key.Value == "<<" || isDomainKey(key.Value) {
			continue
		}

		return newConfigError(ErrUnknownField,
			"line %d: field %s not found in app.domain (allowed: name, provider, dns, zone)", key.Line, key.Value)
	}

	return nil
}

// isDomainKey reports whether key is a field of DomainConfig's block form.
func isDomainKey(key string) bool {
	return slices.Contains([]string{"name", "provider", "dns", "zone"}, key)
}

// mappingValue returns the value node for key in a mapping node, or nil when
// node is not a mapping or has no such key.
func mappingValue(node *yaml.Node, key string) *yaml.Node {
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}

	for i := 0; i+1 < len(node.Content); i += yamlPairLen {
		if node.Content[i].Value == key {
			return node.Content[i+1]
		}
	}

	return nil
}
