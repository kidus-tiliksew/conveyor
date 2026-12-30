package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

type interviewCase struct {
	Fixture
	person context.Context
}

func runInterviews(t *testing.T, factory Factory) {
	for _, c := range []struct {
		name string
		run  func(*testing.T, interviewCase)
	}{
		{"Resume", runInterviewResume},
		{"Replacement", runInterviewReplacement},
		{"CopyIsolation", runInterviewCopyIsolation},
		{"List", runInterviewList},
		{"Refusals", runInterviewRefusals},
		{"WorkspaceIsolation", runInterviewWorkspaceIsolation},
		{"SameRevisionRace", runInterviewSameRevisionRace},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := factory.fresh(t, nil)
			c.run(t, interviewCase{x, store.WithActor(x.Context, store.Actor{ID: "user:usr-interview", Role: core.ActorHuman})})
		})
	}
}

// FullInterviewState fills every field, with text that a lossy column or codec
// would change.
func FullInterviewState() core.InterviewState {
	ptr := func(s string) *string { return &s }
	return core.InterviewState{
		ProjectKind: core.InterviewProjectExisting, Repository: "app",
		ExistingBehavior:  "  Orders \"ship\"\tdaily.\r\nCaf\u00e9 \U0001F6D2 <b>&</b> \u2028 '; -- \\n ",
		PreservationNotes: []string{"Keep the export.", "Keep the URLs."},
		Questions: []core.InterviewQuestion{
			{ID: "q-1", Topic: "Buyers", Text: "Who buys?", Choices: []core.InterviewChoice{{ID: "b", Text: "Shops"}, {ID: "a", Text: "People"}}, Status: core.InterviewQuestionAnswered, Answer: &core.InterviewAnswer{ChoiceID: ptr("a")}},
			{ID: "q-2", Topic: "Refunds", Text: "Who refunds?", Choices: []core.InterviewChoice{}, Status: core.InterviewQuestionSkipped},
			{ID: "q-3", Topic: "Hours", Text: "When?", Choices: []core.InterviewChoice{}, Status: core.InterviewQuestionAnswered, Answer: &core.InterviewAnswer{Text: ptr(" Always \n")}},
			{ID: "q-4", Topic: "Safety", Text: "Which data is private?", Choices: []core.InterviewChoice{{ID: "all", Text: "All of it"}}, Status: core.InterviewQuestionPending},
		},
		CurrentQuestionID: ptr("q-4"),
		Requirements: []core.InterviewRequirement{
			{ID: "r-2", ParentID: ptr("r-1"), Text: "A buyer pays once.", AcceptanceCriteria: []core.InterviewCriterion{{ID: "c-2", Text: "No second charge."}, {ID: "c-1", Text: "A receipt."}}},
			{ID: "r-1", Text: "A buyer checks out.", AcceptanceCriteria: []core.InterviewCriterion{}},
		},
		Decisions: []core.InterviewDecision{
			{ID: "d-1", Statement: "Keep orders in one store.", Rationale: "One source.", RequirementIDs: []string{"r-2", "r-1"}, StorageNotes: "Behind a repository.", DependencyNotes: "The payment service sits behind a port."},
		},
		ProposedMode: &core.InterviewModeProposal{Mode: core.DecisionModeProductOnly, Scope: core.InterviewModeCrate},
	}
}

func (w interviewCase) create(t *testing.T, state core.InterviewState) core.Interview {
	t.Helper()
	created, err := w.Backend.CreateInterview(w.person, state)
	requireOK(t, err)
	return created
}

func (w interviewCase) expect(t *testing.T, from store.InterviewStore, want core.Interview) {
	t.Helper()
	got, err := from.GetInterview(w.Context, want.ID)
	requireOK(t, err)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("read %+v, want %+v", got, want)
	}
}

func (w interviewCase) audits(t *testing.T) []core.Event {
	t.Helper()
	events, err := w.WorkspaceEvents(w.Context, "interview.")
	requireOK(t, err)
	return events
}

func runInterviewResume(t *testing.T, w interviewCase) {
	for _, mode := range []*core.InterviewModeProposal{
		nil, {Mode: core.DecisionModeAsk, Scope: core.InterviewModeWorkspace}, {Mode: core.DecisionModeAuto, Scope: core.InterviewModeCrate}, {Mode: core.DecisionModeProductOnly, Scope: core.InterviewModeCrate},
	} {
		state := FullInterviewState()
		state.ProposedMode = mode
		created := w.create(t, state)
		if created.Revision != 1 || created.WorkspaceID != w.Workspace || !created.CreatedAt.Equal(created.UpdatedAt) || !reflect.DeepEqual(created.State, state) {
			t.Fatalf("created %+v", created)
		}
		w.expect(t, w.Backend, created)
		if w.ReopenVerification != nil {
			w.expect(t, w.ReopenVerification(t), created)
		}
	}
	// A proposal changes no effective mode.
	setting, err := w.Backend.GetDecisionMode(w.Context, store.DecisionModeTarget{Scope: store.DecisionModeWorkspace, ID: w.Workspace})
	if err != nil || setting.Mode != nil {
		t.Fatalf("workspace mode = %+v, %v, want none", setting, err)
	}
}

