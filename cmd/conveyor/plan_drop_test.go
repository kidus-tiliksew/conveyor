package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

func TestPlanRevisePendingAmendmentAndDrop(t *testing.T) {
	f := newPlanFakeFactory(t)
	f.allowConfirmDismiss = true
	baseContent := planRequirementText("Revised capability", "AC-1.1")
	f.requirements["req-rev"] = &planFakeRequirement{
		doc: core.Requirement{ID: "req-rev", Slug: "revised-capability", CurrentVersion: 1},
		versions: []core.RequirementVersion{
			{RequirementID: "req-rev", Version: 1, Content: baseContent, Confirmed: true},
		},
	}

	root := t.TempDir()
	writePlanFile(t, root, "requirements/req-rev.base.md", baseContent)
	writePlanFile(t, root, "requirements/req-rev.md", "---\nmode: revise\nbase_version: 1\n---\n"+planRequirementText("Revised capability", "AC-1.1", "AC-1.2"))

	// Push v2 (pending).
	out := mustPushPlan(t, root, PlanLayerRequirements)
	expectPlanLine(t, out, "posted req-rev:", "req-rev v2 (pending)")

	// Amend req-rev locally while v2 is still pending -> pushes v3 beside v2 and records PendingVersions: [2].
	writePlanFile(t, root, "requirements/req-rev.md", "---\nmode: revise\nbase_version: 1\n---\n"+planRequirementText("Revised capability", "AC-1.1", "AC-1.2", "AC-1.3"))
	out = mustPushPlan(t, root, PlanLayerRequirements)
	expectPlanLine(t, out, "posted req-rev:", "req-rev v3 (pending)")

	rec := planPushRecord(t, root, "req-rev")
	if rec.Version != 3 || len(rec.PendingVersions) != 1 || rec.PendingVersions[0] != 2 {
		t.Fatalf("push record = %+v, want Version=3 PendingVersions=[2]", rec)
	}

	// `plan drop` dismisses both pending v2 and pending v3, removes req-rev.md and req-rev.base.md, and clears state.
	dropOut, err := runConfirmCommand(t, "plan", "drop", root, "req-rev")
	if err != nil {
		t.Fatalf("plan drop: %v\n%s", err, dropOut)
	}
	expectPlanLine(t, dropOut, "dropped req-rev")
	if len(f.dismissCalls) != 2 || f.dismissCalls[0] != "requirement:req-rev:v2" || f.dismissCalls[1] != "requirement:req-rev:v3" {
		t.Fatalf("dismissCalls = %v, want [requirement:req-rev:v2 requirement:req-rev:v3]", f.dismissCalls)
	}
	for _, rel := range []string{"requirements/req-rev.md", "requirements/req-rev.base.md"} {
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel))); !os.IsNotExist(err) {
			t.Fatalf("%s still exists after drop (err=%v)", rel, err)
		}
	}
	state, err := LoadPlanState(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := state.Pushes["req-rev"]; ok {
		t.Fatalf("req-rev still in state.Pushes: %+v", state.Pushes)
	}
}

func TestPlanDropRefusesConfirmedAndResumesDropping(t *testing.T) {
	f := newPlanFakeFactory(t)
	f.allowConfirmDismiss = true
	root := newPlanFixture(t)
	approveAllPlanItems(t, root)
	mustPushPlan(t, root, PlanLayerRequirements)

	// Confirm req-demo on server -> plan drop must refuse and keep local file & state intact.
	f.confirmAll()
	if _, err := runConfirmCommand(t, "plan", "drop", root, "req-demo"); err == nil || !strings.Contains(err.Error(), "already confirmed") {
		t.Fatalf("expected confirmed refusal, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "requirements", "req-demo.md")); err != nil {
		t.Fatalf("req-demo.md removed despite confirmed refusal: %v", err)
	}
	if rec := planPushRecord(t, root, "req-demo"); rec.Phase != PlanPushPosted {
		t.Fatalf("req-demo phase = %q, want %q", rec.Phase, PlanPushPosted)
	}

	// Simulate a crash mid-drop on a task with .plan.md and a pending decision.
	mustPushPlan(t, root, PlanLayerDecisions)
	decID := planPushRecord(t, root, "draft:dec/use-cli").ServerID
	// Pre-dismiss DEC-1 on the server, so the resumed drop reads it as done and sends no dismissal.
	f.setDecisionStatus(decID, core.DecisionDismissed)

	state, err := LoadPlanState(root)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	decRec := state.Pushes["draft:dec/use-cli"]
	decRec.Phase = PlanPushDropping
	decRec.DropIntentAt = &now
	state.Pushes["draft:dec/use-cli"] = decRec
	if err := SavePlanState(root, state); err != nil {
		t.Fatal(err)
	}

	// Drop the dropping decision and the unpushed task (with .plan.md sidecar).
	out, err := runConfirmCommand(t, "plan", "drop", root, "draft:dec/use-cli", "draft:task/build")
	if err != nil {
		t.Fatalf("plan drop resume: %v\n%s", err, out)
	}
	expectPlanLine(t, out, "dropped draft:dec/use-cli")
	expectPlanLine(t, out, "dropped draft:task/build")

	for _, rel := range []string{"decisions/use-cli.yaml", "tasks/build.md", "tasks/build.plan.md"} {
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel))); !os.IsNotExist(err) {
			t.Fatalf("%s still exists after drop (err=%v)", rel, err)
		}
	}
	after, err := LoadPlanState(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := after.Approvals["draft:task/build"]; ok {
		t.Fatalf("draft:task/build still in state.Approvals: %+v", after.Approvals)
	}
}

func TestPlanStateBackwardCompatDecode(t *testing.T) {
	root := t.TempDir()
	legacy := `{"draft_id":"d-1","approvals":{"draft:task/a":"sha256:abc"},"pushes":{"req-1":{"digest":"sha256:123","phase":"posted","server_id":"req-1","version":1}}}`
	writePlanFile(t, root, ".plan/state.json", legacy)
	state, err := LoadPlanState(root)
	if err != nil {
		t.Fatalf("LoadPlanState legacy: %v", err)
	}
	rec := state.Pushes["req-1"]
	if rec.Phase != PlanPushPosted || rec.DropIntentAt != nil || len(rec.PendingVersions) != 0 {
		t.Fatalf("decoded legacy record = %+v", rec)
	}
	if _, err := json.Marshal(state); err != nil {
		t.Fatal(err)
	}
}

