package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
)

// docIndex holds the comments of the struct types in one package: the doc
// comment of each type and the doc and line comments of each field.
type docIndex struct {
	types  map[string]string            // type name -> description.
	fields map[string]map[string]string // type name -> field name -> description.
}

// typeDoc returns the description of a type, or "".
func (d *docIndex) typeDoc(typeName string) string {
	return d.types[typeName]
}

// fieldDoc returns the description of a field, or "".
func (d *docIndex) fieldDoc(typeName, fieldName string) string {
	return d.fields[typeName][fieldName]
}

// parseDocs reads the comments of every struct type in the non-test Go files
// of dir.
func parseDocs(dir string) (*docIndex, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", dir, err)
	}

	index := &docIndex{types: map[string]string{}, fields: map[string]map[string]string{}}
	fset := token.NewFileSet()

	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}

		path := filepath.Join(dir, name)

		file, parseErr := parser.ParseFile(fset, path, nil, parser.ParseComments|parser.SkipObjectResolution)
		if parseErr != nil {
			return nil, fmt.Errorf("parse %s: %w", name, parseErr)
		}

		index.addFile(file)
	}

	return index, nil
}

// addFile records the struct types declared in file.
func (d *docIndex) addFile(file *ast.File) {
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.TYPE {
			continue
		}

		for _, spec := range gen.Specs {
			if typeSpec, isType := spec.(*ast.TypeSpec); isType {
				d.addType(gen, typeSpec)
			}
		}
	}
}

// addType records one type: a lone spec in a declaration takes the
// declaration's doc comment.
func (d *docIndex) addType(gen *ast.GenDecl, typeSpec *ast.TypeSpec) {
	doc := typeSpec.Doc
	if doc == nil && len(gen.Specs) == 1 {
		doc = gen.Doc
	}

	d.types[typeSpec.Name.Name] = describe(doc)

	if st, isStruct := typeSpec.Type.(*ast.StructType); isStruct {
		d.fields[typeSpec.Name.Name] = fieldDocs(st)
	}
}

// fieldDocs returns the description of every named field of st: its doc
// comment and its line comment, in that order.
func fieldDocs(st *ast.StructType) map[string]string {
	out := map[string]string{}

	for _, field := range st.Fields.List {
		text := joinNonEmpty(describe(field.Doc), describe(field.Comment))
		for _, name := range field.Names {
			out[name.Name] = text
		}
	}

	return out
}

// describe turns a comment group into a description: paragraphs are joined
// into single lines, indented blocks (examples) keep their line breaks, and
// gosec markers are dropped.
func describe(group *ast.CommentGroup) string {
	if group == nil {
		return ""
	}

	var paragraphs []string

	for para := range strings.SplitSeq(group.Text(), "\n\n") {
		if text := describeParagraph(para); text != "" {
			paragraphs = append(paragraphs, text)
		}
	}

	return strings.Join(paragraphs, "\n\n")
}

// describeParagraph joins the lines of one paragraph, or keeps them apart
// when the paragraph is an indented block.
func describeParagraph(para string) string {
	var lines []string

	indented := false

	for line := range strings.SplitSeq(para, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "#nosec") || strings.TrimSpace(line) == "" {
			continue
		}

		if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
			indented = true
		}

		lines = append(lines, strings.TrimRight(line, " \t"))
	}

	if indented {
		return strings.Join(lines, "\n")
	}

	for i, line := range lines {
		lines[i] = strings.TrimSpace(line)
	}

	return strings.Join(lines, " ")
}

// joinNonEmpty joins the non-empty parts with a blank line.
func joinNonEmpty(parts ...string) string {
	var kept []string

	for _, part := range parts {
		if part != "" {
			kept = append(kept, part)
		}
	}

	return strings.Join(kept, "\n\n")
}
