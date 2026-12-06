package main

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os/exec"
	"path"
	"slices"
	"strings"
)

// ignoreDirective exempts one function from the new-function rule. It must be
// in the function's doc comment and carry a reason, e.g.
//
//	//coverage:ignore needs a live SSH server; covered by the integration suite
const ignoreDirective = "//coverage:ignore"

var errGit = errors.New("git failed")

// fn is a function or method declared in a Go file.
type fn struct {
	key        string // "Name" or "Recv.Name".
	name, recv string // recv is "" for plain functions.
	line       int
	start, end token.Position
	ignore     string // Text after //coverage:ignore; "" when absent.
	hasIgnore  bool
	exemptName bool // main() or init().
}

// declaredFuncs lists the functions with bodies in src. skip is true for
// generated files and files with a //go:build line: those are not built
// into the default coverage run, so they cannot be judged by it.
func declaredFuncs(filename string, src []byte) (funcs []*fn, skip bool, err error) {
	fset := token.NewFileSet()

	file, err := parser.ParseFile(fset, filename, src, parser.ParseComments)
	if err != nil {
		return nil, false, fmt.Errorf("parse %s: %w", filename, err)
	}

	if skipFile(file) {
		return nil, true, nil
	}

	for _, decl := range file.Decls {
		if d, ok := decl.(*ast.FuncDecl); ok && d.Body != nil {
			funcs = append(funcs, newFn(fset, d))
		}
	}

	return funcs, false, nil
}

// skipFile reports whether the file is generated or carries a build
// constraint.
func skipFile(file *ast.File) bool {
	if ast.IsGenerated(file) {
		return true
	}

	for _, group := range file.Comments {
		if group.Pos() >= file.Package {
			return false
		}

		for _, c := range group.List {
			if strings.HasPrefix(c.Text, "//go:build") {
				return true
			}
		}
	}

	return false
}

func newFn(fset *token.FileSet, decl *ast.FuncDecl) *fn {
	name := decl.Name.Name
	out := &fn{
		key:        funcKey(decl),
		name:       name,
		recv:       funcRecv(decl),
		line:       fset.Position(decl.Pos()).Line,
		start:      fset.Position(decl.Pos()),
		end:        fset.Position(decl.End()),
		ignore:     "",
		hasIgnore:  false,
		exemptName: decl.Recv == nil && (name == "main" || name == "init"),
	}

	if decl.Doc == nil {
		return out
	}

	for _, c := range decl.Doc.List {
		if rest, found := strings.CutPrefix(c.Text, ignoreDirective); found {
			out.hasIgnore = true
			out.ignore = strings.TrimSpace(rest)
		}
	}

	return out
}

// existedBefore reports whether fun was already in the old file. A method also
// counts as existing when the old file had a method of the same name on a
// receiver type the new file no longer has: the type was renamed, and its
// methods were not written anew.
func existedBefore(fun *fn, old, cur []*fn) bool {
	curRecvs := map[string]bool{}
	for _, c := range cur {
		curRecvs[c.recv] = true
	}

	for _, o := range old {
		if o.key == fun.key {
			return true
		}

		if fun.recv != "" && o.recv != "" && o.name == fun.name && !curRecvs[o.recv] {
			return true
		}
	}

	return false
}

// funcKey names a function the way a diff should match it: methods by
// receiver type, so a method moved within a file is not "new".
func funcKey(decl *ast.FuncDecl) string {
	if r := funcRecv(decl); r != "" {
		return r + "." + decl.Name.Name
	}

	return decl.Name.Name
}

// funcRecv returns the receiver type name of a method, or "" for a function.
func funcRecv(decl *ast.FuncDecl) string {
	if decl.Recv == nil || len(decl.Recv.List) == 0 {
		return ""
	}

	return recvName(decl.Recv.List[0].Type)
}

func recvName(expr ast.Expr) string {
	switch typed := expr.(type) { //nolint:exhaustive // only receiver shapes matter; default covers the rest.
	case *ast.StarExpr:
		return recvName(typed.X)
	case *ast.IndexExpr:
		return recvName(typed.X)
	case *ast.IndexListExpr:
		return recvName(typed.X)
	case *ast.Ident:
		return typed.Name
	default:
		return "?"
	}
}

// funcCoverage counts the statements inside fun and how many of them ran.
func funcCoverage(blocks []block, fun *fn) (stmts, covered int) {
	for _, blk := range blocks {
		afterStart := blk.startLine > fun.start.Line ||
			(blk.startLine == fun.start.Line && blk.startCol >= fun.start.Column)
		beforeEnd := blk.endLine < fun.end.Line || (blk.endLine == fun.end.Line && blk.endCol <= fun.end.Column)

		if afterStart && beforeEnd {
			stmts += blk.stmts
			if blk.count > 0 {
				covered += blk.stmts
			}
		}
	}

	return stmts, covered
}

// change is a Go file that differs from the base: oldPath is where it lived
// at the base ("" when the file is new).
type change struct {
	path, oldPath string
}

// finding is a new function that breaks the rule.
type finding struct {
	file string
	line int
	key  string
	why  string
}

func (f finding) String() string {
	return fmt.Sprintf("%s:%d: %s — %s", f.file, f.line, f.key, f.why)
}

// source reads a file at the base revision (rev != "") or in the working tree.
type source func(rev, file string) ([]byte, error)