func TestPlanDropRefusesIntentAndCreatedTasks(t *testing.T) {
	f := newPlanFakeFactory(t)
	f.allowConfirmDismiss = true
	root := newPlanFixture(t)
	approveAllPlanItems(t, root)

	// Record an intent phase for req-demo (simulating crash before posted saved).
	state, err := LoadPlanState(root)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	state.Pushes["req-demo"] = PlanPushRecord{
		Digest:   state.Approvals["req-demo"],
		Phase:    PlanPushIntent,
		IntentAt: &now,
	}
	if err := SavePlanState(root, state); err != nil {
		t.Fatal(err)
	}
	if _, err := runConfirmCommand(t, "plan", "drop", root, "req-demo"); err == nil || !strings.Contains(err.Error(), "recorded intent") {
		t.Fatalf("expected intent refusal, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "requirements", "req-demo.md")); err != nil {
		t.Fatalf("req-demo.md removed despite intent refusal: %v", err)
	}

	// Clear intent, push through tasks, and verify plan drop refuses a created task.
	delete(state.Pushes, "req-demo")
	if err := SavePlanState(root, state); err != nil {
		t.Fatal(err)
	}
	pushPlanThrough(t, f, root, PlanLayerTasks)
	mustPushPlan(t, root, PlanLayerTasks)

	if _, err := runConfirmCommand(t, "plan", "drop", root, "draft:task/build"); err == nil || !strings.Contains(err.Error(), "already created on the server") {
		t.Fatalf("expected created-task refusal, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "tasks", "build.md")); err != nil {
		t.Fatalf("tasks/build.md removed despite created-task refusal: %v", err)
	}
}

// planDropProof records every request of one drop and can answer a chosen
// occurrence of a route itself, in front of the shared fake factory.
type planDropProof struct {
	t    *testing.T
	f    *planFakeFactory
	root string

	mu       sync.Mutex
	requests []string
	seen     map[string]int
	steps    map[planDropStepKey]planDropStep
}

// planDropStepKey names the nth request to one route since the last reset.
type planDropStepKey struct {
	route string
	n     int
}

// planDropStep handles one request. next is the fake factory.
type planDropStep func(w http.ResponseWriter, r *http.Request, next http.Handler)

func newPlanDropProof(t *testing.T) *planDropProof {
	t.Helper()
	f := newPlanFakeFactory(t)
	f.allowConfirmDismiss = true
	p := &planDropProof{t: t, f: f, root: newPlanDraftDir(t)}
	p.reset()
	next := f.server.Config.Handler
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		route := r.Method + " " + r.URL.Path
		p.mu.Lock()
		p.requests = append(p.requests, route)
		p.seen[route]++
		key := planDropStepKey{route, p.seen[route]}
		step := p.steps[key]
		delete(p.steps, key)
		p.mu.Unlock()
		if step == nil {
			next.ServeHTTP(w, r)
			return
		}
		step(w, r, next)
	}))
	t.Cleanup(server.Close)
	t.Setenv("CONVEYOR_ADDR", server.URL)
	return p
}

// reset forgets the recorded requests and starts the occurrence counts again.
func (p *planDropProof) reset() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.requests, p.seen, p.steps = nil, map[string]int{}, map[planDropStepKey]planDropStep{}
}

func (p *planDropProof) on(route string, n int, step planDropStep) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.steps[planDropStepKey{route, n}] = step
}

var planDropProofNow = time.Date(2026, 12, 23, 6, 0, 0, 0, time.UTC)

// run drops the items at the fixed time and checks that every step the test
// registered ran.
func (p *planDropProof) run(ids ...string) (string, error) {
	p.t.Helper()
	var out bytes.Buffer
	err := runPlanDrop(p.t.Context(), p.root, ids, newPlanConfirmAPI(), &out, func() time.Time { return planDropProofNow })
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.steps) != 0 {
		p.t.Fatalf("drop %v (error %v): %d injected step(s) never ran", ids, err, len(p.steps))
	}
	return out.String(), err
}

// drop runs one drop and checks its exact requests in order.
func (p *planDropProof) drop(wantRequests []string, ids ...string) (string, error) {
	p.t.Helper()
	out, err := p.run(ids...)
	p.mu.Lock()
	defer p.mu.Unlock()
	if !slices.Equal(p.requests, wantRequests) {
		p.t.Fatalf("drop %v (error %v) sent\n  %s\nwant\n  %s", ids, err, strings.Join(p.requests, "\n  "), strings.Join(wantRequests, "\n  "))
	}
	return out, err
}

// expectDismissals checks the exact dismissals sent since the last reset.
func (p *planDropProof) expectDismissals(want ...string) {
	p.t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	var sent []string
	for _, request := range p.requests {
		if !strings.HasPrefix(request, "GET ") {
			sent = append(sent, request)
		}
	}
	if !slices.Equal(sent, want) {
		p.t.Fatalf("dismissals = %v, want %v", sent, want)
	}
}

// planDropDraft is every file of a draft by path, .plan/state.json included.
type planDropDraft map[string]string

func (p *planDropProof) draft() planDropDraft {
	p.t.Helper()
	files := planDropDraft{}
	err := filepath.WalkDir(p.root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		rel, _ := filepath.Rel(p.root, path)
		files[filepath.ToSlash(rel)] = string(data)
		return err
	})
	if err != nil {
		p.t.Fatal(err)
	}
	return files
}

func (p *planDropProof) expectDraft(want planDropDraft) {
	p.t.Helper()
	got := p.draft()
	for _, path := range slices.Sorted(maps.Keys(want)) {
		if content, ok := got[path]; !ok {
			p.t.Errorf("%s is gone", path)
		} else if content != want[path] {
			p.t.Errorf("%s =\n%s\nwant\n%s", path, content, want[path])
		}
	}
	for path := range got {
		if _, ok := want[path]; !ok {
			p.t.Errorf("%s is present, want no such file", path)
		}
	}
	if p.t.Failed() {
		p.t.FailNow()
	}
}

const planDropStatePath = planStateDir + "/" + planStateFile

func (d planDropDraft) state(t *testing.T) PlanState {
	t.Helper()
	var state PlanState
	if err := json.Unmarshal([]byte(d[planDropStatePath]), &state); err != nil {
		t.Fatal(err)
	}
	return state
}

