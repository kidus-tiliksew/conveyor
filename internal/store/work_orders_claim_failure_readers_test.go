package store_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const claimFailureReader = "ListWorkOrderClaimFailures"

// claimFailureReads returns the position of each call of the claim-failure
// read in one file. With backend true the body of the backend's own method is
// left out, because it is the read itself. Method declarations and interface
// entries are not calls.
func claimFailureReads(fset *token.FileSet, file *ast.File, backend bool) []token.Position {
	var calls []token.Position
	for _, decl := range file.Decls {
		if method, ok := decl.(*ast.FuncDecl); ok && backend && method.Recv != nil && method.Name.Name == claimFailureReader {
			continue
		}
		ast.Inspect(decl, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			name := ""
			switch fun := ast.Unparen(call.Fun).(type) {
			case *ast.SelectorExpr:
				name = fun.Sel.Name
			case *ast.Ident:
				name = fun.Name
			}
			if name == claimFailureReader {
				calls = append(calls, fset.Position(call.Pos()))
			}
			return true
		})
	}
	return calls
}

// TestClaimRulesFailureReaders keeps the claim-failure record a display
// value: production code reads it only for the next-action statement, so no
// claim, retry, or recovery decision can depend on it (component-work-orders,
// Claim admission). It reads files behind build tags too.
func TestClaimRulesFailureReaders(t *testing.T) {
	root := filepath.Clean("..")
	backends := []string{"store", "store/postgres", "store/singlestore"}
	fset := token.NewFileSet()
	var readers []string
	files := 0
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		relative = filepath.ToSlash(relative)
		if entry.IsDir() {
			if relative == "store/storetest" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(relative, ".go") || strings.HasSuffix(relative, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		files++
		for _, position := range claimFailureReads(fset, file, slices.Contains(backends, filepath.ToSlash(filepath.Dir(relative)))) {
			t.Logf("%s:%d reads the claim-failure record", relative, position.Line)
			readers = append(readers, relative)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"store/next_action.go"}; !slices.Equal(readers, want) {
		t.Fatalf("%d files of internal/ hold these calls of %s: %v, want only %v; the positions are logged above", files, claimFailureReader, readers, want)
	}
}