func runInterviewReplacement(t *testing.T, w interviewCase) {
	first := w.create(t, FullInterviewState())
	next := FullInterviewState()
	next.Requirements, next.Decisions, next.ProposedMode = next.Requirements[1:], []core.InterviewDecision{}, nil
	companion := store.WithActor(w.Context, core.CompanionActor("cmp-interview", "usr-owner", ""))
	saved, err := w.Backend.SaveInterview(companion, first.ID, 1, next)
	requireOK(t, err)
	if saved.Revision != 2 || !saved.CreatedAt.Equal(first.CreatedAt) || saved.UpdatedAt.Before(first.UpdatedAt) || !reflect.DeepEqual(saved.State, next) {
		t.Fatalf("saved %+v", saved)
	}
	w.expect(t, w.Backend, saved)
	if w.ReopenVerification != nil {
		w.expect(t, w.ReopenVerification(t), saved)
	}
	events := w.audits(t)
	if len(events) != 2 {
		t.Fatalf("%d audit events, want 2", len(events))
	}
	byKind := map[string]core.Event{}
	for _, event := range events {
		byKind[event.Kind] = event
	}
	for kind, want := range map[string]struct {
		actor    string
		role     core.ActorRole
		revision float64
	}{
		store.InterviewCreatedEvent: {"user:usr-interview", core.ActorHuman, 1},
		store.InterviewSavedEvent:   {"companion:cmp-interview", core.ActorCompanion, 2},
	} {
		event := byKind[kind]
		var payload map[string]any
		requireOK(t, json.Unmarshal(event.Payload, &payload))
		if event.ActorID != want.actor || event.ActorRole != want.role || !reflect.DeepEqual(payload, map[string]any{"interview_id": first.ID, "revision": want.revision}) {
			t.Fatalf("%s event = %+v payload %v", kind, event, payload)
		}
	}
}

func runInterviewCopyIsolation(t *testing.T, w interviewCase) {
	state := FullInterviewState()
	created := w.create(t, state)
	state.Questions[0].Choices[0].Text = "changed input"
	*state.CurrentQuestionID = "changed"
	created.State.Requirements[0].AcceptanceCriteria[0].Text = "changed answer"
	*created.State.Questions[0].Answer.ChoiceID = "changed"
	read, err := w.Backend.GetInterview(w.Context, created.ID)
	requireOK(t, err)
	read.State.PreservationNotes[0] = "changed read"
	read.State.ProposedMode.Mode = core.DecisionModeAuto
	created.State = FullInterviewState()
	w.expect(t, w.Backend, created)
}

func runInterviewList(t *testing.T, w interviewCase) {
	empty, err := w.Backend.ListInterviews(w.Context, store.InterviewListQuery{})
	if err != nil || empty.Total != 0 || empty.Items == nil || len(empty.Items) != 0 {
		t.Fatalf("empty list = %+v, %v", empty, err)
	}
	var all []core.Interview
	for range 5 {
		all = append(all, w.create(t, FullInterviewState()))
	}
	state := FullInterviewState()
	state.ProjectKind, state.Repository = core.InterviewProjectNew, ""
	all[0], err = w.Backend.SaveInterview(w.person, all[0].ID, 1, state)
	requireOK(t, err)
	page, err := w.Backend.ListInterviews(w.Context, store.InterviewListQuery{Limit: 100})
	requireOK(t, err)
	if page.Total != 5 || len(page.Items) != 5 {
		t.Fatalf("list = %+v", page)
	}
	want := map[string]core.InterviewSummary{}
	for _, interview := range all {
		want[interview.ID] = interview.Summary()
	}
	for i, item := range page.Items {
		if !reflect.DeepEqual(item, want[item.ID]) {
			t.Fatalf("summary %+v, want %+v", item, want[item.ID])
		}
		if i > 0 {
			before := page.Items[i-1]
			if before.UpdatedAt.Before(item.UpdatedAt) || before.UpdatedAt.Equal(item.UpdatedAt) && before.ID >= item.ID {
				t.Fatalf("items %d and %d are out of order: %+v", i-1, i, page.Items)
			}
		}
	}
	for offset := 0; offset < 6; offset += 2 {
		part, err := w.Backend.ListInterviews(w.Context, store.InterviewListQuery{Limit: 2, Offset: offset})
		requireOK(t, err)
		if part.Total != 5 || !reflect.DeepEqual(part.Items, page.Items[offset:min(offset+2, 5)]) {
			t.Fatalf("page at %d = %+v", offset, part)
		}
	}
	past, err := w.Backend.ListInterviews(w.Context, store.InterviewListQuery{Limit: 2, Offset: 9})
	if err != nil || past.Total != 5 || len(past.Items) != 0 {
		t.Fatalf("page past the end = %+v, %v", past, err)
	}
}

