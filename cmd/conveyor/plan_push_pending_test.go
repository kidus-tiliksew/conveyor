package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// earlierPendingDraft is a one-document draft whose text the test changes
// between pushes, for both kinds that keep a version list.
type earlierPendingDraft struct {
	t                 *testing.T
	f                 *planFakeFactory
	root, layer, id   string
	header, base      string
	createPath, label string
	// past counts the dismissed versions that the factory held before this
	// draft. The helpers number versions from the draft's own first one.
	past int
}

const earlierPendingRevise = "---\nmode: revise\nbase_version: 1\n---\n"

// newEarlierPendingDraft starts a draft that revises a confirmed v1, or that
// creates the document when create is set.
func newEarlierPendingDraft(t *testing.T, kind PlanItemKind, create bool) *earlierPendingDraft {
	t.Helper()
	f := newPlanFakeFactory(t)
	f.allowConfirmDismiss = true
	d := &earlierPendingDraft{t: t, f: f, root: newPlanDraftDir(t), header: earlierPendingRevise}
	if kind == PlanKindRequirement {
		d.layer, d.id, d.createPath, d.label = PlanLayerRequirements, "req-kept", "/v1/requirements", "requirement"
		d.base = planRequirementText("Kept capability", "AC-1.1")
		if create {
			d.header = "---\nmode: create\n---\n"
		} else {
			f.seedRequirement(t, d.id, "Kept capability", 1, 1, d.base)
		}
	} else {
		d.layer, d.id, d.createPath, d.label = PlanLayerSystemDesigns, "feature-kept", "/v1/system-designs", "system-design"
		d.base = planDesignText
		if create {
			// A create item can only reopen a design, never make a new one.
			d.header = "---\nmode: create\ntitle: Revised design\ncategory: Feature design\n---\n"
			f.seedDismissedDesign(d.id, "Revised design")
			d.past = 1
		} else {
			f.seedDesign(d.id, "Revised design", 1, d.base)
		}
	}
	if !create {
		writePlanFile(t, d.root, d.layer+"/"+d.id+".base.md", d.base)
	}
	return d
}

func (d *earlierPendingDraft) text(word string) string {
	return strings.Replace(d.base, "\n\nThe ", "\n\nThe "+word+" ", 1)
}

func (d *earlierPendingDraft) write(word string) {
	d.t.Helper()
	writePlanFile(d.t, d.root, d.layer+"/"+d.id+".md", d.header+d.text(word))
}

// push writes the text and expects it to post as version.
func (d *earlierPendingDraft) push(word string, version int) {
	d.t.Helper()
	d.write(word)
	expectPlanLine(d.t, mustPushPlan(d.t, d.root, d.layer), "posted "+d.id+":", fmt.Sprintf("%s v%d (pending)", d.id, version+d.past))
}

func (d *earlierPendingDraft) dismiss(version int) {
	version += d.past
	if d.layer == PlanLayerRequirements {
		d.f.dismissRequirement(d.id, version)
	} else {
		d.f.dismissDesign(d.id, version)
	}
}

// pushByAnother adds a pending version that this draft did not push.
func (d *earlierPendingDraft) pushByAnother(word string) {
	d.t.Helper()
	d.f.mu.Lock()
	defer d.f.mu.Unlock()
	if d.layer == PlanLayerRequirements {
		requirement := d.f.requirements[d.id]
		version, err := d.f.newRequirementVersion(d.id, len(requirement.versions)+1, d.text(word))
		if err != nil {
			d.t.Fatal(err)
		}
		requirement.versions = append(requirement.versions, version)
		return
	}
	design := d.f.designs[d.id]
	design.versions = append(design.versions, core.SystemDesignVersion{DocumentID: d.id, Version: len(design.versions) + 1, Content: core.NormalizeSystemDesignContent(d.text(word)), Workspace: "demo"})
}

