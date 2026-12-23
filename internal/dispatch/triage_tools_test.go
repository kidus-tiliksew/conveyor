package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/corpus"
	"github.com/kidus-tiliksew/conveyor/internal/inprocess"
	"github.com/kidus-tiliksew/conveyor/internal/pipeline"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

func confirmedTriageRequirement(t *testing.T, st store.Store) core.Requirement {
	t.Helper()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	requirement, version, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-grounding", Title: "Grounding"}, core.RequirementVersion{
		Content: "# Grounding\n\nTriage reads confirmed bodies.", Origin: core.RequirementOriginOperator,
		Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Triage reads confirmed bodies."}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmRequirementVersion(ctx, requirement.ID, version.Version); err != nil {
		t.Fatal(err)
	}
	return requirement
}

func TestTriageToolLoopReadsCorpusThenReturnsVerdict(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	requirement := confirmedTriageRequirement(t, st)
	agent := &sequenceAgent{results: []inprocess.Result{
		nativeCallResult("list", "list_requirements", "{}", ""),
		nativeCallResult("read", "read_requirement", `{"requirement_id":"req-grounding"}`, ""),
		nativeMessageResult("```conveyor:triage\n{\"class\":\"feature\",\"route\":\"proceed\",\"summary\":\"Grounded.\",\"brief\":{\"questions\":[],\"affected_areas\":[],\"risks\":[]},\"requirement_proposals\":[{\"id\":\"req-grounding\",\"justification\":\"REQ-1 requires confirmed-body reads.\"}],\"system_design_proposals\":[]}\n```"),
	}}
	d := New(st, nil, agent)
	result, err := d.runTriageLoop(ctx, "test-model", inprocessInput("triage"))
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := pipeline.ParseTriage(result.Output)
	if err != nil || len(parsed.RequirementProposals) != 1 || parsed.RequirementProposals[0].ID != requirement.ID {
		t.Fatalf("parsed=%+v err=%v", parsed, err)
	}
	if len(agent.inputs) != 3 || len(agent.inputs[1].Continuation.FunctionCallOutputs) != 1 || !strings.Contains(agent.inputs[1].Continuation.FunctionCallOutputs[0].Output, requirement.Title) || strings.Contains(agent.inputs[1].Continuation.FunctionCallOutputs[0].Output, "Triage reads confirmed bodies.") {
		t.Fatalf("list turn did not expose summary-only data: continuation=%+v", agent.inputs[1].Continuation)
	}
	if !strings.Contains(agent.inputs[2].Continuation.FunctionCallOutputs[0].Output, "Triage reads confirmed bodies.") {
		t.Fatal("explicit read body was not fed back")
	}
}

func TestTriageMixedFunctionCallAndVerdictExecutesBeforeFinalizing(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := &countingCorpusStore{Store: store.NewMemory()}
	premature := "```conveyor:triage\n{\"class\":\"bug\",\"route\":\"proceed\",\"summary\":\"Premature.\",\"brief\":{\"questions\":[],\"affected_areas\":[],\"risks\":[]},\"requirement_proposals\":[],\"system_design_proposals\":[]}\n```"
	final := strings.Replace(premature, "Premature.", "Final after grounding.", 1)
	agent := &sequenceAgent{results: []inprocess.Result{
		nativeCallResult("list", "list_requirements", "{}", premature),
		nativeMessageResult(final),
	}}
	result, err := New(st, nil, agent).runTriageLoop(ctx, "test-model", inprocessInput("triage"))
	if err != nil || result.Output != final || result.ToolCallsExecuted != 1 || st.listCalls != 1 || len(agent.inputs) != 2 {
		t.Fatalf("output=%q executed=%d store_calls=%d inputs=%d err=%v", result.Output, result.ToolCallsExecuted, st.listCalls, len(agent.inputs), err)
	}
}

type failingCorpusStore struct{ store.Store }

func (s failingCorpusStore) ListRequirements(context.Context, bool) ([]core.Requirement, error) {
	return nil, errors.New("corpus unavailable")
}

type countingCorpusStore struct {
	store.Store
	listCalls int
}

func (s *countingCorpusStore) ListRequirements(ctx context.Context, includeArchived bool) ([]core.Requirement, error) {
	s.listCalls++
	return s.Store.ListRequirements(ctx, includeArchived)
}

