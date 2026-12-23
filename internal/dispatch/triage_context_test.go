package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/inprocess"
	"github.com/kidus-tiliksew/conveyor/internal/pack"
	"github.com/kidus-tiliksew/conveyor/internal/pipeline"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

func newTriageContextFixture(t *testing.T) (*Dispatcher, core.Task, core.Requirement, core.SystemDesign) {
	t.Helper()
	ctx := store.WithActor(store.WithWorkspace(t.Context(), "demo"), store.Actor{ID: "dispatcher", Role: core.ActorSystem})
	st := store.NewMemory()
	requirement, version, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-triage-context", Title: "Triage context"}, core.RequirementVersion{
		Content: "# Triage context\n\nTasks are grounded in confirmed intent.", Origin: core.RequirementOriginOperator,
		Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Triage attaches grounded context."}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmRequirementVersion(ctx, requirement.ID, version.Version); err != nil {
		t.Fatal(err)
	}
	design, designVersion, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: "design-triage-context", Title: "Triage context design", Category: "Architecture"}, core.SystemDesignVersion{
		Content: "# Triage context design\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/dispatch/**\n```", Origin: core.SystemDesignOriginOperator,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmSystemDesignVersion(ctx, design.ID, designVersion.Version); err != nil {
		t.Fatal(err)
	}
	task := core.Task{ID: "triage-context-task", Workspace: "demo", Repo: "conveyor", State: core.TaskRunning, CreatedAt: time.Now().UTC()}
	if err = st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	return New(st, nil, nil), task, requirement, design
}

