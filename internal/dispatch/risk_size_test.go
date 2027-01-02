package dispatch

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	githubtrigger "github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

func countOf(n int) *int { return &n }

// A head's path rating counts non-generated lines against the declared
// thresholds, sees both names of a rename, and falls back to high when it
// needs a count it cannot read. Submission and refresh give the same rating
// for the same comparison.
func TestRecordHeadPathRiskLineThresholds(t *testing.T) {
	base, head := strings.Repeat("b", 40), strings.Repeat("a", 40)
	declared := []byte("schema_version: 1\nrules: []\ngenerated_paths: [gen/**]\nline_thresholds:\n  - {above_lines: 10, min_tier: medium}\n")
	for _, tc := range []struct {
		name         string
		declaration  []byte
		files        []riskpolicy.FileLines
		filesErr     error
		wantTier     riskpolicy.Tier
		wantApproval int
		wantReason   string
	}{
		{"missing count with thresholds takes high", declared, []riskpolicy.FileLines{{Path: "a.go", Additions: countOf(1)}}, nil, riskpolicy.TierHigh, 0, "line counts could not be read in full"},
		{"under the threshold", declared, []riskpolicy.FileLines{{Path: "a.go", Additions: countOf(10), Deletions: countOf(0)}}, nil, riskpolicy.TierLow, 0, "no sensitive path rule matched"},
		{"over the threshold", declared, []riskpolicy.FileLines{{Path: "a.go", Additions: countOf(11), Deletions: countOf(0)}}, nil, riskpolicy.TierMedium, 0, "11 non-generated changed lines exceed the 10-line threshold (medium)"},
		{"generated lines only", declared, []riskpolicy.FileLines{{Path: "gen/a.go", Additions: countOf(900), Deletions: countOf(0)}}, nil, riskpolicy.TierLow, 0, "no sensitive path rule matched"},
		{"unread counts take high", declared, nil, errors.New("compare lists 300 or more files"), riskpolicy.TierHigh, 0, "changed file names could not be read in full: compare lists 300 or more files"},
		{"renamed risk declaration", []byte("schema_version: 1\nrules: []\n"), []riskpolicy.FileLines{{Path: "docs/risk.yaml", PreviousPath: riskpolicy.DeclarationPath, Additions: countOf(0), Deletions: countOf(0)}}, nil, riskpolicy.TierMedium, 1, "risk declaration (medium)"},
		{"renamed verification rules beside a file with no count", []byte("schema_version: 1\nrules: []\n"), []riskpolicy.FileLines{{Path: "docs/rules.yaml", PreviousPath: riskpolicy.VerificationDeclarationPath, Additions: countOf(0), Deletions: countOf(0)}, {Path: "big.bin"}}, nil, riskpolicy.TierMedium, 1, "verification rules (medium)"},
		{"unread file names take high without thresholds", []byte("schema_version: 1\nrules: []\n"), nil, errors.New("a renamed file has no old name"), riskpolicy.TierHigh, 0, "changed file names could not be read in full: a renamed file has no old name"},
		{"verification rules under a generated pattern", []byte("schema_version: 1\nrules: []\ngenerated_paths: [\".conveyor/**\"]\n"), []riskpolicy.FileLines{{Path: riskpolicy.VerificationDeclarationPath, Additions: countOf(1), Deletions: countOf(0)}}, nil, riskpolicy.TierMedium, 1, "verification rules (medium)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := store.WithWorkspace(store.WithActor(context.Background(), store.SystemActor()), "test")
			paths := []string{}
			for _, file := range tc.files {
				paths = append(paths, file.Path)
			}
			declaration := func(context.Context, string, string) riskpolicy.DeclarationInput {
				return riskpolicy.DeclarationInput{State: riskpolicy.DeclarationPresent, Bytes: tc.declaration}
			}

			submitted := store.NewMemory()
			task := riskTask(t, ctx, submitted, "risk-size", riskpolicy.ModeEnforce)
			fileReads := 0
			rating, _, err := RecordHeadPathRisk(ctx, submitted, HeadPathRiskInput{Task: task, Repository: "acme/app", BaseSHA: base, HeadSHA: head,
				Declaration:  declaration,
				ChangedPaths: func(context.Context) ([]string, error) { return paths, nil },
				ChangedFiles: func(context.Context) ([]riskpolicy.FileLines, error) { fileReads++; return tc.files, tc.filesErr },
			})
			if err != nil {
				t.Fatal(err)
			}
			if fileReads != 1 || rating.Tier != tc.wantTier || rating.HumanApprovals != tc.wantApproval || !strings.Contains(rating.Reason, tc.wantReason) {
				t.Fatalf("file reads=%d rating=%+v, want %s with %d approvals and reason %q", fileReads, rating, tc.wantTier, tc.wantApproval, tc.wantReason)
			}

			refreshed := store.NewMemory()
			refreshTask := riskTask(t, ctx, refreshed, "risk-size", riskpolicy.ModeEnforce)
			cfg := &config.Config{Workspace: "test", Repos: []config.Repo{{Name: "app", GitHub: "acme/app"}}}
			d := New(refreshed, cfg, nil)
			d.DiscoverRiskDeclaration = declaration
			d.ReviewChangedPaths = func(context.Context, *config.Config, core.Task) ([]string, error) { return paths, nil }
			d.ReviewChangedFiles = func(_ context.Context, _ *config.Config, comparison core.Task) ([]riskpolicy.FileLines, error) {
				if comparison.BaseBranch != base || comparison.ReviewedHeadSHA != head {
					t.Fatalf("refresh read files of %s...%s, want the observed base and head", comparison.BaseBranch, comparison.ReviewedHeadSHA)
				}
				return tc.files, tc.filesErr
			}
			observed := githubtrigger.PullRequest{HeadSHA: head, BaseSHA: base}
			if _, err := d.recordRefreshPathRisk(ctx, cfg, refreshTask, observed); err != nil {
				t.Fatal(err)
			}
			ratings, err := refreshed.ListTaskRiskRatings(ctx, refreshTask.ID)
			if err != nil || len(ratings) != 1 {
				t.Fatalf("refresh ratings=%+v err=%v", ratings, err)
			}
			if ratings[0].Tier != rating.Tier || ratings[0].Reason != rating.Reason || ratings[0].HumanApprovals != rating.HumanApprovals {
				t.Fatalf("refresh rated %+v, submission rated %+v", ratings[0], rating)
			}
		})
	}
}
