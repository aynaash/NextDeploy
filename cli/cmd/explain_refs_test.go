package cmd

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// explainRefRoot is the repository root, seen from this package's directory.
const explainRefRoot = "../.."

// explainRefPattern splits "path/to/file.go:123 (anything)" into path and line.
var explainRefPattern = regexp.MustCompile(`^([A-Za-z0-9_./-]+?)(?::(\d+))?(?:\s.*)?$`)

// explainRefFuncPattern matches a Function field that names one function or
// method ("Load", "config.Load", "CloudflareProvider.Initialize").
var explainRefFuncPattern = regexp.MustCompile(`^(?:[A-Za-z_]\w*\.)?([A-Za-z_]\w*)(?:\(\))?$`)

// explainRefEntryFunc pulls "Compile" out of a sub-pipeline entry such as
// "shared/nextcompile/compiler.go:66 (Compile)".
var explainRefEntryFunc = regexp.MustCompile(`\((\w+)\)$`)

// explainAllExplanations is every explanation an `explain` subcommand prints.
func explainAllExplanations() []*explanation {
	return []*explanation{
		buildExplanation(), cacheExplanation(), credsExplanation(), destroyExplanation(),
		generateCIExplanation(), initExplanation(), inspectExplanation(), ingressExplanation(),
		drainExplanation(), undrainExplanation(), logsExplanation(), secretsExplanation(),
		planExplanation(), prepareExplanation(), rollbackExplanation(), statusExplanation(),
		shipExplanation(), updateExplanation(), upgradeDaemonExplanation(), versionExplanation(),
	}
}

// explainCheckRef fails when ref names a file that does not exist, a line
// past its end, or (when function names one function) a line that neither declares
// nor calls it. `explain --code` is read to find code, so a stale ref sends people to
// the wrong place.
func explainCheckRef(t *testing.T, where, ref, function string) {
	t.Helper()

	if ref == "" {
		return
	}

	match := explainRefPattern.FindStringSubmatch(ref)
	if match == nil {
		t.Errorf("%s: unparseable ref %q", where, ref)

		return
	}

	data, err := os.ReadFile(filepath.Join(explainRefRoot, filepath.FromSlash(match[1])))
	if err != nil {
		t.Errorf("%s: ref %q: %v", where, ref, err)

		return
	}

	if match[2] == "" {
		return
	}

	lineNum, err := strconv.Atoi(match[2])
	if err != nil {
		t.Fatal(err)
	}

	lines := strings.Split(string(data), "\n")
	if lineNum < 1 || lineNum > len(lines) {
		t.Errorf("%s: ref %q is past the end of the file (%d lines)", where, ref, len(lines))

		return
	}

	name := explainRefFuncPattern.FindStringSubmatch(function)
	if name == nil {
		return
	}

	// The ref is either the declaration or the call site.
	line := lines[lineNum-1]
	if !strings.Contains(line, name[1]+"(") {
		t.Errorf("%s: ref %q neither declares nor calls %s; line is %q", where, ref, function, line)
	}
}

func TestExplainRefsPointAtRealCode(t *testing.T) {
	t.Parallel()

	for _, expl := range explainAllExplanations() {
		for _, step := range expl.Phases {
			explainCheckRef(t, expl.Name+" step "+strconv.Itoa(step.Num), step.Ref, step.Function)
		}

		if expl.SubPipeline == nil {
			continue
		}

		entryFn := ""
		if match := explainRefEntryFunc.FindStringSubmatch(expl.SubPipeline.Entry); match != nil {
			entryFn = match[1]
		}

		explainCheckRef(t, expl.Name+" sub-pipeline entry", expl.SubPipeline.Entry, entryFn)

		for _, step := range expl.SubPipeline.Phases {
			explainCheckRef(t, expl.Name+" sub-step "+strconv.Itoa(step.Num), step.Ref, step.Function)
		}
	}
}
