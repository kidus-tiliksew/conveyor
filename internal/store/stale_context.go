package store

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// StaleContextAcknowledgedEvent records a person clearing a task's stale
// context, with the saved versions before and after.
const StaleContextAcknowledgedEvent = "task.stale_context_acknowledged"

// StaleContextPolicyChangedEvent records a workspace policy change.
const StaleContextPolicyChangedEvent = "workspace.stale_context_policy_changed"

// StaleContextStore is the stale-context contract that every backend serves.
// The flag is derived on each read from the saved versions and the committed
// authority, so no confirmation writes to every task. A backend may replace
// its joins with a stored index behind these methods without a caller change.
type StaleContextStore interface {
	// StaleContextForTasks returns the current difference of each listed
	// task that is stale now. A task is left out when it is clean, terminal,
	// missing, or already had an implementation, verification, or review
	// claim.
	StaleContextForTasks(ctx context.Context, taskIDs []string) (map[string]core.StaleContext, error)
	// StaleContextClaim returns the difference that the task's first
	// delivery claim saw under the warn policy. False means that claim saw
	// none or that no such claim happened.
	StaleContextClaim(ctx context.Context, taskID string) (core.StaleContextClaim, bool, error)
	// StaleContextPins returns the task's saved versions, sorted.
	StaleContextPins(ctx context.Context, taskID string) ([]core.StaleContextPin, error)
	GetStaleContextPolicy(ctx context.Context) (core.StaleContextPolicySetting, error)
	// SetStaleContextPolicy stores the policy and records who changed it.
	SetStaleContextPolicy(ctx context.Context, policy core.StaleContextPolicy) (core.StaleContextPolicySetting, error)
	// AcknowledgeStaleContext moves the task's saved versions to the
	// committed authority in the task transaction. A revision that no longer
	// names the current difference is refused, and the saved versions stay.
	AcknowledgeStaleContext(ctx context.Context, taskID, revision string) (core.StaleContextAcknowledgement, error)
}

// StaleContextEffect is what one recorded task event does to the task's
// saved versions. Every backend applies it in the transaction that records the
// event, so creation, attachment, plan, and claim paths all capture versions
// without a write of their own.
type StaleContextEffect struct {
	// Add saves a document version when the task has none for it.
	Add *core.StaleContextPin
	// Remove drops a saved version when the task detaches the document.
	Remove *core.StaleContextPinKey
	// RefreshAll moves every saved version to the committed authority. Only a
	// plan that a person attached does this, and a replay of old events never
	// does, because the authority of that time is not known.
	RefreshAll bool
	// SyncDecisions recomputes the decisions the task relies on and their
	// sources: the task text, the latest plan, the attached designs, and the
	// scope of the attached requirements and declared paths.
	SyncDecisions bool
	// Claim is the first delivery claim of a work order.
	Claim *core.WorkOrder
}

// StaleContextEffectOf decodes the effect of one task event. False means the
// event touches no saved version.
func StaleContextEffectOf(event core.Event) (StaleContextEffect, bool) {
	var effect StaleContextEffect
	switch event.Kind {
	case "task.created":
		effect.SyncDecisions = true
		return effect, true
	case TaskEditedEvent:
		// An edit can change the text, the repository, or the declared paths
		// without any attachment event, so the decision sources follow it.
		// Kept pins keep the decision they accepted, so drift stays.
		effect.SyncDecisions = true
		return effect, true
	case "spec.version_created":
		var payload struct {
			Version int             `json:"version"`
			Origin  core.PlanOrigin `json:"origin"`
		}
		if json.Unmarshal(event.Payload, &payload) != nil || payload.Version < 1 {
			return effect, false
		}
		effect.SyncDecisions = true
		effect.RefreshAll = payload.Origin == core.PlanOriginOperator
		return effect, true
	case TaskContextRequirementAdded, TaskContextRequirementActive, TaskContextDesignAdded, TaskContextDesignActive:
		var payload struct {
			ID      string `json:"id"`
			Version int    `json:"version"`
		}
		if json.Unmarshal(event.Payload, &payload) != nil || strings.TrimSpace(payload.ID) == "" || payload.Version < 1 {
			return effect, false
		}
		kind := core.StaleContextRequirement
		if event.Kind == TaskContextDesignAdded || event.Kind == TaskContextDesignActive {
			kind = core.StaleContextSystemDesign
		}
		effect.Add = &core.StaleContextPin{Kind: kind, ID: payload.ID, Version: payload.Version}
		effect.SyncDecisions = true
		return effect, true
	case TaskContextRequirementRemoved, TaskContextDesignRemoved:
		var payload struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(event.Payload, &payload) != nil || strings.TrimSpace(payload.ID) == "" {
			return effect, false
		}
		kind := core.StaleContextRequirement
		if event.Kind == TaskContextDesignRemoved {
			kind = core.StaleContextSystemDesign
		}
		effect.Remove = &core.StaleContextPinKey{Kind: kind, ID: payload.ID}
		effect.SyncDecisions = true
		return effect, true
	case "work_order.claimed":
		var order core.WorkOrder
		if json.Unmarshal(event.Payload, &order) != nil || !core.StaleContextDeliveryStage(order.Stage) {
			return effect, false
		}
		effect.Claim = &order
		return effect, true
	}
	return effect, false
}