// pending lists the factory's versions that still wait for a decision.
func (d *earlierPendingDraft) pending() []int {
	d.t.Helper()
	kind := PlanKindSystemDesign
	if d.layer == PlanLayerRequirements {
		kind = PlanKindRequirement
	}
	var numbers []int
	for _, version := range b275eeVersions(d.t, d.f, kind, d.id) {
		if version.pending {
			numbers = append(numbers, version.number-d.past)
		}
	}
	return numbers
}

// shift turns the draft's version numbers into those of the factory.
func (d *earlierPendingDraft) shift(versions []int) []int {
	var shifted []int
	for _, version := range versions {
		shifted = append(shifted, version+d.past)
	}
	return shifted
}

// expectRecord lets the test go on, so a drop after it also shows what a wrong
// record leaves waiting.
func (d *earlierPendingDraft) expectRecord(version int, earlier ...int) {
	d.t.Helper()
	record := planPushRecord(d.t, d.root, d.id)
	version, earlier = version+d.past, d.shift(earlier)
	if record.Phase != PlanPushPosted || record.Version != version || !slices.Equal(record.PendingVersions, earlier) {
		d.t.Errorf("record = %+v, want posted v%d with earlier pending versions %v", record, version, earlier)
	}
}

// loseAnswer applies the next post of a version and drops its answer.
func (d *earlierPendingDraft) loseAnswer(word string) {
	d.t.Helper()
	d.f.mu.Lock()
	d.f.dropAnswer[d.createPath+"/"+d.id+"/versions"] = true
	d.f.mu.Unlock()
	d.write(word)
	out, err := pushPlan(d.t, d.root, d.layer)
	if err == nil {
		d.t.Fatalf("push with a lost answer succeeded:\n%s", out)
	}
	expectPlanLine(d.t, out, d.id+": the post got no factory answer")
	if record := planPushRecord(d.t, d.root, d.id); record.Phase != PlanPushIntent {
		d.t.Fatalf("record after the lost answer = %+v, want an intent", record)
	}
}

// refusePost makes the factory refuse one push of the text.
func (d *earlierPendingDraft) refusePost(word string, earlier ...int) {
	d.t.Helper()
	path := d.createPath + "/" + d.id + "/versions"
	d.f.mu.Lock()
	d.f.refuse[path] = planFakeRefusal{http.StatusUnprocessableEntity, "refused text"}
	d.f.mu.Unlock()
	d.write(word)
	if out, err := pushPlan(d.t, d.root, d.layer); err == nil || !strings.Contains(out, "refused text") {
		d.t.Fatalf("push = %v, want the factory's refusal\n%s", err, out)
	}
	if record := planPushRecord(d.t, d.root, d.id); record.Phase != PlanPushIntent || !slices.Equal(record.PendingVersions, d.shift(earlier)) {
		d.t.Fatalf("record after the refusal = %+v, want an intent that keeps %v", record, earlier)
	}
	d.f.mu.Lock()
	delete(d.f.refuse, path)
	d.f.mu.Unlock()
}

// expectLost expects the push of a changed text to stop at the version that can
// be the lost post.
func (d *earlierPendingDraft) expectLost(word string, lost int) {
	d.t.Helper()
	d.expectStop(word, []string{fmt.Sprintf("pending %s v%d can be that push", d.id, lost+d.past), "restore the earlier text", "let its owner"})
	if !slices.Contains(d.pending(), lost) {
		d.t.Fatalf("v%d does not wait any more", lost)
	}
}

// expectAmbiguous expects the push to stop because these versions all have its
// text.
func (d *earlierPendingDraft) expectAmbiguous(word, versions string) {
	d.t.Helper()
	versions = regexp.MustCompile(`v\d+`).ReplaceAllStringFunc(versions, func(version string) string {
		number, _ := strconv.Atoi(version[1:])
		return fmt.Sprintf("v%d", number+d.past)
	})
	d.expectStop(word, []string{d.id + " " + versions + " all have its text", "must be confirmed or dismissed by its owner"})
}

