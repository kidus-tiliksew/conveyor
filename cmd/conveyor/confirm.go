package main

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/spf13/cobra"
)

func confirmCmd() *cobra.Command {
	return confirmOrDismissCmd(true)
}

func dismissCmd() *cobra.Command {
	return confirmOrDismissCmd(false)
}

func confirmOrDismissCmd(confirm bool) *cobra.Command {
	verb := "dismiss"
	short := "Dismiss a pending proposal or planning bundle"
	if confirm {
		verb = "confirm"
		short = "Confirm a pending proposal or approve a planning bundle"
	}
	var draftDir string
	command := &cobra.Command{
		Use:   verb + " [--draft <draft-dir> | requirement <id> <version> | system-design <id> <version> | decision <id> | bundle <id>]",
		Short: short,
		Long: fmt.Sprintf("%s a pending requirement version, System Design version, decision, or planning bundle.\n"+
			"Uses the configured operator credential with no interactive prompt.\n"+
			"With --draft <draft-dir>, %s every posted item in the draft in layer order (requirements, decisions, system-designs) bound to its recorded (server_id, version, digest).",
			strings.ToUpper(verb[:1])+verb[1:], verb+"s"),
		RunE: func(cmd *cobra.Command, args []string) error {
			api := newPlanConfirmAPI()
			return runConfirmOrDismiss(cmd.Context(), confirm, draftDir, args, api, cmd.OutOrStdout())
		},
	}
	command.Flags().StringVar(&draftDir, "draft", "", "confirm or dismiss all posted items in a local planning draft")
	return command
}

func runConfirmOrDismiss(ctx context.Context, confirm bool, draftDir string, args []string, api *planAPI, out io.Writer) error {
	verb := "dismiss"
	if confirm {
		verb = "confirm"
	}
	if draftDir != "" {
		if len(args) > 0 {
			return fmt.Errorf("%s: --draft cannot be combined with positional arguments", verb)
		}
		return runDraftConfirmOrDismiss(ctx, confirm, draftDir, api, out)
	}
	if len(args) == 0 {
		return fmt.Errorf("%s: specify --draft <draft-dir> or a target (requirement <id> <version>, system-design <id> <version>, decision <id>, bundle <id>)", verb)
	}
	kind := args[0]
	switch kind {
	case "requirement":
		if len(args) != 3 {
			return fmt.Errorf("%s requirement: expected <id> <version>", verb)
		}
		version, err := parsePositiveVersion(args[2])
		if err != nil {
			return fmt.Errorf("%s requirement: %w", verb, err)
		}
		if confirm {
			if err := confirmDocumentVersion(ctx, api, PlanKindRequirement, args[1], version); err != nil {
				return err
			}
			_, err = fmt.Fprintf(out, "confirmed requirement %s v%d\n", args[1], version)
			return err
		}
		if err := api.dismissRequirementVersion(ctx, args[1], version); err != nil {
			return err
		}
		_, err = fmt.Fprintf(out, "dismissed requirement %s v%d\n", args[1], version)
		return err
	case "system-design":
		if len(args) != 3 {
			return fmt.Errorf("%s system-design: expected <id> <version>", verb)
		}
		version, err := parsePositiveVersion(args[2])
		if err != nil {
			return fmt.Errorf("%s system-design: %w", verb, err)
		}
		if confirm {
			if err := confirmDocumentVersion(ctx, api, PlanKindSystemDesign, args[1], version); err != nil {
				return err
			}
			_, err = fmt.Fprintf(out, "confirmed system-design %s v%d\n", args[1], version)
			return err
		}
		if err := api.dismissSystemDesignVersion(ctx, args[1], version); err != nil {
			return err
		}
		_, err = fmt.Fprintf(out, "dismissed system-design %s v%d\n", args[1], version)
		return err
	case "decision":
		if len(args) != 2 {
			return fmt.Errorf("%s decision: expected <id>", verb)
		}
		if confirm {
			if err := api.confirmDecision(ctx, args[1]); err != nil {
				return err
			}
			_, err := fmt.Fprintf(out, "confirmed decision %s\n", args[1])
			return err
		}
		if err := api.dismissDecision(ctx, args[1]); err != nil {
			return err
		}
		_, err := fmt.Fprintf(out, "dismissed decision %s\n", args[1])
		return err
	case "bundle":
		if len(args) != 2 {
			return fmt.Errorf("%s bundle: expected <id>", verb)
		}
		if confirm {
			if err := checkBundleMembersForConfirm(ctx, api, args[1]); err != nil {
				return err
			}
			if _, err := api.approvePlanningBundle(ctx, args[1]); err != nil {
				return err
			}
			_, err := fmt.Fprintf(out, "confirmed bundle %s\n", args[1])
			return err
		}
		if _, err := api.rejectPlanningBundle(ctx, args[1]); err != nil {
			return err
		}
		_, err := fmt.Fprintf(out, "dismissed bundle %s\n", args[1])
		return err
	default:
		return fmt.Errorf("%s: unknown target %q (expected requirement, system-design, decision, or bundle)", verb, kind)
	}
}

