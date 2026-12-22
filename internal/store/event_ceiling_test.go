package store

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// ceilingCase names the test that commits a lower event ID under a captured
// ceiling field.
type ceilingCase struct{ file, function string }

var (
	sharedCeilingCase = []ceilingCase{{"storetest/event_recency.go", "runSnapshotCeilingResiduals"}}
	sqlCeilingCases   = []ceilingCase{
		{"postgres/event_ceiling_integration_test.go", "TestEventCeilingsCountLateLowerIDPostgresIntegration"},
		{"singlestore/event_ceiling_integration_test.go", "TestEventCeilingsCountLateLowerIDSingleStoreIntegration"},
	}
)

// ceilingFieldCases is the exact inventory of exported fields of this package
// that carry a numeric event ID a read captured. Such a ceiling bounds only
// its own read, so each field needs a case that commits a lower ID late
// (component-persistence).
var ceilingFieldCases = map[string][]ceilingCase{
	"DocumentEventQuery.SnapshotID": sharedCeilingCase,
	"DocumentEventPage.SnapshotID":  sharedCeilingCase,
	"TaskEventBoundary.MaxID":       sharedCeilingCase,
	"ActivityValidation.EventMaxID": sqlCeilingCases,
	"EventPageRevision.MaxID":       sqlCeilingCases,
}

var ceilingSuffixes = []string{"MaxID", "SnapshotID", "Ceiling"}

func isCeilingField(name string) bool {
	return ast.IsExported(name) && slices.ContainsFunc(ceilingSuffixes, func(suffix string) bool { return strings.HasSuffix(name, suffix) })
}

// ceilingFields returns the position of each exported ceiling field in file,
// keyed by its enclosing declarations and its name.
func ceilingFields(file *ast.File) map[string]token.Pos {
	found := map[string]token.Pos{}
	var walk func(node ast.Node, path string)
	walk = func(node ast.Node, path string) {
		ast.Inspect(node, func(child ast.Node) bool {
			if child == node {
				return true
			}
			switch child := child.(type) {
			case *ast.FuncDecl:
				walk(child, child.Name.Name)
				return false
			case *ast.TypeSpec:
				walk(child, child.Name.Name)
				return false
			case *ast.StructType:
				for _, field := range child.Fields.List {
					names := field.Names
					if len(names) == 0 {
						names = []*ast.Ident{embeddedFieldName(field.Type)}
					}
					for _, name := range names {
						if name == nil {
							continue
						}
						if isCeilingField(name.Name) {
							found[path+"."+name.Name] = name.Pos()
						}
						walk(field, path+"."+name.Name)
					}
				}
				return false
			}
			return true
		})
	}
	walk(file, file.Name.Name)
	return found
}

func embeddedFieldName(expr ast.Expr) *ast.Ident {
	switch expr := expr.(type) {
	case *ast.Ident:
		return expr
	case *ast.StarExpr:
		return embeddedFieldName(expr.X)
	case *ast.SelectorExpr:
		return expr.Sel
	case *ast.IndexExpr:
		return embeddedFieldName(expr.X)
	case *ast.IndexListExpr:
		return embeddedFieldName(expr.X)
	}
	return nil
}

// TestEventCeilingFieldsHaveCases fails when this package gains an exported
// ceiling field with no late lower-ID case, or when a listed case is gone.
func TestEventCeilingFieldsHaveCases(t *testing.T) {
	fset := token.NewFileSet()
	packages, err := parser.ParseDir(fset, ".", func(info fs.FileInfo) bool { return !strings.HasSuffix(info.Name(), "_test.go") }, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	if packages["store"] == nil {
		t.Fatal("package store has no source files")
	}
	seen := map[string]bool{}
	for _, file := range packages["store"].Files {
		for field, pos := range ceilingFields(file) {
			seen[field] = true
			if len(ceilingFieldCases[field]) == 0 {
				at := fset.Position(pos)
				t.Errorf("%s:%d: exported ceiling field %s has no late lower-ID commit case; add the case and list it in ceilingFieldCases", at.Filename, at.Line, field)
			}
		}
	}
	for field, cases := range ceilingFieldCases {
		if !seen[field] {
			t.Errorf("ceilingFieldCases lists %s, which package store does not declare", field)
		}
		for _, listed := range cases {
			if err := caseReadsField(listed, field[strings.LastIndex(field, ".")+1:]); err != nil {
				t.Errorf("%s: %v", field, err)
			}
		}
	}
}

// caseReadsField reports whether the listed function exists and names field.
func caseReadsField(listed ceilingCase, field string) error {
	file, err := parser.ParseFile(token.NewFileSet(), filepath.FromSlash(listed.file), nil, parser.SkipObjectResolution)
	if err != nil {
		return err
	}
	for _, decl := range file.Decls {
		function, ok := decl.(*ast.FuncDecl)
		if !ok || function.Name.Name != listed.function {
			continue
		}
		reads := false
		ast.Inspect(function, func(node ast.Node) bool {
			if name, ok := node.(*ast.Ident); ok && name.Name == field {
				reads = true
			}
			return !reads
		})
		if !reads {
			return fmt.Errorf("%s in %s does not read %s", listed.function, listed.file, field)
		}
		return nil
	}
	return fmt.Errorf("%s has no function %s", listed.file, listed.function)
}
