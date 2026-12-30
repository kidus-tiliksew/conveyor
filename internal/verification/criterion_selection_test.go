package verification

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func criterionPin(document string, version int, id string) Pin {
	return Pin{Kind: PinAcceptanceCriterion, DocumentID: document, Version: version, AcceptanceCriterionID: id}
}

// pinnedManifest replaces the pins of the fixture kit.
func pinnedManifest(t *testing.T, pins GoverningPins) *Manifest {
	t.Helper()
	m := fixtureManifest(t)
	m.Kits[0].GoverningPins = pins
	m.Kits[0].Exercises[0].Supports = nil
	return m
}

// Selection compares each pin with its own governing version. One pin that does
// not match leaves the whole kit out.
//
// case: req-verification-kits AC-2.5
func TestCriterionSelection(t *testing.T) {
	requirement := []DocumentPin{{DocumentID: "req-a", Version: 3}}
	design := []DocumentPin{{DocumentID: "design-a", Version: 2}}
	criterion := []CriterionPin{{DocumentID: "req-a", Version: 3, AcceptanceCriterionID: "AC-1.2"}}
	kinds := map[string]GoverningPins{
		"requirement only": {Requirements: requirement}, "criterion only": {AcceptanceCriteria: criterion}, "design only": {SystemDesigns: design},
		"all three": {Requirements: requirement, SystemDesigns: design, AcceptanceCriteria: criterion},
	}
	context := func(requirementVersion, designVersion int, criteria ...Pin) SelectionContext {
		return SelectionContext{Pins: []Pin{{Kind: PinRequirement, DocumentID: "req-a", Version: requirementVersion}, {Kind: PinSystemDesign, DocumentID: "design-a", Version: designVersion}}, Criteria: criteria, Stage: "verify"}
	}
	evaluate := func(pins GoverningPins, c SelectionContext) KitReceipt {
		t.Helper()
		r := Evaluate(pinnedManifest(t, pins), c, map[string][]TreeEntry{"sample": fixtureTree()})
		if len(r.Diagnostics) != 0 || len(r.Kits) != 1 {
			t.Fatalf("receipt %+v", r)
		}
		return r.Kits[0]
	}
	for name, pins := range kinds {
		if kit := evaluate(pins, context(3, 2, criterionPin("req-a", 3, "AC-1.2"))); kit.Eligibility != "eligible" || len(kit.Reasons) != 0 {
			t.Errorf("%s at equal versions: %+v", name, kit)
		}
		kit := evaluate(pins, context(5, 6, criterionPin("req-a", 5, "AC-1.2")))
		if kit.Eligibility != "eligible" || len(kit.Reasons) != len(KitPins(Kit{GoverningPins: pins})) {
			t.Errorf("%s at newer versions: %+v", name, kit)
		}
		for _, reason := range kit.Reasons {
			if reason.Code != ReasonPinVersionDrift {
				t.Errorf("%s at newer versions: %+v", name, reason)
			}
		}
	}

	pinned := criterionPin("req-a", 3, "AC-1.2")
	for name, tc := range map[string]struct {
		context SelectionContext
		want    SelectionReason
		stays   bool
	}{
		"older pin that is still present": {context(4, 2, criterionPin("req-a", 4, "AC-1.2")), SelectionReason{Code: ReasonPinVersionDrift, Pin: &pinned, Message: "acceptance_criterion req-a AC-1.2: kit pins v3, authoritative v4"}, true},
		"newer than the governing one":    {context(2, 2, criterionPin("req-a", 2, "AC-1.2")), SelectionReason{Code: ReasonPinVersionMismatch, Pin: &pinned}, false},
		"parent present, criterion gone":  {context(4, 2, criterionPin("req-a", 4, "AC-1.1")), SelectionReason{Code: ReasonPinNotAuthoritative, Pin: &pinned}, false},
		"same ID in another requirement":  {context(3, 2, criterionPin("req-b", 3, "AC-1.2")), SelectionReason{Code: ReasonPinNotAuthoritative, Pin: &pinned}, false},
		"nothing about criteria":          {context(3, 2), SelectionReason{Code: ReasonPinNotAuthoritative, Pin: &pinned}, false},
	} {
		// The requirement and the design match in no case that excludes the kit
		// for its criterion alone.
		kit := evaluate(GoverningPins{AcceptanceCriteria: criterion}, tc.context)
		if (kit.Eligibility == "eligible") != tc.stays || !reflect.DeepEqual(kit.Reasons, []SelectionReason{tc.want}) || !reflect.DeepEqual(kit.Pins, []Pin{pinned}) {
			t.Errorf("%s: %+v", name, kit)
		}
	}
	mixed := kinds["all three"]
	for name, c := range map[string]SelectionContext{
		"criterion missing":   context(3, 2),
		"requirement missing": {Pins: []Pin{{Kind: PinSystemDesign, DocumentID: "design-a", Version: 2}}, Criteria: []Pin{pinned}, Stage: "verify"},
		"design retired":      {Pins: []Pin{{Kind: PinRequirement, DocumentID: "req-a", Version: 3}}, Criteria: []Pin{pinned}, Stage: "verify"},
	} {
		if kit := evaluate(mixed, c); kit.Eligibility != "ineligible" || len(kit.Reasons) != 1 || kit.Reasons[0].Code != ReasonPinNotAuthoritative {
			t.Errorf("mixed kit with %s: %+v", name, kit)
		}
	}
	other := context(3, 2, pinned)
	other.Stage = "review"
	if kit := evaluate(GoverningPins{AcceptanceCriteria: criterion}, other); kit.Eligibility != "ineligible" || kit.StageMatch || kit.Reasons[0].Code != "stage_excluded" {
		t.Errorf("other stage: %+v", kit)
	}
	if kit := evaluate(GoverningPins{}, context(3, 2, pinned)); kit.Eligibility != "ineligible" || kit.Reasons[0].Code != "no_governing_pins" {
		t.Errorf("no pins: %+v", kit)
	}
}

