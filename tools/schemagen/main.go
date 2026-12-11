// Command schemagen writes nextdeploy.schema.json from the Go types that
// decode nextdeploy.yml (config.NextDeployConfig in shared/config).
//
// Keys and types come from the yaml struct tags, by reflection. Descriptions
// come from the doc and line comments on the fields, parsed from the source.
// Enums, patterns, bounds, defaults and required keys come from the table in
// overrides.go: each entry names the Go validator or constant it mirrors, and
// the tests check that the schema and the Go loader agree on every one.
//
// The loader decodes with yaml KnownFields(true), so every object in the
// schema has additionalProperties: false.
//
//	go generate ./shared/config   # or: mage schema, or: go run ./tools/schemagen
package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

const (
	// schemaFile is the output, relative to the repository root.
	schemaFile = "nextdeploy.schema.json"
	// configDir holds the config types, relative to the repository root.
	configDir = "shared/config"
	// regenerateHint is what a developer runs when the committed schema is stale.
	regenerateHint = "go generate ./shared/config (or: mage schema)"
	// schemaFileMode is the mode of the written schema; it is not secret.
	schemaFileMode = 0o644
)

var errNoModuleRoot = errors.New("no go.mod found above the working directory")

func main() {
	os.Exit(run(os.Stderr))
}

// run regenerates the schema in the repository root and returns the exit
// code. Failures are printed to stderr.
func run(stderr io.Writer) int {
	err := regenerate()
	if err != nil {
		// If stderr is broken too there is nowhere left to report; the exit
		// code still says it failed.
		_, printErr := fmt.Fprintln(stderr, "schemagen:", err)
		if printErr != nil {
			return 1
		}

		return 1
	}

	return 0
}

// regenerate finds the repository root and writes the schema there.
func regenerate() error {
	wd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("working directory: %w", err)
	}

	root, err := moduleRoot(wd)
	if err != nil {
		return err
	}

	data, err := generate(root)
	if err != nil {
		return err
	}

	// #nosec G306 -- a public schema, not a secret.
	err = os.WriteFile(filepath.Join(root, schemaFile), data, schemaFileMode)
	if err != nil {
		return fmt.Errorf("write %s: %w", schemaFile, err)
	}

	return nil
}

// moduleRoot walks up from dir to the directory holding go.mod.
func moduleRoot(dir string) (string, error) {
	for {
		_, err := os.Stat(filepath.Join(dir, "go.mod"))
		if err == nil {
			return dir, nil
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errNoModuleRoot
		}

		dir = parent
	}
}
