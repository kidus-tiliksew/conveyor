package workorder

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// claimToolRoots are the Service methods the sixteen claim_work tools reach
// (component-mcp-protocol v48 invariants 8 and 43).
var claimToolRoots = []string{
	"Claim", "DeliverOrder", "RenewClaimWithLease", "ReleaseClaim", "RequestPlanRevisionClaim",
	"Get", "RefreshContext", "DeliverFreshness", "ReadArtifact", "ReadReviewMaterial",
	"Progress", "UsageWithRateLimit", "UploadTranscript", "SubmitPlan",
	"SubmitForReviewWithReviewSeats", "PreviewSubmissionGovernance", "AwaitReview",
	"SubmitVerdict", "SubmitRiskRating",
}

// claimReadExceptions are the named direct order reads the approved plan
// allows on the claim tool paths, each one read site of one getter:
// claim reads a prospective order, recordClaimFailure looks up the task for
// a factory notification watch, enforce reads only the terminal state,
// planRevisionContextForOrder reads a different, historical order, and
// DeliverFreshness reads only the stage and task for governance references
// after RefreshContext judged the caller.
var claimReadExceptions = map[string]int{
	"Service.claim:GetWorkOrder":                                       1,
	"Service.recordClaimFailure:GetWorkOrder":                          1,
	"Service.enforce:GetWorkOrderWithoutSnapshots":                     1,
	"Service.planRevisionContextForOrder:GetWorkOrderWithoutSnapshots": 1,
	"Service.DeliverFreshness:GetWorkOrderWithoutSnapshots":            1,
}

// claimBoundReader is the one function allowed to read the caller's order.
const claimBoundReader = "Service.claimBoundOrder"

var orderGetters = map[string]bool{"GetWorkOrder": true, "GetWorkOrderWithoutSnapshots": true}

// claimReadSites follows the claim tool roots through Service methods,
// package functions, and package variables (callbacks included) and returns
// every direct order read on those paths outside claimBoundReader, keyed
// "function:getter", with a count per key.
func claimReadSites(files []*ast.File, roots []string) map[string]int {
	funcs := map[string]*ast.FuncDecl{}
	vars := map[string]ast.Expr{}
	for _, file := range files {
		for _, decl := range file.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				funcs[funcKey(d)] = d
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					value, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					for i, name := range value.Names {
						if i < len(value.Values) {
							vars[name.Name] = value.Values[i]
						}
					}
				}
			}
		}
	}
	sites := map[string]int{}
	seen := map[string]bool{}
	queue := []string{}
	for _, root := range roots {
		queue = append(queue, "Service."+root)
	}
	for len(queue) > 0 {
		key := queue[0]
		queue = queue[1:]
		if seen[key] {
			continue
		}
		seen[key] = true
		var body ast.Node
		receiver := ""
		if decl, ok := funcs[key]; ok {
			if decl.Body == nil {
				continue
			}
			body = decl.Body
			if decl.Recv != nil && len(decl.Recv.List) > 0 && len(decl.Recv.List[0].Names) > 0 {
				receiver = decl.Recv.List[0].Names[0].Name
			}
		} else if value, ok := vars[strings.TrimPrefix(key, "var.")]; ok && strings.HasPrefix(key, "var.") {
			body = value
		} else {
			continue
		}
		ast.Inspect(body, func(node ast.Node) bool {
			switch n := node.(type) {
			case *ast.SelectorExpr:
				if orderGetters[n.Sel.Name] && key != claimBoundReader {
					sites[key+":"+n.Sel.Name]++
				}
				if ident, ok := n.X.(*ast.Ident); ok && receiver != "" && ident.Name == receiver {
					if _, ok := funcs["Service."+n.Sel.Name]; ok {
						queue = append(queue, "Service."+n.Sel.Name)
					}
				}
			case *ast.Ident:
				if _, ok := funcs[n.Name]; ok {
					queue = append(queue, n.Name)
				}
				if _, ok := vars[n.Name]; ok {
					queue = append(queue, "var."+n.Name)
				}
			}
			return true
		})
	}
	return sites
}

