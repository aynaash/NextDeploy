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

const (
	// scanBufInitial and scanBufMax size the profile scanner. Cover profile
	// lines are short, but generated files can make them long.
	scanBufInitial = 64 * 1024
	scanBufMax     = 4 * 1024 * 1024

	// percentScale turns a ratio into a percentage; pctRounding keeps two
	// decimals.
	percentScale = 100
	pctRounding  = 100
)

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
func parseProfile(reader io.Reader, modulePath string) (*profile, error) {
	type key struct {
		file string
		pos  [4]int
	}

	merged := map[key]*block{}

	var order []key

	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 0, scanBufInitial), scanBufMax)

	lineNo := 0
	for scanner.Scan() {
		lineNo++

		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "mode:") {
			continue
		}

		sep := strings.LastIndex(line, ":")
		if sep < 0 {
			return nil, fmt.Errorf("%w: line %d has no file separator: %q", errBadProfile, lineNo, line)
		}

		var blk block

		_, err := fmt.Sscanf(line[sep+1:], "%d.%d,%d.%d %d %d",
			&blk.startLine, &blk.startCol, &blk.endLine, &blk.endCol, &blk.stmts, &blk.count)
		if err != nil {
			return nil, fmt.Errorf("%w: line %d: %w", errBadProfile, lineNo, err)
		}

		file := strings.TrimPrefix(line[:sep], modulePath+"/")

		blockKey := key{file, [4]int{blk.startLine, blk.startCol, blk.endLine, blk.endCol}}
		if prev, ok := merged[blockKey]; ok {
			if blk.count > prev.count {
				prev.count = blk.count
			}

			continue
		}

		merged[blockKey] = &blk
		order = append(order, blockKey)
	}

	err := scanner.Err()
	if err != nil {
		return nil, fmt.Errorf("read cover profile: %w", err)
	}

	prof := &profile{files: map[string][]block{}}
	for _, blockKey := range order {
		prof.files[blockKey.file] = append(prof.files[blockKey.file], *merged[blockKey])
	}

	return prof, nil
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

		pkgTally := pkgs[dir]
		if pkgTally == nil {
			pkgTally = &tally{stmts: 0, covered: 0}
			pkgs[dir] = pkgTally
		}

		for _, blk := range blocks {
			pkgTally.stmts += blk.stmts

			all.stmts += blk.stmts
			if blk.count > 0 {
				pkgTally.covered += blk.stmts
				all.covered += blk.stmts
			}
		}
	}

	out := baseline{Total: 0, Packages: map[string]float64{}}
	if all.stmts > 0 {
		out.Total = pct(all.covered, all.stmts)
	}

	for dir, pkgTally := range pkgs {
		if pkgTally.stmts > 0 {
			out.Packages[dir] = pct(pkgTally.covered, pkgTally.stmts)
		}
	}

	return out
}

func pct(covered, total int) float64 {
	return math.Round(float64(covered)*percentScale*pctRounding/float64(total)) / pctRounding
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
