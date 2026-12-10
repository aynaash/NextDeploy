package config

import (
	"bytes"
	"fmt"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// OutdatedPin is a version nextdeploy.yml pins that is older than the one
// NextDeploy is built and tested on.
type OutdatedPin struct {
	// Key is the dotted path of the setting, e.g.
	// serverless.cloudflare.compatibility_date.
	Key     string `json:"key"`
	Current string `json:"current"`
	Latest  string `json:"latest"`
	Advice  string `json:"advice"`
	Line    int    `json:"line"`

	column int
	style  yaml.Style
}

// pinRule says which setting a pin is and how to judge it.
type pinRule struct {
	path   []string
	latest string
	advice func(string) string
}

// providerCloudflare is serverless.provider for Cloudflare Workers.
const providerCloudflare = "cloudflare"

// pinRules are the settings FindOutdatedPins checks. Environment overrides
// can't set either, so only these exact paths count.
func pinRules() []pinRule {
	return []pinRule{
		{
			path:   []string{targetServerless, providerCloudflare, "compatibility_date"},
			latest: LatestCFCompatDate,
			advice: CFCompatDateAdvice,
		},
		{path: []string{targetServerless, "runtime"}, latest: LatestLambdaNodeRuntime, advice: LambdaRuntimeAdvice},
	}
}

// FindOutdatedPins returns every version raw (the bytes of a nextdeploy.yml)
// pins that is older than the latest NextDeploy tests, in file order. Values
// that are ${VAR} placeholders are skipped: they are set elsewhere.
func FindOutdatedPins(raw []byte) ([]OutdatedPin, error) {
	var doc yaml.Node

	err := yaml.Unmarshal(raw, &doc)
	if err != nil {
		return nil, fmt.Errorf("parse nextdeploy.yml: %w", err)
	}

	var pins []OutdatedPin

	walkScalars(&doc, nil, func(path []string, value *yaml.Node) {
		for _, rule := range pinRules() {
			if !slices.Equal(path, rule.path) || strings.Contains(value.Value, "${") {
				continue
			}

			advice := rule.advice(value.Value)
			if advice == "" {
				continue
			}

			pins = append(pins, OutdatedPin{
				Key: strings.Join(path, "."), Current: value.Value, Latest: rule.latest, Advice: advice,
				Line: value.Line, column: value.Column, style: value.Style,
			})
		}
	})

	return pins, nil
}

// FixOutdatedPins returns raw with every pin's value replaced by its latest
// version. Only the value changes: comments, quoting and layout are kept.
// pins must come from FindOutdatedPins on the same raw.
func FixOutdatedPins(raw []byte, pins []OutdatedPin) []byte {
	lines := bytes.SplitAfter(raw, []byte("\n"))

	for i := range pins {
		pin := &pins[i]
		if pin.Line < 1 || pin.Line > len(lines) {
			continue
		}

		lines[pin.Line-1] = replaceScalar(lines[pin.Line-1], pin)
	}

	return bytes.Join(lines, nil)
}

// replaceScalar swaps the pin's value at its column in line, keeping its
// quotes. It leaves line alone if the value isn't where the parser saw it.
func replaceScalar(line []byte, pin *OutdatedPin) []byte {
	start := pin.column - 1

	old, replacement := pin.Current, pin.Latest
	if pin.style == yaml.DoubleQuotedStyle || pin.style == yaml.SingleQuotedStyle {
		start++ // past the opening quote.
	}

	end := start + len(old)
	if start < 0 || end > len(line) || string(line[start:end]) != old {
		return line
	}

	return slices.Concat(line[:start], []byte(replacement), line[end:])
}

// walkScalars calls visit with the key path of every scalar mapping value
// under node. Sequences and aliases hold no setting FindOutdatedPins checks.
func walkScalars(node *yaml.Node, path []string, visit func([]string, *yaml.Node)) {
	if node.Kind == yaml.DocumentNode {
		for _, child := range node.Content {
			walkScalars(child, path, visit)
		}

		return
	}

	if node.Kind != yaml.MappingNode {
		return
	}

	for i := 0; i+1 < len(node.Content); i += yamlPairLen {
		key, value := node.Content[i], node.Content[i+1]
		childPath := append(slices.Clone(path), key.Value)

		if value.Kind == yaml.ScalarNode {
			visit(childPath, value)

			continue
		}

		walkScalars(value, childPath, visit)
	}
}
