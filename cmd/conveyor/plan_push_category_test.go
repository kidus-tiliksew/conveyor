package main

import (
	"strings"
	"testing"
)

func categorizedRequirement(category string) string {
	return strings.Replace(planFixtureRequirement, "mode: create\n", "mode: create\ncategory: "+category+"\n", 1)
}

func TestPlanDraftRequirementCategory(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		body       any
		refused    bool
	}{
		{name: "stated", text: categorizedRequirement("Billing"), body: "Billing"},
		{name: "omitted", text: planFixtureRequirement},
		{name: "control character", text: categorizedRequirement(`"Bill\ning"`), refused: true},
		{name: "too long", text: categorizedRequirement(strings.Repeat("x", 81)), refused: true},
		{name: "title", text: strings.Replace(planFixtureRequirement, "mode: create\n", "mode: create\ntitle: Other\n", 1), refused: true},
		{name: "revise", text: strings.Replace(categorizedRequirement("Billing"), "mode: create", "mode: revise\nbase_version: 1", 1), refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := newPlanDraftDir(t)
			writePlanFile(t, root, "requirements/req-demo.md", tc.text)
			item := readPlanFixture(t, root).Item("req-demo")[0]
			request, err := BuildPlanItemRequest(item)
			if tc.refused {
				if err == nil {
					t.Fatalf("draft accepted: %+v", request.Body)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			// An omitted category leaves the key out, so the approval digest
			// of an earlier draft stays valid.
			if value, sent := request.Body["category"]; value != tc.body || sent != (tc.body != nil) {
				t.Fatalf("body category = %v sent=%v, want %v", value, sent, tc.body)
			}
		})
	}
}

func TestPlanPushRequirementCategory(t *testing.T) {
	edit := func(text string) string {
		return strings.Replace(text, "keeps drafts local", "keeps every draft local", 1)
	}

	t.Run("pending create refuses a category change", func(t *testing.T) {
		f := newPlanFakeFactory(t)
		root := newPlanFixture(t)
		writePlanFile(t, root, "requirements/req-demo.md", categorizedRequirement("Billing"))
		mustPushPlan(t, root, PlanLayerRequirements)
		if got := f.requirements["req-demo"].doc.Category; got != "Billing" {
			t.Fatalf("created category = %q", got)
		}
		writePlanFile(t, root, "requirements/req-demo.md", categorizedRequirement("Payments"))
		expectPlanRefusal(t, f, root, PlanLayerRequirements, "req-demo: AC-3.13:", "Billing", "conveyor category apply")
		writePlanFile(t, root, "requirements/req-demo.md", planFixtureRequirement)
		expectPlanRefusal(t, f, root, PlanLayerRequirements, "req-demo: AC-3.13:", "Billing")

		// A content edit that keeps the category still amends the proposal,
		// and the record keeps it for the next push.
		writePlanFile(t, root, "requirements/req-demo.md", edit(categorizedRequirement("Billing")))
		expectPlanLine(t, mustPushPlan(t, root, PlanLayerRequirements), "posted req-demo:", "v2 (pending)")
		writePlanFile(t, root, "requirements/req-demo.md", edit(categorizedRequirement("Payments")))
		expectPlanRefusal(t, f, root, PlanLayerRequirements, "req-demo: AC-3.13:", "Billing")
	})

	t.Run("unanswered create the factory holds", func(t *testing.T) {
		f := newPlanFakeFactory(t)
		root := newPlanFixture(t)
		f.dropAnswer["/v1/requirements"] = true
		if out, err := pushPlan(t, root, PlanLayerRequirements); err == nil {
			t.Fatalf("push with a lost answer succeeded\n%s", out)
		}
		writePlanFile(t, root, "requirements/req-demo.md", categorizedRequirement("Billing"))
		expectPlanRefusal(t, f, root, PlanLayerRequirements, "req-demo: AC-3.13:", "conveyor category apply")
		if record := planPushRecord(t, root, "req-demo"); record.Phase != PlanPushIntent {
			t.Fatalf("record = %+v, want the unchanged intent", record)
		}
	})

	t.Run("unanswered create the factory never got", func(t *testing.T) {
		f := newPlanFakeFactory(t)
		root := newPlanFixture(t)
		f.dropAnswer["/v1/requirements"] = true
		if out, err := pushPlan(t, root, PlanLayerRequirements); err == nil {
			t.Fatalf("push with a lost answer succeeded\n%s", out)
		}
		delete(f.requirements, "req-demo")
		delete(f.dropAnswer, "/v1/requirements")
		writePlanFile(t, root, "requirements/req-demo.md", categorizedRequirement("Billing"))
		mustPushPlan(t, root, PlanLayerRequirements)
		if got := f.requirements["req-demo"].doc.Category; got != "Billing" {
			t.Fatalf("created category = %q", got)
		}
	})
}
