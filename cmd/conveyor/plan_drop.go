package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/spf13/cobra"
)

func planDropCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "drop <draft-dir> [<item-id>...]",
		Short: "Dismiss pending proposals for draft items and remove them from the draft",
		Long: "Pre-check every targeted item's draft-owned proposals, record dropping intent in .plan/state.json,\n" +
			"dismiss every draft-owned pending version on the server (including prior pending versions from amendments),\n" +
			"and only after dismissal or supersession is confirmed remove the item's draft files and state entries.\n" +
			"Refuses if any draft-owned version is already confirmed.",
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runPlanDrop(cmd.Context(), args[0], args[1:], newPlanConfirmAPI(), cmd.OutOrStdout(), time.Now)
		},
	}
}

type planDropTarget struct {
	id        string
	item      PlanItem
	hasItem   bool
	record    PlanPushRecord
	hasRecord bool
	versions  []int
}

func runPlanDrop(ctx context.Context, draftDir string, itemIDs []string, api *planAPI, out io.Writer, nowFn func() time.Time) error {
	if nowFn == nil {
		nowFn = time.Now
	}
	if api != nil {
		api.allowConfirmDismiss = true
	}
	draft, _, err := ReadPlanDraft(ctx, draftDir)
	if err != nil {
		return err
	}
	state, err := LoadPlanState(draft.Root)
	if err != nil {
		return err
	}
	draft.State = state

	targets, err := resolvePlanDropTargets(draft, itemIDs)
	if err != nil {
		return err
	}
	if len(targets) == 0 {
		_, err := fmt.Fprintln(out, "plan drop: nothing to drop")
		return err
	}

	// Pre-check all targets before mutating state or sending any dismissal.
	for i := range targets {
		if err := precheckPlanDropTarget(ctx, api, &targets[i]); err != nil {
			return fmt.Errorf("plan drop: %w; no files or state changed", err)
		}
	}

	// Drop saves its intent, then dismisses and reads back every target, and
	// only then removes any file, push record, or approval (DEC-252(4)).
	saveIntent := []func() error{func() error { return savePlanDropIntent(draft, targets, nowFn().UTC()) }}
	var dismissals, cleanups []func() error
	for _, target := range targets {
		dismissals = append(dismissals, func() error {
			if err := dismissPlanDropTarget(ctx, api, target); err != nil {
				return fmt.Errorf("plan drop: %s: %w; every selected item keeps its files, push record and approval", target.id, err)
			}
			return nil
		})
		cleanups = append(cleanups, func() error { return cleanUpPlanDropTarget(draft, target, out) })
	}
	return runPlanDropSteps(slices.Concat(saveIntent, dismissals, cleanups)...)
}

// runPlanDropSteps runs the steps in order and stops at the first error.
func runPlanDropSteps(steps ...func() error) error {
	for _, step := range steps {
		if err := step(); err != nil {
			return err
		}
	}
	return nil
}

// savePlanDropIntent records the dropping phase of every target that has a
// push record in one state save, before any dismissal, so an interrupted drop
// resumes.
func savePlanDropIntent(draft *PlanDraft, targets []planDropTarget, now time.Time) error {
	stateChanged := false
	for _, target := range targets {
		if !target.hasRecord {
			continue
		}
		rec := target.record
		rec.Phase = PlanPushDropping
		if rec.DropIntentAt == nil {
			rec.DropIntentAt = &now
		}
		draft.State.Pushes[target.id] = rec
		stateChanged = true
	}
	if !stateChanged {
		return nil
	}
	if err := SavePlanState(draft.Root, draft.State); err != nil {
		return fmt.Errorf("plan drop: save dropping state: %w", err)
	}
	return nil
}

// cleanUpPlanDropTarget removes one item's files and then its push record and
// approval. The record outlives the files, so a rerun finishes an interrupted
// cleanup.
func cleanUpPlanDropTarget(draft *PlanDraft, target planDropTarget, out io.Writer) error {
	removeFiles := func() error { return removePlanDropFiles(draft.Root, target) }
	forget := func() error {
		delete(draft.State.Pushes, target.id)
		delete(draft.State.Approvals, target.id)
		if err := SavePlanState(draft.Root, draft.State); err != nil {
			return fmt.Errorf("update state: %w", err)
		}
		return nil
	}
	if err := runPlanDropSteps(removeFiles, forget); err != nil {
		return fmt.Errorf("plan drop: %s: %w", target.id, err)
	}
	_, err := fmt.Fprintf(out, "dropped %s\n", target.id)
	return err
}

