package httpapi

import (
	"net/http"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

type pendingProposalItem struct {
	core.PendingProposal
	AgeSeconds int64 `json:"age_seconds"`
}

type attentionSummary struct {
	TaskCount            int `json:"task_count"`
	PendingProposalCount int `json:"pending_proposal_count"`
	OperatorDecisions    int `json:"operator_decisions"`
	Total                int `json:"total"`
}

type pendingProposalsResponse struct {
	Items     []pendingProposalItem `json:"items"`
	Attention attentionSummary      `json:"attention"`
}

func (s *Server) listPendingProposals(w http.ResponseWriter, r *http.Request) {
	page, ok := readListPage(w, r, defaultHistoryPageLimit)
	if !ok {
		return
	}
	// total counts every pending document proposal of the workspace, whatever
	// the page holds, so the attention counts below use it and never the page.
	proposals, total, err := s.Store.PendingProposalsProjectionPage(r.Context(), page.query())
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	now := time.Now().UTC()
	items := make([]pendingProposalItem, 0, len(proposals))
	for _, proposal := range proposals {
		age := now.Sub(proposal.ProposedAt)
		if age < 0 {
			age = 0
		}
		items = append(items, pendingProposalItem{PendingProposal: proposal, AgeSeconds: int64(age / time.Second)})
	}
	tasks, err := s.attentionCount(r.Context())
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	// Each report in the Inbox is one operator decision too. Its number is
	// read on every request and never cached, through the predicate the Inbox
	// lists them by (component-feedback-reports invariant 19;
	// req-operator-next-action AC-2.7; req-production-feedback AC-6.5).
	reports, err := s.inboxFeedbackReportCount(r.Context())
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	// Each pending document proposal is one operator decision alongside the
	// tasks the inbox lists among its decisions: it holds no task's work, so
	// no task row counts it. The sum equals the inbox's decisions total
	// (req-260810-23b69f AC-1.1, AC-4.2; req-operator-next-action AC-2.7;
	// component-next-action, One attention definition).
	decisions := tasks + total + reports
	page.writeHeaders(w, total)
	writeJSON(w, http.StatusOK, pendingProposalsResponse{Items: items, Attention: attentionSummary{TaskCount: tasks, PendingProposalCount: total, OperatorDecisions: decisions, Total: decisions}})
}
