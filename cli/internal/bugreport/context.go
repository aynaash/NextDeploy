package bugreport

import (
	"bytes"
	"cmp"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/aynaash/nextdeploy/v3/shared"
	"github.com/aynaash/nextdeploy/v3/shared/agenttrace"
	"github.com/aynaash/nextdeploy/v3/shared/config"
	"github.com/aynaash/nextdeploy/v3/shared/envstore"
	"github.com/aynaash/nextdeploy/v3/shared/secenv"
	"github.com/aynaash/nextdeploy/v3/shared/sensitive"
)

// Areas of the bug report template's "target" dropdown
// (.github/ISSUE_TEMPLATE/bug_report.yml). The values must match its options.
const (
	AreaVPS        = "VPS (Caddy + nextdeployd)"
	AreaAWS        = "AWS Serverless (Lambda + S3 + CloudFront)"
	AreaCloudflare = "Cloudflare Workers (R2 + nextcompile)"
	AreaCLI        = "CLI / Local Build / Scaffolding"
)

// Size caps for what the server attaches.
const (
	maxConfigBytes = 4000
	maxBriefBytes  = 2500
	minHostLen     = 4
	// yamlIndent is nextdeploy.yml's own indentation.
	yamlIndent = 2
)

// configNotAttached explains a nextdeploy.yml that could not be read safely.
const configNotAttached = "(nextdeploy.yml did not parse, so it is not attached)"

// Context is what the MCP server attaches to a report. The agent writes none
// of it.
type Context struct {
	Version     string
	Platform    string
	Area        string
	TargetType  string
	Environment string
	// Config is nextdeploy.yml with secrets, env values and comments removed.
	Config     string
	Checkpoint string
	LastEvent  string
	Brief      string
}

// dotenvFiles are the files a project keeps local secrets in, relative to
// the project. Their values are only read to be redacted.
func dotenvFiles() []string {
	return []string{
		".env", ".env.local", ".env.production", ".env.production.local",
		filepath.Join(".nextdeploy", ".env"),
	}
}

// Collect gathers the report context for the project in dir and a Redactor
// for it. Along the way it registers the project's local secret values (the
// .env files, secret-like values in nextdeploy.yml and in the server's own
// environment) with the sensitive registry, so Scrub removes them.
func Collect(dir string) (Context, *Redactor) {
	hosts := registerLocalSecrets(dir)

	cfg := readConfig(dir)
	hosts = append(hosts, cfg.hosts...)

	home, err := os.UserHomeDir()
	if err != nil {
		home = ""
	}

	redactor := NewRedactor(hosts, dir, home)

	return Context{
		Version:     shared.Version,
		Platform:    runtime.GOOS + "/" + runtime.GOARCH,
		Area:        cfg.area,
		TargetType:  cfg.targetType,
		Environment: cfg.environment,
		Config:      redactor.Scrub(cfg.sanitized),
		Checkpoint:  redactor.Scrub(latestCheckpoint(dir)),
		LastEvent:   redactor.Scrub(lastEvent(dir)),
		Brief:       redactor.Scrub(latestBrief(dir)),
	}, redactor
}

// registerLocalSecrets registers the values of the project's dotenv files and
// the secret-like variables of this process with the sensitive registry, and
// returns the hosts and domains those files name (VPS_HOST=...).
func registerLocalSecrets(dir string) []string {
	var hosts []string

	for _, name := range dotenvFiles() {
		// Read directly, not with envstore.ReadEnvFile, which logs each path.
		data, err := os.ReadFile(filepath.Clean(filepath.Join(dir, name)))
		if err != nil {
			continue // most projects have only some of them.
		}

		values := map[string]string{}
		for _, pair := range envstore.Pairs(string(data)) {
			values[pair[0]] = pair[1]
		}

		secenv.RegisterSecrets(values)

		for key, value := range values {
			upper := strings.ToUpper(key)
			if strings.Contains(upper, "HOST") || strings.Contains(upper, "DOMAIN") {
				hosts = append(hosts, hostOf(value))
			}
		}
	}

	for _, pair := range os.Environ() {
		key, value, _ := strings.Cut(pair, "=")
		if secenv.IsLikelySecret(key) {
			sensitive.RegisterCredential(value)
		}
	}

	return hosts
}

// projectConfig is what a report needs from nextdeploy.yml.
type projectConfig struct {
	sanitized   string
	area        string
	targetType  string
	environment string
	hosts       []string
}

