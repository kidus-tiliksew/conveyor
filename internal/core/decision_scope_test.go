package core

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

func scopeDecision(id string, change func(*Decision)) Decision {
	decision := Decision{ID: id, Statement: "Statement of " + id, Status: DecisionConfirmed, ConfirmedAt: time.Unix(1, 0)}
	change(&decision)
	return decision
}

func governs(repository string, paths ...string) func(*Decision) {
	return func(d *Decision) { d.Governs = []GovernedScope{{Repository: repository, Paths: paths}} }
}

func TestSelectDecisionScope(t *testing.T) {
	decisions := []Decision{
		scopeDecision("DEC-10", governs("app", "internal/core/**", "internal/core/a.go", "web/**")),
		scopeDecision("DEC-2", func(d *Decision) {
			d.RequirementIDs, d.Summary = []string{"req-b", "req-a", "req-other"}, "A plain summary."
			d.Governs = []GovernedScope{{Repository: "other", Paths: []string{"**"}}, {Repository: "app", Paths: []string{"docs/*.md"}}}
		}),
		scopeDecision("DEC-3", governs("other", "**")),
		scopeDecision("DEC-4", func(d *Decision) { d.Statement = "Cites req-a and internal/core/a.go in words only." }),
		scopeDecision("DEC-5", func(d *Decision) { d.RequirementIDs = []string{"req-a"}; d.Status = DecisionProposed }),
		scopeDecision("DEC-6", func(d *Decision) { d.RequirementIDs = []string{"req-a"}; d.Status = DecisionDismissed }),
		scopeDecision("DEC-7", func(d *Decision) { d.RequirementIDs = []string{"req-a"}; d.Status = DecisionSuperseded }),
		scopeDecision("DEC-8", func(d *Decision) { d.RequirementIDs = []string{"req-a"}; d.SupersededBy = "DEC-9" }),
		scopeDecision("DEC-9", func(d *Decision) { d.RequirementIDs = []string{"req"} }),
	}
	for _, test := range []struct {
		name    string
		subject DecisionScopeSubject
		want    []DecisionScopeMatch
	}{
		{"requirement and path reasons stay together", DecisionScopeSubject{Repository: "app", RequirementIDs: []string{"req-b", "req-a", "req-a"},
			Paths: DecisionScopePaths{Files: []string{"internal/core/b.go", "docs/guide.md", "internal/core/a.go"}}}, []DecisionScopeMatch{
			{ID: "DEC-2", Summary: "A plain summary.", RequirementIDs: []string{"req-a", "req-b"}, Repository: "app", GovernedPaths: []string{"docs/*.md"}, MatchingPaths: []string{"docs/guide.md"}, MatchingPathCount: 1},
			{ID: "DEC-10", Summary: "Statement of DEC-10", Repository: "app", GovernedPaths: []string{"internal/core/**", "internal/core/a.go"}, MatchingPaths: []string{"internal/core/a.go", "internal/core/b.go"}, MatchingPathCount: 2},
		}},
		{"a task with no requirement still matches a path", DecisionScopeSubject{Repository: "app", Paths: DecisionScopePaths{Files: []string{"web/app.tsx"}}}, []DecisionScopeMatch{
			{ID: "DEC-10", Summary: "Statement of DEC-10", Repository: "app", GovernedPaths: []string{"web/**"}, MatchingPaths: []string{"web/app.tsx"}, MatchingPathCount: 1},
		}},
		{"a declared folder meets a narrower glob", DecisionScopeSubject{Repository: "app", Paths: DecisionScopePaths{Patterns: []string{"docs/**"}}}, []DecisionScopeMatch{
			{ID: "DEC-2", Summary: "A plain summary.", Repository: "app", GovernedPaths: []string{"docs/*.md"}, MatchingPaths: []string{"docs/**"}, MatchingPathCount: 1},
		}},
		{"nothing applies", DecisionScopeSubject{Repository: "app", RequirementIDs: []string{"req-none"}, Paths: DecisionScopePaths{Files: []string{"go.mod"}}}, []DecisionScopeMatch{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, omitted := SelectDecisionScope(decisions, test.subject)
			if !reflect.DeepEqual(got, test.want) {
				t.Fatalf("matches=%+v\nwant    %+v", got, test.want)
			}
			// DEC-2, DEC-3, DEC-4, DEC-9 and DEC-10 are active.
			if omitted != 5-len(test.want) {
				t.Fatalf("omitted=%d with %d matches", omitted, len(got))
			}
		})
	}
}

