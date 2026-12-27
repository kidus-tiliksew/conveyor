package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

const (
	TaskContextRequirementAdded   = "task.context_requirement_added"
	TaskContextRequirementActive  = "task.context_requirement_activated"
	TaskContextRequirementRemoved = "task.context_requirement_removed"
	TaskContextDesignAdded        = "task.context_design_added"
	TaskContextDesignActive       = "task.context_design_activated"
	TaskContextDesignRemoved      = "task.context_design_removed"
	TaskContextDesignSkipped      = "task.context_design_skipped"
	ContextReasonUnconfirmed      = "has no confirmed version"
	ContextReasonNotFound         = "was not found in this workspace"
	// TaskContextSourceSubmissionDiff marks a design attachment a submission
	// made because its diff reached the design (req-task-centric-delivery AC-6.3).
	TaskContextSourceSubmissionDiff = "submission_diff"
	// TaskContextSourceTriage marks an attachment triage selected
	// (req-intake-and-triage REQ-7, AC-7.1; DEC-158).
	TaskContextSourceTriage = "triage"
	// TaskContextSourcePlanning marks an attachment planning finalization
	// selected (req-intake-and-triage AC-7.4; DEC-158).
	TaskContextSourcePlanning = "planning"
	// TaskContextKindRequirement and TaskContextKindSystemDesign are the
	// kinds AttachSourcedTaskContext accepts.
	TaskContextKindRequirement  = "requirement"
	TaskContextKindSystemDesign = "system_design"
	// PlanningContextJustification is the justification planning finalization
	// records on the requirement it opened from.
	PlanningContextJustification = "The planning session was opened from this requirement."
)

type TaskContextInput struct {
	RequirementIDs []string `json:"requirement_ids,omitempty"`
	DesignIDs      []string `json:"system_design_ids,omitempty"`
}

// TaskContextVersions carries the confirmed version current for each
// validated attachment. A design pins it; a requirement records it on its
// attachment event for lineage only and stays live in the task's read model
// (component-task-lifecycle; component-lineage; req-260802-72fc68 AC-5.2).
type TaskContextVersions struct {
	Requirements map[string]int
	Designs      map[string]int
}

type TaskContextChange struct {
	Add    TaskContextInput `json:"add"`
	Remove TaskContextInput `json:"remove"`
}

// SubmissionGovernanceAttribution distinguishes diff-derived attachments on
// the existing context event kind (req-task-centric-delivery REQ-6/AC-6.3).
type SubmissionGovernanceAttribution struct {
	WorkOrderID string
	SessionID   string
	Skips       map[string]string
}

// PlanSubmissionGovernance decides attach versus skip for each unattached
// match. A skip never attaches, detaches, re-pins, or reorders
// (req-task-centric-delivery AC-6.2, AC-6.3).
func PlanSubmissionGovernance(matches []core.GovernedDesignMatch, active map[string]int, attribution SubmissionGovernanceAttribution) (core.SubmissionGovernanceResult, []core.Event, error) {
	result := core.SubmissionGovernanceResult{
		Attached: make([]core.SubmissionGovernanceCandidate, 0),
		Skipped:  make([]core.SubmissionGovernanceCandidate, 0),
	}
	events := make([]core.Event, 0)
	candidates := map[string]bool{}
	skips := attribution.Skips
	if skips == nil {
		skips = map[string]string{}
	}
	for _, match := range matches {
		if active[match.Design.ID] > 0 {
			continue
		}
		candidates[match.Design.ID] = true
		paths := append([]string(nil), match.MatchingPaths...)
		candidate := core.SubmissionGovernanceCandidate{
			ID:            match.Design.ID,
			Title:         match.Design.Title,
			Version:       match.Design.Version,
			MatchingPaths: paths,
		}
		payload := map[string]any{
			"id": match.Design.ID, "version": match.Design.Version, "source": TaskContextSourceSubmissionDiff,
			"work_order_id": attribution.WorkOrderID, "session_id": attribution.SessionID, "matching_paths": paths,
			"title": match.Design.Title,
		}
		if reason, skip := skips[match.Design.ID]; skip {
			candidate.Reason = reason
			payload["reason"] = reason
			events = append(events, core.Event{Kind: TaskContextDesignSkipped, Payload: core.JSONPayload(payload)})
			result.Skipped = append(result.Skipped, candidate)
			continue
		}
		events = append(events, core.Event{Kind: TaskContextDesignAdded, Payload: core.JSONPayload(payload)})
		result.Attached = append(result.Attached, candidate)
	}
	for id := range skips {
		if candidates[id] {
			continue
		}
		return core.SubmissionGovernanceResult{}, nil, Refusef("governance disposition design_id %q is not a current candidate", id)
	}
	return result, events, nil
}

