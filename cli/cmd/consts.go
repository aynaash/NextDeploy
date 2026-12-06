package cmd

// Deploy targets and providers, as written in nextdeploy.yml.
const (
	targetServerless   = "serverless"
	targetVPS          = "vps"
	providerAWS        = "aws"
	providerCloudflare = "cloudflare"
)

// cliName is the binary name users type.
const cliName = "nextdeploy"

// rootRuleWidth is the width of the help footer's rule lines.
const rootRuleWidth = 60

// envProduction is the environment used when nextdeploy.yml names none.
const envProduction = "production"

// flagJSON asks a command for machine-readable output.
const flagJSON = "--json"

// Command names. Each command's Use field and the MCP server (which runs the
// CLI as a child process) share these, so a rename can't split them.
const (
	cmdCheck    = "check"
	cmdInit     = "init"
	cmdLogs     = "logs"
	cmdMCP      = "mcp"
	cmdPlan     = "plan"
	cmdRollback = "rollback"
	cmdSecurity = "security"
	cmdShip     = "ship"
	cmdStatus   = "status"
	cmdTraffic  = "traffic"
	cmdVersion  = "version"
)
