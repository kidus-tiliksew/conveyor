package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/redact"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// taskEditInput is the body of PATCH /v1/tasks/{id} and the arguments of the
// edit_task agent tool. An absent field keeps its value.
type taskEditInput struct {
	RequestID             string    `json:"request_id"`
	Reason                string    `json:"reason"`
	Title                 *string   `json:"title"`
	Body                  *string   `json:"body"`
	Repo                  *string   `json:"repo"`
	BaseBranch            *string   `json:"base_branch"`
	RequirementIDs        *[]string `json:"requirement_ids"`
	AddRequirementIDs     []string  `json:"add_requirement_ids"`
	RemoveRequirementIDs  []string  `json:"remove_requirement_ids"`
	SystemDesignIDs       *[]string `json:"system_design_ids"`
	AddSystemDesignIDs    []string  `json:"add_system_design_ids"`
	RemoveSystemDesignIDs []string  `json:"remove_system_design_ids"`
}

// taskEditFields are the names taskEditInput accepts, besides the workspace
// that the agent tool also takes.
var taskEditFields = []string{
	"request_id", "reason", "title", "body", "repo", "base_branch",
	"requirement_ids", "add_requirement_ids", "remove_requirement_ids",
	"system_design_ids", "add_system_design_ids", "remove_system_design_ids",
}

// taskEditResponse is the edit's answer: what changed, the task as it now
// stands, and advice on a new description when there is any.
type taskEditResponse struct {
	store.EditTaskResult
	SizeWarnings []string `json:"size_warnings,omitempty"`
}

// taskEditRequestError refuses a request before the store sees it.
type taskEditRequestError struct {
	Status  int
	Code    string
	Message string
}

func (e *taskEditRequestError) Error() string { return e.Message }

// editTask is PATCH /v1/tasks/{id} under operate_gates. It edits an open
// task's title, body, repository, base branch, and requirement and design
// links before any implement, verify, or review work order has been claimed,
// and records the actor, the reason, and each field change on the timeline.
func (s *Server) editTask(w http.ResponseWriter, r *http.Request) {
	body, err := readBoundedBody(w, r, taskCreateBodyLimit)
	if errors.Is(err, errBodyTooLarge) {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": err.Error()})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": store.TaskEditInvalid, "message": err.Error()})
		return
	}
	var input taskEditInput
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": store.TaskEditInvalid, "message": err.Error()})
		return
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": store.TaskEditInvalid, "message": "expected one task edit object"})
		return
	}
	r, releaseRouting := s.holdRouting(r)
	defer releaseRouting()
	taskID := chi.URLParam(r, "id")
	editCtx, outcome := store.WithMutationOutcome(r.Context())
	result, err := s.editTaskRecord(editCtx, taskID, input)
	// Editing a task is the person's participation in it. An edit that
	// changes nothing subscribes nobody.
	if outcome.Committed() {
		s.participate(r.Context(), "", taskID)
	}
	if err != nil {
		writeTaskEditError(w, r, err)
		return
	}
	s.writeRedactedTaskJSON(w, r, http.StatusOK, result)
}

// editTaskRecord is the edit path REST and the agent tool share. It checks
// the request alone, resolves a new repository against workspace
// configuration, redacts the title and the reason, and runs the store
// command, which decides everything that reads stored state.
func (s *Server) editTaskRecord(ctx context.Context, taskID string, input taskEditInput) (taskEditResponse, error) {
	request, err := store.PrepareEditTaskRequest(store.EditTaskRequest{
		TaskID: taskID, RequestID: input.RequestID, Reason: input.Reason,
		Title: input.Title, Body: input.Body, Repo: input.Repo, BaseBranch: input.BaseBranch,
		RequirementIDs: input.RequirementIDs, AddRequirementIDs: input.AddRequirementIDs, RemoveRequirementIDs: input.RemoveRequirementIDs,
		SystemDesignIDs: input.SystemDesignIDs, AddSystemDesignIDs: input.AddSystemDesignIDs, RemoveSystemDesignIDs: input.RemoveSystemDesignIDs,
	})
	if err != nil {
		return taskEditResponse{}, err
	}
	if request.Repo != nil {
		base, err := s.taskEditRepoBase(ctx, *request.Repo)
		if err != nil {
			return taskEditResponse{}, err
		}
		request.RepoBaseBranch = base
	}
	// A title or a reason can hold a secret. Only the body is kept as
	// written, as at intake.
	if request.Title != nil {
		title, _, err := s.redactIntakeTitle(ctx, *request.Title)
		if err != nil {
			return taskEditResponse{}, err
		}
		request.Title = &title
	}
	// The same stored-secret redactor cleans the reason and the audit copy
	// of every other text the edit records, such as the request ID and the
	// branch names. The retry identity and the task row keep the real values.
	redactor, err := redact.WithSecrets(ctx, s.redactionSecrets(), nil)
	if err != nil {
		return taskEditResponse{}, intakeStoreFailure("task edit redaction is unavailable", err)
	}
	request.Reason, _ = redactor.Redact(request.Reason)
	request.AuditRedactor = redactor
	result, err := s.Store.EditTaskCommand(ctx, request)
	if err != nil {
		return taskEditResponse{}, err
	}
	if err := s.nameTaskCrates(ctx, &result.Task); err != nil {
		return taskEditResponse{}, err
	}
	response := taskEditResponse{EditTaskResult: result}
	if request.Body != nil {
		response.SizeWarnings = core.TaskDescriptionWarnings(*request.Body)
	}
	return response, nil
}

