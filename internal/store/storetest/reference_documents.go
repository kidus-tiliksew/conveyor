package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// RunReferenceDocumentConformance verifies the shared reference-document
// contract against both memory and Postgres adapters.
func RunReferenceDocumentConformance(t *testing.T, st store.Store, ctx context.Context) {
	t.Helper()
	documentID := "ref-" + core.NewTaskID()
	document, first, err := st.CreateReferenceDocument(ctx,
		core.ReferenceDocument{ID: documentID, Name: "Product Overview " + documentID},
		core.ReferenceDocumentVersion{Filename: "overview.md", ContentType: "text/markdown", Content: "# Product\n\nInitial."})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.CreateReferenceDocument(ctx,
		core.ReferenceDocument{ID: "ref-" + core.NewTaskID(), Name: strings.ToUpper(document.Name)},
		core.ReferenceDocumentVersion{Filename: "duplicate.md", ContentType: "text/markdown", Content: "# Duplicate"}); err == nil {
		t.Fatal("case-insensitive live-name duplicate was accepted")
	}
	// Live names compare as lower(name) without trimming or PAD SPACE, as the
	// Postgres index reference_documents_live_name_idx does: a trailing space
	// makes a distinct name, and case folding still applies to it (DEC-70).
	padded, _, err := st.CreateReferenceDocument(ctx,
		core.ReferenceDocument{ID: "ref-" + core.NewTaskID(), Name: document.Name + " "},
		core.ReferenceDocumentVersion{Filename: "padded.md", ContentType: "text/markdown", Content: "# Padded"})
	if err != nil {
		t.Fatalf("trailing-space name distinct from a live name: %v", err)
	}
	if live, listErr := st.ListReferenceDocuments(ctx, false); listErr != nil || !containsReferenceDocument(live, document.ID) || !containsReferenceDocument(live, padded.ID) {
		t.Fatalf("live documents with padded name=%+v err=%v", live, listErr)
	}
	if _, _, err = st.CreateReferenceDocument(ctx,
		core.ReferenceDocument{ID: "ref-" + core.NewTaskID(), Name: strings.ToUpper(document.Name) + " "},
		core.ReferenceDocumentVersion{Filename: "duplicate.md", ContentType: "text/markdown", Content: "# Duplicate"}); !errors.Is(err, store.ErrReferenceDocumentNameConflict) {
		t.Fatalf("case-insensitive padded duplicate: %v", err)
	}

	results := make(chan struct {
		version core.ReferenceDocumentVersion
		err     error
	}, 2)
	for index := range 2 {
		go func(index int) {
			version, supersedeErr := st.SupersedeReferenceDocument(ctx, document.ID,
				core.ReferenceDocumentVersion{Filename: "overview.md", ContentType: "text/markdown", Content: fmt.Sprintf("# Product\n\nRevision %d.", index+2)})
			results <- struct {
				version core.ReferenceDocumentVersion
				err     error
			}{version, supersedeErr}
		}(index)
	}
	versions := []int{first.Version}
	for range 2 {
		result := <-results
		if result.err != nil {
			t.Fatal(result.err)
		}
		versions = append(versions, result.version.Version)
	}
	sort.Ints(versions)
	if fmt.Sprint(versions) != "[1 2 3]" {
		t.Fatalf("serialized supersede versions=%v, want [1 2 3]", versions)
	}
	runReferenceDocumentBaseVersion(t, st, ctx, document.ID)

	session, err := st.CreatePlanningSession(ctx, core.PlanningSession{ID: "session-" + core.NewTaskID(), Title: "Reference consultation"})
	if err != nil {
		t.Fatal(err)
	}
	if err = st.RecordReferenceDocumentConsulted(ctx, document.ID, 99, session.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing version consultation error=%v, want ErrNotFound", err)
	}
	if err = st.RecordReferenceDocumentConsulted(ctx, document.ID, 3, "session-missing"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing session consultation error=%v, want ErrNotFound", err)
	}
	if err = st.RecordReferenceDocumentConsulted(ctx, document.ID, 3, session.ID); err != nil {
		t.Fatal(err)
	}

	if err = st.DeleteReferenceDocument(ctx, document.ID); err != nil {
		t.Fatal(err)
	}
	if err = st.DeleteReferenceDocument(ctx, document.ID); err != nil {
		t.Fatalf("idempotent repeated delete: %v", err)
	}
	if live, listErr := st.ListReferenceDocuments(ctx, false); listErr != nil || containsReferenceDocument(live, document.ID) {
		t.Fatalf("live documents after delete=%+v err=%v", live, listErr)
	}
	if all, listErr := st.ListReferenceDocuments(ctx, true); listErr != nil || !containsReferenceDocument(all, document.ID) {
		t.Fatalf("all documents after delete=%+v err=%v", all, listErr)
	}
	unrelatedTaskID := "unrelated-" + core.NewTaskID()
	unrelatedTask := core.Task{ID: unrelatedTaskID, Workspace: document.Workspace, Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/" + unrelatedTaskID, State: core.TaskQueued, CreatedAt: time.Now().UTC()}
	if err = st.CreateTask(ctx, unrelatedTask); err != nil {
		t.Fatal(err)
	}
	if err = st.AppendEvent(ctx, core.Event{TaskID: unrelatedTask.ID, Kind: "planning.unrelated", Payload: core.JSONPayload(map[string]any{"workspace_id": document.Workspace, "document_id": document.ID})}); err != nil {
		t.Fatal(err)
	}
	events, err := st.ListReferenceDocumentEvents(ctx, document.ID)
	if err != nil {
		t.Fatal(err)
	}
	deleteEvents := 0
	for _, event := range events {
		if event.Kind == "planning.unrelated" {
			t.Fatalf("unrelated event leaked into reference history: %+v", event)
		}
		if event.TaskID != "" {
			t.Fatalf("reference event is task-bound: %+v", event)
		}
		if event.Kind == "reference_document.deleted" {
			deleteEvents++
			var payload map[string]any
			if json.Unmarshal(event.Payload, &payload) != nil || payload["version"] != float64(4) {
				t.Fatalf("delete payload=%s, want current version 4", event.Payload)
			}
		}
	}
	if deleteEvents != 1 {
		t.Fatalf("delete events=%d, want exactly one after repeated delete", deleteEvents)
	}
	if _, _, err = st.CreateReferenceDocument(ctx,
		core.ReferenceDocument{ID: "ref-" + core.NewTaskID(), Name: document.Name},
		core.ReferenceDocumentVersion{Filename: "replacement.md", ContentType: "text/markdown", Content: "# Replacement"}); err != nil {
		t.Fatalf("reusing a soft-deleted document name: %v", err)
	}
}

// runReferenceDocumentBaseVersion proves that a writer naming its predecessor
// appends only onto that exact version, that a stale predecessor leaves the
// history and events unchanged, and that two writers racing from one base
// produce one new version. The document is at version 3 on entry and at
// version 4 on return.
func runReferenceDocumentBaseVersion(t *testing.T, st store.Store, ctx context.Context, documentID string) {
	t.Helper()
	eventsBefore, err := st.ListReferenceDocumentEvents(ctx, documentID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.SupersedeReferenceDocument(ctx, documentID,
		core.ReferenceDocumentVersion{Filename: "overview.md", ContentType: "text/markdown", Content: "# Stale", SupersedesVersion: 2})
	if !errors.Is(err, store.ErrReferenceDocumentVersionConflict) {
		t.Fatalf("stale base supersede error=%v, want ErrReferenceDocumentVersionConflict", err)
	}
	if _, err = st.SupersedeReferenceDocument(ctx, "ref-missing-"+core.NewTaskID(),
		core.ReferenceDocumentVersion{Filename: "overview.md", ContentType: "text/markdown", Content: "# Missing", SupersedesVersion: 1}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing document with base error=%v, want ErrNotFound", err)
	}
	history, err := st.ListReferenceDocumentVersions(ctx, documentID)
	if err != nil || len(history) != 3 {
		t.Fatalf("history after stale base=%d err=%v, want 3 versions", len(history), err)
	}
	if eventsAfter, listErr := st.ListReferenceDocumentEvents(ctx, documentID); listErr != nil || len(eventsAfter) != len(eventsBefore) {
		t.Fatalf("events after stale base=%d err=%v, want %d", len(eventsAfter), listErr, len(eventsBefore))
	}

	results := make(chan error, 2)
	for index := range 2 {
		go func(index int) {
			_, supersedeErr := st.SupersedeReferenceDocument(ctx, documentID,
				core.ReferenceDocumentVersion{Filename: "overview.md", ContentType: "text/markdown", Content: fmt.Sprintf("# Product\n\nBased on 3, writer %d.", index), SupersedesVersion: 3})
			results <- supersedeErr
		}(index)
	}
	succeeded, conflicted := 0, 0
	for range 2 {
		switch result := <-results; {
		case result == nil:
			succeeded++
		case errors.Is(result, store.ErrReferenceDocumentVersionConflict):
			conflicted++
		default:
			t.Fatal(result)
		}
	}
	if succeeded != 1 || conflicted != 1 {
		t.Fatalf("racing writers from one base: succeeded=%d conflicted=%d, want 1 and 1", succeeded, conflicted)
	}
	current, err := st.GetReferenceDocumentVersion(ctx, documentID, 4)
	if err != nil || current.SupersedesVersion != 3 {
		t.Fatalf("version 4=%+v err=%v, want predecessor 3", current, err)
	}
	if prior, priorErr := st.GetReferenceDocumentVersion(ctx, documentID, 3); priorErr != nil || !strings.Contains(prior.Content, "Revision") {
		t.Fatalf("prior version 3=%+v err=%v, want retained text", prior, priorErr)
	}
	if document, getErr := st.GetReferenceDocument(ctx, documentID); getErr != nil || document.CurrentVersion != 4 {
		t.Fatalf("document after based supersede=%+v err=%v, want current version 4", document, getErr)
	}
}

func containsReferenceDocument(documents []core.ReferenceDocument, id string) bool {
	for _, document := range documents {
		if document.ID == id {
			return true
		}
	}
	return false
}