func TestCriterionSelectionDrivesTheFallback(t *testing.T) {
	m := pinnedManifest(t, GoverningPins{AcceptanceCriteria: []CriterionPin{{DocumentID: "req-a", Version: 1, AcceptanceCriterionID: "AC-1.1"}}})
	m.SchemaVersion = 2
	m.Fallback = &Fallback{Description: "Run the tests.", Argv: []string{"true"}, Cwd: ".", TimeoutSeconds: 5}
	for state, criteria := range map[string][]Pin{FallbackSelected: nil, FallbackStandby: {criterionPin("req-a", 1, "AC-1.1")}} {
		r := Evaluate(m, SelectionContext{Criteria: criteria, Stage: "verify"}, map[string][]TreeEntry{"sample": fixtureTree()})
		if r.Fallback == nil || r.Fallback.State != state {
			t.Errorf("fallback with criteria %v: %+v, want %s", criteria, r.Fallback, state)
		}
	}
}

func TestCriterionContextRefusals(t *testing.T) {
	good := criterionPin("req-a", 3, "AC-1.1")
	for name, c := range map[string]SelectionContext{
		"document kind":   {Criteria: []Pin{{Kind: PinRequirement, DocumentID: "req-a", Version: 3}}},
		"bad ID":          {Criteria: []Pin{criterionPin("req-a", 3, "REQ-1")}},
		"no version":      {Criteria: []Pin{criterionPin("req-a", 0, "AC-1.1")}},
		"duplicate":       {Criteria: []Pin{good, good}},
		"other version":   {Pins: []Pin{{Kind: PinRequirement, DocumentID: "req-a", Version: 4}}, Criteria: []Pin{good}},
		"among documents": {Pins: []Pin{good}},
	} {
		c.Stage = "verify"
		r := Evaluate(fixtureManifest(t), c, map[string][]TreeEntry{"sample": fixtureTree()})
		if len(r.Diagnostics) == 0 || r.Kits[0].Eligibility != "invalid" {
			t.Errorf("%s was accepted: %+v", name, r)
		}
	}
}