// readConfig reads nextdeploy.yml in dir without expanding ${VAR}
// placeholders (their values may be secrets) and without validating it (a
// report is often about a config NextDeploy mishandled).
func readConfig(dir string) projectConfig {
	out := projectConfig{sanitized: "", area: AreaCLI, targetType: "", environment: "", hosts: nil}

	data, err := os.ReadFile(filepath.Clean(filepath.Join(dir, config.ConfigFile)))
	if err != nil {
		return out
	}

	var doc yaml.Node

	err = yaml.Unmarshal(data, &doc)
	if err != nil || len(doc.Content) == 0 {
		out.sanitized = configNotAttached

		return out
	}

	root := doc.Content[0]
	out.area, out.targetType = targetArea(root)
	out.environment = scalarAt(root, "app", "environment")

	collector := &configCollector{hosts: nil}
	collector.sanitize(root, "")
	out.hosts = collector.hosts
	out.sanitized = capTail(renderNode(&doc), maxConfigBytes)

	return out
}

// renderNode encodes a sanitized YAML document. A node yaml cannot encode
// gives the configNotAttached note instead.
func renderNode(node *yaml.Node) string {
	var buf bytes.Buffer

	encoder := yaml.NewEncoder(&buf)
	encoder.SetIndent(yamlIndent)

	err := encoder.Encode(node)
	if err != nil {
		return configNotAttached
	}

	return strings.TrimSpace(buf.String())
}

// targetArea maps target_type and serverless.provider to the template's
// dropdown option and a short target name.
func targetArea(root *yaml.Node) (area, target string) {
	targetType := strings.ToLower(cmp.Or(scalarAt(root, "target_type"), scalarAt(root, "target")))
	provider := strings.ToLower(scalarAt(root, "serverless", "provider"))

	switch {
	case provider == config.ProviderAWS:
		return AreaAWS, config.ProviderAWS
	case provider == config.ProviderCloudflare:
		return AreaCloudflare, config.ProviderCloudflare
	case targetType == config.TargetServerless:
		return AreaCLI, config.TargetServerless
	default:
		return AreaVPS, config.TargetVPS
	}
}

// scalarAt returns the scalar at path under a mapping node, or "".
func scalarAt(node *yaml.Node, path ...string) string {
	for _, key := range path {
		node = mappingValue(node, key)
		if node == nil {
			return ""
		}
	}

	if node.Kind != yaml.ScalarNode {
		return ""
	}

	return strings.TrimSpace(node.Value)
}

// mappingValue returns the value of key in a mapping node, or nil.
func mappingValue(node *yaml.Node, key string) *yaml.Node {
	if node.Kind != yaml.MappingNode {
		return nil
	}

	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			return node.Content[i+1]
		}
	}

	return nil
}

// configCollector sanitizes a nextdeploy.yml tree and gathers its hosts.
type configCollector struct {
	hosts []string
}

// envBlockKeys hold environment values, which a report never carries.
func envBlockKeys() []string {
	return []string{"environment", "env", "vars", "variables", "secrets", "build_args"}
}

// keptEnvKeys are the keys inside an env block whose values are names, not
// values, and stay readable.
func keptEnvKeys() []string {
	return []string{"name", "provider", "secret"}
}

// hostishKeys mark a key whose values are hosts or domains.
func hostishKeys() []string {
	return []string{"host", "domain", "zone", "route", "origin", "url", "pattern"}
}

// sanitize removes comments everywhere, replaces the values of secret-like
// keys and of environment blocks with a placeholder (registering them for
// redaction), and records the hosts found under host-like keys. hostKey is
// the nearest host-like key above node, or "".
func (c *configCollector) sanitize(node *yaml.Node, hostKey string) {
	clearComments(node)

	switch node.Kind {
	case yaml.MappingNode:
		c.sanitizeMapping(node, hostKey)
	case yaml.ScalarNode:
		if hostKey != "" {
			c.hosts = append(c.hosts, hostOf(node.Value))
		}
	case yaml.DocumentNode, yaml.SequenceNode, yaml.AliasNode:
		// An alias has no content: its anchor is sanitized where it is defined.
		for _, child := range node.Content {
			c.sanitize(child, hostKey)
		}
	default: // yaml.v3 has no other kinds.
	}
}

// sanitizeMapping is sanitize for each key and value of a mapping.
func (c *configCollector) sanitizeMapping(node *yaml.Node, hostKey string) {
	for i := 0; i+1 < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		clearComments(key)

		lower := strings.ToLower(key.Value)

		switch {
		case isSecretKey(key.Value):
			redactTree(value, nil)
		case slices.Contains(envBlockKeys(), lower) && value.Kind != yaml.ScalarNode:
			redactTree(value, keptEnvKeys())
		case containsAny(lower, hostishKeys()):
			c.sanitize(value, lower)
		default:
			c.sanitize(value, hostKey)
		}
	}
}

