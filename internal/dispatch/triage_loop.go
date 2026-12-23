package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/corpus"
	"github.com/kidus-tiliksew/conveyor/internal/inprocess"
	"github.com/kidus-tiliksew/conveyor/internal/pipeline"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// runTriageLoop retains the ordinary single-call Agent boundary while giving
// triage a bounded native function-tool exchange. Corpus failures are returned
// in-band, so absent grounding cannot fail or park intake by itself
// (req-intake-and-triage REQ-6/AC-6.3; DEC-25).
func (d *Dispatcher) runTriageLoop(ctx context.Context, model string, input inprocess.Input) (inprocess.Result, error) {
	executor := corpus.Executor{Store: d.Store}
	toolCalls := 0
	var aggregate inprocess.Result
	transcripts := make([]json.RawMessage, 0, maxTriageIterations)
	history := make([]json.RawMessage, 0)
	pendingOutputs := make([]inprocess.FunctionCallOutput, 0)
	// A read waits here until the request that carries its body succeeds
	// (component-triage rule 10).
	pendingReads := make([]inprocess.DocumentRead, 0)
	for iteration := 0; iteration < maxTriageIterations; iteration++ {
		if iteration == maxTriageIterations-1 {
			input.Prompt += "\n\n# Tool loop closed\n\nThe bounded corpus-tool phase is over. Return a complete final conveyor:triage verdict now using available evidence; do not request another tool.\n"
		}
		if len(history) > 0 || len(pendingOutputs) > 0 {
			input.Continuation = &inprocess.Continuation{ResponseItems: append([]json.RawMessage(nil), history...), FunctionCallOutputs: append([]inprocess.FunctionCallOutput(nil), pendingOutputs...)}
		}
		textLimit := maxTriageInputBytes
		if iteration == 0 {
			textLimit = maxTriageInitialBytes
		}
		if overage := checkTriageInput(input, textLimit); overage != nil {
			if iteration == 0 {
				return aggregate, overage
			}
			return triageBudgetFallback(aggregate, transcripts, history, toolCalls, overage), nil
		}
		preparedTextBytes := measureTriageInput(input).TextBytes
		input.CheckPreparedText = func(attachment inprocess.Attachment, size int) error {
			preparedTextBytes += size
			if preparedTextBytes > textLimit {
				return &triageBudgetError{"text/history", preparedTextBytes, textLimit, attachment.ID, attachment.Name}
			}
			return nil
		}
		result, err := d.Agent.Run(ctx, model, input)
		aggregate.Model = result.Model
		aggregate.TokensIn += result.TokensIn
		aggregate.TokensOut += result.TokensOut
		aggregate.Redactions.Add(result.Redactions)
		aggregate.Diagnostic = result.Diagnostic
		if len(result.Transcript) > 0 {
			if json.Valid(result.Transcript) {
				transcripts = append(transcripts, append(json.RawMessage(nil), result.Transcript...))
			}
		}
		if err != nil {
			var overage *triageBudgetError
			if iteration > 0 && errors.As(err, &overage) {
				return triageBudgetFallback(aggregate, transcripts, history, toolCalls, overage), nil
			}
			if len(transcripts) > 0 {
				aggregate.Transcript, _ = json.Marshal(transcripts)
			}
			return aggregate, err
		}
		for _, read := range pendingReads {
			if !slices.Contains(aggregate.DocumentReads, read) {
				aggregate.DocumentReads = append(aggregate.DocumentReads, read)
			}
		}
		pendingReads = pendingReads[:0]
		for _, output := range pendingOutputs {
			encoded, _ := json.Marshal(map[string]any{"type": "function_call_output", "call_id": output.CallID, "output": output.Output})
			history = append(history, encoded)
		}
		pendingOutputs = pendingOutputs[:0]
		history = append(history, result.ResponseItems...)
		if len(result.FunctionCalls) == 0 {
			aggregate.Output = result.Output
			aggregate.ResponseItems = append([]json.RawMessage(nil), history...)
			aggregate.ToolCallsExecuted = toolCalls
			if len(transcripts) > 0 {
				aggregate.Transcript, _ = json.Marshal(transcripts)
			}
			return aggregate, nil
		}
		if iteration == maxTriageIterations-1 {
			break
		}
		seen := map[string]bool{}
		for index, call := range result.FunctionCalls {
			callID := strings.TrimSpace(call.CallID)
			if callID == "" || seen[callID] {
				return neutralTriageResult(aggregate, transcripts, history, toolCalls), nil
			}
			seen[callID] = true
			entry := map[string]any{"id": callID, "name": call.Name}
			var read *inprocess.DocumentRead
			switch {
			case index >= maxTriageRequestsPerTurn:
				entry["error"] = fmt.Sprintf("tool request limit exceeded after %d calls in one response", maxTriageRequestsPerTurn)
			case !corpus.IsTool(call.Name):
				entry["error"] = fmt.Sprintf("triage tool %q is unavailable", call.Name)
			case len(call.ArgumentsJSON) > maxTriageToolArgumentBytes:
				entry["error"] = fmt.Sprintf("triage tool arguments exceed %d bytes", maxTriageToolArgumentBytes)
			case toolCalls >= maxTriageToolCalls:
				entry["error"] = fmt.Sprintf("tool call budget exhausted after %d calls", maxTriageToolCalls)
			default:
				toolCalls++
				output, executeErr := executor.Execute(ctx, call.Name, call.ArgumentsJSON)
				if executeErr != nil {
					entry["error"] = executeErr.Error()
				} else {
					bounded, intact := boundTriageToolOutput(output)
					entry["output"] = bounded
					if intact {
						read = triageDocumentRead(output)
					}
				}
			}
			encoded, encodeErr := json.Marshal(map[string]any{"result": entry, "untrusted_data": true})
			supplied, intact := boundTriagePromptJSON(encoded)
			if encodeErr != nil || !intact {
				read = nil
			}
			output := inprocess.FunctionCallOutput{CallID: callID, Output: supplied}
			candidate := input
			candidate.Continuation = &inprocess.Continuation{ResponseItems: history, FunctionCallOutputs: append(append([]inprocess.FunctionCallOutput(nil), pendingOutputs...), output)}
			// Reserve room for bounded refusal results and the final instruction.
			if overage := checkTriageInput(candidate, maxTriageInputBytes-(8<<10)-(preparedTextBytes-measureTriageInput(input).TextBytes)); overage != nil {
				refusal, _ := json.Marshal(map[string]any{"untrusted_data": true, "result": map[string]any{"id": callID, "name": call.Name, "error": overage.Error() + "; body not supplied or read; finish with available evidence"}})
				output.Output = string(refusal)
				read = nil
			}
			pendingOutputs = append(pendingOutputs, output)
			if read != nil {
				pendingReads = append(pendingReads, *read)
			}
		}
	}
	return neutralTriageResult(aggregate, transcripts, history, toolCalls), nil
}

