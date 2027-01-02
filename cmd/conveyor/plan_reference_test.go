package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// writePlanReference writes references/<name>.md under root.
func writePlanReference(t *testing.T, root, name, content string) {
	t.Helper()
	dir := filepath.Join(root, PlanLayerReferences)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name+".md"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func planReferencePush(t *testing.T, f *referenceTestFactory, root string, opts planPushOptions) (string, error) {
	t.Helper()
	opts.Layer = PlanLayerReferences
	var out bytes.Buffer
	err := runPlanPush(t.Context(), root, opts, f.api, &out)
	return out.String(), err
}

// Offline check reads strict front matter, bounds the body before trimming,
// applies the server's Markdown rules, and refuses two items with one target.
func TestPlanReferenceCheck(t *testing.T) {
	body := "# Guide\n"
	for _, test := range []struct {
		name    string
		file    string
		content string
		wantErr string
	}{
		{"create", "guide", "---\nmode: create\nname: Guide\n---\n" + body, ""},
		{"revise", "guide", "---\nmode: revise\ndocument_id: ref-1\nbase_version: 2\n---\n" + body, ""},
		{"exact limit multibyte", "guide", "---\nmode: create\nname: Guide\n---\n" + strings.Repeat("é", core.MaxReferenceDocumentBytes/2), ""},
		{"one byte over before trimming", "guide", "---\nmode: create\nname: Guide\n---\n" + strings.Repeat("a", core.MaxReferenceDocumentBytes) + "\n", "exceeds 2 MiB"},
		{"exact limit with LF ending", "guide", "---\nmode: create\nname: Guide\n---\n" + strings.Repeat("a", core.MaxReferenceDocumentBytes-1) + "\n", ""},
		{"over by one with LF ending", "guide", "---\nmode: create\nname: Guide\n---\n" + strings.Repeat("a", core.MaxReferenceDocumentBytes-1) + "\n\n", "exceeds 2 MiB"},
		{"exact limit with CRLF ending", "guide", "---\r\nmode: create\r\nname: Guide\r\n---\r\n" + strings.Repeat("a", core.MaxReferenceDocumentBytes-2) + "\r\n", ""},
		{"over by one with CRLF ending", "guide", "---\r\nmode: create\r\nname: Guide\r\n---\r\n" + strings.Repeat("a", core.MaxReferenceDocumentBytes-1) + "\r\n", "exceeds 2 MiB"},
		{"no front matter", "guide", body, "front matter with mode"},
		{"unknown field", "guide", "---\nmode: create\nname: Guide\ntitle: X\n---\n" + body, "field title not found"},
		{"create without name", "guide", "---\nmode: create\n---\n" + body, "needs name"},
		{"create with base", "guide", "---\nmode: create\nname: Guide\nbase_version: 1\n---\n" + body, "only to mode: revise"},
		{"revise without base", "guide", "---\nmode: revise\ndocument_id: ref-1\n---\n" + body, "positive base_version"},
		{"revise with name", "guide", "---\nmode: revise\nname: Guide\ndocument_id: ref-1\nbase_version: 1\n---\n" + body, "only to mode: create"},
		{"bad mode", "guide", "---\nmode: replace\nname: Guide\n---\n" + body, "create or revise"},
		{"fence name", "guide", "---\nmode: create\nname: Guide ```\n---\n" + body, "backticks or tildes"},
		{"binary body", "guide", "---\nmode: create\nname: Guide\n---\n%PDF\x00", "must contain text"},
		{"empty body", "guide", "---\nmode: create\nname: Guide\n---\n  \n", "must not be empty"},
		{"large metadata", "guide", "---\nmode: create\nname: Guide\n# " + strings.Repeat("x", planReferenceMetadataLimit) + "\n---\n" + body, "front matter holds"},
		{"bad local name", "Guide", "---\nmode: create\nname: Guide\n---\n" + body, "draft-local name"},
	} {
		root := t.TempDir()
		writePlanReference(t, root, test.file, test.content)
		draft, diagnostics, err := ReadPlanDraft(t.Context(), root)
		if err != nil {
			t.Fatal(err)
		}
		checked, err := CheckPlanDraft(t.Context(), draft)
		if err != nil {
			t.Fatal(err)
		}
		all := append(diagnostics, checked...)
		if test.wantErr == "" {
			if len(all) != 0 || len(draft.References) != 1 || len(draft.Items) != 0 {
				t.Fatalf("%s: diagnostics=%v references=%d items=%d", test.name, all, len(draft.References), len(draft.Items))
			}
			continue
		}
		if len(all) != 1 || !strings.Contains(all[0].String(), test.wantErr) {
			t.Fatalf("%s: diagnostics=%v, want %q", test.name, all, test.wantErr)
		}
	}

	root := t.TempDir()
	writePlanReference(t, root, "one", "---\nmode: create\nname: Guide\n---\n"+body)
	writePlanReference(t, root, "two", "---\nmode: create\nname: guide\n---\n"+body)
	draft, _, err := ReadPlanDraft(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	checked, err := CheckPlanDraft(t.Context(), draft)
	if err != nil {
		t.Fatal(err)
	}
	if len(checked) != 2 || !strings.Contains(checked[0].String(), "target the same name guide") {
		t.Fatalf("duplicate targets=%v", checked)
	}
}

// A dry run writes nothing. A push publishes at once with no proposal, a
// repeated push is unchanged, a changed created item must become a revision,
// and a revision publishes the next version. Reference items need no
// approval, refuse --confirm and drop, and leave other layers untouched.
func TestPlanReferencePushLifecycle(t *testing.T) {
	clearReferenceClaimEnv(t)
	f := newReferenceTestFactory(t)
	root := t.TempDir()
	writePlanReference(t, root, "guide", "---\nmode: create\nname: Guide\n---\n# Guide one\n")
	writePlanFile(t, root, "requirements/req-ref-mixed.md", "---\nmode: create\n---\n# Mixed\n\n```conveyor:requirements\n- id: REQ-1\n  statement: The system keeps a mixed draft.\n  acceptance:\n    - id: AC-1.1\n      statement: When a person pushes references, the system shall keep the requirement unpushed.\n```\n")

	out, err := planReferencePush(t, f, root, planPushOptions{DryRun: true})
	if err != nil || !strings.Contains(out, `would publish draft:ref/guide: POST /v1/reference-documents (multipart form, name "Guide", file guide.md`) {
		t.Fatalf("dry run out=%q err=%v", out, err)
	}
	if _, statErr := os.Stat(planStatePath(root)); !os.IsNotExist(statErr) || len(f.documents(t)) != 0 {
		t.Fatalf("dry run wrote state or published: stat=%v documents=%d", statErr, len(f.documents(t)))
	}
	if _, err = planReferencePush(t, f, root, planPushOptions{Confirm: true}); err == nil || !strings.Contains(err.Error(), "--confirm does not apply") {
		t.Fatalf("--confirm err=%v", err)
	}

	if out, err = planReferencePush(t, f, root, planPushOptions{}); err != nil {
		t.Fatalf("push: %v\n%s", err, out)
	}
	documents := f.documents(t)
	if len(documents) != 1 || !strings.Contains(out, "published draft:ref/guide as "+documents[0].ID+" version 1") {
		t.Fatalf("documents=%+v out=%q", documents, out)
	}
	documentID := documents[0].ID
	if requirements, _ := f.store.ListRequirements(f.ctx, true); len(requirements) != 0 {
		t.Fatalf("reference push posted other layers: %+v", requirements)
	}
	if pending, _ := f.store.ListPendingProposals(f.ctx); len(pending) != 0 {
		t.Fatalf("reference push raised proposals: %+v", pending)
	}
	if out, err = planReferencePush(t, f, root, planPushOptions{}); err != nil || !strings.Contains(out, "unchanged draft:ref/guide") || len(f.versions(t, documentID)) != 1 {
		t.Fatalf("repeat push out=%q err=%v", out, err)
	}

	writePlanReference(t, root, "guide", "---\nmode: create\nname: Guide\n---\n# Guide changed\n")
	if out, err = planReferencePush(t, f, root, planPushOptions{}); err == nil || !strings.Contains(out, "set mode: revise, document_id: "+documentID+", and base_version: 1") {
		t.Fatalf("changed create out=%q err=%v", out, err)
	}
	writePlanReference(t, root, "guide", "---\nmode: revise\ndocument_id: "+documentID+"\nbase_version: 1\n---\n# Guide two\n")
	if out, err = planReferencePush(t, f, root, planPushOptions{}); err != nil || !strings.Contains(out, "version 2") {
		t.Fatalf("revise out=%q err=%v", out, err)
	}
	versions := f.versions(t, documentID)
	if len(versions) != 2 || versions[0].Content != "# Guide one" || versions[1].Content != "# Guide two" || versions[1].SupersedesVersion != 1 {
		t.Fatalf("history=%+v", versions)
	}

	draft, _, err := ReadPlanDraft(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	rows := planReferenceStatus(draft)
	if len(rows) != 1 || rows[0].State != planReferenceNoApproval || rows[0].pushed() != documentID+" v2" {
		t.Fatalf("status rows=%+v", rows)
	}
	if statusRows := PlanStatus(draft); len(statusRows) != 1 || statusRows[0].ItemID != "req-ref-mixed" || statusRows[0].State != PlanItemPending {
		t.Fatalf("other layers' status=%+v", statusRows)
	}
	digest, _ := PlanReferenceDigest(draft.References[0])
	if _, failures, _ := approvePlanItems(draft, []string{"draft:ref/guide@" + digest}); len(failures) != 1 || !strings.Contains(failures[0].Reason, "needs no approval") {
		t.Fatalf("approve failures=%+v", failures)
	}
	if _, err = resolvePlanDropTargets(draft, []string{"draft:ref/guide"}); err == nil || !strings.Contains(err.Error(), "never removes a published reference document") {
		t.Fatalf("drop err=%v", err)
	}
	if record := draft.State.References["draft:ref/guide"]; record.Phase != PlanReferencePublished || record.Version != 2 || record.Server != f.api.base || record.Workspace != "demo" {
		t.Fatalf("record=%+v", record)
	}

	// A revision from a version older than the one push published is refused.
	writePlanReference(t, root, "guide", "---\nmode: revise\ndocument_id: "+documentID+"\nbase_version: 1\n---\n# Guide stale\n")
	if out, err = planReferencePush(t, f, root, planPushOptions{}); err == nil || !strings.Contains(out, "and base_version: 2") || len(f.versions(t, documentID)) != 2 {
		t.Fatalf("stale base out=%q err=%v", out, err)
	}
	// Another draft without a record is refused by the server-state pre-check.
	other := t.TempDir()
	writePlanReference(t, other, "guide", "---\nmode: revise\ndocument_id: "+documentID+"\nbase_version: 1\n---\n# Guide stale\n")
	if out, err = planReferencePush(t, f, other, planPushOptions{}); err == nil || !strings.Contains(out, "is at version 2, not base_version 1") || len(f.versions(t, documentID)) != 2 {
		t.Fatalf("server stale base out=%q err=%v", out, err)
	}
}

// A lost answer leaves intent, and the rerun adopts the version that landed
// instead of posting again. A failure before sending stops the layer, and the
// rerun publishes only what is missing. Intent never adopts other text.
func TestPlanReferencePushRecovery(t *testing.T) {
	clearReferenceClaimEnv(t)
	f := newReferenceTestFactory(t)
	root := t.TempDir()
	writePlanReference(t, root, "alpha", "---\nmode: create\nname: Alpha\n---\n# Alpha\n")
	writePlanReference(t, root, "beta", "---\nmode: create\nname: Beta\n---\n# Beta\n")

	// The first post lands but its answer is lost. The second fails before it
	// is sent.
	f.transport.fail = func(post int) (bool, bool) { return post == 2, post == 1 }
	if out, err := planReferencePush(t, f, root, planPushOptions{}); err == nil || !strings.Contains(err.Error(), "draft:ref/alpha") {
		t.Fatalf("lost answer out=%q err=%v", out, err)
	}
	if documents := f.documents(t); len(documents) != 1 {
		t.Fatalf("after lost answer documents=%+v", documents)
	}
	f.transport.fail = func(post int) (bool, bool) { return true, false }
	draft, _, _ := ReadPlanDraft(t.Context(), root)
	if record := draft.State.References["draft:ref/alpha"]; record.Phase != PlanReferenceIntent {
		t.Fatalf("alpha record=%+v, want intent", record)
	}
	// The rerun adopts alpha without a post, then fails beta before sending.
	out, err := planReferencePush(t, f, root, planPushOptions{})
	if err == nil || !strings.Contains(out, "recorded draft:ref/alpha") || !strings.Contains(err.Error(), "draft:ref/beta") {
		t.Fatalf("adopt out=%q err=%v", out, err)
	}
	f.transport.fail = nil
	if out, err = planReferencePush(t, f, root, planPushOptions{}); err != nil || !strings.Contains(out, "unchanged draft:ref/alpha") || !strings.Contains(out, "published draft:ref/beta") {
		t.Fatalf("finish out=%q err=%v", out, err)
	}
	documents := f.documents(t)
	if len(documents) != 2 {
		t.Fatalf("documents=%+v, want alpha and beta once each", documents)
	}
	for _, document := range documents {
		if len(f.versions(t, document.ID)) != 1 {
			t.Fatalf("%s has extra versions", document.ID)
		}
	}

	// An intent whose name now belongs to other text is never adopted.
	root = t.TempDir()
	writePlanReference(t, root, "alpha", "---\nmode: create\nname: Alpha\n---\n# Other alpha\n")
	draft, _, err = ReadPlanDraft(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	digest, _ := PlanReferenceDigest(draft.References[0])
	draft.State.References = map[string]PlanReferenceRecord{"draft:ref/alpha": {Digest: digest, Phase: PlanReferenceIntent, Server: f.api.base, Workspace: "demo", Name: "Alpha", Filename: "alpha.md", ContentSHA256: planReferenceTextSHA256("# Other alpha")}}
	if err = SavePlanState(root, draft.State); err != nil {
		t.Fatal(err)
	}
	if out, err = planReferencePush(t, f, root, planPushOptions{}); err == nil || !strings.Contains(out, "holds other text") {
		t.Fatalf("collision out=%q err=%v", out, err)
	}
	// An intent that records no target is never reconciled by guesswork.
	draft.State.References["draft:ref/alpha"] = PlanReferenceRecord{Digest: digest, Phase: PlanReferenceIntent, Server: f.api.base, Workspace: "demo"}
	if err = SavePlanState(root, draft.State); err != nil {
		t.Fatal(err)
	}
	if out, err = planReferencePush(t, f, root, planPushOptions{}); err == nil || !strings.Contains(out, "names no target") {
		t.Fatalf("targetless intent out=%q err=%v", out, err)
	}
	// A record from another factory is refused.
	draft.State.References["draft:ref/alpha"] = PlanReferenceRecord{Digest: digest, Phase: PlanReferencePublished, Server: "https://other.example", Workspace: "demo", DocumentID: "ref-x", Version: 1}
	if err = SavePlanState(root, draft.State); err != nil {
		t.Fatal(err)
	}
	if out, err = planReferencePush(t, f, root, planPushOptions{}); err == nil || !strings.Contains(out, "push it from that factory") {
		t.Fatalf("other factory out=%q err=%v", out, err)
	}
}

// A publication whose reply is lost is found by its recorded target, even
// after the item changes. A changed create never posts a second document, and
// a revision of the landed document continues from it.
func TestPlanReferenceLostReplyThenChangedItem(t *testing.T) {
	clearReferenceClaimEnv(t)
	f := newReferenceTestFactory(t)
	root := t.TempDir()
	writePlanReference(t, root, "guide", "---\nmode: create\nname: Alpha\n---\n# Alpha\r\n")
	f.transport.fail = func(post int) (bool, bool) { return false, post == 1 }
	if _, err := planReferencePush(t, f, root, planPushOptions{}); err == nil {
		t.Fatal("lost reply reported success")
	}
	f.transport.fail = nil
	documents := f.documents(t)
	if len(documents) != 1 {
		t.Fatalf("documents=%+v", documents)
	}
	alpha := documents[0].ID
	if stored := f.versions(t, alpha); stored[0].Content != "# Alpha" {
		t.Fatalf("stored=%q", stored[0].Content)
	}

	writePlanReference(t, root, "guide", "---\nmode: create\nname: Beta\n---\n# Beta\n")
	posts := f.transport.post
	out, err := planReferencePush(t, f, root, planPushOptions{})
	if err == nil || !strings.Contains(out, "set mode: revise, document_id: "+alpha+", and base_version: 1") || f.transport.post != posts || len(f.documents(t)) != 1 {
		t.Fatalf("changed create out=%q err=%v posts=%d->%d documents=%d", out, err, posts, f.transport.post, len(f.documents(t)))
	}
	writePlanReference(t, root, "guide", "---\nmode: revise\ndocument_id: "+alpha+"\nbase_version: 1\n---\n# Alpha two\n")
	if out, err = planReferencePush(t, f, root, planPushOptions{}); err != nil || !strings.Contains(out, "published draft:ref/guide as "+alpha+" version 2") || len(f.documents(t)) != 1 {
		t.Fatalf("revision out=%q err=%v", out, err)
	}
}

// Two pushes racing from one base make one new version, because the store
// compares the base inside its locked write.
func TestPlanReferenceConcurrentRevisions(t *testing.T) {
	clearReferenceClaimEnv(t)
	f := newReferenceTestFactory(t)
	document, _, err := f.store.CreateReferenceDocument(f.ctx, core.ReferenceDocument{ID: "ref-race", Name: "Race"}, core.ReferenceDocumentVersion{Filename: "race.md", ContentType: "text/markdown", Content: "# One"})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for index := range 2 {
		root := t.TempDir()
		writePlanReference(t, root, "race", "---\nmode: revise\ndocument_id: "+document.ID+"\nbase_version: 1\n---\n# Two from "+string(rune('a'+index))+"\n")
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = planReferencePush(t, f, root, planPushOptions{})
		}()
	}
	wg.Wait()
	if versions := f.versions(t, document.ID); len(versions) != 2 {
		t.Fatalf("racing revisions made %d versions, want 2", len(versions))
	}
}

// The draft push forwards the claim environment, the server refuses a live
// claim at every stage, and half a claim is refused before any request.
func TestPlanReferencePushForwardsClaim(t *testing.T) {
	f := newReferenceTestFactory(t)
	root := t.TempDir()
	writePlanReference(t, root, "guide", "---\nmode: create\nname: Guide\n---\n# Guide\n")
	t.Setenv("CONVEYOR_WORK_ORDER_ID", "ref-order-half")
	t.Setenv("CONVEYOR_SESSION_ID", "")
	if _, err := planReferencePush(t, f, root, planPushOptions{}); err == nil || !strings.Contains(err.Error(), "both be set") {
		t.Fatalf("half claim err=%v", err)
	}
	for _, stage := range []core.Stage{core.StageSpec, core.StageImplement, core.StageVerify, core.StageReview, core.StageRisk} {
		order, session := f.liveClaim(t, "draft-"+string(stage), stage)
		t.Setenv("CONVEYOR_WORK_ORDER_ID", order)
		t.Setenv("CONVEYOR_SESSION_ID", session)
		if _, err := planReferencePush(t, f, root, planPushOptions{}); err == nil || !strings.Contains(err.Error(), "named_claim_live") {
			t.Fatalf("%s: err=%v", stage, err)
		}
		if documents := f.documents(t); len(documents) != 0 {
			t.Fatalf("%s: live claim published %+v", stage, documents)
		}
	}
}
