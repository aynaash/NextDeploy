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
	"os"
	"reflect"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/aynaash/nextdeploy/cli/cmd"
	"github.com/aynaash/nextdeploy/shared/config"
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
	f := facts{MCPTools: cmd.MCPToolNames()}

	keys := map[string]bool{}
	open := map[string]bool{}
	walkType(reflect.TypeFor[config.NextDeployConfig](), "", keys, open, map[reflect.Type]bool{})
	f.ConfigKeys = sortedKeys(keys)
	f.OpenKeys = sortedKeys(open)

	// Cobra adds `help`, `completion` and --version lazily at Execute time;
	// add them now so the docs may mention them.
	root := cmd.RootCommand()
	root.InitDefaultHelpCmd()
	root.InitDefaultCompletionCmd()
	walkCommand(root, &f.Commands)

	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")

	err := enc.Encode(f)
	if err != nil {
		os.Exit(1)
	}
}

func walkType(t reflect.Type, prefix string, keys, open map[string]bool, seen map[reflect.Type]bool) {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}

	switch t.Kind() {
	case reflect.Struct:
		if seen[t] {
			return // recursive type; the keys are already recorded at the first level.
		}

		seen[t] = true
		defer delete(seen, t)

		for field := range t.Fields() {
			field := field
			if !field.IsExported() {
				continue
			}

			name, inline := yamlName(field)
			if name == "-" {
				continue
			}

			if inline || (field.Anonymous && name == "") {
				walkType(field.Type, prefix, keys, open, seen)

				continue
			}

			if name == "" {
				name = strings.ToLower(field.Name) // yaml.v3 default.
			}

			path := join(prefix, name)
			keys[path] = true
			walkType(field.Type, path, keys, open, seen)
		}
	case reflect.Slice, reflect.Array:
		walkType(t.Elem(), prefix+"[]", keys, open, seen)
	case reflect.Map:
		elem := t.Elem()
		for elem.Kind() == reflect.Pointer {
			elem = elem.Elem()
		}

		if elem.Kind() == reflect.Interface {
			open[prefix] = true

			return
		}

		walkType(t.Elem(), prefix+".*", keys, open, seen)
	case reflect.Interface:
		if prefix != "" {
			open[prefix] = true
		}
	}
}

func yamlName(f reflect.StructField) (name string, inline bool) {
	tag := f.Tag.Get("yaml")

	parts := strings.Split(tag, ",")
	for _, p := range parts[1:] {
		if p == "inline" {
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

func walkCommand(c *cobra.Command, out *[]command) {
	c.InitDefaultHelpFlag()
	c.InitDefaultVersionFlag()

	flagSet := map[string]bool{}
	add := func(fl *pflag.Flag) {
		flagSet["--"+fl.Name] = true
		if fl.Shorthand != "" {
			flagSet["-"+fl.Shorthand] = true
		}
	}
	c.Flags().VisitAll(add)
	c.InheritedFlags().VisitAll(add)
	c.PersistentFlags().VisitAll(add)

	flagSet["--help"], flagSet["-h"] = true, true

	*out = append(*out, command{
		Path:     c.CommandPath(),
		Aliases:  c.Aliases,
		Flags:    sortedKeys(flagSet),
		Runnable: c.Runnable(),
		HasSubs:  c.HasSubCommands(),
		Hidden:   c.Hidden,
	})
	for _, sub := range c.Commands() {
		walkCommand(sub, out)
	}
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}

	sort.Strings(out)

	return out
}
