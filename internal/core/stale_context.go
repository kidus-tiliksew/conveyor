package core

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strings"
	"time"
)

// StaleContextPolicy says what a claim does when a task's saved versions no
// longer match the confirmed documents and decisions. Only a workspace sets
// it, and an absent setting means warn.
type StaleContextPolicy string

const (
	StaleContextWarn  StaleContextPolicy = "warn"
	StaleContextBlock StaleContextPolicy = "block"
)

// ParseStaleContextPolicy accepts only the two stored values.
func ParseStaleContextPolicy(value string) (StaleContextPolicy, bool) {
	switch StaleContextPolicy(strings.TrimSpace(value)) {
	case StaleContextWarn:
		return StaleContextWarn, true
	case StaleContextBlock:
		return StaleContextBlock, true
	}
	return "", false
}

// EffectiveStaleContextPolicy reads a stored value, and anything else as warn.
func EffectiveStaleContextPolicy(value string) StaleContextPolicy {
	if policy, ok := ParseStaleContextPolicy(value); ok {
		return policy
	}
	return StaleContextWarn
}

// StaleContextPolicySetting is the workspace's stored policy. A setting that
// nobody saved has an empty UpdatedBy and the warn policy.
type StaleContextPolicySetting struct {
	Policy    StaleContextPolicy `json:"policy"`
	UpdatedBy string             `json:"updated_by,omitempty"`
	UpdatedAt time.Time          `json:"updated_at,omitzero"`
}

// StaleContextKind names what a saved version points at.
type StaleContextKind string

const (
	StaleContextRequirement  StaleContextKind = "requirement"
	StaleContextSystemDesign StaleContextKind = "system_design"
	StaleContextDecision     StaleContextKind = "decision"
)

// ValidStaleContextKind reports one of the three kinds.
func ValidStaleContextKind(kind StaleContextKind) bool {
	return kind == StaleContextRequirement || kind == StaleContextSystemDesign || kind == StaleContextDecision
}

// Reasons a saved version no longer matches.
const (
	StaleContextReasonNewVersion = "new_version"
	StaleContextReasonRetired    = "retired"
	StaleContextReasonSuperseded = "superseded"
)

// StaleContextPin is one saved version of a task. A document pin keeps the
// confirmed version the task was written against and whether a person
// accepted its retirement. A decision pin keeps the decision that the task
// cites and the active decision the task accepted for it, which is the
// cited decision itself until a person accepts a successor.
//
// Sources name why a decision pin exists: the task text, the plan, an
// attached design, or the scope that the task's requirements and declared
// paths select. A pin lasts while any source holds it.
type StaleContextPin struct {
	Kind       StaleContextKind `json:"kind"`
	ID         string           `json:"id"`
	Version    int              `json:"version,omitempty"`
	Retired    bool             `json:"retired,omitempty"`
	ResolvedID string           `json:"resolved_id,omitempty"`
	Sources    []string         `json:"sources,omitempty"`
}

// Key names the pin's subject, which is unique within one task.
func (p StaleContextPin) Key() StaleContextPinKey {
	return StaleContextPinKey{Kind: p.Kind, ID: p.ID}
}

// Accepted is the decision that a decision pin accepted.
func (p StaleContextPin) Accepted() string {
	if p.ResolvedID != "" {
		return p.ResolvedID
	}
	return p.ID
}

// StaleContextPinKey is the subject of a pin.
type StaleContextPinKey struct {
	Kind StaleContextKind
	ID   string
}

// StaleDocumentState is the committed state of one requirement or System
// Design. Found is false when the workspace holds no such document.
type StaleDocumentState struct {
	Found          bool
	CurrentVersion int
	Retired        bool
}

// StaleDecisionState is the committed state of one decision.
type StaleDecisionState struct {
	Found        bool
	Status       DecisionStatus
	SupersededBy string
}

// StaleContextAuthority is the committed authority that the pins of some
// tasks point at. A backend reads it in one pass for every pin it compares.
type StaleContextAuthority struct {
	Requirements map[string]StaleDocumentState
	Designs      map[string]StaleDocumentState
	Decisions    map[string]StaleDecisionState
}

// ResolveStaleDecision follows recorded successors from id to the decision
// now in effect. Only a confirmed or activated successor marks a decision
// superseded, so a pending, rejected, or lapsed proposal never moves the
// answer. A loop or a missing successor stops at the last decision read.
func ResolveStaleDecision(id string, decisions map[string]StaleDecisionState) string {
	current := id
	seen := map[string]bool{}
	for !seen[current] {
		seen[current] = true
		state, ok := decisions[current]
		if !ok || state.Status != DecisionSuperseded || state.SupersededBy == "" {
			return current
		}
		if _, known := decisions[state.SupersededBy]; !known {
			return state.SupersededBy
		}
		current = state.SupersededBy
	}
	return current
}

// StaleContextChange is one saved version that no longer matches.
type StaleContextChange struct {
	Kind           StaleContextKind `json:"kind"`
	ID             string           `json:"id"`
	PinnedVersion  int              `json:"pinned_version,omitempty"`
	CurrentVersion int              `json:"current_version,omitempty"`
	Retired        bool             `json:"retired,omitempty"`
	SupersededBy   string           `json:"superseded_by,omitempty"`
	Reason         string           `json:"reason"`
}

