package main

import (
	"context"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// Planning draft task items with an explicit title and a plan review seat
// count, and approve --all-tasks (req-intake-and-triage AC-1.3;
// req-task-plan-state AC-2.7; req-local-planning AC-2.6; DEC-176).

// TestPlanTitleAndSeatsCheck: plan check refuses each title and seat count
// that the draft alone can judge, names the item, and accepts the valid forms.
func TestPlanTitleAndSeatsCheck(t *testing.T) {
	const plan, none = true, false
	for _, tc := range []struct {
		name, frontMatter string
		plan              bool
		want              string
	}{
		{"omitted", "", none, ""},
		{"a title", "title: Ship the train\n", none, ""},
		{"a quoted number", "title: \"2026\"\n", none, ""},
		{"a block title with one line", "title: |\n  Ship the train\n", none, ""},
		{"200 bytes", "title: " + strings.Repeat("é", 100) + "\n", none, ""},
		{"201 bytes", "title: " + strings.Repeat("é", 100) + "a\n", none, "title must be at most 200 bytes, not 201"},
		{"empty title", "title: \"\"\n", none, "title must not be empty"},
		{"blank title", "title: \"  \"\n", none, "title must not be empty"},
		{"null title", "title:\n", none, "title must be a string"},
		{"numeric title", "title: 2026\n", none, "title must be a string"},
		{"list title", "title: [a, b]\n", none, "title must be a string"},
		{"two lines", "title: \"a\\nb\"\n", none, "title must be one line"},
		{"carriage return", "title: \"a\\rb\"\n", none, "title must be one line"},
		{"seats", "plan_review_seats: 2\n", plan, ""},
		{"alias", "review_seats: 2\n", plan, ""},
		{"equal aliases", "plan_review_seats: 2\nreview_seats: 2\n", plan, ""},
		{"the largest count", "plan_review_seats: " + strconv.Itoa(math.MaxInt32) + "\n", plan, ""},
		{"disagreeing aliases", "plan_review_seats: 2\nreview_seats: 3\n", plan, "plan_review_seats 2 disagrees with review_seats 3"},
		{"seats without a plan", "plan_review_seats: 2\n", none, "plan_review_seats applies only with a plan file tasks/train.plan.md"},
		{"zero seats", "plan_review_seats: 0\n", plan, "plan_review_seats must be an integer from 1"},
		{"too many seats", "review_seats: " + strconv.Itoa(math.MaxInt32+1) + "\n", plan, "plan_review_seats must be an integer from 1"},
		{"null seats", "plan_review_seats:\n", plan, "plan_review_seats must be an integer"},
		{"text seats", "plan_review_seats: \"2\"\n", plan, "plan_review_seats must be an integer"},
		{"fractional seats", "review_seats: 2.5\n", plan, "review_seats must be an integer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := newPlanFixture(t)
			writePlanFile(t, root, "tasks/train.md", "---\nrepo: conveyor\n"+tc.frontMatter+"---\nShip req-demo AC-1.1.\n")
			if tc.plan {
				writePlanFile(t, root, "tasks/train.plan.md", planFixturePlan)
			}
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

// TestPlanTitleAndSeatsRequestAndDigest: title and plan_review_seats travel
// only when the front matter states them, and the digest covers each stated
// value. An item without them keeps the digest it had before the fields
// existed, also when its body starts with a heading. The digest reads the
// request and not the plan rules, so a plan file written before plans opened
// with What changes keeps its earlier digest (req-readable-agent-text AC-2.4).
func TestPlanTitleAndSeatsRequestAndDigest(t *testing.T) {
	const heading, plain = "# Ship the train\n\nShip req-demo AC-1.1.\n", "Ship req-demo AC-1.1.\n"
	const plan = "## What changes\n\nThe train ships.\n\n## Approach\n\nShip it.\n\n## Files touched\n\n- cmd/check.go\n\n## Ordering\n\n1. Ship.\n\n## Risks\n\nNone.\n\n## Done criteria\n\n- It ships.\n"
	const earlierPlan = "# Plan\n\n## Approach\n\nShip it.\n\n## Files touched\n\n- cmd/check.go\n\n## Ordering\n\n1. Ship.\n\n## Risks\n\nNone.\n\n## Done criteria\n\n- It ships.\n"
	// Each digest is the SHA-256 of the canonical request of the release
	// before the fields existed. TestPlanCrateRequestAndDigest pins the first.
	// headingPlanDigest is the canonical request of the plan that opens with
	// What changes. earlierPlanDigest is the request digest the earlier plan
	// file had, kept as a historical request check.
	const (
		plainDigest       = "sha256:6a977ea074376039383f82dba6e510170653d977e291c5a09b060683e38fbb9a"
		headingDigest     = "sha256:20a7888c7f168c0e526efbdc98921c62569240f497ec8065dfdbc60e8fd721f1"
		headingPlanDigest = "sha256:3bb88f5e01afd49f8231a9160b080b07d56545ea41b3c94e03eb5544830baf81"
		earlierPlanDigest = "sha256:18cda0214b95c5f93d4513f27560fb06ee188a6dc916a254f11b5fc3e96f834b"
	)
	digests := map[string]string{}
	for _, tc := range []struct {
		name, frontMatter, body, plan string
		title, seats                  any
		digest                        string
	}{
		{"no fields", "", plain, "", nil, nil, plainDigest},
		{"no fields, heading", "", heading, "", nil, nil, headingDigest},
		{"no fields, heading and plan", "", heading, plan, nil, nil, headingPlanDigest},
		{"no fields, heading and earlier plan", "", heading, earlierPlan, nil, nil, earlierPlanDigest},
		{"title", "title: '  Ship the train  '\n", heading, "", "Ship the train", nil, ""},
		{"another title", "title: Ship the bus\n", heading, "", "Ship the bus", nil, ""},
		{"title and plan", "title: Ship the train\n", heading, plan, "Ship the train", nil, ""},
		{"seats", "plan_review_seats: 2\n", heading, plan, nil, 2, ""},
		{"other seats", "review_seats: 3\n", heading, plan, nil, 3, ""},
	} {
		root := newPlanDraftDir(t)
		writePlanFile(t, root, "tasks/plain.md", "---\nrepo: conveyor\nrequirement_ids: [req-demo]\nmerge_approval: false\n"+tc.frontMatter+"---\n"+tc.body)
		if tc.plan != "" {
			writePlanFile(t, root, "tasks/plain.plan.md", tc.plan)
		}
		draft, diagnostics, err := ReadPlanDraft(context.Background(), root)
		if err != nil || len(draft.Items) != 1 || len(diagnostics) != 0 {
			t.Fatalf("%s: read draft: %v %v", tc.name, diagnostics, err)
		}
		request, err := BuildPlanItemRequest(draft.Items[0])
		if err != nil {
			t.Fatal(err)
		}
		for field, want := range map[string]any{"title": tc.title, "plan_review_seats": tc.seats} {
			if got, sent := request.Body[field]; got != want || sent != (want != nil) {
				t.Fatalf("%s: %s = %v sent=%t, want %v", tc.name, field, got, sent, want)
			}
		}
		if _, sent := request.Body["review_seats"]; sent || request.Body["body"] != strings.TrimSpace(tc.body) {
			t.Fatalf("%s: request = %v", tc.name, request.Body)
		}
		digest, err := PlanItemDigest(draft.Items[0])
		if err != nil {
			t.Fatal(err)
		}
		if tc.digest != "" && digest != tc.digest {
			t.Fatalf("%s: digest = %s, want %s", tc.name, digest, tc.digest)
		}
		if earlier, ok := digests[digest]; ok {
			t.Fatalf("%s and %s share digest %s", tc.name, earlier, digest)
		}
		digests[digest] = tc.name
	}
}

// TestPlanTitleCitationIsResolved: a draft-local ID in a title follows the
// citation rules of the other pushed fields.
func TestPlanTitleCitationIsResolved(t *testing.T) {
	root := newPlanFixture(t)
	writePlanFile(t, root, "tasks/train.md", "---\nrepo: conveyor\ntitle: Follow draft:dec/missing\n---\nShip req-demo AC-1.1.\n")
	expectPlanFailure(t, root, "draft:task/train: AC-1.6: ", "draft:dec/missing")
}

// TestPlanTitleBoundCoversCitations: the bound applies to the title that push
// sends. A task ID is 13 bytes, so a short draft-local ID grows and a long one
// shrinks. A decision that has a server ID counts at that length. A refused
// title stops the layer before its first post.
func TestPlanTitleBoundCoversCitations(t *testing.T) {
	if len(core.NewTaskID()) != len(planTaskIDStandIn) {
		t.Fatalf("a task ID has %d bytes, the stand-in %d", len(core.NewTaskID()), len(planTaskIDStandIn))
	}
	for _, tc := range []struct {
		name, title, decision string
		refused               bool
	}{
		{"a task ID that fits", "draft:task/a " + strings.Repeat("x", 186), "", false},
		{"a task ID that grows past the bound", "draft:task/a " + strings.Repeat("x", 187), "", true},
		{"a long name that shrinks to the bound", "draft:task/" + strings.Repeat("n", 40) + " " + strings.Repeat("x", 186), "", false},
		{"a long name that stays too long", "draft:task/" + strings.Repeat("n", 40) + " " + strings.Repeat("x", 187), "", true},
		{"an unposted decision", "draft:dec/use-cli " + strings.Repeat("x", 194), "", false},
		{"a posted decision that fits", "draft:dec/use-cli " + strings.Repeat("x", 192), "DEC-176", false},
		{"a posted decision that is too long", "draft:dec/use-cli " + strings.Repeat("x", 193), "DEC-176", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := newPlanFixture(t)
			for _, name := range []string{"a", strings.Repeat("n", 40)} {
				writePlanFile(t, root, "tasks/"+name+".md", "---\nrepo: conveyor\n---\nShip req-demo AC-1.1.\n")
			}
			writePlanFile(t, root, "tasks/train.md", "---\nrepo: conveyor\ntitle: "+tc.title+"\n---\nShip req-demo AC-1.1.\n")
			if tc.decision != "" {
				if err := SavePlanState(root, PlanState{Pushes: map[string]PlanPushRecord{"draft:dec/use-cli": {Phase: PlanPushPosted, ServerID: tc.decision}}}); err != nil {
					t.Fatal(err)
				}
			}
			lines, err := checkPlanLines(t, root)
			refused := strings.Contains(strings.Join(lines, "\n"), "draft:task/train: "+planRuleTitle+": title must be at most 200 bytes, not 201 after push replaces its draft-local IDs")
			if refused != tc.refused || (err != nil) != tc.refused {
				t.Fatalf("err=%v lines=%v, want refused=%t", err, lines, tc.refused)
			}
		})
	}

	f := newPlanFakeFactory(t)
	root := newPlanFixture(t)
	writePlanFile(t, root, "tasks/a.md", "---\nrepo: conveyor\n---\nShip req-demo AC-1.1.\n")
	pushPlanThrough(t, f, root, PlanLayerTasks)
	writePlanFile(t, root, "tasks/train.md", "---\nrepo: conveyor\ntitle: draft:task/a "+strings.Repeat("x", 187)+"\n---\nShip req-demo AC-1.1.\n")
	if out, err := pushPlan(t, root, PlanLayerTasks); err == nil || len(f.postsTo("/v1/tasks")) != 0 {
		t.Fatalf("push err=%v posts=%d out=%s, want a refusal before the first post", err, len(f.postsTo("/v1/tasks")), out)
	}
}

// TestPlanTitleAndSeatsPush: push sends both fields in the task request.
func TestPlanTitleAndSeatsPush(t *testing.T) {
	f := newPlanFakeFactory(t)
	root := newPlanFixture(t)
	writePlanFile(t, root, "tasks/train.md", "---\nrepo: conveyor\ntitle: Ship the train\nreview_seats: 2\n---\nShip req-demo AC-1.1.\n")
	writePlanFile(t, root, "tasks/train.plan.md", planFixturePlan)
	if out, err := runPlanCommand(t, "approve", root, "--all-tasks"); err != nil {
		t.Fatalf("approve: %v\n%s", err, out)
	}
	pushPlanThrough(t, f, root, PlanLayerTasks)
	mustPushPlan(t, root, PlanLayerTasks)
	titles := 0
	for _, post := range f.postsTo("/v1/tasks") {
		if strings.Contains(post.IntakeKey, ":draft:task/train:") {
			if post.Body["title"] != "Ship the train" || post.Body["plan_review_seats"] != float64(2) || post.Body["review_seats"] != nil || post.Body["plan_approved"] != true {
				t.Fatalf("titled item posted %v", post.Body)
			}
			titles++
		} else if post.Body["title"] != nil || post.Body["plan_review_seats"] != nil {
			t.Fatalf("item without the fields posted %v", post.Body)
		}
	}
	if titles != 1 {
		t.Fatalf("titled posts = %d, want 1", titles)
	}
}

// planStateText is the draft state file, or "" when there is none.
func planStateText(t *testing.T, root string) string {
	t.Helper()
	data, err := os.ReadFile(planStatePath(root))
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// TestPlanApproveAllTasks: --all-tasks approves every task with a plan file at
// its current digest, and no other item (req-local-planning AC-2.6).
func TestPlanApproveAllTasks(t *testing.T) {
	root := newPlanFixture(t)
	for _, name := range []string{"build", "train"} {
		if name == "train" {
			writePlanFile(t, root, "tasks/train.md", "---\nrepo: conveyor\n---\nShip req-demo AC-1.1.\n")
		}
		writePlanFile(t, root, "tasks/"+name+".plan.md", planFixturePlan)
	}
	approve := func() {
		t.Helper()
		digests := planDigests(t, root)
		out, err := runPlanCommand(t, "approve", root, "--all-tasks")
		if err != nil {
			t.Fatalf("approve --all-tasks: %v\n%s", err, out)
		}
		var approved []string
		for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
			if strings.HasPrefix(line, "approved ") {
				approved = append(approved, strings.TrimPrefix(line, "approved "))
			}
		}
		slices.Sort(approved)
		if want := []string{"draft:task/build@" + digests["draft:task/build"], "draft:task/train@" + digests["draft:task/train"]}; !slices.Equal(approved, want) {
			t.Fatalf("approved %v, want %v", approved, want)
		}
		for id, state := range planStatusStates(t, root) {
			if planned := id == "draft:task/build" || id == "draft:task/train"; (state == "approved") != planned {
				t.Fatalf("%s is %s after --all-tasks", id, state)
			}
		}
	}
	approve()
	// A changed plan loses its approval, and a second run takes the new digest.
	writePlanFile(t, root, "tasks/train.plan.md", strings.Replace(planFixturePlan, "None.", "A slow check.", 1))
	if state := planStatusStates(t, root)["draft:task/train"]; state == "approved" {
		t.Fatal("a changed plan stayed approved")
	}
	approve()
}

// TestPlanApproveAllTasksRecordsNothingOnFailure: mixed arguments, one check
// failure anywhere in the draft, and a draft with no task plan each exit
// non-zero and leave the state file as it was (req-local-planning AC-2.6).
func TestPlanApproveAllTasksRecordsNothingOnFailure(t *testing.T) {
	for _, tc := range []struct {
		name   string
		files  map[string]string
		pair   bool
		output string
		want   string
	}{
		{name: "an explicit pair", pair: true, want: "--all-tasks takes no <item-id>@<digest> argument"},
		{name: "a failing requirement", files: map[string]string{"requirements/req-demo.md": "No title here.\n"}, output: "req-demo: ", want: "no approval recorded"},
		{name: "a failing task without a plan", files: map[string]string{"tasks/docs.md": "---\nrepo: \"\"\n---\nShip req-demo AC-1.1.\n"}, output: "draft:task/docs: AC-1.9: ", want: "no approval recorded"},
		{name: "an unreadable item", files: map[string]string{"tasks/docs.md": "---\nunknown_field: 1\n---\nBody.\n"}, output: "draft:task/docs: ", want: "no approval recorded"},
		{name: "an orphan plan", files: map[string]string{"tasks/lonely.plan.md": planFixturePlan}, output: "draft:task/lonely: ", want: "no approval recorded"},
		{name: "an invalid plan", files: map[string]string{"tasks/build.plan.md": "# Plan\n"}, output: "draft:task/build: ", want: "no approval recorded"},
		{name: "no task plan", files: map[string]string{"tasks/build.plan.md": ""}, want: "no task has an execution plan file"},
	} {
		for _, recorded := range []bool{false, true} {
			t.Run(tc.name+map[bool]string{false: " before any approval", true: " after an approval"}[recorded], func(t *testing.T) {
				root := newPlanFixture(t)
				writePlanFile(t, root, "tasks/build.plan.md", planFixturePlan)
				pair := "draft:task/build@" + planDigests(t, root)["draft:task/build"]
				if recorded {
					if out, err := runPlanCommand(t, "approve", root, "draft:dec/use-cli@"+planDigests(t, root)["draft:dec/use-cli"]); err != nil {
						t.Fatalf("approve: %v\n%s", err, out)
					}
				}
				for name, text := range tc.files {
					if text == "" {
						if err := os.Remove(root + "/" + name); err != nil {
							t.Fatal(err)
						}
						continue
					}
					writePlanFile(t, root, name, text)
				}
				before := planStateText(t, root)
				args := []string{"approve", root, "--all-tasks"}
				if tc.pair {
					args = append(args, pair)
				}
				out, err := runPlanCommand(t, args...)
				if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(out, tc.output) || strings.Contains(out, "approved ") {
					t.Fatalf("err=%v out=%s, want %q and %q", err, out, tc.want, tc.output)
				}
				if after := planStateText(t, root); after != before {
					t.Fatalf("the state file changed:\n%s\nwas\n%s", after, before)
				}
			})
		}
	}
	if _, err := runPlanCommand(t, "approve", newPlanFixture(t)); err == nil || !strings.Contains(err.Error(), "--all-tasks") {
		t.Fatalf("approve with no item: %v, want the two forms named", err)
	}
	if _, err := runPlanCommand(t, "approve"); err == nil {
		t.Fatal("approve without a draft directory passed")
	}
}