func TestTriageCorpusFailureIsInBandAndFailOpen(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := failingCorpusStore{Store: store.NewMemory()}
	agent := &sequenceAgent{results: []inprocess.Result{
		nativeCallResult("list", "list_requirements", "{}", ""),
		nativeMessageResult("```conveyor:triage\n{\"class\":\"chore\",\"route\":\"proceed\",\"summary\":\"Proceed without corpus grounding.\",\"brief\":{\"questions\":[],\"affected_areas\":[],\"risks\":[\"Corpus unavailable.\"]},\"requirement_proposals\":[],\"system_design_proposals\":[]}\n```"),
	}}
	result, err := New(st, nil, agent).runTriageLoop(ctx, "test-model", inprocessInput("triage"))
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := pipeline.ParseTriage(result.Output)
	if err != nil || parsed.Route != "proceed" || !strings.Contains(agent.inputs[1].Continuation.FunctionCallOutputs[0].Output, "corpus unavailable") {
		t.Fatalf("parsed=%+v err=%v", parsed, err)
	}
}

func TestTriageToolBudgetExhaustionStillProducesCompleteVerdict(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	results := make([]inprocess.Result, maxTriageIterations)
	for i := range results {
		results[i] = nativeCallResult(fmt.Sprintf("again-%d", i), "list_requirements", "{}", "")
	}
	agent := &sequenceAgent{results: results}
	result, err := New(st, nil, agent).runTriageLoop(ctx, "test-model", inprocessInput("triage"))
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := pipeline.ParseTriage(result.Output)
	if err != nil || parsed.Route != "proceed" || len(agent.inputs) != maxTriageIterations {
		t.Fatalf("parsed=%+v calls=%d err=%v", parsed, len(agent.inputs), err)
	}
	if !strings.Contains(agent.inputs[len(agent.inputs)-1].Prompt, "Tool loop closed") {
		t.Fatal("final iteration did not close tools")
	}
}

func TestTriageToolCallBudgetDefersExcessCalls(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := &countingCorpusStore{Store: store.NewMemory()}
	calls := make([]inprocess.FunctionCall, 10)
	for i := range calls {
		calls[i] = inprocess.FunctionCall{CallID: fmt.Sprintf("call-%d", i), Name: "list_requirements", ArgumentsJSON: "{}"}
	}
	agent := &sequenceAgent{results: []inprocess.Result{
		{FunctionCalls: calls, ResponseItems: []json.RawMessage{json.RawMessage(`{"type":"reasoning","encrypted_content":"opaque"}`)}},
		nativeMessageResult("```conveyor:triage\n{\"class\":\"chore\",\"route\":\"proceed\",\"summary\":\"Bounded.\",\"brief\":{\"questions\":[],\"affected_areas\":[],\"risks\":[]},\"requirement_proposals\":[],\"system_design_proposals\":[]}\n```"),
	}}
	if _, err := New(st, nil, agent).runTriageLoop(ctx, "test-model", inprocessInput("triage")); err != nil {
		t.Fatal(err)
	}
	if st.listCalls != maxTriageToolCalls {
		t.Fatalf("executed calls=%d want=%d", st.listCalls, maxTriageToolCalls)
	}
	encoded, _ := json.Marshal(agent.inputs[1].Continuation.FunctionCallOutputs)
	if got := strings.Count(string(encoded), "tool call budget exhausted"); got != 2 {
		t.Fatalf("budget errors=%d outputs=%s", got, encoded)
	}
}

func nativeCallResult(id, name, arguments, output string) inprocess.Result {
	items := []json.RawMessage{json.RawMessage(`{"type":"reasoning","encrypted_content":"opaque-reasoning"}`)}
	call, _ := json.Marshal(map[string]any{"type": "function_call", "call_id": id, "name": name, "arguments": arguments})
	items = append(items, call)
	if output != "" {
		message, _ := json.Marshal(map[string]any{"type": "message", "content": []map[string]any{{"type": "output_text", "text": output}}})
		items = append(items, message)
	}
	return inprocess.Result{Output: output, FunctionCalls: []inprocess.FunctionCall{{CallID: id, Name: name, ArgumentsJSON: arguments}}, ResponseItems: items, TokensIn: 20, TokensOut: 10}
}

func nativeMessageResult(output string) inprocess.Result {
	message, _ := json.Marshal(map[string]any{"type": "message", "content": []map[string]any{{"type": "output_text", "text": output}}})
	return inprocess.Result{Output: output, ResponseItems: []json.RawMessage{message}, TokensIn: 20, TokensOut: 10}
}

