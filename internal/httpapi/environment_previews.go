package httpapi

import (
	"context"
	"encoding/json"
	"log"
	"slices"

	"github.com/kidus-tiliksew/conveyor/internal/feedback"
	"github.com/kidus-tiliksew/conveyor/internal/redact"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// environmentPreviews returns the preview links of the environments that are
// relevant to at least one repository, by the rule that live status uses. The
// links are for people. The read opens none of them, reads no key, and asks
// GitHub nothing, and it says nothing about what is live. The caller has already
// admitted the reader to each task whose repository it passes.
func (s *Server) environmentPreviews(ctx context.Context, repositories ...string) ([]feedback.EnvironmentRef, error) {
	return s.environmentPreviewsOf(ctx, func() ([]string, error) { return repositories, nil })
}

// environmentPreviewsOf asks for the repositories only when the workspace has a
// link to show.
func (s *Server) environmentPreviewsOf(ctx context.Context, read func() ([]string, error)) ([]feedback.EnvironmentRef, error) {
	environments, isEnvironment := s.Store.(store.EnvironmentStore)
	backend, isFeedback := s.Store.(store.FeedbackStore)
	if !isEnvironment || !isFeedback {
		return nil, nil
	}
	unarchived := false
	listed, err := environments.ListEnvironments(ctx, store.EnvironmentListQuery{Archived: &unarchived})
	if err != nil {
		return nil, err
	}
	listed = slices.DeleteFunc(listed, func(environment store.Environment) bool { return environment.PreviewURL == "" })
	if len(listed) == 0 {
		return nil, nil
	}
	repositories, err := read()
	if err != nil || len(repositories) == 0 {
		return nil, err
	}
	// A tracked branch decides relevance alone. Deploy history grows, so it is
	// read only for the environments that no tracked branch decides.
	undecided := []string{}
	for _, environment := range listed {
		if !slices.ContainsFunc(repositories, func(repository string) bool { return environment.TrackedBranches[repository] != "" }) {
			undecided = append(undecided, environment.ID)
		}
	}
	var state store.FeedbackInputs
	if len(undecided) > 0 {
		if state, err = backend.ReadFeedbackInputs(ctx, undecided); err != nil {
			return nil, err
		}
	}
	return feedback.Previews(feedback.Inputs{Environments: listed, State: state}, repositories), nil
}

// crateRepositories returns the repository of each member task of the crate, in
// every state, once. It pages, because a crate can hold more tasks than one read.
func (s *Server) crateRepositories(ctx context.Context, crateID string) ([]string, error) {
	repositories := []string{}
	for offset := 0; ; offset += store.MaxTaskOperationsLimit {
		page, err := s.Store.ListTaskPage(ctx, store.TaskOperationsQuery{TaskFilter: store.TaskFilter{Crate: crateID}, Limit: store.MaxTaskOperationsLimit, Offset: offset})
		if err != nil {
			return nil, err
		}
		for _, task := range page.Tasks {
			if !slices.Contains(repositories, task.Repo) {
				repositories = append(repositories, task.Repo)
			}
		}
		if len(page.Tasks) == 0 || offset+len(page.Tasks) >= page.Total {
			return repositories, nil
		}
	}
}

// withEnvironmentPreviews adds environment_previews to a rendered read. A read
// with no link to show keeps its form.
func (s *Server) withEnvironmentPreviews(ctx context.Context, response any, repository string) (any, error) {
	previews, err := s.environmentPreviews(ctx, repository)
	if err != nil || len(previews) == 0 {
		return response, err
	}
	encoded, err := json.Marshal(response)
	if err != nil {
		return nil, err
	}
	fields := map[string]json.RawMessage{}
	if err := json.Unmarshal(encoded, &fields); err != nil {
		return nil, err
	}
	if fields["environment_previews"], err = json.Marshal(previews); err != nil {
		return nil, err
	}
	return fields, nil
}

// verificationTaskPreviews returns the links for a verification read of a task.
// Verification never depends on an environment, so a failure here is logged and
// leaves the links out.
func (s *Server) verificationTaskPreviews(ctx context.Context, repository string) []feedback.EnvironmentRef {
	previews, err := s.environmentPreviews(ctx, repository)
	if err != nil {
		logged, _ := redact.New(nil).Redact(err.Error())
		log.Printf("read verification preview links: %s", logged)
		return nil
	}
	return previews
}

// verificationSnapshotWithPreviews shows the links beside a stored context. The
// stored context, its seal, and its evidence stay as they are.
type verificationSnapshotWithPreviews struct {
	store.VerificationSnapshot
	EnvironmentPreviews []feedback.EnvironmentRef `json:"environment_previews"`
}

// presentVerificationResult adds the links to a context that the verification
// service has already served to this caller. The task comes from the stored
// context, never from the request.
func (s *Server) presentVerificationResult(ctx context.Context, name string, result any) any {
	snapshot, ok := result.(store.VerificationSnapshot)
	if name != "get_verification_context" || !ok || len(snapshot.Contexts) == 0 {
		return result
	}
	workspace, _ := store.WorkspaceFromContext(ctx)
	task, err := s.Store.GetTask(ctx, snapshot.Contexts[0].TaskID)
	if err != nil || task.Workspace != workspace {
		return result
	}
	previews := s.verificationTaskPreviews(ctx, task.Repo)
	if len(previews) == 0 {
		return result
	}
	return verificationSnapshotWithPreviews{snapshot, previews}
}
