package nextcore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

// evaluateConfigViaRuntime uses Node or Bun to safely load and evaluate next.config.js/mjs.
func evaluateConfigViaRuntime(configPath string) (map[string]any, error) {
	// Simple JS script to import the config and print it as JSON
	// We handle default exports, promises, and functions that return config objects.
	scriptContent := `
async function load() {
    try {
        let mod = await import('file://'+process.argv[1]);
        let cfg = mod.default || mod;
        
        if (typeof cfg === 'function') {
            cfg = await cfg('phase-production-build', { defaultConfig: {} });
        } else if (cfg instanceof Promise) {
            cfg = await cfg;
        }

        // Output JSON, stripping functions/regex which JSON.stringify does naturally
        console.log(JSON.stringify(cfg, null, 2));
    } catch(e) {
        console.error("Config Eval Error: ", e.message);
        process.exit(1);
    }
}
load();
`

	return runConfigEvaluatorScript(context.Background(), scriptContent, configPath)
}

// errNoConfigEvalRuntime means neither bun nor node is on PATH, so a
// next.config.{js,mjs} file cannot be evaluated.
var errNoConfigEvalRuntime = errors.New("neither node nor bun found in PATH to evaluate config")

// findConfigEvalRuntime returns the absolute path of the JS runtime used to
// evaluate next.config. Bun is preferred over Node.
func findConfigEvalRuntime() (string, error) {
	bunPath, err := exec.LookPath("bun")
	if err == nil {
		return bunPath, nil
	}

	nodePath, err := exec.LookPath("node")
	if err == nil {
		return nodePath, nil
	}

	return "", errNoConfigEvalRuntime
}

// runConfigEvaluatorScript runs script with the config path as its first
// argument and decodes the JSON the script prints on stdout.
func runConfigEvaluatorScript(ctx context.Context, script, configPath string) (map[string]any, error) {
	runtime, err := findConfigEvalRuntime()
	if err != nil {
		return nil, err
	}

	//nolint:gosec // G204: runtime from LookPath of bun/node, script is constant, configPath is one argv entry.
	cmd := exec.CommandContext(ctx, runtime, "-e", script, configPath)

	out, err := cmd.Output()
	if err != nil {
		var stderrStr string

		ee := &exec.ExitError{}
		if errors.As(err, &ee) {
			stderrStr = string(ee.Stderr)
		}

		return nil, fmt.Errorf("failed to evaluate config via %s: %w\nOutput: %s\nStderr: %s",
			runtime, err, string(out), stderrStr)
	}

	var parsed map[string]any
	// Use UseNumber to avoid float64 precision issues for ints.
	decoder := json.NewDecoder(strings.NewReader(string(out)))
	decoder.UseNumber()

	err = decoder.Decode(&parsed)
	if err != nil {
		return nil, fmt.Errorf("failed to parse JSON from config evaluator: %w", err)
	}

	return parsed, nil
}
