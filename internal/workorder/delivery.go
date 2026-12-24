package workorder

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/lineagecontext"
)

// Outbound is the view get_work_order delivers. The internal Context keeps the
// complete snapshot for validation; this copy names documents
// only in the role prompt and carries each list once. Served requirement
// statements stay in the role prompt, and the whole plan stays in
// approved_spec (req-design-delivery AC-1.1; req-260802-72fc68 AC-2.2; DEC-103).
func (c Context) Outbound() Context {
	c.GovernanceSnapshot = nil
	c.ServedRequirements = nil
	c.Order = core.OutboundWorkOrder(c.Order)
	c.Task.Context.Designs = nil
	c.ContextFreshness = core.OutboundContextFreshness(c.ContextFreshness)
	c.LineageContext = lineagecontext.Outbound(c.LineageContext)
	// The change text is delivered inline only while it fits the 32 KiB rule
	// the summary records, so a context built without a summary cannot inline
	// a larger diff either. The summary is never cut; Diff carries omitempty,
	// so the key is absent and a decoder reads an empty string
	// (component-work-orders invariant 27; DEC-157(2)).
	if len(c.Diff) > reviewDiffInlineLimit {
		c.Diff = ""
	}
	if c.ReviewComparison != nil {
		// The digest names the whole description and is computed from the
		// bytes before the cut, on every call, so the inline prefix and the
		// digest always agree (component-work-orders invariant 27;
		// DEC-157(4)).
		digest := sha256.Sum256([]byte(c.PullRequestDescription))
		c.PullRequestDescriptionSHA256 = hex.EncodeToString(digest[:])
		if len(c.PullRequestDescription) > reviewPRDescriptionInlineLimit {
			c.PullRequestDescription = core.TruncateUTF8Bytes(c.PullRequestDescription, reviewPRDescriptionInlineLimit)
			c.PullRequestDescriptionTruncated = true
		}
	}
	return c
}

const governanceReferencesUnavailable = "the document list could not be read; get_work_order delivers it"

// OrderDelivery is a claim or renewal response: the order without its pinned
// bodies and, at the response root, its one document list.
type OrderDelivery struct {
	core.WorkOrder
	GovernanceReferences      *core.GovernanceView
	GovernanceReferencesError string
}

// MarshalJSON keeps the order's own wire shape, which core.WorkOrder defines
// through its own marshaler, and adds the root fields.
func (d OrderDelivery) MarshalJSON() ([]byte, error) {
	payload, err := json.Marshal(core.OutboundWorkOrder(d.WorkOrder))
	if err != nil {
		return nil, err
	}
	if d.GovernanceReferences != nil {
		references, err := json.Marshal(d.GovernanceReferences)
		if err != nil {
			return nil, err
		}
		payload = core.AppendJSONObjectField(payload, fmt.Sprintf(`"governance_references":%s`, references))
	}
	if d.GovernanceReferencesError != "" {
		message, err := json.Marshal(d.GovernanceReferencesError)
		if err != nil {
			return nil, err
		}
		payload = core.AppendJSONObjectField(payload, fmt.Sprintf(`"governance_references_error":%s`, message))
	}
	return payload, nil
}

// FreshnessDelivery is a refresh_work_order_context response.
type FreshnessDelivery struct {
	core.ContextFreshness
	GovernanceReferences      *core.GovernanceView `json:"governance_references,omitempty"`
	GovernanceReferencesError string               `json:"governance_references_error,omitempty"`
}

// DeliverOrder builds the response of a claim, a renewal, or an
// acknowledgement. The lifecycle act has already succeeded, so a failed list
// read reports itself instead of failing the response and hiding a live claim
// from its session.
func (s *Service) DeliverOrder(ctx context.Context, order core.WorkOrder, mode DeliveryMode) OrderDelivery {
	view, err := s.deliveryView(ctx, order, mode)
	if err != nil {
		s.logf("work_order_governance_references work_order_id=%s error=%q", order.ID, err)
		return OrderDelivery{WorkOrder: order, GovernanceReferencesError: governanceReferencesUnavailable}
	}
	return OrderDelivery{WorkOrder: order, GovernanceReferences: view}
}

// DeliverFreshness builds the refresh response for the exact order the refresh
// authorized. The document list needs the order's stage, task, and attempt
// only, so the order is read without its snapshots.
func (s *Service) DeliverFreshness(ctx context.Context, id string, freshness core.ContextFreshness) FreshnessDelivery {
	delivery := FreshnessDelivery{ContextFreshness: core.OutboundContextFreshness(freshness)}
	order, err := s.Store.GetWorkOrderWithoutSnapshots(ctx, id)
	if err == nil {
		delivery.GovernanceReferences, err = s.deliveryView(ctx, order, deliverRefresh)
	}
	if err != nil {
		s.logf("work_order_governance_references work_order_id=%s error=%q", id, err)
		delivery.GovernanceReferencesError = governanceReferencesUnavailable
	}
	return delivery
}