func (d planDropDraft) withState(t *testing.T, edit func(*PlanState)) planDropDraft {
	t.Helper()
	state := d.state(t)
	edit(&state)
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	next := maps.Clone(d)
	next[planDropStatePath] = string(data) + "\n"
	return next
}

// intended is the draft after drop saved its intent for the items: the same
// files, records, and approvals, with only the phase and a first intent time.
func (d planDropDraft) intended(t *testing.T, items ...planDropItem) planDropDraft {
	return d.withState(t, func(state *PlanState) {
		for _, item := range items {
			record, ok := state.Pushes[item.id]
			if !ok {
				continue
			}
			record.Phase = PlanPushDropping
			if record.DropIntentAt == nil {
				now := planDropProofNow
				record.DropIntentAt = &now
			}
			state.Pushes[item.id] = record
		}
	})
}

// dropped is the draft after drop removed the items.
func (d planDropDraft) dropped(t *testing.T, items ...planDropItem) planDropDraft {
	next := d.withState(t, func(state *PlanState) {
		for _, item := range items {
			delete(state.Pushes, item.id)
			delete(state.Approvals, item.id)
		}
	})
	return next.withoutFiles(items...)
}

func (d planDropDraft) withoutFiles(items ...planDropItem) planDropDraft {
	next := maps.Clone(d)
	for _, item := range items {
		for path := range item.files {
			delete(next, path)
		}
	}
	return next
}

// planDropItem is one draft item with its server ID, routes, and files.
type planDropItem struct {
	kind     PlanItemKind
	id       string
	serverID string
	files    map[string]string
}

func (i planDropItem) record() string {
	layer := map[PlanItemKind]string{PlanKindDecision: "decisions", PlanKindRequirement: "requirements", PlanKindSystemDesign: "system-designs"}[i.kind]
	return "GET /v1/" + layer + "/" + i.serverID
}

func (i planDropItem) list() string { return i.record() + "/versions" }

func (i planDropItem) dismissal(version int) string {
	path := strings.TrimPrefix(i.record(), "GET ")
	if i.kind != PlanKindDecision {
		path += fmt.Sprintf("/versions/%d", version)
	}
	return "POST " + path + "/dismiss"
}

// read is the requests of one complete read.
func (i planDropItem) read() []string {
	if i.kind == PlanKindDecision {
		return []string{i.record()}
	}
	return []string{i.record(), i.list()}
}

// dismissed is the requests that dismiss one pending version.
func (i planDropItem) dismissed(version int) []string {
	return slices.Concat(i.read(), []string{i.dismissal(version)}, i.read())
}

const planDropDecisionText = "statement: Check drafts in the CLI.\ncontext: The check runs offline.\nalternatives_rejected: None.\n"

var (
	planDropControl = planDropItem{PlanKindDecision, "draft:dec/control", "DEC-90", map[string]string{"decisions/control.yaml": planDropDecisionText}}
	planDropOther   = planDropItem{PlanKindTask, "draft:task/other", "", map[string]string{
		"tasks/other.md": planFixtureBuildTask, "tasks/other.plan.md": "# Other plan\n",
	}}
	planDropSubjects = map[PlanItemKind]planDropItem{
		PlanKindDecision: {PlanKindDecision, "draft:dec/subject", "DEC-7", map[string]string{"decisions/subject.yaml": planDropDecisionText}},
		PlanKindRequirement: {PlanKindRequirement, "req-subject", "req-subject", map[string]string{
			"requirements/req-subject.md":      "---\nmode: revise\nbase_version: 1\n---\n" + planRequirementText("Subject", "AC-1.1", "AC-1.2"),
			"requirements/req-subject.base.md": planRequirementText("Subject", "AC-1.1"),
		}},
		PlanKindSystemDesign: {PlanKindSystemDesign, "feature-subject", "feature-subject", map[string]string{
			"system-designs/feature-subject.md":      "---\nmode: revise\nbase_version: 1\n---\n" + planDesignText,
			"system-designs/feature-subject.base.md": planDesignText,
		}},
		PlanKindTask: {PlanKindTask, "draft:task/subject", "261220-abc123", map[string]string{
			"tasks/subject.md": planFixtureDocsTask, "tasks/subject.plan.md": "# Subject plan\n",
		}},
	}
)

// setVersions replaces the factory's record of a document: current is its
// confirmed version, and versions its list.
func (p *planDropProof) setVersions(item planDropItem, current int, versions ...planDropVersionRow) {
	p.f.mu.Lock()
	defer p.f.mu.Unlock()
	switch item.kind {
	case PlanKindRequirement:
		requirement := &planFakeRequirement{doc: core.Requirement{ID: item.serverID, CurrentVersion: current, Workspace: "demo"}}
		for _, v := range versions {
			requirement.versions = append(requirement.versions, core.RequirementVersion{RequirementID: cmp.Or(v.owner, item.serverID), Version: v.number, Confirmed: v.confirmed, Retired: v.closed, RetiredByVersion: v.retiredBy, Workspace: "demo"})
		}
		p.f.requirements[item.serverID] = requirement
	case PlanKindSystemDesign:
		design := &planFakeDesign{doc: core.SystemDesign{ID: item.serverID, CurrentVersion: current, Workspace: "demo"}}
		for _, v := range versions {
			design.versions = append(design.versions, core.SystemDesignVersion{DocumentID: cmp.Or(v.owner, item.serverID), Version: v.number, Confirmed: v.confirmed, Dismissed: v.closed, Workspace: "demo"})
		}
		p.f.designs[item.serverID] = design
	default:
		p.t.Errorf("%s has no versions", item.id)
	}
}

// planDropVersionRow is one row of a version list. owner is the document that
// the row names when that is not the item itself.
type planDropVersionRow struct {
	owner     string
	number    int
	confirmed bool
	closed    bool
	retiredBy int
}

// Each subject document has the confirmed version 1 and the draft's version 2.
var planDropBase = planDropVersionRow{number: 1, confirmed: true}

// setPending gives the factory an open proposal for the item.
func (p *planDropProof) setPending(item planDropItem) {
	if item.kind == PlanKindDecision {
		p.f.setDecisionStatus(item.serverID, core.DecisionProposed)
		return
	}
	p.setVersions(item, 1, planDropBase, planDropVersionRow{number: 2})
}