func resolvePlanDropTargets(draft *PlanDraft, itemIDs []string) ([]planDropTarget, error) {
	var targets []planDropTarget
	seen := map[string]bool{}

	if len(itemIDs) > 0 {
		for _, id := range planUnique(itemIDs) {
			if strings.HasPrefix(id, planReferenceIDPrefix) {
				return nil, fmt.Errorf("plan drop: %s is a reference item; drop never removes a published reference document, so delete the item file yourself", id)
			}
			items := draft.Item(id)
			if len(items) > 1 {
				return nil, fmt.Errorf("plan drop: %s is defined by more than one file", id)
			}
			rec, hasRec := draft.State.Pushes[id]
			if len(items) == 0 {
				if !hasRec || rec.Phase != PlanPushDropping {
					return nil, fmt.Errorf("plan drop: %s is not in the draft", id)
				}
				targets = append(targets, planDropTarget{
					id:        id,
					item:      inferredDropItem(id, rec),
					record:    rec,
					hasRecord: true,
				})
				seen[id] = true
				continue
			}
			targets = append(targets, planDropTarget{
				id:        id,
				item:      items[0],
				hasItem:   true,
				record:    rec,
				hasRecord: hasRec,
			})
			seen[id] = true
		}
		return targets, nil
	}

	for _, item := range draft.Items {
		if seen[item.ID] {
			continue
		}
		rec, hasRec := draft.State.Pushes[item.ID]
		targets = append(targets, planDropTarget{
			id:        item.ID,
			item:      item,
			hasItem:   true,
			record:    rec,
			hasRecord: hasRec,
		})
		seen[item.ID] = true
	}
	var extraIDs []string
	for id, rec := range draft.State.Pushes {
		if !seen[id] && rec.Phase == PlanPushDropping {
			extraIDs = append(extraIDs, id)
		}
	}
	sort.Strings(extraIDs)
	for _, id := range extraIDs {
		rec := draft.State.Pushes[id]
		targets = append(targets, planDropTarget{
			id:        id,
			item:      inferredDropItem(id, rec),
			record:    rec,
			hasRecord: true,
		})
	}
	return targets, nil
}

func inferredDropItem(id string, rec PlanPushRecord) PlanItem {
	switch {
	case strings.HasPrefix(id, planDecisionIDPrefix) || strings.HasPrefix(rec.ServerID, "DEC-"):
		return PlanItem{ID: id, Kind: PlanKindDecision, Layer: PlanLayerDecisions}
	case strings.HasPrefix(id, planTaskIDPrefix):
		return PlanItem{ID: id, Kind: PlanKindTask, Layer: PlanLayerTasks}
	case strings.HasPrefix(id, "req-") || strings.HasPrefix(rec.ServerID, "req-"):
		return PlanItem{ID: id, Kind: PlanKindRequirement, Layer: PlanLayerRequirements}
	default:
		return PlanItem{ID: id, Kind: PlanKindSystemDesign, Layer: PlanLayerSystemDesigns}
	}
}

func collectDraftOwnedVersions(rec PlanPushRecord) []int {
	seen := map[int]bool{}
	var versions []int
	for _, v := range rec.PendingVersions {
		if v > 0 && !seen[v] {
			seen[v] = true
			versions = append(versions, v)
		}
	}
	if rec.Version > 0 && !seen[rec.Version] {
		versions = append(versions, rec.Version)
	}
	sort.Ints(versions)
	return versions
}

// precheckPlanDropTarget refuses a target that drop cannot dismiss, and fills
// in the versions that the dismissal pass handles.
func precheckPlanDropTarget(ctx context.Context, api *planAPI, target *planDropTarget) error {
	if !target.hasRecord {
		return nil
	}
	rec := target.record
	if rec.Phase == PlanPushIntent {
		return fmt.Errorf("%s: push recorded intent without a server result; rerun `conveyor plan push` before dropping", target.id)
	}
	if strings.TrimSpace(rec.ServerID) == "" {
		return fmt.Errorf("%s: push record is incomplete: it has no server ID", target.id)
	}
	switch target.item.Kind {
	case PlanKindTask:
		return fmt.Errorf("%s: task %s is already created on the server and cannot be dropped", target.id, rec.ServerID)
	case PlanKindDecision:
		target.versions = []int{planDropDecisionVersion}
	default:
		target.versions = collectDraftOwnedVersions(rec)
		if len(target.versions) == 0 {
			return fmt.Errorf("%s: push record is incomplete: %s has no positive version", target.id, planDropLabel(*target, 0))
		}
	}
	for _, version := range target.versions {
		if _, err := readPlanDropOutcome(ctx, api, *target, version); err != nil {
			return fmt.Errorf("%s: %w", target.id, err)
		}
	}
	return nil
}

