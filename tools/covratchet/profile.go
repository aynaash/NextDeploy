package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"math"
	"path"
	"strings"
)

var errBadProfile = errors.New("bad cover profile")

// block is one line of a Go cover profile: a span of source and how many
// statements in it ran.
type block struct {
	startLine, startCol int
	endLine, endCol     int
	stmts               int
	count               int
}

// profile holds cover-profile blocks keyed by repo-relative file path
// ("cli/cmd/ship.go"), with duplicate blocks merged.
type profile struct {
	files map[string][]block
}

// parseProfile reads a cover profile as written by `go test -coverprofile`.
// File names are import paths; the module prefix is stripped so keys match
// paths on disk. A block listed twice (profiles appended per package) keeps
// its highest count.
func parseProfile(r io.Reader, modulePath string) (*profile, error) {
	type key struct {
		file string
		pos  [4]int
	}

	merged := map[key]*block{}

	var order []key

	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	lineNo := 0
	for sc.Scan() {
		lineNo++

		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "mode:") {
			continue
		}

		i := strings.LastIndex(line, ":")
		if i < 0 {
			return nil, fmt.Errorf("%w: line %d has no file separator: %q", errBadProfile, lineNo, line)
		}

		var b block

		_, err := fmt.Sscanf(line[i+1:], "%d.%d,%d.%d %d %d",
			&b.startLine, &b.startCol, &b.endLine, &b.endCol, &b.stmts, &b.count)
		if err != nil {
			return nil, fmt.Errorf("%w: line %d: %w", errBadProfile, lineNo, err)
		}

		file := strings.TrimPrefix(line[:i], modulePath+"/")

		k := key{file, [4]int{b.startLine, b.startCol, b.endLine, b.endCol}}
		if prev, ok := merged[k]; ok {
			if b.count > prev.count {
				prev.count = b.count
			}

			continue
		}

		merged[k] = &b
		order = append(order, k)
	}

	err := sc.Err()
	if err != nil {
		return nil, fmt.Errorf("read cover profile: %w", err)
	}

	p := &profile{files: map[string][]block{}}
	for _, k := range order {
		p.files[k.file] = append(p.files[k.file], *merged[k])
	}

	return p, nil
}

// summary returns statement coverage for the whole profile and per package
// directory, as percentages rounded to two decimals. Packages with no
// statements are left out.
func (p *profile) summary() baseline {
	type tally struct{ stmts, covered int }

	pkgs := map[string]*tally{}

	var all tally

	for file, blocks := range p.files {
		dir := path.Dir(file)

		t := pkgs[dir]
		if t == nil {
			t = &tally{}
			pkgs[dir] = t
		}

		for _, b := range blocks {
			t.stmts += b.stmts

			all.stmts += b.stmts
			if b.count > 0 {
				t.covered += b.stmts
				all.covered += b.stmts
			}
		}
	}

	out := baseline{Packages: map[string]float64{}}
	if all.stmts > 0 {
		out.Total = pct(all.covered, all.stmts)
	}

	for dir, t := range pkgs {
		if t.stmts > 0 {
			out.Packages[dir] = pct(t.covered, t.stmts)
		}
	}

	return out
}

func pct(covered, total int) float64 {
	return math.Round(float64(covered)*10000/float64(total)) / 100
}

// readModulePath returns the module path declared in a go.mod file.
func readModulePath(gomod []byte) string {
	for line := range strings.SplitSeq(string(gomod), "\n") {
		line = strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(line, "module "); ok {
			return strings.Trim(strings.TrimSpace(rest), `"`)
		}
	}

	return ""
}