func inprocessInput(prompt string) inprocess.Input { return inprocess.Input{Prompt: prompt} }

func triageReadProofRequirementRead(id string) inprocess.DocumentRead {
	return inprocess.DocumentRead{Kind: store.TaskContextKindRequirement, ID: id}
}

// component-triage rule 10: a body the model received counts once, and a list
// result counts for none of the documents it names.
func TestTriageReadProofDelivery(t *testing.T) {
	p := newTriageReadProof(t, nil,
		triageReadProofCalls(inprocess.FunctionCall{CallID: "list", Name: "list_requirements", ArgumentsJSON: "{}"}),
		triageReadProofCalls(triageReadProofCall("first", "read_requirement", "req-b"), triageReadProofCall("again", "read_requirement", " req-b "), triageReadProofCall("design", "read_system_design", "req-b")),
		nativeMessageResult("final"),
	)
	p.requirement(t, "req-a")
	p.requirement(t, "req-b")
	p.design(t, "req-b")
	result, err := p.d.runTriageLoop(p.ctx, "model", inprocessInput("triage"))
	if err != nil || len(p.agent.inputs) != 3 {
		t.Fatalf("model calls=%d err=%v", len(p.agent.inputs), err)
	}
	if list := triageReadProofOutputs(p.agent.inputs[1])["list"]; !strings.Contains(list, `"id":"req-a"`) || !strings.Contains(list, `"id":"req-b"`) {
		t.Fatalf("list result=%s, want both requirements", list)
	}
	outputs := triageReadProofOutputs(p.agent.inputs[2])
	for _, call := range []string{"first", "again", "design"} {
		if !strings.Contains(outputs[call], "Body of req-b.") {
			t.Fatalf("%s result=%s, want the body", call, outputs[call])
		}
	}
	want := []inprocess.DocumentRead{triageReadProofRequirementRead("req-b"), {Kind: store.TaskContextKindSystemDesign, ID: "req-b"}}
	if !reflect.DeepEqual(result.DocumentReads, want) || result.ToolCallsExecuted != 4 || result.NeutralVerdict {
		t.Fatalf("reads=%v calls=%d neutral=%t, want %v from 4 calls", result.DocumentReads, result.ToolCallsExecuted, result.NeutralVerdict, want)
	}
}

// sizedTriageReadProofContent returns a body whose read result encodes to size
// bytes, for a requirement that addRequirement stores under id.
func sizedTriageReadProofContent(t *testing.T, id string, size int) string {
	t.Helper()
	const content = "Oversized body. x"
	probe := newTriageReadProof(t, nil)
	probe.addRequirement(t, "test", id, content, false)
	output, err := corpus.Executor{Store: probe.st}.Execute(probe.ctx, corpus.ReadRequirement, string(core.JSONPayload(map[string]string{"requirement_id": id})))
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(output)
	if err != nil {
		t.Fatal(err)
	}
	return content + strings.Repeat("x", size-len(encoded))
}