func TestTriageAttachesRequirementAndDesign(t *testing.T) {
	d, task, requirement, design := newTriageContextFixture(t)
	ctx := store.WithActor(store.WithWorkspace(t.Context(), "demo"), store.Actor{ID: "dispatcher", Role: core.ActorSystem})
	d.attachTriageContext(ctx, task, pipeline.Triage{
		RequirementProposals:  []pipeline.ContextProposal{{ID: requirement.ID, Justification: "REQ-1 requires grounded triage."}},
		SystemDesignProposals: []pipeline.ContextProposal{{ID: design.ID, Justification: "The confirmed body governs dispatch."}},
	})
	proposals, err := d.Store.ListTaskContextProposals(ctx, task.ID, core.TaskContextProposalProposed)
	if err != nil || len(proposals) != 0 {
		t.Fatalf("proposals=%+v err=%v, want none", proposals, err)
	}
	events, err := d.Store.ListEvents(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, event := range events {
		if event.Kind != store.TaskContextRequirementAdded && event.Kind != store.TaskContextDesignAdded {
			continue
		}
		var payload struct {
			ID            string `json:"id"`
			Version       int    `json:"version"`
			Source        string `json:"source"`
			Justification string `json:"justification"`
		}
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if payload.Source != store.TaskContextSourceTriage || payload.Justification == "" || payload.Version <= 0 {
			t.Fatalf("payload=%+v", payload)
		}
		seen[payload.ID] = true
	}
	if !seen[requirement.ID] || !seen[design.ID] {
		t.Fatalf("attached=%v", seen)
	}
}

func TestTriageDropsInvalidAndDedupes(t *testing.T) {
	d, task, requirement, design := newTriageContextFixture(t)
	ctx := store.WithActor(store.WithWorkspace(t.Context(), "demo"), store.Actor{ID: "dispatcher", Role: core.ActorSystem})
	if _, err := d.Store.UpdateTaskContext(ctx, task.ID, store.TaskContextChange{Add: store.TaskContextInput{RequirementIDs: []string{requirement.ID}}}); err != nil {
		t.Fatal(err)
	}
	d.attachTriageContext(ctx, task, pipeline.Triage{RequirementProposals: []pipeline.ContextProposal{
		{ID: requirement.ID, Justification: "Already attached."},
		{ID: "req-missing", Justification: "Unknown."},
		{ID: design.ID, Justification: "  "},
	}, SystemDesignProposals: []pipeline.ContextProposal{
		{ID: design.ID, Justification: "The confirmed body governs dispatch."},
	}})
	events, err := d.Store.ListEvents(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	var added int
	for _, event := range events {
		if event.Kind == store.TaskContextRequirementAdded || event.Kind == store.TaskContextDesignAdded {
			added++
		}
	}
	if added != 2 {
		t.Fatalf("attachment events=%d, want the operator requirement and the triage design", added)
	}
}

var errTriageReadProof = errors.New("triage read proof store failure")

// triageReadProofStore records the reads and writes of a triage completion and
// fails the ones a test names, each a fixed number of times.
type triageReadProofStore struct {
	store.Store
	bodyReads  map[string]int
	classified []string
	attached   []string
	// finished is the whole task when its triage job ended, and refused is the
	// whole task when the completion step gave up on the verdict.
	finished, refused core.Task

	failBodies                               map[string]int
	failRequirements, failDesigns, failEvent int

	// beforeAttach runs after an attachment attempt is recorded and before the
	// store gets it. attachErrors holds each error the store then gave.
	beforeAttach func(context.Context)
	attachErrors []error
}

func (s *triageReadProofStore) GetRequirement(ctx context.Context, id string) (core.Requirement, error) {
	s.bodyReads[id]++
	if s.failBodies[id] > 0 {
		s.failBodies[id]--
		return core.Requirement{}, errTriageReadProof
	}
	return s.Store.GetRequirement(ctx, id)
}

func (s *triageReadProofStore) GetSystemDesign(ctx context.Context, id string) (core.SystemDesign, error) {
	s.bodyReads[id]++
	return s.Store.GetSystemDesign(ctx, id)
}

// Only the citation check lists archived documents, so a failure here never
// reaches the model's own list calls.
func (s *triageReadProofStore) ListRequirements(ctx context.Context, includeArchived bool) ([]core.Requirement, error) {
	if includeArchived && s.failRequirements > 0 {
		s.failRequirements--
		return nil, errTriageReadProof
	}
	return s.Store.ListRequirements(ctx, includeArchived)
}

func (s *triageReadProofStore) ListSystemDesigns(ctx context.Context, includeArchived bool) ([]core.SystemDesign, error) {
	if includeArchived && s.failDesigns > 0 {
		s.failDesigns--
		return nil, errTriageReadProof
	}
	return s.Store.ListSystemDesigns(ctx, includeArchived)
}

func (s *triageReadProofStore) UpdateJob(ctx context.Context, job core.Job) error {
	err := s.Store.UpdateJob(ctx, job)
	s.finished, _ = s.Store.GetTask(ctx, job.TaskID)
	return err
}

func (s *triageReadProofStore) UpdateTaskClassification(ctx context.Context, id, class string) error {
	s.classified = append(s.classified, class)
	return s.Store.UpdateTaskClassification(ctx, id, class)
}

func (s *triageReadProofStore) AttachSourcedTaskContext(ctx context.Context, id string, items []store.SourcedTaskContextAttachment) ([]store.SourcedTaskContextAttachment, error) {
	for _, item := range items {
		s.attached = append(s.attached, item.Kind+"/"+item.ID)
	}
	if s.beforeAttach != nil {
		s.beforeAttach(ctx)
	}
	appended, err := s.Store.AttachSourcedTaskContext(ctx, id, items)
	if err != nil {
		s.attachErrors = append(s.attachErrors, err)
	}
	return appended, err
}

func (s *triageReadProofStore) AppendEvent(ctx context.Context, event core.Event) error {
	switch event.Kind {
	case "triage.output_invalid", "dispatch.failed":
		s.refused, _ = s.Store.GetTask(ctx, event.TaskID)
	case "triage.completed":
		if s.failEvent > 0 {
			s.failEvent--
			return errTriageReadProof
		}
	}
	return s.Store.AppendEvent(ctx, event)
}

type triageReadProof struct {
	ctx   context.Context
	st    *triageReadProofStore
	agent *sequenceAgent
	d     *Dispatcher
	task  core.Task
	// context is what the task held before its first dispatch.
	context []string
}

func newTriageReadProof(t *testing.T, edit func(*core.Task), results ...inprocess.Result) *triageReadProof {
	t.Helper()
	bundle, err := pack.Load("../../pack")
	if err != nil {
		t.Fatal(err)
	}
	p := &triageReadProof{
		ctx:   store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "test"),
		st:    &triageReadProofStore{Store: store.NewMemory(), bodyReads: map[string]int{}, failBodies: map[string]int{}},
		agent: &sequenceAgent{results: results},
		task:  core.Task{ID: "read-proof", Workspace: "test", Repo: "conveyor", Title: "Prove reads", Body: "Check it.", Class: "chore", BaseBranch: "main", Branch: "conveyor/task-read-proof", PolicyVersion: 1, State: core.TaskQueued, NextStage: core.StageTriage, CreatedAt: time.Now().UTC()},
	}
	if edit != nil {
		edit(&p.task)
	}
	if err = p.st.CreateTask(p.ctx, p.task); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Workspace: "test", MaxBounces: 5, Routing: config.Routing{
		Triage: config.TriageRoute{Model: "gpt", Timeout: time.Minute},
		Stages: map[string]config.StageRoute{"implement": {Execution: config.ExecutionMCP, Timeout: time.Hour, TimeoutText: "1h"}},
	}}
	p.d = New(p.st, cfg, p.agent)
	p.d.Pack = bundle
	p.d.DisableMemoryQueueForTest()
	return p
}

func (p *triageReadProof) dispatch(t *testing.T) {
	t.Helper()
	if err := p.d.DispatchNow(p.ctx, p.task.ID); err != nil {
		t.Fatal(err)
	}
}

// addRequirement stores a requirement in workspace, and confirms it unless
// pending is set.
func (p *triageReadProof) addRequirement(t *testing.T, workspace, id, content string, pending bool) {
	t.Helper()
	ctx := store.WithWorkspace(p.ctx, workspace)
	requirement, version, err := p.st.CreateRequirement(ctx, core.Requirement{ID: id, Title: "Title of " + id, Slug: strings.ToLower("slug-" + id)}, core.RequirementVersion{
		Content: "# Title of " + id + "\n\n" + content, Origin: core.RequirementOriginOperator,
		Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Statement one.", AcceptanceCriteria: []core.AcceptanceCriterion{{ID: "AC-1.1", Statement: "Criterion one."}}}},
	})
	if err != nil {
		t.Fatalf("create requirement %q: %v", id, err)
	}
	if pending {
		return
	}
	if _, _, err = p.st.ConfirmRequirementVersion(ctx, requirement.ID, version.Version); err != nil {
		t.Fatalf("confirm requirement %q: %v", id, err)
	}
}

