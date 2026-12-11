package shared

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// TestNoShadowedErrInMessages catches an error check that reports the wrong
// error:
//
//	x, er := f()
//	if er != nil {
//		return fmt.Errorf("f: %w", err) // err, not er
//	}
//
// nilnesserr flags this only when the outer err is provably nil, and
// noinlineerr only bans the `if er := f(); er != nil` spelling. This test
// covers the rest: any `if <errvar> != nil` whose body uses err but never
// <errvar>, in every Go file of the module.
func TestNoShadowedErrInMessages(t *testing.T) {
	t.Parallel()

	fset := token.NewFileSet()

	var hits []string

	walkErr := filepath.WalkDir("..", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if entry.IsDir() {
			if path != ".." && skipGuardDir(entry.Name()) {
				return filepath.SkipDir
			}

			return nil
		}

		if !strings.HasSuffix(path, ".go") {
			return nil
		}

		file, parseErr := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if parseErr != nil {
			return fmt.Errorf("parse %s: %w", path, parseErr)
		}

		hits = append(hits, shadowedErrChecks(fset, file)...)

		return nil
	})
	if walkErr != nil {
		t.Fatalf("walk module: %v", walkErr)
	}

	for _, hit := range hits {
		t.Errorf("%s: the error check uses err instead of the error it just got", hit)
	}
}

// TestShadowedErrChecksFindsThePattern proves the detector fires on the bug
// and stays quiet on correct code.
func TestShadowedErrChecksFindsThePattern(t *testing.T) {
	t.Parallel()

	const src = `package p

func bad(err error) error {
	_, er := f()
	if er != nil {
		return wrap(err)
	}
	if readErr := g(); readErr != nil {
		return wrap(err)
	}
	return nil
}

func good() error {
	_, er := f()
	if er != nil {
		return wrap(er)
	}
	_, statErr := f()
	if statErr != nil {
		err := g()
		return err
	}
	_, err := f()
	if err != nil {
		return err
	}
	return nil
}
`

	fset := token.NewFileSet()

	file, err := parser.ParseFile(fset, "p.go", src, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	hits := shadowedErrChecks(fset, file)
	if len(hits) != 2 || !strings.HasPrefix(hits[0], "p.go:5:") || !strings.HasPrefix(hits[1], "p.go:8:") {
		t.Fatalf("hits = %q, want the two checks in bad()", hits)
	}
}

// skipGuardDir reports directories that hold no module Go code to check.
func skipGuardDir(name string) bool {
	return strings.HasPrefix(name, ".") || name == "node_modules" || name == "testdata" || name == "vendor"
}

// shadowedErrChecks returns "file:line:col" for every bad error check in file.
func shadowedErrChecks(fset *token.FileSet, file *ast.File) []string {
	var hits []string

	for _, stmts := range stmtLists(file) {
		for idx, stmt := range stmts {
			ifStmt, isIf := stmt.(*ast.IfStmt)
			if !isIf {
				continue
			}

			name := checkedErrName(ifStmt)
			if name == "" {
				continue
			}

			if ifStmt.Init == nil && !assignsLast(stmts, idx, name) {
				continue
			}

			if usesIdent(ifStmt.Body, "err") && !usesIdent(ifStmt.Body, name) && !declaresIdent(ifStmt.Body, "err") {
				hits = append(hits, fset.Position(ifStmt.Pos()).String())
			}
		}
	}

	return hits
}

// stmtLists returns every statement list in file.
func stmtLists(file *ast.File) [][]ast.Stmt {
	var lists [][]ast.Stmt

	ast.Inspect(file, func(node ast.Node) bool {
		if block, isBlock := node.(*ast.BlockStmt); isBlock {
			lists = append(lists, block.List)
		}

		if clause, isCase := node.(*ast.CaseClause); isCase {
			lists = append(lists, clause.Body)
		}

		if comm, isComm := node.(*ast.CommClause); isComm {
			lists = append(lists, comm.Body)
		}

		return true
	})

	return lists
}

// checkedErrName returns X when the if's condition is `X != nil` and X looks
// like an error variable other than err (er, readErr, cerr...).
func checkedErrName(ifStmt *ast.IfStmt) string {
	cond, isBinary := ifStmt.Cond.(*ast.BinaryExpr)
	if !isBinary || cond.Op != token.NEQ {
		return ""
	}

	nilIdent, isNilIdent := cond.Y.(*ast.Ident)
	errIdent, isErrIdent := cond.X.(*ast.Ident)

	if !isNilIdent || nilIdent.Name != "nil" || !isErrIdent || errIdent.Name == "err" {
		return ""
	}

	lower := strings.ToLower(errIdent.Name)
	if !strings.HasPrefix(lower, "er") && !strings.HasSuffix(lower, "err") {
		return ""
	}

	return errIdent.Name
}

// assignsLast reports whether the statement before stmts[idx] assigns name as
// its last result (`x, name := f()` or `name = f()`).
func assignsLast(stmts []ast.Stmt, idx int, name string) bool {
	if idx == 0 {
		return false
	}

	assign, isAssign := stmts[idx-1].(*ast.AssignStmt)
	if !isAssign || len(assign.Lhs) == 0 {
		return false
	}

	last, isIdent := assign.Lhs[len(assign.Lhs)-1].(*ast.Ident)

	return isIdent && last.Name == name
}

// declaresIdent reports whether node declares its own name (`name := ...` or
// `var name ...`), in which case a use of it is not the outer one.
func declaresIdent(node ast.Node, name string) bool {
	found := false

	ast.Inspect(node, func(child ast.Node) bool {
		if assign, isAssign := child.(*ast.AssignStmt); isAssign && assign.Tok == token.DEFINE {
			found = found || hasIdent(assign.Lhs, name)
		}

		if spec, isSpec := child.(*ast.ValueSpec); isSpec {
			found = found || hasIdent(identExprs(spec.Names), name)
		}

		return !found
	})

	return found
}

// identExprs converts idents to expressions for hasIdent.
func identExprs(idents []*ast.Ident) []ast.Expr {
	exprs := make([]ast.Expr, 0, len(idents))
	for _, ident := range idents {
		exprs = append(exprs, ident)
	}

	return exprs
}

// hasIdent reports whether exprs contains an identifier called name.
func hasIdent(exprs []ast.Expr, name string) bool {
	for _, expr := range exprs {
		if ident, isIdent := expr.(*ast.Ident); isIdent && ident.Name == name {
			return true
		}
	}

	return false
}

// usesIdent reports whether node mentions an identifier called name.
func usesIdent(node ast.Node, name string) bool {
	found := false

	ast.Inspect(node, func(child ast.Node) bool {
		if ident, isIdent := child.(*ast.Ident); isIdent && ident.Name == name {
			found = true
		}

		return !found
	})

	return found
}