// expectStop expects the push to be refused and to change nothing, and drop to
// stop at the unfinished push without a dismissal.
func (d *earlierPendingDraft) expectStop(word string, message []string) {
	d.t.Helper()
	d.write(word)
	state, waiting := string(readPlanStateBytes(d.t, d.root)), d.pending()
	expectPlanRefusal(d.t, d.f, d.root, d.layer, d.id+": AC-3.13:", message...)
	report := &earlierPendingReport{d: d}
	err := runPlanDrop(d.t.Context(), d.root, []string{d.id}, newPlanConfirmAPI(), report, time.Now)
	if err == nil || !strings.Contains(err.Error(), "recorded intent") || report.reports != 0 || len(d.f.dismissCalls) != 0 {
		d.t.Fatalf("drop beside the lost post = %v, dismissals %v, output %q; want a stop at the unfinished push", err, d.f.dismissCalls, report.text.String())
	}
	if string(readPlanStateBytes(d.t, d.root)) != state || !slices.Equal(d.pending(), waiting) || len(waiting) == 0 {
		d.t.Fatalf("the refused push or drop changed the state, or the waiting versions %v", waiting)
	}
}

// recover restores the text of the lost post and expects its version back.
func (d *earlierPendingDraft) recover(word string, version int) {
	d.t.Helper()
	d.write(word)
	posts := d.f.postCount()
	expectPlanLine(d.t, mustPushPlan(d.t, d.root, d.layer), "recovered "+d.id+":", fmt.Sprintf("%s v%d;", d.id, version+d.past))
	if d.f.postCount() != posts {
		d.t.Fatal("the recovery posted again")
	}
}

// earlierPendingReport notes what still waits when drop reports success.
type earlierPendingReport struct {
	d       *earlierPendingDraft
	text    strings.Builder
	reports int
	waiting []int
}

func (r *earlierPendingReport) Write(data []byte) (int, error) {
	if strings.Contains(string(data), "dropped ") {
		r.reports++
		r.waiting = r.d.pending()
	}
	return r.text.Write(data)
}

// drop drops the item and expects exactly these dismissals, all before the
// report. left are the versions of other people that must still wait.
func (d *earlierPendingDraft) drop(left []int, dismissed ...int) {
	d.t.Helper()
	report := &earlierPendingReport{d: d}
	if err := runPlanDrop(d.t.Context(), d.root, []string{d.id}, newPlanConfirmAPI(), report, time.Now); err != nil {
		d.t.Fatalf("drop: %v\n%s", err, report.text.String())
	}
	if report.text.String() != "dropped "+d.id+"\n" || report.reports != 1 {
		d.t.Fatalf("drop printed %q", report.text.String())
	}
	if !slices.Equal(report.waiting, left) {
		d.t.Fatalf("versions waiting when drop reported success = %v, want %v", report.waiting, left)
	}
	var want []string
	for _, version := range dismissed {
		want = append(want, fmt.Sprintf("%s:%s:v%d", d.label, d.id, version+d.past))
	}
	if !slices.Equal(d.f.dismissCalls, want) {
		d.t.Fatalf("dismissals = %v, want %v", d.f.dismissCalls, want)
	}
}

func eachEarlierPendingKind(t *testing.T, run func(t *testing.T, kind PlanItemKind)) {
	for _, kind := range []PlanItemKind{PlanKindRequirement, PlanKindSystemDesign} {
		t.Run(string(kind), func(t *testing.T) { run(t, kind) })
	}
}

