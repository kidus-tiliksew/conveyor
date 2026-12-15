package main

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

// Planning draft task items with branch and consolidation (req-crates
// AC-7.8; req-task-branch-assignment AC-2.13).

// TestPlanConsolidationCheck: plan check refuses each branch and
// consolidation value that the draft alone can judge, names the item, and
// accepts the valid forms.
func TestPlanConsolidationCheck(t *testing.T) {
	for _, tc := range []struct {
		name, frontMatter, want string
	}{
		{"omitted", "", ""},
		{"consolidation of a crate", "crate: crate-a\nconsolidation: true\n", ""},
		{"consolidation with every field", "crate: crate-a\nconsolidation: true\nbranch: release/a\nbase_branch: stable\n", ""},
		{"consolidation false without a crate", "consolidation: false\n", ""},
		{"a branch alone", "branch: feature/a\n", ""},
		{"a quoted number", "branch: \"2026\"\n", ""},
		{"consolidation without a crate", "consolidation: true\n", "consolidation needs a crate"},
		{"consolidation as text", "crate: crate-a\nconsolidation: \"true\"\n", "consolidation must be true or false"},
		{"consolidation null", "crate: crate-a\nconsolidation:\n", "consolidation must be true or false"},
		{"consolidation list", "crate: crate-a\nconsolidation: [true]\n", "consolidation must be true or false"},
		{"empty branch", "branch: \"\"\n", "branch must name one branch"},
		{"blank branch", "branch: \"  \"\n", "branch must name one branch"},
		{"null branch", "branch:\n", "branch must be a string"},
		{"numeric branch", "branch: 2026\n", "branch must be a string"},
		{"list branch", "branch: [a, b]\n", "branch must be a string"},
		{"illegal branch", "branch: bad..name\n", "not a legal git branch name"},
		{"generated branch", "branch: conveyor/task-261118-aaaaaa\n", "reserved for generated assignments"},
		{"branch equal to the base", "branch: stable\nbase_branch: stable\n", "branch and base_branch are both stable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := newPlanFixture(t)
			writePlanFile(t, root, "tasks/train.md", "---\nrepo: conveyor\n"+tc.frontMatter+"---\nShip req-demo AC-1.1.\n")
			lines, err := checkPlanLines(t, root)
			refusal := ""
			for _, line := range lines {
				if strings.HasPrefix(line, "draft:task/train: ") {
					refusal += line + "\n"
				}
			}
			if tc.want == "" {
				if err != nil || refusal != "" {
					t.Fatalf("check err=%v lines=%v, want no refusal", err, lines)
				}
				return
			}
			if err == nil || !strings.Contains(refusal, tc.want) {
				t.Fatalf("check err=%v lines=%v, want %q for draft:task/train", err, lines, tc.want)
			}
		})
	}
}

// TestPlanConsolidationCheckRefusesTwoForOneCrate: two items of one draft
// cannot both be the consolidation task of one crate, and items of different
// crates can.
func TestPlanConsolidationCheckRefusesTwoForOneCrate(t *testing.T) {
	for crate, refused := range map[string]bool{"crate-a": true, "crate-b": false} {
		root := newPlanFixture(t)
		writePlanFile(t, root, "tasks/a-first.md", "---\nrepo: conveyor\ncrate: crate-a\nconsolidation: true\n---\nShip req-demo AC-1.1.\n")
		writePlanFile(t, root, "tasks/b-second.md", "---\nrepo: conveyor\ncrate: "+crate+"\nconsolidation: true\n---\nShip req-demo AC-1.1.\n")
		lines, err := checkPlanLines(t, root)
		text := strings.Join(lines, "\n")
		if got := err != nil && strings.Contains(text, "draft:task/b-second: "+planRuleConsolidation+": draft:task/a-first is already"); got != refused {
			t.Fatalf("second item in %s: err=%v lines=%v, want refused %v", crate, err, lines, refused)
		}
	}
}

