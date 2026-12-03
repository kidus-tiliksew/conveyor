package store_test

import (
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// The deployment contract must not depend on a driver outside its backend.
// This check runs in the no-database tier (component-persistence; DEC-51).
func TestBackendImportBoundary(t *testing.T) {
	_, source, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("locate source root")
	}
	root := filepath.Clean(filepath.Join(filepath.Dir(source), "../.."))
	for _, tree := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, tree), func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			for _, spec := range file.Imports {
				importPath, err := strconv.Unquote(spec.Path.Value)
				if err != nil {
					return err
				}
				if violation := backendImportViolation(rel, importPath); violation != "" {
					t.Error(violation)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

// backendImportViolation reports the rule that the file at slash-separated
// repository-relative path rel breaks by importing importPath, or "" when the
// import is allowed. The reference kit's child may import the MySQL driver to
// reach SingleStore directly; the exception is that one exact file and import
// (component-persistence, "Backends" invariant 2).
func backendImportViolation(rel, importPath string) string {
	const mysqlDriver = "github.com/go-sql-driver/mysql"
	const kitEnginesChild = "cmd/conveyor/testdata/kit-engines/child/main.go"
	if (importPath == "github.com/jackc/pgx" || strings.HasPrefix(importPath, "github.com/jackc/pgx/")) &&
		!strings.HasPrefix(rel, "internal/store/postgres/") && !strings.HasPrefix(rel, "internal/eventlog/pglog/") {
		return fmt.Sprintf("%s imports driver %s outside the backend", rel, importPath)
	}
	if importPath == mysqlDriver && rel != kitEnginesChild &&
		!strings.HasPrefix(rel, "internal/store/singlestore/") && !strings.HasPrefix(rel, "internal/eventlog/s2log/") {
		return fmt.Sprintf("%s imports MySQL outside the backend", rel)
	}
	const singleStore = "github.com/kidus-tiliksew/conveyor/internal/store/singlestore"
	if (importPath == singleStore || strings.HasPrefix(importPath, singleStore+"/")) && !strings.HasPrefix(rel, "internal/store/singlestore/") && filepath.ToSlash(filepath.Dir(rel)) != "internal/store/backend" {
		return fmt.Sprintf("%s imports SingleStore outside the backend factory", rel)
	}
	const postgres = "github.com/kidus-tiliksew/conveyor/internal/store/postgres"
	if (importPath == postgres || strings.HasPrefix(importPath, postgres+"/")) &&
		!strings.HasPrefix(rel, "internal/store/postgres/") && filepath.ToSlash(filepath.Dir(rel)) != "internal/store/backend" {
		return fmt.Sprintf("%s imports PostgreSQL outside the backend factory", rel)
	}
	return ""
}

// The one MySQL exception is an exact path, never a prefix, directory, or
// testdata match, and the exact file keeps every other rule.
func TestBackendImportBoundaryRules(t *testing.T) {
	const mysqlDriver = "github.com/go-sql-driver/mysql"
	const child = "cmd/conveyor/testdata/kit-engines/child/main.go"
	mysqlViolation := func(rel string) string { return rel + " imports MySQL outside the backend" }
	for _, tc := range []struct {
		name, rel, importPath, want string
	}{
		{"exact child file with MySQL", child, mysqlDriver, ""},
		{"neighbouring file in the child directory", "cmd/conveyor/testdata/kit-engines/child/reconcile.go", mysqlDriver, mysqlViolation("cmd/conveyor/testdata/kit-engines/child/reconcile.go")},
		{"file in the parent fixture directory", "cmd/conveyor/testdata/kit-engines/main.go", mysqlDriver, mysqlViolation("cmd/conveyor/testdata/kit-engines/main.go")},
		{"path that only extends the exact file", "cmd/conveyor/testdata/kit-engines/child/main.go.orig/x.go", mysqlDriver, mysqlViolation("cmd/conveyor/testdata/kit-engines/child/main.go.orig/x.go")},
		{"same file name in another kit", "cmd/conveyor/testdata/other-kit/child/main.go", mysqlDriver, mysqlViolation("cmd/conveyor/testdata/other-kit/child/main.go")},
		{"production command file", "cmd/conveyor/main.go", mysqlDriver, mysqlViolation("cmd/conveyor/main.go")},
		{"other store package", "internal/store/memory/store.go", mysqlDriver, mysqlViolation("internal/store/memory/store.go")},
		{"exact child file with pgx", child, "github.com/jackc/pgx/v5", child + " imports driver github.com/jackc/pgx/v5 outside the backend"},
		{"exact child file with the SingleStore backend", child, "github.com/kidus-tiliksew/conveyor/internal/store/singlestore", child + " imports SingleStore outside the backend factory"},
		{"exact child file with the PostgreSQL backend", child, "github.com/kidus-tiliksew/conveyor/internal/store/postgres", child + " imports PostgreSQL outside the backend factory"},
		{"SingleStore backend with MySQL", "internal/store/singlestore/store.go", mysqlDriver, ""},
		{"SingleStore event log with MySQL", "internal/eventlog/s2log/log.go", mysqlDriver, ""},
		{"PostgreSQL backend with pgx", "internal/store/postgres/store.go", "github.com/jackc/pgx/v5", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := backendImportViolation(tc.rel, tc.importPath); got != tc.want {
				t.Errorf("backendImportViolation(%q, %q) = %q, want %q", tc.rel, tc.importPath, got, tc.want)
			}
		})
	}
}