// SourcedTaskContextAttachment is one document a system actor selected.
// Kind is requirement or system_design (req-intake-and-triage REQ-7; DEC-158).
type SourcedTaskContextAttachment struct {
	Kind          string
	ID            string
	Source        string
	Justification string
}

// NormalizeSourcedAttachments trims fields, refuses an empty id or
// justification, and keeps the first copy of a duplicate in one call.
func NormalizeSourcedAttachments(in []SourcedTaskContextAttachment) ([]SourcedTaskContextAttachment, error) {
	out := make([]SourcedTaskContextAttachment, 0, len(in))
	seen := map[string]bool{}
	for _, item := range in {
		item.ID = strings.TrimSpace(item.ID)
		item.Justification = strings.TrimSpace(item.Justification)
		item.Source = strings.TrimSpace(item.Source)
		item.Kind = strings.TrimSpace(item.Kind)
		if item.Kind != TaskContextKindRequirement && item.Kind != TaskContextKindSystemDesign {
			return nil, &TaskContextReferenceError{Kind: item.Kind, ID: item.ID, Reason: "is invalid"}
		}
		if item.ID == "" || item.Justification == "" {
			return nil, &TaskContextReferenceError{Kind: item.Kind, ID: item.ID, Reason: "is invalid"}
		}
		key := item.Kind + "\x00" + item.ID
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, item)
	}
	return out, nil
}

// SourcedAttachmentPayload is the ordinary attachment payload plus source and
// justification. Lineage reads only id and version (AC-7.1).
func SourcedAttachmentPayload(kind, id string, version int, source, justification string) map[string]any {
	var payload map[string]any
	if kind == TaskContextKindRequirement {
		payload = RequirementAttachmentPayload(id, version)
	} else {
		payload = map[string]any{"id": id, "version": version}
	}
	payload["source"] = source
	payload["justification"] = justification
	return payload
}

// SourcedAttachmentActive reports whether the folded context already has the target.
func SourcedAttachmentActive(requirements map[string]bool, designs map[string]int, item SourcedTaskContextAttachment) bool {
	if item.Kind == TaskContextKindRequirement {
		return requirements[item.ID]
	}
	return designs[item.ID] != 0
}

// CheckpointContextCandidate is the minimum read model needed to offer a
// confirmed requirement to an open task paused at an operator checkpoint.
type CheckpointContextCandidate struct {
	ID    string         `json:"id"`
	Title string         `json:"title"`
	State core.TaskState `json:"state"`
}

// TaskContextCommittedError reports a task context change that committed,
// followed by a failed read of the context after the commit. The error text
// and every errors.Is or errors.As match are those of Err, so a caller
// answers it as before (component-operator-notifications invariant 17).
type TaskContextCommittedError struct {
	Err error
}

func (e *TaskContextCommittedError) Error() string { return e.Err.Error() }
func (e *TaskContextCommittedError) Unwrap() error { return e.Err }

type TaskContextReferenceError struct {
	Kind   string
	ID     string
	Reason string
}

func (e *TaskContextReferenceError) Error() string {
	return fmt.Sprintf("%s %s %s", e.Kind, e.ID, e.Reason)
}

// ValidateContextDocument applies the active-confirmed rule for new authority
// (component-document-corpus). Historical reads do not use this predicate.
func ValidateContextDocument(kind, id string, current int, archived bool) error {
	if archived {
		if kind == "requirement" {
			return &RequirementArchivedError{RequirementID: id}
		}
		return &SystemDesignArchivedError{DocumentID: id}
	}
	if current <= 0 {
		return &TaskContextReferenceError{Kind: kind, ID: id, Reason: ContextReasonUnconfirmed}
	}
	return nil
}