// A push after a dismissal keeps the earlier versions of the draft that still
// wait, so a drop dismisses each of them before it reports success.
func TestPlanPushKeepsEarlierPendingVersions(t *testing.T) {
	eachEarlierPendingKind(t, func(t *testing.T, kind PlanItemKind) {
		t.Run("revision", func(t *testing.T) {
			d := newEarlierPendingDraft(t, kind, false)
			d.push("second", 2)
			d.push("third", 3)
			d.dismiss(3)
			d.push("fourth", 4)
			d.expectRecord(4, 2)
			d.drop(nil, 2, 4)
		})
		t.Run("revision beside a version of another person", func(t *testing.T) {
			d := newEarlierPendingDraft(t, kind, false)
			d.push("second", 2)
			d.pushByAnother("foreign")
			d.push("fourth", 4)
			d.dismiss(4)
			d.push("fifth", 5)
			d.expectRecord(5, 2)
			if waiting := d.pending(); !slices.Equal(waiting, []int{2, 3, 5}) {
				t.Fatalf("waiting versions before the drop = %v, want 2, 3 and 5", waiting)
			}
			d.drop([]int{3}, 2, 5)
		})
		t.Run("new document", func(t *testing.T) {
			d := newEarlierPendingDraft(t, kind, true)
			d.push("first", 1)
			d.push("second", 2)
			d.dismiss(2)
			d.push("third", 3)
			d.expectRecord(3, 1)
			creates, versions := 0, 0
			for _, post := range d.f.postsTo(d.createPath) {
				switch post.Path {
				case d.createPath:
					creates++
				case d.createPath + "/" + d.id + "/versions":
					versions++
				}
			}
			// The first post of a design goes to the document it reopens.
			if creates != 1-d.past || versions != 2+d.past {
				t.Fatalf("posts = %d creates and %d versions, want %d and %d", creates, versions, 1-d.past, 2+d.past)
			}
			d.drop(nil, 1, 3)
		})
		t.Run("earlier version dismissed in between", func(t *testing.T) {
			d := newEarlierPendingDraft(t, kind, false)
			d.push("second", 2)
			d.push("third", 3)
			d.push("fourth", 4)
			d.dismiss(2)
			d.dismiss(4)
			d.push("fifth", 5)
			d.expectRecord(5, 3)
			d.drop(nil, 3, 5)
		})
	})
}

// A failed or incomplete read of the version list stops the push. A shorter
// list would forget a version that still waits.
func TestPlanPushEarlierPendingReadFailures(t *testing.T) {
	eachEarlierPendingKind(t, func(t *testing.T, kind PlanItemKind) {
		for _, failure := range []struct {
			name, want string
			answer     func(w http.ResponseWriter)
		}{
			{"failed read", "500", func(w http.ResponseWriter) { http.Error(w, "read failed", http.StatusInternalServerError) }},
			{"list without the version", "holds no version v2", func(w http.ResponseWriter) { planFakeJSON(w, http.StatusOK, []any{}) }},
		} {
			t.Run(failure.name, func(t *testing.T) {
				d := newEarlierPendingDraft(t, kind, false)
				d.push("second", 2)
				d.push("third", 3)
				d.dismiss(3)
				d.write("fourth")
				before, posts := string(readPlanStateBytes(t, d.root)), d.f.postCount()

				// The first list read finds the dismissed version. The second
				// one looks for the earlier version, and it gets the failure.
				reads := make(chan int, 1)
				reads <- 0
				front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {

					if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/"+d.id+"/versions") {
						read := <-reads + 1
						reads <- read
						if read == 2 {
							failure.answer(w)
							return
						}
					}
					d.f.server.Config.Handler.ServeHTTP(w, r)
				}))
				t.Cleanup(front.Close)
				t.Setenv("CONVEYOR_ADDR", front.URL)
				out, err := pushPlan(t, d.root, d.layer)
				if err == nil || !strings.Contains(err.Error(), failure.want) || !strings.Contains(err.Error(), "nothing posted") {
					t.Fatalf("push = %v, want an error with %q and nothing posted\n%s", err, failure.want, out)
				}
				if read := <-reads; read != 2 {
					t.Fatalf("version list reads = %d, want the push to stop at the second", read)
				}
				if d.f.postCount() != posts || string(readPlanStateBytes(t, d.root)) != before {
					t.Fatal("the failed push posted or changed the state")
				}

				t.Setenv("CONVEYOR_ADDR", d.f.server.URL)
				d.push("fourth", 4)
				d.expectRecord(4, 2)
			})
		}
	})
}