func neutralTriageResult(aggregate inprocess.Result, transcripts []json.RawMessage, history []json.RawMessage, toolCalls int) inprocess.Result {
	// Preserve fail-open intake when the provider ignores finalization or emits
	// an unusable native call sequence.
	aggregate.Output = "```conveyor:triage\n{\"class\":\"chore\",\"route\":\"proceed\",\"summary\":\"Triage completed with available task context after the bounded corpus-tool phase.\",\"brief\":{\"questions\":[],\"affected_areas\":[],\"risks\":[\"Corpus grounding was incomplete because the tool loop budget was exhausted.\"]},\"requirement_proposals\":[],\"system_design_proposals\":[]}\n```"
	aggregate.ResponseItems = append([]json.RawMessage(nil), history...)
	aggregate.ToolCallsExecuted = toolCalls
	aggregate.NeutralVerdict = true
	if len(transcripts) > 0 {
		aggregate.Transcript, _ = json.Marshal(transcripts)
	}
	return aggregate
}

// triageDocumentRead names the document whose body a read tool returned. It
// takes the ID from the result, never from the model's arguments, and a list
// result names none.
func triageDocumentRead(output any) *inprocess.DocumentRead {
	result, ok := output.(map[string]any)
	if !ok {
		return nil
	}
	if requirement, ok := result["requirement"].(corpus.RequirementSummary); ok {
		return &inprocess.DocumentRead{Kind: store.TaskContextKindRequirement, ID: requirement.ID}
	}
	if design, ok := result["document"].(corpus.SystemDesignSummary); ok {
		return &inprocess.DocumentRead{Kind: store.TaskContextKindSystemDesign, ID: design.ID}
	}
	return nil
}

func boundedTriagePromptJSON(encoded []byte) string {
	supplied, _ := boundTriagePromptJSON(encoded)
	return supplied
}

// boundTriagePromptJSON also reports whether the result is intact rather than
// replaced by a refusal.
func boundTriagePromptJSON(encoded []byte) (string, bool) {
	if len(encoded) <= maxTriageToolResultBytes {
		return string(encoded), true
	}
	bounded, _ := json.Marshal(map[string]any{"error": "corpus result exceeds the byte budget; body not supplied or read; do not cite this result as authority", "original_bytes": len(encoded)})
	return string(bounded), false
}