// component-triage rule 10: a read that fails, or whose body a byte limit
// replaced, is no evidence. Each case reads a sibling beside the target, so
// the same turn also shows a read that does count.
func TestTriageReadProofRejected(t *testing.T) {
	for _, tc := range []struct {
		name       string
		size       int
		taskBody   int
		fail       bool
		delivered  string
		wrapperCut bool
	}{
		{name: "failed read", size: 2 << 10, fail: true, delivered: errTriageReadProof.Error()},
		{name: "body over the result limit", size: maxTriageToolResultBytes + 1, delivered: "corpus result exceeds the byte budget"},
		{name: "wrapper alone over the result limit", size: maxTriageToolResultBytes, delivered: "corpus result exceeds the byte budget", wrapperCut: true},
		{name: "continuation allowance", size: 60 << 10, taskBody: 440 << 10, delivered: "body not supplied or read; finish with available evidence"},
	} {
		content := sizedTriageReadProofContent(t, "req-target", tc.size)
		setup := func(t *testing.T, results ...inprocess.Result) *triageReadProof {
			reads := triageReadProofCalls(triageReadProofCall("sibling", "read_system_design", "design-sibling"), triageReadProofCall("target", "read_requirement", "req-target"))
			p := newTriageReadProof(t, func(task *core.Task) { task.Body += strings.Repeat(" b", tc.taskBody/2) }, append([]inprocess.Result{reads}, results...)...)
			p.design(t, "design-sibling")
			p.addRequirement(t, "test", "req-target", content, false)
			if tc.fail {
				p.st.failBodies["req-target"] = 1
			}
			p.dispatch(t)
			outputs := triageReadProofOutputs(p.agent.inputs[1])
			if !strings.Contains(outputs["sibling"], "Body of design-sibling.") {
				t.Fatalf("sibling result=%s, want its body", outputs["sibling"])
			}
			target := outputs["target"]
			if p.st.bodyReads["req-target"] == 0 || !strings.Contains(target, tc.delivered) || strings.Contains(target, "Oversized body.") || strings.Contains(target, `"id":"target"`) == tc.wrapperCut {
				t.Fatalf("target reads=%d result=%.300s, want the refusal %q", p.st.bodyReads["req-target"], target, tc.delivered)
			}
			return p
		}
		record := triageReadProofRecord{
			Class: "feature", RequirementProposals: triageReadProofProposals(), SystemDesignProposals: triageReadProofProposals("design-sibling"),
			ReadDocumentIDs: []string{"design-sibling"}, PromptRequirementIDs: []string{}, Dropped: []string{"req-target"}, ToolCalls: 2,
		}
		t.Run(tc.name+", proposed", func(t *testing.T) {
			p := setup(t, triageReadProofVerdict(pipeline.Triage{Class: "feature", Summary: "Follow design-sibling.", RequirementProposals: triageReadProofProposals("req-target"), SystemDesignProposals: triageReadProofProposals("design-sibling")}))
			p.requireCompleted(t, record, "system_design/design-sibling")
		})
		t.Run(tc.name+", cited", func(t *testing.T) {
			p := setup(t,
				triageReadProofVerdict(pipeline.Triage{Class: "bug", Summary: "Follow design-sibling and req-target.", SystemDesignProposals: triageReadProofProposals("design-sibling")}),
				triageReadProofCalls(triageReadProofCall("sibling", "read_system_design", "design-sibling")),
				triageReadProofVerdict(pipeline.Triage{Class: "feature", Summary: "Follow design-sibling.", SystemDesignProposals: triageReadProofProposals("design-sibling")}),
			)
			p.requireRefused(t, "req-target")
			p.dispatch(t)
			retried := record
			retried.Dropped, retried.ToolCalls = []string{}, 1
			p.requireCompleted(t, retried, "system_design/design-sibling")
		})
	}
}

// triageReadProofAgent is a sequenceAgent that can fail one request after it
// arrives.
type triageReadProofAgent struct {
	*sequenceAgent
	failAt int
	fail   func(inprocess.Input) error
}

func (a *triageReadProofAgent) Run(ctx context.Context, model string, input inprocess.Input) (inprocess.Result, error) {
	if a.fail != nil && len(a.inputs) == a.failAt {
		a.inputs = append(a.inputs, input)
		return inprocess.Result{}, a.fail(input)
	}
	return a.sequenceAgent.Run(ctx, model, input)
}

