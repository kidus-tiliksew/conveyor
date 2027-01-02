package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// The conveyor CLI reaches server data through the authenticated HTTP API.
// Only two host bootstrap commands may open the deployment database, and only
// through their existing opener helpers. These tests read the command's
// production source so a new command cannot quietly open a store, import a
// database driver, or reuse a bootstrap opener.

const (
	storePackage   = "github.com/kidus-tiliksew/conveyor/internal/store"
	backendPackage = storePackage + "/backend"
)

// bootstrapOpeners names, for each bootstrap command file, the one
// declaration allowed to call the store opener.
var bootstrapOpeners = map[string]string{
	"init.go": "initOpenStore",
	"user.go": "userCmd",
}

// reusableOpeners are opener helpers another command could call to reach
// the database. Each may be named only in its own file, and there only by its
// declaration and the bootstrap step that uses it, so a second command added
// to the same file cannot reuse it either.
var reusableOpeners = map[string]struct {
	file  string
	decls []string
}{"initOpenStore": {file: "init.go", decls: []string{"initOpenStore", "initializeDeployment"}}}

// forbiddenDatabaseImports are concrete databases and drivers. No CLI file
// may import them, bootstrap commands included: those open the database only
// through the backend package.
var forbiddenDatabaseImports = []string{
	"database/sql",
	"github.com/jackc/",
	"github.com/go-sql-driver/",
	"github.com/lib/pq",
	storePackage + "/postgres",
	storePackage + "/singlestore",
	storePackage + "/dbmetrics",
	"github.com/kidus-tiliksew/conveyor/internal/eventlog/pglog",
	"github.com/kidus-tiliksew/conveyor/internal/eventlog/s2log",
}

// forbiddenStoreConstructors build a store inside the process. The shared
// store package stays importable for its types and helpers.
var forbiddenStoreConstructors = map[string]bool{"NewMemory": true, "NewMemoryWithConfig": true, "NewVolatileBackend": true}

type boundaryReport struct {
	problems       []string
	openerCalls    int
	filesInspected int
}

func importMatches(path, pattern string) bool {
	if strings.HasSuffix(pattern, "/") {
		return strings.HasPrefix(path, pattern)
	}
	return path == pattern || strings.HasPrefix(path, pattern+"/")
}

func importName(spec *ast.ImportSpec, path string) string {
	if spec.Name != nil {
		return spec.Name.Name
	}
	return path[strings.LastIndex(path, "/")+1:]
}

// checkDatabaseBoundary inspects parsed production files keyed by their
// path relative to cmd/conveyor.
func checkDatabaseBoundary(fset *token.FileSet, files map[string]*ast.File) boundaryReport {
	var report boundaryReport
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		file := files[name]
		report.filesInspected++
		allowedDecl, bootstrap := bootstrapOpeners[name]
		problem := func(pos token.Pos, format string, args ...any) {
			report.problems = append(report.problems, fset.Position(pos).String()+": "+fmt.Sprintf(format, args...))
		}
		backendNames, storeNames := map[string]bool{}, map[string]bool{}
		for _, spec := range file.Imports {
			path, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				continue
			}
			for _, pattern := range forbiddenDatabaseImports {
				if importMatches(path, pattern) {
					problem(spec.Pos(), "imports database package %s", path)
				}
			}
			local := importName(spec, path)
			switch path {
			case backendPackage:
				if !bootstrap {
					problem(spec.Pos(), "imports the store opener %s outside a bootstrap command", path)
				}
				if local == "." || local == "_" {
					problem(spec.Pos(), "imports %s as %q, which hides its calls", path, local)
				}
				backendNames[local] = true
			case storePackage:
				if local == "." {
					problem(spec.Pos(), "dot-imports %s, which hides its constructors", path)
				}
				storeNames[local] = true
			}
		}
		for _, decl := range file.Decls {
			declName := declarationName(decl)
			ast.Inspect(decl, func(node ast.Node) bool {
				switch n := node.(type) {
				case *ast.SelectorExpr:
					pkg, ok := n.X.(*ast.Ident)
					if !ok {
						return true
					}
					if backendNames[pkg.Name] {
						if bootstrap && declName == allowedDecl {
							report.openerCalls++
						} else {
							problem(n.Pos(), "uses %s.%s outside %s", pkg.Name, n.Sel.Name, openerList())
						}
					}
					if storeNames[pkg.Name] && forbiddenStoreConstructors[n.Sel.Name] {
						problem(n.Pos(), "builds an in-process store with %s.%s", pkg.Name, n.Sel.Name)
					}
				case *ast.Ident:
					if home, ok := reusableOpeners[n.Name]; ok && (name != home.file || !slices.Contains(home.decls, declName)) {
						problem(n.Pos(), "reuses the bootstrap opener %s outside %s in %s", n.Name, strings.Join(home.decls, " and "), home.file)
					}
				}
				return true
			})
		}
	}
	return report
}

func declarationName(decl ast.Decl) string {
	switch d := decl.(type) {
	case *ast.FuncDecl:
		if d.Recv == nil {
			return d.Name.Name
		}
	case *ast.GenDecl:
		if len(d.Specs) == 1 {
			if spec, ok := d.Specs[0].(*ast.ValueSpec); ok && len(spec.Names) == 1 {
				return spec.Names[0].Name
			}
		}
	}
	return ""
}

func openerList() string {
	var parts []string
	for file, opener := range bootstrapOpeners {
		parts = append(parts, opener+" in "+file)
	}
	sort.Strings(parts)
	return strings.Join(parts, " or ")
}