// clearComments drops a node's comments, which may hold anything.
func clearComments(node *yaml.Node) {
	node.HeadComment, node.LineComment, node.FootComment = "", "", ""
}

// isSecretKey reports whether a nextdeploy.yml key holds a credential.
func isSecretKey(key string) bool {
	lower := strings.ToLower(key)

	return secenv.IsLikelySecret(key) || slices.Contains([]string{
		"password", "ssh_key", "key_passphrase", "account_id", "secret_key", "access_key", "api_key",
	}, lower)
}

// redactTree replaces every scalar under node with the placeholder, except
// the values of the keys in keep, and registers each replaced value as a
// credential. Comments go too.
func redactTree(node *yaml.Node, keep []string) {
	clearComments(node)

	switch node.Kind {
	case yaml.ScalarNode:
		sensitive.RegisterCredential(node.Value)
		node.Value, node.Tag, node.Style = redactedValue, "!!str", 0
	case yaml.MappingNode:
		for i := 0; i+1 < len(node.Content); i += 2 {
			key, value := node.Content[i], node.Content[i+1]
			clearComments(key)

			if value.Kind == yaml.ScalarNode && slices.Contains(keep, strings.ToLower(key.Value)) {
				continue
			}

			redactTree(value, keep)
		}
	case yaml.DocumentNode, yaml.SequenceNode:
		for _, child := range node.Content {
			redactTree(child, keep)
		}
	case yaml.AliasNode:
		// A secret given through an alias: redact the anchor it names.
		redactTree(node.Alias, keep)
	default: // yaml.v3 has no other kinds.
	}
}

// containsAny reports whether text contains any of words.
func containsAny(text string, words []string) bool {
	for _, word := range words {
		if strings.Contains(text, word) {
			return true
		}
	}

	return false
}

// hostOf returns the host in a value that names one: a URL, host:port, a
// route pattern such as *.example.com/api/*, or a bare host or IP. Values
// that are not hosts (no dot, a ${VAR} placeholder) give "".
func hostOf(value string) string {
	value = strings.TrimSpace(value)
	if strings.Contains(value, "${") {
		return ""
	}

	if strings.Contains(value, "://") {
		parsed, err := url.Parse(value)
		if err != nil {
			return ""
		}

		value = parsed.Hostname()
	}

	value, _, _ = strings.Cut(value, "/")
	value = strings.TrimPrefix(value, "*.")

	if host, _, found := strings.Cut(value, ":"); found && !strings.Contains(host, "[") {
		value = host
	}

	if len(value) < minHostLen || !strings.Contains(value, ".") {
		return ""
	}

	return value
}

// latestCheckpoint summarizes the newest .nextdeploy/trace checkpoint.
func latestCheckpoint(dir string) string {
	checkpoint, err := agenttrace.ReadLatestCheckpoint(dir)
	if err != nil {
		return ""
	}

	return fmt.Sprintf("objective: %s; unfinished: %s; last command: %s (exit %d)",
		checkpoint.Objective, checkpoint.UnfinishedWork, checkpoint.LastCommand, checkpoint.LastExitCode)
}

// lastEvent summarizes the newest event in .nextdeploy/trace (a ship
// outcome such as DEPLOY_FAILED, with its error).
func lastEvent(dir string) string {
	events, err := agenttrace.ReadEvents(dir)
	if err != nil || len(events) == 0 {
		return ""
	}

	event := events[len(events)-1]

	return fmt.Sprintf("%s at %s: target %s, environment %s, code %s, error %s, hint %s",
		event.Type, event.Timestamp.UTC().Format(time.RFC3339), event.Target, event.Environment,
		event.ErrorCode, event.ErrorMsg, event.FixHint)
}

// latestBrief returns the end of the newest takeover brief: the ship
// outcome (DEPLOY_FAILED, VERIFY_FAILED...) it ends with.
func latestBrief(dir string) string {
	path := filepath.Clean(filepath.Join(agenttrace.GetTraceDir(dir), agenttrace.LatestBriefFile))

	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}

	return capTail(string(data), maxBriefBytes)
}

// capTail keeps the last maxBytes of text, marking the cut.
func capTail(text string, maxBytes int) string {
	text = strings.TrimSpace(text)
	if len(text) <= maxBytes {
		return text
	}

	return "…(truncated)…\n" + strings.ToValidUTF8(text[len(text)-maxBytes:], "")
}
