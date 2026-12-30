package main

import (
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

const planMigrateOldText = "# Billing\n\nBilling prose.\n\n```conveyor:requirements\n" +
	"- id: REQ-1\n  statement: Customers see invoices.\n  acceptance_criteria:\n    - id: AC-1.1\n      statement: The page shall list invoices.\n" +
	"- id: REQ-2\n  statement: Customers pay invoices.\n  acceptance_criteria:\n    - id: AC-2.1\n      statement: The page shall take a payment.\n    - id: AC-2.2\n      statement: The page shall send a receipt.\n```"

// planMigrateServer is the real API over the in-memory store with one old
// requirement. Its first version has a statement that later went away and other
// text for the receipt. One statement was only ever in a draft.
func planMigrateServer(t *testing.T) *planParentServer {
	t.Helper()
	s := newPlanParentServer(t)
	s.propose("req-top", planParentText("req-top"), true)
	first := strings.Replace(planMigrateOldText, "send a receipt", "print a receipt", 1)
	first = strings.TrimSuffix(first, "```") + "- id: REQ-3\n  statement: Customers send a fax.\n```"
	s.propose("req-billing", first, true)
	s.propose("req-billing", strings.TrimSuffix(planMigrateOldText, "```")+"- id: REQ-4\n  statement: Only a draft.\n```", false)
	s.propose("req-billing", planMigrateOldText, true)
	return s
}

// propose stores a version, and confirms it when asked.
func (s *planParentServer) propose(id, text string, confirm bool) int {
	s.t.Helper()
	document, err := planRequirementContent(text)
	if err != nil {
		s.t.Fatal(err)
	}
	version := core.RequirementVersion{RequirementID: id, Content: document.Markdown, Statements: document.Statements, Origin: core.RequirementOriginOperator}
	if _, err = s.st.GetRequirement(s.ctx, id); err != nil {
		title, _ := core.DocumentHeadingTitle(text)
		_, version, err = s.st.CreateRequirement(s.ctx, core.Requirement{ID: id, Title: title}, version)
	} else {
		version, err = s.st.ProposeRequirementVersion(s.ctx, version)
	}
	if err != nil {
		s.t.Fatal(err)
	}
	if confirm {
		s.confirm(id, version.Version)
	}
	return version.Version
}

func (s *planParentServer) confirm(id string, version int) {
	s.t.Helper()
	if _, _, err := s.st.ConfirmRequirementVersion(s.ctx, id, version); err != nil {
		s.t.Fatal(err)
	}
}

func migrateRequirement(t *testing.T, dir string, extra ...string) (string, error) {
	t.Helper()
	return runPlanCommand(t, append([]string{"migrate", "requirement", "req-billing", dir}, extra...)...)
}

func readWorksheet(t *testing.T, dir string) planWorksheet {
	t.Helper()
	var sheet planWorksheet
	if found, err := readPlanMigrationFile(planWorksheetPath(dir, "req-billing"), &sheet); err != nil || !found {
		t.Fatalf("worksheet found=%t err=%v", found, err)
	}
	return sheet
}

func writeWorksheet(t *testing.T, dir string, sheet planWorksheet) {
	t.Helper()
	data, err := encodePlanMigrationFile(planWorksheetHeader, sheet)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(planWorksheetPath(dir, "req-billing"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func planTestStory(id, parent, title string, replaces []string, criteria ...planStoryCriterion) planStory {
	return planStory{ID: id, ParentID: parent, Title: title, Prose: title + " prose.", StatementID: "REQ-1", Statement: title + " works.",
		UserStory: core.RequirementUserStory{AsA: "customer", IWant: strings.ToLower(title), SoThat: "I save time"}, Replaces: replaces, Criteria: criteria}
}

// splitWorksheet moves the payment part to a child and its receipt to a
// grandchild, so the conversion needs three waves.
func splitWorksheet(t *testing.T, dir string) planWorksheet {
	t.Helper()
	sheet := readWorksheet(t, dir)
	sheet.Stories = []planStory{
		planTestStory("req-billing", "", "Billing", []string{"REQ-1", "REQ-3"}, planStoryCriterion{"AC-1.1", "The page shall list invoices.", []string{"AC-1.1"}}),
		planTestStory("req-pay", "req-billing", "Payment", []string{"REQ-2"}, planStoryCriterion{"AC-1.1", "The page shall take a payment.", []string{"AC-2.1"}}),
		planTestStory("req-receipt", "req-pay", "Receipt", nil, planStoryCriterion{"AC-1.1", "The page shall send a receipt.", []string{"AC-2.2"}}),
	}
	writeWorksheet(t, dir, sheet)
	return sheet
}

func startMigration(t *testing.T) (*planParentServer, string) {
	t.Helper()
	s, dir := planMigrateServer(t), newPlanDraftDir(t)
	if out, err := migrateRequirement(t, dir); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	return s, dir
}

func mustPrepare(t *testing.T, dir string) string {
	t.Helper()
	out, err := migrateRequirement(t, dir, "--prepare")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	return out
}

func TestPlanMigrateWorksheet(t *testing.T) {
	s, dir := startMigration(t)
	sheet := readWorksheet(t, dir)
	if sheet.Workspace != "demo" || sheet.BaseVersion != 3 || sheet.HighWaterMark != 4 || !slices.Contains(sheet.Used, "REQ-4") {
		t.Fatalf("worksheet=%+v", sheet)
	}
	places := map[string]string{}
	for _, row := range sheet.Inventory {
		places[row.ID] = row.Place
	}
	// No citation can name a statement that was only in a draft.
	if len(places) != 6 || places["REQ-1"] != "" || places["REQ-3"] != "the current version no longer has it" || places["AC-2.2"] != "the text changed between versions" {
		t.Fatalf("inventory=%+v", sheet.Inventory)
	}
	story := sheet.Stories[0]
	if len(sheet.Stories) != 1 || story.ID != "req-billing" || !slices.Equal(story.Replaces, []string{"REQ-1", "REQ-2", "REQ-3"}) || story.Statement != "" || story.Prose != "Billing prose." {
		t.Fatalf("story=%+v", story)
	}
	if want := []planStoryCriterion{{"AC-1.1", "The page shall list invoices.", []string{"AC-1.1"}}, {"AC-1.2", "The page shall take a payment.", []string{"AC-2.1"}}}; !slices.EqualFunc(story.Criteria[:2], want, func(a, b planStoryCriterion) bool {
		return a.ID == b.ID && a.Statement == b.Statement && slices.Equal(a.Replaces, b.Replaces)
	}) || story.Criteria[2].ID != "AC-1.3" || len(story.Criteria[2].Replaces) != 0 {
		t.Fatalf("criteria=%+v", story.Criteria)
	}

	// A rerun keeps the person's text, also when only a draft was added.
	story.Statement = "Customers settle invoices."
	sheet.Stories[0] = story
	writeWorksheet(t, dir, sheet)
	if out, err := migrateRequirement(t, dir); err != nil || !strings.Contains(out, "unchanged from v3") {
		t.Fatalf("err=%v\n%s", err, out)
	}
	// A newer version stops until the person states it.
	s.propose("req-billing", strings.Replace(planMigrateOldText, "Customers pay", "Customers must pay", 1), true)
	out, err := migrateRequirement(t, dir)
	if err == nil || !strings.Contains(out, "changed: REQ-2: Customers must pay invoices.") || !strings.Contains(err.Error(), "set base_version to 4") {
		t.Fatalf("err=%v\n%s", err, out)
	}
	if held := readWorksheet(t, dir); held.BaseVersion != 3 || held.Stories[0].Statement != story.Statement {
		t.Fatalf("a changed base altered the worksheet: %+v", held)
	}
	sheet.BaseVersion = 4
	writeWorksheet(t, dir, sheet)
	if out, err = migrateRequirement(t, dir); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if held := readWorksheet(t, dir); held.BaseVersion != 4 || held.BaseDigest == sheet.BaseDigest || held.Stories[0].Statement != story.Statement {
		t.Fatalf("worksheet=%+v", held)
	}
	if posts := s.takePosts(); len(posts) != 0 {
		t.Fatalf("migrate posted %v", posts)
	}
}

func TestPlanMigrateRefusesASourceItCannotConvert(t *testing.T) {
	s := planMigrateServer(t)
	s.propose("req-draft", planParentText("req-draft"), false)
	if err := s.st.ArchiveRequirement(s.ctx, "req-top", "operator", nil); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"req-absent": "does not hold", "req-draft": "no confirmed version", "req-top": "is archived", "../req": "not one document ID"} {
		dir := newPlanDraftDir(t)
		if out, err := runPlanCommand(t, "migrate", "requirement", id, dir); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: err=%v\n%s", id, err, out)
		}
		if entries, _ := filepath.Glob(filepath.Join(dir, "*.yaml")); len(entries) != 0 {
			t.Fatalf("%s wrote %v", id, entries)
		}
	}
	_, tracked := newPlanRepo(t, false)
	if out, err := migrateRequirement(t, tracked); err == nil || !strings.Contains(err.Error(), "does not ignore") {
		t.Fatalf("err=%v\n%s", err, out)
	}
}

func TestPlanMigratePrepareRefusesAnInvalidWorksheet(t *testing.T) {
	s, dir := startMigration(t)
	valid := splitWorksheet(t, dir)
	encoded, _ := json.Marshal(valid)
	for name, tc := range map[string]struct {
		change func(w *planWorksheet)
		want   string
	}{
		"missing source":     {func(w *planWorksheet) { w.Stories[0].Replaces = []string{"REQ-1"} }, "REQ-3 has no place yet"},
		"unknown source":     {func(w *planWorksheet) { w.Stories[0].Replaces = append(w.Stories[0].Replaces, "REQ-4") }, `replaces "REQ-4", which the inventory does not have`},
		"repeated source":    {func(w *planWorksheet) { w.Stories[1].Replaces = []string{"REQ-2", "REQ-1"} }, "REQ-1 is under both"},
		"statement misplace": {func(w *planWorksheet) { w.Stories[0].Criteria[0].Replaces = []string{"AC-1.1", "REQ-3"} }, "REQ-3 is"},
		"no user story":      {func(w *planWorksheet) { w.Stories[1].UserStory.SoThat = "" }, "requires non-empty as_a"},
		"no criterion":       {func(w *planWorksheet) { w.Stories[1].Criteria = nil }, "at least one acceptance criterion"},
		"criterion wording":  {func(w *planWorksheet) { w.Stories[1].Criteria[0].Statement = "It works." }, `contains no "shall"`},
		"reused number":      {func(w *planWorksheet) { w.Stories[0].StatementID, w.Stories[0].Criteria[0].ID = "REQ-5", "AC-1.1" }, "belongs under REQ-1"},
		"cycle":              {func(w *planWorksheet) { w.Stories[1].ParentID = "req-receipt" }, "make a cycle"},
		"wrong parent":       {func(w *planWorksheet) { w.Stories[2].ParentID = "req-top" }, "is not below req-billing"},
		"no parent":          {func(w *planWorksheet) { w.Stories[2].ParentID = "" }, "needs a parent_id"},
		"renamed root":       {func(w *planWorksheet) { w.Stories[0].ID = "req-new" }, "must keep the id req-billing"},
		"base copy name":     {func(w *planWorksheet) { w.Stories[2].ID = "req-pay.base" }, "names a base copy"},
		"repeated story":     {func(w *planWorksheet) { w.Stories[2].ID = "req-pay" }, "two stories have the id req-pay"},
	} {
		var sheet planWorksheet
		if err := json.Unmarshal(encoded, &sheet); err != nil {
			t.Fatal(err)
		}
		tc.change(&sheet)
		writeWorksheet(t, dir, sheet)
		out, err := migrateRequirement(t, dir, "--prepare")
		if err == nil || !strings.Contains(out, tc.want) {
			t.Fatalf("%s: err=%v, want %q in\n%s", name, err, tc.want, out)
		}
		if _, err := os.Stat(filepath.Join(dir, "req-billing")); !os.IsNotExist(err) {
			t.Fatalf("%s: a refused worksheet wrote drafts: %v", name, err)
		}
	}
	if posts := s.takePosts(); len(posts) != 0 {
		t.Fatalf("prepare posted %v", posts)
	}
	// Nothing listens here, so a request would fail the step.
	t.Setenv("CONVEYOR_ADDR", "http://127.0.0.1:1")
	writeWorksheet(t, dir, valid)
	mustPrepare(t, dir)
}

// The whole path: three waves, one confirmation between each, and lookups of
// the old identifiers before and after.
func TestPlanMigrateConvertsASubtree(t *testing.T) {
	s, dir := startMigration(t)
	if _, _, err := s.st.ConfirmRequirementVersion(s.ctx, "req-top", 1); err != nil && !strings.Contains(err.Error(), "confirmed") {
		t.Fatal(err)
	}
	sheet := splitWorksheet(t, dir)
	mustPrepare(t, dir)
	preview, err := os.ReadFile(filepath.Join(dir, "req-billing.preview.md"))
	if err != nil || !strings.Contains(string(preview), "| AC-2.1 | The page shall take a payment. | req-pay AC-1.1 | The page shall take a payment. |") {
		t.Fatalf("err=%v\n%s", err, preview)
	}
	wave := func(n string) string { return filepath.Join(dir, "req-billing", "wave-"+n) }

	// A later wave needs the confirmed result of the earlier ones.
	for n, want := range map[string]string{"2": "names parent req-pay", "3": "not found"} {
		if out, err := pushPlan(t, wave(n), PlanLayerRequirements); err == nil || !strings.Contains(out, want) {
			t.Fatalf("wave %s: err=%v\n%s", n, err, out)
		}
	}
	if out, err := pushPlan(t, wave("1"), PlanLayerRequirements, "--confirm"); err == nil || !strings.Contains(err.Error(), "does not apply to a migration draft") {
		t.Fatalf("err=%v\n%s", err, out)
	}
	if posts := s.takePosts(); len(posts) != 0 {
		t.Fatalf("a refused wave posted %v", posts)
	}

	mustPushPlan(t, wave("1"), PlanLayerRequirements)
	if out, err := pushPlan(t, wave("2"), PlanLayerRequirements); err == nil || !strings.Contains(out, "a person must confirm the parent") {
		t.Fatalf("err=%v\n%s", err, out)
	}
	s.confirm("req-pay", 1)
	mustPushPlan(t, wave("2"), PlanLayerRequirements)
	// The root cannot go while a destination waits.
	if out, err := pushPlan(t, wave("3"), PlanLayerRequirements); err == nil || !strings.Contains(out, "req-receipt has no confirmed version") {
		t.Fatalf("err=%v\n%s", err, out)
	}
	s.confirm("req-receipt", 1)
	// A repeated --prepare keeps the push records and posts nothing again.
	mustPrepare(t, dir)
	s.takePosts()
	mustPushPlan(t, wave("1"), PlanLayerRequirements)
	mustPushPlan(t, wave("2"), PlanLayerRequirements)
	if posts := s.takePosts(); len(posts) != 0 {
		t.Fatalf("a repeated push posted %v", posts)
	}

	lookup := func(local string) core.RequirementResolution {
		t.Helper()
		answer, found, err := newPlanAPI().resolveRequirementID(t.Context(), "req-billing", local)
		if err != nil || !found {
			t.Fatalf("%s: found=%t err=%v", local, found, err)
		}
		return answer
	}
	mustPushPlan(t, wave("3"), PlanLayerRequirements)
	if posts := s.takePosts(); !slices.Equal(posts, []string{"/v1/requirements/req-billing/versions"}) {
		t.Fatalf("posts=%v", posts)
	}
	if got := lookup("AC-2.1"); got.Replaced || got.Criterion == nil {
		t.Fatalf("a proposal changed the lookup: %+v", got)
	}
	s.confirm("req-billing", 4)
	for local, want := range map[string][2]string{"REQ-1": {"req-billing"}, "REQ-2": {"req-pay"}, "REQ-3": {"req-billing"}, "AC-1.1": {"req-billing", "AC-1.1"}, "AC-2.1": {"req-pay", "AC-1.1"}, "AC-2.2": {"req-receipt", "AC-1.1"}} {
		got := lookup(local)
		if !got.Replaced || !got.ActiveAuthority || got.TargetRequirementID != want[0] || got.Criterion != nil && got.Criterion.ID != want[1] || (got.Criterion != nil) != (want[1] != "") {
			t.Fatalf("%s names %+v, want %v", local, got, want)
		}
	}
	stored, err := s.st.GetRequirementVersion(s.ctx, "req-billing", 4)
	if err != nil || len(stored.LegacyReplacements) != 6 {
		t.Fatalf("version=%+v err=%v", stored, err)
	}
	if entry, _ := stored.Replacement("AC-2.1"); entry.TargetVersion != 1 {
		t.Fatalf("the target version is not recorded: %+v", entry)
	}
	// A later edit drops the criterion. The recorded version still answers the old
	// citation, and the old text stays readable.
	pay, err := s.st.GetRequirementVersion(s.ctx, "req-pay", 1)
	if err != nil {
		t.Fatal(err)
	}
	pay = pay.Clone()
	pay.Content = strings.ReplaceAll(pay.Content, "AC-1.1", "AC-1.2")
	pay.Statements[0].AcceptanceCriteria[0].ID = "AC-1.2"
	edited, err := s.st.ProposeRequirementVersion(s.ctx, core.RequirementVersion{RequirementID: "req-pay", Content: pay.Content, Statements: pay.Statements,
		Origin: core.RequirementOriginOperator, RequirementMetadata: pay.RequirementMetadata})
	if err != nil {
		t.Fatal(err)
	}
	s.confirm("req-pay", edited.Version)
	if got := lookup("AC-2.1"); got.TargetVersion != 1 || !got.Historical || got.Criterion == nil || got.Criterion.ID != "AC-1.1" {
		t.Fatalf("a later edit lost the target: %+v", got)
	}
	var old core.RequirementResolution
	if err := newPlanAPI().get(t.Context(), "/v1/requirements/req-billing/resolve/AC-2.1?version=3", &old); err != nil || old.Replaced || old.Criterion == nil || old.Criterion.ID != "AC-2.1" {
		t.Fatalf("historical read=%+v err=%v", old, err)
	}
	// The untouched requirement keeps its version and format.
	if top, err := s.st.GetRequirementVersion(s.ctx, "req-top", 1); err != nil || top.Format == core.RequirementFormatStory {
		t.Fatalf("another requirement changed: %+v %v", top, err)
	}
	// Repeating the first step after completion writes and proposes nothing.
	before := readWorksheet(t, dir)
	if out, err := migrateRequirement(t, dir); err != nil || !strings.Contains(out, "already has the story format") {
		t.Fatalf("err=%v\n%s", err, out)
	}
	if after := readWorksheet(t, dir); after.BaseVersion != before.BaseVersion || len(after.Stories) != len(sheet.Stories) {
		t.Fatalf("a completed conversion changed the worksheet: %+v", after)
	}
	mustPushPlan(t, wave("3"), PlanLayerRequirements)
	if posts := s.takePosts(); len(posts) != 0 {
		t.Fatalf("a completed conversion posted %v", posts)
	}
}

func TestPlanMigrateRefusesAStaleSource(t *testing.T) {
	s, dir := startMigration(t)
	splitWorksheet(t, dir)
	mustPrepare(t, dir)
	wave := filepath.Join(dir, "req-billing", "wave-1")
	s.propose("req-billing", strings.Replace(planMigrateOldText, "Billing prose", "Other prose", 1), true)
	if out, err := pushPlan(t, wave, PlanLayerRequirements); err == nil || !strings.Contains(out, "req-billing: migrate: the worksheet is from v3") {
		t.Fatalf("err=%v\n%s", err, out)
	}
	t.Setenv("CONVEYOR_WORKSPACE", "other")
	if out, err := pushPlan(t, wave, PlanLayerRequirements); err == nil {
		t.Fatalf("another workspace took the wave:\n%s", out)
	}
	if posts := s.takePosts(); len(posts) != 0 {
		t.Fatalf("a stale wave posted %v", posts)
	}
}

func TestPlanMigratePrepareKeepsWorkOutsideTheWorksheet(t *testing.T) {
	s, dir := planMigrateServer(t), filepath.Join(newPlanDraftDir(t), "[billing]")
	if out, err := migrateRequirement(t, dir); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	sheet := splitWorksheet(t, dir)
	mustPrepare(t, dir)
	item := filepath.Join(dir, "req-billing", "wave-1", "requirements", "req-pay.md")
	held, err := os.ReadFile(item)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(item, append(held, "More.\n"...), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := migrateRequirement(t, dir, "--prepare"); err == nil || !strings.Contains(err.Error(), "changed after the last --prepare") {
		t.Fatalf("err=%v\n%s", err, out)
	}
	if err := os.WriteFile(item, held, 0o600); err != nil {
		t.Fatal(err)
	}
	mustPushPlan(t, filepath.Dir(filepath.Dir(item)), PlanLayerRequirements)
	// A pushed story cannot leave the worksheet unnoticed. An unpushed one can.
	merged := sheet
	merged.Stories = []planStory{planTestStory("req-billing", "", "Billing", []string{"REQ-1", "REQ-2", "REQ-3"},
		planStoryCriterion{"AC-1.1", "The page shall list invoices.", []string{"AC-1.1", "AC-2.1", "AC-2.2"}})}
	writeWorksheet(t, dir, merged)
	if out, err := migrateRequirement(t, dir, "--prepare"); err == nil || !strings.Contains(err.Error(), "req-pay was pushed from") {
		t.Fatalf("err=%v\n%s", err, out)
	}
	if out, err := runPlanCommand(t, "drop", filepath.Dir(filepath.Dir(item))); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	mustPrepare(t, dir)
	var files []string
	_ = filepath.WalkDir(filepath.Join(dir, "req-billing"), func(path string, entry fs.DirEntry, _ error) error {
		if strings.HasSuffix(path, ".md") {
			files = append(files, filepath.Base(path))
		}
		return nil
	})
	if !slices.Equal(files, []string{"req-billing.base.md", "req-billing.md"}) {
		t.Fatalf("files=%v, want the root and its base copy", files)
	}
	s.takePosts()
	mustPushPlan(t, filepath.Join(dir, "req-billing", "wave-1"), PlanLayerRequirements)
	s.confirm("req-billing", 4)
}

// A lost answer is found again by its mapping. The same text with another
// mapping can be another person's proposal, so it is never adopted.
func TestPlanPushRecoversAConversion(t *testing.T) {
	for name, rival := range map[string]bool{"own post": false, "same text with another mapping": true} {
		t.Run(name, func(t *testing.T) {
			s, dir := startMigration(t)
			sheet := readWorksheet(t, dir)
			second := planStoryCriterion{"AC-1.4", "The page shall confirm it.", []string{"AC-2.1", "AC-2.2"}}
			sheet.Stories = []planStory{planTestStory("req-billing", "", "Billing", []string{"REQ-1", "REQ-2", "REQ-3"},
				planStoryCriterion{"AC-1.1", "The page shall list invoices.", []string{"AC-1.1"}}, second)}
			writeWorksheet(t, dir, sheet)
			mustPrepare(t, dir)
			wave := filepath.Join(dir, "req-billing", "wave-1")
			s.dropNextPost = rival
			s.loseNextAnswer()
			if out, err := pushPlan(t, wave, PlanLayerRequirements); err == nil {
				t.Fatalf("the lost answer went unnoticed:\n%s", out)
			}
			if rival {
				draft, _, err := ReadPlanDraft(t.Context(), wave)
				if err != nil {
					t.Fatal(err)
				}
				document, err := planRequirementContent(draft.Items[0].Content)
				if err != nil {
					t.Fatal(err)
				}
				replacements := slices.Clone(draft.Items[0].LegacyReplacements)
				replacements[slices.IndexFunc(replacements, func(entry core.RequirementReplacement) bool { return entry.SourceID == "AC-2.2" })].TargetCriterionID = "AC-1.1"
				if _, err := s.st.ProposeRequirementVersion(s.ctx, core.RequirementVersion{RequirementID: "req-billing", Content: document.Markdown, Statements: document.Statements,
					Origin: core.RequirementOriginOperator, RequirementMetadata: core.RequirementMetadata{Format: core.RequirementFormatStory, LegacyReplacements: replacements}}); err != nil {
					t.Fatal(err)
				}
			}
			s.takePosts()
			out, err := pushPlan(t, wave, PlanLayerRequirements)
			if rival {
				if err == nil || !strings.Contains(out, "has another format or other legacy_replacements") {
					t.Fatalf("err=%v\n%s", err, out)
				}
			} else if err != nil || !strings.Contains(out, "recovered req-billing: the server already holds it as req-billing v4") {
				t.Fatalf("err=%v\n%s", err, out)
			}
			if posts := s.takePosts(); len(posts) != 0 {
				t.Fatalf("recovery posted %v", posts)
			}
		})
	}
}

// Two pending conversions can be equal in every field. Only one is the lost
// post, so recovery takes neither, and posts no third one.
func TestPlanPushRecoversNoneOfTwoEqualConversions(t *testing.T) {
	s, dir := startMigration(t)
	sheet := readWorksheet(t, dir)
	sheet.Stories = []planStory{planTestStory("req-billing", "", "Billing", []string{"REQ-1", "REQ-2", "REQ-3"},
		planStoryCriterion{"AC-1.1", "The page shall list invoices.", []string{"AC-1.1", "AC-2.1", "AC-2.2"}})}
	writeWorksheet(t, dir, sheet)
	mustPrepare(t, dir)
	wave := filepath.Join(dir, "req-billing", "wave-1")
	s.loseNextAnswer()
	if out, err := pushPlan(t, wave, PlanLayerRequirements); err == nil {
		t.Fatalf("the lost answer went unnoticed:\n%s", out)
	}
	rival, err := s.st.GetRequirementVersion(s.ctx, "req-billing", 4)
	if err != nil {
		t.Fatal(err)
	}
	if rival, err = s.st.ProposeRequirementVersion(s.ctx, core.RequirementVersion{RequirementID: "req-billing", Content: rival.Content, Statements: rival.Statements,
		Origin: core.RequirementOriginOperator, RequirementMetadata: rival.RequirementMetadata}); err != nil || rival.Version != 5 {
		t.Fatalf("version=%d err=%v", rival.Version, err)
	}
	s.takePosts()
	out, err := pushPlan(t, wave, PlanLayerRequirements)
	if err == nil {
		t.Fatalf("push took one of two equal proposals:\n%s", out)
	}
	expectPlanLine(t, out, "req-billing: AC-3.13: ", "v4 (pending", "v5 (pending")
	if record := planPushRecord(t, wave, "req-billing"); record.Phase != PlanPushIntent || record.Version != 0 {
		t.Fatalf("record=%+v, want the intent alone", record)
	}
	if posts := s.takePosts(); len(posts) != 0 {
		t.Fatalf("recovery posted %v", posts)
	}
}

// A destination can change after its confirmation and keep its identifiers. The
// old citations must not move to text that the preview never showed.
func TestPlanMigrateRefusesAChangedDestination(t *testing.T) {
	s, dir := startMigration(t)
	sheet := readWorksheet(t, dir)
	sheet.Stories = []planStory{
		planTestStory("req-billing", "", "Billing", []string{"REQ-1", "REQ-3"}, planStoryCriterion{"AC-1.1", "The page shall list invoices.", []string{"AC-1.1"}}),
		planTestStory("req-pay", "req-billing", "Payment", []string{"REQ-2"}, planStoryCriterion{"AC-1.1", "The page shall take a payment.", []string{"AC-2.1", "AC-2.2"}}),
	}
	writeWorksheet(t, dir, sheet)
	mustPrepare(t, dir)
	mustPushPlan(t, filepath.Join(dir, "req-billing", "wave-1"), PlanLayerRequirements)
	s.confirm("req-pay", 1)
	const changedText = "The page shall refuse a payment."
	version, err := s.st.GetRequirementVersion(s.ctx, "req-pay", 1)
	if err != nil {
		t.Fatal(err)
	}
	version = version.Clone()
	version.Content = strings.Replace(version.Content, "The page shall take a payment.", changedText, 1)
	version.Statements[0].AcceptanceCriteria[0].Statement = changedText
	if version, err = s.st.ProposeRequirementVersion(s.ctx, core.RequirementVersion{RequirementID: "req-pay", Content: version.Content, Statements: version.Statements,
		Origin: core.RequirementOriginOperator, RequirementMetadata: version.RequirementMetadata}); err != nil {
		t.Fatal(err)
	}
	s.confirm("req-pay", version.Version)
	s.takePosts()
	root := filepath.Join(dir, "req-billing", "wave-2")
	out, err := pushPlan(t, root, PlanLayerRequirements)
	if err == nil {
		t.Fatalf("push mapped old citations to other text:\n%s", out)
	}
	expectPlanLine(t, out, "req-billing: migrate: ", "confirmed req-pay v2", "different text for AC-1.1;")
	if posts := s.takePosts(); len(posts) != 0 {
		t.Fatalf("a refused conversion posted %v", posts)
	}
	// The new text goes through the worksheet and the preview first.
	sheet.Stories[1].Criteria[0].Statement = changedText
	writeWorksheet(t, dir, sheet)
	mustPrepare(t, dir)
	if preview, err := os.ReadFile(filepath.Join(dir, "req-billing.preview.md")); err != nil || !strings.Contains(string(preview), changedText) {
		t.Fatalf("err=%v\n%s", err, preview)
	}
	mustPushPlan(t, root, PlanLayerRequirements)
	s.confirm("req-billing", 4)
}

// Target versions are the server's, so only a different target is another
// mapping.
func TestPlanMetadataMatches(t *testing.T) {
	entry := core.RequirementReplacement{SourceID: "REQ-1", TargetRequirementID: "req-a"}
	pinned, moved := entry, entry
	pinned.TargetVersion, moved.TargetRequirementID = 4, "req-b"
	list := func(format core.RequirementFormat, entries ...core.RequirementReplacement) core.RequirementMetadata {
		return core.RequirementMetadata{Format: format, LegacyReplacements: entries}
	}
	for name, tc := range map[string]struct {
		item   PlanItem
		held   core.RequirementMetadata
		stored core.RequirementMetadata
		want   bool
	}{
		"no format is legacy":  {PlanItem{}, list(""), list("legacy"), true},
		"a kept story":         {PlanItem{}, list("story", pinned), list("story", pinned), true},
		"a lost story":         {PlanItem{}, list("story", pinned), list("legacy"), false},
		"a pinned target":      {PlanItem{Format: "story", LegacyReplacements: []core.RequirementReplacement{entry}}, list(""), list("story", pinned), true},
		"another target":       {PlanItem{Format: "story", LegacyReplacements: []core.RequirementReplacement{entry}}, list(""), list("story", moved), false},
		"a missing mapping":    {PlanItem{Format: "story", LegacyReplacements: []core.RequirementReplacement{entry}}, list(""), list("story"), false},
		"an unmentioned entry": {PlanItem{Format: "story"}, list(""), list("story", pinned), false},
	} {
		if got := planStatedMetadata(tc.item, tc.held).matches(tc.stored); got != tc.want {
			t.Errorf("%s: %t, want %t", name, got, tc.want)
		}
	}
}

// Hand-written front matter follows the same rules, and an item without the new
// fields sends what it always sent.
func TestPlanCheckRequirementMetadata(t *testing.T) {
	story := "# Area\n\nProse.\n\n```conveyor:requirements\n- id: REQ-1\n  statement: A story.\n  user_story:\n    as_a: reader\n    i_want: a page\n    so_that: I can read\n  acceptance_criteria:\n    - id: AC-1.1\n      statement: The page shall open.\n```\n"
	full := "legacy_replacements:\n  - {source_id: REQ-1, target_requirement_id: req-area}\n  - {source_id: AC-1.1, target_requirement_id: req-area, target_criterion_id: AC-1.1}\n"
	for name, tc := range map[string]struct{ front, text, want string }{
		"a new story":          {"mode: create\nformat: story\n", story, ""},
		"a complete list":      {"mode: revise\nbase_version: 1\nformat: story\n" + full, story, ""},
		"a list without story": {"mode: create\nformat: story\n", planParentText("req-area"), "needs a user_story"},
		"an unknown format":    {"mode: create\nformat: epic\n", story, "format must be legacy or story"},
		"a target version":     {"mode: revise\nbase_version: 1\nformat: story\nlegacy_replacements:\n  - {source_id: REQ-1, target_requirement_id: req-area, target_version: 2}\n", story, "target_version not found"},
		"a list on a creation": {"mode: create\nformat: story\n" + full, story, "has no old identifiers"},
		"no list":              {"mode: revise\nbase_version: 1\nformat: story\n", story, "has no entry for AC-1.1"},
		"a missing criterion":  {"mode: revise\nbase_version: 1\nformat: story\n" + strings.Replace(full, "target_criterion_id: AC-1.1", "target_criterion_id: AC-1.9", 1), story, "names AC-1.9, which req-area does not have"},
		"a statement target":   {"mode: revise\nbase_version: 1\nformat: story\n" + strings.Replace(full, "target_criterion_id: AC-1.1", "target_criterion_id: REQ-1", 1), story, "names REQ-1, which req-area does not have"},
		"a repeated source":    {"mode: revise\nbase_version: 1\nformat: story\n" + full + "  - {source_id: REQ-1, target_requirement_id: req-area}\n", story, "names REQ-1 more than once"},
	} {
		root := newPlanDraftDir(t)
		writePlanFile(t, root, "requirements/req-area.md", "---\n"+tc.front+"---\n"+tc.text)
		if strings.Contains(tc.front, "revise") {
			writePlanFile(t, root, "requirements/req-area"+planBaseSuffix, planParentText("req-area"))
		}
		lines, err := checkPlanLines(t, root)
		if out := strings.Join(lines, "\n"); (err == nil) != (tc.want == "") || !strings.Contains(out, tc.want) {
			t.Fatalf("%s: err=%v, want %q in\n%s", name, err, tc.want, out)
		}
	}
	// A converted requirement can drop a criterion that its list names.
	root := newPlanDraftDir(t)
	writePlanFile(t, root, "requirements/req-area.md", "---\nmode: revise\nbase_version: 2\nformat: story\n"+full+"---\n"+strings.ReplaceAll(story, "AC-1.1", "AC-1.2"))
	writePlanFile(t, root, "requirements/req-area"+planBaseSuffix, story)
	if lines, err := checkPlanLines(t, root); err != nil {
		t.Fatalf("%v\n%s", err, strings.Join(lines, "\n"))
	}
	root = newPlanDraftDir(t)
	writePlanParentItem(t, root, PlanModeRevise, "req-item")
	draft, _, err := ReadPlanDraft(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	request, err := BuildPlanItemRequest(draft.Items[0])
	if err != nil || len(request.Body) != 1 || request.Body["content"] == nil {
		t.Fatalf("an old item sends %v, err=%v", request.Body, err)
	}
	// This digest is from before the new fields. A change would ask people to
	// approve and push unchanged drafts again.
	if got := planParentDigest(t, root, "req-item"); got != planMigrateOldDigest {
		t.Fatalf("digest=%s", got)
	}
}

const planMigrateOldDigest = "sha256:71a1e289a96a6f56a404c5a103d5023b5ac48eeaa1e32dc14d633d76dc9b368e"

// The push compares a list written by hand with the live tree before posting.
func TestPlanPushRefusesAWrongDescendant(t *testing.T) {
	s, dir := startMigration(t)
	splitWorksheet(t, dir)
	mustPrepare(t, dir)
	for wave, id := range map[string]string{"wave-1": "req-pay"} {
		mustPushPlan(t, filepath.Join(dir, "req-billing", wave), PlanLayerRequirements)
		s.confirm(id, 1)
	}
	mustPushPlan(t, filepath.Join(dir, "req-billing", "wave-2"), PlanLayerRequirements)
	s.confirm("req-receipt", 1)
	// Another person moves a destination out of the old requirement.
	current, err := s.st.GetRequirementVersion(s.ctx, "req-receipt", 1)
	if err != nil {
		t.Fatal(err)
	}
	moved, err := s.st.ProposeRequirementVersion(s.ctx, core.RequirementVersion{RequirementID: "req-receipt", Content: current.Content, Statements: current.Statements,
		Origin: core.RequirementOriginOperator, ParentID: "req-top", ParentIDSet: true, RequirementMetadata: current.RequirementMetadata})
	if err != nil {
		t.Fatal(err)
	}
	s.confirm("req-receipt", moved.Version)
	s.takePosts()
	if out, err := pushPlan(t, filepath.Join(dir, "req-billing", "wave-3"), PlanLayerRequirements); err == nil || !strings.Contains(out, "req-receipt is not below requirement req-billing") {
		t.Fatalf("err=%v\n%s", err, out)
	}
	if posts := s.takePosts(); len(posts) != 0 {
		t.Fatalf("a refused conversion posted %v", posts)
	}
}

const planRetireText = "# Queue\n\nThe queue keeps work.\n\nLinks: DEC-1, DEC-2, DEC-3, DEC-4, DEC-50\n\n## Rules\n\n1. Work stays in order.\n2. A person can stop work,\n   and the queue tells them.\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/queue/**\n```"

func TestPlanMigrateDesignChecklist(t *testing.T) {
	s := planMigrateServer(t)
	s.propose("req-queue", planParentText("req-queue"), true)
	s.propose("req-wait", planParentText("req-wait"), false)
	seedPlanRetirement(t, s)
	dir := newPlanDraftDir(t)
	path := filepath.Join(dir, "component-queue.checklist.yaml")
	run := func() string {
		t.Helper()
		out, err := runPlanCommand(t, "migrate", "design", "component-queue", dir)
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return out
	}
	read := func() planChecklist {
		t.Helper()
		var list planChecklist
		if _, err := readPlanMigrationFile(path, &list); err != nil {
			t.Fatal(err)
		}
		return list
	}
	write := func(list planChecklist) {
		t.Helper()
		data, err := encodePlanMigrationFile(planChecklistHeader, list)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	out := run()
	list := read()
	if len(list.Rows) != 5 || list.Rows[0].Text != "The queue keeps work." || list.Rows[2].Key != "component-queue v1 Rules #1" || !strings.HasSuffix(list.Rows[3].Text, "the queue tells them.") {
		t.Fatalf("rows=%+v", list.Rows)
	}
	// Only one cited decision is active without a link. The others have a link,
	// wait, or were replaced, and a longer number never matches a shorter one.
	if !slices.Equal(list.UnlinkedDecisions, []string{"DEC-2"}) || list.DecisionLinks != "checked" || !strings.Contains(out, "This does not block retirement") || list.Unfinished != 6 {
		t.Fatalf("list=%+v\n%s", list, out)
	}

	list.CoverageReviewed = true
	list.Rows[0].Outcomes = []planRetirementOutcome{{To: "retired", Reason: "It only introduces the design."}}
	list.Rows[1].Outcomes = []planRetirementOutcome{{To: "retired", Reason: "Links end with the design."}}
	list.Rows[2].Outcomes = []planRetirementOutcome{{To: "requirement", ID: "req-queue", Criterion: "AC-1.1"}}
	list.Rows[3].Outcomes = []planRetirementOutcome{{Part: "stop", To: "decision", ID: "DEC-1"}, {Part: "tell", To: "code", Path: "internal/queue", Test: "TestTell", Evidence: "CI run 7"}}
	list.Rows[4].Outcomes = []planRetirementOutcome{{To: "retired", Reason: "The scope ends with the design."}}
	write(list)
	if out = run(); !strings.Contains(out, "The checklist is complete") || !strings.Contains(out, "/system-design?document=component-queue") || read().Unfinished != 0 {
		t.Fatalf("the warning blocked retirement or a destination failed:\n%s", out)
	}

	task := core.Task{ID: "261230-port01", Title: "Port", Body: "Port it.", Repo: "conveyor", State: core.TaskQueued}
	if err := s.st.CreateTask(s.ctx, task); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		outcome planRetirementOutcome
		want    string
	}{
		"pending requirement": {planRetirementOutcome{To: "requirement", ID: "req-wait", Criterion: "AC-1.1"}, "no confirmed version of req-wait has AC-1.1"},
		"absent criterion":    {planRetirementOutcome{To: "requirement", ID: "req-queue", Criterion: "AC-1.7"}, "no confirmed version of req-queue has AC-1.7"},
		"no criterion":        {planRetirementOutcome{To: "requirement", ID: "req-queue"}, "needs id and one criterion"},
		"pending decision":    {planRetirementOutcome{To: "decision", ID: "DEC-3"}, "DEC-3 is proposed, not in effect"},
		"replaced decision":   {planRetirementOutcome{To: "decision", ID: "DEC-4"}, "DEC-4 is superseded, not in effect"},
		"no evidence":         {planRetirementOutcome{To: "code", Path: "internal/queue", Test: "TestTell"}, "code needs path"},
		"open task":           {planRetirementOutcome{To: "code", Path: "internal/queue", Test: "TestTell", Evidence: "CI", Task: task.ID}, "not merged"},
		"no reason":           {planRetirementOutcome{To: "retired"}, "needs a reason"},
		"no destination":      {planRetirementOutcome{To: "somewhere"}, "to must be requirement"},
	} {
		changed := list
		changed.Rows = slices.Clone(list.Rows)
		changed.Rows[2].Outcomes = []planRetirementOutcome{tc.outcome}
		write(changed)
		if out := run(); !strings.Contains(out, tc.want) || !strings.Contains(out, "unfinished: 1 point(s)") {
			t.Fatalf("%s: want %q in\n%s", name, tc.want, out)
		}
	}

	// A new version keeps the work on unchanged text and asks for a new review.
	write(list)
	next := strings.Replace(planRetireText, "Work stays in order.", "Work stays in strict order.", 1)
	version, err := s.st.ProposeSystemDesignVersion(s.ctx, core.SystemDesignVersion{DocumentID: "component-queue", Content: next, Origin: core.SystemDesignOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.st.ConfirmSystemDesignVersion(s.ctx, "component-queue", version.Version); err != nil {
		t.Fatal(err)
	}
	out = run()
	held := read()
	if held.BaseVersion != 2 || held.CoverageReviewed || len(held.Rows[2].Outcomes) != 0 || len(held.Rows[3].Outcomes) != 2 || len(held.Earlier) != 1 || !strings.Contains(out, "changed from v1 to v2") {
		t.Fatalf("list=%+v\n%s", held, out)
	}
	// A removed row comes back, so no rule disappears from the list.
	held.Rows = held.Rows[1:]
	write(held)
	if out = run(); len(read().Rows) != 5 || !strings.Contains(out, "were restored") {
		t.Fatalf("a removed row stayed away:\n%s", out)
	}

	design, err := s.st.GetSystemDesign(s.ctx, "component-queue")
	if err != nil || design.Archived || design.CurrentVersion != 2 {
		t.Fatalf("migrate changed the design: %+v %v", design, err)
	}
	if posts := s.takePosts(); len(posts) != 0 {
		t.Fatalf("migrate posted %v", posts)
	}
}

// Text that only looks like the end of a code block must not hide what follows.
func TestPlanChecklistRowsKeepACodeBlockWhole(t *testing.T) {
	rows := planChecklistRows("component-a", 1, "# A\n\n```\none\n    ```\n# two\n```\n\nAfter.")
	if len(rows) != 2 || !strings.Contains(rows[0].Text, "# two") || rows[1].Text != "After." {
		t.Fatalf("rows=%+v", rows)
	}
}

// A conversion written by hand waits for its parent like a prepared one.
func TestPlanPushHandWrittenConversionWaitsForItsParent(t *testing.T) {
	s, dir := startMigration(t)
	s.propose("req-new-area", planParentText("req-new-area"), false)
	sheet := readWorksheet(t, dir)
	sheet.Stories = []planStory{planTestStory("req-billing", "", "Billing", []string{"REQ-1", "REQ-2", "REQ-3"},
		planStoryCriterion{"AC-1.1", "The page shall list invoices.", []string{"AC-1.1", "AC-2.1", "AC-2.2"}})}
	writeWorksheet(t, dir, sheet)
	mustPrepare(t, dir)
	wave := filepath.Join(dir, "req-billing", "wave-1")
	if err := os.Remove(planMigrationWavePath(wave)); err != nil {
		t.Fatal(err)
	}
	item := filepath.Join(wave, "requirements", "req-billing.md")
	text, err := os.ReadFile(item)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(item, []byte(strings.Replace(string(text), "mode: revise", "mode: revise\nparent_id: req-new-area", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := pushPlan(t, wave, PlanLayerRequirements); err == nil || !strings.Contains(out, "a person must confirm the parent") {
		t.Fatalf("err=%v\n%s", err, out)
	}
	if out, err := pushPlan(t, wave, PlanLayerRequirements, "--confirm"); err == nil || !strings.Contains(err.Error(), "does not apply to a migration draft") {
		t.Fatalf("err=%v\n%s", err, out)
	}
	if posts := s.takePosts(); len(posts) != 0 {
		t.Fatalf("a refused conversion posted %v", posts)
	}
}

// A failed read of the decisions is shown as unknown, never as an empty list,
// and does not stop the checklist.
func TestPlanMigrateDesignWithoutDecisions(t *testing.T) {
	s := planMigrateServer(t)
	seedPlanRetirement(t, s)
	target := os.Getenv("CONVEYOR_ADDR")
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/decisions" {
			http.Error(w, "database is away", http.StatusInternalServerError)
			return
		}
		if r.Method != http.MethodGet {
			t.Errorf("migrate sent %s %s", r.Method, r.URL.Path)
		}
		http.Redirect(w, r, target+r.URL.RequestURI(), http.StatusTemporaryRedirect)
	}))
	t.Cleanup(proxy.Close)
	t.Setenv("CONVEYOR_ADDR", proxy.URL)
	dir := newPlanDraftDir(t)
	out, err := runPlanCommand(t, "migrate", "design", "component-queue", dir)
	if err != nil || !strings.Contains(out, "the list of decisions without a link is unknown") || !strings.Contains(out, "database is away") {
		t.Fatalf("err=%v\n%s", err, out)
	}
	var list planChecklist
	if _, err := readPlanMigrationFile(filepath.Join(dir, "component-queue.checklist.yaml"), &list); err != nil || list.DecisionLinks != "unavailable" || len(list.Rows) != 5 {
		t.Fatalf("list=%+v err=%v", list, err)
	}
}

// seedPlanRetirement stores one active design and the decisions around it.
func seedPlanRetirement(t *testing.T, s *planParentServer) {
	t.Helper()
	if _, _, err := s.st.CreateSystemDesign(s.ctx, core.SystemDesign{ID: "component-queue", Title: "Queue", Category: "Component design"},
		core.SystemDesignVersion{Content: planRetireText, Origin: core.SystemDesignOriginOperator}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.st.ConfirmSystemDesignVersion(s.ctx, "component-queue", 1); err != nil {
		t.Fatal(err)
	}
	for _, decision := range []core.Decision{
		{ID: "DEC-1", Summary: "Linked.", RequirementIDs: []string{"req-billing"}},
		{ID: "DEC-2"}, {ID: "DEC-3"}, {ID: "DEC-4"}, {ID: "DEC-5"}, {ID: "DEC-6", Supersedes: "DEC-4"},
	} {
		decision.Statement, decision.Context, decision.AlternativesRejected, decision.Origin = "Choose.", "Because.", "None fit.", core.DecisionOriginOperator
		if _, err := s.st.ProposeDecision(s.ctx, decision); err != nil {
			t.Fatal(err)
		}
		if decision.ID == "DEC-3" {
			continue
		}
		if _, err := s.st.ConfirmDecision(s.ctx, decision.ID); err != nil {
			t.Fatal(err)
		}
	}
}

// The fake factory ignores the format, as a server from before it does.
func TestPlanPushReportsAServerThatDropsTheFormat(t *testing.T) {
	newPlanFakeFactory(t)
	root := newPlanDraftDir(t)
	story := planTestStory("req-area", "", "Area", nil, planStoryCriterion{ID: "AC-1.1", Statement: "The page shall open."})
	document, err := story.document()
	if err != nil {
		t.Fatal(err)
	}
	writePlanFile(t, root, "requirements/req-area.md", "---\nmode: create\nformat: story\n---\n"+document.Markdown+"\n")
	out, err := pushPlan(t, root, PlanLayerRequirements)
	if err == nil || !strings.Contains(err.Error(), "without the format or the replacements") {
		t.Fatalf("err=%v\n%s", err, out)
	}
	if record := planPushRecord(t, root, "req-area"); record.Phase != PlanPushIntent {
		t.Fatalf("record=%+v, want the intent alone", record)
	}
}
