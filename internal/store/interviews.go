package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// The audit events of a requirement interview. They hold the interview's ID and
// revision and none of its text.
const (
	InterviewCreatedEvent = "interview.created"
	InterviewSavedEvent   = "interview.saved"
)

const (
	InterviewListDefaultLimit = 25
	InterviewListMaxLimit     = 100
	InterviewListMaxOffset    = 100000
)

var (
	// ErrInterviewConflict refuses a save that names an older revision. The
	// stored interview stays as the other client left it.
	ErrInterviewConflict = errors.New("the interview changed after this revision was read")
	// ErrInterviewActor refuses a write by anyone but a person or a Companion.
	ErrInterviewActor = errors.New("only a person or a Companion connection can change an interview")
)

// InterviewListQuery selects one page, last saved first.
type InterviewListQuery struct {
	Limit, Offset int
}

// Normalized gives the default for an absent limit and keeps both in bounds.
func (q InterviewListQuery) Normalized() InterviewListQuery {
	if q.Limit <= 0 {
		q.Limit = InterviewListDefaultLimit
	}
	return InterviewListQuery{Limit: min(q.Limit, InterviewListMaxLimit), Offset: min(max(q.Offset, 0), InterviewListMaxOffset)}
}

// InterviewPage is one page of summaries. Total counts the whole workspace.
type InterviewPage struct {
	Items []core.InterviewSummary `json:"items"`
	Total int                     `json:"total"`
}

// InterviewStore keeps the requirement interviews of the bound workspace. Every
// client reads and saves the same record. A record of another workspace reads
// as missing.
type InterviewStore interface {
	CreateInterview(context.Context, core.InterviewState) (core.Interview, error)
	ListInterviews(context.Context, InterviewListQuery) (InterviewPage, error)
	GetInterview(context.Context, string) (core.Interview, error)
	// SaveInterview replaces the whole state when the stored revision is still
	// the expected one, and returns the committed snapshot. It returns
	// ErrInterviewConflict for a stale revision and never retries over it. It
	// returns ErrInterviewBuilt after a Build, which nothing can undo.
	SaveInterview(ctx context.Context, id string, expectedRevision int64, state core.InterviewState) (core.Interview, error)
}

// InterviewWrite is a checked write: its state in the stored form, and the time
// that the row and its audit event share.
type InterviewWrite struct {
	Workspace string
	Stored    []byte
	State     core.InterviewState
	Authors   map[string]core.DecisionParty
	At        time.Time

	writer core.DecisionParty
}

type interviewAgentKey struct{}

// WithInterviewAgent marks that an agent, not the person whose credential it
// uses, writes the interview text of this call.
func WithInterviewAgent(ctx context.Context) context.Context {
	return context.WithValue(ctx, interviewAgentKey{}, true)
}

// over names the authors of the decisions that this write saves over previous.
func (w *InterviewWrite) over(previous core.Interview) error {
	w.Authors = core.AttributeDecisions(previous, w.State, w.writer)
	var err error
	w.Stored, err = core.EncodeStoredInterview(w.State, w.Authors)
	return err
}

// PrepareInterviewWrite checks the actor, the workspace and the state before a
// backend opens its transaction.
func PrepareInterviewWrite(ctx context.Context, workspace string, state core.InterviewState) (InterviewWrite, error) {
	actor, err := RequireActor(ctx)
	if err != nil {
		return InterviewWrite{}, err
	}
	if actor.Role != core.ActorUser && actor.Role != core.ActorHuman && actor.Role != core.ActorCompanion {
		return InterviewWrite{}, ErrInterviewActor
	}
	if workspace == "" {
		return InterviewWrite{}, ErrWorkspaceRequired
	}
	raw, err := core.EncodeInterviewState(state)
	if err != nil {
		return InterviewWrite{}, err
	}
	stored, err := core.DecodeInterviewState(raw)
	if err != nil {
		return InterviewWrite{}, err
	}
	write := InterviewWrite{Workspace: workspace, State: stored, At: time.Now().UTC().Truncate(time.Microsecond), writer: core.DecisionHuman}
	if agent, _ := ctx.Value(interviewAgentKey{}).(bool); agent || actor.Role == core.ActorCompanion {
		write.writer = core.DecisionFactory
	}
	return write, write.over(core.Interview{})
}

// NewInterview is the first revision of a prepared state.
func (w InterviewWrite) NewInterview() (core.Interview, error) {
	random := make([]byte, 12)
	if _, err := rand.Read(random); err != nil {
		return core.Interview{}, err
	}
	return core.Interview{ID: "int_" + hex.EncodeToString(random), WorkspaceID: w.Workspace, Revision: 1, CreatedAt: w.At, UpdatedAt: w.At, State: w.State, DecisionAuthors: w.Authors}, nil
}

// Replace checks the stored draft that a backend holds under its lock and gives
// the revision after it. It sets the stored form that the backend then writes.
func (w *InterviewWrite) Replace(id string, stored []byte, revision, expectedRevision int64, built bool, createdAt time.Time) (core.Interview, error) {
	if built {
		return core.Interview{}, ErrInterviewBuilt
	}
	if revision != expectedRevision {
		return core.Interview{}, ErrInterviewConflict
	}
	var previous core.Interview
	if err := previous.DecodeStoredInterview(stored); err != nil {
		return core.Interview{}, err
	}
	if err := w.over(previous); err != nil {
		return core.Interview{}, err
	}
	return core.Interview{ID: id, WorkspaceID: w.Workspace, Revision: revision + 1, CreatedAt: createdAt.UTC(), UpdatedAt: w.At, State: w.State, DecisionAuthors: w.Authors}, nil
}

// InterviewEvent is the audit event of one committed write.
func InterviewEvent(kind string, interview core.Interview) core.Event {
	return core.Event{Kind: kind, At: interview.UpdatedAt, Payload: core.JSONPayload(map[string]any{"interview_id": interview.ID, "revision": interview.Revision})}
}

func InterviewNotFound(id string) error { return fmt.Errorf("%w: interview %s", ErrNotFound, id) }