// CompareStaleContext returns every pin that the committed authority has
// moved past, sorted by kind and ID. A document is changed when it has a
// newer confirmed version, or when it is retired and the pin did not accept
// that. A decision is changed when the decision in effect for it is no longer
// the one the pin accepted. A document the workspace no longer holds reads as
// retired.
func CompareStaleContext(pins []StaleContextPin, authority StaleContextAuthority) []StaleContextChange {
	changes := []StaleContextChange{}
	seen := map[StaleContextPinKey]bool{}
	for _, pin := range pins {
		if seen[pin.Key()] {
			continue
		}
		seen[pin.Key()] = true
		switch pin.Kind {
		case StaleContextRequirement, StaleContextSystemDesign:
			documents := authority.Requirements
			if pin.Kind == StaleContextSystemDesign {
				documents = authority.Designs
			}
			state := documents[pin.ID]
			retired := !state.Found || state.Retired
			change := StaleContextChange{Kind: pin.Kind, ID: pin.ID, PinnedVersion: pin.Version}
			if state.CurrentVersion > pin.Version {
				change.CurrentVersion = state.CurrentVersion
				change.Reason = StaleContextReasonNewVersion
			}
			if retired && !pin.Retired {
				change.Retired = true
				change.Reason = StaleContextReasonRetired
			}
			if change.Reason != "" {
				changes = append(changes, change)
			}
		case StaleContextDecision:
			accepted := pin.Accepted()
			current := ResolveStaleDecision(accepted, authority.Decisions)
			if current != accepted {
				changes = append(changes, StaleContextChange{Kind: pin.Kind, ID: pin.ID, SupersededBy: current, Reason: StaleContextReasonSuperseded})
			}
		}
	}
	sort.Slice(changes, func(i, j int) bool {
		if changes[i].Kind != changes[j].Kind {
			return changes[i].Kind < changes[j].Kind
		}
		return changes[i].ID < changes[j].ID
	})
	return changes
}

// AcknowledgeStaleContextPins moves every pin to the committed authority: a
// document to its current version and retirement, and a decision to the
// decision now in effect for it. The pin keeps the cited decision's ID, so a
// later successor of the accepted one is still found. A retired document keeps
// its pin and is neither revived nor removed.
func AcknowledgeStaleContextPins(pins []StaleContextPin, authority StaleContextAuthority) []StaleContextPin {
	out := make([]StaleContextPin, 0, len(pins))
	for _, pin := range pins {
		switch pin.Kind {
		case StaleContextRequirement, StaleContextSystemDesign:
			documents := authority.Requirements
			if pin.Kind == StaleContextSystemDesign {
				documents = authority.Designs
			}
			state := documents[pin.ID]
			if state.CurrentVersion > pin.Version {
				pin.Version = state.CurrentVersion
			}
			pin.Retired = !state.Found || state.Retired
		case StaleContextDecision:
			current := ResolveStaleDecision(pin.Accepted(), authority.Decisions)
			pin.ResolvedID = ""
			if current != pin.ID {
				pin.ResolvedID = current
			}
		}
		out = append(out, pin)
	}
	SortStaleContextPins(out)
	return out
}

// SortStaleContextPins orders pins by kind and ID.
func SortStaleContextPins(pins []StaleContextPin) {
	sort.Slice(pins, func(i, j int) bool {
		if pins[i].Kind != pins[j].Kind {
			return pins[i].Kind < pins[j].Kind
		}
		return pins[i].ID < pins[j].ID
	})
}

// StaleContext is the difference a task shows while it is stale. Revision
// names this exact difference, so an acknowledgement that names an older one
// is refused and newer changes stay visible.
type StaleContext struct {
	Revision string               `json:"revision"`
	Policy   StaleContextPolicy   `json:"policy"`
	Changes  []StaleContextChange `json:"changes"`
}

// NewStaleContext returns nil when nothing changed.
func NewStaleContext(changes []StaleContextChange, policy StaleContextPolicy) *StaleContext {
	if len(changes) == 0 {
		return nil
	}
	return &StaleContext{Revision: StaleContextRevision(changes), Policy: EffectiveStaleContextPolicy(string(policy)), Changes: append([]StaleContextChange(nil), changes...)}
}

// StaleContextRevision digests a sorted list of changes.
func StaleContextRevision(changes []StaleContextChange) string {
	raw, _ := json.Marshal(changes)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:16])
}

// StaleContextDeliveryStage reports the stages whose first claim ends stale
// detection: implementation, verification, and review. A plan or risk claim
// does not.
func StaleContextDeliveryStage(stage Stage) bool {
	return stage == StageImplement || stage == StageVerify || stage == StageReview
}

// StaleContextClaim is the difference that the first implementation,
// verification, or review claim saw under the warn policy. The claim keeps it,
// so its work order shows it after a later design repin or a restart.
type StaleContextClaim struct {
	WorkOrderID string               `json:"work_order_id"`
	AttemptID   string               `json:"attempt_id"`
	Stage       Stage                `json:"stage"`
	ClaimedAt   time.Time            `json:"claimed_at"`
	Revision    string               `json:"revision"`
	Policy      StaleContextPolicy   `json:"policy"`
	Changes     []StaleContextChange `json:"changes"`
}

// StaleContextAcknowledgement is the answer to a person clearing stale
// context. Changed is false when the task was not stale.
type StaleContextAcknowledgement struct {
	TaskID  string               `json:"task_id"`
	Changed bool                 `json:"changed"`
	Cleared []StaleContextChange `json:"cleared"`
	Before  []StaleContextPin    `json:"before"`
	After   []StaleContextPin    `json:"after"`
}

// StaleContextRefusal codes a refusal that this feature returns.
const (
	StaleContextRefusalCode         = "stale_context"
	StaleContextRevisionRefusalCode = "stale_context_revision_changed"
	StaleContextNotEligibleCode     = "stale_context_not_eligible"
)