// setDismissed gives the factory the closed state that a dismissal leaves.
func (p *planDropProof) setDismissed(item planDropItem) {
	if item.kind == PlanKindDecision {
		p.f.setDecisionStatus(item.serverID, core.DecisionDismissed)
		return
	}
	p.setVersions(item, 1, planDropBase, planDropVersionRow{number: 2, closed: true})
}

// write puts the items in the draft with a posted record and an approval,
// beside a bystander task and a bystander record that no drop may touch.
func (p *planDropProof) write(items ...planDropItem) planDropDraft {
	p.t.Helper()
	pushed := time.Date(2026, 12, 20, 9, 30, 0, 123456789, time.UTC)
	state := PlanState{
		DraftID:   "draft-proof",
		Approvals: map[string]string{planDropOther.id: "sha256:other"},
		Pushes:    map[string]PlanPushRecord{"draft:dec/bystander": {Digest: "sha256:bystander", Phase: PlanPushPosted, IntentAt: &pushed, ServerID: "DEC-91"}},
	}
	for _, item := range append(items, planDropOther) {
		for path, content := range item.files {
			writePlanFile(p.t, p.root, path, content)
		}
		if item.serverID == "" {
			continue
		}
		record := PlanPushRecord{Digest: "sha256:" + item.id, Phase: PlanPushPosted, IntentAt: &pushed, ServerID: item.serverID}
		if item.kind == PlanKindRequirement || item.kind == PlanKindSystemDesign {
			record.Version = 2
		}
		if item.kind != PlanKindTask {
			p.setPending(item)
		}
		state.Pushes[item.id], state.Approvals[item.id] = record, "sha256:"+item.id
	}
	p.save(state)
	return p.draft()
}

func (p *planDropProof) save(state PlanState) {
	p.t.Helper()
	if err := SavePlanState(p.root, state); err != nil {
		p.t.Fatal(err)
	}
}

// planDropPhase is how a row's subject stands in the draft before the drop.
type planDropPhase struct {
	name     string
	phase    string
	fileless bool
}

var planDropPhases = []planDropPhase{
	{"posted", PlanPushPosted, false},
	{"dropping", PlanPushDropping, false},
	{"fileless retry", PlanPushDropping, true},
}

// setPhase moves the item's record to the phase, removes its files for a
// fileless retry, and returns the draft that the drop starts from.
func (p *planDropProof) setPhase(item planDropItem, phase planDropPhase, edit func(*PlanPushRecord)) planDropDraft {
	p.t.Helper()
	state := p.draft().state(p.t)
	record := state.Pushes[item.id]
	if record.Phase = phase.phase; phase.phase == PlanPushDropping {
		started := planDropProofNow.Add(-time.Hour)
		record.DropIntentAt = &started
	}
	if edit != nil {
		edit(&record)
	}
	state.Pushes[item.id] = record
	p.save(state)
	if phase.fileless {
		for path := range item.files {
			if err := os.Remove(filepath.Join(p.root, filepath.FromSlash(path))); err != nil {
				p.t.Fatal(err)
			}
		}
	}
	before := p.draft()
	for path := range item.files {
		if _, ok := before[path]; ok == phase.fileless {
			p.t.Fatalf("%s present = %v before the drop, want %v", path, ok, !phase.fileless)
		}
	}
	if _, ok := before.state(p.t).Pushes[item.id]; !ok || before.state(p.t).Approvals[item.id] == "" {
		p.t.Fatalf("%s starts with no push record or no approval", item.id)
	}
	return before
}

// expectControl drops the valid control item alone, which proves that the same
// recorder, state writer, and cleanup work after a refusal.
func (p *planDropProof) expectControl(before planDropDraft, alreadyDismissed bool) {
	p.t.Helper()
	p.reset()
	out, err := p.run(planDropControl.id)
	if err != nil || out != "dropped "+planDropControl.id+"\n" {
		p.t.Fatalf("control drop: %v, output %q", err, out)
	}
	if alreadyDismissed {
		p.expectDismissals()
	} else {
		p.expectDismissals(planDropControl.dismissal(0))
	}
	p.expectDraft(before.dropped(p.t, planDropControl))
}

// planDropObservation is one state of the factory that a read can show.
type planDropObservation struct {
	name string
	kind PlanItemKind
	// set changes the factory's record, or reply answers route instead.
	set   func(p *planDropProof, item planDropItem)
	route func(item planDropItem) string
	reply planDropStep
	// partial is a read that stops before the version list.
	partial bool
	want    string
}

// setAtRead changes the factory's record when the nth read of the item starts.
func (p *planDropProof) setAtRead(item planDropItem, n int, set func(*planDropProof, planDropItem)) {
	p.on(item.record(), n, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		set(p, item)
		next.ServeHTTP(w, r)
	})
}

func planDropReply(status int, body string) planDropStep {
	return func(w http.ResponseWriter, _ *http.Request, _ http.Handler) { http.Error(w, body, status) }
}