func runInterviewRefusals(t *testing.T, w interviewCase) {
	created := w.create(t, FullInterviewState())
	invalid := FullInterviewState()
	invalid.Decisions[0].RequirementIDs = []string{"missing"}
	noActor := store.WithActor(w.Context, store.Actor{})
	system := store.WithActor(w.Context, store.SystemActor())
	for name, c := range map[string]struct {
		ctx      context.Context
		id       string
		revision int64
		state    core.InterviewState
		want     error
	}{
		"stale":      {w.person, created.ID, 0, FullInterviewState(), store.ErrInterviewConflict},
		"future":     {w.person, created.ID, 2, FullInterviewState(), store.ErrInterviewConflict},
		"missing":    {w.person, "int_missing", 1, FullInterviewState(), store.ErrNotFound},
		"invalid":    {w.person, created.ID, 1, invalid, core.ErrInterviewInvalid},
		"no actor":   {noActor, created.ID, 1, FullInterviewState(), nil},
		"system":     {system, created.ID, 1, FullInterviewState(), store.ErrInterviewActor},
		"other case": {w.person, strings.ToUpper(created.ID), 1, FullInterviewState(), store.ErrNotFound},
	} {
		if _, err := w.Backend.SaveInterview(c.ctx, c.id, c.revision, c.state); err == nil || c.want != nil && !errors.Is(err, c.want) {
			t.Errorf("%s save: %v, want %v", name, err, c.want)
		}
	}
	for name, ctx := range map[string]context.Context{"no actor": noActor, "system": system} {
		if _, err := w.Backend.CreateInterview(ctx, FullInterviewState()); err == nil {
			t.Errorf("%s create succeeded", name)
		}
	}
	if _, err := w.Backend.CreateInterview(w.person, invalid); !errors.Is(err, core.ErrInterviewInvalid) {
		t.Errorf("invalid create: %v", err)
	}
	if _, err := w.Backend.GetInterview(w.Context, "int_missing"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("missing read: %v", err)
	}
	w.expect(t, w.Backend, created)
	page, err := w.Backend.ListInterviews(w.Context, store.InterviewListQuery{})
	requireOK(t, err)
	if page.Total != 1 || len(w.audits(t)) != 1 {
		t.Fatalf("refused writes left %d interviews and %d audit events, want 1 and 1", page.Total, len(w.audits(t)))
	}
}

func runInterviewWorkspaceIsolation(t *testing.T, w interviewCase) {
	created := w.create(t, FullInterviewState())
	other := w.Workspace + "-interview-other"
	foreign := store.WithWorkspace(w.person, other)
	_, err := w.Backend.BootstrapWorkspaceConfig(foreign, &config.Config{Workspace: other, Repos: []config.Repo{{Name: "app", URL: "https://example.test/app", Base: "main"}}})
	requireOK(t, err)
	if _, err := w.Backend.GetInterview(foreign, created.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("foreign read: %v", err)
	}
	if _, err := w.Backend.SaveInterview(foreign, created.ID, 1, FullInterviewState()); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("foreign save: %v", err)
	}
	page, err := w.Backend.ListInterviews(foreign, store.InterviewListQuery{})
	if err != nil || page.Total != 0 || len(page.Items) != 0 {
		t.Fatalf("foreign list = %+v, %v", page, err)
	}
	if _, err := w.Backend.CreateInterview(store.WithWorkspace(w.person, w.Workspace+"-absent"), FullInterviewState()); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("create in a missing workspace: %v", err)
	}
	w.expect(t, w.Backend, created)
}

// Several clients save over one revision at once. One wins, and every other one
// learns that it lost.
func runInterviewSameRevisionRace(t *testing.T, w interviewCase) {
	created := w.create(t, FullInterviewState())
	const writers = 6
	results := make([]core.Interview, writers)
	failures := make([]error, writers)
	start := make(chan struct{})
	var group sync.WaitGroup
	for i := range writers {
		group.Add(1)
		go func() {
			defer group.Done()
			state := FullInterviewState()
			state.ExistingBehavior = "writer " + string(rune('a'+i))
			<-start
			results[i], failures[i] = w.Backend.SaveInterview(w.person, created.ID, 1, state)
		}()
	}
	close(start)
	group.Wait()
	winner := -1
	for i, err := range failures {
		switch {
		case err == nil && winner >= 0:
			t.Fatalf("writers %d and %d both saved revision 1", winner, i)
		case err == nil:
			winner = i
		case !errors.Is(err, store.ErrInterviewConflict):
			t.Fatalf("writer %d: %v, want a conflict", i, err)
		}
	}
	if winner < 0 || results[winner].Revision != 2 {
		t.Fatalf("winner %d saved %+v", winner, results)
	}
	w.expect(t, w.Backend, results[winner])
	if events := w.audits(t); len(events) != 2 {
		t.Fatalf("%d audit events, want 2", len(events))
	}
}
