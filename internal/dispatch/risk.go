package dispatch

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

// ErrNoChangedFileReader reports that a caller has no reader of changed
// files, as a test that supplies only changed paths does. It differs from a
// failed read, which is incomplete path evidence.
var ErrNoChangedFileReader = errors.New("no changed-file reader is configured")

// HeadPathRiskInput is what RecordHeadPathRisk needs to rate one submitted
// head. Declaration and ChangedPaths are read only when the task's frozen
// risk mode is record or enforce and the head has no path rating yet, so a
// task with mode off and a replayed head make no risk read.
type HeadPathRiskInput struct {
	Task core.Task
	// Repository is the GitHub slug; empty when the repository has none.
	Repository string
	// BaseSHA is the pull request's observed base commit. The declaration is
	// read there and never at the head (req-risk-based-review AC-3.2).
	BaseSHA      string
	HeadSHA      string
	Declaration  func(ctx context.Context, slug, revision string) riskpolicy.DeclarationInput
	ChangedPaths func(ctx context.Context) ([]string, error)
	// ChangedFiles reads the same comparison's files with their old names and
	// line counts. Nil means no reader, so old rename names go unseen and a
	// declared line threshold falls back to high.
	ChangedFiles func(ctx context.Context) ([]riskpolicy.FileLines, error)
}

// RecordHeadPathRisk records a head's path minimums once, before the head's
// review handoff (req-risk-based-review AC-5.1, AC-5.4, AC-3.4, AC-3.5;
// component-submission-merge invariant 67). Submission and refresh share it. A
// declaration or changed-path list that cannot be read gives high with a
// recorded reason and never refuses the caller; only a store failure returns
// an error. No model is called. It reports the recorded rating, and false
// when the task is not rated or the head already had a rating.
func RecordHeadPathRisk(ctx context.Context, st store.Store, in HeadPathRiskInput) (core.RiskRating, bool, error) {
	if !in.Task.SetupContract.Risk.Enabled() || strings.TrimSpace(in.HeadSHA) == "" {
		return core.RiskRating{}, false, nil
	}
	ratings, err := st.ListTaskRiskRatings(ctx, in.Task.ID)
	if err != nil {
		return core.RiskRating{}, false, fmt.Errorf("read risk ratings: %w", err)
	}
	key := core.PathRiskKey(in.HeadSHA)
	for _, rating := range ratings {
		if rating.Key == key {
			return rating, false, nil
		}
	}
	declaration := riskpolicy.DeclarationInput{State: riskpolicy.DeclarationUnknown}
	switch {
	case in.Repository == "":
		declaration.Reason = "the repository has no GitHub repository to read the declaration from"
	case in.BaseSHA == "":
		declaration.Reason = "the pull request base commit is unknown"
	case in.Declaration == nil:
		declaration.Reason = "no declaration reader is configured"
	default:
		declaration = in.Declaration(ctx, in.Repository, in.BaseSHA)
	}
	if err := ctx.Err(); err != nil {
		return core.RiskRating{}, false, err
	}
	pathInput := riskpolicy.PathInput{Declaration: declaration, ChangedPathsComplete: true}
	if in.ChangedPaths == nil {
		pathInput.ChangedPathsComplete, pathInput.ChangedPathsReason = false, "no changed-path reader is configured"
	} else if paths, pathErr := in.ChangedPaths(ctx); pathErr != nil {
		if err := ctx.Err(); err != nil {
			return core.RiskRating{}, false, err
		}
		pathInput.ChangedPathsComplete, pathInput.ChangedPathsReason = false, riskReasonText(pathErr.Error())
	} else {
		pathInput.ChangedPaths = paths
	}
	if in.ChangedFiles != nil {
		files, fileErr := in.ChangedFiles(ctx)
		if err := ctx.Err(); err != nil {
			return core.RiskRating{}, false, err
		}
		switch {
		case errors.Is(fileErr, ErrNoChangedFileReader):
			// A caller with only a path reader rates as before file lists.
		case fileErr != nil:
			pathInput.Files = &riskpolicy.FileInput{Reason: riskReasonText(fileErr.Error())}
		default:
			pathInput.Files = &riskpolicy.FileInput{Files: files, Complete: true}
		}
	}
	minimum := riskpolicy.PathMinimums(pathInput)
	rating := core.RiskRating{
		TaskID: in.Task.ID, Key: key, Source: core.RiskSourcePathRule, Tier: minimum.Tier,
		HeadSHA: in.HeadSHA, BaseSHA: in.BaseSHA, DeclarationState: declaration.State,
		Reason: pathRiskReason(minimum), MatchedRules: minimum.Matches, HumanApprovals: minimum.HumanApprovals,
	}
	recorded, created, err := st.RecordRiskRating(ctx, rating)
	if err != nil {
		return core.RiskRating{}, false, fmt.Errorf("record path risk rating: %w", err)
	}
	return recorded, created, nil
}

