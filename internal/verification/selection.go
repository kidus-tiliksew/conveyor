package verification

import (
	"fmt"
	"strings"
)

type Pin struct {
	Kind       string `json:"kind"`
	DocumentID string `json:"document_id"`
	Version    int    `json:"version"`
	// AcceptanceCriterionID is set only for PinAcceptanceCriterion. DocumentID
	// and Version then name the requirement version that holds the criterion.
	AcceptanceCriterionID string `json:"acceptance_criterion_id,omitempty"`
}

const (
	PinRequirement         = "requirement"
	PinSystemDesign        = "system_design"
	PinAcceptanceCriterion = "acceptance_criterion"
)

// pinIdentity is what a pin names, without its version.
type pinIdentity struct{ kind, document, criterion string }

func (p Pin) identity() pinIdentity {
	return pinIdentity{p.Kind, p.DocumentID, p.AcceptanceCriterionID}
}

// label names the pinned target in a selection message.
func (p Pin) label() string {
	if p.AcceptanceCriterionID == "" {
		return p.Kind + " " + p.DocumentID
	}
	return p.Kind + " " + p.DocumentID + " " + p.AcceptanceCriterionID
}

// SplitPins separates document pins from acceptance criterion pins.
func SplitPins(pins []Pin) (documents, criteria []Pin) {
	documents = []Pin{}
	for _, p := range pins {
		if p.Kind == PinAcceptanceCriterion {
			criteria = append(criteria, p)
		} else {
			documents = append(documents, p)
		}
	}
	return documents, criteria
}

// Selection reason codes (component-verification-kit-contract, Public surfaces).
const (
	// ReasonPinVersionMismatch excludes a kit whose pin names a newer version
	// than the authoritative one.
	ReasonPinVersionMismatch = "pin_version_mismatch"
	// ReasonPinNotAuthoritative excludes a kit whose pin names a document the
	// authoritative set lacks, or names it as another kind.
	ReasonPinNotAuthoritative = "pin_not_authoritative"
	// ReasonPinVersionDrift is a warning, not an exclusion: the kit pins an
	// older version than the authoritative one (DEC-111(1)).
	ReasonPinVersionDrift = "pin_version_drift"
)

type SelectionContext struct {
	// Pins must come from the authoritative snapshot. Pending/unconfirmed pins
	// are not members of this set; the evaluator never upgrades them to authority.
	Pins []Pin `json:"pins"`
	// Criteria lists each acceptance criterion that a governing requirement
	// version holds, at that version. It is separate from Pins, because a
	// governing requirement does not prove that a criterion is still in it.
	Criteria         []Pin  `json:"criteria,omitempty"`
	Stage            string `json:"stage"`
	ManifestRevision string `json:"manifest_revision"`
	SourceRevision   string `json:"source_revision,omitempty"`
}
type SelectionReason struct {
	Code    string `json:"code"`
	Path    string `json:"path,omitempty"`
	Pin     *Pin   `json:"pin,omitempty"`
	Message string `json:"message,omitempty"`
}

// Warning reports whether the reason is a warning that never excludes a kit.
// Only pin_version_drift is one (component-verification-kit-contract
// invariant 12; DEC-111(1)).
func (r SelectionReason) Warning() bool { return r.Code == ReasonPinVersionDrift }

type KitReceipt struct {
	KitID       string            `json:"kit_id"`
	Digest      string            `json:"digest"`
	Pins        []Pin             `json:"pins"`
	StageMatch  bool              `json:"stage_match"`
	Eligibility string            `json:"eligibility"`
	Reasons     []SelectionReason `json:"reasons"`
}
type SelectionReceipt struct {
	SchemaVersion    int    `json:"schema_version"`
	ManifestRevision string `json:"manifest_revision"`
	SourceRevision   string `json:"source_revision,omitempty"`
	ContextPins      []Pin  `json:"context_pins"`
	// ContextCriteria holds the governing criteria that a kit of this manifest
	// pins, so the runner can repeat the selection from the receipt alone. It is
	// omitted when no kit pins a governing criterion, which keeps the bytes of
	// every other receipt.
	ContextCriteria []Pin        `json:"context_criteria,omitempty"`
	Stage           string       `json:"stage"`
	Kits            []KitReceipt `json:"kits"`
	Diagnostics     []Diagnostic `json:"diagnostics"`
	// Fallback is present only when the manifest declares one
	// (component-verification-kit-contract "Receipt").
	Fallback *FallbackReceipt `json:"fallback,omitempty"`
}

