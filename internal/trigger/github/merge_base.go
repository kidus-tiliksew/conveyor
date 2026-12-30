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

// CommitParents returns the parents of one commit in their order. A merge
// commit names the branch that it merged into first.
func CommitParents(ctx context.Context, repo, sha string) ([]string, error) {
	return commitParents(ctx, repo, sha, gh)
}

func commitParents(ctx context.Context, repo, sha string, run ghRunner) ([]string, error) {
	if !fullCommitID(sha) {
		return nil, fmt.Errorf("parents of %q: a full commit ID is required", sha)
	}
	raw, err := run(ctx, "api", "repos/"+repo+"/git/commits/"+sha)
	if err != nil {
		return nil, fmt.Errorf("parents of %s: %w", sha, forgeCallError(err))
	}
	var commit struct {
		SHA     string `json:"sha"`
		Parents []struct {
			SHA string `json:"sha"`
		} `json:"parents"`
	}
	if json.Unmarshal(raw, &commit) != nil || commit.SHA != sha || len(commit.Parents) == 0 {
		return nil, fmt.Errorf("parents of %s: %w", sha, forgeResponseError("missing or malformed parents"))
	}
	parents := []string{}
	for _, parent := range commit.Parents {
		if !fullCommitID(parent.SHA) {
			return nil, fmt.Errorf("parents of %s: %w", sha, forgeResponseError("malformed parent"))
		}
		parents = append(parents, parent.SHA)
	}
	return parents, nil
}