// dismissPlanDropTarget dismisses each proposal that the draft pushed, by its
// exact version (req-local-planning AC-3.16).
func dismissPlanDropTarget(ctx context.Context, api *planAPI, target planDropTarget) error {
	for _, version := range target.versions {
		if err := dismissPlanDropProposal(ctx, api, target, version); err != nil {
			return err
		}
	}
	return nil
}

// dismissPlanDropProposal returns nil only when a read shows the proposal
// closed. The dismissal's own answer never proves that: a lost answer, a 5xx,
// or a conflict can hide either outcome, so the read decides. A definite
// refusal stays an error whatever the read shows.
func dismissPlanDropProposal(ctx context.Context, api *planAPI, target planDropTarget, version int) error {
	label := planDropLabel(target, version)
	outcome, err := readPlanDropOutcome(ctx, api, target, version)
	if err != nil || outcome == planDropDone {
		return err
	}
	dismissErr := postPlanDropDismissal(ctx, api, target, version)
	answer := ""
	if dismissErr != nil {
		answer = fmt.Sprintf(" (the dismissal failed: %v)", dismissErr)
	}
	outcome, err = readPlanDropOutcome(ctx, api, target, version)
	if err != nil {
		return fmt.Errorf("%w%s", err, answer)
	}
	if status := planAPIStatus(dismissErr); status != 0 && status != http.StatusConflict && status < http.StatusInternalServerError {
		return fmt.Errorf("dismiss %s: %w", label, dismissErr)
	}
	if outcome != planDropDone {
		return fmt.Errorf("%s is still pending after the dismissal%s", label, answer)
	}
	return nil
}

func postPlanDropDismissal(ctx context.Context, api *planAPI, target planDropTarget, version int) error {
	switch target.item.Kind {
	case PlanKindDecision:
		return api.dismissDecision(ctx, target.record.ServerID)
	case PlanKindRequirement:
		return api.dismissRequirementVersion(ctx, target.record.ServerID, version)
	default:
		return api.dismissSystemDesignVersion(ctx, target.record.ServerID, version)
	}
}

// planDropOutcome is what one read shows about a proposal that the draft
// pushed. Every other observation is an error, so drop keeps the draft.
type planDropOutcome int

const (
	// planDropPending is an open proposal that drop must dismiss.
	planDropPending planDropOutcome = iota + 1
	// planDropDone is a dismissed proposal, or one that a newer confirmed
	// version retired.
	planDropDone
)

// planDropDecisionVersion stands for a decision, which has no versions.
const planDropDecisionVersion = 0

func planDropLabel(target planDropTarget, version int) string {
	label := strings.ReplaceAll(string(target.item.Kind), "_", " ") + " " + target.record.ServerID
	if version > 0 {
		label += fmt.Sprintf(" v%d", version)
	}
	return label
}

// planDropRecord is the factory's record of one pushed document or decision.
type planDropRecord struct {
	id       string
	status   core.DecisionStatus // decisions only
	current  int
	versions map[int]planDropVersion
}

// planDropVersion is the part of a requirement or design version that shows
// its outcome. retiredBy names the newer version that retired a requirement
// version, and is 0 for a dismissal and for every design version.
type planDropVersion struct {
	documentID string
	number     int
	confirmed  bool
	closed     bool
	retiredBy  int
}