func TaskContextProposalInput(kind core.TaskContextProposalTargetKind, id string) TaskContextInput {
	if kind == core.TaskContextProposalRequirement {
		return TaskContextInput{RequirementIDs: []string{id}}
	}
	return TaskContextInput{DesignIDs: []string{id}}
}

func NormalizeTaskContextInput(input TaskContextInput) (TaskContextInput, error) {
	normalize := func(kind string, values []string) ([]string, error) {
		seen := map[string]bool{}
		result := make([]string, 0, len(values))
		for _, value := range values {
			value = strings.TrimSpace(value)
			if value == "" {
				return nil, &TaskContextReferenceError{Kind: kind, ID: "(empty)", Reason: "is invalid"}
			}
			if !seen[value] {
				seen[value] = true
				result = append(result, value)
			}
		}
		sort.Strings(result)
		return result, nil
	}
	var err error
	input.RequirementIDs, err = normalize("requirement", input.RequirementIDs)
	if err != nil {
		return TaskContextInput{}, err
	}
	input.DesignIDs, err = normalize("system design", input.DesignIDs)
	return input, err
}

// TaskContextForTask folds the append-only attachment audit stream into the
// active read model. Requirement versions remain live; designs retain the
// confirmed version pinned by the add event. It reads only the attachment
// kinds, so the read does not grow with a task's unrelated history
// (component-task-lifecycle invariant 53).
func TaskContextForTask(ctx context.Context, st Store, taskID string) (core.TaskContext, error) {
	events, err := st.ListTaskContextEvents(ctx, taskID)
	if err != nil {
		return core.TaskContext{}, err
	}
	result, err := TaskContextFromEvents(ctx, st, events)
	if err != nil {
		return core.TaskContext{}, err
	}
	result.Proposals, err = st.ListTaskContextProposals(ctx, taskID, core.TaskContextProposalProposed)
	return result, err
}

// TaskContextFromEvents resolves the attachments that events fold to. A
// document that no longer exists is left out. Any other failed read returns
// its error and no context, because a claim or an agent would otherwise work
// from a context that silently lost a confirmed document.
func TaskContextFromEvents(ctx context.Context, st Store, events []core.Event) (core.TaskContext, error) {
	requirements, designs := ActiveTaskContextReferences(events)
	result := core.TaskContext{Requirements: []core.TaskRequirementContext{}, Designs: []core.TaskDesignContext{}}
	for id := range requirements {
		document, getErr := st.GetRequirement(ctx, id)
		if errors.Is(getErr, ErrNotFound) {
			continue
		}
		if getErr != nil {
			return core.TaskContext{}, getErr
		}
		if document.CurrentVersion <= 0 {
			continue
		}
		result.Requirements = append(result.Requirements, core.TaskRequirementContext{ID: id, Title: document.Title, Version: document.CurrentVersion, Archived: document.Archived, SupersededBy: append([]string(nil), document.SupersededBy...)})
	}
	for id, version := range designs {
		document, getErr := st.GetSystemDesign(ctx, id)
		if errors.Is(getErr, ErrNotFound) {
			continue
		}
		if getErr != nil {
			return core.TaskContext{}, getErr
		}
		result.Designs = append(result.Designs, core.TaskDesignContext{ID: id, Title: document.Title, Version: version, Archived: document.Archived, SupersededBy: append([]string(nil), document.SupersededBy...)})
	}
	sort.Slice(result.Requirements, func(i, j int) bool { return result.Requirements[i].ID < result.Requirements[j].ID })
	sort.Slice(result.Designs, func(i, j int) bool { return result.Designs[i].ID < result.Designs[j].ID })
	return result, nil
}

// ActiveTaskContextReferences folds task context events without store reads so
// transactional writers can carry a design attachment's pinned version onto
// its removal event.
func ActiveTaskContextReferences(events []core.Event) (map[string]bool, map[string]int) {
	requirements := map[string]bool{}
	designs := map[string]int{}
	for _, event := range events {
		var payload struct {
			ID      string `json:"id"`
			Version int    `json:"version"`
		}
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			continue
		}
		switch event.Kind {
		case TaskContextRequirementAdded:
			requirements[payload.ID] = true
		case TaskContextRequirementRemoved:
			delete(requirements, payload.ID)
		case TaskContextDesignAdded:
			designs[payload.ID] = payload.Version
		case TaskContextDesignRemoved:
			delete(designs, payload.ID)
		}
	}
	return requirements, designs
}