// After a dismissal, the answer to the next post can be lost and the text can
// change. The new text no longer identifies the lost version, so the push stops
// instead of forgetting it.
func TestPlanPushAfterDismissalKeepsLostPost(t *testing.T) {
	eachEarlierPendingKind(t, func(t *testing.T, kind PlanItemKind) {
		t.Run("new document", func(t *testing.T) {
			d := newEarlierPendingDraft(t, kind, true)
			d.push("first", 1)
			d.push("second", 2)
			d.dismiss(2)
			d.loseAnswer("lost")
			d.expectLost("changed", 3)
			d.expectLost("first", 3)
			d.recover("lost", 3)
			d.expectRecord(3, 1)
			d.drop(nil, 1, 3)
		})
		t.Run("revision", func(t *testing.T) {
			d := newEarlierPendingDraft(t, kind, false)
			d.push("second", 2)
			d.push("third", 3)
			d.dismiss(3)
			d.loseAnswer("lost")
			d.expectLost("changed", 4)
			d.expectLost("second", 4)
			d.recover("lost", 4)
			d.expectRecord(4, 2)
			d.drop(nil, 2, 4)
		})
		t.Run("revision without an earlier version", func(t *testing.T) {
			d := newEarlierPendingDraft(t, kind, false)
			d.push("second", 2)
			d.dismiss(2)
			d.loseAnswer("lost")
			d.expectLost("changed", 3)
			d.recover("lost", 3)
			d.expectRecord(3)
			d.drop(nil, 3)
		})
		// A recovery can give the record an older version again, so the
		// dismissed version is not always the newest one.
		t.Run("dismissed version below a listed one", func(t *testing.T) {
			d := newEarlierPendingDraft(t, kind, false)
			d.push("second", 2)
			d.push("third", 3)
			d.refusePost("second", 2, 3)
			d.recover("second", 2)
			d.dismiss(2)
			d.loseAnswer("lost")
			d.expectLost("changed", 4)
			d.recover("lost", 4)
			d.expectRecord(4, 3)
			d.drop(nil, 3, 4)
		})
		// A refused post leaves no version, so the corrected text posts. The
		// dismissal still counts when the answer to that post is lost.
		t.Run("refused post and then a lost one", func(t *testing.T) {
			d := newEarlierPendingDraft(t, kind, false)
			d.push("second", 2)
			d.push("third", 3)
			d.dismiss(3)
			d.refusePost("refused", 2)
			d.loseAnswer("lost")
			d.expectLost("changed", 4)
		})
		t.Run("post that never arrived", func(t *testing.T) {
			d := newEarlierPendingDraft(t, kind, false)
			d.push("second", 2)
			d.push("third", 3)
			d.dismiss(3)
			d.refusePost("refused", 2)
			d.push("changed", 4)
			d.expectRecord(4, 2)
			d.drop(nil, 2, 4)
		})
		// v3 is older than the dismissed v4, so it cannot be the lost post.
		t.Run("older version of another person", func(t *testing.T) {
			d := newEarlierPendingDraft(t, kind, false)
			d.push("second", 2)
			d.pushByAnother("foreign")
			d.push("fourth", 4)
			d.dismiss(4)
			d.refusePost("refused", 2)
			d.push("changed", 5)
			d.expectRecord(5, 2)
			d.drop([]int{3}, 2, 5)
		})
		for _, failure := range []struct {
			name, want string
			status     int
			answer     any
		}{
			{"failed read", "500", http.StatusInternalServerError, "read failed"},
			{"incomplete version list", "holds no version v", http.StatusOK, []any{}},
		} {
			for _, word := range []string{"changed", "lost"} {
				t.Run(failure.name+" with the text "+word, func(t *testing.T) {
					d := newEarlierPendingDraft(t, kind, true)
					d.push("first", 1)
					d.push("second", 2)
					d.dismiss(2)
					d.loseAnswer("lost")
					d.write(word)
					state, posts := string(readPlanStateBytes(t, d.root)), d.f.postCount()
					front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/"+d.id+"/versions") {
							planFakeJSON(w, failure.status, failure.answer)
							return
						}
						d.f.server.Config.Handler.ServeHTTP(w, r)
					}))
					t.Cleanup(front.Close)
					t.Setenv("CONVEYOR_ADDR", front.URL)
					out, err := pushPlan(t, d.root, d.layer)
					if err == nil || !strings.Contains(err.Error(), failure.want) || !strings.Contains(err.Error(), "nothing posted") {
						t.Fatalf("push = %v, want an error with %q and nothing posted\n%s", err, failure.want, out)
					}
					if d.f.postCount() != posts || string(readPlanStateBytes(t, d.root)) != state {
						t.Fatal("the failed push posted or changed the state")
					}
					t.Setenv("CONVEYOR_ADDR", d.f.server.URL)
					d.expectLost("changed", 3)
				})
			}
		}
		t.Run("lost version dismissed", func(t *testing.T) {
			d := newEarlierPendingDraft(t, kind, false)
			d.push("second", 2)
			d.push("third", 3)
			d.dismiss(3)
			d.loseAnswer("lost")
			d.expectLost("changed", 4)
			d.dismiss(4)
			d.push("changed", 5)
			d.expectRecord(5, 2)
			d.drop(nil, 2, 5)
		})
		// The factory does not say who pushed v4. The push neither records nor
		// adopts it, even when the texts are equal, and a drop leaves it.
		t.Run("version of another person", func(t *testing.T) {
			d := newEarlierPendingDraft(t, kind, false)
			d.push("second", 2)
			d.push("third", 3)
			d.dismiss(3)
			d.refusePost("refused", 2)
			d.pushByAnother("foreign")
			d.expectLost("changed", 4)
			d.expectLost("foreign", 4)
			d.push("refused", 5)
			d.expectRecord(5, 2)
			d.drop([]int{4}, 2, 5)
		})
	})
}