// TestPlanConsolidationRequestAndDigest: the two fields travel only when the
// item states them, so an item without them keeps its request and digest, and
// the digest covers each stated value.
func TestPlanConsolidationRequestAndDigest(t *testing.T) {
	read := func(frontMatter string) PlanItem {
		t.Helper()
		root := newPlanDraftDir(t)
		writePlanFile(t, root, "tasks/plain.md", "---\nrepo: conveyor\nrequirement_ids: [req-demo]\nmerge_approval: false\n"+frontMatter+"---\nShip req-demo AC-1.1.\n")
		draft, diagnostics, err := ReadPlanDraft(context.Background(), root)
		if err != nil || len(draft.Items) != 1 || len(diagnostics) != 0 {
			t.Fatalf("read draft: %v %v", diagnostics, err)
		}
		return draft.Items[0]
	}
	// The digest of this file before the fields existed, as
	// TestPlanCrateRequestAndDigest pins it.
	const earlierDigest = "sha256:6a977ea074376039383f82dba6e510170653d977e291c5a09b060683e38fbb9a"
	digests := map[string]string{}
	for _, tc := range []struct {
		frontMatter           string
		branch, consolidation any
	}{
		{"", nil, nil},
		{"crate: crate-a\n", nil, nil},
		{"crate: crate-a\nconsolidation: false\n", nil, false},
		{"crate: crate-a\nconsolidation: true\n", nil, true},
		{"crate: crate-a\nconsolidation: true\nbranch: ' release/a '\n", "release/a", true},
		{"crate: crate-a\nconsolidation: true\nbranch: release/b\n", "release/b", true},
	} {
		item := read(tc.frontMatter)
		request, err := BuildPlanItemRequest(item)
		if err != nil {
			t.Fatal(err)
		}
		if request.Body["branch"] != tc.branch || request.Body["consolidation"] != tc.consolidation {
			t.Fatalf("%q sends %v", tc.frontMatter, request.Body)
		}
		for _, field := range []string{"branch", "consolidation"} {
			if value, sent := request.Body[field]; sent && value == nil {
				t.Fatalf("%q sends a null %s", tc.frontMatter, field)
			}
		}
		digest, err := PlanItemDigest(item)
		if err != nil {
			t.Fatal(err)
		}
		if earlier, ok := digests[digest]; ok {
			t.Fatalf("%q and %q share digest %s", tc.frontMatter, earlier, digest)
		}
		digests[digest] = tc.frontMatter
	}
	if digests[earlierDigest] != "" || len(digests) != 6 {
		t.Fatalf("digests = %v, want %s for the item without the fields", digests, earlierDigest)
	}
	if _, ok := digests[earlierDigest]; !ok {
		t.Fatalf("an item without the fields changed its digest: %v", digests)
	}
}

// TestPlanConsolidationPush: push posts both fields with crate_id, posts
// neither for an item without them, and reports the server's refusal of a
// crate that is already consolidated.
func TestPlanConsolidationPush(t *testing.T) {
	draft := func(t *testing.T, f *planFakeFactory) string {
		t.Helper()
		f.crates["crate-open"] = "open"
		root := newPlanFixture(t)
		writePlanFile(t, root, "tasks/a-leaf.md", "---\nrepo: conveyor\ncrate: crate-open\n---\nShip req-demo AC-1.1 for a-leaf.\n")
		writePlanFile(t, root, "tasks/b-train.md", "---\nrepo: conveyor\ncrate: crate-open\nconsolidation: true\nbranch: release/train\n---\nShip req-demo AC-1.1 for b-train.\n")
		approveAllPlanItems(t, root)
		pushPlanThrough(t, f, root, PlanLayerTasks)
		return root
	}
	t.Run("accepted", func(t *testing.T) {
		f := newPlanFakeFactory(t)
		mustPushPlan(t, draft(t, f), PlanLayerTasks)
		byItem := map[string]map[string]any{}
		for _, post := range f.postsTo("/v1/tasks") {
			for _, name := range []string{"a-leaf", "b-train"} {
				if strings.Contains(post.IntakeKey, ":draft:task/"+name+":") {
					byItem[name] = post.Body
				}
			}
		}
		train, leaf := byItem["b-train"], byItem["a-leaf"]
		if train["crate_id"] != "crate-open" || train["consolidation"] != true || train["branch"] != "release/train" || train["base_branch"] != nil {
			t.Fatalf("consolidation item posted %v", train)
		}
		if leaf["crate_id"] != "crate-open" || leaf["consolidation"] != nil || leaf["branch"] != nil {
			t.Fatalf("ordinary item posted %v", leaf)
		}
	})
	t.Run("refused by the server", func(t *testing.T) {
		f := newPlanFakeFactory(t)
		root := draft(t, f)
		f.refuse["/v1/tasks"] = planFakeRefusal{status: http.StatusConflict, message: "crate crate-open already names consolidation task 261118-aaaaaa"}
		out, err := pushPlan(t, root, PlanLayerTasks)
		if err == nil || !strings.Contains(out+err.Error(), "already names consolidation task 261118-aaaaaa") {
			t.Fatalf("push err=%v out=%s, want the server's reason", err, out)
		}
	})
}