// TaskDesignProvenance folds a task's attachment events into the provenance a
// work order's design list orders by: operator and intake attachments in
// attachment order, and diff-derived attachments, which the existing
// governed-scope resolver chose at submission (req-task-centric-delivery
// AC-6.3; req-design-delivery AC-1.2). A later operator attachment of a
// diff-derived design makes it attached. A later add or remove clears that
// design's skip and matching paths. A non-diff attachment clears matching paths.
func TaskDesignProvenance(events []core.Event) core.GovernanceDesignProvenance {
	var attached, diff []string
	matching := map[string][]string{}
	skippedByID := map[string]core.GovernanceSkippedDesign{}
	var skippedOrder []string
	without := func(ids []string, id string) []string {
		return slices.DeleteFunc(ids, func(candidate string) bool { return candidate == id })
	}
	clear := func(id string) {
		attached, diff = without(attached, id), without(diff, id)
		delete(matching, id)
		if _, ok := skippedByID[id]; ok {
			delete(skippedByID, id)
			skippedOrder = without(skippedOrder, id)
		}
	}
	for _, event := range events {
		if event.Kind != TaskContextDesignAdded && event.Kind != TaskContextDesignRemoved && event.Kind != TaskContextDesignSkipped {
			continue
		}
		var payload struct {
			ID            string   `json:"id"`
			Source        string   `json:"source"`
			Reason        string   `json:"reason"`
			WorkOrderID   string   `json:"work_order_id"`
			Version       int      `json:"version"`
			MatchingPaths []string `json:"matching_paths"`
		}
		if json.Unmarshal(event.Payload, &payload) != nil {
			continue
		}
		clear(payload.ID)
		switch event.Kind {
		case TaskContextDesignRemoved:
			continue
		case TaskContextDesignSkipped:
			skippedByID[payload.ID] = core.GovernanceSkippedDesign{
				ID:            payload.ID,
				Version:       payload.Version,
				MatchingPaths: append([]string(nil), payload.MatchingPaths...),
				Reason:        payload.Reason,
				WorkOrderID:   payload.WorkOrderID,
			}
			skippedOrder = append(skippedOrder, payload.ID)
		case TaskContextDesignAdded:
			if payload.Source == TaskContextSourceSubmissionDiff {
				diff = append(diff, payload.ID)
				if len(payload.MatchingPaths) > 0 {
					matching[payload.ID] = append([]string(nil), payload.MatchingPaths...)
				}
			} else {
				attached = append(attached, payload.ID)
			}
		}
	}
	skipped := make([]core.GovernanceSkippedDesign, 0, len(skippedOrder))
	for _, id := range skippedOrder {
		skipped = append(skipped, skippedByID[id])
	}
	if len(matching) == 0 {
		matching = nil
	}
	if len(skipped) == 0 {
		skipped = nil
	}
	return core.GovernanceDesignProvenance{Attached: attached, DiffScoped: diff, MatchingPaths: matching, Skipped: skipped}
}

// ActiveTaskContextRequirementVersions folds the confirmed versions each
// active requirement attachment recorded since its last removal, ascending.
// A removal writer records them as `versions`, so the projector suppresses
// every requirement_version -serves-> task edge the attachment projected
// without looking anything up (component-lineage).
func ActiveTaskContextRequirementVersions(events []core.Event) map[string][]int {
	recorded := map[string]map[int]bool{}
	for _, event := range events {
		var payload struct {
			ID          string `json:"id"`
			Version     int    `json:"version"`
			Unconfirmed bool   `json:"unconfirmed"`
		}
		if json.Unmarshal(event.Payload, &payload) != nil {
			continue
		}
		switch event.Kind {
		case TaskContextRequirementAdded, TaskContextRequirementActive:
			if (event.Kind == TaskContextRequirementAdded && payload.Unconfirmed) || payload.Version <= 0 {
				continue
			}
			if recorded[payload.ID] == nil {
				recorded[payload.ID] = map[int]bool{}
			}
			recorded[payload.ID][payload.Version] = true
		case TaskContextRequirementRemoved:
			delete(recorded, payload.ID)
		}
	}
	result := make(map[string][]int, len(recorded))
	for id, versions := range recorded {
		for version := range versions {
			result[id] = append(result[id], version)
		}
		sort.Ints(result[id])
	}
	return result
}

