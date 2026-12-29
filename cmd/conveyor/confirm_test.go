package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

func runConfirmCommand(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	cmd := newRootCmd()
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

func TestConfirmAndDismissPositionalTargets(t *testing.T) {
	f := newPlanFakeFactory(t)
	f.allowConfirmDismiss = true
	f.requirements["req-1"] = &planFakeRequirement{
		doc: core.Requirement{ID: "req-1", CurrentVersion: 2},
		versions: []core.RequirementVersion{
			{RequirementID: "req-1", Version: 1, Confirmed: true},
			{RequirementID: "req-1", Version: 2, Confirmed: true},
			{RequirementID: "req-1", Version: 3},
		},
	}
	f.designs["component-1"] = &planFakeDesign{
		doc: core.SystemDesign{ID: "component-1", CurrentVersion: 1},
		versions: []core.SystemDesignVersion{
			{DocumentID: "component-1", Version: 1, Confirmed: true},
			{DocumentID: "component-1", Version: 2},
		},
	}
	f.decisions["DEC-5"] = core.Decision{ID: "DEC-5", Status: core.DecisionProposed}
	f.decisions["DEC-6"] = core.Decision{ID: "DEC-6", Status: core.DecisionProposed}

	// Consistent If-Match on both requirement and system-design confirms.
	if out, err := runConfirmCommand(t, "confirm", "requirement", "req-1", "3"); err != nil {
		t.Fatalf("confirm requirement: %v\n%s", err, out)
	}
	if out, err := runConfirmCommand(t, "confirm", "system-design", "component-1", "2"); err != nil {
		t.Fatalf("confirm system-design: %v\n%s", err, out)
	}
	if len(f.ifMatchHeaders) != 2 || f.ifMatchHeaders[0] != "2" || f.ifMatchHeaders[1] != "1" {
		t.Fatalf("ifMatchHeaders = %v, want [2 1]", f.ifMatchHeaders)
	}
	if out, err := runConfirmCommand(t, "confirm", "decision", "DEC-5"); err != nil {
		t.Fatalf("confirm decision: %v\n%s", err, out)
	}
	if out, err := runConfirmCommand(t, "dismiss", "decision", "DEC-6"); err != nil {
		t.Fatalf("dismiss decision: %v\n%s", err, out)
	}
	if f.decisions["DEC-5"].Status != core.DecisionConfirmed {
		t.Fatalf("DEC-5 status = %s, want confirmed", f.decisions["DEC-5"].Status)
	}
	if f.decisions["DEC-6"].Status != core.DecisionDismissed {
		t.Fatalf("DEC-6 status = %s, want dismissed", f.decisions["DEC-6"].Status)
	}
}

func TestConfirmBundleChecksMembersAndDismisses(t *testing.T) {
	var approved, rejected bool
	bundle := core.PlanningBundle{
		ID:     "bundle-1",
		Status: core.PlanningBundlePending,
		Documents: []core.PlanningBundleDocument{
			{Kind: core.PlanningBundleRequirement, ID: "req-1", Version: 1},
			{Kind: core.PlanningBundleDecision, ID: "DEC-9"},
		},
	}
	decStatus := core.DecisionDismissed

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/planning-bundles/bundle-1":
			planFakeJSON(w, http.StatusOK, bundle)
		case "GET /v1/requirements/req-1":
			planFakeJSON(w, http.StatusOK, map[string]any{"requirement": core.Requirement{ID: "req-1", CurrentVersion: 1}})
		case "GET /v1/requirements/req-1/versions":
			planFakeJSON(w, http.StatusOK, []core.RequirementVersion{{RequirementID: "req-1", Version: 1, Confirmed: true}})
		case "GET /v1/decisions/DEC-9":
			planFakeJSON(w, http.StatusOK, core.Decision{ID: "DEC-9", Status: decStatus})
		case "POST /v1/planning-bundles/bundle-1/approve":
			approved = true
			bundle.Status = core.PlanningBundleApproved
			planFakeJSON(w, http.StatusOK, bundle)
		case "POST /v1/planning-bundles/bundle-1/reject":
			rejected = true
			bundle.Status = core.PlanningBundleRejected
			planFakeJSON(w, http.StatusOK, bundle)
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("CONVEYOR_ADDR", srv.URL)
	t.Setenv("CONVEYOR_API_TOKEN", "plan-token")
	t.Setenv("CONVEYOR_WORKSPACE", "demo")

	// Refuses before calling /approve when member DEC-9 is dismissed.
	if out, err := runConfirmCommand(t, "confirm", "bundle", "bundle-1"); err == nil || !strings.Contains(err.Error(), "was dismissed") {
		t.Fatalf("expected dismissed member refusal, got err=%v out=%s", err, out)
	}
	if approved {
		t.Fatal("approve endpoint was called despite dismissed member")
	}

	// Once member is confirmed, approve succeeds.
	decStatus = core.DecisionConfirmed
	if out, err := runConfirmCommand(t, "confirm", "bundle", "bundle-1"); err != nil {
		t.Fatalf("confirm bundle: %v\n%s", err, out)
	}
	if !approved {
		t.Fatal("expected approve endpoint to be called")
	}

	// Dismiss bundle calls /reject.
	if out, err := runConfirmCommand(t, "dismiss", "bundle", "bundle-1"); err != nil {
		t.Fatalf("dismiss bundle: %v\n%s", err, out)
	}
	if !rejected {
		t.Fatal("expected reject endpoint to be called")
	}
}

func TestConfirmDraftLayerOrderStrictBindingAndResume(t *testing.T) {
	f := newPlanFakeFactory(t)
	f.allowConfirmDismiss = true
	root := newPlanFixture(t)
	approveAllPlanItems(t, root)

	// Mutually exclusive with positional args.
	if _, err := runConfirmCommand(t, "confirm", "--draft", root, "decision", "DEC-1"); err == nil {
		t.Fatal("expected error combining --draft and positional args")
	}

	// Refuses when no items in the draft have been pushed yet.
	if _, err := runConfirmCommand(t, "confirm", "--draft", root); err == nil || !strings.Contains(err.Error(), "no posted push record") {
		t.Fatalf("expected unpushed refusal, got %v", err)
	}

	// Partly pushed draft: push requirements only, confirm --draft skips unpushed layers and confirms req-demo.
	mustPushPlan(t, root, PlanLayerRequirements)
	partOut, err := runConfirmCommand(t, "confirm", "--draft", root)
	if err != nil {
		t.Fatalf("confirm --draft partly pushed: %v\n%s", err, partOut)
	}
	expectPlanLine(t, partOut, "confirmed req-demo (req-demo v1)")

	// Push decisions & system-designs, confirming decisions along the way.
	mustPushPlan(t, root, PlanLayerDecisions)
	f.confirmAll()
	mustPushPlan(t, root, PlanLayerSystemDesigns)

	// Reset req-demo & DEC-1 to pending in fake factory to test layer-ordered `confirm --draft` across all 3 layers!
	f.mu.Lock()
	f.requirements["req-demo"].doc.CurrentVersion = 0
	f.requirements["req-demo"].versions[0].Confirmed = false
	decID := planPushRecord(t, root, "draft:dec/use-cli").ServerID
	dec := f.decisions[decID]
	dec.Status = core.DecisionProposed
	f.decisions[decID] = dec
	f.mu.Unlock()

	// Modify req-demo locally -> digest mismatch refuses before any confirm call.
	beforeConfirmCalls := len(f.confirmCalls)
	origReq := readTestDraftFile(t, root, "requirements/req-demo.md")
	writePlanFile(t, root, "requirements/req-demo.md", origReq+"\nEdited.\n")
	if _, err := runConfirmCommand(t, "confirm", "--draft", root); err == nil || !strings.Contains(err.Error(), "changed since push") {
		t.Fatalf("expected digest mismatch refusal, got %v", err)
	}
	if len(f.confirmCalls) != beforeConfirmCalls {
		t.Fatalf("expected 0 new confirm calls on digest mismatch, got %v", f.confirmCalls[beforeConfirmCalls:])
	}

	// Restore req-demo and confirm all 3 layers in order: requirements -> decisions -> system-designs.
	f.confirmCalls = nil
	writePlanFile(t, root, "requirements/req-demo.md", origReq)
	out, err := runConfirmCommand(t, "confirm", "--draft", root)
	if err != nil {
		t.Fatalf("confirm --draft: %v\n%s", err, out)
	}
	wantOrder := []string{
		"requirement:req-demo:v1",
		"decision:" + decID,
		"system-design:feature-demo:v2",
	}
	if len(f.confirmCalls) != len(wantOrder) {
		t.Fatalf("confirmCalls = %v, want %v", f.confirmCalls, wantOrder)
	}
	for i := range wantOrder {
		if f.confirmCalls[i] != wantOrder[i] {
			t.Fatalf("confirmCalls[%d] = %q, want %q", i, f.confirmCalls[i], wantOrder[i])
		}
	}

	// Rerunning confirm --draft skips already-confirmed items cleanly.
	if out2, err := runConfirmCommand(t, "confirm", "--draft", root); err != nil {
		t.Fatalf("rerun confirm --draft: %v\n%s", err, out2)
	} else {
		expectPlanLine(t, out2, "req-demo: req-demo v1 already confirmed")
	}
}

// REQ-3 AC-3.16: `dismiss --draft` checks every item's digest before its first
// request, and dismisses only the exact version each push record names.
func TestDraftDismissRecordedBinding(t *testing.T) {
	kinds := []struct {
		name, layer, prefix string
		kind                PlanItemKind
		// text returns a document whose prose holds sentence.
		text func(title, sentence string) string
		// create is the front matter of a created document.
		create func(title string) string
		seed   func(t *testing.T, f *planFakeFactory, id, title string, contents ...string)
	}{
		{
			"requirement", PlanLayerRequirements, "req-", PlanKindRequirement,
			func(title, sentence string) string {
				return strings.Replace(planRequirementText(title, "AC-1.1"), "\n\n```", "\n\n"+sentence+"\n\n```", 1)
			},
			func(string) string { return "---\nmode: create\n---\n" },
			func(t *testing.T, f *planFakeFactory, id, title string, contents ...string) {
				f.seedRequirement(t, id, title, 1, 1, contents...)
			},
		},
		{
			"system design", PlanLayerSystemDesigns, "feature-", PlanKindSystemDesign,
			func(title, sentence string) string {
				return strings.NewReplacer("Revised design", title, "The design text.", sentence).Replace(planDesignText)
			},
			func(title string) string {
				return "---\nmode: create\ntitle: " + title + "\ncategory: Feature design\n---\n"
			},
			func(_ *testing.T, f *planFakeFactory, id, title string, contents ...string) {
				f.seedDesign(id, title, 1, contents...)
			},
		},
	}
	for _, tc := range kinds {
		dismiss := func(f *planFakeFactory, root string) (string, []string, error) {
			return b275eeRequests(f, func() (string, error) { return runConfirmCommand(t, "dismiss", "--draft", root) })
		}
		dismissPost := func(id string, version int) string {
			return fmt.Sprintf("POST /v1/%s/%s/versions/%d/dismiss", tc.layer, id, version)
		}

		t.Run(tc.name+"/changed item", func(t *testing.T) {
			f := newPlanFakeFactory(t)
			f.allowConfirmDismiss = true
			root := newPlanDraftDir(t)
			alpha, zulu := tc.prefix+"alpha", tc.prefix+"zulu"
			zuluFile := tc.layer + "/" + zulu + ".md"
			writePlanFile(t, root, tc.layer+"/"+alpha+".md", tc.create("Alpha document")+tc.text("Alpha document", "Alpha prose."))
			writePlanFile(t, root, zuluFile, tc.create("Zulu document")+tc.text("Zulu document", "Zulu prose."))
			// A create item can only reopen a design, so each design starts
			// from a dismissed v1.
			first := 1
			if tc.kind == PlanKindSystemDesign {
				first = 2
				f.seedDismissedDesign(alpha, "Alpha document")
				f.seedDismissedDesign(zulu, "Zulu document")
			}
			mustPushPlan(t, root, tc.layer)
			for _, id := range []string{alpha, zulu} {
				if record := planPushRecord(t, root, id); record.Phase != PlanPushPosted || record.ServerID != id || record.Version != first {
					t.Fatalf("%s record = %+v, want posted v%d", id, record, first)
				}
				if held := b275eeVersions(t, f, tc.kind, id); len(held) != first || !held[first-1].pending {
					t.Fatalf("%s factory versions = %+v, want pending v%d", id, held, first)
				}
			}

			original := readTestDraftFile(t, root, zuluFile)
			writePlanFile(t, root, zuluFile, strings.Replace(original, "Zulu prose.", "Zulu prose, edited.", 1))
			items := readPlanFixture(t, root).Items
			if len(items) != 2 || items[0].ID != alpha || items[1].ID != zulu || items[0].Layer != items[1].Layer || alpha >= zulu {
				t.Fatalf("draft items = %+v, want %s before %s in one layer", items, alpha, zulu)
			}
			digests := planDigests(t, root)
			pushedAlpha, pushedZulu := planPushRecord(t, root, alpha).Digest, planPushRecord(t, root, zulu).Digest
			if digests[alpha] != pushedAlpha || digests[zulu] == pushedZulu {
				t.Fatalf("draft digests %v against pushed %s and %s, want only %s changed", digests, pushedAlpha, pushedZulu, zulu)
			}
			out, requests, err := dismiss(f, root)
			if err == nil || !b275eeHasLine(err.Error(), "dismiss --draft: "+zulu+" changed since push", digests[zulu], pushedZulu) {
				t.Errorf("changed zulu: want digest refusal with %s and %s, got error %v\n%s", digests[zulu], pushedZulu, err, out)
			}
			if len(requests) != 0 {
				t.Errorf("changed draft sent requests: %q", requests)
			}

			// The restored draft dismisses both, so the refusal above withheld
			// acts that were possible, and the log records reads and posts.
			writePlanFile(t, root, zuluFile, original)
			out, requests, err = dismiss(f, root)
			if err != nil {
				t.Errorf("dismiss the restored draft: %v\n%s", err, out)
			}
			if posts, want := b275eePosts(requests), []string{dismissPost(alpha, first), dismissPost(zulu, first)}; !slices.Equal(posts, want) {
				t.Errorf("restored draft POSTs = %q, want %q", posts, want)
			}
			firstRead := func(id string) int {
				return slices.IndexFunc(requests, func(request string) bool {
					return strings.HasPrefix(request+"/", "GET /v1/"+tc.layer+"/"+id+"/")
				})
			}
			alphaRead, zuluRead := firstRead(alpha), firstRead(zulu)
			if alphaRead < 0 || zuluRead < alphaRead || slices.Index(requests, dismissPost(alpha, first)) < alphaRead || slices.Index(requests, dismissPost(zulu, first)) < zuluRead {
				t.Errorf("restored draft requests = %q, want each state read before its dismissal, %s first", requests, alpha)
			}
		})

		for _, recorded := range []int{2, 3} {
			t.Run(fmt.Sprintf("%s/records v%d", tc.name, recorded), func(t *testing.T) {
				f := newPlanFakeFactory(t)
				f.allowConfirmDismiss = true
				// The factory's ID differs from the draft's, so a request
				// built from the item ID shows.
				itemID, serverID := tc.prefix+"local", tc.prefix+"server"
				contents := []string{
					tc.text("Server document", "First prose."),
					tc.text("Server document", "Second prose."),
					tc.text("Server document", "Third prose."),
				}
				tc.seed(t, f, serverID, "Server document", contents...)
				root := newPlanDraftDir(t)
				writePlanFile(t, root, tc.layer+"/"+itemID+".md", "---\nmode: revise\nbase_version: 1\n---\n"+contents[recorded-1])
				writePlanFile(t, root, tc.layer+"/"+itemID+".base.md", contents[0])
				record := PlanPushRecord{Digest: planDigests(t, root)[itemID], Phase: PlanPushPosted, ServerID: serverID, Version: recorded}
				if err := SavePlanState(root, PlanState{Pushes: map[string]PlanPushRecord{itemID: record}}); err != nil {
					t.Fatal(err)
				}
				before := b275eeVersions(t, f, tc.kind, serverID)
				if len(before) != 3 || before[0].pending || !before[1].pending || !before[2].pending || before[1].full == before[2].full {
					t.Fatalf("factory versions = %+v, want confirmed v1 and distinct pending v2 and v3", before)
				}

				out, requests, err := dismiss(f, root)
				if err != nil {
					t.Errorf("dismiss v%d: %v\n%s", recorded, err, out)
				}
				want := dismissPost(record.ServerID, record.Version)
				switch posts := b275eePosts(requests); {
				case len(posts) != 1:
					t.Errorf("want exactly one dismissal POST %q, got %q", want, posts)
				case posts[0] == want:
				case !strings.HasPrefix(posts[0], "POST /v1/"+tc.layer+"/"+serverID+"/"):
					t.Errorf("dismissal POST used wrong server ID: %q, want %q", posts[0], want)
				default:
					t.Errorf("dismissal POST used wrong version: %q, want %q", posts[0], want)
				}
				after := b275eeVersions(t, f, tc.kind, serverID)
				if len(after) != 3 {
					t.Fatalf("factory versions after the dismissal = %+v, want 3", after)
				}
				if target := after[recorded-1]; !target.dismissed {
					t.Errorf("recorded v%d was not dismissed: %+v", recorded, target)
				}
				for _, index := range []int{0, 4 - recorded} {
					if after[index] != before[index] {
						t.Errorf("dismissing v%d changed v%d: %+v, want %+v", recorded, index+1, after[index], before[index])
					}
				}
			})
		}
	}
}

func readTestDraftFile(t *testing.T, root, rel string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