func funcKey(decl *ast.FuncDecl) string {
	if decl.Recv == nil || len(decl.Recv.List) == 0 {
		return decl.Name.Name
	}
	typ := decl.Recv.List[0].Type
	if star, ok := typ.(*ast.StarExpr); ok {
		typ = star.X
	}
	if ident, ok := typ.(*ast.Ident); ok {
		return ident.Name + "." + decl.Name.Name
	}
	return decl.Name.Name
}

// claimReadViolations compares the found sites with the exceptions: any
// other site, a second read at an excepted site, or an exception with no
// site is a violation.
func claimReadViolations(sites map[string]int, exceptions map[string]int) []string {
	var violations []string
	for site, count := range sites {
		if allowed, ok := exceptions[site]; !ok || count != allowed {
			violations = append(violations, fmt.Sprintf("%s read %d time(s), %d allowed", site, count, exceptions[site]))
		}
	}
	for site := range exceptions {
		if _, ok := sites[site]; !ok {
			violations = append(violations, fmt.Sprintf("exception %s names no read on a claim tool path", site))
		}
	}
	sort.Strings(violations)
	return violations
}

func parsePackageSources(t *testing.T, dir string) []*ast.File {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var files []*ast.File
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, file)
	}
	return files
}

// TestClaimToolsReadTheCallersOrderThroughClaimBoundOrder holds every path
// the sixteen claim_work tools take through this package to the single
// shared read of the caller's order (component-mcp-protocol v48 invariant
// 8). A direct GetWorkOrder or GetWorkOrderWithoutSnapshots read on such a
// path, a second read at a named exception, or a stale exception fails.
func TestClaimToolsReadTheCallersOrderThroughClaimBoundOrder(t *testing.T) {
	sites := claimReadSites(parsePackageSources(t, "."), claimToolRoots)
	if violations := claimReadViolations(sites, claimReadExceptions); len(violations) > 0 {
		t.Fatalf("claim tool paths read the caller's order outside claimBoundOrder:\n%s", strings.Join(violations, "\n"))
	}
}

// TestClaimReadGuardDetectsABypass proves the guard reports a direct read of
// either getter on a guarded path, through a Service helper, a package
// function, and a callback held in a package variable, and accepts the
// shared read.
func TestClaimReadGuardDetectsABypass(t *testing.T) {
	source := `package workorder
type Service struct{ Store store }
type store interface{ GetWorkOrder(string) int; GetWorkOrderWithoutSnapshots(string) int }
var mode = func(s *Service) int { return s.Store.GetWorkOrderWithoutSnapshots("cb") }
func (s *Service) claimBoundOrder(id string) int { return s.Store.GetWorkOrder(id) }
func (s *Service) Progress(id string) int { return s.claimBoundOrder(id) + s.helper(id) }
func (s *Service) helper(id string) int { return s.Store.GetWorkOrder(id) + plain(s) }
func plain(s *Service) int { return mode(s) }
func (s *Service) Get(id string) int { return s.claimBoundOrder(id) }
`
	file, err := parser.ParseFile(token.NewFileSet(), "bypass.go", source, 0)
	if err != nil {
		t.Fatal(err)
	}
	files := []*ast.File{file}
	sites := claimReadSites(files, []string{"Progress"})
	want := map[string]int{"Service.helper:GetWorkOrder": 1, "var.mode:GetWorkOrderWithoutSnapshots": 1}
	if len(sites) != len(want) {
		t.Fatalf("sites = %v, want %v", sites, want)
	}
	for site, count := range want {
		if sites[site] != count {
			t.Fatalf("sites = %v, want %v", sites, want)
		}
	}
	if violations := claimReadViolations(sites, nil); len(violations) != 2 {
		t.Fatalf("violations = %v, want both bypasses", violations)
	}
	if sites := claimReadSites(files, []string{"Get"}); len(sites) != 0 {
		t.Fatalf("the shared read alone reported %v", sites)
	}
}
