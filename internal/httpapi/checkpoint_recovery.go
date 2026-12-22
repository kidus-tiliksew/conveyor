package httpapi

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// workOrderActivityView adds task-detail-only checkpoint presentation data to
// the durable work-order shape. The embedded order remains the REST contract;
// only its checkpoint field is replaced by the enriched read model below
// (req-260820-394cac REQ-2/AC-2.2, AC-2.3; component-http-api).
type workOrderActivityView struct {
	core.WorkOrder
	Checkpoint *checkpointActivityView `json:"checkpoint,omitempty"`
	// auditAvailable marks an order read without its pin bodies that holds
	// one; projectWorkOrderViews then marks it as it marks a stripped body.
	auditAvailable bool
}

func (view workOrderActivityView) MarshalJSON() ([]byte, error) {
	// encoding/json otherwise promotes the embedded durable checkpoint field.
	// Replace that one key after serializing the unchanged work-order contract.
	data, err := json.Marshal(view.WorkOrder)
	if err != nil {
		return nil, err
	}
	fields := map[string]json.RawMessage{}
	if err = json.Unmarshal(data, &fields); err != nil {
		return nil, err
	}
	if view.Checkpoint == nil {
		delete(fields, "checkpoint")
	} else if fields["checkpoint"], err = json.Marshal(view.Checkpoint); err != nil {
		return nil, err
	}
	return json.Marshal(fields)
}

type checkpointActivityView struct {
	DecisionRequest string                           `json:"decision_request,omitempty"`
	Class           string                           `json:"class,omitempty"`
	Citations       []checkpointCitationActivityView `json:"citations,omitempty"`
	// SuggestedDirection is the recovery direction the order clock would
	// record, present only once every citation has a confirmed answer and no
	// cited item has a pending proposal (component-work-orders rule 9;
	// DEC-199).
	SuggestedDirection string `json:"suggested_direction,omitempty"`
	// Verification is the verify-checkpoint context reference of
	// component-verification-service; it never confers review admission.
	Verification *core.WorkOrderVerificationCheckpoint `json:"verification,omitempty"`
}

// checkpointCitationActivityView is one enriched citation. A decision has no
// versions: its citation carries ConfirmedSuccessorID in place of the two
// version fields (DEC-199).
type checkpointCitationActivityView struct {
	DocumentID              string                   `json:"document_id"`
	DocumentKind            string                   `json:"document_kind"`
	DocumentTitle           string                   `json:"document_title"`
	CitedVersion            int                      `json:"cited_version"`
	StatementOrSectionID    string                   `json:"statement_or_section_id,omitempty"`
	CurrentConfirmedVersion int                      `json:"current_confirmed_version"`
	ConfirmedSuccessorID    string                   `json:"confirmed_successor_id,omitempty"`
	NewerConfirmed          bool                     `json:"newer_confirmed"`
	PendingProposals        []checkpointProposalView `json:"pending_proposals"`
}

func (view checkpointCitationActivityView) MarshalJSON() ([]byte, error) {
	if view.DocumentKind != "decision" {
		type document checkpointCitationActivityView
		return json.Marshal(document(view))
	}
	return json.Marshal(struct {
		DocumentID           string                   `json:"document_id"`
		DocumentKind         string                   `json:"document_kind"`
		DocumentTitle        string                   `json:"document_title"`
		StatementOrSectionID string                   `json:"statement_or_section_id,omitempty"`
		ConfirmedSuccessorID string                   `json:"confirmed_successor_id,omitempty"`
		NewerConfirmed       bool                     `json:"newer_confirmed"`
		PendingProposals     []checkpointProposalView `json:"pending_proposals"`
	}{view.DocumentID, view.DocumentKind, view.DocumentTitle, view.StatementOrSectionID, view.ConfirmedSuccessorID, view.NewerConfirmed, view.PendingProposals})
}

// checkpointProposalView is one pending proposal on a cited item. A decision
// proposal also names the decision it would replace and whether the confirm
// route can still accept it, with the reason when it cannot.
type checkpointProposalView struct {
	core.PendingProposal
	Supersedes            string `json:"supersedes,omitempty"`
	CanConfirm            *bool  `json:"can_confirm,omitempty"`
	ConfirmWithheldReason string `json:"confirm_withheld_reason,omitempty"`
}

// checkpointWorkOrderViews enriches every order's checkpoint citations with
// one ListDocumentMetadata read and one ListCitedDecisions read
// (component-http-api, Request-scoped detail reads). The task detail shares
// both reads with its context and next action instead.
func (s *Server) checkpointWorkOrderViews(ctx context.Context, orders []core.WorkOrder, proposals []core.PendingProposal) ([]workOrderActivityView, error) {
	metadata := store.NewDocumentMetadataSet()
	if ids := taskDetailDocumentIDs(nil, nil, orders); len(ids) > 0 {
		var err error
		if metadata, err = s.Store.ListDocumentMetadata(ctx, ids); err != nil {
			return nil, err
		}
	}
	decisions, err := s.citedDecisions(ctx, orders)
	if err != nil {
		return nil, err
	}
	return checkpointViewsFromMetadata(orders, proposals, metadata, decisions)
}

