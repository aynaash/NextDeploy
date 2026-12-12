// Command docfacts prints the facts the docs are allowed to claim, read from
// the real code rather than from anyone's memory of it:
//
//   - every nextdeploy.yml key, from the yaml tags on config.NextDeployConfig
//   - every CLI command and its flags, from the cobra command tree
//   - every MCP tool name, from the MCP server's tool list
//
// frontend/scripts/verify-docs.mjs reads this JSON and checks every config
// key, command, flag and tool name mentioned in the docs against it.
//
//	go run ./tools/docfacts > facts.json
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"reflect"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/aynaash/nextdeploy/v3/cli/cmd"
	"github.com/aynaash/nextdeploy/v3/shared/config"
)

type command struct {
	Path     string   `json:"path"`     // "nextdeploy ship".
	Aliases  []string `json:"aliases"`  // alternative names for the last word.
	Flags    []string `json:"flags"`    // "--env", "-e", including inherited flags.
	Runnable bool     `json:"runnable"` // false for pure parent commands.
	HasSubs  bool     `json:"hasSubs"`
	Hidden   bool     `json:"hidden"`
}

type facts struct {
	ConfigKeys []string  `json:"configKeys"` // "app.resources.memory_max", "servers[].key_path", "x.*" for maps.
	OpenKeys   []string  `json:"openKeys"`   // paths below which any key is allowed (map[string]interface{} etc.)
	Commands   []command `json:"commands"`
	MCPTools   []string  `json:"mcpTools"`
}

func main() {
	os.Exit(run(os.Stdout, os.Stderr))
}

// run writes the facts to stdout and returns the exit code. A failure is
// printed to stderr: verify-docs.mjs only sees the exit code, so a silent
// exit 1 left nothing to debug.
func run(stdout, stderr io.Writer) int {
	all := buildFacts()

	err := writeFacts(stdout, &all)
	if err != nil {
		// If stderr is broken too there is nowhere left to report; the
		// exit code still says it failed.
		_, printErr := fmt.Fprintln(stderr, "docfacts:", err)
		if printErr != nil {
			return 1
		}

		return 1
	}

	return 0
}

// buildFacts collects config keys, the command tree and MCP tool names.
func buildFacts() facts {
	keys, open := configKeys(reflect.TypeFor[config.NextDeployConfig]())

	// Cobra adds `help`, `completion` and --version lazily at Execute time;
	// add them now so the docs may mention them.
	root := cmd.RootCommand()
	root.InitDefaultHelpCmd()
	root.InitDefaultCompletionCmd()

	var commands []command

	walkCommand(root, &commands)

	return facts{
		ConfigKeys: keys,
		OpenKeys:   open,
		Commands:   commands,
		MCPTools:   cmd.MCPToolNames(),
	}
}

// writeFacts encodes the facts as indented JSON.
func writeFacts(writer io.Writer, all *facts) error {
	enc := json.NewEncoder(writer)
	enc.SetIndent("", "  ")

	err := enc.Encode(all)
	if err != nil {
		return fmt.Errorf("encode facts: %w", err)
	}

	return nil
}

// configKeys returns every yaml key path under root (sorted) and the paths
// below which any key is allowed.
func configKeys(root reflect.Type) (keys, open []string) {
	walk := &typeWalker{keys: map[string]bool{}, open: map[string]bool{}, seen: map[reflect.Type]bool{}}
	walk.walkType(root, "")

	return sortedKeys(walk.keys), sortedKeys(walk.open)
}

// typeWalker records yaml key paths while walking a config type.
type typeWalker struct {
	keys map[string]bool       // every key path.
	open map[string]bool       // paths below which any key is allowed.
	seen map[reflect.Type]bool // structs on the current path, to stop recursion.
}

func (w *typeWalker) walkType(typ reflect.Type, prefix string) {
	for typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}

	switch typ.Kind() { //nolint:exhaustive // only container kinds hold keys; default covers scalars.
	case reflect.Struct:
		w.walkStruct(typ, prefix)
	case reflect.Slice, reflect.Array:
		w.walkType(typ.Elem(), prefix+"[]")
	case reflect.Map:
		w.walkMap(typ, prefix)
	case reflect.Interface:
		if prefix != "" {
			w.open[prefix] = true
		}
	default:
		// Scalars carry no nested keys.
	}
}

func (w *typeWalker) walkStruct(typ reflect.Type, prefix string) {
	if w.seen[typ] {
		return // recursive type; the keys are already recorded at the first level.
	}

	w.seen[typ] = true
	defer delete(w.seen, typ)

	for field := range typ.Fields() {
		if field.IsExported() {
			w.walkField(&field, prefix)
		}
	}
}

func (w *typeWalker) walkField(field *reflect.StructField, prefix string) {
	name, inline := yamlName(field)
	if name == "-" {
		return
	}

	if inline || (field.Anonymous && name == "") {
		w.walkType(field.Type, prefix)

		return
	}

	if name == "" {
		name = strings.ToLower(field.Name) // yaml.v3 default.
	}

	path := join(prefix, name)
	w.keys[path] = true
	w.walkType(field.Type, path)
}

func (w *typeWalker) walkMap(typ reflect.Type, prefix string) {
	elem := typ.Elem()
	for elem.Kind() == reflect.Pointer {
		elem = elem.Elem()
	}

	if elem.Kind() == reflect.Interface {
		w.open[prefix] = true

		return
	}

	// The user picks the map's keys (app.csp.allow.script-src), so any one
	// is a key; a struct value then adds its fields below it.
	w.keys[prefix+".*"] = true
	w.walkType(typ.Elem(), prefix+".*")
}

func yamlName(field *reflect.StructField) (name string, inline bool) {
	tag := field.Tag.Get("yaml")

	parts := strings.Split(tag, ",")
	for _, opt := range parts[1:] {
		if opt == "inline" {
			inline = true
		}
	}

	return parts[0], inline
}

func join(prefix, name string) string {
	if prefix == "" {
		return name
	}

	return prefix + "." + name
}

func walkCommand(cobraCmd *cobra.Command, out *[]command) {
	cobraCmd.InitDefaultHelpFlag()
	cobraCmd.InitDefaultVersionFlag()

	flagSet := map[string]bool{}
	add := func(fl *pflag.Flag) {
		flagSet["--"+fl.Name] = true
		if fl.Shorthand != "" {
			flagSet["-"+fl.Shorthand] = true
		}
	}
	cobraCmd.Flags().VisitAll(add)
	cobraCmd.InheritedFlags().VisitAll(add)
	cobraCmd.PersistentFlags().VisitAll(add)

	flagSet["--help"], flagSet["-h"] = true, true

	*out = append(*out, command{
		Path:     cobraCmd.CommandPath(),
		Aliases:  cobraCmd.Aliases,
		Flags:    sortedKeys(flagSet),
		Runnable: cobraCmd.Runnable(),
		HasSubs:  cobraCmd.HasSubCommands(),
		Hidden:   cobraCmd.Hidden,
	})
	for _, sub := range cobraCmd.Commands() {
		walkCommand(sub, out)
	}
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}

	slices.Sort(out)

	return out
}