// RequirementAttachmentPayload is the payload of a confirmed requirement
// attachment: its ID and, when known, the confirmed version current at that
// moment, which projects requirement_version -serves-> task.
func RequirementAttachmentPayload(id string, version int) map[string]any {
	payload := map[string]any{"id": id}
	if version > 0 {
		payload["version"] = version
	}
	return payload
}

// RequirementRemovalPayload is the payload of a requirement removal: its ID
// and every version the removed attachment recorded.
func RequirementRemovalPayload(id string, versions []int) map[string]any {
	payload := map[string]any{"id": id}
	if len(versions) > 0 {
		payload["versions"] = append([]int(nil), versions...)
	}
	return payload
}

// AdvancedTaskContextDesignPins returns active design attachments whose
// current confirmed version is newer than the folded pin. Callers append a
// TaskContextDesignAdded event for each result at an implement queue-entry
// boundary; equal pins and pins ahead of confirmed authority are retained.
func AdvancedTaskContextDesignPins(pinned, confirmed map[string]int) []core.TaskDesignContext {
	advanced := make([]core.TaskDesignContext, 0)
	for id, pinnedVersion := range pinned {
		if confirmedVersion := confirmed[id]; confirmedVersion > pinnedVersion {
			advanced = append(advanced, core.TaskDesignContext{ID: id, Version: confirmedVersion})
		}
	}
	sort.Slice(advanced, func(i, j int) bool { return advanced[i].ID < advanced[j].ID })
	return advanced
}

// PendingTaskContextAttachment reports whether the latest add/remove state for
// one document is an unconfirmed attachment to the exact proposed version.
// Confirmation uses this fold before emitting the activation event that owns
// the eventual serves/governs edge.
func PendingTaskContextAttachment(events []core.Event, id string, version int, design bool) bool {
	active, pendingVersion, unconfirmed := false, 0, false
	for _, event := range events {
		var payload struct {
			ID             string `json:"id"`
			Version        int    `json:"version"`
			PendingVersion int    `json:"pending_version"`
			Unconfirmed    bool   `json:"unconfirmed"`
		}
		if json.Unmarshal(event.Payload, &payload) != nil || payload.ID != id {
			continue
		}
		if design {
			switch event.Kind {
			case TaskContextDesignAdded:
				active, pendingVersion, unconfirmed = true, payload.Version, payload.Unconfirmed
			case TaskContextDesignRemoved:
				active, pendingVersion, unconfirmed = false, 0, false
			}
			continue
		}
		switch event.Kind {
		case TaskContextRequirementAdded:
			active, pendingVersion, unconfirmed = true, payload.PendingVersion, payload.Unconfirmed
		case TaskContextRequirementRemoved:
			active, pendingVersion, unconfirmed = false, 0, false
		}
	}
	return active && unconfirmed && pendingVersion == version
}

func (m *memory) activatePendingRequirementContextLocked(ctx context.Context, workspace, requirementID string, version int) {
	for taskID, task := range m.tasks {
		if task.Workspace != workspace || !PendingTaskContextAttachment(m.events[taskID], requirementID, version, false) {
			continue
		}
		m.appendEventLocked(ctx, core.Event{TaskID: taskID, Kind: TaskContextRequirementActive,
			Payload: core.JSONPayload(map[string]any{"id": requirementID, "version": version})})
	}
}

func (m *memory) activatePendingDesignContextLocked(ctx context.Context, workspace, documentID string, version int) {
	for taskID, task := range m.tasks {
		if task.Workspace != workspace || !PendingTaskContextAttachment(m.events[taskID], documentID, version, true) {
			continue
		}
		m.appendEventLocked(ctx, core.Event{TaskID: taskID, Kind: TaskContextDesignActive,
			Payload: core.JSONPayload(map[string]any{"id": documentID, "version": version})})
	}
}
