// Command covratchet keeps test coverage moving one way: up.
//
//	covratchet check     fail if any package (or the total) lost coverage, or
//	                     if coverage has run ahead of the baseline and the
//	                     baseline needs raising
//	covratchet bump      raise .coverage-baseline.json to current coverage
//	covratchet newfuncs  fail if a function added since -base is run by no test
//
// All three read an existing cover profile (default coverage.out); generate
// it with `mage coverRatchet`, which runs the tests and then check + newfuncs.
//
// A new function that genuinely cannot run in unit tests can be exempted with
// a reasoned directive in its doc comment:
//
//	//coverage:ignore needs a live SSH server; covered by the integration suite
package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
)

// Exit codes.
const (
	exitOK    = 0
	exitFail  = 1
	exitUsage = 2
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run executes one subcommand. Each subcommand builds its whole message and
// run writes it once, so a failed write is reported in the exit code.
func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return emit(stderr, "usage: covratchet check|bump|newfuncs [flags]\n", exitUsage)
	}

	cmd := args[0]
	flags := flag.NewFlagSet(cmd, flag.ContinueOnError)
	flags.SetOutput(stderr)
	profileFile := flags.String("profile", "coverage.out", "cover profile from go test -coverprofile")
	baselineFile := flags.String("baseline", ".coverage-baseline.json", "committed coverage baseline")
	base := flags.String("base", "origin/main", "git ref new functions are measured against (newfuncs)")

	if flags.Parse(args[1:]) != nil {
		return exitUsage
	}

	prof, err := loadProfile(*profileFile)
	if err != nil {
		return emit(stderr, "covratchet: "+err.Error()+"\n", exitFail)
	}

	var (
		msg  string
		code int
	)

	switch cmd {
	case "check":
		msg, code = runCheck(prof, *baselineFile)
	case "bump":
		msg, code = runBump(prof, *baselineFile)
	case "newfuncs":
		msg, code = runNewFuncs(prof, *base)
	default:
		return emit(stderr, fmt.Sprintf("covratchet: unknown command %q\n", cmd), exitUsage)
	}

	if code != exitOK && strings.HasPrefix(msg, "covratchet: ") {
		return emit(stderr, msg, code)
	}

	return emit(stdout, msg, code)
}

// emit writes msg and returns code, or exitFail when the write fails.
func emit(w io.Writer, msg string, code int) int {
	if _, err := io.WriteString(w, msg); err != nil {
		return exitFail
	}

	return code
}

func loadProfile(file string) (*profile, error) {
	gomod, err := os.ReadFile("go.mod")
	if err != nil {
		return nil, fmt.Errorf("run from the module root: %w", err)
	}

	data, err := os.ReadFile(file) //nolint:gosec // G304: path is a CLI flag the developer passes on purpose.
	if err != nil {
		return nil, fmt.Errorf("%w (generate it with `mage coverRatchet`)", err)
	}

	return parseProfile(strings.NewReader(string(data)), readModulePath(gomod))
}

func runCheck(prof *profile, baselineFile string) (msg string, code int) {
	base, err := loadBaseline(baselineFile)
	if err != nil {
		return "covratchet: " + err.Error() + "\n", exitFail
	}

	cur := prof.summary()

	var out strings.Builder
	fmt.Fprintf(&out, "coverage: %.2f%% (baseline %.2f%%, %d packages)\n",
		cur.Total, base.Total, len(cur.Packages))

	res := compare(base, cur)
	if len(res.regressions) > 0 {
		out.WriteString("\nFAIL: coverage dropped. Add tests for the code you changed:\n")
		writeList(&out, res.regressions)
	}

	if len(res.stale) > 0 {
		out.WriteString("\nFAIL: " + baselineFile +
			" is behind. Run `mage coverBump` and commit it so the floor rises:\n")
		writeList(&out, res.stale)
	}

	if !res.ok() {
		return out.String(), exitFail
	}

	out.WriteString("OK: no package lost coverage.\n")

	return out.String(), exitOK
}

func runBump(prof *profile, baselineFile string) (msg string, code int) {
	base, err := loadBaseline(baselineFile)
	if err != nil {
		return "covratchet: " + err.Error() + "\n", exitFail
	}

	next := bump(base, prof.summary())

	err = saveBaseline(baselineFile, next)
	if err != nil {
		return "covratchet: " + err.Error() + "\n", exitFail
	}

	return fmt.Sprintf("baseline: %.2f%% -> %.2f%% (%d packages). Commit %s.\n",
		base.Total, next.Total, len(next.Packages), baselineFile), exitOK
}

func runNewFuncs(prof *profile, base string) (msg string, code int) {
	mergeBase, changes, err := changedGoFiles(base)
	if err != nil {
		return "covratchet: " + err.Error() + "\n", exitFail
	}

	bad, skipped, err := checkNewFuncs(changes, mergeBase, prof, readSource)
	if err != nil {
		return "covratchet: " + err.Error() + "\n", exitFail
	}

	var out strings.Builder
	for _, s := range skipped {
		out.WriteString("skip: " + s + "\n")
	}

	if len(bad) == 0 {
		out.WriteString("OK: every new function since " + base + " is run by a test.\n")

		return out.String(), exitOK
	}

	fmt.Fprintf(&out, "\nFAIL: %d new function(s) since %s that no test runs:\n", len(bad), base)

	for _, f := range bad {
		out.WriteString("  - " + f.String() + "\n")
	}

	out.WriteString("\nWrite a test that calls each one. If one truly cannot run in a unit test,\n" +
		"put `" + ignoreDirective + " <reason>` in its doc comment.\n")

	return out.String(), exitFail
}

func writeList(out *strings.Builder, items []string) {
	for _, s := range items {
		out.WriteString("  - " + s + "\n")
	}
}

// readSource reads a file from the working tree, or at rev through git.
func readSource(rev, file string) ([]byte, error) {
	if rev == "" {
		data, err := os.ReadFile(file) //nolint:gosec // G304: file comes from git diff of this repo.
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", file, err)
		}

		return data, nil
	}

	out, err := git("show", rev+":"+strings.TrimPrefix(file, "./"))

	return []byte(out), err
}