// StaleDecisionLookup reads the committed state of the named decisions. An ID
// the workspace does not hold is left out of the answer.
type StaleDecisionLookup func(ids []string) (map[string]core.StaleDecisionState, error)

// LoadStaleDecisionChains reads the named decisions and every recorded
// successor of them, so ResolveStaleDecision can follow each chain.
func LoadStaleDecisionChains(ids []string, lookup StaleDecisionLookup) (map[string]core.StaleDecisionState, error) {
	states := map[string]core.StaleDecisionState{}
	pending := uniqueStrings(ids)
	for len(pending) > 0 {
		found, err := lookup(pending)
		if err != nil {
			return nil, err
		}
		next := []string{}
		for _, id := range pending {
			state, ok := found[id]
			if !ok {
				states[id] = core.StaleDecisionState{}
				continue
			}
			state.Found = true
			states[id] = state
			if state.SupersededBy != "" {
				if _, seen := states[state.SupersededBy]; !seen {
					next = append(next, state.SupersededBy)
				}
			}
		}
		pending = uniqueStrings(next)
	}
	// An ID that was never found reads as absent, as the comparison expects.
	for id, state := range states {
		if !state.Found {
			delete(states, id)
		}
	}
	return states, nil
}

// Sources of a decision pin.
const (
	StaleSourceText         = "text"
	StaleSourcePlan         = "plan"
	StaleSourceScope        = "scope"
	StaleSourceDesignPrefix = "design:"
)

// StaleDecisionInputs is what a task relies on for its decisions, as one
// store transaction reads it.
type StaleDecisionInputs struct {
	Repository string
	// Text is the task title and body.
	Text string
	// Plan is the latest plan version, or empty.
	Plan string
	// Designs holds the text of each attached design at its saved version.
	Designs map[string]string
	// RequirementIDs are the attached requirements.
	RequirementIDs []string
	// Active is every decision in effect in the workspace, with its
	// requirements and governed paths, for the scope selection.
	Active []core.Decision
	// Pinned holds the record of each decision the task already pins, in
	// any status. A pinned decision keeps its scope source while its own
	// requirements or paths still match the task, even after a successor
	// replaced it, so a replacement never drops the change it made.
	Pinned []core.Decision
}

// StaleDecisionSources returns each decision that the task relies on and
// every source that holds it. A cited ID is a candidate that the store
// checks. A scope match comes from the same selection that delivers a
// work order's decision scope, over the task's requirements and the paths its
// text and plan declare.
func StaleDecisionSources(in StaleDecisionInputs) map[string][]string {
	sources := map[string]map[string]bool{}
	add := func(id, source string) {
		if sources[id] == nil {
			sources[id] = map[string]bool{}
		}
		sources[id][source] = true
	}
	for _, id := range core.DecisionTokens(in.Text) {
		add(id, StaleSourceText)
	}
	for _, id := range core.DecisionTokens(in.Plan) {
		add(id, StaleSourcePlan)
	}
	for designID, content := range in.Designs {
		for _, id := range core.DecisionTokens(content) {
			add(id, StaleSourceDesignPrefix+designID)
		}
	}
	paths := core.DeclaredScopePaths(in.Text)
	if in.Plan != "" {
		paths = paths.Merge(core.DeclaredScopePaths(core.PlanFilesSection(in.Plan)))
	}
	subject := core.DecisionScopeSubject{Repository: in.Repository, RequirementIDs: in.RequirementIDs, Paths: paths}
	matches, _ := core.SelectDecisionScope(in.Active, subject)
	for _, match := range matches {
		add(match.ID, StaleSourceScope)
	}
	// The selector reads only decisions in effect, so a pinned decision is
	// judged by its own links as if it were still in effect.
	held := make([]core.Decision, 0, len(in.Pinned))
	for _, decision := range in.Pinned {
		decision.Status, decision.SupersededBy = core.DecisionConfirmed, ""
		held = append(held, decision)
	}
	matches, _ = core.SelectDecisionScope(held, subject)
	for _, match := range matches {
		add(match.ID, StaleSourceScope)
	}
	out := make(map[string][]string, len(sources))
	for id, set := range sources {
		list := make([]string, 0, len(set))
		for source := range set {
			list = append(list, source)
		}
		sort.Strings(list)
		out[id] = list
	}
	return out
}

