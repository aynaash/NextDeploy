package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"github.com/aynaash/nextdeploy/v2/cli/internal/fleet"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

const (
	// cacheCmdName is the parent command's name.
	cacheCmdName = "cache"
	// cacheInitCmdName is `cache init`.
	cacheInitCmdName = "init"
	// yamlKeyDeployment and yamlKeySharedCache are the keys `cache init` sets.
	yamlKeyDeployment  = "deployment"
	yamlKeySharedCache = "shared_cache"
	// yamlChildIndent indents a key added under a new block mapping.
	yamlChildIndent = "  "
	// yamlKeyValuePairLen is the stride of a mapping node's Content.
	yamlKeyValuePairLen = 2
)

var (
	// errCacheFlowStyle refuses to rewrite `deployment: {…}` by hand.
	errCacheFlowStyle = errors.New("deployment is written in flow style ({...}); add shared_cache: redis to it by hand")
	// errCacheDisabled refuses to override an explicit shared_cache: none.
	errCacheDisabled = errors.New("deployment.shared_cache is set to none; change it to redis by hand if you mean it")
	// errCacheNotMapping means deployment is not a mapping at all.
	errCacheNotMapping = errors.New("deployment in nextdeploy.yml is not a mapping")
	// errCacheNeedsVPS refuses `cache init` on a serverless target.
	errCacheNeedsVPS = errors.New("`cache init` is for VPS targets; Cloudflare and AWS keep the cache in the platform")
	// errCacheEditCheck means the edited file did not come back with the cache on.
	errCacheEditCheck = errors.New("the edited nextdeploy.yml does not read back with shared_cache: redis")

	// standaloneOutputPattern finds `output: 'standalone'` in next.config.
	standaloneOutputPattern = regexp.MustCompile(`(?m)^[^/\n]*\boutput\s*:\s*['"]standalone['"]`)
)

// cacheInitReport is the `cache init --json` shape.
type cacheInitReport struct {
	// Changed is true when nextdeploy.yml was edited; false when the shared
	// cache was already on.
	Changed bool   `json:"changed"`
	Config  string `json:"config"`
	// Standalone is whether next.config sets output: 'standalone', which
	// the shared cache needs.
	Standalone bool `json:"standalone"`
	// NextSteps are the commands left to run, in order.
	NextSteps []string `json:"next_steps"`
}

// newCacheCmd is `nextdeploy cache`, with `init` under it.
func newCacheCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   cacheCmdName,
		Short: "Share the Next.js cache between servers (VPS)",
		Long: `Next.js keeps ISR pages and fetch/unstable_cache data in each server's own
memory and disk. On several servers that means revalidatePath on one server
leaves the others serving the old page. ` + "`cache init`" + ` turns on the shared
Redis cache for VPS builds and prints what is left to do.`,
	}

	cmd.AddCommand(newCacheInitCmd())
	registerExplain(cmd, cacheExplanation())

	return cmd
}

// cacheInitOptions holds the flags of one `cache init` invocation.
type cacheInitOptions struct {
	json bool
}

func newCacheInitCmd() *cobra.Command {
	opts := &cacheInitOptions{json: false}

	cmd := &cobra.Command{
		Use:   cacheInitCmdName,
		Short: "Turn on the shared Redis cache in nextdeploy.yml and print the next steps",
		Long: `Sets deployment.shared_cache: redis in nextdeploy.yml (only that line is
added; comments and layout are kept). The next VPS build then registers a
Redis cache handler in server.js, so every server reads and revalidates the
same cache. Redis itself is yours to run; the URL goes in as a secret:

  nextdeploy secrets set --all NEXTDEPLOY_REDIS_URL=redis://:<password>@<private-ip>:6379
  nextdeploy ship --all

Running it again changes nothing.`,
		Args: cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			return runCacheInit(os.Stdout, os.Stderr, *opts)
		},
	}

	cmd.Flags().BoolVar(&opts.json, "json", false, "Print the result as JSON")

	return cmd
}