// pathRiskReason states why a head has its path minimum: the high-fallback
// reasons, the matched rules, or that no sensitive path matched.
func pathRiskReason(minimum riskpolicy.PathMinimum) string {
	parts := make([]string, 0, len(minimum.Reasons)+1)
	for _, reason := range minimum.Reasons {
		parts = append(parts, riskReasonText(reason))
	}
	if len(minimum.Matches) > 0 {
		names := make([]string, 0, len(minimum.Matches))
		for _, match := range minimum.Matches {
			names = append(names, fmt.Sprintf("%s (%s)", riskReasonText(match.Description), match.MinTier))
		}
		parts = append(parts, "matched path rules: "+strings.Join(names, ", "))
	}
	if minimum.SizeThreshold != nil && minimum.NonGeneratedLines != nil {
		parts = append(parts, fmt.Sprintf("%d non-generated changed lines exceed the %d-line threshold (%s)", *minimum.NonGeneratedLines, minimum.SizeThreshold.AboveLines, minimum.SizeThreshold.MinTier))
	}
	if len(parts) == 0 {
		return "no sensitive path rule matched the changed paths"
	}
	return riskReasonText(strings.Join(parts, "; "))
}

// ReviewBranchChangedFiles reads the changed files, with old names and line
// counts, of the same comparison ReviewBranchChangedPaths reads.
func ReviewBranchChangedFiles(ctx context.Context, cfg *config.Config, task core.Task) ([]riskpolicy.FileLines, error) {
	repo, ok := cfg.Repo(task.Repo)
	if !ok {
		return nil, fmt.Errorf("repository %q is not configured", task.Repo)
	}
	return github.CompareChangedFiles(ctx, repo.GitHub, task.BaseBranch, task.ReviewedHeadSHA)
}

// riskReasonText makes recorded text one line of bounded length.
func riskReasonText(text string) string {
	text = strings.Join(strings.Fields(text), " ")
	if utf8.RuneCountInString(text) > core.MaxRiskReasonRunes {
		runes := []rune(text)
		text = string(runes[:core.MaxRiskReasonRunes-1]) + "…"
	}
	if text == "" {
		return "no reason was given"
	}
	return text
}

// refreshPathRead is the changed-path list a refresh's path rating read, so
// the head's risk order copies the same list. read is false when the head
// was rated earlier and nothing was read now.
type refreshPathRead struct {
	paths []string
	read  bool
}

// recordRefreshPathRisk rates a refresh head before its approval is marked
// stale and its refresh is dispatched or skipped (req-risk-based-review
// AC-5.1; component-submission-merge invariant 67). It returns the changed paths it
// read in full.
func (d *Dispatcher) recordRefreshPathRisk(ctx context.Context, cfg *config.Config, task core.Task, observed github.PullRequest) (refreshPathRead, error) {
	if !task.SetupContract.Risk.Enabled() {
		return refreshPathRead{}, nil
	}
	repo, _ := cfg.Repo(task.Repo)
	// The rating reads the head's paths and then its files from one
	// comparison.
	ctx = github.WithCompareCache(ctx)
	var rated refreshPathRead
	_, _, err := RecordHeadPathRisk(ctx, d.Store, HeadPathRiskInput{
		Task: task, Repository: repo.GitHub, BaseSHA: observed.BaseSHA, HeadSHA: observed.HeadSHA,
		Declaration: d.DiscoverRiskDeclaration,
		ChangedPaths: func(ctx context.Context) ([]string, error) {
			paths, err := d.refreshChangedPaths(ctx, cfg, task, observed)
			if err == nil {
				rated = refreshPathRead{paths: paths, read: true}
			}
			return paths, err
		},
		ChangedFiles: d.refreshChangedFiles(cfg, task, observed),
	})
	return rated, err
}

// refreshChangedFiles returns the reader of a refresh head's changed files
// against the observed base commit, or nil when the dispatcher has none.
func (d *Dispatcher) refreshChangedFiles(cfg *config.Config, task core.Task, observed github.PullRequest) func(context.Context) ([]riskpolicy.FileLines, error) {
	read := d.ChangedFilesReader()
	if read == nil {
		return nil
	}
	return func(ctx context.Context) ([]riskpolicy.FileLines, error) {
		if observed.BaseSHA == "" {
			return nil, fmt.Errorf("the pull request base commit is unknown")
		}
		comparison := task
		comparison.ReviewedHeadSHA, comparison.BaseBranch = observed.HeadSHA, observed.BaseSHA
		files, err := read(ctx, cfg, comparison)
		startupPRRunFrom(ctx).noteLimit(err)
		return files, err
	}
}

// refreshChangedPaths reads a refresh head's complete changed paths against
// the observed base commit.
func (d *Dispatcher) refreshChangedPaths(ctx context.Context, cfg *config.Config, task core.Task, observed github.PullRequest) ([]string, error) {
	changedPaths := d.ReviewChangedPaths
	if changedPaths == nil {
		changedPaths = ReviewBranchChangedPaths
	}
	comparison := task
	comparison.ReviewedHeadSHA, comparison.BaseBranch = observed.HeadSHA, observed.BaseSHA
	if observed.BaseSHA == "" {
		return nil, fmt.Errorf("the pull request base commit is unknown")
	}
	paths, err := changedPaths(ctx, cfg, comparison)
	startupPRRunFrom(ctx).noteLimit(err)
	return paths, err
}