func (p *triageReadProof) requirement(t *testing.T, id string) {
	t.Helper()
	p.addRequirement(t, "test", id, "Body of "+id+".", false)
}

func (p *triageReadProof) addDesign(t *testing.T, id string, pending bool) {
	t.Helper()
	design, version, err := p.st.CreateSystemDesign(p.ctx, core.SystemDesign{ID: id, Title: "Title of " + id, Category: "Architecture"}, core.SystemDesignVersion{
		Content: "Body of " + id + ".\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/" + id + "/**\n```", Origin: core.SystemDesignOriginOperator,
	})
	if err != nil {
		t.Fatalf("create design %q: %v", id, err)
	}
	if pending {
		return
	}
	if _, _, err = p.st.ConfirmSystemDesignVersion(p.ctx, design.ID, version.Version); err != nil {
		t.Fatalf("confirm design %q: %v", id, err)
	}
}

func (p *triageReadProof) design(t *testing.T, id string) {
	t.Helper()
	p.addDesign(t, id, false)
}

func triageReadProofProposals(ids ...string) []pipeline.ContextProposal {
	proposals := []pipeline.ContextProposal{}
	for _, id := range ids {
		proposals = append(proposals, pipeline.ContextProposal{ID: id, Justification: "Reason for " + strings.TrimSpace(id) + "."})
	}
	return proposals
}

func triageReadProofVerdict(verdict pipeline.Triage) inprocess.Result {
	verdict.Route = "proceed"
	return nativeMessageResult("```conveyor:triage\n" + string(core.JSONPayload(verdict)) + "\n```")
}

func triageReadProofCall(callID, tool, id string) inprocess.FunctionCall {
	key := "requirement_id"
	if tool == "read_system_design" {
		key = "document_id"
	}
	return inprocess.FunctionCall{CallID: callID, Name: tool, ArgumentsJSON: string(core.JSONPayload(map[string]string{key: id}))}
}

func triageReadProofCalls(calls ...inprocess.FunctionCall) inprocess.Result {
	return inprocess.Result{FunctionCalls: calls, ResponseItems: []json.RawMessage{json.RawMessage(`{"type":"reasoning"}`)}}
}

func triageReadProofOutputs(input inprocess.Input) map[string]string {
	outputs := map[string]string{}
	if input.Continuation != nil {
		for _, output := range input.Continuation.FunctionCallOutputs {
			outputs[output.CallID] = output.Output
		}
	}
	return outputs
}

type triageReadProofRecord struct {
	Class                 string                     `json:"class"`
	RequirementProposals  []pipeline.ContextProposal `json:"requirement_proposals"`
	SystemDesignProposals []pipeline.ContextProposal `json:"system_design_proposals"`
	ReadDocumentIDs       []string                   `json:"read_document_ids"`
	PromptRequirementIDs  []string                   `json:"prompt_requirement_ids"`
	Dropped               []string                   `json:"dropped_unread_proposals"`
	ToolCalls             int                        `json:"tool_calls_executed"`
}