// cacheInitNextSteps are the commands left after nextdeploy.yml is set,
// for rep (whose Standalone says whether next.config still needs changing).
func cacheInitNextSteps(rep *cacheInitReport) []string {
	steps := []string{
		"Run Redis on a private network the servers share (not on the public internet)",
		"nextdeploy secrets set --all " + fleet.RedisURLEnv + "=redis://:<password>@<private-ip>:6379",
	}

	if !rep.Standalone {
		steps = append(steps, "Set output: 'standalone' in next.config (the shared cache needs it)")
	}

	return append(steps, "nextdeploy ship --all")
}

// runCacheInit edits nextdeploy.yml and reports, as text or JSON.
func runCacheInit(stdout, stderr io.Writer, opts cacheInitOptions) error {
	rep, err := cacheInit()
	if err != nil {
		_, writeErr := fmt.Fprintf(stderr, "cache init: %v\n", err)
		if writeErr != nil {
			return fmt.Errorf("write cache init error: %w", writeErr)
		}

		return exitWith(1)
	}

	if opts.json {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")

		err = enc.Encode(rep)
		if err != nil {
			return fmt.Errorf("encode cache init JSON: %w", err)
		}

		return nil
	}

	_, err = io.WriteString(stdout, cacheReportText(&rep))
	if err != nil {
		return fmt.Errorf("write cache init report: %w", err)
	}

	return nil
}

// cacheReportText is the plain-text form of rep.
func cacheReportText(rep *cacheInitReport) string {
	var out strings.Builder

	if rep.Changed {
		out.WriteString("Set deployment.shared_cache: redis in " + rep.Config + ".\n")
	} else {
		out.WriteString("deployment.shared_cache is already redis in " + rep.Config + "; nothing changed.\n")
	}

	out.WriteString("\nNext steps:\n")

	for idx, step := range rep.NextSteps {
		out.WriteString("  " + strconv.Itoa(idx+1) + ". " + step + "\n")
	}

	return out.String()
}

// cacheInit checks the project and sets the key.
func cacheInit() (cacheInitReport, error) {
	rep := cacheInitReport{Changed: false, Config: config.ConfigFile, Standalone: false, NextSteps: nil}

	cfg, err := config.Load()
	if err != nil {
		return rep, fmt.Errorf("load %s: %w", config.ConfigFile, err)
	}

	if !strings.EqualFold(cfg.ResolveTargetType(""), targetVPS) {
		return rep, errCacheNeedsVPS
	}

	rep.Standalone = nextConfigIsStandalone()
	rep.NextSteps = cacheInitNextSteps(&rep)

	if cfg.Deployment.Cache() == config.SharedCacheRedis {
		return rep, nil
	}

	if cfg.Deployment.Cache() == config.SharedCacheNone {
		return rep, errCacheDisabled
	}

	err = writeSharedCacheRedis(config.ConfigFile)
	if err != nil {
		return rep, err
	}

	rep.Changed = true

	return rep, nil
}

// nextConfigIsStandalone reports whether next.config sets output: 'standalone'.
func nextConfigIsStandalone() bool {
	name := findNextConfig()
	if name == "" {
		return false
	}

	// #nosec G304 -- next.config in the project being configured.
	text, err := os.ReadFile(name)

	return err == nil && standaloneOutputPattern.Match(text)
}

// writeSharedCacheRedis adds the key to path, checks the result loads with
// the cache on, then replaces the file (same mode) in one rename.
func writeSharedCacheRedis(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("stat %s: %w", path, err)
	}

	// #nosec G304 -- the project's own nextdeploy.yml.
	doc, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}

	edited, err := setSharedCacheRedis(doc)
	if err != nil {
		return err
	}

	tmp := filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".cache-init")

	// #nosec G703 -- path is the project's nextdeploy.yml (config.ConfigFile); tmp sits beside it.
	err = os.WriteFile(tmp, edited, info.Mode().Perm())
	if err != nil {
		return fmt.Errorf("write %s: %w", tmp, err)
	}

	err = checkEditedConfig(tmp)
	if err == nil {
		err = os.Rename(tmp, path)
	}

	if err != nil {
		return errors.Join(err, removeIfPresent(tmp))
	}

	return nil
}