// planDropRefusals is every observation that never lets a drop continue.
func planDropRefusals() []planDropObservation {
	versions := func(current int, rows ...planDropVersionRow) func(*planDropProof, planDropItem) {
		return func(p *planDropProof, item planDropItem) { p.setVersions(item, current, rows...) }
	}
	status := func(status core.DecisionStatus) func(*planDropProof, planDropItem) {
		return func(p *planDropProof, item planDropItem) { p.f.setDecisionStatus(item.serverID, status) }
	}
	record, list := planDropItem.record, planDropItem.list
	rows := []planDropObservation{
		{name: "confirmed", kind: PlanKindDecision, set: status(core.DecisionConfirmed), want: "decision DEC-7 is already confirmed"},
		{name: "superseded", kind: PlanKindDecision, set: status(core.DecisionSuperseded), want: "decision DEC-7 is already superseded"},
		{name: "unknown status", kind: PlanKindDecision, set: status("parked"), want: `unknown status "parked"`},
		{name: "wrong ID", kind: PlanKindDecision, route: record, reply: planDropReply(http.StatusOK, `{"id":"DEC-8","status":"dismissed"}`), want: `answered with "DEC-8"`},
	}
	for _, kind := range []PlanItemKind{PlanKindDecision, PlanKindRequirement, PlanKindSystemDesign} {
		rows = append(rows,
			planDropObservation{name: "404", kind: kind, route: record, reply: planDropReply(http.StatusNotFound, "not found"), partial: true, want: "is missing from the factory"},
			planDropObservation{name: "failed read", kind: kind, route: record, reply: planDropReply(http.StatusInternalServerError, "down"), partial: true, want: "answered 500"},
			planDropObservation{name: "invalid read", kind: kind, route: record, reply: planDropReply(http.StatusOK, "<html>"), partial: true, want: "decode answer"},
		)
	}
	for _, kind := range []PlanItemKind{PlanKindRequirement, PlanKindSystemDesign} {
		label := strings.ReplaceAll(string(kind), "_", " ") + " " + planDropSubjects[kind].serverID + " v2"
		three := planDropVersionRow{number: 3, confirmed: true}
		rows = append(rows,
			planDropObservation{name: "wrong ID", kind: kind, route: record, reply: planDropReply(http.StatusOK, `{"requirement":{"id":"else"},"document":{"id":"else"}}`), want: `answered with "else"`},
			planDropObservation{name: "failed list", kind: kind, route: list, reply: planDropReply(http.StatusInternalServerError, "down"), want: "answered 500"},
			planDropObservation{name: "404 list", kind: kind, route: list, reply: planDropReply(http.StatusNotFound, "not found"), want: "answered 404"},
			planDropObservation{name: "wrong version ID", kind: kind, route: list, reply: planDropReply(http.StatusOK, `[{"requirement_id":"else","document_id":"else","version":2,"retired":true,"dismissed":true}]`), want: `answered with a version of "else"`},
			planDropObservation{name: "missing version", kind: kind, set: versions(1, planDropBase), want: label + " is missing from the factory"},
			planDropObservation{name: "confirmed", kind: kind, set: versions(2, planDropBase, planDropVersionRow{number: 2, confirmed: true}), want: label + " is already confirmed"},
			planDropObservation{name: "confirmed and marked closed", kind: kind, set: versions(2, planDropBase, planDropVersionRow{number: 2, confirmed: true, closed: true}), want: label + " is already confirmed"},
			planDropObservation{name: "oldUnmarked", kind: kind, set: versions(3, planDropBase, planDropVersionRow{number: 2}, three), want: label + " is neither pending nor dismissed"},
			planDropObservation{name: "current without a mark", kind: kind, set: versions(2, planDropBase, planDropVersionRow{number: 2}), want: label + " is neither pending nor dismissed"},
		)
	}
	// A list with a foreign row or a repeated version is no valid read, in
	// either order of the rows.
	for _, kind := range []PlanItemKind{PlanKindRequirement, PlanKindSystemDesign} {
		pending, closed := planDropVersionRow{number: 2}, planDropVersionRow{number: 2, closed: true}
		confirmed, replaced := planDropVersionRow{number: 2, confirmed: true}, closed
		if kind == PlanKindRequirement {
			replaced.retiredBy = 3
		}
		const repeated = "answered with version 2 more than once"
		rows = append(rows,
			planDropObservation{name: "successor of another document", kind: kind, set: versions(3, planDropBase, replaced, planDropVersionRow{owner: "else", number: 3, confirmed: true}), want: `answered with a version of "else"`},
			planDropObservation{name: "repeated pending then closed", kind: kind, set: versions(1, planDropBase, pending, closed), want: repeated},
			planDropObservation{name: "repeated closed then pending", kind: kind, set: versions(1, planDropBase, closed, pending), want: repeated},
			planDropObservation{name: "repeated confirmed then closed", kind: kind, set: versions(2, planDropBase, confirmed, closed), want: repeated},
			planDropObservation{name: "repeated closed then confirmed", kind: kind, set: versions(2, planDropBase, closed, confirmed), want: repeated},
		)
	}
	retired := func(by int) planDropVersionRow { return planDropVersionRow{number: 2, closed: true, retiredBy: by} }
	for _, row := range []struct {
		name string
		set  func(*planDropProof, planDropItem)
	}{
		{"retired by an unconfirmed version", versions(3, planDropBase, retired(3), planDropVersionRow{number: 3})},
		{"retired by an absent version", versions(3, planDropBase, retired(3))},
		{"retired by an older version", versions(1, planDropBase, retired(1))},
		{"retired by a version that is not current", versions(1, planDropBase, retired(3), planDropVersionRow{number: 3, confirmed: true})},
		{"retirer without a retired mark", versions(1, planDropBase, planDropVersionRow{number: 2, retiredBy: 3}, planDropVersionRow{number: 3})},
	} {
		rows = append(rows, planDropObservation{name: row.name, kind: PlanKindRequirement, set: row.set, want: "requirement req-subject v2 is neither pending nor dismissed"})
	}
	return rows
}

// planDropProofRow is one drop of the control item and then the subject.
type planDropProofRow struct {
	name  string
	kind  PlanItemKind
	phase planDropPhase
	edit  func(*PlanPushRecord)
	// arrange sets the factory and the injected steps.
	arrange func(p *planDropProof, item planDropItem)
	// precheck and dismiss are the subject's requests in each pass. An error
	// with no dismiss requests is a refusal before the intent.
	precheck []string
	dismiss  []string
	want     string
}

