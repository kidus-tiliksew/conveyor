package core

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
)

// RiskOrderSubject names what one risk order rates: exactly one plan version,
// or one head with its base (component-work-orders invariant 62). A task has at
// most one risk order per subject.
type RiskOrderSubject struct {
	PlanVersion int    `json:"plan_version,omitempty"`
	HeadSHA     string `json:"head_sha,omitempty"`
	BaseSHA     string `json:"base_sha,omitempty"`
}

// Kind returns the subject's kind. An invalid subject returns the empty kind.
func (s RiskOrderSubject) Kind() riskpolicy.RiskSubjectKind {
	if s.Validate() != nil {
		return ""
	}
	if s.PlanVersion > 0 {
		return riskpolicy.RiskSubjectPlan
	}
	return riskpolicy.RiskSubjectHead
}

// Validate refuses a subject that names neither or both a plan version and a
// head, a head without its base, or a value that cannot form its key.
func (s RiskOrderSubject) Validate() error {
	head, base := strings.TrimSpace(s.HeadSHA), strings.TrimSpace(s.BaseSHA)
	switch {
	case s.PlanVersion < 0:
		return errors.New("risk order plan version must be positive")
	case s.PlanVersion > 0 && (head != "" || base != "" || s.HeadSHA != "" || s.BaseSHA != ""):
		return errors.New("risk order rates exactly one plan version or one head, not both")
	case s.PlanVersion > 0:
		return nil
	case head == "":
		return errors.New("risk order requires a plan version or a head")
	case base == "":
		return errors.New("risk order head requires its base")
	case head != s.HeadSHA || base != s.BaseSHA || strings.ContainsAny(s.HeadSHA+s.BaseSHA, "@:\x00 \t\r\n"):
		return errors.New("risk order head and base must be commit identifiers")
	}
	return nil
}

// Key is the subject's uniqueness key within a task: "plan:<version>" or
// "head:<head>@<base>".
func (s RiskOrderSubject) Key() string {
	if s.PlanVersion > 0 {
		return fmt.Sprintf("plan:%d", s.PlanVersion)
	}
	return "head:" + s.HeadSHA + "@" + s.BaseSHA
}

// RiskOrder is a risk-stage work order with what it rates. ChangedPaths and
// MatchedRules are copied at creation for a head and empty for a plan
// version. The order's completion reads them, never the completing call
// (component-work-orders invariants 64 and 65; req-risk-based-review AC-12.5).
type RiskOrder struct {
	Order        WorkOrder              `json:"order"`
	Subject      RiskOrderSubject       `json:"subject"`
	ChangedPaths []string               `json:"changed_paths"`
	MatchedRules []riskpolicy.RuleMatch `json:"matched_rules"`
	// Evidence holds the facts a head's submission or refresh recorded with
	// the order. It is nil for a plan subject and for an order created before
	// these facts were recorded.
	Evidence  *RiskOrderEvidence `json:"evidence,omitempty"`
	CreatedAt time.Time          `json:"created_at"`
}

// RiskOrderEvidence is what a head's submission or refresh recorded for its
// risk order. Each fact that can change later is copied here when the order is
// created, so a later read of the order shows what that submission brought.
//
//   - SelectionPins and Criteria are the governing requirement and design
//     versions and the acceptance criteria that verification would select
//     kits with.
//   - ChangedRequirements are the requirement version changes since the
//     previous head risk order.
//   - ChangedDecisions are the decisions that the submission recorded.
//   - Unavailable names each fact that could not be recorded. Its list is
//     then nil, which never means that nothing changed.
type RiskOrderEvidence struct {
	SelectionPins       []RiskEvidencePin        `json:"selection_pins"`
	Criteria            []RiskEvidencePin        `json:"criteria"`
	ChangedRequirements []RiskChangedRequirement `json:"changed_requirements"`
	ChangedDecisions    []RiskChangedDecision    `json:"changed_decisions"`
	Unavailable         []RiskFactDiagnostic     `json:"unavailable,omitempty"`
}

// RiskEvidencePin is one governing document version, or one acceptance
// criterion of a requirement version, in a kit selection.
type RiskEvidencePin struct {
	Kind                  string `json:"kind"`
	DocumentID            string `json:"document_id"`
	Version               int    `json:"version"`
	AcceptanceCriterionID string `json:"acceptance_criterion_id,omitempty"`
}

// The changes of a requirement that a head's risk order records.
const (
	RiskRequirementAdded          = "added"
	RiskRequirementRemoved        = "removed"
	RiskRequirementVersionChanged = "version_changed"
)

// RiskChangedRequirement is one requirement whose served version changed
// since the previous head risk order: added, removed, or moved to another
// version.
type RiskChangedRequirement struct {
	ID          string `json:"id"`
	Change      string `json:"change"`
	FromVersion int    `json:"from_version,omitempty"`
	ToVersion   int    `json:"to_version,omitempty"`
}

// RiskChangedDecision is one decision that the submission recorded. The store
// numbers a decision inside the submission, so the record names what was
// decided rather than its number.
type RiskChangedDecision struct {
	Kind      string `json:"kind,omitempty"`
	Summary   string `json:"summary,omitempty"`
	Statement string `json:"statement,omitempty"`
}

// RiskFactDiagnostic says why one risk fact could not be read or recorded.
type RiskFactDiagnostic struct {
	Fact    string `json:"fact"`
	Message string `json:"message"`
}

// Clone returns a deep copy of the evidence, or nil for nil.
func (e *RiskOrderEvidence) Clone() *RiskOrderEvidence {
	if e == nil {
		return nil
	}
	return &RiskOrderEvidence{
		SelectionPins:       slices.Clone(e.SelectionPins),
		Criteria:            slices.Clone(e.Criteria),
		ChangedRequirements: slices.Clone(e.ChangedRequirements),
		ChangedDecisions:    slices.Clone(e.ChangedDecisions),
		Unavailable:         slices.Clone(e.Unavailable),
	}
}

// Open reports whether the order is still queued or claimed, or waits in a
// recoverable state, so a later act may cancel it.
func (o RiskOrder) Open() bool {
	return o.Order.State != WorkOrderCompleted && o.Order.State != WorkOrderCancelled
}

// Clone returns a deep copy of the risk order's own lists.
func (o RiskOrder) Clone() RiskOrder {
	o.ChangedPaths = slices.Clone(o.ChangedPaths)
	if o.ChangedPaths == nil {
		o.ChangedPaths = []string{}
	}
	rules := make([]riskpolicy.RuleMatch, len(o.MatchedRules))
	for i, rule := range o.MatchedRules {
		rule.Paths = slices.Clone(rule.Paths)
		rules[i] = rule
	}
	o.MatchedRules = rules
	o.Evidence = o.Evidence.Clone()
	return o
}

// RiskOrderID is the work order and job ID of a task's n-th risk order.
func RiskOrderID(taskID string, n int) string { return fmt.Sprintf("%s-risk-%d", taskID, n) }