// component-triage rule 10: a read counts when the request that carries its
// body succeeds. Every way out of the loop keeps the earlier deliveries and
// drops a body that no successful request carried.
func TestTriageReadProofPending(t *testing.T) {
	seed := triageReadProofCalls(triageReadProofCall("seed", "read_requirement", "req-seed"))
	target := triageReadProofCall("target", "read_requirement", "req-target")
	list := func(id string) inprocess.Result { return nativeCallResult(id, "list_requirements", "{}", "") }
	errProvider := errors.New("provider refused the request")
	overPrepared := func(input inprocess.Input) error {
		return input.CheckPreparedText(inprocess.Attachment{ID: "prepared"}, maxTriageInputBytes)
	}
	for _, tc := range []struct {
		name        string
		prompt      int
		results     []inprocess.Result
		failAt      int
		fail        func(inprocess.Input) error
		calls       int
		targetReads int
		wantErr     string
		neutral     bool
		want        []string
	}{
		{name: "first request too large", prompt: maxTriageInitialBytes + 1, results: []inprocess.Result{seed}, wantErr: "text/history budget exhausted"},
		{name: "first request fails", results: []inprocess.Result{seed}, fail: func(inprocess.Input) error { return errProvider }, calls: 1, wantErr: errProvider.Error()},
		{name: "final response", results: []inprocess.Result{seed, triageReadProofCalls(target), nativeMessageResult("final")}, calls: 3, targetReads: 1, want: []string{"req-seed", "req-target"}},
		{name: "next request too large", results: []inprocess.Result{seed, triageReadProofCalls(target, inprocess.FunctionCall{CallID: strings.Repeat("h", maxTriageInputBytes), Name: "list_requirements", ArgumentsJSON: "{}"})}, calls: 2, targetReads: 1, neutral: true, want: []string{"req-seed"}},
		{name: "prepared text too large", results: []inprocess.Result{seed, triageReadProofCalls(target)}, failAt: 2, fail: overPrepared, calls: 3, targetReads: 1, neutral: true, want: []string{"req-seed"}},
		{name: "later request fails", results: []inprocess.Result{seed, triageReadProofCalls(target)}, failAt: 2, fail: func(inprocess.Input) error { return errProvider }, calls: 3, targetReads: 1, wantErr: errProvider.Error(), want: []string{"req-seed"}},
		{name: "blank call ID", results: []inprocess.Result{seed, triageReadProofCalls(target, triageReadProofCall(" ", "read_requirement", "req-seed"))}, calls: 2, targetReads: 1, neutral: true, want: []string{"req-seed"}},
		{name: "repeated call ID", results: []inprocess.Result{seed, triageReadProofCalls(target, target)}, calls: 2, targetReads: 1, neutral: true, want: []string{"req-seed"}},
		{name: "last turn asks for a tool", results: []inprocess.Result{seed, list("1"), list("2"), triageReadProofCalls(triageReadProofCall("late", "read_requirement", "req-late")), triageReadProofCalls(target)}, calls: maxTriageIterations, neutral: true, want: []string{"req-seed", "req-late"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newTriageReadProof(t, nil, tc.results...)
			for _, id := range []string{"req-seed", "req-target", "req-late"} {
				p.requirement(t, id)
			}
			agent := &triageReadProofAgent{sequenceAgent: p.agent, failAt: tc.failAt, fail: tc.fail}
			p.d.Agent = agent
			result, err := p.d.runTriageLoop(p.ctx, "model", inprocessInput(strings.Repeat("p", max(tc.prompt, 6))))
			if (err != nil) != (tc.wantErr != "") || err != nil && !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err=%v, want %q", err, tc.wantErr)
			}
			if len(agent.inputs) != tc.calls || p.st.bodyReads["req-target"] != tc.targetReads || result.NeutralVerdict != tc.neutral {
				t.Fatalf("model calls=%d target reads=%d neutral=%t, want %d, %d, %t", len(agent.inputs), p.st.bodyReads["req-target"], result.NeutralVerdict, tc.calls, tc.targetReads, tc.neutral)
			}
			if tc.calls > 1 && !strings.Contains(triageReadProofOutputs(agent.inputs[1])["seed"], "Body of req-seed.") {
				t.Fatal("the seed body did not reach the model")
			}
			var want []inprocess.DocumentRead
			for _, id := range tc.want {
				want = append(want, triageReadProofRequirementRead(id))
			}
			if !reflect.DeepEqual(result.DocumentReads, want) {
				t.Fatalf("reads=%v, want %v", result.DocumentReads, want)
			}
		})
	}

	// The neutral verdict is Conveyor's own text. A document whose ID is a word
	// in it changes nothing, while the same text from a model is checked.
	t.Run("neutral verdict and its imitation", func(t *testing.T) {
		p := newTriageReadProof(t, nil, seed, list("1"), list("2"), list("3"), list("4"))
		p.requirement(t, "req-seed")
		p.requirement(t, "Triage")
		p.dispatch(t)
		p.requireCompleted(t, triageReadProofRecord{
			Class: "chore", RequirementProposals: triageReadProofProposals(), SystemDesignProposals: triageReadProofProposals(),
			ReadDocumentIDs: []string{"req-seed"}, PromptRequirementIDs: []string{}, Dropped: []string{}, ToolCalls: 4,
		})

		p = newTriageReadProof(t, nil, nativeMessageResult(neutralTriageResult(inprocess.Result{}, nil, nil, 0).Output))
		p.requirement(t, "Triage")
		p.dispatch(t)
		p.requireRefused(t, "Triage")
	})
}