func (p *triageReadProof) events(t *testing.T, kind string) []core.Event {
	t.Helper()
	events, err := p.st.ListEvents(p.ctx, p.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	return slices.DeleteFunc(events, func(event core.Event) bool { return event.Kind != kind })
}

// requireCompleted checks the one completion record, then the class and the
// context that the task holds. An absent or null list in the record fails,
// because want names every empty list.
func (p *triageReadProof) requireCompleted(t *testing.T, want triageReadProofRecord, wantContext ...string) {
	t.Helper()
	completed := p.events(t, "triage.completed")
	if len(completed) != 1 {
		t.Fatalf("triage.completed events=%d, want 1; refusals=%s", len(completed), triageReadProofPayloads(p.events(t, "triage.output_invalid")))
	}
	got := triageReadProofRecord{}
	if err := json.Unmarshal(completed[0].Payload, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("triage.completed record\n got %+v\nwant %+v", got, want)
	}
	task, err := p.st.GetTask(p.ctx, p.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if task.Class != want.Class || task.NextStage == core.StageTriage {
		t.Fatalf("stored class=%q next stage=%q, want class %q past triage", task.Class, task.NextStage, want.Class)
	}
	if held := p.heldContext(t); !slices.Equal(held, wantContext) {
		t.Fatalf("task context=%v, want %v", held, wantContext)
	}
}

func (p *triageReadProof) heldContext(t *testing.T) []string {
	t.Helper()
	held, err := store.TaskContextForTask(p.ctx, p.st, p.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{}
	for _, item := range held.Requirements {
		ids = append(ids, store.TaskContextKindRequirement+"/"+item.ID)
	}
	for _, item := range held.Designs {
		ids = append(ids, store.TaskContextKindSystemDesign+"/"+item.ID)
	}
	return ids
}

// requireNothingRecorded checks that the completion step changed nothing on
// the task and recorded no outcome for it.
func (p *triageReadProof) requireNothingRecorded(t *testing.T) {
	t.Helper()
	if len(p.st.classified) != 0 || len(p.st.attached) != 0 {
		t.Fatalf("premature writes: classified=%v attached=%v", p.st.classified, p.st.attached)
	}
	if p.st.finished.ID == "" || !reflect.DeepEqual(p.st.finished, p.st.refused) {
		t.Fatalf("the validation step changed the task\nbefore %+v\n after %+v", p.st.finished, p.st.refused)
	}
	for _, kind := range []string{"triage.completed", "task.classified"} {
		if events := p.events(t, kind); len(events) != 0 {
			t.Fatalf("%s events=%s, want none", kind, triageReadProofPayloads(events))
		}
	}
	task, err := p.st.GetTask(p.ctx, p.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if held := p.heldContext(t); !slices.Equal(held, p.context) {
		t.Fatalf("task context after the refusal=%v, want %v as before", held, p.context)
	}
	if task.Class != "chore" || task.State != core.TaskQueued || task.NextStage != core.StageTriage {
		t.Fatalf("task after the refusal=%+v, want its first class and triage queued", task)
	}
}

// requireRefused checks a first verdict that named unread documents: one
// refusal of the verdict's own job that names exactly ids, and no other write.
func (p *triageReadProof) requireRefused(t *testing.T, ids ...string) {
	t.Helper()
	refusals := p.events(t, "triage.output_invalid")
	if len(refusals) != 1 || refusals[0].JobID != "read-proof-triage-1" {
		t.Fatalf("refusals=%s, want one for the first triage job", triageReadProofPayloads(refusals))
	}
	var payload struct{ Error string }
	if err := json.Unmarshal(refusals[0].Payload, &payload); err != nil {
		t.Fatal(err)
	}
	want := `did not read: "` + strings.Join(ids, `", "`) + `". Read each document with read_requirement or read_system_design, or leave it out of the brief and proposals.`
	if !strings.HasSuffix(payload.Error, want) {
		t.Fatalf("refusal=%q, want suffix %q", payload.Error, want)
	}
	p.requireNothingRecorded(t)
}

func triageReadProofPayloads(events []core.Event) string {
	payloads := []string{}
	for _, event := range events {
		payloads = append(payloads, event.JobID+" "+string(event.Payload))
	}
	return strings.Join(payloads, "; ")
}

// component-triage rule 10: naming a workspace document in any field of the
// brief needs evidence that the model saw it, and only whole IDs name one.
func TestTriageReadProofNames(t *testing.T) {
	p := newTriageReadProof(t, nil)
	for _, id := range []string{"req-a", "req-a.b", "req_under", "Triage", "req (odd), v2", "DEC-7", "DEC-07", "req-archived", "req-superseded", "shared-id"} {
		p.requirement(t, id)
	}
	for _, id := range []string{"component-triage", "component-triage-x", "design-archived", "shared-id"} {
		p.design(t, id)
	}
	p.addRequirement(t, "test", "req-pending", "Pending.", true)
	p.addDesign(t, "design-pending", true)
	p.addRequirement(t, "elsewhere", "req-foreign", "Foreign.", false)
	for id, successors := range map[string][]string{"req-archived": nil, "req-superseded": {"req-a"}} {
		if err := p.st.ArchiveRequirement(p.ctx, id, "operator", successors); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.st.ArchiveSystemDesign(p.ctx, "design-archived", "operator", nil); err != nil {
		t.Fatal(err)
	}
	fields := map[string]func(string) pipeline.Triage{
		"summary": func(text string) pipeline.Triage { return pipeline.Triage{Summary: text} },
		"questions": func(text string) pipeline.Triage {
			return pipeline.Triage{Brief: pipeline.TriageBrief{Questions: []string{"First.", text}}}
		},
		"areas": func(text string) pipeline.Triage {
			return pipeline.Triage{Brief: pipeline.TriageBrief{AffectedAreas: []string{"First.", text}}}
		},
		"risks": func(text string) pipeline.Triage {
			return pipeline.Triage{Brief: pipeline.TriageBrief{Risks: []string{"First.", text}}}
		},
	}
	requirementRead := func(id string) triageEvidence {
		return triageEvidence{reads: []inprocess.DocumentRead{{Kind: store.TaskContextKindRequirement, ID: id}}}
	}
	designRead := func(id string) triageEvidence {
		return triageEvidence{reads: []inprocess.DocumentRead{{Kind: store.TaskContextKindSystemDesign, ID: id}}}
	}
	type nameRow struct {
		name, text string
		evidence   triageEvidence
		want       []string
		// refusal is how the error names the document, checked when set.
		refusal string
	}
	rows := []nameRow{
		{name: "plain", text: "Follow req-a here", want: []string{"req-a"}},
		{name: "read", text: "Follow req-a here", evidence: requirementRead("req-a")},
		{name: "rendered", text: "Follow req-a here", evidence: triageEvidence{promptRequirements: []string{"req-a"}}},
		{name: "other document read", text: "Follow req-a here", evidence: requirementRead("req_under"), want: []string{"req-a"}},
		{name: "several, sorted once", text: "req_under, req-a and req_under", want: []string{"req-a", "req_under"}},
		{name: "one of two read", text: "req_under, req-a", evidence: requirementRead("req-a"), want: []string{"req_under"}},
		{name: "sentence end", text: "Follow req-a.", want: []string{"req-a"}},
		{name: "dotted", text: "Follow req-a.b.", want: []string{"req-a.b"}},
		{name: "unknown dotted", text: "Follow req-a.c or c.req-a"},
		{name: "underscored", text: "Follow (req_under)!", want: []string{"req_under"}},
		{name: "ordinary word", text: "Triage must change", want: []string{"Triage"}},
		{name: "other case", text: "triage must change REQ-A"},
		{name: "quoted", text: "Follow `component-triage`, \"req-a\"", want: []string{"component-triage", "req-a"}},
		{name: "path", text: "docs/component-triage/rules", want: []string{"component-triage"}},
		{name: "file", text: "component-triage.go"},
		{name: "longer ID", text: "Follow component-triage-x", want: []string{"component-triage-x"}},
		{name: "unknown longer tokens", text: "component-triage-y component-triage2 component-triage_z xreq-a 1req-a -req-a _req-a req-aé"},
		{name: "nonstandard", text: "See req (odd), v2: now", want: []string{"req (odd), v2"}},
		{name: "nonstandard prefix", text: "See req (odd), v23"},
		{name: "decision", text: "DEC-7 and DEC-237 apply"},
		{name: "not a canonical decision", text: "DEC-07 applies", want: []string{"DEC-07"}},
		{name: "archived", text: "req-archived, design-archived", want: []string{"design-archived", "req-archived"}},
		{name: "superseded", text: "req-superseded", evidence: requirementRead("req-a"), want: []string{"req-superseded"}},
		{name: "pending", text: "req-pending, design-pending", want: []string{"design-pending", "req-pending"}},
		{name: "foreign or unknown", text: "req-foreign, req-nowhere"},
	}
	// The wording never picks one of two documents that share an ID.
	shared := []string{"shared-id"}
	rendered, both := triageEvidence{promptRequirements: shared}, requirementRead("shared-id")
	both.reads = append(both.reads, designRead("shared-id").reads...)
	renderedAndRead := designRead("shared-id")
	renderedAndRead.promptRequirements = shared
	for _, text := range []string{"Follow shared-id", "Follow the system design shared-id", "Follow the requirement shared-id"} {
		rows = append(rows,
			nameRow{name: text + ", unread", text: text, want: shared, refusal: `"shared-id" (the requirement and the system design). Read each`},
			nameRow{name: text + ", requirement read", text: text, evidence: requirementRead("shared-id"), want: shared, refusal: `"shared-id" (the system design). Read each`},
			nameRow{name: text + ", requirement rendered", text: text, evidence: rendered, want: shared, refusal: `"shared-id" (the system design). Read each`},
			nameRow{name: text + ", design read", text: text, evidence: designRead("shared-id"), want: shared, refusal: `"shared-id" (the requirement). Read each`},
			nameRow{name: text + ", both read", text: text, evidence: both},
			nameRow{name: text + ", requirement rendered and design read", text: text, evidence: renderedAndRead},
		)
	}
	for _, row := range rows {
		for field, verdict := range fields {
			unread, err := p.d.unreadTriageCitations(p.ctx, p.task, verdict(row.text), row.evidence)
			if err != nil {
				t.Fatal(err)
			}
			var ids []string
			for _, citation := range unread {
				ids = append(ids, citation.id)
			}
			if !slices.Equal(ids, row.want) {
				t.Errorf("%s in %s: unread=%q, want %q", row.name, field, ids, row.want)
			}
			if refusal := unreadCitationError(unread).Error(); !strings.Contains(refusal, row.refusal) {
				t.Errorf("%s in %s: refusal=%q, want it to name %s", row.name, field, refusal, row.refusal)
			}
		}
	}
}

// component-triage rule 10: a document list that cannot be read is no fault of
// the model. The step returns the error with nothing written, and the dispatch
// queue's next attempt completes.
func TestTriageReadProofLists(t *testing.T) {
	for _, kind := range []string{store.TaskContextKindRequirement, store.TaskContextKindSystemDesign} {
		t.Run(kind, func(t *testing.T) {
			// The verdict names one document of the kind whose list fails, so an
			// unread name hides behind that failure alone.
			verdict := pipeline.Triage{Class: "bug", Summary: "Follow doc-a.", RequirementProposals: triageReadProofProposals("doc-a")}
			read := triageReadProofCall("read-a", "read_requirement", "doc-a")
			if kind == store.TaskContextKindSystemDesign {
				verdict.RequirementProposals, verdict.SystemDesignProposals = triageReadProofProposals(), verdict.RequirementProposals
				read = triageReadProofCall("read-a", "read_system_design", "doc-a")
			} else {
				verdict.SystemDesignProposals = triageReadProofProposals()
			}
			accepted := verdict
			accepted.Class = "feature"
			p := newTriageReadProof(t, nil, triageReadProofVerdict(verdict), triageReadProofCalls(read), triageReadProofVerdict(accepted))
			if kind == store.TaskContextKindRequirement {
				p.requirement(t, "doc-a")
				p.st.failRequirements = 1
			} else {
				p.design(t, "doc-a")
				p.st.failDesigns = 1
			}
			worker := &dispatchTaskWorker{dispatcher: p.d, shutdown: &ShutdownMarker{}}
			if err := worker.Work(p.ctx, dispatchTaskJob(p.task.ID, 1, queue.DispatchTaskMaxAttempts)); !errors.Is(err, errTriageReadProof) {
				t.Fatalf("first dispatch error=%v, want the list failure; classified=%v", err, p.st.classified)
			}
			if p.st.failRequirements+p.st.failDesigns != 0 || len(p.agent.inputs) != 1 {
				t.Fatalf("list failures left=%d model calls=%d, want the failure used after one call", p.st.failRequirements+p.st.failDesigns, len(p.agent.inputs))
			}
			if refusals := p.events(t, "triage.output_invalid"); len(refusals) != 0 {
				t.Fatalf("refusals=%s, want none", triageReadProofPayloads(refusals))
			}
			p.requireNothingRecorded(t)
			var snooze *queue.SnoozeError
			if err := worker.Work(p.ctx, dispatchTaskJob(p.task.ID, 2, queue.DispatchTaskMaxAttempts)); err != nil && !errors.As(err, &snooze) {
				t.Fatal(err)
			}
			p.requireCompleted(t, triageReadProofRecord{
				Class: "feature", RequirementProposals: accepted.RequirementProposals, SystemDesignProposals: accepted.SystemDesignProposals,
				ReadDocumentIDs: []string{"doc-a"}, PromptRequirementIDs: []string{}, Dropped: []string{}, ToolCalls: 1,
			}, kind+"/doc-a")
		})
	}
}

// component-triage rule 10: the record and the attachments hold exactly the
// proposals that the run read, judged by kind and ID.
func TestTriageReadProofKept(t *testing.T) {
	readA := triageReadProofCalls(triageReadProofCall("read-a", "read_system_design", "design-a"))
	t.Run("unread proposal", func(t *testing.T) {
		p := newTriageReadProof(t, nil, readA, triageReadProofVerdict(pipeline.Triage{
			Class: "feature", Summary: "Follow design-a.", SystemDesignProposals: triageReadProofProposals(" design-a ", "design-b", "design-b"),
		}))
		p.design(t, "design-a")
		p.design(t, "design-b")
		p.dispatch(t)
		if body := triageReadProofOutputs(p.agent.inputs[1])["read-a"]; !strings.Contains(body, "Body of design-a.") {
			t.Fatalf("read result=%s, want the body", body)
		}
		p.requireCompleted(t, triageReadProofRecord{
			Class: "feature", RequirementProposals: triageReadProofProposals(), SystemDesignProposals: triageReadProofProposals(" design-a "),
			ReadDocumentIDs: []string{"design-a"}, PromptRequirementIDs: []string{}, Dropped: []string{"design-b"}, ToolCalls: 1,
		}, "system_design/design-a")
	})
	t.Run("same ID, other kind", func(t *testing.T) {
		p := newTriageReadProof(t, nil, readA, triageReadProofVerdict(pipeline.Triage{
			Class: "feature", Summary: "Follow the design.", RequirementProposals: triageReadProofProposals("design-a"), SystemDesignProposals: triageReadProofProposals("design-a"),
		}))
		p.requirement(t, "design-a")
		p.design(t, "design-a")
		p.dispatch(t)
		p.requireCompleted(t, triageReadProofRecord{
			Class: "feature", RequirementProposals: triageReadProofProposals(), SystemDesignProposals: triageReadProofProposals("design-a"),
			ReadDocumentIDs: []string{"design-a"}, PromptRequirementIDs: []string{}, Dropped: []string{"design-a"}, ToolCalls: 1,
		}, "system_design/design-a")
	})
	t.Run("record not written", func(t *testing.T) {
		verdict := triageReadProofVerdict(pipeline.Triage{Class: "feature", Summary: "Follow design-a.", SystemDesignProposals: triageReadProofProposals("design-a")})
		p := newTriageReadProof(t, nil, readA, verdict, readA, verdict)
		p.design(t, "design-a")
		p.st.failEvent = 1
		worker := &dispatchTaskWorker{dispatcher: p.d, shutdown: &ShutdownMarker{}}
		if err := worker.Work(p.ctx, dispatchTaskJob(p.task.ID, 1, queue.DispatchTaskMaxAttempts)); p.st.failEvent != 0 || len(p.st.attached) != 0 || !errors.Is(err, errTriageReadProof) {
			t.Fatalf("attached=%v event failures left=%d err=%v, want the event error and no attachment", p.st.attached, p.st.failEvent, err)
		}
		var snooze *queue.SnoozeError
		if err := worker.Work(p.ctx, dispatchTaskJob(p.task.ID, 2, queue.DispatchTaskMaxAttempts)); err != nil && !errors.As(err, &snooze) {
			t.Fatal(err)
		}
		if !slices.Equal(p.st.attached, []string{"system_design/design-a"}) {
			t.Fatalf("attached=%v, want design-a once after the record", p.st.attached)
		}
		p.requireCompleted(t, triageReadProofRecord{
			Class: "feature", RequirementProposals: triageReadProofProposals(), SystemDesignProposals: triageReadProofProposals("design-a"),
			ReadDocumentIDs: []string{"design-a"}, PromptRequirementIDs: []string{}, Dropped: []string{}, ToolCalls: 1,
		}, "system_design/design-a")
	})
}

// TestTriageIntakeStoreRefusal proves that a proposal the run read, which the
// store then refuses, is attempted, logged and dropped, while the other
// proposals attach and the task proceeds (req-intake-and-triage REQ-7;
// component-triage rule 8). It replaces the standard logger, so it is serial.
func TestTriageIntakeStoreRefusal(t *testing.T) {
	const refused, kept, design = "req-refused", "req-kept", "design-kept"
	verdict := pipeline.Triage{Class: "feature", Summary: "Attach what applies.", RequirementProposals: triageReadProofProposals(refused, kept), SystemDesignProposals: triageReadProofProposals(design)}
	p := newTriageReadProof(t, nil, triageReadProofCalls(
		triageReadProofCall("read-refused", "read_requirement", refused),
		triageReadProofCall("read-kept", "read_requirement", kept),
		triageReadProofCall("read-design", "read_system_design", design),
	), triageReadProofVerdict(verdict))
	p.requirement(t, refused)
	p.requirement(t, kept)
	p.design(t, design)
	// The document is archived between its read and its attachment, so the
	// refusal is the store's own.
	archives := 0
	p.st.beforeAttach = func(ctx context.Context) {
		if archives++; archives > 1 {
			return
		}
		if err := p.st.ArchiveRequirement(ctx, refused, "operator", nil); err != nil {
			t.Errorf("archive %s: %v", refused, err)
		}
	}
	logs := &logCapture{}
	previous := log.Writer()
	log.SetOutput(processLogWriter{logs})
	t.Cleanup(func() { log.SetOutput(previous) })
	p.dispatch(t)

	outputs := triageReadProofOutputs(p.agent.inputs[1])
	for callID, id := range map[string]string{"read-refused": refused, "read-kept": kept, "read-design": design} {
		if !strings.Contains(outputs[callID], "Body of "+id+".") {
			t.Errorf("read of %s=%s, want its body", id, outputs[callID])
		}
	}
	attempts := []string{"requirement/" + refused, "requirement/" + kept, "system_design/" + design}
	if !slices.Equal(p.st.attached, attempts) {
		t.Errorf("attachment attempts=%v, want %v", p.st.attached, attempts)
	}
	if stored, err := p.st.GetRequirement(p.ctx, refused); err != nil || !stored.Archived {
		t.Errorf("requirement %s archived=%t err=%v, want it archived before the write", refused, stored.Archived, err)
	}
	var archived *store.RequirementArchivedError
	if len(p.st.attachErrors) != 1 || !errors.As(p.st.attachErrors[0], &archived) {
		t.Errorf("store refusals=%v, want one for the archived requirement", p.st.attachErrors)
	} else {
		want := `[task read-proof] drop triage requirement context "` + refused + `": ` + p.st.attachErrors[0].Error()
		if lines := logs.all(); !slices.ContainsFunc(lines, func(line string) bool { return strings.HasSuffix(line, want) }) {
			t.Errorf("no log line ends with %q in %q", want, lines)
		}
	}
	attached := []string{}
	for _, kind := range []string{store.TaskContextRequirementAdded, store.TaskContextDesignAdded} {
		for _, event := range p.events(t, kind) {
			var payload struct{ ID, Source string }
			if err := json.Unmarshal(event.Payload, &payload); err != nil {
				t.Fatal(err)
			}
			attached = append(attached, payload.Source+" "+payload.ID)
		}
	}
	if want := []string{"triage " + kept, "triage " + design}; !slices.Equal(attached, want) {
		t.Errorf("attachment events=%v, want %v and none for %s", attached, want, refused)
	}
	if held := p.heldContext(t); slices.Contains(held, "requirement/"+refused) {
		t.Errorf("task context=%v holds the refused %s", held, refused)
	}
	p.requireCompleted(t, triageReadProofRecord{
		Class: "feature", RequirementProposals: verdict.RequirementProposals, SystemDesignProposals: verdict.SystemDesignProposals,
		ReadDocumentIDs: []string{design, kept, refused}, PromptRequirementIDs: []string{}, Dropped: []string{}, ToolCalls: 3,
	}, "requirement/"+kept, "system_design/"+design)
	task, err := p.st.GetTask(p.ctx, p.task.ID)
	if err != nil || task.State != core.TaskQueued || task.NextStage != core.StageImplement {
		t.Fatalf("task state=%q next stage=%q err=%v, want it queued for implement", task.State, task.NextStage, err)
	}
}

// triageIntakeEdges lists every lineage edge of a task, sorted, with the
// task's own ID and the event metadata left out.
func triageIntakeEdges(t *testing.T, p *triageReadProof, taskID string) []string {
	t.Helper()
	links, err := p.st.ListLineageLinks(p.ctx)
	if err != nil {
		t.Fatal(err)
	}
	end := func(kind core.LineageNodeType, id string) string {
		if id == taskID {
			return string(kind)
		}
		return string(kind) + " " + id
	}
	edges := []string{}
	for _, link := range links {
		if link.Workspace != "test" {
			t.Fatalf("lineage link=%+v, want workspace test", link)
		}
		if link.SrcID == taskID || link.DstID == taskID {
			edges = append(edges, end(link.SrcType, link.SrcID)+" "+link.Kind+" "+end(link.DstType, link.DstID))
		}
	}
	slices.Sort(edges)
	return edges
}

// TestTriageIntakeDocumentProjection proves that a triage attachment writes no
// document version and projects the lineage links of an operator's attachment
// of the same documents (req-intake-and-triage REQ-7; component-triage rule 8;
// DEC-237).
func TestTriageIntakeDocumentProjection(t *testing.T) {
	const requirement, design = "req-projected", "design-projected"
	verdict := pipeline.Triage{Class: "feature", Summary: "Attach both documents.", RequirementProposals: triageReadProofProposals(requirement), SystemDesignProposals: triageReadProofProposals(design)}
	p := newTriageReadProof(t, nil, triageReadProofCalls(
		triageReadProofCall("read-requirement", "read_requirement", requirement),
		triageReadProofCall("read-design", "read_system_design", design),
	), triageReadProofVerdict(verdict))
	p.requirement(t, requirement)
	p.design(t, design)
	versions := func() ([]core.RequirementVersion, []core.SystemDesignVersion) {
		t.Helper()
		requirements, err := p.st.ListRequirementVersions(p.ctx, requirement)
		if err != nil {
			t.Fatal(err)
		}
		designs, err := p.st.ListSystemDesignVersions(p.ctx, design)
		if err != nil {
			t.Fatal(err)
		}
		return requirements, designs
	}
	requirementsBefore, designsBefore := versions()
	if len(requirementsBefore) != 1 || len(designsBefore) != 1 {
		t.Fatalf("versions before triage: requirement=%d design=%d, want one each", len(requirementsBefore), len(designsBefore))
	}
	p.dispatch(t)
	p.requireCompleted(t, triageReadProofRecord{
		Class: "feature", RequirementProposals: verdict.RequirementProposals, SystemDesignProposals: verdict.SystemDesignProposals,
		ReadDocumentIDs: []string{design, requirement}, PromptRequirementIDs: []string{}, Dropped: []string{}, ToolCalls: 2,
	}, "requirement/"+requirement, "system_design/"+design)
	requirementsAfter, designsAfter := versions()
	if len(requirementsAfter) != len(requirementsBefore) || !reflect.DeepEqual(requirementsAfter, requirementsBefore) {
		t.Errorf("requirement versions after triage=%d %+v, want the %d before it", len(requirementsAfter), requirementsAfter, len(requirementsBefore))
	}
	if len(designsAfter) != len(designsBefore) || !reflect.DeepEqual(designsAfter, designsBefore) {
		t.Errorf("design versions after triage=%d %+v, want the %d before it", len(designsAfter), designsAfter, len(designsBefore))
	}

	operator := p.task
	operator.ID, operator.Branch = "operator-attached", "conveyor/task-operator-attached"
	if err := p.st.CreateTask(p.ctx, operator); err != nil {
		t.Fatal(err)
	}
	human := store.WithActor(p.ctx, store.Actor{ID: "operator", Role: core.ActorHuman})
	if _, err := p.st.UpdateTaskContext(human, operator.ID, store.TaskContextChange{Add: store.TaskContextInput{RequirementIDs: []string{requirement}, DesignIDs: []string{design}}}); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"blueprint plans task",
		"requirement " + requirement + " serves task",
		"requirement_version " + core.RequirementVersionLineageID(requirement, 1) + " serves task",
		"system_design_version " + core.SystemDesignVersionLineageID(design, 1) + " governs task",
	}
	if edges := triageIntakeEdges(t, p, operator.ID); !slices.Equal(edges, want) {
		t.Fatalf("operator attachment edges=%q, want %q", edges, want)
	}
	if edges := triageIntakeEdges(t, p, p.task.ID); !slices.Equal(edges, want) {
		t.Errorf("triage attachment edges=%q, want the operator's %q", edges, want)
	}

	// Control: each version list grows with a real proposal.
	if _, err := p.st.ProposeRequirementVersion(human, core.RequirementVersion{RequirementID: requirement, Content: "# Next\n\nNext body.", Origin: core.RequirementOriginOperator, Statements: requirementsBefore[0].Statements}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.st.ProposeSystemDesignVersion(human, core.SystemDesignVersion{DocumentID: design, Content: "Next body.\n\n" + designsBefore[0].Content, Origin: core.SystemDesignOriginOperator}); err != nil {
		t.Fatal(err)
	}
	if requirements, designs := versions(); len(requirements) != len(requirementsAfter)+1 || len(designs) != len(designsAfter)+1 {
		t.Fatalf("versions after a proposal: requirement=%d design=%d, want one more each than %d and %d", len(requirements), len(designs), len(requirementsAfter), len(designsAfter))
	}
}
