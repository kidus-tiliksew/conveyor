package httpapi

import (
	"context"
	"errors"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/forum"
)

// forumIntake is the Forum graduation's task intake (component-forum
// invariant 13; component-task-lifecycle). It runs the single durable intake
// path with the rendered body, the repository, source forum, and the key byte
// for byte, so title generation, gate defaults, task events, triage, and the
// fresh-create hooks are those of every other intake. It accepts no other
// intake option. Only the 409 of a key that already holds another input is
// marked as a key conflict; every other refusal keeps intake's status and
// message.
func (s *Server) forumIntake(ctx context.Context, request forum.IntakeRequest) (forum.IntakeResult, error) {
	result, err := s.createTaskRecordWithOptions(ctx, createTaskReq{Body: request.Body, Repo: request.Repo, Source: forum.SourceForum}, request.IdempotencyKey, forum.SourceForum, core.TaskQueued, intakeOptions{exactKey: true})
	if err != nil {
		var refused *taskCreateError
		if errors.As(err, &refused) && refused.cause != nil {
			// The Forum answers and logs a store failure itself.
			return forum.IntakeResult{}, refused.cause
		}
		if refused != nil {
			return forum.IntakeResult{}, &forum.IntakeRefusal{Status: refused.Status, Message: refused.Message, KeyConflict: refused.keyConflict}
		}
		return forum.IntakeResult{}, err
	}
	return forum.IntakeResult{TaskID: result.Task.ID, Created: result.Created}, nil
}