func parsePositiveVersion(raw string) (int, error) {
	v, err := strconv.Atoi(raw)
	if err != nil || v < 1 {
		return 0, fmt.Errorf("version must be a positive integer, got %q", raw)
	}
	return v, nil
}

// confirmDocumentVersion reads CurrentVersion for a requirement or System Design
// and confirms the target version with If-Match: <current_version>.
func confirmDocumentVersion(ctx context.Context, api *planAPI, kind PlanItemKind, id string, version int) error {
	switch kind {
	case PlanKindRequirement:
		req, found, err := api.requirement(ctx, id)
		if err != nil {
			return fmt.Errorf("read requirement %s: %w", id, err)
		}
		if !found {
			return fmt.Errorf("requirement %s was not found", id)
		}
		return api.confirmRequirementVersion(ctx, id, version, req.CurrentVersion)
	case PlanKindSystemDesign:
		design, found, err := api.systemDesign(ctx, id)
		if err != nil {
			return fmt.Errorf("read system design %s: %w", id, err)
		}
		if !found {
			return fmt.Errorf("system design %s was not found", id)
		}
		return api.confirmSystemDesignVersion(ctx, id, version, design.CurrentVersion)
	default:
		return fmt.Errorf("unsupported document kind %q", kind)
	}
}

// checkBundleMembersForConfirm fetches GET /v1/planning-bundles/{id} and
// verifies none of its member documents were dismissed before approving.
func checkBundleMembersForConfirm(ctx context.Context, api *planAPI, bundleID string) error {
	bundle, found, err := api.planningBundle(ctx, bundleID)
	if err != nil {
		return fmt.Errorf("read bundle %s: %w", bundleID, err)
	}
	if !found {
		return fmt.Errorf("bundle %s was not found", bundleID)
	}
	for _, member := range bundle.Documents {
		switch member.Kind {
		case core.PlanningBundleRequirement:
			req, reqFound, err := api.requirement(ctx, member.ID)
			if err != nil {
				return fmt.Errorf("read bundle %s member requirement %s: %w", bundleID, member.ID, err)
			}
			if !reqFound {
				return fmt.Errorf("bundle %s refuses confirm: member requirement %s was not found", bundleID, member.ID)
			}
			versions, err := api.requirementVersions(ctx, member.ID)
			if err != nil {
				return fmt.Errorf("read bundle %s member requirement %s versions: %w", bundleID, member.ID, err)
			}
			for _, v := range versions {
				if v.Version != member.Version {
					continue
				}
				if !v.Confirmed && (v.Retired || req.CurrentVersion > v.Version) {
					return fmt.Errorf("bundle %s refuses confirm: member requirement %s v%d was dismissed", bundleID, member.ID, member.Version)
				}
			}
		case core.PlanningBundleSystemDesign:
			design, designFound, err := api.systemDesign(ctx, member.ID)
			if err != nil {
				return fmt.Errorf("read bundle %s member system design %s: %w", bundleID, member.ID, err)
			}
			if !designFound {
				return fmt.Errorf("bundle %s refuses confirm: member system design %s was not found", bundleID, member.ID)
			}
			versions, err := api.systemDesignVersions(ctx, member.ID)
			if err != nil {
				return fmt.Errorf("read bundle %s member system design %s versions: %w", bundleID, member.ID, err)
			}
			for _, v := range versions {
				if v.Version != member.Version {
					continue
				}
				if !v.Confirmed && (v.Dismissed || design.CurrentVersion > v.Version) {
					return fmt.Errorf("bundle %s refuses confirm: member system design %s v%d was dismissed", bundleID, member.ID, member.Version)
				}
			}
		case core.PlanningBundleDecision:
			decision, decFound, err := api.decision(ctx, member.ID)
			if err != nil {
				return fmt.Errorf("read bundle %s member decision %s: %w", bundleID, member.ID, err)
			}
			if !decFound {
				return fmt.Errorf("bundle %s refuses confirm: member decision %s was not found", bundleID, member.ID)
			}
			if decision.Status == core.DecisionDismissed {
				return fmt.Errorf("bundle %s refuses confirm: member decision %s was dismissed", bundleID, member.ID)
			}
		}
	}
	return nil
}

type draftConfirmItem struct {
	item   PlanItem
	record PlanPushRecord
}

// draftParentDepths counts the parents that each target has among the targets.
// The factory confirms no child before its parent, so the smaller count goes
// first.
func draftParentDepths(targets []draftConfirmItem) map[string]int {
	parents := map[string]string{}
	for _, target := range targets {
		parents[target.item.ID] = ""
		if target.item.ParentID != nil {
			parents[target.item.ID] = *target.item.ParentID
		}
	}
	depths := map[string]int{}
	for id := range parents {
		// The count stops at the number of targets, so a cycle in an edited draft
		// ends too.
		for parent := parents[id]; depths[id] < len(targets); parent = parents[parent] {
			if _, drafted := parents[parent]; !drafted {
				break
			}
			depths[id]++
		}
	}
	return depths
}