// The receipt carries only the governing criteria that a kit pins. Every other
// receipt and kit keeps the bytes it had before criteria could be pinned.
func TestCriterionFieldsLeaveOtherBytesAlone(t *testing.T) {
	governing := []Pin{criterionPin("req-a", 3, "AC-1.1"), criterionPin("req-a", 3, "AC-1.2")}
	trees := map[string][]TreeEntry{"sample": fixtureTree()}
	raw, err := json.Marshal(Evaluate(fixtureManifest(t), SelectionContext{Criteria: governing, Stage: "verify"}, trees))
	if err != nil || strings.Contains(string(raw), "criteri") {
		t.Fatalf("receipt without criterion pins: %s %v", raw, err)
	}
	r := Evaluate(pinnedManifest(t, GoverningPins{AcceptanceCriteria: []CriterionPin{{DocumentID: "req-a", Version: 1, AcceptanceCriterionID: "AC-1.2"}}}), SelectionContext{Criteria: governing, Stage: "verify"}, trees)
	if !reflect.DeepEqual(r.ContextCriteria, governing[1:]) || len(r.ContextPins) != 0 {
		t.Fatalf("receipt criteria: %+v", r)
	}

	k := fixtureManifest(t).Kits[0]
	before, err := ContentDigest(k, fixtureTree())
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{before: true}
	k.GoverningPins.AcceptanceCriteria = []CriterionPin{}
	if again, err := ContentDigest(k, fixtureTree()); err != nil || again != before {
		t.Fatalf("an empty list changed the digest: %s %v", again, err)
	}
	for _, pin := range []CriterionPin{{"req-example", 3, "AC-1.1"}, {"req-example", 3, "AC-1.2"}, {"req-example", 4, "AC-1.1"}, {"req-other", 3, "AC-1.1"}} {
		k.GoverningPins.AcceptanceCriteria = []CriterionPin{pin}
		digest, err := ContentDigest(k, fixtureTree())
		if err != nil || seen[digest] {
			t.Errorf("pin %+v does not change the digest: %v", pin, err)
		}
		seen[digest] = true
	}
}

func TestCriterionPinManifestRules(t *testing.T) {
	const designs = "      system_designs: [{document_id: component-example, version: 2}]\n"
	parse := func(pins, support string) error {
		input := strings.Replace(validManifest, designs, "      acceptance_criteria: "+pins+"\n", 1)
		if support != "" {
			input = strings.Replace(strings.Replace(input, "requirements: [{document_id: req-example, version: 3}]", "requirements: []", 1), "acceptance_criterion_id: AC-1.1}]\n    ui", "acceptance_criterion_id: "+support+"}]\n    ui", 1)
		}
		_, err := Parse(strings.NewReader(input), nil)
		return err
	}
	const pin = "{document_id: req-example, version: 3, acceptance_criterion_id: AC-1.1}"
	for _, pins := range []string{"[]", "[" + pin + "]", "[" + pin + ", {document_id: req-other, version: 1, acceptance_criterion_id: AC-1.1}]"} {
		if err := parse(pins, ""); err != nil {
			t.Errorf("%s: %v", pins, err)
		}
	}
	for pins, want := range map[string]string{
		"[{document_id: '', version: 3, acceptance_criterion_id: AC-1.1}]":                               "acceptance_criteria[0]: document_id and positive version required",
		"[{document_id: ' ', version: 3, acceptance_criterion_id: AC-1.1}]":                              "acceptance_criteria[0]: document_id and positive version required",
		"[{document_id: req-example, version: 0, acceptance_criterion_id: AC-1.1}]":                      "acceptance_criteria[0]: document_id and positive version required",
		"[{document_id: req-example, version: 3}]":                                                       "is not an acceptance criterion ID",
		"[{document_id: req-example, version: 3, acceptance_criterion_id: REQ-1}]":                       "is not an acceptance criterion ID",
		"[{document_id: req-example, version: 3, acceptance_criterion_id: AC-01.1}]":                     "is not an acceptance criterion ID",
		"[" + pin + ", {document_id: req-example, version: 4, acceptance_criterion_id: AC-1.1}]":         "acceptance_criteria[1]: duplicate acceptance criterion pin",
		"[{document_id: req-example, version: 3, acceptance_criterion_id: AC-1.1, statement_id: REQ-1}]": "unknown field",
		"[AC-1.1]": "expected mapping",
	} {
		if err := parse(pins, ""); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", pins, err, want)
		}
	}
	// The pin supports its own criterion and no sibling.
	if err := parse("["+pin+"]", "AC-1.1"); err != nil {
		t.Errorf("support of the pinned criterion: %v", err)
	}
	if err := parse("["+pin+"]", "AC-1.2"); err == nil || !strings.Contains(err.Error(), "supports[0]") {
		t.Errorf("support of a sibling criterion: %v", err)
	}
}
