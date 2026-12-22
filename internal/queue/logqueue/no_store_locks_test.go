package logqueue

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode"
)

// Replicas coordinate only through the expected-version append, so no
// production file of this package holds a lock statement, calls a store lock
// helper, or imports a store backend (component-durable-queue, step 4 and
// rule 4).

// lockStatements are the SQL forms that take or skip a lock, in upper case
// with single spaces.
var lockStatements = []string{"SKIP LOCKED", "FOR UPDATE", "PG_ADVISORY"}

// backendImports are the packages that hold the store's lock helpers.
var backendImports = []string{
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres",
	"github.com/kidus-tiliksew/conveyor/internal/store/singlestore",
	"github.com/kidus-tiliksew/conveyor/internal/eventlog/pglog",
	"github.com/kidus-tiliksew/conveyor/internal/eventlog/s2log",
}

func TestClaimPathTakesNoStoreLock(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	sources := map[string]string{}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		source, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		sources[name] = string(source)
	}
	if _, ok := sources["runtime.go"]; !ok {
		t.Fatal("runtime.go, which holds the claim, was not scanned")
	}
	findings, err := storeLocks(sources)
	if err != nil {
		t.Fatal(err)
	}
	for _, finding := range findings {
		t.Errorf("replicas coordinate only by the expected-version append: %s", finding)
	}
}

// TestStoreLockScanFindsEachForm gives the scan one source per form it must
// report, and the package's own mutex and comments, which it must not.
func TestStoreLockScanFindsEachForm(t *testing.T) {
	const header = "package logqueue\n"
	for _, test := range []struct {
		name, source string
		want         []string
	}{
		{"skip locked", header + "var q = `SELECT 1 FROM jobs\n\tfor update  skip\n locked`", []string{"x.go:2: SKIP LOCKED in a string", "x.go:2: FOR UPDATE in a string"}},
		{"joined literals", header + `var q = "SELECT 1 FOR UP" + "DATE"`, []string{"x.go:2: FOR UPDATE in a string"}},
		{"joined constant", header + "const lock = \"FOR \"\nfunc f(table string) string { return \"SELECT 1 FROM \" + table + \" \" + lock + \"UPDATE\" }", []string{"x.go:3: FOR UPDATE in a string"}},
		{"escaped advisory lock", header + `var q = "SELECT pg\x5fadvisory_xact_lock(1)"`, []string{"x.go:2: PG_ADVISORY in a string"}},
		{"helper call", header + "func f() { store.LockTaskOperation(1) }", []string{"x.go:2: store lock helper LockTaskOperation"}},
		{"helper alias", header + "func f() { take := s.lockStream; take() }", []string{"x.go:2: store lock helper lockStream"}},
		{"bare call", header + "func f() { lockKey(1) }", []string{"x.go:2: store lock helper lockKey"}},
		{"locked row", header + "func f() { lockedTaskRow(1) }", []string{"x.go:2: store lock helper lockedTaskRow"}},
		{"row for update", header + "func f() { q.GetTaskForUpdate(1) }", []string{"x.go:2: store lock helper GetTaskForUpdate"}},
		{"lock on another value", header + "import \"sync\"\ntype r struct { mu sync.Mutex }\nfunc f() { lease.Lock() }", []string{"x.go:4: store lock helper Lock"}},
		{"backend import", header + `import pg "github.com/kidus-tiliksew/conveyor/internal/store/postgres"`, []string{"x.go:2: import of github.com/kidus-tiliksew/conveyor/internal/store/postgres"}},
		{"own mutex and comments", header + "import s \"sync\"\n// SELECT 1 FOR UPDATE SKIP LOCKED\ntype r struct { mu s.Mutex; rw *s.RWMutex }\nfunc (r *r) f() { r.mu.Lock(); defer r.mu.Unlock(); r.rw.RLock(); clockKind(); blocked(); r.wakeLocked() }", nil},
	} {
		got, err := storeLocks(map[string]string{"x.go": test.source})
		if err != nil {
			t.Errorf("%s: %v", test.name, err)
			continue
		}
		slices.Sort(got)
		slices.Sort(test.want)
		if !reflect.DeepEqual(got, test.want) {
			t.Errorf("%s: findings=%q, want %q", test.name, got, test.want)
		}
	}
}

// storeLocks reports each lock statement, store lock helper, and backend
// import in one package's files as "file:line: match".
func storeLocks(sources map[string]string) ([]string, error) {
	fset := token.NewFileSet()
	var files []*ast.File
	for name, source := range sources {
		file, err := parser.ParseFile(fset, name, source, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		files = append(files, file)
	}
	// The type check resolves the package's own constants. It loads no
	// import, so its errors about imported names are expected and ignored.
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}}
	config := types.Config{Error: func(error) {}, Importer: noImports{}}
	_, _ = config.Check("logqueue", fset, files, info)

	scan := &lockScan{fset: fset, info: info, mutexes: map[string]bool{}}
	for _, file := range files {
		scan.collectMutexes(file)
	}
	for _, file := range files {
		for _, spec := range file.Imports {
			path, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				return nil, err
			}
			if slices.Contains(backendImports, path) {
				scan.report(spec, "import of "+path)
			}
		}
		for _, decl := range file.Decls {
			if gen, ok := decl.(*ast.GenDecl); !ok || gen.Tok != token.IMPORT {
				ast.Inspect(decl, scan.visit)
			}
		}
	}
	return scan.findings, nil
}

