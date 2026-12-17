package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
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

	// Persist dropping intent for all targets with push records before remote calls.
	now := nowFn().UTC()
	stateChanged := false
	for _, target := range targets {
		if !target.hasRecord {
			continue
		}
		rec := target.record
		rec.Phase = PlanPushDropping
		if rec.DropIntentAt == nil {
			t := now
			rec.DropIntentAt = &t
		}
		draft.State.Pushes[target.id] = rec
		stateChanged = true
	}
	if stateChanged {
		if err := SavePlanState(draft.Root, draft.State); err != nil {
			return fmt.Errorf("plan drop: save dropping state: %w", err)
		}
	}

	// Dismiss remote proposals and only then remove local files and state.
	for _, target := range targets {
		if err := dismissPlanDropTarget(ctx, api, target); err != nil {
			return fmt.Errorf("plan drop: %s: %w", target.id, err)
		}
		if err := removePlanDropFiles(draft.Root, target); err != nil {
			return fmt.Errorf("plan drop: %s: %w", target.id, err)
		}
		delete(draft.State.Pushes, target.id)
		delete(draft.State.Approvals, target.id)
		if err := SavePlanState(draft.Root, draft.State); err != nil {
			return fmt.Errorf("plan drop: %s: update state: %w", target.id, err)
		}
		if _, err := fmt.Fprintf(out, "dropped %s\n", target.id); err != nil {
			return err
		}
	}
	return nil
}

