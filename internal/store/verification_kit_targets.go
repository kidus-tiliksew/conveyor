package store

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
)

// VerificationKitDocument is what a kit pin is compared with: a requirement or
// a System Design, its current version, and the versions that were read.
type VerificationKitDocument struct {
	Found    bool
	Archived bool
	Title    string
	Current  int
	// Versions holds "confirmed", "pending" or "retired" for each version.
	Versions map[int]string
	// Criteria holds each requirement version's acceptance criteria by ID.
	Criteria map[int]map[string]string
}

func verificationKitVersionStatus(confirmed, withdrawn bool) string {
	switch {
	case confirmed:
		return "confirmed"
	case withdrawn:
		return "retired"
	}
	return "pending"
}

// RequirementKitDocument describes a stored requirement and the given versions.
func RequirementKitDocument(doc core.Requirement, versions []core.RequirementVersion) VerificationKitDocument {
	d := VerificationKitDocument{Found: true, Archived: doc.Archived, Title: doc.Title, Current: doc.CurrentVersion, Versions: map[int]string{}, Criteria: map[int]map[string]string{}}
	for _, v := range versions {
		d.Versions[v.Version] = verificationKitVersionStatus(v.Confirmed, v.Retired)
		d.Criteria[v.Version] = map[string]string{}
		for _, statement := range v.Statements {
			for _, criterion := range statement.AcceptanceCriteria {
				d.Criteria[v.Version][criterion.ID] = criterion.Statement
			}
		}
	}
	return d
}

// SystemDesignKitDocument describes a stored System Design and the given
// versions.
func SystemDesignKitDocument(doc core.SystemDesign, versions []core.SystemDesignVersion) VerificationKitDocument {
	d := VerificationKitDocument{Found: true, Archived: doc.Archived, Title: doc.Title, Current: doc.CurrentVersion, Versions: map[int]string{}}
	for _, v := range versions {
		d.Versions[v.Version] = verificationKitVersionStatus(v.Confirmed, v.Dismissed)
	}
	return d
}

// PinStatus compares one pin with the document. A criterion must be in the
// version that the pin names, and in the current version of an older pin,
// because a task under the current version does not hold it otherwise.
func (d VerificationKitDocument) PinStatus(pin verification.Pin) (status, reason string) {
	status = d.versionStatus(pin.Version)
	if pin.Kind != verification.PinAcceptanceCriterion || status == "unresolved" {
		return status, ""
	}
	_, held := d.Criteria[pin.Version][pin.AcceptanceCriterionID]
	if status == "behind" {
		_, current := d.Criteria[d.Current][pin.AcceptanceCriterionID]
		held = held && current
	}
	if !held {
		return "unresolved", "criterion_missing"
	}
	return status, ""
}

func (d VerificationKitDocument) versionStatus(version int) string {
	if !d.Found || d.Archived || version <= 0 {
		return "unresolved"
	}
	if d.Current > 0 && version == d.Current {
		return "current"
	}
	switch d.Versions[version] {
	case "confirmed":
		if version < d.Current {
			return "behind"
		}
	case "pending":
		return "pending"
	}
	return "unresolved"
}

// VerificationKitTargetError refuses a kit whose pin no active confirmed
// document holds.
type VerificationKitTargetError struct{ Pin verification.Pin }

func (e *VerificationKitTargetError) Error() string {
	name := strings.TrimSpace(e.Pin.DocumentID + " " + e.Pin.AcceptanceCriterionID)
	return fmt.Sprintf("The kit pins %s at version %d, and no active confirmed document holds that.", name, e.Pin.Version)
}

// CheckVerificationKitPin refuses a pin that does not resolve in the document.
func CheckVerificationKitPin(pin verification.Pin, d VerificationKitDocument) error {
	if status, _ := d.PinStatus(pin); status != "current" && status != "behind" {
		return &VerificationKitTargetError{Pin: pin}
	}
	return nil
}

// VerificationKitDocumentRef names a document that a backend locks and reads
// for an approval, with the versions that the kit pins.
type VerificationKitDocumentRef struct {
	Kind, ID string
	Versions []int
}

func verificationKitDocumentKind(pin verification.Pin) string {
	if pin.Kind == verification.PinAcceptanceCriterion {
		return verification.PinRequirement
	}
	return pin.Kind
}

// VerificationKitDocumentRefs lists each pinned document once, requirements
// first and then by ID. Every approval locks them in this order.
func VerificationKitDocumentRefs(targets []VerificationKitTarget) []VerificationKitDocumentRef {
	refs := []VerificationKitDocumentRef{}
	for _, target := range targets {
		kind := verificationKitDocumentKind(target.Pin)
		i := slices.IndexFunc(refs, func(r VerificationKitDocumentRef) bool { return r.Kind == kind && r.ID == target.DocumentID })
		if i < 0 {
			refs = append(refs, VerificationKitDocumentRef{Kind: kind, ID: target.DocumentID})
			i = len(refs) - 1
		}
		if !slices.Contains(refs[i].Versions, target.Version) {
			refs[i].Versions = append(refs[i].Versions, target.Version)
		}
	}
	slices.SortFunc(refs, func(a, b VerificationKitDocumentRef) int {
		return cmp.Or(strings.Compare(a.Kind, b.Kind), strings.Compare(a.ID, b.ID))
	})
	return refs
}

// WithCurrent lists the pinned versions and the document's current one.
func (r VerificationKitDocumentRef) WithCurrent(current int) []int {
	versions := slices.Clone(r.Versions)
	if current > 0 && !slices.Contains(versions, current) {
		versions = append(versions, current)
	}
	return versions
}

// CheckVerificationKitTargets refuses an approval when one pin of the proposal
// no longer resolves. The documents align with VerificationKitDocumentRefs, and
// the caller holds them locked until the decision commits.
func (p VerificationKitProposal) CheckVerificationKitTargets(documents []VerificationKitDocument) error {
	refs := VerificationKitDocumentRefs(p.Targets)
	for _, target := range p.Targets {
		i := slices.IndexFunc(refs, func(r VerificationKitDocumentRef) bool {
			return r.Kind == verificationKitDocumentKind(target.Pin) && r.ID == target.DocumentID
		})
		if err := CheckVerificationKitPin(target.Pin, documents[i]); err != nil {
			return err
		}
	}
	return nil
}
