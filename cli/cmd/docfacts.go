package cmd

import "github.com/spf13/cobra"

// RootCommand exposes the CLI command tree to tools that read it without
// running it, such as tools/docfacts, which checks the docs against the real
// commands and flags.
func RootCommand() *cobra.Command { return newRootCmd() }

// MCPToolNames returns the names of the tools the MCP server registers, in
// registration order.
func MCPToolNames() []string {
	tools := getMCPTools()

	names := make([]string, 0, len(tools))
	for _, t := range tools {
		names = append(names, t.Name)
	}

	return names
}