// SyncStaleDecisionPins plans the decision pins of a task from the sources
// that hold each decision now. A pin whose every source is gone is dropped. A
// pin that keeps a source keeps the decision it accepted, so a shared
// citation stays and a later successor is still found. A new pin takes the
// decision now in effect. A cited decision that the workspace does not list
// as confirmed or superseded gets no pin, because it is not authority.
func SyncStaleDecisionPins(existing []core.StaleContextPin, desired map[string][]string, lookup StaleDecisionLookup) (upserts []core.StaleContextPin, deletes []string, err error) {
	held := map[string]core.StaleContextPin{}
	for _, pin := range existing {
		if pin.Kind == core.StaleContextDecision {
			held[pin.ID] = pin
		}
	}
	fresh := []string{}
	for id := range desired {
		if _, ok := held[id]; !ok {
			fresh = append(fresh, id)
		}
	}
	states, err := LoadStaleDecisionChains(fresh, lookup)
	if err != nil {
		return nil, nil, err
	}
	for id, pin := range held {
		sources, ok := desired[id]
		if !ok {
			deletes = append(deletes, id)
			continue
		}
		if !slices.Equal(pin.Sources, sources) {
			pin.Sources = sources
			upserts = append(upserts, pin)
		}
	}
	for _, id := range fresh {
		state, ok := states[id]
		if !ok || (state.Status != core.DecisionConfirmed && state.Status != core.DecisionSuperseded) {
			continue
		}
		pin := core.StaleContextPin{Kind: core.StaleContextDecision, ID: id, Sources: desired[id]}
		if current := core.ResolveStaleDecision(id, states); current != id {
			pin.ResolvedID = current
		}
		upserts = append(upserts, pin)
	}
	core.SortStaleContextPins(upserts)
	sort.Strings(deletes)
	return upserts, deletes, nil
}

// JoinStaleSources and SplitStaleSources store a pin's sources in one column.
func JoinStaleSources(sources []string) string { return strings.Join(sources, ",") }

func SplitStaleSources(value string) []string {
	if value == "" {
		return nil
	}
	return strings.Split(value, ",")
}

// StaleClaimComparison is one comparison a claim transaction makes: the
// workspace policy and the task's changes.
type StaleClaimComparison struct {
	Changes []core.StaleContextChange
	Policy  core.StaleContextPolicy
}

// StaleClaimOutcome decides the claim event from a comparison made after the
// claim moved its design versions. Under the block policy a task that is
// stale at that point is refused, and the refusal rolls back the claim, so no
// clean admission can take a version that a confirmation changed meanwhile.
// Under warn the claim saves the difference it saw.
func StaleClaimOutcome(order core.WorkOrder, comparison StaleClaimComparison) (*core.StaleContextClaim, error) {
	if comparison.Policy == core.StaleContextBlock {
		if stale := core.NewStaleContext(comparison.Changes, core.StaleContextBlock); stale != nil {
			return nil, StaleContextBlockedRefusal(order, *stale)
		}
		return nil, nil
	}
	return StaleContextClaimRecord(order, comparison.Changes, comparison.Policy), nil
}

// StaleContextAuthorityKeys splits pins into the requirement, design, and
// decision IDs a backend must read.
func StaleContextAuthorityKeys(pins []core.StaleContextPin) (requirements, designs, decisions []string) {
	for _, pin := range pins {
		switch pin.Kind {
		case core.StaleContextRequirement:
			requirements = append(requirements, pin.ID)
		case core.StaleContextSystemDesign:
			designs = append(designs, pin.ID)
		case core.StaleContextDecision:
			decisions = append(decisions, pin.Accepted())
		}
	}
	return uniqueStrings(requirements), uniqueStrings(designs), uniqueStrings(decisions)
}

func uniqueStrings(values []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(values))
	for _, value := range values {
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}

// DescribeStaleContextChange is one change in plain words.
func DescribeStaleContextChange(change core.StaleContextChange) string {
	label := map[core.StaleContextKind]string{
		core.StaleContextRequirement:  "Requirement",
		core.StaleContextSystemDesign: "System Design",
		core.StaleContextDecision:     "Decision",
	}[change.Kind]
	switch change.Reason {
	case core.StaleContextReasonRetired:
		return fmt.Sprintf("%s %s was retired.", label, change.ID)
	case core.StaleContextReasonSuperseded:
		return fmt.Sprintf("%s %s was replaced by %s.", label, change.ID, change.SupersededBy)
	}
	return fmt.Sprintf("%s %s moved from version %s to version %s.", label, change.ID, strconv.Itoa(change.PinnedVersion), strconv.Itoa(change.CurrentVersion))
}