func boundedTriageToolOutput(output any) any {
	bounded, _ := boundTriageToolOutput(output)
	return bounded
}

// boundTriageToolOutput also reports whether the output is intact rather than
// replaced by a refusal.
func boundTriageToolOutput(output any) (any, bool) {
	encoded, err := json.Marshal(output)
	if err != nil {
		return map[string]any{"error": "tool output could not be encoded"}, false
	}
	if len(encoded) <= maxTriageToolResultBytes {
		return output, true
	}
	return map[string]any{"error": "corpus result exceeds the byte budget; body not supplied or read; do not cite this result as authority", "original_bytes": len(encoded)}, false
}

// triageEvidence is what one triage run put before the model: the served
// requirements its prompt carried, and the documents its read calls returned
// (component-triage rule 10).
type triageEvidence struct {
	promptRequirements []string
	reads              []inprocess.DocumentRead
	// neutral marks a verdict that Conveyor wrote, which names no document.
	neutral bool
}

func newTriageEvidence(input inprocess.Input, result inprocess.Result) triageEvidence {
	return triageEvidence{promptRequirements: input.PromptRequirementIDs, reads: result.DocumentReads, neutral: result.NeutralVerdict}
}

func (e triageEvidence) has(kind, id string) bool {
	if kind == store.TaskContextKindRequirement && slices.Contains(e.promptRequirements, id) {
		return true
	}
	return slices.Contains(e.reads, inprocess.DocumentRead{Kind: kind, ID: id})
}

func (e triageEvidence) readIDs() []string {
	ids := make([]string, 0, len(e.reads))
	for _, read := range e.reads {
		ids = append(ids, read.ID)
	}
	return sortedTriageIDs(ids)
}

// sortedTriageIDs returns the distinct IDs in order. It never returns nil, so
// the run record shows an empty list.
func sortedTriageIDs(ids []string) []string {
	sorted := append([]string{}, ids...)
	slices.Sort(sorted)
	return slices.Compact(sorted)
}

// keepReadProposals returns the verdict with only the proposals the run has
// evidence for, and the IDs of the rest. A proposal states its kind, so the
// other kind's evidence for the same ID does not count.
func (e triageEvidence) keepReadProposals(result pipeline.Triage) (pipeline.Triage, []string) {
	var dropped []string
	keep := func(kind string, proposals []pipeline.ContextProposal) []pipeline.ContextProposal {
		kept := make([]pipeline.ContextProposal, 0, len(proposals))
		for _, proposal := range proposals {
			id := strings.TrimSpace(proposal.ID)
			if !e.has(kind, id) {
				dropped = append(dropped, id)
				continue
			}
			kept = append(kept, proposal)
		}
		return kept
	}
	result.RequirementProposals = keep(store.TaskContextKindRequirement, result.RequirementProposals)
	result.SystemDesignProposals = keep(store.TaskContextKindSystemDesign, result.SystemDesignProposals)
	return result, sortedTriageIDs(dropped)
}

// unreadCitation is a document ID that the verdict names without evidence.
// kinds is set only for an ID that a requirement and a design share, and holds
// the kinds that lack evidence.
type unreadCitation struct {
	id    string
	kinds []string
}

// unreadTriageCitations returns the workspace documents that the verdict's
// summary or brief names and that the model did not see, in ID order. Archived
// and unconfirmed documents count, since naming one still claims a source.
// Prose does not reliably state a kind, so an ID that a requirement and a
// design share needs evidence for both (req-intake-and-triage REQ-6;
// component-triage rule 10).
func (d *Dispatcher) unreadTriageCitations(ctx context.Context, task core.Task, result pipeline.Triage, evidence triageEvidence) ([]unreadCitation, error) {
	if evidence.neutral {
		return nil, nil
	}
	ctx = store.WithWorkspace(ctx, task.Workspace)
	requirements, err := d.Store.ListRequirements(ctx, true)
	if err != nil {
		return nil, fmt.Errorf("list requirements to check triage citations: %w", err)
	}
	designs, err := d.Store.ListSystemDesigns(ctx, true)
	if err != nil {
		return nil, fmt.Errorf("list system designs to check triage citations: %w", err)
	}
	kinds := make(map[string][]string, len(requirements)+len(designs))
	for _, requirement := range requirements {
		kinds[requirement.ID] = append(kinds[requirement.ID], store.TaskContextKindRequirement)
	}
	for _, design := range designs {
		kinds[design.ID] = append(kinds[design.ID], store.TaskContextKindSystemDesign)
	}
	ids := slices.Collect(maps.Keys(kinds))
	fields := []string{result.Summary}
	fields = append(fields, result.Brief.Questions...)
	fields = append(fields, result.Brief.AffectedAreas...)
	fields = append(fields, result.Brief.Risks...)
	var named []string
	for _, field := range fields {
		named = append(named, namedDocumentIDs(field, ids)...)
	}
	var unread []unreadCitation
	for _, id := range sortedTriageIDs(named) {
		var missing []string
		for _, kind := range kinds[id] {
			if !evidence.has(kind, id) {
				missing = append(missing, kind)
			}
		}
		if len(missing) == 0 {
			continue
		}
		if len(kinds[id]) == 1 {
			missing = nil
		}
		unread = append(unread, unreadCitation{id: id, kinds: missing})
	}
	return unread, nil
}

