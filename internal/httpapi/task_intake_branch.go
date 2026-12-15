package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

const (
	// invalidTaskBranch answers a branch that a new task cannot take
	// (req-task-branch-assignment AC-2.13). Branch attach uses the same code.
	invalidTaskBranch = "invalid_branch"
	// invalidConsolidation answers a consolidation request without a crate or
	// without any branch to take (req-crates AC-7.8).
	invalidConsolidation = "invalid_consolidation"
	// crateConsolidationExists answers a consolidation request for a crate
	// that already names its consolidation task (req-crates AC-7.8).
	crateConsolidationExists = "crate_consolidation_exists"
)

// intakeBranchInput carries the branch and consolidation fields of a creation
// request. It is apart from the plan fields: neither field changes the plan
// state or any gate. A field supplied with the wrong type, null included, is
// kept as a refusal.
type intakeBranchInput struct {
	Branch        *string
	Consolidation bool
	typeErr       string
}

func (b intakeBranchInput) stated() bool { return b.Branch != nil || b.Consolidation }

// choice is the stated branch choice before any default.
func (b intakeBranchInput) choice() store.TaskIntakeBranch {
	choice := store.TaskIntakeBranch{Consolidation: b.Consolidation}
	if b.Branch != nil {
		choice.Branch = *b.Branch
	}
	return choice
}

// decodeIntakeBranchFields reads the two fields from a task request object.
// Names match case-insensitively, as encoding/json matches the other intake
// fields, and a field supplied under two spellings is refused, so identical
// requests always resolve the same way.
func decodeIntakeBranchFields(fields map[string]json.RawMessage) intakeBranchInput {
	var input intakeBranchInput
	seen := map[string]bool{}
	for name, raw := range fields {
		field := strings.ToLower(name)
		if field != "branch" && field != "consolidation" {
			continue
		}
		if seen[field] {
			return intakeBranchInput{typeErr: field + " is supplied more than once"}
		}
		seen[field] = true
		if field == "branch" {
			if err := json.Unmarshal(raw, &input.Branch); err != nil || input.Branch == nil {
				return intakeBranchInput{typeErr: "branch must be a string"}
			}
			continue
		}
		var value *bool
		if err := json.Unmarshal(raw, &value); err != nil || value == nil {
			return intakeBranchInput{typeErr: "consolidation must be true or false"}
		}
		input.Consolidation = *value
	}
	return input
}

// validateIntakeBranch applies the refusals the request alone decides and
// trims the stated branch (req-crates AC-7.8; req-task-branch-assignment
// AC-2.13).
func validateIntakeBranch(req *createTaskReq) error {
	if req.branch.typeErr != "" {
		code := invalidTaskBranch
		if strings.HasPrefix(req.branch.typeErr, "consolidation") {
			code = invalidConsolidation
		}
		return &taskCreateError{Status: http.StatusBadRequest, Code: code, Message: req.branch.typeErr}
	}
	if req.branch.Consolidation && req.CrateID == "" {
		return &taskCreateError{Status: http.StatusBadRequest, Code: invalidConsolidation, Message: "consolidation requires crate_id"}
	}
	if req.branch.Branch == nil {
		return nil
	}
	branch := strings.TrimSpace(*req.branch.Branch)
	if branch == "" {
		return &taskCreateError{Status: http.StatusBadRequest, Code: invalidTaskBranch, Message: "branch must not be empty; omit it to take the default"}
	}
	req.branch.Branch = &branch
	if err := store.CheckTaskIntakeBranchName(branch); err != nil {
		return taskIntakeBranchCreateError(err)
	}
	return nil
}

// resolveIntakeBranch returns the branch a request with branch fields assigns
// to its task, and sets the base default of a consolidation task. It reads
// the crate and the workspace's crate branches for an early answer. The
// creating transaction checks both again under its locks, and the store's
// branch claim refuses a branch that another open task of the repository
// holds, so this path lists no task (req-crates AC-7.8;
// req-task-branch-assignment AC-2.13).
func (s *Server) resolveIntakeBranch(ctx context.Context, req *createTaskReq, current *config.Config) (string, error) {
	repoBase := "main"
	if current != nil {
		if repo, ok := current.Repo(req.Repo); ok && repo.Base != "" {
			repoBase = repo.Base
		}
	}
	choice := req.branch.choice()
	branch := choice.Branch
	crates, hasCrates := s.Store.(store.CrateStore)
	var crate *store.Crate
	if choice.Consolidation {
		if !hasCrates {
			return "", &taskCreateError{Status: http.StatusNotImplemented, Message: "crates are not available on this store"}
		}
		record, err := crates.GetCrate(ctx, req.CrateID)
		if err != nil {
			var missing *store.CrateNotFoundError
			if errors.As(err, &missing) {
				return "", &taskCreateError{Status: http.StatusNotFound, Code: "crate_not_found", Message: missing.Error()}
			}
			return "", err
		}
		crate = &record.Crate
		if crate.State != store.CrateOpen {
			return "", &taskCreateError{Status: http.StatusConflict, Code: "crate_closed", Message: (&store.CrateClosedError{ID: crate.ID}).Error()}
		}
		if branch == "" {
			if crate.Branch == nil {
				return "", &taskCreateError{Status: http.StatusBadRequest, Code: invalidConsolidation, Message: "crate " + crate.ID + " has no branch, so a consolidation task must name its branch"}
			}
			branch = *crate.Branch
			if err := store.CheckTaskIntakeBranchName(branch); err != nil {
				return "", taskIntakeBranchCreateError(err)
			}
		}
		if req.BaseBranch == "" {
			req.BaseBranch = repoBase
		}
	}
	if branch == repoBase {
		return "", taskIntakeBranchCreateError(&store.TaskIntakeBranchError{Branch: branch, Reason: "it is the base branch of repository " + req.Repo})
	}
	// IsCrateBranch does not say which crate has the branch. For the crate's
	// own branch the creating transaction alone looks for a second crate with
	// it, under the branch lock.
	ownBranch := crate != nil && crate.Branch != nil && *crate.Branch == branch
	held := false
	if hasCrates && !ownBranch {
		var err error
		if held, err = crates.IsCrateBranch(ctx, branch); err != nil {
			return "", err
		}
	}
	if err := store.CheckTaskIntakeCrateBranch(choice, core.Task{Branch: branch}, crate, held); err != nil {
		return "", taskIntakeBranchCreateError(err)
	}
	return branch, nil
}

// taskIntakeBranchCreateError maps a branch or consolidation refusal to its
// answer, and returns nil for any other error.
func taskIntakeBranchCreateError(err error) error {
	var linked *store.CrateConsolidationError
	var refused *store.TaskIntakeBranchError
	var occupied *store.BranchInUseError
	switch {
	case errors.As(err, &linked):
		return &taskCreateError{Status: http.StatusConflict, Code: crateConsolidationExists, Message: linked.Error()}
	case errors.As(err, &occupied):
		return &taskCreateError{Status: http.StatusConflict, Code: "branch_in_use", Message: occupied.Error()}
	case errors.As(err, &refused) && refused.Conflict:
		return &taskCreateError{Status: http.StatusConflict, Code: invalidTaskBranch, Message: refused.Error()}
	case errors.As(err, &refused):
		return &taskCreateError{Status: http.StatusBadRequest, Code: invalidTaskBranch, Message: refused.Error()}
	}
	return nil
}