// StaleContextBlockedRefusal refuses a claim under the block policy. It names
// each change and the person who can clear them.
func StaleContextBlockedRefusal(order core.WorkOrder, stale core.StaleContext) error {
	parts := make([]string, 0, len(stale.Changes))
	for _, change := range stale.Changes {
		parts = append(parts, DescribeStaleContextChange(change))
	}
	message := "Task " + order.TaskID + " cannot be claimed, because documents or decisions it relies on changed. " + strings.Join(parts, " ")
	return refusal(nil, core.StaleContextRefusalCode, message, OpClaim.Unchanged(),
		operatorStep("A person who may decide gates must update the task's saved versions or attach a replacement plan. Then claim the order again.",
			"conveyor task ack-stale "+order.TaskID))
}

// StaleContextRevisionRefusal refuses an acknowledgement of an older
// difference. The saved versions stay as they were.
func StaleContextRevisionRefusal(taskID string) error {
	return refusal(nil, core.StaleContextRevisionRefusalCode,
		"The stale context of task "+taskID+" changed after you read it.", "Nothing changed. The task keeps its saved versions.",
		operatorStep("Read the task again, check the new changes, and acknowledge them.", "conveyor task show "+taskID))
}

// StaleContextNotEligibleRefusal refuses an acknowledgement of a task that
// is terminal or already had a delivery claim.
func StaleContextNotEligibleRefusal(taskID string) error {
	return refusal(nil, core.StaleContextNotEligibleCode,
		"Task "+taskID+" has no stale context to clear, because it is closed, merged, or already claimed for implementation, verification, or review.",
		"Nothing changed.", readStep(taskID, "Read the task status to see what the task waits for."))
}

// StaleContextClaimRecord builds what a first delivery claim saves under the
// warn policy. It returns nil when the task is clean.
func StaleContextClaimRecord(order core.WorkOrder, changes []core.StaleContextChange, policy core.StaleContextPolicy) *core.StaleContextClaim {
	stale := core.NewStaleContext(changes, policy)
	if stale == nil {
		return nil
	}
	return &core.StaleContextClaim{
		WorkOrderID: order.ID, AttemptID: order.AttemptID, Stage: order.Stage, ClaimedAt: order.UpdatedAt.UTC(),
		Revision: stale.Revision, Policy: stale.Policy, Changes: stale.Changes,
	}
}

// StaleContextAcknowledgedPayload is the audit payload of an acknowledgement.
func StaleContextAcknowledgedPayload(result core.StaleContextAcknowledgement, revision string) json.RawMessage {
	return core.JSONPayload(map[string]any{
		"task_id": result.TaskID, "revision": revision, "cleared": result.Cleared,
		"before": result.Before, "after": result.After,
	})
}

// PlanStaleContextAcknowledgement decides an acknowledgement from the task's
// pins and the committed authority. A task that is not stale changes nothing
// and records no event, so a repeated acknowledgement is harmless.
func PlanStaleContextAcknowledgement(taskID string, pins []core.StaleContextPin, authority core.StaleContextAuthority, revision string) (core.StaleContextAcknowledgement, error) {
	result := core.StaleContextAcknowledgement{TaskID: taskID, Cleared: []core.StaleContextChange{}, Before: append([]core.StaleContextPin{}, pins...), After: append([]core.StaleContextPin{}, pins...)}
	core.SortStaleContextPins(result.Before)
	core.SortStaleContextPins(result.After)
	changes := core.CompareStaleContext(pins, authority)
	if len(changes) == 0 {
		return result, nil
	}
	if revision = strings.TrimSpace(revision); revision != "" && revision != core.StaleContextRevision(changes) {
		return result, StaleContextRevisionRefusal(taskID)
	}
	result.Changed, result.Cleared = true, changes
	result.After = core.AcknowledgeStaleContextPins(pins, authority)
	return result, nil
}

// MergeStaleContextPins adds each new pin whose subject the task has no pin
// for. A saved version is never moved by a later attachment or repin.
func MergeStaleContextPins(existing map[core.StaleContextPinKey]core.StaleContextPin, added []core.StaleContextPin) []core.StaleContextPin {
	out := []core.StaleContextPin{}
	for _, pin := range added {
		if _, ok := existing[pin.Key()]; ok {
			continue
		}
		existing[pin.Key()] = pin
		out = append(out, pin)
	}
	return out
}