func runDraftConfirmOrDismiss(ctx context.Context, confirm bool, draftDir string, api *planAPI, out io.Writer) error {
	verb := "dismiss"
	if confirm {
		verb = "confirm"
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

	var targets []draftConfirmItem
	for _, item := range draft.Items {
		if item.Kind == PlanKindTask {
			continue
		}
		record, ok := draft.State.Pushes[item.ID]
		if !ok || record.Phase != PlanPushPosted {
			continue
		}
		if record.ServerID == "" {
			return fmt.Errorf("%s --draft: %s push record is missing server_id", verb, item.ID)
		}
		if (item.Kind == PlanKindRequirement || item.Kind == PlanKindSystemDesign) && record.Version < 1 {
			return fmt.Errorf("%s --draft: %s push record is missing version", verb, item.ID)
		}
		digest, err := PlanItemDigest(item)
		if err != nil {
			return fmt.Errorf("%s --draft: %s: %w", verb, item.ID, err)
		}
		if digest != record.Digest {
			return fmt.Errorf("%s --draft: %s changed since push (draft digest %s != pushed digest %s)", verb, item.ID, digest, record.Digest)
		}
		targets = append(targets, draftConfirmItem{item: item, record: record})
	}
	if len(targets) == 0 {
		return fmt.Errorf("%s --draft: draft has no posted push records", verb)
	}

	depths := draftParentDepths(targets)
	sort.SliceStable(targets, func(i, j int) bool {
		ri, rj := planLayerRank(targets[i].item.Layer), planLayerRank(targets[j].item.Layer)
		if ri != rj {
			return ri < rj
		}
		if di, dj := depths[targets[i].item.ID], depths[targets[j].item.ID]; di != dj {
			return di < dj
		}
		return targets[i].item.ID < targets[j].item.ID
	})

	pusher := &planPusher{api: api, draft: draft, out: out}
	for _, target := range targets {
		item, record := target.item, target.record
		propState, err := pusher.proposalState(ctx, item, record)
		if err != nil {
			return fmt.Errorf("%s --draft: %s: %w", verb, item.ID, err)
		}
		if confirm {
			if propState.State == planProposalConfirmed {
				if _, err := fmt.Fprintf(out, "%s: %s already confirmed\n", item.ID, propState.Detail); err != nil {
					return err
				}
				continue
			}
			if propState.State != planProposalPending {
				return fmt.Errorf("%s --draft: %s (%s) is %s, not pending", verb, item.ID, propState.Detail, propState.State)
			}
			switch item.Kind {
			case PlanKindRequirement, PlanKindSystemDesign:
				if err := confirmDocumentVersion(ctx, api, item.Kind, record.ServerID, record.Version); err != nil {
					return fmt.Errorf("%s --draft: %s: %w", verb, item.ID, err)
				}
				if _, err := fmt.Fprintf(out, "confirmed %s (%s v%d)\n", item.ID, record.ServerID, record.Version); err != nil {
					return err
				}
			case PlanKindDecision:
				if err := api.confirmDecision(ctx, record.ServerID); err != nil {
					return fmt.Errorf("%s --draft: %s: %w", verb, item.ID, err)
				}
				if _, err := fmt.Fprintf(out, "confirmed %s (%s)\n", item.ID, record.ServerID); err != nil {
					return err
				}
			}
		} else {
			if propState.State == planProposalDismissed {
				if _, err := fmt.Fprintf(out, "%s: %s already dismissed\n", item.ID, propState.Detail); err != nil {
					return err
				}
				continue
			}
			if propState.State != planProposalPending {
				return fmt.Errorf("%s --draft: %s (%s) is %s, not pending", verb, item.ID, propState.Detail, propState.State)
			}
			switch item.Kind {
			case PlanKindRequirement:
				if err := api.dismissRequirementVersion(ctx, record.ServerID, record.Version); err != nil {
					return fmt.Errorf("%s --draft: %s: %w", verb, item.ID, err)
				}
				if _, err := fmt.Fprintf(out, "dismissed %s (%s v%d)\n", item.ID, record.ServerID, record.Version); err != nil {
					return err
				}
			case PlanKindSystemDesign:
				if err := api.dismissSystemDesignVersion(ctx, record.ServerID, record.Version); err != nil {
					return fmt.Errorf("%s --draft: %s: %w", verb, item.ID, err)
				}
				if _, err := fmt.Fprintf(out, "dismissed %s (%s v%d)\n", item.ID, record.ServerID, record.Version); err != nil {
					return err
				}
			case PlanKindDecision:
				if err := api.dismissDecision(ctx, record.ServerID); err != nil {
					return fmt.Errorf("%s --draft: %s: %w", verb, item.ID, err)
				}
				if _, err := fmt.Fprintf(out, "dismissed %s (%s)\n", item.ID, record.ServerID); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