func resolvePlanDropTargets(draft *PlanDraft, itemIDs []string) ([]planDropTarget, error) {
	var targets []planDropTarget
	seen := map[string]bool{}

	if len(itemIDs) > 0 {
		for _, id := range planUnique(itemIDs) {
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

func precheckPlanDropTarget(ctx context.Context, api *planAPI, target *planDropTarget) error {
	if !target.hasRecord {
		return nil
	}
	rec := target.record
	if rec.Phase == PlanPushIntent {
		return fmt.Errorf("%s: push recorded intent without a server result; rerun `conveyor plan push` before dropping", target.id)
	}
	if rec.ServerID == "" {
		return nil
	}
	switch target.item.Kind {
	case PlanKindTask:
		return fmt.Errorf("%s: task %s is already created on the server and cannot be dropped", target.id, rec.ServerID)
	case PlanKindDecision:
		decision, found, err := api.decision(ctx, rec.ServerID)
		if err != nil {
			return fmt.Errorf("%s: read decision %s: %w", target.id, rec.ServerID, err)
		}
		if !found {
			return nil
		}
		if decision.Status == core.DecisionConfirmed || decision.Status == core.DecisionSuperseded {
			return fmt.Errorf("%s: decision %s is already %s and cannot be dropped", target.id, rec.ServerID, decision.Status)
		}
		return nil
	case PlanKindRequirement:
		target.versions = collectDraftOwnedVersions(rec)
		if len(target.versions) == 0 {
			return nil
		}
		_, found, err := api.requirement(ctx, rec.ServerID)
		if err != nil {
			return fmt.Errorf("%s: read requirement %s: %w", target.id, rec.ServerID, err)
		}
		if !found {
			return nil
		}
		versions, err := api.requirementVersions(ctx, rec.ServerID)
		if err != nil {
			return fmt.Errorf("%s: read requirement %s versions: %w", target.id, rec.ServerID, err)
		}
		byVer := map[int]core.RequirementVersion{}
		for _, v := range versions {
			byVer[v.Version] = v
		}
		for _, vNum := range target.versions {
			v, ok := byVer[vNum]
			if !ok {
				continue
			}
			if v.Confirmed {
				return fmt.Errorf("%s: requirement %s v%d is already confirmed and cannot be dropped", target.id, rec.ServerID, vNum)
			}
		}
		return nil
	case PlanKindSystemDesign:
		target.versions = collectDraftOwnedVersions(rec)
		if len(target.versions) == 0 {
			return nil
		}
		_, found, err := api.systemDesign(ctx, rec.ServerID)
		if err != nil {
			return fmt.Errorf("%s: read system design %s: %w", target.id, rec.ServerID, err)
		}
		if !found {
			return nil
		}
		versions, err := api.systemDesignVersions(ctx, rec.ServerID)
		if err != nil {
			return fmt.Errorf("%s: read system design %s versions: %w", target.id, rec.ServerID, err)
		}
		byVer := map[int]core.SystemDesignVersion{}
		for _, v := range versions {
			byVer[v.Version] = v
		}
		for _, vNum := range target.versions {
			v, ok := byVer[vNum]
			if !ok {
				continue
			}
			if v.Confirmed {
				return fmt.Errorf("%s: system design %s v%d is already confirmed and cannot be dropped", target.id, rec.ServerID, vNum)
			}
		}
		return nil
	}
	return nil
}

func dismissPlanDropTarget(ctx context.Context, api *planAPI, target planDropTarget) error {
	if !target.hasRecord || target.record.ServerID == "" {
		return nil
	}
	rec := target.record
	switch target.item.Kind {
	case PlanKindTask:
		return nil
	case PlanKindDecision:
		decision, found, err := api.decision(ctx, rec.ServerID)
		if err != nil {
			return fmt.Errorf("read decision %s: %w", rec.ServerID, err)
		}
		if !found || decision.Status == core.DecisionDismissed {
			return nil
		}
		if err := api.dismissDecision(ctx, rec.ServerID); err != nil && !isAlreadyDismissedOrSuperseded(err) {
			return err
		}
		return nil
	case PlanKindRequirement:
		req, found, err := api.requirement(ctx, rec.ServerID)
		if err != nil {
			return fmt.Errorf("read requirement %s: %w", rec.ServerID, err)
		}
		if !found {
			return nil
		}
		versions, err := api.requirementVersions(ctx, rec.ServerID)
		if err != nil {
			return fmt.Errorf("read requirement %s versions: %w", rec.ServerID, err)
		}
		byVer := map[int]core.RequirementVersion{}
		for _, v := range versions {
			byVer[v.Version] = v
		}
		for _, vNum := range target.versions {
			v, ok := byVer[vNum]
			if !ok || v.Retired || req.CurrentVersion > vNum {
				continue
			}
			if err := api.dismissRequirementVersion(ctx, rec.ServerID, vNum); err != nil && !isAlreadyDismissedOrSuperseded(err) {
				return err
			}
		}
		return nil
	case PlanKindSystemDesign:
		design, found, err := api.systemDesign(ctx, rec.ServerID)
		if err != nil {
			return fmt.Errorf("read system design %s: %w", rec.ServerID, err)
		}
		if !found {
			return nil
		}
		versions, err := api.systemDesignVersions(ctx, rec.ServerID)
		if err != nil {
			return fmt.Errorf("read system design %s versions: %w", rec.ServerID, err)
		}
		byVer := map[int]core.SystemDesignVersion{}
		for _, v := range versions {
			byVer[v.Version] = v
		}
		for _, vNum := range target.versions {
			v, ok := byVer[vNum]
			if !ok || v.Dismissed || design.CurrentVersion > vNum {
				continue
			}
			if err := api.dismissSystemDesignVersion(ctx, rec.ServerID, vNum); err != nil && !isAlreadyDismissedOrSuperseded(err) {
				return err
			}
		}
		return nil
	}
	return nil
}

func isAlreadyDismissedOrSuperseded(err error) bool {
	if planAPIStatus(err) != http.StatusConflict {
		return false
	}
	var apiErr *planAPIError
	if !errors.As(err, &apiErr) {
		return false
	}
	msg := strings.ToLower(apiErr.Message)
	return strings.Contains(msg, "dismissed") || strings.Contains(msg, "retired") || strings.Contains(msg, "superseded")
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