// taskEditRepoBase refuses a repository the workspace does not configure and
// returns the base branch a move to it takes when the request names none.
func (s *Server) taskEditRepoBase(ctx context.Context, repo string) (string, error) {
	repos := s.Repos
	base := "main"
	if s.ConfigProvider != nil {
		current, err := s.ConfigProvider(ctx)
		if err != nil {
			return "", intakeStoreFailure("workspace configuration is unavailable", err)
		}
		if current != nil {
			repos = current.RepoNames()
			if configured, ok := current.Repo(repo); ok && strings.TrimSpace(configured.Base) != "" {
				base = configured.Base
			}
		}
	}
	if repos != nil && !contains(repos, repo) {
		return "", &taskEditRequestError{Status: http.StatusBadRequest, Code: "unknown_repo", Message: "unknown repo " + repo + ". Nothing changed."}
	}
	return base, nil
}

// classifyTaskEditError names the status and code of an edit refusal. An
// empty code is a store failure or a missing task.
func classifyTaskEditError(err error) (status int, code string, otherTaskID string) {
	var (
		requestErr   *taskEditRequestError
		editErr      *store.TaskEditError
		inUse        *store.BranchInUseError
		reference    *store.TaskContextReferenceError
		reqArchived  *store.RequirementArchivedError
		designArchiv *store.SystemDesignArchivedError
		createErr    *taskCreateError
	)
	switch {
	case errors.As(err, &requestErr):
		return requestErr.Status, requestErr.Code, ""
	case errors.As(err, &editErr):
		if editErr.Conflict() {
			return http.StatusConflict, editErr.Code, ""
		}
		return http.StatusBadRequest, editErr.Code, ""
	case errors.As(err, &inUse):
		return http.StatusConflict, "branch_in_use", inUse.OtherTaskID
	case errors.As(err, &reqArchived):
		return http.StatusConflict, "requirement_archived", ""
	case errors.As(err, &designArchiv):
		return http.StatusConflict, "system_design_archived", ""
	case errors.As(err, &reference):
		return http.StatusBadRequest, "invalid_context_reference", ""
	case errors.Is(err, store.ErrSetupChangeConflict):
		return http.StatusConflict, "request_id_conflict", ""
	case errors.Is(err, store.ErrNotFound):
		return http.StatusNotFound, "", ""
	case errors.As(err, &createErr) && createErr.Status < http.StatusInternalServerError:
		return createErr.Status, createErr.Code, ""
	}
	return 0, "", ""
}

func writeTaskEditError(w http.ResponseWriter, r *http.Request, err error) {
	status, code, otherTaskID := classifyTaskEditError(err)
	if status == http.StatusNotFound {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	if status == 0 {
		writeStoreFailure(w, r, err)
		return
	}
	body := map[string]string{"error": code, "message": err.Error()}
	if otherTaskID != "" {
		body["other_task_id"] = otherTaskID
	}
	writeJSON(w, status, body)
}

// callMCPEditTask is the edit_task agent tool. It takes a personal
// credential's pre-claim edit only: a call that names a work-order claim is
// refused before any read, and every other unknown argument is refused too.
func (s *Server) callMCPEditTask(ctx context.Context, args map[string]any) (any, error) {
	for key := range args {
		switch key {
		case "work_order_id", "session_id":
			return nil, invalidToolArgument(fmt.Errorf("edit_task edits a task before work starts and accepts no work-order claim; remove %s", key))
		case "workspace_id", "task_id":
			continue
		}
		if !contains(taskEditFields, key) {
			return nil, invalidToolArgument(fmt.Errorf("unknown edit_task argument %s", key))
		}
	}
	taskID, ok := args["task_id"].(string)
	if !ok || strings.TrimSpace(taskID) == "" {
		return nil, invalidToolArgument(errors.New("task_id is required"))
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return nil, invalidToolArgument(err)
	}
	var input taskEditInput
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if err := decoder.Decode(&input); err != nil {
		return nil, invalidToolArgument(fmt.Errorf("invalid edit_task arguments: %v", err))
	}
	result, err := s.editTaskRecord(ctx, taskID, input)
	if err != nil {
		status, code, otherTaskID := classifyTaskEditError(err)
		switch {
		case status == 0 || status == http.StatusNotFound:
			return nil, err
		case otherTaskID != "":
			return nil, fmt.Errorf("%s: branch already belongs to task %s", code, otherTaskID)
		default:
			return nil, fmt.Errorf("%s: %s", code, err.Error())
		}
	}
	// The answer holds the stored task, whose description is kept as its
	// author wrote it, so the tool hides secrets in the answer as the REST
	// route does. The stored row does not change.
	redactor, err := s.requestRedactor(ctx)
	if err != nil {
		return nil, err
	}
	return redactedJSON(result, redactor)
}