// checkpointViewsFromMetadata enriches checkpoint citations from one metadata
// set and one cited-decision set: a citation resolves to the decision its ID
// names, else to the requirement row when one exists and otherwise to the
// System Design row, and a citation with none fails the read.
func checkpointViewsFromMetadata(orders []core.WorkOrder, proposals []core.PendingProposal, metadata store.DocumentMetadataSet, decisions map[string]core.Decision) ([]workOrderActivityView, error) {
	views := make([]workOrderActivityView, 0, len(orders))
	for _, order := range orders {
		view := workOrderActivityView{WorkOrder: order}
		if order.Checkpoint == nil {
			views = append(views, view)
			continue
		}
		checkpoint := &checkpointActivityView{
			DecisionRequest: order.Checkpoint.DecisionRequest,
			Class:           order.Checkpoint.Class,
			Verification:    order.Checkpoint.Verification,
		}
		if len(order.Checkpoint.Citations) > 0 {
			checkpoint.Citations = make([]checkpointCitationActivityView, 0, len(order.Checkpoint.Citations))
		}
		facts := nextaction.CitedAuthorityFacts{Documents: map[string]nextaction.CitedDocument{}, Decisions: decisions}
		for _, citation := range order.Checkpoint.Citations {
			if core.IsDecisionID(citation.DocumentID) {
				if _, ok := decisions[citation.DocumentID]; !ok {
					return nil, fmt.Errorf("enrich checkpoint citation %s: no decision", citation.DocumentID)
				}
				checkpoint.Citations = append(checkpoint.Citations, checkpointCitationActivityView{DocumentID: citation.DocumentID, DocumentKind: "decision", StatementOrSectionID: citation.StatementOrSectionID, PendingProposals: []checkpointProposalView{}})
				continue
			}
			enriched := checkpointCitationActivityView{
				DocumentID:           citation.DocumentID,
				CitedVersion:         citation.CitedVersion,
				StatementOrSectionID: citation.StatementOrSectionID,
				PendingProposals:     []checkpointProposalView{},
			}
			if requirement, ok := metadata.Requirements[citation.DocumentID]; ok {
				enriched.DocumentKind, enriched.DocumentTitle, enriched.CurrentConfirmedVersion = "requirement", requirement.Title, requirement.CurrentVersion
			} else if design, ok := metadata.Designs[citation.DocumentID]; ok {
				enriched.DocumentKind, enriched.DocumentTitle, enriched.CurrentConfirmedVersion = "system_design", design.Title, design.CurrentVersion
			} else {
				return nil, fmt.Errorf("enrich checkpoint citation %s: no requirement or system design", citation.DocumentID)
			}
			enriched.NewerConfirmed = enriched.CurrentConfirmedVersion > enriched.CitedVersion
			for _, proposal := range proposals {
				if proposal.ID == citation.DocumentID && proposal.Tier == enriched.DocumentKind {
					enriched.PendingProposals = append(enriched.PendingProposals, checkpointProposalView{PendingProposal: proposal})
					facts.Pending = append(facts.Pending, nextaction.ProposalRef{Tier: proposal.Tier, ID: proposal.ID, Version: proposal.Version})
				}
			}
			facts.Documents[citation.DocumentID] = nextaction.CitedDocument{CurrentVersion: enriched.CurrentConfirmedVersion}
			checkpoint.Citations = append(checkpoint.Citations, enriched)
		}
		authority := nextaction.ResolveCitedAuthority(order.Checkpoint.Citations, facts)
		checkpoint.SuggestedDirection = authority.Direction
		for i, answer := range authority.Citations {
			if !answer.Decision {
				continue
			}
			citation := &checkpoint.Citations[i]
			citation.DocumentTitle, citation.ConfirmedSuccessorID, citation.NewerConfirmed = answer.Title, answer.Successor, answer.Newer
			for _, ref := range answer.Pending {
				citation.PendingProposals = append(citation.PendingProposals, decisionProposalView(ref, decisions[ref.ID]))
			}
		}
		view.Checkpoint = checkpoint
		views = append(views, view)
	}
	return views, nil
}

// decisionProposalView states a proposed replacement as the pending list
// does, with its title cut to one line and its confirm eligibility.
func decisionProposalView(ref nextaction.ProposalRef, decision core.Decision) checkpointProposalView {
	view := checkpointProposalView{
		PendingProposal: core.PendingProposal{ID: ref.ID, Title: core.DecisionSummary(decision.Statement), Tier: ref.Tier, OriginType: "operator", ProposedAt: decision.CreatedAt},
		Supersedes:      ref.Supersedes, CanConfirm: ref.CanConfirm, ConfirmWithheldReason: ref.ConfirmWithheldReason,
	}
	if decision.OriginTaskID != "" {
		view.OriginType, view.OriginID = "task", decision.OriginTaskID
	} else if decision.OriginSessionID != "" {
		view.OriginType, view.OriginID = "session", decision.OriginSessionID
	}
	return view
}