// readPlanDropOutcome reads one proposal and reports whether it is pending or
// done. A missing record, a missing version, a confirmed proposal, and any
// state that Conveyor does not write are errors.
func readPlanDropOutcome(ctx context.Context, api *planAPI, target planDropTarget, version int) (planDropOutcome, error) {
	serverID, label := target.record.ServerID, planDropLabel(target, version)
	record, found, err := readPlanDropRecord(ctx, api, target)
	if err != nil {
		return 0, fmt.Errorf("read %s: %w", label, err)
	}
	if !found {
		return 0, fmt.Errorf("%s is missing from the factory", label)
	}
	if record.id != serverID {
		return 0, fmt.Errorf("read %s: the factory answered with %q", label, record.id)
	}
	if target.item.Kind == PlanKindDecision {
		switch record.status {
		case core.DecisionProposed:
			return planDropPending, nil
		case core.DecisionDismissed:
			return planDropDone, nil
		case core.DecisionConfirmed, core.DecisionSuperseded:
			return 0, fmt.Errorf("%s is already %s and cannot be dropped", label, record.status)
		}
		return 0, fmt.Errorf("%s has the unknown status %q", label, record.status)
	}
	row, ok := record.versions[version]
	if !ok {
		return 0, fmt.Errorf("%s is missing from the factory", label)
	}
	if row.confirmed {
		return 0, fmt.Errorf("%s is already confirmed and cannot be dropped", label)
	}
	// Age alone never proves an outcome: only the version's own mark does, and
	// a retirement must name a newer version that is confirmed.
	retirer := record.versions[row.retiredBy]
	switch {
	case row.closed && row.retiredBy == 0:
		return planDropDone, nil
	case row.closed && row.retiredBy > version && retirer.confirmed && record.current >= row.retiredBy:
		return planDropDone, nil
	case !row.closed && row.retiredBy == 0 && version > record.current:
		return planDropPending, nil
	}
	return 0, fmt.Errorf("%s is neither pending nor dismissed (current version %d, retired by version %d)", label, record.current, row.retiredBy)
}

// readPlanDropRecord reads a decision, or a document and its version list.
func readPlanDropRecord(ctx context.Context, api *planAPI, target planDropTarget) (planDropRecord, bool, error) {
	serverID := target.record.ServerID
	var record planDropRecord
	var rows []planDropVersion
	switch target.item.Kind {
	case PlanKindDecision:
		decision, found, err := api.decision(ctx, serverID)
		record.id, record.status = decision.ID, decision.Status
		return record, found, err
	case PlanKindRequirement:
		requirement, found, err := api.requirement(ctx, serverID)
		if err != nil || !found {
			return record, found, err
		}
		record.id, record.current = requirement.ID, requirement.CurrentVersion
		versions, err := api.requirementVersions(ctx, serverID)
		if err != nil {
			return record, true, err
		}
		for _, v := range versions {
			rows = append(rows, planDropVersion{documentID: v.RequirementID, number: v.Version, confirmed: v.Confirmed, closed: v.Retired, retiredBy: v.RetiredByVersion})
		}
	case PlanKindSystemDesign:
		design, found, err := api.systemDesign(ctx, serverID)
		if err != nil || !found {
			return record, found, err
		}
		record.id, record.current = design.ID, design.CurrentVersion
		versions, err := api.systemDesignVersions(ctx, serverID)
		if err != nil {
			return record, true, err
		}
		for _, v := range versions {
			rows = append(rows, planDropVersion{documentID: v.DocumentID, number: v.Version, confirmed: v.Confirmed, closed: v.Dismissed})
		}
	default:
		return record, false, fmt.Errorf("a %q item has no proposal", target.item.Kind)
	}
	versions, err := indexPlanDropVersions(serverID, rows)
	record.versions = versions
	return record, true, err
}

// indexPlanDropVersions refuses a version list that holds a row of another
// document or one version twice. Such a list proves no outcome: a foreign row
// can pose as a confirmed successor, and the order of repeated rows would
// choose between them.
func indexPlanDropVersions(documentID string, rows []planDropVersion) (map[int]planDropVersion, error) {
	versions := map[int]planDropVersion{}
	for _, row := range rows {
		if row.documentID != documentID {
			return nil, fmt.Errorf("the factory answered with a version of %q", row.documentID)
		}
		if _, repeated := versions[row.number]; repeated {
			return nil, fmt.Errorf("the factory answered with version %d more than once", row.number)
		}
		versions[row.number] = row
	}
	return versions, nil
}

func removePlanDropFiles(root string, target planDropTarget) error {
	if !target.hasItem {
		return nil
	}
	item := target.item
	paths := []string{filepath.Join(root, filepath.FromSlash(item.Path))}
	switch item.Kind {
	case PlanKindRequirement, PlanKindSystemDesign:
		paths = append(paths, filepath.Join(root, item.Layer, item.Name+planBaseSuffix))
	case PlanKindTask:
		paths = append(paths, filepath.Join(root, item.Layer, item.Name+planPlanSuffix))
	}
	for _, p := range paths {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove %s: %w", p, err)
		}
	}
	return nil
}
