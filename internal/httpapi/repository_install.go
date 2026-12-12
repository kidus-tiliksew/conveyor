package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"

	"github.com/go-chi/chi/v5"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// repositoryInstallLockKey serializes configuration saves and explicit
// install actions per workspace (component-http-api invariant 34).
const repositoryInstallLockKey = "repository-registration"

const (
	repositoryInstallKeyLimit       = 200
	repositoryInstallKeyTooLong     = "repository install idempotency key exceeds the intake limit of 200 characters"
	repositoryNotFoundMessage       = "The repository is not registered in this workspace."
	repositoryInstallExistsMessage  = "An install task for this repository is open or merged."
	repositoryInstallPendingMessage = "Conveyor saved the configuration but did not file the install task. Retry with the repository install action, or save again with install_conveyor set to true."
)

// repositoryInstallAttempt is what a repository's recorded install attempts
// allow next: blocking names the latest mapped task in a state other than
// closed, merged included, and next is one above the highest recorded attempt
// (req-repository-onboarding AC-3.3; component-http-api invariant 33).
type repositoryInstallAttempt struct {
	next     int
	blocking *config.InstallTask
}

func (s *Server) inspectRepositoryInstall(ctx context.Context, repo string) (repositoryInstallAttempt, error) {
	attempts, err := s.Store.ListRepositoryInstallTasks(ctx, repo)
	if err != nil {
		return repositoryInstallAttempt{}, err
	}
	result := repositoryInstallAttempt{next: 1}
	for _, attempt := range attempts {
		if attempt.State != core.TaskClosed {
			result.blocking = &config.InstallTask{ID: attempt.TaskID, State: string(attempt.State)}
		}
		if attempt.Attempt >= result.next {
			result.next = attempt.Attempt + 1
		}
	}
	return result, nil
}

func repositoryInstallKeyFits(workspace, repo string, attempt int) bool {
	return len(store.RepositoryInstallKey(workspace, repo, attempt)) <= repositoryInstallKeyLimit
}

// fileRepositoryInstallTask files one ordinary install task through the one
// intake path. The task takes the repository's name and base, source
// repository-registration, and the request's actor. The control plane writes
// nothing into the repository (req-repository-onboarding AC-3.5, AC-3.6;
// component-http-api invariant 35; DEC-95).
func (s *Server) fileRepositoryInstallTask(ctx context.Context, repo config.Repo, attempt int) (core.Task, error) {
	workspace, _ := store.WorkspaceFromContext(ctx)
	body := fmt.Sprintf("Prepare repository `%s` on base branch `%s` for Conveyor. In the task worktree, run `conveyor repo init` using the explicit `CONVEYOR_ADDR` and `CONVEYOR_WORKSPACE` supplied to the execution child (equivalent to `conveyor --server '<server>' --workspace '<workspace-id>' repo init`), commit, push, and submit for review. Use the registration's server and immutable workspace ID; repo init must authenticate and verify the matching repository registration. If that context is absent or unavailable, report the failed endpoint and missing context rather than infer a host from defaults, SSH configuration, or release instructions.", repo.Name, repo.Base)
	result, err := s.createTaskRecord(ctx, createTaskReq{Body: body, Repo: repo.Name, BaseBranch: repo.Base, Source: core.RepositoryRegistrationSource, repositoryInstallAttempt: attempt}, store.RepositoryInstallKey(workspace, repo.Name, attempt), core.RepositoryRegistrationSource)
	return result.Task, err
}

// fileRepositoryInstallTasks files one install task for each repository whose
// configuration write explicitly opted in. A repository with an open or merged
// install task is skipped (req-repository-onboarding AC-3.1).
func (s *Server) fileRepositoryInstallTasks(ctx context.Context, repos []config.Repo) error {
	for _, repo := range repos {
		attempt, err := s.inspectRepositoryInstall(ctx, repo.Name)
		if err != nil {
			return err
		}
		if attempt.blocking != nil {
			continue
		}
		if _, err := s.fileRepositoryInstallTask(ctx, repo, attempt.next); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) attachRepositoryInstallTasks(ctx context.Context, repos []config.Repo) error {
	for i := range repos {
		repos[i].InstallTask = nil
		tasks, err := s.Store.ListRepositoryInstallTasks(ctx, repos[i].Name)
		if err != nil {
			return err
		}
		if len(tasks) > 0 {
			task := tasks[len(tasks)-1]
			repos[i].InstallTask = &config.InstallTask{ID: task.TaskID, State: string(task.State)}
		}
	}
	return nil
}

type repositoryInstallResponse struct {
	InstallTask config.InstallTask `json:"install_task"`
}

// installWorkspaceRepository serves POST
// /v1/workspace/repositories/{name}/install. It holds the lock that
// PUT /v1/workspace/config takes from the saved-configuration read through
// intake (component-http-api invariants 33 and 34).
func (s *Server) installWorkspaceRepository(w http.ResponseWriter, r *http.Request) {
	err := s.Store.WithTaskSideEffectLock(r.Context(), repositoryInstallLockKey, func(ctx context.Context) error {
		s.installWorkspaceRepositoryLocked(w, r.WithContext(ctx))
		return nil
	})
	if err != nil {
		log.Printf("lock repository registration: %v", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
	}
}

func (s *Server) installWorkspaceRepositoryLocked(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if s.ConfigStore == nil {
		http.Error(w, "workspace config unavailable", http.StatusNotFound)
		return
	}
	name, err := url.PathUnescape(chi.URLParam(r, "name"))
	if err != nil {
		writeValidationError(w, "name", err)
		return
	}
	// The repository, its base, and the actor come only from the saved
	// configuration and the request's credential, never from a body.
	record, err := s.ConfigStore.WorkspaceConfig(ctx)
	if errors.Is(err, store.ErrNotFound) {
		http.Error(w, "workspace config unavailable", http.StatusNotFound)
		return
	}
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	var repo config.Repo
	found := false
	for _, saved := range record.Document.Repos {
		if saved.Name == name {
			repo, found = saved, true
			break
		}
	}
	if !found {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "repository_not_found", "message": repositoryNotFoundMessage})
		return
	}
	attempt, err := s.inspectRepositoryInstall(ctx, repo.Name)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	if attempt.blocking != nil {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "repository_install_exists", "message": repositoryInstallExistsMessage, "install_task": attempt.blocking})
		return
	}
	workspace, _ := store.WorkspaceFromContext(ctx)
	if !repositoryInstallKeyFits(workspace, repo.Name, attempt.next) {
		writeValidationError(w, "name", errors.New(repositoryInstallKeyTooLong))
		return
	}
	task, err := s.fileRepositoryInstallTask(ctx, repo, attempt.next)
	if err != nil {
		writeTaskCreateError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, repositoryInstallResponse{InstallTask: config.InstallTask{ID: task.ID, State: string(task.State)}})
}
