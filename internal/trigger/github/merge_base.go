package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
)

// MergeBase returns the commit that head branched from base at. GitHub merges
// the changes since that commit, so commits that reached base later are not
// part of the pull request's change.
func MergeBase(ctx context.Context, repo, base, head string) (string, error) {
	return mergeBase(ctx, repo, base, head, gh)
}

func mergeBase(ctx context.Context, repo, base, head string, run ghRunner) (string, error) {
	if !fullCommitID(base) || !fullCommitID(head) {
		return "", fmt.Errorf("merge base of %q and %q: full commit IDs are required", base, head)
	}
	raw, err := run(ctx, "api", "repos/"+repo+"/compare/"+url.PathEscape(base)+"..."+url.PathEscape(head)+"?per_page=1&page=1")
	if err != nil {
		return "", fmt.Errorf("merge base of %s: %w", head, forgeCallError(err))
	}
	var comparison struct {
		BaseCommit struct {
			SHA string `json:"sha"`
		} `json:"base_commit"`
		MergeBaseCommit struct {
			SHA string `json:"sha"`
		} `json:"merge_base_commit"`
	}
	if json.Unmarshal(raw, &comparison) != nil || comparison.BaseCommit.SHA != base || !fullCommitID(comparison.MergeBaseCommit.SHA) {
		return "", fmt.Errorf("merge base of %s: %w", head, forgeResponseError("missing or malformed merge base"))
	}
	return comparison.MergeBaseCommit.SHA, nil
}