// The factory does not say who pushed a version. When the lost post and a
// version of another person have the same text, the push claims neither.
func TestPlanPushAfterDismissalEqualTexts(t *testing.T) {
	// Every case starts with v1 waiting and v2 dismissed.
	for _, tc := range []struct {
		name    string
		text    string
		arrange func(d *earlierPendingDraft)
		// ambiguous lists the versions of the refusal. Without it, the push
		// recovers this version, and the drop makes these dismissals.
		ambiguous string
		recovered int
		dismissed []int
	}{
		{name: "one version", text: "lost", recovered: 3, dismissed: []int{1, 3},
			arrange: func(d *earlierPendingDraft) { d.loseAnswer("lost") }},
		{name: "one version beside another text", text: "lost", recovered: 3, dismissed: []int{1, 3},
			arrange: func(d *earlierPendingDraft) { d.loseAnswer("lost"); d.pushByAnother("foreign") }},
		{name: "two that wait", text: "lost", ambiguous: "v3 (pending), v4 (pending)",
			arrange: func(d *earlierPendingDraft) { d.loseAnswer("lost"); d.pushByAnother("lost") }},
		{name: "older closed and newer waiting", text: "lost", ambiguous: "v3 (closed), v4 (pending)",
			arrange: func(d *earlierPendingDraft) { d.loseAnswer("lost"); d.pushByAnother("lost"); d.dismiss(3) }},
		{name: "older waiting and newer closed", text: "lost", ambiguous: "v3 (pending), v4 (closed)",
			arrange: func(d *earlierPendingDraft) { d.loseAnswer("lost"); d.pushByAnother("lost"); d.dismiss(4) }},
		{name: "all closed", text: "lost", recovered: 4, dismissed: []int{1},
			arrange: func(d *earlierPendingDraft) {
				d.loseAnswer("lost")
				d.pushByAnother("lost")
				d.dismiss(3)
				d.dismiss(4)
			}},
		{name: "listed version and no lost one", text: "first", recovered: 1, dismissed: []int{1},
			arrange: func(d *earlierPendingDraft) { d.refusePost("first", 1) }},
		{name: "listed version and a lost one", text: "first", recovered: 3, dismissed: []int{1, 3},
			arrange: func(d *earlierPendingDraft) { d.loseAnswer("first") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eachEarlierPendingKind(t, func(t *testing.T, kind PlanItemKind) {
				d := newEarlierPendingDraft(t, kind, true)
				d.push("first", 1)
				d.push("second", 2)
				d.dismiss(2)
				tc.arrange(d)
				if tc.ambiguous != "" {
					d.expectAmbiguous(tc.text, tc.ambiguous)
					return
				}
				d.recover(tc.text, tc.recovered)
				d.expectRecord(tc.recovered, 1)
				var left []int
				for _, version := range d.pending() {
					if !slices.Contains(tc.dismissed, version) {
						left = append(left, version)
					}
				}
				d.drop(left, tc.dismissed...)
			})
		})
	}

	// The refusal stays until no version with the text waits. This draft never
	// dismisses v4 of another person.
	t.Run("two that wait are settled", func(t *testing.T) {
		eachEarlierPendingKind(t, func(t *testing.T, kind PlanItemKind) {
			d := newEarlierPendingDraft(t, kind, true)
			d.push("first", 1)
			d.push("second", 2)
			d.dismiss(2)
			d.loseAnswer("lost")
			d.expectLost("changed", 3)
			d.pushByAnother("lost")
			d.expectAmbiguous("lost", "v3 (pending), v4 (pending)")
			if waiting := d.pending(); !slices.Equal(waiting, []int{1, 3, 4}) {
				t.Fatalf("waiting versions after the refusal = %v, want 1, 3 and 4", waiting)
			}
			d.dismiss(3)
			d.expectAmbiguous("lost", "v3 (closed), v4 (pending)")
			d.dismiss(4)
			d.recover("lost", 4)
			d.expectRecord(4, 1)
			d.drop(nil, 1)
		})
	})

	// v3 of another person is older than the dismissed v4, so it is not the
	// lost post, and the push of its text posts a new version.
	for _, refused := range []string{"foreign", "refused"} {
		t.Run("older version of another person after a refused "+refused+" text", func(t *testing.T) {
			eachEarlierPendingKind(t, func(t *testing.T, kind PlanItemKind) {
				d := newEarlierPendingDraft(t, kind, false)
				d.push("second", 2)
				d.pushByAnother("foreign")
				d.push("fourth", 4)
				d.dismiss(4)
				d.refusePost(refused, 2)
				d.push("foreign", 5)
				d.expectRecord(5, 2)
				d.drop([]int{3}, 2, 5)
			})
		})
	}
}

// A draft that was never dismissed posts the changed text after a lost answer,
// also when a version of another person was dismissed.
func TestPlanPushWithoutDismissalPostsAfterLostAnswer(t *testing.T) {
	eachEarlierPendingKind(t, func(t *testing.T, kind PlanItemKind) {
		for _, create := range []bool{false, true} {
			t.Run(fmt.Sprintf("create %t", create), func(t *testing.T) {
				first := 2
				if create {
					first = 1
				}
				d := newEarlierPendingDraft(t, kind, create)
				d.push("earlier", first)
				d.loseAnswer("lost")
				d.push("changed", first+2)
				d.expectRecord(first+2, first)
			})
		}
		t.Run("beside a dismissed version of another person", func(t *testing.T) {
			d := newEarlierPendingDraft(t, kind, false)
			d.push("second", 2)
			d.pushByAnother("foreign")
			d.dismiss(3)
			d.loseAnswer("lost")
			d.push("changed", 5)
			d.expectRecord(5, 2)
		})
	})
}