// productionFiles parses every non-test Go file of the command, skipping
// testdata, the way the Go tool builds it.
func productionFiles(t *testing.T, fset *token.FileSet) map[string]*ast.File {
	t.Helper()
	files := map[string]*ast.File{}
	err := filepath.WalkDir(".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if path != "." && (entry.Name() == "testdata" || strings.HasPrefix(entry.Name(), ".") || strings.HasPrefix(entry.Name(), "_")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		source, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		file, err := parser.ParseFile(fset, path, source, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		files[filepath.ToSlash(path)] = file
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func TestCLIDatabaseBoundaryHoldsForProductionSource(t *testing.T) {
	fset := token.NewFileSet()
	files := productionFiles(t, fset)
	report := checkDatabaseBoundary(fset, files)
	if len(report.problems) != 0 {
		t.Fatalf("the CLI crosses its database boundary:\n%s", strings.Join(report.problems, "\n"))
	}
	// Positive controls: the walk found the bootstrap commands and saw their
	// opener calls, so an empty result is not an empty scan.
	for file := range bootstrapOpeners {
		if files[file] == nil {
			t.Fatalf("bootstrap command %s was not inspected", file)
		}
	}
	if report.openerCalls < len(bootstrapOpeners) {
		t.Fatalf("saw %d bootstrap opener calls, want at least %d", report.openerCalls, len(bootstrapOpeners))
	}
}

func TestCLIDatabaseBoundaryRejectsUnsafeSource(t *testing.T) {
	const header = "package main\n\n"
	initOpener := `import (
	"context"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/backend"
)

var initOpenStore = func(ctx context.Context, database config.Database) (store.Backend, error) {
	return backend.Open(ctx, database)
}
`
	userOpener := `import (
	"context"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/store/backend"
)

func userCmd() any {
	return func(ctx context.Context, url string) (any, error) { return backend.Open(ctx, config.DatabaseForURL(url)) }
}
`
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  string
	}{
		{name: "bootstrap openers", files: map[string]string{"init.go": initOpener, "user.go": userOpener}},
		{name: "shared store types and helpers", files: map[string]string{"board.go": `import "github.com/kidus-tiliksew/conveyor/internal/store"

var _ store.Backend
var actor = store.SystemActor()
`}},
		{name: "comment naming the opener", files: map[string]string{"board.go": "// backend.Open is for bootstrap commands only.\nvar x = 1\n"}},
		{name: "opener in another command", want: "outside a bootstrap command", files: map[string]string{"repair.go": `import "github.com/kidus-tiliksew/conveyor/internal/store/backend"

var _ = backend.Open
`}},
		{name: "aliased opener in another command", want: "uses db.Open outside", files: map[string]string{"repair.go": `import db "github.com/kidus-tiliksew/conveyor/internal/store/backend"

var _ = db.Open
`}},
		{name: "dot-imported opener", want: "which hides its calls", files: map[string]string{"repair.go": `import . "github.com/kidus-tiliksew/conveyor/internal/store/backend"

var _ = Open
`}},
		{name: "second opener in a bootstrap file", want: "uses backend.Open outside", files: map[string]string{"init.go": initOpener + `
func openAgain(ctx context.Context) { _, _ = backend.Open(ctx, config.Database{}) }
`}},
		{name: "init deployment using the init opener", files: map[string]string{"init.go": initOpener + `
func initializeDeployment(ctx context.Context) { _, _ = initOpenStore(ctx, config.Database{}) }
`}},
		{name: "new command reusing the init opener", want: "reuses the bootstrap opener initOpenStore", files: map[string]string{"init.go": initOpener, "repair.go": `import "context"

func repair(ctx context.Context) { _, _ = initOpenStore(ctx, nil) }
`}},
		{name: "same-file command reusing the init opener", want: "reuses the bootstrap opener initOpenStore", files: map[string]string{"init.go": initOpener + `
func repair(ctx context.Context) { _, _ = initOpenStore(ctx, config.Database{}) }
`}},
		{name: "database/sql in a bootstrap file", want: "imports database package database/sql", files: map[string]string{"init.go": `import "database/sql"

var _ = sql.Open
`}},
		{name: "aliased pgx pool", want: "imports database package github.com/jackc/pgx/v5/pgxpool", files: map[string]string{"user.go": `import p "github.com/jackc/pgx/v5/pgxpool"

var _ = p.New
`}},
		{name: "blank driver import", want: "imports database package github.com/go-sql-driver/mysql", files: map[string]string{"board.go": `import _ "github.com/go-sql-driver/mysql"
`}},
		{name: "concrete store backend", want: "imports database package " + storePackage + "/postgres", files: map[string]string{"board.go": `import pg "github.com/kidus-tiliksew/conveyor/internal/store/postgres"

var _ = pg.Open
`}},
		{name: "in-process store", want: "builds an in-process store with st.NewMemory", files: map[string]string{"board.go": `import st "github.com/kidus-tiliksew/conveyor/internal/store"

var _ = st.NewMemory()
`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fset := token.NewFileSet()
			files := map[string]*ast.File{}
			for name, source := range tc.files {
				file, err := parser.ParseFile(fset, name, header+source, parser.SkipObjectResolution)
				if err != nil {
					t.Fatalf("parse %s: %v", name, err)
				}
				files[name] = file
			}
			report := checkDatabaseBoundary(fset, files)
			joined := strings.Join(report.problems, "\n")
			if tc.want == "" {
				if joined != "" {
					t.Fatalf("safe source rejected:\n%s", joined)
				}
				return
			}
			if !strings.Contains(joined, tc.want) {
				t.Fatalf("problems=%q, want one containing %q", joined, tc.want)
			}
		})
	}
}