// Drop clears an item only after a read shows each of its
// proposals dismissed or retired (DEC-252(4)), and only by exact version
// (req-local-planning AC-3.16). Until then the files, the push record, and the
// approval of every selected item stay.
func TestPlanDropProofOutcomes(t *testing.T) {
	posted := planDropPhases[0]
	var rows []planDropProofRow
	add := func(row planDropProofRow) { rows = append(rows, row) }

	for _, seen := range planDropRefusals() {
		item := planDropSubjects[seen.kind]
		last := item.read()
		if seen.partial {
			last = last[:1]
		}
		at := func(n int) func(*planDropProof, planDropItem) {
			return func(p *planDropProof, item planDropItem) {
				if seen.reply != nil {
					p.on(seen.route(item), n, seen.reply)
					return
				}
				p.setAtRead(item, n, seen.set)
			}
		}
		name := string(seen.kind) + "/" + seen.name
		for _, phase := range planDropPhases {
			add(planDropProofRow{name: name + "/at the precheck/" + phase.name, kind: seen.kind, phase: phase, arrange: at(1), precheck: last, want: seen.want})
		}
		add(planDropProofRow{name: name + "/before the dismissal", kind: seen.kind, phase: posted, arrange: at(2), precheck: item.read(), dismiss: last, want: seen.want})
		add(planDropProofRow{name: name + "/at the read back", kind: seen.kind, phase: posted, arrange: at(3), precheck: item.read(),
			dismiss: slices.Concat(item.read(), []string{item.dismissal(2)}, last), want: seen.want})
	}

	for _, phase := range planDropPhases {
		for _, kind := range []PlanItemKind{PlanKindDecision, PlanKindRequirement, PlanKindSystemDesign, PlanKindTask} {
			for _, id := range []string{"", "  "} {
				add(planDropProofRow{name: fmt.Sprintf("incomplete/%s/server ID %q/%s", kind, id, phase.name), kind: kind, phase: phase,
					edit: func(r *PlanPushRecord) { r.ServerID = id }, want: "push record is incomplete"})
			}
		}
		for _, kind := range []PlanItemKind{PlanKindRequirement, PlanKindSystemDesign} {
			add(planDropProofRow{name: fmt.Sprintf("incomplete/%s/no positive version/%s", kind, phase.name), kind: kind, phase: phase,
				edit: func(r *PlanPushRecord) { r.Version, r.PendingVersions = 0, []int{0, -1} }, want: planDropSubjects[kind].serverID + " has no positive version"})
		}
	}

	for _, kind := range []PlanItemKind{PlanKindDecision, PlanKindRequirement, PlanKindSystemDesign} {
		item := planDropSubjects[kind]
		name := string(kind) + "/"
		type closedState struct {
			name string
			set  func(*planDropProof, planDropItem)
		}
		closed := []closedState{{"dismissed", (*planDropProof).setDismissed}}
		if kind != PlanKindDecision {
			closed = append(closed, closedState{"retired by a newer version", func(p *planDropProof, item planDropItem) {
				row := planDropVersionRow{number: 2, closed: true}
				if item.kind == PlanKindRequirement {
					row.retiredBy = 3
				}
				p.setVersions(item, 3, planDropBase, row, planDropVersionRow{number: 3, confirmed: true})
			}})
		}
		for _, state := range closed {
			at := func(n int) func(*planDropProof, planDropItem) {
				return func(p *planDropProof, item planDropItem) { p.setAtRead(item, n, state.set) }
			}
			add(planDropProofRow{name: name + state.name + "/before the dismissal", kind: kind, phase: posted, arrange: at(2), precheck: item.read(), dismiss: item.read()})
			add(planDropProofRow{name: name + state.name + "/at the read back", kind: kind, phase: posted, arrange: at(3), precheck: item.read(), dismiss: item.dismissed(2)})
			for _, phase := range planDropPhases {
				add(planDropProofRow{name: name + state.name + "/at the precheck/" + phase.name, kind: kind, phase: phase, arrange: at(1), precheck: item.read(), dismiss: item.read()})
			}
		}
		for _, phase := range planDropPhases {
			add(planDropProofRow{name: name + "pending/" + phase.name, kind: kind, phase: phase, precheck: item.read(), dismiss: item.dismissed(2)})
		}

		// The dismissal's answer. apply sends it to the factory first, so the
		// proposal closes and only the answer is wrong.
		for _, answer := range []struct {
			name   string
			status int
			body   string
			apply  bool
			want   string
		}{
			{"409 after it applied", http.StatusConflict, "version is dismissed", true, ""},
			{"409 is confirmed while pending", http.StatusConflict, "is confirmed and cannot be dismissed", false, "is still pending after the dismissal (the dismissal failed: POST"},
			{"409 dismissed while pending", http.StatusConflict, "already dismissed, retired or superseded", false, "is still pending after the dismissal"},
			{"500 after it applied", http.StatusInternalServerError, "down", true, ""},
			{"500 while pending", http.StatusInternalServerError, "down", false, "is still pending after the dismissal"},
			{"lost answer after it applied", 0, "", true, ""},
			{"lost answer while pending", 0, "", false, "is still pending after the dismissal"},
			{"200 while pending", http.StatusOK, "{}", false, "is still pending after the dismissal"},
			{"404 after it applied", http.StatusNotFound, "not found", true, "answered 404"},
			{"404 while pending", http.StatusNotFound, "not found", false, "answered 404"},
			{"403 after it applied", http.StatusForbidden, "forbidden", true, "answered 403"},
			{"403 while pending", http.StatusForbidden, "forbidden", false, "answered 403"},
		} {
			add(planDropProofRow{name: name + "dismissal answer/" + answer.name, kind: kind, phase: posted, want: answer.want, precheck: item.read(), dismiss: item.dismissed(2),
				arrange: func(p *planDropProof, item planDropItem) {
					p.on(item.dismissal(2), 1, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
						if answer.apply {
							next.ServeHTTP(httptest.NewRecorder(), r)
						}
						if answer.status == 0 {
							panic(http.ErrAbortHandler)
						}
						http.Error(w, answer.body, answer.status)
					})
				}})
		}
		if kind == PlanKindDecision {
			continue
		}

		// An amended item owns the pending versions 2 and 3.
		amend := func(r *PlanPushRecord) { r.Version, r.PendingVersions = 3, []int{2} }
		amended := func(rows ...planDropVersionRow) func(*planDropProof, planDropItem) {
			return func(p *planDropProof, item planDropItem) {
				p.setVersions(item, 1, append([]planDropVersionRow{planDropBase}, rows...)...)
			}
		}
		two, three := planDropVersionRow{number: 2}, planDropVersionRow{number: 3}
		both := slices.Concat(item.read(), item.read())
		add(planDropProofRow{name: name + "amendment/both pending", kind: kind, phase: posted, edit: amend, arrange: amended(two, three),
			precheck: both, dismiss: slices.Concat(item.dismissed(2), item.dismissed(3))})
		add(planDropProofRow{name: name + "amendment/earlier version missing at the precheck", kind: kind, phase: posted, edit: amend, arrange: amended(three),
			precheck: item.read(), want: item.serverID + " v2 is missing from the factory"})
		add(planDropProofRow{name: name + "amendment/later version missing at the precheck", kind: kind, phase: posted, edit: amend, arrange: amended(two),
			precheck: both, want: item.serverID + " v3 is missing from the factory"})
		add(planDropProofRow{name: name + "amendment/earlier version missing before the dismissal", kind: kind, phase: posted, edit: amend,
			arrange: func(p *planDropProof, item planDropItem) {
				amended(two, three)(p, item)
				p.setAtRead(item, 3, amended(three))
			}, precheck: both, dismiss: item.read(), want: item.serverID + " v2 is missing from the factory"})

		// The factory archives a created document with its last proposal, and
		// both reads still answer for it.
		create := func(r *PlanPushRecord) { r.Version = 1 }
		first := slices.Concat(item.read(), []string{item.dismissal(1)}, item.read())
		add(planDropProofRow{name: name + "archived by the dismissal", kind: kind, phase: posted, edit: create, precheck: item.read(), dismiss: first,
			arrange: func(p *planDropProof, item planDropItem) { p.setVersions(item, 0, planDropVersionRow{number: 1}) }})
		add(planDropProofRow{name: name + "archived rerun", kind: kind, phase: planDropPhases[1], edit: create, precheck: item.read(), dismiss: item.read(),
			arrange: func(p *planDropProof, item planDropItem) {
				p.setVersions(item, 0, planDropVersionRow{number: 1})
				if kind == PlanKindRequirement {
					p.f.dismissRequirement(item.serverID, 1)
				} else {
					p.f.dismissDesign(item.serverID, 1)
				}
			}})
	}

	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			p, item := newPlanDropProof(t), planDropSubjects[row.kind]
			p.write(planDropControl, item)
			before := p.setPhase(item, row.phase, row.edit)
			if row.arrange != nil {
				row.arrange(p, item)
			}
			want := slices.Concat(planDropControl.read(), row.precheck)
			if row.dismiss != nil {
				want = slices.Concat(want, planDropControl.dismissed(0), row.dismiss)
			}
			out, err := p.drop(want, planDropControl.id, item.id)
			if row.want == "" {
				if err != nil || out != "dropped "+planDropControl.id+"\ndropped "+item.id+"\n" {
					t.Fatalf("drop: %v, output %q", err, out)
				}
				p.expectDraft(before.dropped(t, planDropControl, item))
				return
			}
			if err == nil || !strings.HasPrefix(err.Error(), "plan drop: "+item.id+": ") || !strings.Contains(err.Error(), row.want) || out != "" {
				t.Fatalf("drop: %v, output %q; want a refusal that names %s and %q", err, out, item.id, row.want)
			}
			if serverID := strings.TrimSpace(before.state(t).Pushes[item.id].ServerID); !strings.Contains(err.Error(), serverID) {
				t.Fatalf("refusal %q does not name the server ID %s", err, serverID)
			}
			after, outcome := before, "no files or state changed"
			if row.dismiss != nil {
				after, outcome = before.intended(t, planDropControl, item), "every selected item keeps its files, push record and approval"
			}
			if !strings.HasSuffix(err.Error(), outcome) {
				t.Fatalf("refusal %q does not say %q", err, outcome)
			}
			p.expectDraft(after)
			p.expectControl(after, row.dismiss != nil)
		})
	}

	// Controls that send nothing for the item: an unpushed item drops with its
	// sidecar, and a task that the factory holds stays refused.
	t.Run("unpushed", func(t *testing.T) {
		p := newPlanDropProof(t)
		before := p.write(planDropControl)
		if _, ok := before.state(t).Pushes[planDropOther.id]; ok || before["tasks/other.plan.md"] == "" {
			t.Fatal("the unpushed task starts with a push record or without its plan file")
		}
		out, err := p.drop(nil, planDropOther.id)
		if err != nil || out != "dropped "+planDropOther.id+"\n" {
			t.Fatalf("drop: %v, output %q", err, out)
		}
		after := before.dropped(t, planDropOther)
		p.expectDraft(after)
		p.expectControl(after, false)
	})
	t.Run("unpushed beside a refusal", func(t *testing.T) {
		p := newPlanDropProof(t)
		before := p.write(planDropControl)
		p.on(planDropControl.dismissal(0), 1, planDropReply(http.StatusForbidden, "forbidden"))
		out, err := p.drop(slices.Concat(planDropControl.read(), planDropControl.dismissed(0)), planDropOther.id, planDropControl.id)
		if err == nil || !strings.Contains(err.Error(), "answered 403") || out != "" {
			t.Fatalf("drop: %v, output %q", err, out)
		}
		after := before.intended(t, planDropControl)
		p.expectDraft(after)
		p.expectControl(after, false)
	})
	t.Run("created task", func(t *testing.T) {
		p, item := newPlanDropProof(t), planDropSubjects[PlanKindTask]
		before := p.write(planDropControl, item)
		out, err := p.drop(planDropControl.read(), planDropControl.id, item.id)
		if err == nil || !strings.Contains(err.Error(), "task "+item.serverID+" is already created on the server") || out != "" {
			t.Fatalf("drop: %v, output %q", err, out)
		}
		p.expectDraft(before)
		p.expectControl(before, false)
	})
}

