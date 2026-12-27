package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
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
			d.header = "---\nmode: create\ntitle: Revised design\ncategory: Feature design\n---\n"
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
	expectPlanLine(d.t, mustPushPlan(d.t, d.root, d.layer), "posted "+d.id+":", fmt.Sprintf("%s v%d (pending)", d.id, version))
}

func (d *earlierPendingDraft) dismiss(version int) {
	if d.layer == PlanLayerRequirements {
		d.f.dismissRequirement(d.id, version)
	} else {
		d.f.dismissDesign(d.id, version)
	}
}

// pushByAnother adds a pending version that this draft did not push.
func (d *earlierPendingDraft) pushByAnother() {
	d.t.Helper()
	d.f.mu.Lock()
	defer d.f.mu.Unlock()
	if d.layer == PlanLayerRequirements {
		requirement := d.f.requirements[d.id]
		version, err := d.f.newRequirementVersion(d.id, len(requirement.versions)+1, d.text("foreign"))
		if err != nil {
			d.t.Fatal(err)
		}
		requirement.versions = append(requirement.versions, version)
		return
	}
	design := d.f.designs[d.id]
	design.versions = append(design.versions, core.SystemDesignVersion{DocumentID: d.id, Version: len(design.versions) + 1, Content: core.NormalizeSystemDesignContent(d.text("foreign")), Workspace: "demo"})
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
			numbers = append(numbers, version.number)
		}
	}
	return numbers
}

// expectRecord lets the test go on, so a drop after it also shows what a wrong
// record leaves waiting.
func (d *earlierPendingDraft) expectRecord(version int, earlier ...int) {
	d.t.Helper()
	record := planPushRecord(d.t, d.root, d.id)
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
func (d *earlierPendingDraft) refusePost(word string) {
	d.t.Helper()
	path := d.createPath + "/" + d.id + "/versions"
	d.f.mu.Lock()
	d.f.refuse[path] = planFakeRefusal{http.StatusUnprocessableEntity, "refused text"}
	d.f.mu.Unlock()
	d.write(word)
	if out, err := pushPlan(d.t, d.root, d.layer); err == nil || !strings.Contains(out, "refused text") {
		d.t.Fatalf("push = %v, want the factory's refusal\n%s", err, out)
	}
	if record := planPushRecord(d.t, d.root, d.id); record.Phase != PlanPushIntent || !slices.Equal(record.PendingVersions, []int{2}) {
		d.t.Fatalf("record after the refusal = %+v, want an intent that keeps v2", record)
	}
	d.f.mu.Lock()
	delete(d.f.refuse, path)
	d.f.mu.Unlock()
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
		want = append(want, fmt.Sprintf("%s:%s:v%d", d.label, d.id, version))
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
			d.pushByAnother()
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
			if creates != 1 || versions != 2 {
				t.Fatalf("posts = %d creates and %d versions, want 1 and 2", creates, versions)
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

// When the answer to a post is lost and the text then changes, the text no
// longer identifies the posted version. The push stops instead of forgetting
// that version.
func TestPlanPushKeepsLostPostOfChangedItem(t *testing.T) {
	eachEarlierPendingKind(t, func(t *testing.T, kind PlanItemKind) {
		for _, create := range []bool{false, true} {
			// first is the version that the draft pushed before the lost one.
			first, mode := 2, "revision"
			if create {
				first, mode = 1, "new document"
			}
			lost := first + 1
			start := func(t *testing.T) *earlierPendingDraft {
				d := newEarlierPendingDraft(t, kind, create)
				d.push("earlier", first)
				d.loseAnswer("lost")
				if waiting := d.pending(); !slices.Equal(waiting, []int{first, lost}) {
					t.Fatalf("waiting versions after the lost answer = %v, want %d and %d", waiting, first, lost)
				}
				return d
			}
			refuse := func(t *testing.T, d *earlierPendingDraft, word string) {
				t.Helper()
				d.write(word)
				before := string(readPlanStateBytes(t, d.root))
				expectPlanRefusal(t, d.f, d.root, d.layer, d.id+": AC-3.13:", fmt.Sprintf("%s v%d can be that push", d.id, lost))
				if string(readPlanStateBytes(t, d.root)) != before {
					t.Fatal("the refused push changed the state")
				}
			}
			t.Run(mode+" restored", func(t *testing.T) {
				d := start(t)
				refuse(t, d, "changed")
				d.write("lost")
				expectPlanLine(t, mustPushPlan(t, d.root, d.layer), "recovered "+d.id+":", fmt.Sprintf("v%d", lost))
				d.expectRecord(lost, first)
				d.push("changed", lost+1)
				d.expectRecord(lost+1, first, lost)
				d.drop(nil, first, lost, lost+1)
			})
			t.Run(mode+" changed back to the earlier text", func(t *testing.T) {
				d := start(t)
				refuse(t, d, "earlier")
			})
			t.Run(mode+" with the lost version dismissed", func(t *testing.T) {
				d := start(t)
				refuse(t, d, "changed")
				d.dismiss(lost)
				d.push("changed", lost+1)
				d.expectRecord(lost+1, first)
				d.drop(nil, first, lost+1)
			})
		}
		// The unchanged text finds no equal version, so the refused post left
		// nothing. A version of another person does not stop the retry.
		t.Run("unchanged retry beside a version of another person", func(t *testing.T) {
			d := newEarlierPendingDraft(t, kind, false)
			d.push("second", 2)
			d.refusePost("retried")
			d.pushByAnother()
			d.push("retried", 4)
			d.expectRecord(4, 2)
			d.drop([]int{3}, 2, 4)
		})
		// A post that the factory refused left no version, so the corrected
		// text posts, also after an earlier dismissal.
		t.Run("refused post", func(t *testing.T) {
			d := newEarlierPendingDraft(t, kind, false)
			d.push("second", 2)
			d.push("third", 3)
			d.dismiss(3)
			d.refusePost("refused")
			d.push("fourth", 4)
			d.expectRecord(4, 2)
			d.drop(nil, 2, 4)
		})
	})
}
