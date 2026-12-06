// Command lintratchet keeps the golangci-lint backlog moving one way: down.
//
//	lintratchet check   fail if any (package, linter) pair has more findings
//	                    than .lint-baseline.json, or fewer findings that the
//	                    baseline has not been lowered to yet
//	lintratchet bump    lower the baseline to the current counts; never raises
//	lintratchet record  overwrite the baseline with the current counts, up or
//	                    down. Only after a golangci-lint upgrade or a
//	                    .golangci.yml change
//
// All three read golangci-lint JSON (default lint.json). Generate it with
// `mage lintRatchet`, which lints as linux/amd64 like CI and then runs check.
// It is the backlog's counterpart to tools/covratchet.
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

const usage = `usage: lintratchet check|bump|record [-lint lint.json] [-baseline .lint-baseline.json]

  check   fail if any (package, linter) count rose above the baseline, or fell
          below it without the baseline being lowered (run mage lintBump)
  bump    lower the baseline to the current counts; never raises a count
  record  overwrite the baseline with the current counts, including raising
          them. Only for a golangci-lint version bump or a .golangci.yml
          change, never to make a failing check pass
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run executes one subcommand. Each subcommand builds its whole message and
// run writes it once, so a failed write is reported in the exit code.
func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return emit(stderr, usage, exitUsage)
	}

	cmd := args[0]
	flags := flag.NewFlagSet(cmd, flag.ContinueOnError)
	flags.SetOutput(stderr)
	lintFile := flags.String("lint", "lint.json", "golangci-lint JSON output (--output.json.path)")
	baselineFile := flags.String("baseline", ".lint-baseline.json", "committed lint baseline")

	if flags.Parse(args[1:]) != nil {
		return exitUsage
	}

	var (
		msg  string
		code int
	)

	switch cmd {
	case "check":
		msg, code = runCheck(*lintFile, *baselineFile)
	case "bump":
		msg, code = runBump(*lintFile, *baselineFile)
	case "record":
		msg, code = runRecord(*lintFile, *baselineFile)
	default:
		return emit(stderr, fmt.Sprintf("lintratchet: unknown command %q\n\n%s", cmd, usage), exitUsage)
	}

	if code != exitOK && strings.HasPrefix(msg, "lintratchet: ") {
		return emit(stderr, msg, code)
	}

	return emit(stdout, msg, code)
}

// emit writes msg and returns code, or exitFail when the write fails.
func emit(w io.Writer, msg string, code int) int {
	_, err := io.WriteString(w, msg)
	if err != nil {
		return exitFail
	}

	return code
}

func failure(err error) (msg string, code int) {
	return "lintratchet: " + err.Error() + "\n", exitFail
}

// loadRun reads the lint JSON and the baseline, and refuses a run that is
// implausibly small next to the baseline.
func loadRun(lintFile, baselineFile string) (cur counts, base baseline, err error) {
	base, err = loadBaseline(baselineFile)
	if err != nil {
		return nil, base, err
	}

	cur, err = loadCounts(lintFile)
	if err != nil {
		return nil, base, err
	}

	err = plausible(cur, base.Total)
	if err != nil {
		return nil, base, err
	}

	return cur, base, nil
}

func loadCounts(lintFile string) (counts, error) {
	data, err := os.ReadFile(lintFile) //nolint:gosec // G304: path is a CLI flag the developer passes on purpose.
	if err != nil {
		return nil, fmt.Errorf("%w (generate it with `mage lintRatchet`)", err)
	}

	root, err := os.Getwd()
	if err != nil {
		return nil, fmt.Errorf("working directory: %w", err)
	}

	return parseReport(data, root)
}

func runCheck(lintFile, baselineFile string) (msg string, code int) {
	cur, base, err := loadRun(lintFile, baselineFile)
	if err != nil {
		return failure(err)
	}

	var out strings.Builder

	fmt.Fprintf(&out, "lint findings: %d (baseline %d)\n", cur.total(), base.Total)

	res := compare(base.Packages, cur)
	if len(res.regressions) > 0 {
		out.WriteString("\nFAIL: new lint findings. Fix them (bare //nolint does not count as a fix):\n")
		writeList(&out, res.regressions)
	}

	if len(res.stale) > 0 {
		out.WriteString("\nFAIL: findings were fixed but " + baselineFile +
			" still allows them. Run `mage lintBump` and commit it so the ceiling drops:\n")
		writeList(&out, res.stale)
	}

	if !res.ok() {
		return out.String(), exitFail
	}

	out.WriteString("OK: no (package, linter) pair gained findings.\n")

	return out.String(), exitOK
}

func runBump(lintFile, baselineFile string) (msg string, code int) {
	cur, base, err := loadRun(lintFile, baselineFile)
	if err != nil {
		return failure(err)
	}

	next := bump(base.Packages, cur)

	err = saveBaseline(baselineFile, next)
	if err != nil {
		return failure(err)
	}

	out := fmt.Sprintf("baseline: %d -> %d findings. Commit %s.\n", base.Total, next.Total, baselineFile)

	if res := compare(next.Packages, cur); len(res.regressions) > 0 {
		out += fmt.Sprintf("Not raised for %d pair(s) that gained findings; `check` still fails on them.\n",
			len(res.regressions))
	}

	return out, exitOK
}

func runRecord(lintFile, baselineFile string) (msg string, code int) {
	base, err := loadBaseline(baselineFile)
	if err != nil {
		return failure(err)
	}

	cur, err := loadCounts(lintFile)
	if err != nil {
		return failure(err)
	}

	next := record(cur)

	err = saveBaseline(baselineFile, next)
	if err != nil {
		return failure(err)
	}

	return fmt.Sprintf("baseline recorded: %d -> %d findings. Commit %s, and say in the PR\n"+
		"which golangci-lint version or .golangci.yml change this is for.\n",
		base.Total, next.Total, baselineFile), exitOK
}

func writeList(out *strings.Builder, items []string) {
	for _, item := range items {
		out.WriteString("  - " + item + "\n")
	}
}