// Every dismissal and its read back come before any cleanup, and an
// interrupted drop resumes without a second dismissal of a closed proposal.
func TestPlanDropProofBatchRetry(t *testing.T) {
	first, second := planDropSubjects[PlanKindRequirement], planDropSubjects[PlanKindSystemDesign]
	precheck := slices.Concat(first.read(), second.read())
	verified := slices.Concat(precheck, first.read())
	for _, tc := range []struct {
		name string
		// route and n choose the request that fails in the first run.
		route string
		n     int
		step  planDropStep
		sent  []string
		want  string
		retry []string
	}{
		{"second dismissal fails", second.dismissal(2), 1, planDropReply(http.StatusInternalServerError, "down"),
			slices.Concat(precheck, first.dismissed(2), second.dismissed(2)), "feature-subject v2 is still pending",
			slices.Concat(verified, second.dismissed(2))},
		{"interrupted after the intent", first.record(), 2, planDropReply(http.StatusInternalServerError, "down"),
			slices.Concat(precheck, first.read()[:1]), "answered 500",
			slices.Concat(precheck, first.dismissed(2), second.dismissed(2))},
		{"interrupted after both dismissals", second.record(), 3, planDropReply(http.StatusInternalServerError, "down"),
			slices.Concat(precheck, first.dismissed(2), second.read(), []string{second.dismissal(2)}, second.read()[:1]), "answered 500",
			slices.Concat(verified, second.read())},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPlanDropProof(t)
			before := p.write(first, second)
			for path := range first.files {
				if before[path] == "" {
					t.Fatalf("%s is missing before the drop", path)
				}
			}
			intended := before.intended(t, first, second)
			reached := false
			p.on(tc.route, tc.n, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
				reached = true
				if got := p.draft(); !reflect.DeepEqual(got, intended) {
					t.Errorf("draft when %s arrived = %v, want both items whole with their intent", tc.route, slices.Sorted(maps.Keys(got)))
				}
				tc.step(w, r, next)
			})
			out, err := p.drop(tc.sent, first.id, second.id)
			if err == nil || !strings.Contains(err.Error(), tc.want) || out != "" || !reached {
				t.Fatalf("drop: %v, output %q, failure reached %v", err, out, reached)
			}
			p.expectDraft(intended)

			p.reset()
			out, err = p.drop(tc.retry, first.id, second.id)
			if err != nil || out != "dropped "+first.id+"\ndropped "+second.id+"\n" {
				t.Fatalf("retry: %v, output %q", err, out)
			}
			p.expectDraft(before.dropped(t, first, second))
		})
	}
}

