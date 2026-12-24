package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/monitor"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// runDriftAmendmentConformance covers the requirements_amended lifecycle on
// every backend: the outcome proposes a requirement revision and leaves the
// drift open, and only confirmation of that exact linked version closes it
// inside the confirmation transaction (DEC-46; req-delivery-and-forge AC-4.2,
// AC-4.3; component-monitor-drift).
func runDriftAmendmentConformance(t *testing.T, factory RequirementFactory) {
	t.Run("drift amendment stays open until its linked version is confirmed", func(t *testing.T) {
		for _, documentDrift := range []bool{false, true} {
			t.Run(fmt.Sprintf("document=%t", documentDrift), func(t *testing.T) {
				x := newDriftAmendmentFixture(t, factory)
				drift := x.recordDrift(t, documentDrift)
				other := x.confirmedRequirement(t, "Unrelated intent")

				proposed, err := x.monitor.ResolveDrift(x.ctx, drift.ID, "requirements_amended", x.requirement.ID)
				if err != nil || proposed.RequirementID != x.requirement.ID || proposed.Outcome != "" || !proposed.ResolvedAt.IsZero() {
					t.Fatalf("proposal drift=%+v err=%v", proposed, err)
				}
				x.assertOpen(t, drift.ID, x.requirement.ID)
				versions := x.versions(t)
				if len(versions) != 2 || versions[1].OriginDriftID != drift.ID || versions[1].Origin != core.RequirementOriginDriftAmendment || versions[1].Confirmed {
					t.Fatalf("amendment versions=%+v", versions)
				}
				// A retry reuses the live pending amendment.
				if retried, retryErr := x.monitor.ResolveDrift(x.ctx, drift.ID, "requirements_amended", ""); retryErr != nil || retried.Outcome != "" || retried.RequirementID != x.requirement.ID {
					t.Fatalf("retry drift=%+v err=%v", retried, retryErr)
				}
				if len(x.versions(t)) != 2 {
					t.Fatalf("retry inserted another amendment: %+v", x.versions(t))
				}
				// A retry naming a different requirement is refused.
				if _, retryErr := x.monitor.ResolveDrift(x.ctx, drift.ID, "requirements_amended", other.ID); !errors.Is(retryErr, monitor.ErrRequirementIDInvalid) {
					t.Fatalf("relink error=%v", retryErr)
				}
				if count := x.reconciledEvents(t, drift.TaskID); count != 0 {
					t.Fatalf("open amendment emitted %d reconciliation events", count)
				}

				if _, _, err = x.st.ConfirmRequirementVersion(x.ctx, x.requirement.ID, versions[1].Version); err != nil {
					t.Fatal(err)
				}
				closed := x.assertClosed(t, drift, "requirements_amended")
				if count := x.reconciledEvents(t, drift.TaskID); count != 1 {
					t.Fatalf("reconciliation events=%d, want 1", count)
				}
				x.assertReconciledPayload(t, drift.TaskID, versions[1].Version)
				if documentDrift {
					x.assertDocumentResolved(t, drift.SystemDesignID, versions[1].Version, 1)
				}
				// Confirmation replay and resolution replay record nothing new.
				if _, _, err = x.st.ConfirmRequirementVersion(x.ctx, x.requirement.ID, versions[1].Version); err != nil {
					t.Fatal(err)
				}
				replayed, err := x.monitor.ResolveDrift(x.ctx, drift.ID, "requirements_amended", "")
				if err != nil || replayed.Outcome != "requirements_amended" || !sameInstant(replayed.ResolvedAt, closed.ResolvedAt) {
					t.Fatalf("replayed drift=%+v err=%v", replayed, err)
				}
				if count := x.reconciledEvents(t, drift.TaskID); count != 1 || len(x.versions(t)) != 2 {
					t.Fatalf("replay duplicated closure: events=%d versions=%+v", count, x.versions(t))
				}
				if documentDrift {
					x.assertDocumentResolved(t, drift.SystemDesignID, versions[1].Version, 1)
				}
			})
		}
	})

	t.Run("dismissed or superseded drift amendment leaves drift open", func(t *testing.T) {
		x := newDriftAmendmentFixture(t, factory)
		drift := x.recordDrift(t, false)
		if _, err := x.monitor.ResolveDrift(x.ctx, drift.ID, "requirements_amended", x.requirement.ID); err != nil {
			t.Fatal(err)
		}
		if _, _, err := x.st.DismissRequirementVersion(x.ctx, x.requirement.ID, 2); err != nil {
			t.Fatal(err)
		}
		x.assertOpen(t, drift.ID, x.requirement.ID)
		// Another proposal is possible after dismissal.
		if _, err := x.monitor.ResolveDrift(x.ctx, drift.ID, "requirements_amended", ""); err != nil {
			t.Fatal(err)
		}
		versions := x.versions(t)
		if len(versions) != 3 || versions[2].OriginDriftID != drift.ID || versions[2].Confirmed || versions[2].Retired {
			t.Fatalf("reproposal versions=%+v", versions)
		}
		// An unrelated confirmed revision supersedes the pending amendment and
		// does not satisfy the matching-revision rule.
		unrelated, err := x.st.ProposeRequirementVersion(x.ctx, core.RequirementVersion{
			RequirementID: x.requirement.ID, Content: "# Operator revision.", Statements: x.statements,
			Origin: core.RequirementOriginOperator,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err = x.st.ConfirmRequirementVersion(x.ctx, x.requirement.ID, unrelated.Version); err != nil {
			t.Fatal(err)
		}
		x.assertOpen(t, drift.ID, x.requirement.ID)
		if versions = x.versions(t); !versions[2].Retired {
			t.Fatalf("pending amendment was not superseded: %+v", versions[2])
		}
		if _, _, err = x.st.ConfirmRequirementVersion(x.ctx, x.requirement.ID, versions[2].Version); err == nil {
			t.Fatal("superseded amendment was confirmed")
		}
		x.assertOpen(t, drift.ID, x.requirement.ID)
		if count := x.reconciledEvents(t, drift.TaskID); count != 0 {
			t.Fatalf("dismissal or supersession emitted %d reconciliation events", count)
		}
		// A fresh amendment from the new current version closes the drift.
		if _, err = x.monitor.ResolveDrift(x.ctx, drift.ID, "requirements_amended", ""); err != nil {
			t.Fatal(err)
		}
		versions = x.versions(t)
		latest := versions[len(versions)-1]
		if latest.OriginDriftID != drift.ID || latest.Confirmed || latest.Retired || latest.Version != unrelated.Version+1 {
			t.Fatalf("fresh amendment=%+v", latest)
		}
		if _, _, err = x.st.ConfirmRequirementVersion(x.ctx, x.requirement.ID, latest.Version); err != nil {
			t.Fatal(err)
		}
		x.assertClosed(t, drift, "requirements_amended")
		if count := x.reconciledEvents(t, drift.TaskID); count != 1 {
			t.Fatalf("reconciliation events=%d, want 1", count)
		}
		x.assertReconciledPayload(t, drift.TaskID, latest.Version)
	})

	t.Run("another audited outcome closes amendment drift once", func(t *testing.T) {
		x := newDriftAmendmentFixture(t, factory)
		drift := x.recordDrift(t, true)
		if _, err := x.monitor.ResolveDrift(x.ctx, drift.ID, "requirements_amended", x.requirement.ID); err != nil {
			t.Fatal(err)
		}
		resolved, err := x.monitor.ResolveDrift(x.ctx, drift.ID, "conflict_resolved", "")
		if err != nil || resolved.Outcome != "conflict_resolved" || resolved.ResolvedAt.IsZero() {
			t.Fatalf("conflict resolution=%+v err=%v", resolved, err)
		}
		if _, _, err = x.st.ConfirmRequirementVersion(x.ctx, x.requirement.ID, 2); err != nil {
			t.Fatal(err)
		}
		closed := x.assertClosed(t, drift, "conflict_resolved")
		if !sameInstant(closed.ResolvedAt, resolved.ResolvedAt) {
			t.Fatalf("confirmation rewrote the audited outcome: %+v", closed)
		}
		if count := x.reconciledEvents(t, drift.TaskID); count != 1 {
			t.Fatalf("reconciliation events=%d, want 1", count)
		}
		x.assertDocumentResolved(t, drift.SystemDesignID, 0, 1)
	})

	t.Run("confirmation closes only the linked drift in its own workspace and requirement", func(t *testing.T) {
		x := newDriftAmendmentFixture(t, factory)
		drift := x.recordDrift(t, false)
		// A drift-amendment version on another requirement that names this
		// drift is not its matching revision.
		other := x.confirmedRequirement(t, "Other intent")
		if _, err := x.monitor.ResolveDrift(x.ctx, drift.ID, "requirements_amended", x.requirement.ID); err != nil {
			t.Fatal(err)
		}
		mismatched, err := x.st.ProposeRequirementVersion(x.ctx, core.RequirementVersion{
			RequirementID: other.ID, Content: "# Mismatched amendment.", Statements: x.statements,
			Origin: core.RequirementOriginDriftAmendment, OriginDriftID: drift.ID,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err = x.st.ConfirmRequirementVersion(x.ctx, other.ID, mismatched.Version); err != nil {
			t.Fatal(err)
		}
		x.assertOpen(t, drift.ID, x.requirement.ID)

		// The same drift and requirement identifiers in another workspace
		// stay open when this workspace confirms its amendment.
		foreign := x.foreignWorkspace(t)
		foreignRequirement, foreignVersion, err := x.st.CreateRequirement(foreign, core.Requirement{ID: x.requirement.ID, Title: "Foreign intent"},
			core.RequirementVersion{Content: "# Foreign intent.", Statements: x.statements, Origin: core.RequirementOriginOperator})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err = x.st.ConfirmRequirementVersion(foreign, foreignRequirement.ID, foreignVersion.Version); err != nil {
			t.Fatal(err)
		}
		foreignTask := createDriftTask(t, x.st, foreign, x.foreign, "foreign drift")
		foreignDrift := drift
		foreignDrift.WorkspaceID, foreignDrift.TaskID, foreignDrift.SystemDesignID, foreignDrift.SystemDesignVersion = x.foreign, foreignTask.ID, "", 0
		if _, fresh, recordErr := x.monitor.RecordDrift(foreign, foreignDrift); recordErr != nil || !fresh {
			t.Fatalf("foreign drift fresh=%t err=%v", fresh, recordErr)
		}
		if _, err = x.monitor.ResolveDrift(foreign, foreignDrift.ID, "requirements_amended", foreignRequirement.ID); err != nil {
			t.Fatal(err)
		}

		versions := x.versions(t)
		if _, _, err = x.st.ConfirmRequirementVersion(x.ctx, x.requirement.ID, versions[len(versions)-1].Version); err != nil {
			t.Fatal(err)
		}
		x.assertClosed(t, drift, "requirements_amended")
		foreignState, _, err := x.monitor.RecordDrift(foreign, foreignDrift)
		if err != nil || foreignState.Outcome != "" || !foreignState.ResolvedAt.IsZero() {
			t.Fatalf("foreign drift changed: %+v err=%v", foreignState, err)
		}
	})

	t.Run("concurrent amendment proposals, retries and confirmations close drift once", func(t *testing.T) {
		x := newDriftAmendmentFixture(t, factory)
		drift := x.recordDrift(t, true)
		run := func(n int, fn func() error) []error {
			var wg sync.WaitGroup
			errs := make([]error, n)
			for i := range n {
				wg.Add(1)
				go func() {
					defer wg.Done()
					errs[i] = fn()
				}()
			}
			wg.Wait()
			return errs
		}
		for _, err := range run(4, func() error {
			_, err := x.monitor.ResolveDrift(x.ctx, drift.ID, "requirements_amended", x.requirement.ID)
			return err
		}) {
			if err != nil {
				t.Fatalf("concurrent proposal: %v", err)
			}
		}
		versions := x.versions(t)
		if len(versions) != 2 || versions[1].OriginDriftID != drift.ID {
			t.Fatalf("concurrent proposals versions=%+v", versions)
		}
		var calls int
		var mu sync.Mutex
		for _, err := range run(6, func() error {
			mu.Lock()
			calls++
			confirm := calls%2 == 0
			mu.Unlock()
			if confirm {
				_, _, err := x.st.ConfirmRequirementVersion(x.ctx, x.requirement.ID, versions[1].Version)
				return err
			}
			_, err := x.monitor.ResolveDrift(x.ctx, drift.ID, "requirements_amended", "")
			return err
		}) {
			if err != nil {
				t.Fatalf("concurrent retry or confirmation: %v", err)
			}
		}
		x.assertClosed(t, drift, "requirements_amended")
		if count := x.reconciledEvents(t, drift.TaskID); count != 1 || len(x.versions(t)) != 2 {
			t.Fatalf("concurrent closure events=%d versions=%+v", count, x.versions(t))
		}
		x.assertDocumentResolved(t, drift.SystemDesignID, versions[1].Version, 1)
	})

	// The archive cases share one database and use workspaces of their own.
	t.Run("archive closes requirement drift", func(t *testing.T) {
		st, ctx, _ := newRequirementFixture(t, factory)
		world := func(t *testing.T, name string) *archiveWorld { return newArchiveWorld(t, st, ctx, name) }
		t.Run("LinkedArchive", func(t *testing.T) {
			runRequirementArchiveDrift(t, world(t, "linked"), world(t, "linked-foreign"), true)
		})
		t.Run("DismissRequirementDrift", func(t *testing.T) { runDismissRequirementDrift(t, world(t, "dismiss")) })
	})

	// Each requirement is archived before its drift is recorded, so the rows
	// do not depend on what archiving does to drift that is already open.
	t.Run("archived drift amendment", func(t *testing.T) {
		for _, row := range []struct {
			name      string
			dismissed bool // archived by dismissing its only proposal
			linked    bool // the drift names the requirement when recorded
			closed    bool // the drift is closed before the attempt
		}{
			{name: "linked to a manually archived requirement", linked: true},
			{name: "request supplies the archived requirement"},
			{name: "linked to a requirement whose only proposal was dismissed", dismissed: true, linked: true},
			{name: "closed drift replays as recorded", linked: true, closed: true},
		} {
			t.Run(row.name, func(t *testing.T) {
				x := newDriftAmendmentFixture(t, factory)
				archived, current, reason := x.archivedDriftAmendmentRequirement(t, row.dismissed)
				link := ""
				if row.linked {
					link = archived
				}
				drift := x.archivedDriftAmendmentRecord(t, link)
				if row.closed {
					if closed, err := x.monitor.ResolveDrift(x.ctx, drift.ID, "conflict_resolved", ""); err != nil || closed.Outcome != "conflict_resolved" || closed.ResolvedAt.IsZero() {
						t.Fatalf("close drift=%+v err=%v", closed, err)
					}
				}
				before := x.archivedDriftAmendmentObserve(t, archived, drift)
				if !before.archived || before.reason != reason || before.current != current || before.versionCount != 1 ||
					before.link != link || before.open == row.closed ||
					before.requirementKinds["requirement.created"] != 1 || before.requirementKinds["requirement.version_proposed"] != 1 ||
					before.requirementKinds["requirement.archived"] != 1 || before.taskKinds["task.created"] != 1 {
					t.Fatalf("archived fixture=%+v", before)
				}

				// A request that names another requirement than the link is
				// refused for that reason first, on open and closed drift.
				if row.linked && !row.dismissed {
					got, err := x.monitor.ResolveDrift(x.ctx, drift.ID, "requirements_amended", x.requirement.ID)
					if !errors.Is(err, monitor.ErrRequirementIDInvalid) || !reflect.DeepEqual(got, monitor.Drift{}) {
						t.Fatalf("mismatched requirement drift=%+v err=%v, want %v", got, err, monitor.ErrRequirementIDInvalid)
					}
					before.assertUnchanged(t, x.archivedDriftAmendmentObserve(t, archived, drift))
				}

				supplied := ""
				if !row.linked || row.closed {
					supplied = archived
				}
				got, err := x.monitor.ResolveDrift(x.ctx, drift.ID, "requirements_amended", supplied)
				if row.closed {
					if err != nil || archivedDriftAmendmentDrift(t, got) != before.drift || got.Outcome != "conflict_resolved" {
						t.Fatalf("closed replay drift=%+v err=%v, want %s", got, err, before.drift)
					}
				} else {
					var refused *store.RequirementArchivedError
					if !errors.As(err, &refused) || refused.RequirementID != archived {
						t.Fatalf("archived amendment drift=%+v err=%v, want requirement %s refused as archived", got, err, archived)
					}
					if !reflect.DeepEqual(got, monitor.Drift{}) {
						t.Fatalf("refused amendment returned drift %+v", got)
					}
				}
				before.assertUnchanged(t, x.archivedDriftAmendmentObserve(t, archived, drift))

				// The same reads see an amendment of a live requirement, so an
				// unchanged result above is not a blind read.
				liveDrift := x.archivedDriftAmendmentRecord(t, "")
				live := x.archivedDriftAmendmentObserve(t, x.requirement.ID, liveDrift)
				if _, err = x.monitor.ResolveDrift(x.ctx, liveDrift.ID, "requirements_amended", x.requirement.ID); err != nil {
					t.Fatal(err)
				}
				proposed := x.archivedDriftAmendmentObserve(t, x.requirement.ID, liveDrift)
				if live.link != "" || proposed.link != x.requirement.ID || !proposed.open || proposed.versionCount != live.versionCount+1 ||
					proposed.requirementEvents <= live.requirementEvents ||
					proposed.requirementKinds["requirement.version_proposed"] != live.requirementKinds["requirement.version_proposed"]+1 {
					t.Fatalf("live amendment before=%+v after=%+v", live, proposed)
				}
				if _, _, err = x.st.ConfirmRequirementVersion(x.ctx, x.requirement.ID, proposed.versionCount); err != nil {
					t.Fatal(err)
				}
				confirmed := x.archivedDriftAmendmentObserve(t, x.requirement.ID, liveDrift)
				if confirmed.open || confirmed.outcome != "requirements_amended" || confirmed.current != proposed.current+1 ||
					confirmed.taskEvents <= proposed.taskEvents ||
					proposed.taskKinds["monitor.drift_reconciled"] != 0 || confirmed.taskKinds["monitor.drift_reconciled"] != 1 {
					t.Fatalf("live confirmation before=%+v after=%+v", proposed, confirmed)
				}
			})
		}
	})
}

// runRequirementArchiveDrift proves that a person's archive of a requirement
// closes its open drift once, whatever raised the drift and whether or not it
// names a design. With amend, a real pending amendment links the design drift.
func runRequirementArchiveDrift(t *testing.T, w, foreign *archiveWorld, amend bool) {
	w.foreign = foreign
	doc, other := w.document(t, archiveReq, "archived-requirement", true), w.document(t, archiveReq, "other-requirement", true)
	design := w.document(t, archiveDesign, "linked-design", true)
	foreign.document(t, archiveReq, doc.id, true)
	foreign.drift(t, "repository", monitor.DirectPush, doc.id, "")

	repository := w.drift(t, "repository", monitor.DirectPush, doc.id, "")
	var linked monitor.Drift
	if amend {
		linked = w.drift(t, "linked", monitor.LineagedMerge, "", design.id)
		if proposed, err := w.monitor.ResolveDrift(w.as("setup"), linked.ID, "requirements_amended", doc.id); err != nil || proposed.RequirementID != doc.id || !proposed.ResolvedAt.IsZero() {
			t.Fatalf("amendment=%+v err=%v, want open drift linked to %s", proposed, err, doc.id)
		}
	} else {
		linked = w.drift(t, "linked", monitor.LineagedMerge, doc.id, design.id)
	}
	// These stay open: another requirement's drift, drift with no document, and
	// the design's own drift. The last one is already closed.
	w.drift(t, "other", monitor.DirectPush, other.id, "")
	w.drift(t, "no-document", monitor.Revert, "", "")
	w.drift(t, "design-only", monitor.LineagedMerge, "", design.id)
	resolved := w.drift(t, "resolved", monitor.DirectPush, doc.id, "")
	_, err := w.monitor.ResolveDrift(w.as("setup"), resolved.ID, "conflict_resolved", "")
	requireOK(t, err)

	replay := func(label string, drift monitor.Drift) {
		w.quiet(t, label, func() {
			got, err := w.monitor.ResolveDrift(w.as("resolver"), drift.ID, "requirements_amended", "")
			if err != nil || got.Outcome != "document_archived" || got.ResolvedAt.IsZero() {
				t.Fatalf("%s=%+v err=%v, want the archive's closure", label, got, err)
			}
		})
	}
	w.step(t, "archive", func() { requireOK(t, w.archive(w.as("archiver"), doc)) }, []string{"document " + doc.id, "drift repository", "drift linked"}, func(after archiveRecord) []archiveEvent {
		events := append(w.closed(t, after, "archiver", repository, doc), w.closed(t, after, "archiver", linked, doc)...)
		return append(events, w.audited("archived", "archiver", doc, 1))
	})
	w.quiet(t, "quiet repeat archive", func() { requireOK(t, w.archive(w.as("archiver"), doc)) })
	replay("amendment retry after the archive", linked)

	// The monitor checks only that a requirement exists, so it can record drift
	// on an archived one. An amendment is refused and a repeat archive closes it.
	late, lateLinked := w.drift(t, "late", monitor.ExternalPRMerge, doc.id, ""), w.drift(t, "late-linked", monitor.LineagedMerge, doc.id, design.id)
	w.quiet(t, "amendment on an archived requirement", func() {
		_, err := w.monitor.ResolveDrift(w.as("resolver"), late.ID, "requirements_amended", "")
		requireArchiveError[*store.RequirementArchivedError](t, "amendment on an archived requirement", err)
	})
	w.quiet(t, "repeat archive without an actor", func() {
		if err := w.archive(w.nobody(), doc); err == nil {
			t.Fatal("a repeat archive without an actor succeeded")
		}
	})
	w.step(t, "repeat archive", func() { requireOK(t, w.archive(w.as("second archiver"), doc)) }, []string{"drift late", "drift late-linked"}, func(after archiveRecord) []archiveEvent {
		return append(w.closed(t, after, "second archiver", late, doc), w.closed(t, after, "second archiver", lateLinked, doc)...)
	})
	w.quiet(t, "quiet repeat archive after the closure", func() { requireOK(t, w.archive(w.as("archiver"), doc)) })

	w.step(t, "restore", func() { requireOK(t, w.restore(w.as("restorer"), doc)) }, []string{"document " + doc.id}, func(archiveRecord) []archiveEvent {
		return []archiveEvent{w.audited("restored", "restorer", doc, 1)}
	})
	replay("amendment retry after the restore", late)
}

// runDismissRequirementDrift proves that dismissing a requirement's only
// proposal closes the drift that names it, after the archive is on record.
func runDismissRequirementDrift(t *testing.T, w *archiveWorld) {
	doc, live := w.document(t, archiveReq, "only-proposed", false), w.document(t, archiveReq, "live", true)
	design := w.document(t, archiveDesign, "linked-design", true)
	repository := w.drift(t, "repository", monitor.DirectPush, doc.id, "")
	linked := w.drift(t, "linked", monitor.LineagedMerge, doc.id, design.id)
	w.drift(t, "other", monitor.DirectPush, live.id, "")
	w.drift(t, "no-document", monitor.Revert, "", "")

	before := w.record(t)
	after := w.step(t, "dismissal archive", func() { requireOK(t, w.dismiss(w.as("dismisser"), doc, 1)) },
		[]string{"document " + doc.id, "versions " + doc.id, "drift repository", "drift linked"}, func(after archiveRecord) []archiveEvent {
			events := append(w.dismissed("dismisser", doc, 1), w.closed(t, after, "dismisser", repository, doc)...)
			return append(events, w.closed(t, after, "dismisser", linked, doc)...)
		})
	requireDismissalOrder(t, archiveReq, newArchiveEvents(t, "dismissal order", before, after))

	w.quiet(t, "refused restore", func() {
		requireArchiveError[*store.DocumentRestoreConflict](t, "restore of a dismissal archive", w.restore(w.as("restorer"), doc))
	})
	// The same reads see a person's archive and restore of another requirement.
	other := w.drifts[2]
	w.step(t, "person archive", func() { requireOK(t, w.archive(w.as("archiver"), live)) }, []string{"document " + live.id, "drift other"}, func(after archiveRecord) []archiveEvent {
		return append(w.closed(t, after, "archiver", other, live), w.audited("archived", "archiver", live, 1))
	})
	w.step(t, "person restore", func() { requireOK(t, w.restore(w.as("restorer"), live)) }, []string{"document " + live.id}, func(archiveRecord) []archiveEvent {
		return []archiveEvent{w.audited("restored", "restorer", live, 1)}
	})
	late := w.drift(t, "late", monitor.DirectPush, doc.id, "")
	w.step(t, "repeat archive", func() { requireOK(t, w.archive(w.as("archiver"), doc)) }, []string{"drift late"}, func(after archiveRecord) []archiveEvent {
		return w.closed(t, after, "archiver", late, doc)
	})
}

// requireDismissalOrder checks the ledger order of a dismissal archive: the
// dismissal, then the archive, then every closure.
func requireDismissalOrder(t *testing.T, tier string, events []core.Event) {
	t.Helper()
	if len(events) < 3 || events[0].Kind != tier+".version_dismissed" || events[1].Kind != tier+".archived" {
		t.Fatalf("dismissal archive order:%s\nwant the dismissal, the archive, then the closures", describeArchiveEvents(events))
	}
	for _, event := range events[2:] {
		if event.Kind != "monitor.drift_reconciled" && event.Kind != "system_design.drift_resolved" {
			t.Fatalf("dismissal archive order:%s\nwant only closures after the archive", describeArchiveEvents(events))
		}
	}
}

// archivedDriftAmendmentState is everything a refused amendment must leave
// alone. The records are kept as JSON text with UTC times, so a snapshot
// shares no memory with the store and compares times by instant.
type archivedDriftAmendmentState struct {
	drift, requirement string
	versions           []string

	open              bool
	link, outcome     string
	archived          bool
	reason            string
	current           int
	versionCount      int
	requirementEvents int
	taskEvents        int
	requirementKinds  map[string]int
	taskKinds         map[string]int
}

func (want archivedDriftAmendmentState) assertUnchanged(t *testing.T, got archivedDriftAmendmentState) {
	t.Helper()
	if got.drift != want.drift {
		t.Fatalf("persisted drift changed:\n got %s\nwant %s", got.drift, want.drift)
	}
	if got.open != want.open {
		t.Fatalf("drift in the open list=%t, want %t", got.open, want.open)
	}
	if got.requirement != want.requirement {
		t.Fatalf("requirement changed:\n got %s\nwant %s", got.requirement, want.requirement)
	}
	if !slices.Equal(got.versions, want.versions) {
		t.Fatalf("requirement versions changed:\n got %s\nwant %s", got.versions, want.versions)
	}
	if got.requirementEvents != want.requirementEvents {
		t.Fatalf("requirement events=%d, want %d: %v", got.requirementEvents, want.requirementEvents, got.requirementKinds)
	}
	if got.taskEvents != want.taskEvents {
		t.Fatalf("task events=%d, want %d: %v", got.taskEvents, want.taskEvents, got.taskKinds)
	}
}

func archivedDriftAmendmentJSON(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func archivedDriftAmendmentDrift(t *testing.T, drift monitor.Drift) string {
	t.Helper()
	drift.DetectedAt, drift.ResolvedAt = drift.DetectedAt.UTC(), drift.ResolvedAt.UTC()
	return archivedDriftAmendmentJSON(t, drift)
}

// archivedDriftAmendmentObserve reads the drift, its place in the open list,
// the requirement, every version and both event streams through the store.
func (x *driftAmendmentFixture) archivedDriftAmendmentObserve(t *testing.T, requirementID string, recorded monitor.Drift) archivedDriftAmendmentState {
	t.Helper()
	// RecordDrift on an existing identity reports the stored record.
	drift, fresh, err := x.monitor.RecordDrift(x.ctx, recorded)
	if err != nil || fresh {
		t.Fatalf("read drift %s fresh=%t err=%v", recorded.ID, fresh, err)
	}
	state := archivedDriftAmendmentState{
		drift: archivedDriftAmendmentDrift(t, drift), link: drift.RequirementID, outcome: drift.Outcome,
		requirementKinds: map[string]int{}, taskKinds: map[string]int{},
	}
	listed, open := x.unresolved(t, recorded.ID)
	if open && archivedDriftAmendmentDrift(t, listed) != state.drift {
		t.Fatalf("open list drift=%+v, want %s", listed, state.drift)
	}
	state.open = open
	requirement, err := x.st.GetRequirement(x.ctx, requirementID)
	if err != nil {
		t.Fatalf("read requirement %s: %v", requirementID, err)
	}
	requirement.ArchivedAt, requirement.CreatedAt, requirement.UpdatedAt = requirement.ArchivedAt.UTC(), requirement.CreatedAt.UTC(), requirement.UpdatedAt.UTC()
	state.requirement = archivedDriftAmendmentJSON(t, requirement)
	state.archived, state.reason, state.current = requirement.Archived, requirement.ArchiveReason, requirement.CurrentVersion
	versions, err := x.st.ListRequirementVersions(x.ctx, requirementID)
	if err != nil {
		t.Fatal(err)
	}
	for _, version := range versions {
		version.ConfirmedAt, version.RetiredAt, version.CreatedAt = version.ConfirmedAt.UTC(), version.RetiredAt.UTC(), version.CreatedAt.UTC()
		state.versions = append(state.versions, archivedDriftAmendmentJSON(t, version))
	}
	state.versionCount = len(versions)
	requirementEvents, err := x.st.ListRequirementEvents(x.ctx, requirementID)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range requirementEvents {
		state.requirementKinds[event.Kind]++
	}
	state.requirementEvents = len(requirementEvents)
	taskEvents, err := x.st.ListEvents(x.ctx, recorded.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range taskEvents {
		state.taskKinds[event.Kind]++
	}
	state.taskEvents = len(taskEvents)
	return state
}

// archivedDriftAmendmentRequirement creates and archives one requirement and
// returns its ID, the current version it keeps and the archive reason.
func (x *driftAmendmentFixture) archivedDriftAmendmentRequirement(t *testing.T, dismissed bool) (string, int, string) {
	t.Helper()
	if !dismissed {
		requirement := x.confirmedRequirement(t, "Archived intent")
		if err := x.st.ArchiveRequirement(x.ctx, requirement.ID, requirementConformanceActor, nil); err != nil {
			t.Fatal(err)
		}
		return requirement.ID, 1, ""
	}
	requirement, version, err := x.st.CreateRequirement(x.ctx, core.Requirement{ID: "req-" + core.NewTaskID(), Title: "Dismissed intent"},
		core.RequirementVersion{Content: "# Dismissed intent.", Statements: x.statements, Origin: core.RequirementOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = x.st.DismissRequirementVersion(x.ctx, requirement.ID, version.Version); err != nil {
		t.Fatal(err)
	}
	return requirement.ID, 0, core.ArchiveReasonOnlyProposalDismissed
}

// archivedDriftAmendmentRecord records open drift that already names
// requirementID, or none when it is empty.
func (x *driftAmendmentFixture) archivedDriftAmendmentRecord(t *testing.T, requirementID string) monitor.Drift {
	t.Helper()
	task := createDriftTask(t, x.st, x.ctx, x.workspace, "archived amendment drift")
	drift := monitor.Drift{
		ID: "drift-" + core.NewTaskID(), WorkspaceID: x.workspace, Repository: "conveyor",
		Kind: monitor.ExternalPRMerge, SourceURL: "https://example.test/pull/9120", CommitSHA: "abc9120",
		RequirementID: requirementID, TaskID: task.ID, DetectedAt: time.Now().UTC().Truncate(time.Microsecond),
	}
	recorded, fresh, err := x.monitor.RecordDrift(x.ctx, drift)
	if err != nil || !fresh || recorded.RequirementID != requirementID || recorded.Outcome != "" || !recorded.ResolvedAt.IsZero() {
		t.Fatalf("record drift=%+v fresh=%t err=%v", recorded, fresh, err)
	}
	return drift
}

type driftAmendmentFixture struct {
	st          store.Store
	monitor     monitor.Store
	ctx         context.Context
	workspace   string
	foreign     string
	requirement core.Requirement
	statements  []core.RequirementStatement
}

func newDriftAmendmentFixture(t *testing.T, factory RequirementFactory) *driftAmendmentFixture {
	t.Helper()
	st, ctx, workspace := newRequirementFixture(t, factory)
	monitorStore, ok := st.(monitor.Store)
	if !ok {
		t.Fatal("store does not implement monitor.Store")
	}
	x := &driftAmendmentFixture{st: st, monitor: monitorStore, ctx: ctx, workspace: workspace,
		statements: []core.RequirementStatement{requirementStatement("REQ-1", "External changes remain traceable.")}}
	x.requirement = x.confirmedRequirement(t, "Amended intent")
	return x
}

func (x *driftAmendmentFixture) confirmedRequirement(t *testing.T, title string) core.Requirement {
	t.Helper()
	requirement, version, err := x.st.CreateRequirement(x.ctx, core.Requirement{ID: "req-" + core.NewTaskID(), Title: title},
		core.RequirementVersion{Content: "# " + title + ".", Statements: x.statements, Origin: core.RequirementOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = x.st.ConfirmRequirementVersion(x.ctx, requirement.ID, version.Version); err != nil {
		t.Fatal(err)
	}
	return requirement
}

func (x *driftAmendmentFixture) foreignWorkspace(t *testing.T) context.Context {
	t.Helper()
	x.foreign = x.workspace + "-foreign"
	ctx := store.WithWorkspace(x.ctx, x.foreign)
	bootstrap, ok := x.st.(interface {
		BootstrapWorkspaceConfig(context.Context, *config.Config) (bool, error)
	})
	if !ok {
		t.Fatal("store cannot bootstrap a foreign workspace")
	}
	if _, err := bootstrap.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: x.foreign, Repos: requirementConformanceRepos}); err != nil {
		t.Fatal(err)
	}
	return ctx
}

func (x *driftAmendmentFixture) recordDrift(t *testing.T, document bool) monitor.Drift {
	t.Helper()
	task := createDriftTask(t, x.st, x.ctx, x.workspace, "amendment drift")
	drift := monitor.Drift{
		ID: "drift-" + core.NewTaskID(), WorkspaceID: x.workspace, Repository: "conveyor",
		Kind: monitor.ExternalPRMerge, SourceURL: "https://example.test/pull/8594", CommitSHA: "abc8594",
		TaskID: task.ID, DetectedAt: time.Now().UTC().Truncate(time.Microsecond),
	}
	if document {
		design := createConfirmedDesign(t, x.st, x.ctx, "DESIGN-amendment-"+core.NewTaskID(), "internal/monitor/**")
		drift.SystemDesignID, drift.SystemDesignVersion, drift.MatchingPaths = design.ID, 1, []string{"internal/monitor/types.go"}
	}
	if _, fresh, err := x.monitor.RecordDrift(x.ctx, drift); err != nil || !fresh {
		t.Fatalf("record drift fresh=%t err=%v", fresh, err)
	}
	return drift
}

func (x *driftAmendmentFixture) versions(t *testing.T) []core.RequirementVersion {
	t.Helper()
	versions, err := x.st.ListRequirementVersions(x.ctx, x.requirement.ID)
	if err != nil {
		t.Fatal(err)
	}
	return versions
}

func (x *driftAmendmentFixture) unresolved(t *testing.T, id string) (monitor.Drift, bool) {
	t.Helper()
	drifts, err := x.monitor.ListUnresolvedDrift(x.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, drift := range drifts {
		if drift.ID == id {
			return drift, true
		}
	}
	return monitor.Drift{}, false
}

func (x *driftAmendmentFixture) assertOpen(t *testing.T, id, requirementID string) {
	t.Helper()
	drift, open := x.unresolved(t, id)
	if !open || drift.RequirementID != requirementID || drift.Outcome != "" || !drift.ResolvedAt.IsZero() {
		t.Fatalf("drift %s open=%t drift=%+v, want open and linked to %s", id, open, drift, requirementID)
	}
}

func (x *driftAmendmentFixture) assertClosed(t *testing.T, recorded monitor.Drift, outcome string) monitor.Drift {
	t.Helper()
	id := recorded.ID
	if drift, open := x.unresolved(t, id); open {
		t.Fatalf("drift remains unresolved: %+v", drift)
	}
	status, err := x.monitor.MonitorStatus(x.ctx, true, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	for _, drift := range status.Drift {
		if drift.ID == id {
			t.Fatalf("closed drift still counted: %+v", drift)
		}
	}
	// RecordDrift on an existing identity reports the stored record.
	drift, fresh, err := x.monitor.RecordDrift(x.ctx, recorded)
	if err != nil || fresh || drift.Outcome != outcome || drift.ResolvedAt.IsZero() {
		t.Fatalf("closed drift=%+v fresh=%t err=%v, want outcome %s", drift, fresh, err, outcome)
	}
	return drift
}

func (x *driftAmendmentFixture) reconciledEvents(t *testing.T, taskID string) int {
	t.Helper()
	events, err := x.st.ListEvents(x.ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, event := range events {
		if event.Kind == "monitor.drift_reconciled" {
			count++
		}
	}
	return count
}

func (x *driftAmendmentFixture) assertReconciledPayload(t *testing.T, taskID string, version int) {
	t.Helper()
	events, err := x.st.ListEvents(x.ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Kind != "monitor.drift_reconciled" {
			continue
		}
		var payload map[string]any
		if err = json.Unmarshal(event.Payload, &payload); err != nil || payload["outcome"] != "requirements_amended" ||
			payload["requirement_id"] != x.requirement.ID || fmt.Sprint(payload["confirmed_version"]) != fmt.Sprint(version) ||
			payload["confirmed_by"] != requirementConformanceActor {
			t.Fatalf("reconciliation payload=%s err=%v", event.Payload, err)
		}
		return
	}
	t.Fatal("reconciliation event missing")
}

// assertDocumentResolved checks the design timeline. A positive version
// requires the requirement provenance on the resolution event.
func (x *driftAmendmentFixture) assertDocumentResolved(t *testing.T, documentID string, version, want int) {
	t.Helper()
	events, err := x.st.ListSystemDesignEvents(x.ctx, documentID)
	if err != nil {
		t.Fatal(err)
	}
	resolved := 0
	for _, event := range events {
		if event.Kind != "system_design.drift_resolved" {
			continue
		}
		resolved++
		if version == 0 {
			continue
		}
		var payload map[string]any
		if err = json.Unmarshal(event.Payload, &payload); err != nil || payload["outcome"] != "requirements_amended" ||
			payload["requirement_id"] != x.requirement.ID || fmt.Sprint(payload["confirmed_version"]) != fmt.Sprint(version) {
			t.Fatalf("document resolution payload=%s err=%v", event.Payload, err)
		}
	}
	if resolved != want {
		t.Fatalf("document resolution events=%d, want %d: %+v", resolved, want, events)
	}
}