func TestSelectDecisionScopeKeepsEveryMatchAndBoundsPaths(t *testing.T) {
	var decisions []Decision
	for i := 250; i > 0; i-- {
		decisions = append(decisions, scopeDecision(fmt.Sprintf("DEC-%d", i), func(d *Decision) {
			d.Summary, d.Governs = strings.Repeat("long ", 200), []GovernedScope{{Repository: "app", Paths: []string{"**"}}}
		}))
	}
	var files []string
	for i := range 50 {
		files = append(files, fmt.Sprintf("a/%02d.go", i))
	}
	matches, omitted := SelectDecisionScope(decisions, DecisionScopeSubject{Repository: "app", Paths: DecisionScopePaths{Files: files}})
	if len(matches) != 250 || omitted != 0 || matches[0].ID != "DEC-1" || matches[249].ID != "DEC-250" {
		t.Fatalf("matches=%d omitted=%d", len(matches), omitted)
	}
	for _, match := range matches {
		if len(match.MatchingPaths) != DecisionScopePathLimit || match.MatchingPathCount != 50 || len(match.Summary) > DecisionSummaryMaxBytes {
			t.Fatalf("match=%+v", match)
		}
	}
}

func TestDeclaredScopePaths(t *testing.T) {
	for _, test := range []struct {
		name, text      string
		files, patterns []string
	}{
		{"quoted, with line suffixes", "See `./internal/a.go:12`, `internal/b.go:3–9` and `internal/c.go#L4-L8`.", []string{"internal/a.go", "internal/b.go", "internal/c.go"}, nil},
		{"prose", "Change internal/a.go (and web/src/b.tsx:4), then README.md.", []string{"README.md", "internal/a.go", "web/src/b.tsx"}, nil},
		{"list items", "- internal/store: the reads\n2. [ ] cmd/tool/main.go\n* `Makefile`", []string{"Makefile", "cmd/tool/main.go", "internal/store"}, []string{"internal/store/**"}},
		{"folders and globs", "Edit `web/src/` and internal/core/decision*.go and `web/**` and ./internal/pack/...", nil, []string{"internal/core/decision*.go", "internal/pack/**", "web/**", "web/src/**"}},
		{"braces", "internal/workorder/{service, delivery}.go, internal/workorder/{scope_{a,b}}.go, x/{y,z}/", []string{"internal/workorder/delivery.go", "internal/workorder/scope_a.go", "internal/workorder/scope_b.go", "internal/workorder/service.go"}, []string{"x/y/**", "x/z/**"}},
		{"bold and links", "**internal/a.go** and [the guide](docs/guide.md)", []string{"docs/guide.md", "internal/a.go"}, nil},
		{"dotfiles", "`.github/workflows/ci.yml` `.gitignore`", []string{".github/workflows/ci.yml", ".gitignore"}, nil},
		{"brackets in a quoted name", "`app/(auth)/[id]/page.tsx`", []string{"app/(auth)/[id]/page.tsx"}, nil},
		{"addresses", "https://example.com/a/b.go github.com/org/repo/a.go `http://x/y.md` www.site.org/a.html", nil, nil},
		{"outside the repository", "/etc/hosts.txt ~/notes.md ../other/a.go `a/../../b.go` `/v1/decisions`", nil, nil},
		{"prose that is no path", "Use read/write and `Decision.IsActive` e.g. v1.2 and 2/3/4 and DEC-1 and x = {a: 1}.", nil, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := DeclaredScopePaths(test.text)
			if !reflect.DeepEqual(got, DecisionScopePaths{Files: test.files, Patterns: test.patterns}) {
				t.Fatalf("paths=%+v\nwant files=%q patterns=%q", got, test.files, test.patterns)
			}
		})
	}
}

func TestDeclaredScopePathsBoundsBraces(t *testing.T) {
	got := DeclaredScopePaths("a/" + strings.Repeat("{b,c}", 12) + ".go")
	if len(got.Files) != 0 || len(got.Patterns) != 1 || !MatchGovernedPath(got.Patterns[0], "a/bcbcbcbcbcbc.go") {
		t.Fatalf("paths=%+v", got)
	}
}

func TestPlanFilesSection(t *testing.T) {
	plan := "## Approach\nRead `other/a.go`.\n\n## Files Touched\r\n- in/a.go\n```\n# not a heading in/b.go\n```\n### Web\n- web/c.ts\n\n## Ordering\n- out/d.go\n"
	got := DeclaredScopePaths(PlanFilesSection(plan))
	if want := []string{"in/a.go", "in/b.go", "web/c.ts"}; !reflect.DeepEqual(got.Files, want) {
		t.Fatalf("files=%q, want %q", got.Files, want)
	}
	if got := PlanFilesSection("## Approach\n- a/b.go\n"); got != "" {
		t.Fatalf("a plan without the section gave %q", got)
	}
}