// checkNewFuncs finds functions added since the base that no test runs.
// Only files in packages present in the profile are checked, so files the
// coverage run does not build (other modules, fixtures) are left alone.
func checkNewFuncs(
	changes []change, baseRev string, prof *profile, read source,
) (bad []finding, skipped []string, err error) {
	pkgs := map[string]bool{}
	for file := range prof.files {
		pkgs[path.Dir(file)] = true
	}

	for _, c := range changes {
		if !strings.HasSuffix(c.path, ".go") || strings.HasSuffix(c.path, "_test.go") || !pkgs[path.Dir(c.path)] {
			continue
		}

		fileBad, fileSkipped, checkErr := checkFile(c, baseRev, prof, read)
		if checkErr != nil {
			return nil, nil, checkErr
		}

		bad = append(bad, fileBad...)
		skipped = append(skipped, fileSkipped...)
	}

	slices.SortFunc(bad, func(a, b finding) int { return strings.Compare(a.String(), b.String()) })

	return bad, skipped, nil
}

// checkFile applies the new-function rule to one changed file.
func checkFile(chg change, baseRev string, prof *profile, read source) (bad []finding, skipped []string, err error) {
	src, err := read("", chg.path)
	if err != nil {
		return nil, nil, err
	}

	funcs, skip, err := declaredFuncs(chg.path, src)
	if err != nil {
		return nil, nil, err
	}

	if skip {
		return nil, []string{chg.path + " (generated or has a //go:build constraint)"}, nil
	}

	oldFuncs, err := baseFuncs(chg, baseRev, read)
	if err != nil {
		return nil, nil, err
	}

	blocks, inProfile := prof.files[chg.path]

	for _, fun := range funcs {
		if fun.exemptName || existedBefore(fun, oldFuncs, funcs) {
			continue
		}

		funBad, funSkipped := judgeNewFunc(chg.path, fun, blocks, inProfile)
		bad = append(bad, funBad...)
		skipped = append(skipped, funSkipped...)
	}

	return bad, skipped, nil
}

// judgeNewFunc applies the rule to one new function in file. It returns at
// most one finding or one skip note.
func judgeNewFunc(file string, fun *fn, blocks []block, inProfile bool) (bad []finding, skipped []string) {
	switch {
	case fun.hasIgnore && fun.ignore == "":
		return []finding{{file, fun.line, fun.key, ignoreDirective + " needs a reason after it"}}, nil
	case fun.hasIgnore:
		return nil, nil // Exempted with a reason.
	case !inProfile:
		return nil, []string{fmt.Sprintf("%s:%d %s (file not built in this coverage run)", file, fun.line, fun.key)}
	default:
		stmts, covered := funcCoverage(blocks, fun)
		if stmts > 0 && covered == 0 {
			return []finding{{file, fun.line, fun.key, "new function, no test runs it"}}, nil
		}

		return nil, nil
	}
}

// baseFuncs returns the functions the file had at the base revision.
func baseFuncs(chg change, baseRev string, read source) ([]*fn, error) {
	if chg.oldPath == "" {
		return nil, nil
	}

	src, err := read(baseRev, chg.oldPath)
	if err != nil {
		return nil, err
	}

	funcs, _, err := declaredFuncs(chg.oldPath, src)
	if err != nil {
		return nil, fmt.Errorf("at base: %w", err)
	}

	return funcs, nil
}

// renameFields is the field count of a rename or copy line in
// `git diff --name-status`: status, old path, new path.
const renameFields = 3

// parseNameStatus reads `git diff --name-status -M` output. Deleted files are
// dropped; renames keep their old path so moved functions are not "new".
func parseNameStatus(out string) []change {
	var changes []change

	for line := range strings.SplitSeq(out, "\n") {
		fields := strings.Split(strings.TrimSpace(line), "\t")
		if len(fields) < 2 || fields[0] == "" {
			continue
		}

		switch fields[0][0] {
		case 'A':
			changes = append(changes, change{path: fields[1], oldPath: ""})
		case 'M':
			changes = append(changes, change{path: fields[1], oldPath: fields[1]})
		case 'R', 'C':
			if len(fields) == renameFields {
				changes = append(changes, change{path: fields[2], oldPath: fields[1]})
			}
		default:
			// Deleted, type-changed or unmerged: nothing new to check.
		}
	}

	return changes
}

// changedGoFiles lists Go files that differ between the merge base of base
// and the working tree, including untracked new files.
func changedGoFiles(base string) (mergeBase string, changes []change, err error) {
	mergeBase, err = git("merge-base", base, "HEAD")
	if err != nil {
		return "", nil, err
	}

	mergeBase = strings.TrimSpace(mergeBase)

	diff, err := git("diff", "--name-status", "-M", mergeBase, "--", "*.go")
	if err != nil {
		return "", nil, err
	}

	changes = parseNameStatus(diff)

	untracked, err := git("ls-files", "--others", "--exclude-standard", "--", "*.go")
	if err != nil {
		return "", nil, err
	}

	for f := range strings.SplitSeq(untracked, "\n") {
		if f = strings.TrimSpace(f); f != "" {
			changes = append(changes, change{path: f, oldPath: ""})
		}
	}

	return mergeBase, changes, nil
}

func git(args ...string) (string, error) {
	//nolint:gosec // G204: fixed binary, args built by this tool.
	out, err := exec.CommandContext(context.Background(), "git", args...).Output()
	if err == nil {
		return string(out), nil
	}

	detail := err.Error()

	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		detail = strings.TrimSpace(string(exitErr.Stderr))
	}

	return "", fmt.Errorf("%w: git %s: %s", errGit, strings.Join(args, " "), detail)
}