func checkEditedConfig(path string) error {
	cfg, err := config.LoadFromPath(path)
	if err != nil {
		return fmt.Errorf("%w: %w", errCacheEditCheck, err)
	}

	if cfg.Deployment.Cache() != config.SharedCacheRedis {
		return errCacheEditCheck
	}

	return nil
}

func removeIfPresent(path string) error {
	err := os.Remove(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove %s: %w", path, err)
	}

	return nil
}

// setSharedCacheRedis adds `shared_cache: redis` under deployment as one new
// line, keeping every other byte. A file without deployment gets the block
// appended. Callers have already ruled out a shared_cache key being present
// with a value other than redis (decoding would show it).
func setSharedCacheRedis(doc []byte) ([]byte, error) {
	var root yaml.Node

	err := yaml.Unmarshal(doc, &root)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", config.ConfigFile, err)
	}

	entry := findDeployment(&root)
	if entry.key == nil {
		return appendDeploymentBlock(doc), nil
	}

	key, value := entry.key, entry.value

	lines := bytes.SplitAfter(doc, []byte("\n"))

	switch {
	case value.Kind == yaml.ScalarNode && value.Tag == "!!null":
		// `deployment:` with nothing under it.
		child := strings.Repeat(" ", key.Column-1) + yamlChildIndent

		return insertLine(lines, key.Line, child+yamlKeySharedCache+": "+config.SharedCacheRedis), nil
	case value.Kind != yaml.MappingNode:
		return nil, errCacheNotMapping
	case value.Style&yaml.FlowStyle != 0:
		return nil, errCacheFlowStyle
	default:
		first := value.Content[0]
		indent := strings.Repeat(" ", first.Column-1)

		return insertLine(lines, key.Line, indent+yamlKeySharedCache+": "+config.SharedCacheRedis), nil
	}
}

// deploymentEntry is the top-level deployment key and its value; both nil
// when the file has none.
type deploymentEntry struct {
	key   *yaml.Node
	value *yaml.Node
}

// findDeployment finds the top-level deployment key and its value.
func findDeployment(root *yaml.Node) deploymentEntry {
	top := root
	if top.Kind == yaml.DocumentNode && len(top.Content) > 0 {
		top = top.Content[0]
	}

	if top.Kind == yaml.MappingNode {
		for idx := 0; idx+1 < len(top.Content); idx += yamlKeyValuePairLen {
			if top.Content[idx].Value == yamlKeyDeployment {
				return deploymentEntry{key: top.Content[idx], value: top.Content[idx+1]}
			}
		}
	}

	return deploymentEntry{key: nil, value: nil}
}

// insertLine puts line after the 1-based line number after.
func insertLine(lines [][]byte, after int, line string) []byte {
	var out bytes.Buffer

	for idx, existing := range lines {
		out.Write(existing)

		if idx+1 == after {
			if !bytes.HasSuffix(existing, []byte("\n")) {
				out.WriteByte('\n')
			}

			out.WriteString(line + "\n")
		}
	}

	return out.Bytes()
}

func appendDeploymentBlock(doc []byte) []byte {
	out := bytes.Clone(doc)
	if len(out) > 0 && !bytes.HasSuffix(out, []byte("\n")) {
		out = append(out, '\n')
	}

	block := yamlKeyDeployment + ":\n" + yamlChildIndent + yamlKeySharedCache + ": " + config.SharedCacheRedis + "\n"

	return append(out, block...)
}