func unreadCitationError(citations []unreadCitation) error {
	names := make([]string, 0, len(citations))
	for _, citation := range citations {
		name := strconv.Quote(citation.id)
		if len(citation.kinds) > 0 {
			name += " (the " + strings.ReplaceAll(strings.Join(citation.kinds, " and the "), "_", " ") + ")"
		}
		names = append(names, name)
	}
	return fmt.Errorf("the triage summary or brief names documents that this run did not read: %s. Read each document with %s or %s, or leave it out of the brief and proposals.", strings.Join(names, ", "), corpus.ReadRequirement, corpus.ReadSystemDesign)
}

var decisionIDPattern = regexp.MustCompile(`^DEC-[1-9][0-9]*$`)

// namedDocumentIDs returns each of ids that text names as a whole, in text
// order. IDs match literally and by case, and the longest ID at a position
// wins, so an ID inside a longer one does not count. A letter, digit,
// underscore or hyphen beside an ID continues it into another name, and so
// does a dot that joins it to one. A canonical decision ID never counts, even
// when a document has the same ID, because triage can't read a decision.
func namedDocumentIDs(text string, ids []string) []string {
	candidates := make([]string, 0, len(ids))
	for _, id := range ids {
		if id != "" && !decisionIDPattern.MatchString(id) {
			candidates = append(candidates, id)
		}
	}
	slices.SortFunc(candidates, func(a, b string) int { return len(b) - len(a) })
	var named []string
	for start := 0; start < len(text); {
		matched := ""
		if !continuesBefore(text[:start]) {
			for _, id := range candidates {
				if strings.HasPrefix(text[start:], id) && !continuesAfter(text[start+len(id):]) {
					matched = id
					break
				}
			}
		}
		if matched != "" {
			named = append(named, matched)
			start += len(matched)
			continue
		}
		_, size := utf8.DecodeRuneInString(text[start:])
		start += size
	}
	return named
}

func isDocumentIDRune(r rune) bool {
	return r == '_' || r == '-' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

func continuesBefore(before string) bool {
	last, size := utf8.DecodeLastRuneInString(before)
	if last == '.' {
		last, _ = utf8.DecodeLastRuneInString(before[:len(before)-size])
	}
	return isDocumentIDRune(last)
}

func continuesAfter(after string) bool {
	next, size := utf8.DecodeRuneInString(after)
	if next == '.' {
		next, _ = utf8.DecodeRuneInString(after[size:])
	}
	return isDocumentIDRune(next)
}

// attachTriageContext appends ordinary context events for each justified
// document. A refused reference is logged and does not fail intake
// (req-intake-and-triage AC-6.3, AC-7.2; DEC-158).
func (d *Dispatcher) attachTriageContext(ctx context.Context, task core.Task, result pipeline.Triage) {
	attach := func(kind string, proposal pipeline.ContextProposal) {
		id, justification := strings.TrimSpace(proposal.ID), strings.TrimSpace(proposal.Justification)
		if id == "" || justification == "" {
			log.Printf("[task %s] drop triage %s context %q: id and justification are required", task.ID, kind, id)
			return
		}
		_, err := d.Store.AttachSourcedTaskContext(ctx, task.ID, []store.SourcedTaskContextAttachment{{
			Kind: kind, ID: id, Source: store.TaskContextSourceTriage, Justification: justification,
		}})
		if err != nil {
			log.Printf("[task %s] drop triage %s context %q: %v", task.ID, kind, id, err)
		}
	}
	for _, proposal := range result.RequirementProposals {
		attach(store.TaskContextKindRequirement, proposal)
	}
	for _, proposal := range result.SystemDesignProposals {
		attach(store.TaskContextKindSystemDesign, proposal)
	}
}