func (r SelectionReceipt) Invalid() bool {
	if len(r.Diagnostics) > 0 {
		return true
	}
	if r.Fallback != nil && r.Fallback.State == FallbackInvalid {
		return true
	}
	for _, k := range r.Kits {
		if k.Eligibility == "invalid" {
			return true
		}
	}
	return false
}

// KitPins lists every document and criterion that a kit pins.
func KitPins(k Kit) []Pin {
	pins := []Pin{}
	for _, p := range k.GoverningPins.Requirements {
		pins = append(pins, Pin{Kind: PinRequirement, DocumentID: p.DocumentID, Version: p.Version})
	}
	for _, p := range k.GoverningPins.SystemDesigns {
		pins = append(pins, Pin{Kind: PinSystemDesign, DocumentID: p.DocumentID, Version: p.Version})
	}
	for _, p := range k.GoverningPins.AcceptanceCriteria {
		pins = append(pins, Pin{Kind: PinAcceptanceCriterion, DocumentID: p.DocumentID, Version: p.Version, AcceptanceCriterionID: p.AcceptanceCriterionID})
	}
	return pins
}

// Evaluate is pure; it copies pins and explanations into a receipt for every
// entry. The frozen authoritative snapshot, not global currency, governs
// eligibility: a kit pin satisfies the snapshot pin of the same kind and
// document at the same or an older version, and an older version adds a
// pin_version_drift warning that names both versions. A newer version or an
// absent document excludes the kit (req-verification-kits AC-2.1 through
// AC-2.4; component-verification-kit-contract invariants 11 to 13; DEC-111(1)).
func Evaluate(m *Manifest, context SelectionContext, trees map[string][]TreeEntry) SelectionReceipt {
	r := SelectionReceipt{SchemaVersion: 1, ManifestRevision: context.ManifestRevision, SourceRevision: context.SourceRevision, ContextPins: append([]Pin{}, context.Pins...), Stage: context.Stage, Kits: []KitReceipt{}, Diagnostics: []Diagnostic{}}
	if m == nil {
		r.Diagnostics = append(r.Diagnostics, Diagnostic{"manifest", "unavailable"})
		return r
	}
	r.Diagnostics = append(r.Diagnostics, m.Diagnostics...)
	if len(m.Kits) > MaxKits {
		r.Diagnostics = append(r.Diagnostics, Diagnostic{"manifest.kits", "exceeds 100 kits"})
	}
	if !SupportedSchema(m.SchemaVersion) {
		r.Diagnostics = append(r.Diagnostics, Diagnostic{"manifest.schema_version", "unsupported schema"})
	}
	if strings.TrimSpace(context.Stage) == "" {
		r.Diagnostics = append(r.Diagnostics, Diagnostic{"context.stage", "required"})
	}
	authoritative := map[pinIdentity]int{}
	for i, p := range context.Pins {
		if (p.Kind != PinRequirement && p.Kind != PinSystemDesign) || p.DocumentID == "" || p.Version <= 0 || p.AcceptanceCriterionID != "" {
			r.Diagnostics = append(r.Diagnostics, Diagnostic{fmt.Sprintf("context.pins[%d]", i), "invalid authoritative pin"})
		}
		if _, duplicate := authoritative[p.identity()]; duplicate {
			r.Diagnostics = append(r.Diagnostics, Diagnostic{fmt.Sprintf("context.pins[%d]", i), "duplicate authoritative document identity"})
		}
		authoritative[p.identity()] = p.Version
	}
	for i, p := range context.Criteria {
		field := fmt.Sprintf("context.criteria[%d]", i)
		if p.Kind != PinAcceptanceCriterion || p.DocumentID == "" || p.Version <= 0 || !validAC(p.AcceptanceCriterionID) {
			r.Diagnostics = append(r.Diagnostics, Diagnostic{field, "invalid authoritative criterion"})
		}
		if _, duplicate := authoritative[p.identity()]; duplicate {
			r.Diagnostics = append(r.Diagnostics, Diagnostic{field, "duplicate authoritative criterion identity"})
		}
		if version, held := authoritative[pinIdentity{kind: PinRequirement, document: p.DocumentID}]; held && version != p.Version {
			r.Diagnostics = append(r.Diagnostics, Diagnostic{field, "criterion version differs from its authoritative requirement version"})
		}
		authoritative[p.identity()] = p.Version
	}
	r.ContextCriteria = pinnedCriteria(m, context.Criteria)
	counts := map[string]int{}
	for _, k := range m.Kits {
		counts[k.ID]++
	}
	for i, k := range m.Kits {
		entry := KitReceipt{KitID: k.ID, Pins: KitPins(k), Eligibility: "ineligible", Reasons: []SelectionReason{}}
		ds := append([]Diagnostic{}, k.Diagnostics...)
		ds = append(ds, validateKit(k, fmt.Sprintf("manifest.kits[%d]", i), nil)...)
		if counts[k.ID] > 1 {
			ds = append(ds, Diagnostic{fmt.Sprintf("manifest.kits[%d].id", i), "duplicate kit ID"})
		}
		for _, e := range k.Exercises {
			for _, s := range e.Stages {
				if s == context.Stage {
					entry.StageMatch = true
				}
			}
		}
		if len(ds) == 0 {
			entries, ok := trees[k.ID]
			if !ok {
				ds = append(ds, Diagnostic{"tree." + k.ID, "missing exact-revision tree"})
			} else {
				digest, err := ContentDigest(k, entries)
				if err != nil {
					ds = append(ds, Diagnostic{"tree." + k.ID, err.Error()})
				} else {
					entry.Digest = digest
				}
			}
		}
		if len(ds) > 0 || len(r.Diagnostics) > 0 {
			entry.Eligibility = "invalid"
			for _, d := range ds {
				entry.Reasons = append(entry.Reasons, SelectionReason{Code: "invalid_entry", Path: d.Path, Message: d.Message})
			}
			if len(r.Diagnostics) > 0 {
				entry.Reasons = append(entry.Reasons, SelectionReason{Code: "invalid_manifest_or_context"})
			}
		} else {
			if len(entry.Pins) == 0 {
				entry.Reasons = append(entry.Reasons, SelectionReason{Code: "no_governing_pins"})
			}
			for _, p := range entry.Pins {
				pin := p
				version, held := authoritative[p.identity()]
				switch {
				case !held:
					entry.Reasons = append(entry.Reasons, SelectionReason{Code: ReasonPinNotAuthoritative, Pin: &pin})
				case p.Version > version:
					entry.Reasons = append(entry.Reasons, SelectionReason{Code: ReasonPinVersionMismatch, Pin: &pin})
				case p.Version < version:
					entry.Reasons = append(entry.Reasons, SelectionReason{Code: ReasonPinVersionDrift, Pin: &pin, Message: fmt.Sprintf("%s: kit pins v%d, authoritative v%d", p.label(), p.Version, version)})
				}
			}
			if !entry.StageMatch {
				entry.Reasons = append(entry.Reasons, SelectionReason{Code: "stage_excluded"})
			}
			excluded := false
			for _, reason := range entry.Reasons {
				excluded = excluded || !reason.Warning()
			}
			if !excluded {
				entry.Eligibility = "eligible"
			}
		}
		r.Kits = append(r.Kits, entry)
	}
	r.Fallback = evaluateFallback(m, r)
	return r
}

// pinnedCriteria returns the governing criteria that some kit pins, at any
// version, in their given order.
func pinnedCriteria(m *Manifest, criteria []Pin) []Pin {
	pinned := map[pinIdentity]bool{}
	for _, k := range m.Kits {
		for _, p := range KitPins(k) {
			pinned[p.identity()] = true
		}
	}
	var out []Pin
	for _, p := range criteria {
		if pinned[p.identity()] {
			out = append(out, p)
		}
	}
	return out
}