// The push record outlives the files, so a drop that stops
// between the two resumes from the record alone.
func TestPlanDropProofFilelessRetry(t *testing.T) {
	first, second := planDropSubjects[PlanKindRequirement], planDropSubjects[PlanKindSystemDesign]
	sent := slices.Concat(first.read(), second.read(), first.dismissed(2), second.dismissed(2))
	readTwice := func(items ...planDropItem) (requests []string) {
		for range 2 {
			for _, item := range items {
				requests = append(requests, item.read()...)
			}
		}
		return requests
	}
	for _, tc := range []struct {
		name string
		// save is the state save that fails. Save 1 is the intent.
		save      int
		wantOut   string
		after     func(before planDropDraft) planDropDraft
		retryIDs  []string
		retrySent []string
		retryOut  string
		final     []planDropItem
	}{
		{"first cleanup", 2, "", func(d planDropDraft) planDropDraft { return d.intended(t, first, second).withoutFiles(first) },
			[]string{first.id, second.id}, readTwice(first, second), "dropped " + first.id + "\ndropped " + second.id + "\n", []planDropItem{first, second}},
		{"second cleanup", 3, "dropped " + first.id + "\n", func(d planDropDraft) planDropDraft {
			return d.intended(t, second).dropped(t, first).withoutFiles(second)
		},
			[]string{second.id}, readTwice(second), "dropped " + second.id + "\n", []planDropItem{first, second}},
		{"whole draft", 2, "", func(d planDropDraft) planDropDraft { return d.intended(t, first, second).withoutFiles(first) },
			nil, readTwice(second, first), "dropped " + second.id + "\ndropped " + planDropOther.id + "\ndropped " + first.id + "\n", []planDropItem{first, second, planDropOther}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPlanDropProof(t)
			before := p.write(first, second)
			failed, restore := failPlanDropSave(t, tc.save)
			out, err := p.drop(sent, first.id, second.id)
			if err == nil || !strings.Contains(err.Error(), "update state: ") || !errors.Is(err, errPlanDropSave) || out != tc.wantOut || *failed != 1 {
				t.Fatalf("drop: %v, output %q, %d failed save(s)", err, out, *failed)
			}
			p.expectDraft(tc.after(before))

			restore()
			p.reset()
			out, err = p.drop(tc.retrySent, tc.retryIDs...)
			if err != nil || out != tc.retryOut {
				t.Fatalf("retry: %v, output %q", err, out)
			}
			p.expectDraft(before.dropped(t, tc.final...))
		})
	}
}

// The intent of every item is on disk when the first dismissal
// arrives.
func TestPlanDropProofIntentAtPost(t *testing.T) {
	p := newPlanDropProof(t)
	first, second := planDropSubjects[PlanKindRequirement], planDropSubjects[PlanKindSystemDesign]
	before := p.write(first, second)
	reached := false
	p.on(first.dismissal(2), 1, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		reached = true
		state := p.draft().state(t)
		for _, item := range []planDropItem{first, second} {
			record := state.Pushes[item.id]
			if record.Phase != PlanPushDropping || record.DropIntentAt == nil || !record.DropIntentAt.Equal(planDropProofNow) {
				t.Errorf("%s at the first dismissal: phase %q, intent at %v; want %q at %v", item.id, record.Phase, record.DropIntentAt, PlanPushDropping, planDropProofNow)
			}
		}
		next.ServeHTTP(w, r)
	})
	out, err := p.run(first.id, second.id)
	if err != nil || !reached || out != "dropped "+first.id+"\ndropped "+second.id+"\n" {
		t.Fatalf("drop: %v, output %q, dismissal reached %v", err, out, reached)
	}
	p.expectDismissals(first.dismissal(2), second.dismissal(2))
	p.expectDraft(before.dropped(t, first, second))
}

// A failed intent save sends no dismissal and changes nothing.
func TestPlanDropProofIntentSaveFailure(t *testing.T) {
	p := newPlanDropProof(t)
	first, second := planDropSubjects[PlanKindRequirement], planDropSubjects[PlanKindSystemDesign]
	before := p.write(first, second)
	failed, restore := failPlanDropSave(t, 1)
	out, err := p.run(first.id, second.id)
	if err == nil || !strings.Contains(err.Error(), "save dropping state") || !errors.Is(err, errPlanDropSave) || out != "" || *failed != 1 {
		t.Fatalf("drop: %v, output %q, %d failed save(s)", err, out, *failed)
	}
	p.expectDismissals()
	p.expectDraft(before)

	restore()
	p.reset()
	out, err = p.run(first.id, second.id)
	if err != nil || out != "dropped "+first.id+"\ndropped "+second.id+"\n" {
		t.Fatalf("drop with a working writer: %v, output %q", err, out)
	}
	p.expectDismissals(first.dismissal(2), second.dismissal(2))
	p.expectDraft(before.dropped(t, first, second))
}

var errPlanDropSave = errors.New("injected drop state failure")

// failPlanDropSave fails the nth state save from now and counts the failures.
// The returned function restores the writer, and the test's cleanup does too.
func failPlanDropSave(t *testing.T, n int) (failed *int, restore func()) {
	t.Helper()
	previous := planStateWriter.rename
	calls := 0
	failed = new(int)
	planStateWriter.rename = func(oldPath, newPath string) error {
		if calls++; calls == n {
			*failed++
			return errPlanDropSave
		}
		return previous(oldPath, newPath)
	}
	restore = func() { planStateWriter.rename = previous }
	t.Cleanup(restore)
	return failed, restore
}