type noImports struct{}

func (noImports) Import(path string) (*types.Package, error) {
	return nil, fmt.Errorf("%s is not loaded", path)
}

type lockScan struct {
	fset     *token.FileSet
	info     *types.Info
	findings []string
	// mutexes names the package's fields and variables of a sync mutex type.
	mutexes map[string]bool
}

func (s *lockScan) report(node ast.Node, match string) {
	position := s.fset.Position(node.Pos())
	s.findings = append(s.findings, fmt.Sprintf("%s:%d: %s", position.Filename, position.Line, match))
}

func (s *lockScan) collectMutexes(file *ast.File) {
	syncName := ""
	for _, spec := range file.Imports {
		if spec.Path.Value == `"sync"` {
			syncName = "sync"
			if spec.Name != nil {
				syncName = spec.Name.Name
			}
		}
	}
	collect := func(kind ast.Expr, names []*ast.Ident) {
		if star, ok := kind.(*ast.StarExpr); ok {
			kind = star.X
		}
		selector, ok := kind.(*ast.SelectorExpr)
		if !ok || (selector.Sel.Name != "Mutex" && selector.Sel.Name != "RWMutex") {
			return
		}
		if pkg, ok := selector.X.(*ast.Ident); ok && pkg.Name == syncName {
			for _, name := range names {
				s.mutexes[name.Name] = true
			}
		}
	}
	ast.Inspect(file, func(node ast.Node) bool {
		switch n := node.(type) {
		case *ast.Field:
			collect(n.Type, n.Names)
		case *ast.ValueSpec:
			collect(n.Type, n.Names)
		}
		return true
	})
}

func (s *lockScan) visit(node ast.Node) bool {
	switch n := node.(type) {
	case *ast.BinaryExpr:
		if n.Op != token.ADD {
			return true
		}
		// The whole concatenation is one string; only its other operands
		// are visited on their own.
		var text strings.Builder
		s.join(n, &text)
		s.checkText(n, text.String())
		return false
	case *ast.BasicLit:
		if n.Kind == token.STRING {
			if text, err := strconv.Unquote(n.Value); err == nil {
				s.checkText(n, text)
			}
		}
	case *ast.SelectorExpr:
		if isLockHelper(n.Sel.Name) && !s.ownMutex(n) {
			s.report(n.Sel, "store lock helper "+n.Sel.Name)
		}
	case *ast.CallExpr:
		if name, ok := n.Fun.(*ast.Ident); ok && isLockHelper(name.Name) {
			s.report(name, "store lock helper "+name.Name)
		}
	}
	return true
}

// join appends the operands of a concatenation in order. An operand whose
// value the source does not fix becomes a break, and is visited itself.
func (s *lockScan) join(expr ast.Expr, text *strings.Builder) {
	if value := s.info.Types[expr].Value; value != nil && value.Kind() == constant.String {
		text.WriteString(constant.StringVal(value))
		return
	}
	switch e := expr.(type) {
	case *ast.BinaryExpr:
		if e.Op == token.ADD {
			s.join(e.X, text)
			s.join(e.Y, text)
			return
		}
	case *ast.ParenExpr:
		s.join(e.X, text)
		return
	case *ast.BasicLit:
		if value, err := strconv.Unquote(e.Value); err == nil && e.Kind == token.STRING {
			text.WriteString(value)
			return
		}
	}
	text.WriteString("\x00")
	ast.Inspect(expr, s.visit)
}

func (s *lockScan) checkText(node ast.Node, text string) {
	text = strings.ToUpper(strings.Join(strings.Fields(text), " "))
	for _, statement := range lockStatements {
		if strings.Contains(text, statement) {
			s.report(node, statement+" in a string")
		}
	}
}

// ownMutex reports whether a selector is a lock method of one of the
// package's own sync mutexes, which guard memory and not a store.
func (s *lockScan) ownMutex(selector *ast.SelectorExpr) bool {
	switch selector.Sel.Name {
	case "Lock", "Unlock", "RLock", "RUnlock", "TryLock", "TryRLock":
	default:
		return false
	}
	switch receiver := selector.X.(type) {
	case *ast.Ident:
		return s.mutexes[receiver.Name]
	case *ast.SelectorExpr:
		return s.mutexes[receiver.Sel.Name]
	}
	return false
}

// isLockHelper reports whether a name holds the word lock, or ends in
// ForUpdate, as the store's lock helpers do. "clock" and "blocked" do not,
// and a last word Locked marks a function that runs under a held mutex.
func isLockHelper(name string) bool {
	words := nameWords(name)
	for i, word := range words {
		switch word {
		case "lock", "locks", "unlock":
			return true
		case "locked":
			if i < len(words)-1 {
				return true
			}
		}
	}
	return strings.Contains(strings.Join(words, " ")+" ", "for update ")
}

// nameWords splits a Go name into its words in lower case.
func nameWords(name string) []string {
	var words []string
	var word []rune
	runes := []rune(name)
	for i, r := range runes {
		starts := unicode.IsUpper(r) && i > 0 && (!unicode.IsUpper(runes[i-1]) || (i+1 < len(runes) && unicode.IsLower(runes[i+1])))
		if (starts || r == '_') && len(word) > 0 {
			words = append(words, string(word))
			word = nil
		}
		if r != '_' {
			word = append(word, unicode.ToLower(r))
		}
	}
	if len(word) > 0 {
		words = append(words, string(word))
	}
	return words
}
