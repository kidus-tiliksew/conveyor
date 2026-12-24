package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/monitor"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

type SystemDesignDriftFactory func(t *testing.T) (store.Store, context.Context, string)

func RunSystemDesignDriftConformance(t *testing.T, factory SystemDesignDriftFactory) {
	t.Helper()
	for _, test := range []struct {
		name             string
		attachBefore     bool
		submissionAttach bool
		attachAfter      bool
		proposal         bool
		wantDrift        bool
		wantConsultation bool
		// readBeforeMerge records a session's read of the design under the
		// delivering task's work order, which drift judgment never consults.
		readBeforeMerge bool
	}{
		{name: "submission-attached lineaged merge records consultation", attachBefore: true, submissionAttach: true, wantConsultation: true},
		{name: "unattached lineaged merge records drift", wantDrift: true},
		{name: "attachment after merge does not rewrite causal context", attachAfter: true, wantDrift: true},
		{name: "same task proposal wins over attached consultation", attachBefore: true, proposal: true},
		{name: "session read does not suppress drift for an unattached design", readBeforeMerge: true, wantDrift: true},
		{name: "session read does not replace attached delivery judgment", attachBefore: true, submissionAttach: true, readBeforeMerge: true, wantConsultation: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			st, ctx, workspace := factory(t)
			now := time.Date(2026, 8, 13, 8, 0, 0, 0, time.UTC)
			service := driftService(t, st, ctx, workspace, now)
			delivery := createDriftTask(t, st, ctx, workspace, "lineaged-delivery")
			document := createConfirmedDesign(t, st, ctx, "DESIGN-lineaged", "internal/dispatch/**")
			attach := func() {
				if test.submissionAttach {
					attached, attachErr := st.AttachSubmissionGovernance(ctx, delivery.ID, "conveyor", []string{"internal/dispatch/dispatch.go"}, store.SubmissionGovernanceAttribution{WorkOrderID: delivery.ID + "-implement", SessionID: "worker-session"})
					if attachErr != nil || len(attached.Attached) != 1 || attached.Attached[0].ID != document.ID {
						t.Fatalf("submission attachment=%+v err=%v", attached, attachErr)
					}
					return
				}
				if err := st.AppendEvent(ctx, core.Event{TaskID: delivery.ID, Kind: store.TaskContextDesignAdded, Payload: core.JSONPayload(map[string]any{"id": document.ID, "version": 1})}); err != nil {
					t.Fatal(err)
				}
			}
			if test.attachBefore {
				attach()
			}
			if test.proposal {
				proposeDesignRevision(t, st, ctx, document.ID, delivery.ID)
			}
			if test.readBeforeMerge {
				deliveryOrder := delivery.ID + "-implement-read"
				if err := st.CreateJob(ctx, core.Job{ID: deliveryOrder, TaskID: delivery.ID, Stage: core.StageImplement, State: core.JobPending}); err != nil {
					t.Fatal(err)
				}
				if err := CreateWorkOrder(ctx, st, core.WorkOrder{ID: deliveryOrder, TaskID: delivery.ID, JobID: deliveryOrder, Stage: core.StageImplement, State: core.WorkOrderQueued, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour)}); err != nil {
					t.Fatal(err)
				}
				if err := st.RecordSystemDesignConsulted(ctx, document.ID, 1, "reader-session", deliveryOrder); err != nil {
					t.Fatal(err)
				}
			}
			if err := st.AppendEvent(ctx, core.Event{TaskID: delivery.ID, Kind: "merge.confirmed", Payload: core.JSONPayload(map[string]any{"repository": "kidus-tiliksew/conveyor", "head_sha": "lineaged-head"})}); err != nil {
				t.Fatal(err)
			}
			mergeEventID := latestEventID(t, st, ctx, delivery.ID, "merge.confirmed")
			if test.attachAfter {
				attach()
			}
			observation := monitor.Observation{Repository: "conveyor", Kind: monitor.LineagedMerge, OccurrenceID: "pr:520", SourceURL: "https://example.test/pull/520", CommitSHA: "lineaged-head", ChangedPaths: []string{"internal/dispatch/dispatch.go"}, CausalEventID: mergeEventID}
			if _, err := service.ProcessDesignMerge(ctx, observation, delivery.ID); err != nil {
				t.Fatal(err)
			}
			// Re-evaluation is expected after recovery and must not duplicate the
			// append-only delivery judgment.
			if _, err := service.ProcessDesignMerge(ctx, observation, delivery.ID); err != nil {
				t.Fatal(err)
			}
			status, err := service.Status(ctx)
			if err != nil {
				t.Fatal(err)
			}
			driftFound := false
			for _, drift := range status.Drift {
				driftFound = driftFound || drift.SystemDesignID == document.ID
			}
			if driftFound != test.wantDrift {
				t.Fatalf("design drift found=%t want=%t: %+v", driftFound, test.wantDrift, status.Drift)
			}
			events, err := st.ListSystemDesignEvents(ctx, document.ID)
			if err != nil {
				t.Fatal(err)
			}
			consultations := 0
			for _, event := range events {
				if event.Kind != "system_design.consulted" {
					continue
				}
				var payload struct {
					Version        int      `json:"version"`
					DeliveryTaskID string   `json:"delivery_task_id"`
					MergeEventID   int64    `json:"merge_event_id"`
					MergeHeadSHA   string   `json:"merge_head_sha"`
					MatchingPaths  []string `json:"matching_paths"`
					Consultation   string   `json:"consultation"`
				}
				if json.Unmarshal(event.Payload, &payload) == nil && payload.Consultation == "delivery_no_revision" {
					consultations++
					if payload.Version != 1 || payload.DeliveryTaskID != delivery.ID || payload.MergeEventID != mergeEventID || payload.MergeHeadSHA != "lineaged-head" || !slices.Equal(payload.MatchingPaths, []string{"internal/dispatch/dispatch.go"}) {
						t.Fatalf("consulted payload=%+v", payload)
					}
				}
			}
			if got := consultations == 1; got != test.wantConsultation {
				t.Fatalf("consultations=%d want_one=%t events=%+v", consultations, test.wantConsultation, events)
			}
			if test.wantConsultation {
				sibling := store.WithWorkspace(ctx, workspace+"-sibling")
				judgment, err := st.(monitor.Store).ResolveCausalSystemDesignMerge(sibling, document.ID, "conveyor", "lineaged-head", mergeEventID, "sibling-drift", []string{"internal/dispatch/dispatch.go"}, true)
				if err != nil || judgment.CausalEventValid || judgment.Consulted {
					t.Fatalf("workspace-isolated judgment=%+v err=%v", judgment, err)
				}
			}
		})
	}
	for _, kind := range []monitor.SignalKind{monitor.DirectPush, monitor.ExternalPRMerge, monitor.Revert} {
		t.Run(string(kind)+" keeps drift behavior for attached designs", func(t *testing.T) {
			st, ctx, workspace := factory(t)
			now := time.Date(2026, 8, 13, 9, 0, 0, 0, time.UTC)
			service := driftService(t, st, ctx, workspace, now)
			delivery := createDriftTask(t, st, ctx, workspace, "non-lineaged-delivery")
			document := createConfirmedDesign(t, st, ctx, "DESIGN-"+string(kind), "internal/dispatch/**")
			if err := st.AppendEvent(ctx, core.Event{TaskID: delivery.ID, Kind: store.TaskContextDesignAdded, Payload: core.JSONPayload(map[string]any{"id": document.ID, "version": 1})}); err != nil {
				t.Fatal(err)
			}
			if err := st.AppendEvent(ctx, core.Event{TaskID: delivery.ID, Kind: "merge.reconciled", Payload: core.JSONPayload(map[string]any{"head_sha": "non-lineaged-head"})}); err != nil {
				t.Fatal(err)
			}
			mergeEventID := latestEventID(t, st, ctx, delivery.ID, "merge.reconciled")
			if _, err := service.Process(ctx, monitor.Observation{Repository: "conveyor", Kind: kind, OccurrenceID: string(kind) + "-attached", SourceURL: "https://example.test/change", CommitSHA: "non-lineaged-head", ChangedPaths: []string{"internal/dispatch/dispatch.go"}, CausalEventID: mergeEventID}); err != nil {
				t.Fatal(err)
			}
			status, err := service.Status(ctx)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, drift := range status.Drift {
				found = found || drift.SystemDesignID == document.ID
			}
			if !found {
				t.Fatalf("%s design drift missing: %+v", kind, status.Drift)
			}
		})
	}
	for _, test := range []struct {
		name               string
		proposal           string
		wantDrift          bool
		wantCausalEvidence bool
	}{
		{name: "matching causal proposal suppresses", proposal: "matching", wantDrift: false},
		{name: "unrelated task proposal does not suppress", proposal: "unrelated", wantDrift: true, wantCausalEvidence: true},
		{name: "proposal after merge does not suppress", proposal: "after", wantDrift: true, wantCausalEvidence: true},
		{name: "different document proposal does not suppress", proposal: "different", wantDrift: true, wantCausalEvidence: true},
		{name: "non causal merge reference does not suppress", proposal: "invalid-causal", wantDrift: true, wantCausalEvidence: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			st, ctx, workspace := factory(t)
			now := time.Date(2026, 8, 5, 8, 0, 0, 0, time.UTC)
			service := &monitor.Service{Store: st.(monitor.Store), WorkspaceID: workspace, Enabled: true, Repositories: map[string]struct{}{"conveyor": {}}, Now: func() time.Time { return now }}
			service.Intake = func(ctx context.Context, request monitor.TaskRequest) (monitor.IntakeResult, error) {
				id := core.NewTaskID()
				task := core.Task{ID: id, Workspace: workspace, Repo: request.Repository, BaseBranch: "main", Branch: "conveyor/task-" + id, Source: request.Source, IntakeKey: request.IntakeKey, State: core.TaskQueued, NextStage: core.StageTriage, CreatedAt: now}
				return monitor.IntakeResult{Task: task, Created: true}, st.CreateTask(ctx, task)
			}

			delivery := createDriftTask(t, st, ctx, workspace, "delivery")
			other := createDriftTask(t, st, ctx, workspace, "other")
			document := createConfirmedDesign(t, st, ctx, "DESIGN-main", "internal/dispatch/**")
			if test.proposal == "matching" {
				proposeDesignRevision(t, st, ctx, document.ID, delivery.ID)
			}
			if test.proposal == "unrelated" {
				proposeDesignRevision(t, st, ctx, document.ID, other.ID)
			}
			if test.proposal == "different" {
				different := createConfirmedDesign(t, st, ctx, "DESIGN-other", "internal/httpapi/**")
				proposeDesignRevision(t, st, ctx, different.ID, delivery.ID)
			}

			if err := st.AppendEvent(ctx, core.Event{TaskID: delivery.ID, Kind: "merge.confirmed", Payload: core.JSONPayload(map[string]any{"repository": "kidus-tiliksew/conveyor", "base_sha": "base", "head_sha": "head"})}); err != nil {
				t.Fatal(err)
			}
			mergeEventID := latestEventID(t, st, ctx, delivery.ID, "merge.confirmed")
			if test.proposal == "after" {
				proposeDesignRevision(t, st, ctx, document.ID, delivery.ID)
			}
			causalEventID := mergeEventID
			if test.proposal == "invalid-causal" {
				causalEventID = latestEventID(t, st, ctx, other.ID, "task.created")
			}

			if _, err := service.Process(ctx, monitor.Observation{Repository: "conveyor", Kind: monitor.ExternalPRMerge, OccurrenceID: fmt.Sprintf("merge-%s", test.proposal), SourceURL: "https://example.test/merge/head", CommitSHA: "head", ChangedPaths: []string{"internal/dispatch/service.go"}, CausalEventID: causalEventID}); err != nil {
				t.Fatal(err)
			}
			status, err := service.Status(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var designDrift *monitor.Drift
			for i := range status.Drift {
				if status.Drift[i].SystemDesignID == document.ID {
					designDrift = &status.Drift[i]
				}
			}
			if (designDrift != nil) != test.wantDrift {
				t.Fatalf("design drift=%+v status=%+v", designDrift, status)
			}
			if designDrift != nil {
				if got := designDrift.CausalEventID != 0; got != test.wantCausalEvidence {
					t.Fatalf("causal evidence id=%d want_present=%t", designDrift.CausalEventID, test.wantCausalEvidence)
				}
				if test.wantCausalEvidence && designDrift.CausalEventID != mergeEventID {
					t.Fatalf("causal evidence id=%d want=%d", designDrift.CausalEventID, mergeEventID)
				}
			}
			if test.proposal == "matching" {
				activityFound := false
				for _, activity := range status.Activity {
					if activity.Kind == "system_design.drift_suppressed" && fmt.Sprint(activity.Payload["proposal_status"]) == "pending" {
						activityFound = true
					}
				}
				if !activityFound {
					t.Fatalf("suppression audit missing: %+v", status.Activity)
				}
				if err := st.AppendEvent(ctx, core.Event{TaskID: delivery.ID, Kind: "merge.confirmed", Payload: core.JSONPayload(map[string]any{"repository": "kidus-tiliksew/conveyor", "base_sha": "base-2", "head_sha": "head-2"})}); err != nil {
					t.Fatal(err)
				}
				secondMergeEventID := latestEventID(t, st, ctx, delivery.ID, "merge.confirmed")
				if _, err := service.Process(ctx, monitor.Observation{Repository: "conveyor", Kind: monitor.ExternalPRMerge, OccurrenceID: "merge-matching-second", SourceURL: "https://example.test/merge/head-2", CommitSHA: "head-2", ChangedPaths: []string{"internal/dispatch/second.go"}, CausalEventID: secondMergeEventID}); err != nil {
					t.Fatal(err)
				}
				status, err = service.Status(ctx)
				if err != nil {
					t.Fatal(err)
				}
				secondDrift := false
				for _, candidate := range status.Drift {
					secondDrift = secondDrift || (candidate.SystemDesignID == document.ID && candidate.CommitSHA == "head-2")
				}
				if !secondDrift {
					t.Fatalf("single-use proposal suppressed a later merge: %+v", status.Drift)
				}
			}
		})
	}

	t.Run("deduplicated enriched observation evaluates and persists design drift", func(t *testing.T) {
		st, ctx, workspace := factory(t)
		now := time.Date(2026, 8, 5, 9, 0, 0, 0, time.UTC)
		service := driftService(t, st, ctx, workspace, now)
		delivery := createDriftTask(t, st, ctx, workspace, "dedup-delivery")
		document := createConfirmedDesign(t, st, ctx, "DESIGN-dedup", "internal/dispatch/**")
		if err := st.AppendEvent(ctx, core.Event{TaskID: delivery.ID, Kind: "merge.confirmed", Payload: core.JSONPayload(map[string]any{"repository": "kidus-tiliksew/conveyor", "head_sha": "dedup-head"})}); err != nil {
			t.Fatal(err)
		}
		mergeEventID := latestEventID(t, st, ctx, delivery.ID, "merge.confirmed")
		base := monitor.Observation{Repository: "conveyor", Kind: monitor.ExternalPRMerge, OccurrenceID: "pr:77", SourceURL: "https://example.test/pull/77", CommitSHA: "dedup-head"}
		first, err := service.Process(ctx, base)
		if err != nil {
			t.Fatal(err)
		}
		base.ChangedPaths, base.CausalEventID = []string{"internal/dispatch/service.go"}, mergeEventID
		second, err := service.Process(ctx, base)
		if err != nil {
			t.Fatal(err)
		}
		if second.TaskID != first.TaskID || second.CausalEventID != mergeEventID || len(second.ChangedPaths) != 1 {
			t.Fatalf("enriched observation not retained: first=%+v second=%+v", first, second)
		}
		status, err := service.Status(ctx)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, drift := range status.Drift {
			found = found || drift.SystemDesignID == document.ID
		}
		if !found {
			t.Fatalf("enriched dedup did not evaluate design drift: %+v", status.Drift)
		}
	})

	t.Run("design resolution requires confirmed same-document replacement and emits events", func(t *testing.T) {
		st, ctx, workspace := factory(t)
		now := time.Date(2026, 8, 5, 10, 0, 0, 0, time.UTC)
		service := driftService(t, st, ctx, workspace, now)
		delivery := createDriftTask(t, st, ctx, workspace, "resolution-delivery")
		document := createConfirmedDesign(t, st, ctx, "DESIGN-resolution", "internal/dispatch/**")
		createConfirmedDesign(t, st, ctx, "DESIGN-unrelated-resolution", "cmd/**")
		plainID := "plain-resolution-drift"
		if _, _, err := st.(monitor.Store).RecordDrift(ctx, monitor.Drift{ID: plainID, WorkspaceID: workspace, Repository: "conveyor", Kind: monitor.DirectPush, SourceURL: "https://example.test/commit/plain", TaskID: delivery.ID, DetectedAt: now}); err != nil {
			t.Fatal(err)
		}
		if _, err := service.Resolve(ctx, plainID, "design_document_updated", ""); err == nil {
			t.Fatal("design-less drift resolved as design_document_updated")
		}
		if err := st.AppendEvent(ctx, core.Event{TaskID: delivery.ID, Kind: "merge.confirmed", Payload: core.JSONPayload(map[string]any{"repository": "kidus-tiliksew/conveyor", "head_sha": "resolution-head"})}); err != nil {
			t.Fatal(err)
		}
		mergeEventID := latestEventID(t, st, ctx, delivery.ID, "merge.confirmed")
		if _, err := service.ProcessDesignMerge(ctx, monitor.Observation{Repository: "conveyor", Kind: monitor.LineagedMerge, OccurrenceID: "pr:88", SourceURL: "https://example.test/pull/88", CommitSHA: "resolution-head", ChangedPaths: []string{"internal/dispatch/service.go"}, CausalEventID: mergeEventID}, delivery.ID); err != nil {
			t.Fatal(err)
		}
		status, _ := service.Status(ctx)
		var driftID string
		for _, drift := range status.Drift {
			if drift.SystemDesignID == document.ID {
				driftID = drift.ID
			}
		}
		if driftID == "" {
			t.Fatalf("design drift missing: %+v", status.Drift)
		}
		if _, err := service.Resolve(ctx, driftID, "design_document_updated", ""); err == nil {
			t.Fatal("design drift resolved without a replacement version")
		}
		content := "# Replacement\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/dispatch/**\n```"
		replacement, err := st.ProposeSystemDesignVersion(ctx, core.SystemDesignVersion{DocumentID: document.ID, Content: content, Origin: core.SystemDesignOriginOperator})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = service.Resolve(ctx, driftID, "design_document_updated", ""); err == nil {
			t.Fatal("design drift resolved against an unconfirmed replacement")
		}
		if _, _, err = st.ConfirmSystemDesignVersion(ctx, document.ID, replacement.Version); err != nil {
			t.Fatal(err)
		}
		status, err = service.Status(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, drift := range status.Drift {
			if drift.ID == driftID {
				t.Fatalf("confirmed replacement did not reconcile drift: %+v", drift)
			}
		}
		if _, err = service.Resolve(ctx, driftID, "design_document_updated", ""); err != nil {
			t.Fatal(err)
		}
		events, err := st.ListSystemDesignEvents(ctx, document.ID)
		if err != nil {
			t.Fatal(err)
		}
		detected, resolved, namedVersion := false, false, false
		for _, event := range events {
			detected = detected || event.Kind == "system_design.drift_detected"
			resolved = resolved || event.Kind == "system_design.drift_resolved"
			var payload map[string]any
			if event.Kind == "system_design.drift_resolved" && json.Unmarshal(event.Payload, &payload) == nil {
				namedVersion = namedVersion || fmt.Sprint(payload["confirmed_version"]) == fmt.Sprint(replacement.Version)
			}
		}
		if !detected || !resolved || !namedVersion {
			t.Fatalf("drift lifecycle events missing: %+v", events)
		}
	})

	t.Run("a sixth and later observation records drift on one task", func(t *testing.T) {
		st, ctx, workspace := factory(t)
		task := createDriftTask(t, st, ctx, workspace, "uncapped-drift-task")
		monitorStore := st.(monitor.Store)
		detectedAt := time.Now().UTC()
		for index := 0; index < driftsPastRetiredCap; index++ {
			drift := monitor.Drift{
				ID: fmt.Sprintf("uncapped-%d", index), WorkspaceID: workspace, Repository: "conveyor",
				Kind: monitor.DirectPush, SourceURL: fmt.Sprintf("https://example.test/commit/%d", index),
				TaskID: task.ID, DetectedAt: detectedAt.Add(time.Duration(index) * time.Second),
			}
			if _, fresh, err := monitorStore.RecordDrift(ctx, drift); err != nil || !fresh {
				t.Fatalf("record drift %d fresh=%t err=%v", index, fresh, err)
			}
			if _, duplicateFresh, duplicateErr := monitorStore.RecordDrift(ctx, drift); duplicateErr != nil || duplicateFresh {
				t.Fatalf("duplicate drift %d fresh=%t err=%v", index, duplicateFresh, duplicateErr)
			}
		}
		status, err := monitorStore.MonitorStatus(ctx, true, detectedAt.Add(time.Hour))
		if err != nil || status.DriftCount != driftsPastRetiredCap {
			t.Fatalf("drift count=%d err=%v", status.DriftCount, err)
		}
		observation := monitor.Observation{
			WorkspaceID: workspace, Repository: "conveyor", Kind: monitor.LineagedMerge,
			OccurrenceID: "uncapped-link", SourceURL: "https://example.test/pull/uncapped", ObservedAt: detectedAt.Add(2 * time.Hour),
		}
		if _, _, err = monitorStore.Observe(ctx, observation); err != nil {
			t.Fatal(err)
		}
		if linked, linkErr := monitorStore.LinkTask(ctx, observation.Identity(), task.ID, "reused"); linkErr != nil || linked.TaskID != task.ID {
			t.Fatalf("link past the retired cap=%+v err=%v", linked, linkErr)
		}
	})

	t.Run("direct pushes past the retired cap each record drift on one reused task", func(t *testing.T) {
		st, ctx, workspace := factory(t)
		now := time.Now().UTC()
		service := driftService(t, st, ctx, workspace, now)
		taskIDs := map[string]struct{}{}
		for index := 0; index < driftsPastRetiredCap; index++ {
			sha := fmt.Sprintf("uncapped-push-%d", index)
			record, err := service.Process(ctx, monitor.Observation{
				Repository: "conveyor", Kind: monitor.DirectPush, OccurrenceID: sha, CommitSHA: sha,
				SourceURL: "https://example.test/commit/" + sha,
			})
			if err != nil || record.TaskID == "" {
				t.Fatalf("push %d record=%+v err=%v", index, record, err)
			}
			taskIDs[record.TaskID] = struct{}{}
		}
		status, err := st.(monitor.Store).MonitorStatus(ctx, true, now)
		if err != nil || status.DriftCount != driftsPastRetiredCap || len(taskIDs) != 1 {
			t.Fatalf("drift count=%d tasks=%v err=%v", status.DriftCount, taskIDs, err)
		}
	})

	t.Run("a merge touching documents past the retired cap records drift on each", func(t *testing.T) {
		st, ctx, workspace := factory(t)
		now := time.Date(2026, 8, 13, 8, 0, 0, 0, time.UTC)
		service := driftService(t, st, ctx, workspace, now)
		delivery := createDriftTask(t, st, ctx, workspace, "uncapped-design-merge")
		for index := 0; index < driftsPastRetiredCap; index++ {
			createConfirmedDesign(t, st, ctx, fmt.Sprintf("DESIGN-uncapped-%d", index), "internal/dispatch/**")
		}
		if err := st.AppendEvent(ctx, core.Event{TaskID: delivery.ID, Kind: "merge.confirmed", Payload: core.JSONPayload(map[string]any{"head_sha": "uncapped-head"})}); err != nil {
			t.Fatal(err)
		}
		if _, err := service.ProcessDesignMerge(ctx, monitor.Observation{
			Repository: "conveyor", Kind: monitor.LineagedMerge, OccurrenceID: "pr:uncapped", CommitSHA: "uncapped-head",
			SourceURL: "https://example.test/pull/uncapped", ChangedPaths: []string{"internal/dispatch/dispatch.go"},
			CausalEventID: latestEventID(t, st, ctx, delivery.ID, "merge.confirmed"),
		}, delivery.ID); err != nil {
			t.Fatal(err)
		}
		status, err := st.(monitor.Store).MonitorStatus(ctx, true, now)
		if err != nil || status.DriftCount != driftsPastRetiredCap {
			t.Fatalf("drift count=%d err=%v", status.DriftCount, err)
		}
	})

	t.Run("a drift write that failed after linking is recorded on the next observation with one task", func(t *testing.T) {
		st, ctx, workspace := factory(t)
		now := time.Now().UTC()
		monitorStore := st.(monitor.Store)
		service := driftService(t, st, ctx, workspace, now)
		failing := &failingDriftStore{Store: monitorStore}
		failing.failures.Store(1)
		service.Store = failing
		firstObservedAt := now.Add(-time.Minute).Truncate(time.Second)
		observation := monitor.Observation{
			Repository: "conveyor", Kind: monitor.DirectPush, OccurrenceID: "failed-drift-write", CommitSHA: "failed-drift-write",
			SourceURL: "https://example.test/commit/failed-drift-write", ObservedAt: firstObservedAt,
		}
		if _, err := service.Process(ctx, observation); !errors.Is(err, errInjectedDriftWrite) {
			t.Fatalf("first observation err=%v", err)
		}
		status, err := monitorStore.MonitorStatus(ctx, true, now)
		if err != nil || status.DriftCount != 0 || len(status.Observations) != 1 || status.Observations[0].TaskID == "" {
			t.Fatalf("after the failed write status=%+v err=%v", status, err)
		}
		taskID := status.Observations[0].TaskID
		audits := func() (onTask, inActivity int) {
			t.Helper()
			events, listErr := st.ListEvents(ctx, taskID)
			if listErr != nil {
				t.Fatal(listErr)
			}
			for _, event := range events {
				if event.Kind == "monitor.drift_detected" {
					onTask++
				}
			}
			current, statusErr := monitorStore.MonitorStatus(ctx, true, now)
			if statusErr != nil {
				t.Fatal(statusErr)
			}
			for _, activity := range current.Activity {
				if activity.Kind == "monitor.drift_detected" {
					inActivity++
				}
			}
			return onTask, inActivity
		}
		if onTask, inActivity := audits(); onTask != 0 || inActivity != 0 {
			t.Fatalf("a failed write audited drift task=%d activity=%d", onTask, inActivity)
		}
		monitorTasks := func() int {
			t.Helper()
			tasks, listErr := st.ListTasks(ctx)
			if listErr != nil {
				t.Fatal(listErr)
			}
			count := 0
			for _, task := range tasks {
				if task.Source == "monitor:"+string(monitor.DirectPush) {
					count++
				}
			}
			return count
		}

		// A replay carrying less, and later, than the first observation still
		// writes the record that first write would have made.
		replay := observation
		replay.CommitSHA, replay.ObservedAt = "", now
		record, err := service.Process(ctx, replay)
		if err != nil || record.TaskID != taskID {
			t.Fatalf("retry record=%+v err=%v", record, err)
		}
		status, err = monitorStore.MonitorStatus(ctx, true, now)
		if err != nil || status.DriftCount != 1 || status.Drift[0].ID != observation.Identity() || status.Drift[0].TaskID != taskID {
			t.Fatalf("after the retry status=%+v err=%v", status, err)
		}
		if retried := status.Drift[0]; retried.CommitSHA != observation.CommitSHA || !retried.DetectedAt.Equal(firstObservedAt) {
			t.Fatalf("the retry did not use the stored observation: %+v", retried)
		}
		if onTask, inActivity := audits(); onTask != 1 || inActivity != 1 || monitorTasks() != 1 {
			t.Fatalf("retry audits task=%d activity=%d tasks=%d", onTask, inActivity, monitorTasks())
		}

		if record, err = service.Process(ctx, observation); err != nil || record.TaskID != taskID {
			t.Fatalf("repeat record=%+v err=%v", record, err)
		}
		if onTask, inActivity := audits(); onTask != 1 || inActivity != 1 || monitorTasks() != 1 {
			t.Fatalf("repeat audits task=%d activity=%d tasks=%d", onTask, inActivity, monitorTasks())
		}

		if _, err = monitorStore.ResolveDrift(ctx, observation.Identity(), "conflict_resolved", ""); err != nil {
			t.Fatal(err)
		}
		if record, err = service.Process(ctx, observation); err != nil || record.TaskID != taskID {
			t.Fatalf("repeat after resolution record=%+v err=%v", record, err)
		}
		status, err = monitorStore.MonitorStatus(ctx, true, now)
		if err != nil || status.DriftCount != 0 {
			t.Fatalf("a repeat reopened resolved drift: count=%d err=%v", status.DriftCount, err)
		}
		if onTask, inActivity := audits(); onTask != 1 || inActivity != 1 || monitorTasks() != 1 {
			t.Fatalf("audits after resolution task=%d activity=%d tasks=%d", onTask, inActivity, monitorTasks())
		}
	})

	t.Run("confirmation leaves ineligible drift unresolved", func(t *testing.T) {
		st, ctx, workspace := factory(t)
		task := createDriftTask(t, st, ctx, workspace, "ineligible-reconciliation")
		document := createConfirmedDesign(t, st, ctx, "DESIGN-ineligible", "internal/store/**")
		other := createConfirmedDesign(t, st, ctx, "DESIGN-other", "cmd/**")
		content := "# Replacement\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/store/**\n```"
		replacement, err := st.ProposeSystemDesignVersion(ctx, core.SystemDesignVersion{DocumentID: document.ID, Content: content, Origin: core.SystemDesignOriginOperator})
		if err != nil {
			t.Fatal(err)
		}
		drifts := []monitor.Drift{
			{ID: "proposal-before-detection", WorkspaceID: workspace, Repository: "conveyor", Kind: monitor.LineagedMerge, SourceURL: "https://example.test/pull/late", SystemDesignID: document.ID, SystemDesignVersion: 1, TaskID: task.ID, DetectedAt: replacement.CreatedAt.Add(time.Second)},
			{ID: "non-lineaged-kind", WorkspaceID: workspace, Repository: "conveyor", Kind: monitor.DirectPush, SourceURL: "https://example.test/commit/direct", SystemDesignID: document.ID, SystemDesignVersion: 1, TaskID: task.ID, DetectedAt: replacement.CreatedAt.Add(-time.Second)},
			{ID: "other-document", WorkspaceID: workspace, Repository: "conveyor", Kind: monitor.LineagedMerge, SourceURL: "https://example.test/pull/other", SystemDesignID: document.ID, SystemDesignVersion: 1, TaskID: task.ID, DetectedAt: replacement.CreatedAt.Add(-time.Second)},
		}
		for _, drift := range drifts {
			if _, _, err = st.(monitor.Store).RecordDrift(ctx, drift); err != nil {
				t.Fatal(err)
			}
		}
		otherRevision, err := st.ProposeSystemDesignVersion(ctx, core.SystemDesignVersion{DocumentID: other.ID, Content: "# Other replacement\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - cmd/**\n```", Origin: core.SystemDesignOriginOperator})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err = st.ConfirmSystemDesignVersion(ctx, other.ID, otherRevision.Version); err != nil {
			t.Fatal(err)
		}
		status, err := st.(monitor.Store).MonitorStatus(ctx, true, time.Now().UTC())
		if err != nil || status.DriftCount != len(drifts) {
			t.Fatalf("unrelated confirmation drift count=%d err=%v", status.DriftCount, err)
		}
		if _, _, err = st.ConfirmSystemDesignVersion(ctx, document.ID, replacement.Version); err != nil {
			t.Fatal(err)
		}
		status, err = st.(monitor.Store).MonitorStatus(ctx, true, time.Now().UTC())
		if err != nil || status.DriftCount != 1 {
			t.Fatalf("ineligible drift count=%d err=%v drift=%+v", status.DriftCount, err, status.Drift)
		}
	})

	t.Run("confirmation leaves external_pr_merge and revert unresolved", func(t *testing.T) {
		st, ctx, workspace := factory(t)
		task := createDriftTask(t, st, ctx, workspace, "non-lineaged-kinds")
		document := createConfirmedDesign(t, st, ctx, "DESIGN-kinds", "internal/store/**")
		content := "# Replacement\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/store/**\n```"
		replacement, err := st.ProposeSystemDesignVersion(ctx, core.SystemDesignVersion{DocumentID: document.ID, Content: content, Origin: core.SystemDesignOriginOperator})
		if err != nil {
			t.Fatal(err)
		}
		for _, drift := range []monitor.Drift{
			{ID: "external-pr", WorkspaceID: workspace, Repository: "conveyor", Kind: monitor.ExternalPRMerge, SourceURL: "https://example.test/pull/ext", SystemDesignID: document.ID, SystemDesignVersion: 1, TaskID: task.ID, DetectedAt: replacement.CreatedAt.Add(-time.Second)},
			{ID: "revert", WorkspaceID: workspace, Repository: "conveyor", Kind: monitor.Revert, SourceURL: "https://example.test/commit/revert", SystemDesignID: document.ID, SystemDesignVersion: 1, TaskID: task.ID, DetectedAt: replacement.CreatedAt.Add(-time.Second)},
		} {
			if _, _, err = st.(monitor.Store).RecordDrift(ctx, drift); err != nil {
				t.Fatal(err)
			}
		}
		if _, _, err = st.ConfirmSystemDesignVersion(ctx, document.ID, replacement.Version); err != nil {
			t.Fatal(err)
		}
		status, err := st.(monitor.Store).MonitorStatus(ctx, true, time.Now().UTC())
		if err != nil || status.DriftCount != 2 {
			t.Fatalf("non-lineaged kinds count=%d err=%v drift=%+v", status.DriftCount, err, status.Drift)
		}
	})

	t.Run("archiving a system design closes its open drift", func(t *testing.T) {
		st, ctx, workspace := factory(t)
		monitorStore := st.(monitor.Store)
		task := createDriftTask(t, st, ctx, workspace, "archive-closes")
		otherTask := createDriftTask(t, st, ctx, workspace, "archive-other")
		document := createConfirmedDesign(t, st, ctx, "DESIGN-archive-closes", "internal/store/**")
		other := createConfirmedDesign(t, st, ctx, "DESIGN-archive-other", "cmd/**")
		seeds := []monitor.Drift{
			{ID: "on-document-lineaged", WorkspaceID: workspace, Repository: "conveyor", Kind: monitor.LineagedMerge, SourceURL: "https://example.test/pull/1", SystemDesignID: document.ID, SystemDesignVersion: 1, TaskID: task.ID, DetectedAt: time.Now().UTC()},
			{ID: "on-document-direct", WorkspaceID: workspace, Repository: "conveyor", Kind: monitor.DirectPush, SourceURL: "https://example.test/commit/1", SystemDesignID: document.ID, SystemDesignVersion: 1, TaskID: task.ID, DetectedAt: time.Now().UTC()},
			{ID: "on-other-document", WorkspaceID: workspace, Repository: "conveyor", Kind: monitor.LineagedMerge, SourceURL: "https://example.test/pull/2", SystemDesignID: other.ID, SystemDesignVersion: 1, TaskID: otherTask.ID, DetectedAt: time.Now().UTC()},
			{ID: "no-document", WorkspaceID: workspace, Repository: "conveyor", Kind: monitor.DirectPush, SourceURL: "https://example.test/commit/2", TaskID: otherTask.ID, DetectedAt: time.Now().UTC()},
		}
		for _, drift := range seeds {
			if _, _, err := monitorStore.RecordDrift(ctx, drift); err != nil {
				t.Fatal(err)
			}
		}
		if err := st.ArchiveSystemDesign(ctx, document.ID, "operator", nil); err != nil {
			t.Fatal(err)
		}
		status, err := monitorStore.MonitorStatus(ctx, true, time.Now().UTC())
		if err != nil || status.DriftCount != 2 {
			t.Fatalf("after archive count=%d err=%v drift=%+v", status.DriftCount, err, status.Drift)
		}
		counts, err := st.ListActiveSystemDesignDriftCounts(ctx)
		if err != nil || counts[document.ID] != 0 || counts[other.ID] != 1 {
			t.Fatalf("counts=%v err=%v", counts, err)
		}
		for _, id := range []string{"on-document-lineaged", "on-document-direct"} {
			closed := replayDrift(t, monitorStore, ctx, seedFor(seeds, id))
			if closed.Outcome != "document_archived" || closed.ResolvedAt.IsZero() {
				t.Fatalf("closed %s=%+v", id, closed)
			}
		}
		for _, id := range []string{"on-other-document", "no-document"} {
			open := replayDrift(t, monitorStore, ctx, seedFor(seeds, id))
			if open.Outcome != "" || !open.ResolvedAt.IsZero() {
				t.Fatalf("open %s=%+v", id, open)
			}
		}
		if n := countEventKind(t, st, ctx, task.ID, "monitor.drift_reconciled"); n != 2 {
			t.Fatalf("task reconciliation events=%d", n)
		}
		if n := countDocumentEventKind(t, st, ctx, document.ID, "system_design.drift_resolved"); n != 2 {
			t.Fatalf("document resolved events=%d", n)
		}
		for _, activity := range status.Activity {
			if strings.Contains(activity.Kind, "drift") {
				t.Fatalf("unexpected drift activity %+v", activity)
			}
		}
		if err = st.RestoreSystemDesign(ctx, document.ID, "operator"); err != nil {
			t.Fatal(err)
		}
		restored := replayDrift(t, monitorStore, ctx, seedFor(seeds, "on-document-lineaged"))
		if restored.Outcome != "document_archived" {
			t.Fatalf("restore reopened drift=%+v", restored)
		}

		leftover := monitor.Drift{ID: "leftover-on-archived", WorkspaceID: workspace, Repository: "conveyor", Kind: monitor.LineagedMerge, SourceURL: "https://example.test/pull/leftover", SystemDesignID: document.ID, SystemDesignVersion: 1, TaskID: task.ID, DetectedAt: time.Now().UTC()}
		if err = st.ArchiveSystemDesign(ctx, document.ID, "operator", nil); err != nil {
			t.Fatal(err)
		}
		if _, _, err = monitorStore.RecordDrift(ctx, leftover); err != nil {
			t.Fatal(err)
		}
		if err = st.CloseArchivedSystemDesignDrift(ctx); err != nil {
			t.Fatal(err)
		}
		closedLeftover := replayDrift(t, monitorStore, ctx, leftover)
		if closedLeftover.Outcome != "document_archived" {
			t.Fatalf("repair leftover=%+v", closedLeftover)
		}
		eventsAfterRepair := countEventKind(t, st, ctx, task.ID, "monitor.drift_reconciled")
		if err = st.CloseArchivedSystemDesignDrift(ctx); err != nil {
			t.Fatal(err)
		}
		if n := countEventKind(t, st, ctx, task.ID, "monitor.drift_reconciled"); n != eventsAfterRepair {
			t.Fatalf("repeat repair events=%d want %d", n, eventsAfterRepair)
		}

		repeat := monitor.Drift{ID: "repeat-archive-leftover", WorkspaceID: workspace, Repository: "conveyor", Kind: monitor.DirectPush, SourceURL: "https://example.test/commit/repeat", SystemDesignID: document.ID, SystemDesignVersion: 1, TaskID: task.ID, DetectedAt: time.Now().UTC()}
		if _, _, err = monitorStore.RecordDrift(ctx, repeat); err != nil {
			t.Fatal(err)
		}
		if err = st.ArchiveSystemDesign(ctx, document.ID, "operator", nil); err != nil {
			t.Fatal(err)
		}
		closedRepeat := replayDrift(t, monitorStore, ctx, repeat)
		if closedRepeat.Outcome != "document_archived" {
			t.Fatalf("repeat archive leftover=%+v", closedRepeat)
		}
	})

	// The archive cases share one database and use workspaces of their own.
	t.Run("archive effects", func(t *testing.T) {
		st, ctx, _ := factory(t)
		world := func(t *testing.T, name string) *archiveWorld { return newArchiveWorld(t, st, ctx, name) }
		t.Run("DismissDesignDrift", func(t *testing.T) { runDismissDesignDrift(t, world(t, "dismiss")) })
		t.Run("LinkedRepeat", func(t *testing.T) { runLinkedDesignRepeat(t, world(t, "repeat")) })
		t.Run("ResolutionAgainstDismissal", func(t *testing.T) { runResolutionAgainstDismissal(t, world(t, "resolution")) })
	})

	t.Run("archive closes pending amendment and later confirm or dismiss leaves document_archived", func(t *testing.T) {
		for _, action := range []string{"dismiss", "confirm"} {
			t.Run(action, func(t *testing.T) {
				st, ctx, workspace := factory(t)
				monitorStore := st.(monitor.Store)
				task := createDriftTask(t, st, ctx, workspace, "archive-amendment-"+action)
				document := createConfirmedDesign(t, st, ctx, "DESIGN-archive-amendment-"+action, "internal/store/**")
				requirement, first, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-" + core.NewTaskID(), Title: "Archive amendment"}, core.RequirementVersion{
					Content: "# Archive amendment", Origin: core.RequirementOriginOperator,
					Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Keep intent."}},
				})
				if err != nil {
					t.Fatal(err)
				}
				if _, _, err = st.ConfirmRequirementVersion(ctx, requirement.ID, first.Version); err != nil {
					t.Fatal(err)
				}
				seed := monitor.Drift{ID: "pending-amendment-" + action, WorkspaceID: workspace, Repository: "conveyor", Kind: monitor.LineagedMerge, SourceURL: "https://example.test/pull/amend", SystemDesignID: document.ID, SystemDesignVersion: 1, TaskID: task.ID, DetectedAt: time.Now().UTC()}
				if _, _, err = monitorStore.RecordDrift(ctx, seed); err != nil {
					t.Fatal(err)
				}
				proposed, err := monitorStore.ResolveDrift(ctx, seed.ID, "requirements_amended", requirement.ID)
				if err != nil || proposed.Outcome != "" || !proposed.ResolvedAt.IsZero() {
					t.Fatalf("proposal=%+v err=%v", proposed, err)
				}
				versions, err := st.ListRequirementVersions(ctx, requirement.ID)
				if err != nil || len(versions) != 2 {
					t.Fatalf("versions=%+v err=%v", versions, err)
				}
				if err = st.ArchiveSystemDesign(ctx, document.ID, "operator", nil); err != nil {
					t.Fatal(err)
				}
				closed := replayDrift(t, monitorStore, ctx, seed)
				if closed.Outcome != "document_archived" {
					t.Fatalf("archived amendment=%+v", closed)
				}
				if action == "dismiss" {
					if _, _, err = st.DismissRequirementVersion(ctx, requirement.ID, versions[1].Version); err != nil {
						t.Fatal(err)
					}
				} else if _, _, err = st.ConfirmRequirementVersion(ctx, requirement.ID, versions[1].Version); err != nil {
					t.Fatal(err)
				}
				after := replayDrift(t, monitorStore, ctx, seed)
				if after.Outcome != "document_archived" {
					t.Fatalf("after %s outcome=%+v", action, after)
				}
			})
		}
	})

	t.Run("operator resolve refuses document_archived", func(t *testing.T) {
		st, ctx, workspace := factory(t)
		monitorStore := st.(monitor.Store)
		task := createDriftTask(t, st, ctx, workspace, "refuse-archived-outcome")
		document := createConfirmedDesign(t, st, ctx, "DESIGN-refuse-archived", "internal/store/**")
		seed := monitor.Drift{ID: "refuse-archived", WorkspaceID: workspace, Repository: "conveyor", Kind: monitor.LineagedMerge, SourceURL: "https://example.test/pull/refuse", SystemDesignID: document.ID, SystemDesignVersion: 1, TaskID: task.ID, DetectedAt: time.Now().UTC()}
		if _, _, err := monitorStore.RecordDrift(ctx, seed); err != nil {
			t.Fatal(err)
		}
		_, err := monitorStore.ResolveDrift(ctx, seed.ID, "document_archived", "")
		if err == nil || !strings.Contains(err.Error(), "unsupported") {
			t.Fatalf("resolve error=%v", err)
		}
		open := replayDrift(t, monitorStore, ctx, seed)
		if open.Outcome != "" || !open.ResolvedAt.IsZero() {
			t.Fatalf("refused resolve mutated drift=%+v", open)
		}
	})

	t.Run("concurrent fresh drift on one task records every observation", func(t *testing.T) {
		st, ctx, workspace := factory(t)
		task := createDriftTask(t, st, ctx, workspace, "concurrent-uncapped")
		monitorStore := st.(monitor.Store)
		type result struct {
			fresh bool
			err   error
		}
		results := make(chan result, driftsPastRetiredCap)
		var ready sync.WaitGroup
		start := make(chan struct{})
		for index := 0; index < driftsPastRetiredCap; index++ {
			ready.Add(1)
			go func(index int) {
				ready.Done()
				<-start
				_, fresh, err := monitorStore.RecordDrift(ctx, monitor.Drift{
					ID: fmt.Sprintf("concurrent-uncapped-%d", index), WorkspaceID: workspace,
					Repository: "conveyor", Kind: monitor.LineagedMerge,
					SourceURL: fmt.Sprintf("https://example.test/pull/concurrent-%d", index),
					TaskID:    task.ID, DetectedAt: time.Now().UTC(),
				})
				results <- result{fresh: fresh, err: err}
			}(index)
		}
		ready.Wait()
		close(start)
		for index := 0; index < driftsPastRetiredCap; index++ {
			if got := <-results; got.err != nil || !got.fresh {
				t.Fatalf("concurrent drift fresh=%t err=%v", got.fresh, got.err)
			}
		}
		status, err := monitorStore.MonitorStatus(ctx, true, time.Now().UTC())
		if err != nil || status.DriftCount != driftsPastRetiredCap {
			t.Fatalf("drift_count=%d err=%v", status.DriftCount, err)
		}
	})

	t.Run("concurrent drift writes for one identity record it once", func(t *testing.T) {
		st, ctx, workspace := factory(t)
		task := createDriftTask(t, st, ctx, workspace, "concurrent-same-identity")
		monitorStore := st.(monitor.Store)
		drift := monitor.Drift{
			ID: "concurrent-same-identity", WorkspaceID: workspace, Repository: "conveyor", Kind: monitor.DirectPush,
			SourceURL: "https://example.test/commit/concurrent-same-identity", TaskID: task.ID, DetectedAt: time.Now().UTC(),
		}
		type result struct {
			fresh bool
			err   error
		}
		results := make(chan result, driftsPastRetiredCap)
		var ready sync.WaitGroup
		start := make(chan struct{})
		for index := 0; index < driftsPastRetiredCap; index++ {
			ready.Add(1)
			go func() {
				ready.Done()
				<-start
				_, fresh, err := monitorStore.RecordDrift(ctx, drift)
				results <- result{fresh: fresh, err: err}
			}()
		}
		ready.Wait()
		close(start)
		fresh := 0
		for index := 0; index < driftsPastRetiredCap; index++ {
			got := <-results
			if got.err != nil {
				t.Fatal(got.err)
			}
			if got.fresh {
				fresh++
			}
		}
		status, err := monitorStore.MonitorStatus(ctx, true, time.Now().UTC())
		if err != nil || fresh != 1 || status.DriftCount != 1 {
			t.Fatalf("fresh=%d drift_count=%d err=%v", fresh, status.DriftCount, err)
		}
	})

	runSubmissionGovernanceArchiveEligibility(t, factory)
	runNoPathSystemDesignConformance(t, factory)
}

// runSubmissionGovernanceArchiveEligibility proves submission-diff governance
// resolution skips archived System Designs while preserving pins attached
// before archive (req-document-archive AC-1.2, AC-1.4).
// runDismissDesignDrift proves that dismissing a design's only proposal closes
// the drift that names it, with the events of a person's design archive.
func runDismissDesignDrift(t *testing.T, w *archiveWorld) {
	doc, other := w.document(t, archiveDesign, "only-proposed", false), w.document(t, archiveDesign, "other-design", true)
	requirement := w.document(t, archiveReq, "live-requirement", true)
	only := w.drift(t, "design-only", monitor.LineagedMerge, "", doc.id)
	linked := w.drift(t, "linked", monitor.DirectPush, requirement.id, doc.id)
	control := w.drift(t, "other", monitor.LineagedMerge, "", other.id)
	w.drift(t, "repository", monitor.DirectPush, "", "")

	before := w.record(t)
	after := w.step(t, "dismissal archive", func() { requireOK(t, w.dismiss(w.as("dismisser"), doc, 1)) },
		[]string{"document " + doc.id, "versions " + doc.id, "drift design-only", "drift linked"}, func(after archiveRecord) []archiveEvent {
			events := append(w.dismissed("dismisser", doc, 1), w.closed(t, after, "dismisser", only, doc)...)
			return append(events, w.closed(t, after, "dismisser", linked, doc)...)
		})
	requireDismissalOrder(t, archiveDesign, newArchiveEvents(t, "dismissal order", before, after))

	w.quiet(t, "refused restore", func() {
		requireArchiveError[*store.DocumentRestoreConflict](t, "restore of a dismissal archive", w.restore(w.as("restorer"), doc))
	})
	// A person's archive of the other design writes the same closure.
	w.step(t, "person archive", func() { requireOK(t, w.archive(w.as("archiver"), other)) }, []string{"document " + other.id, "drift other"}, func(after archiveRecord) []archiveEvent {
		return append(w.closed(t, after, "archiver", control, other), w.audited("archived", "archiver", other, 1))
	})
	w.step(t, "person restore", func() { requireOK(t, w.restore(w.as("restorer"), other)) }, []string{"document " + other.id}, func(archiveRecord) []archiveEvent {
		return []archiveEvent{w.audited("restored", "restorer", other, 1)}
	})
}

// runLinkedDesignRepeat proves that a design's archive and its repeat close
// drift that also names a live requirement, under the design's ID.
func runLinkedDesignRepeat(t *testing.T, w *archiveWorld) {
	doc, requirement := w.document(t, archiveDesign, "archived-design", true), w.document(t, archiveReq, "live-requirement", true)
	w.drift(t, "requirement-only", monitor.DirectPush, requirement.id, "")
	first := w.drift(t, "first", monitor.LineagedMerge, requirement.id, doc.id)
	w.step(t, "archive", func() { requireOK(t, w.archive(w.as("archiver"), doc)) }, []string{"document " + doc.id, "drift first"}, func(after archiveRecord) []archiveEvent {
		return append(w.closed(t, after, "archiver", first, doc), w.audited("archived", "archiver", doc, 1))
	})
	w.quiet(t, "quiet repeat archive", func() { requireOK(t, w.archive(w.as("archiver"), doc)) })
	linked, only := w.drift(t, "late-linked", monitor.ExternalPRMerge, requirement.id, doc.id), w.drift(t, "late-only", monitor.Revert, "", doc.id)
	w.step(t, "repeat archive", func() { requireOK(t, w.archive(w.as("second archiver"), doc)) }, []string{"drift late-linked", "drift late-only"}, func(after archiveRecord) []archiveEvent {
		return append(w.closed(t, after, "second archiver", linked, doc), w.closed(t, after, "second archiver", only, doc)...)
	})
	w.quiet(t, "quiet repeat archive after the closure", func() { requireOK(t, w.archive(w.as("archiver"), doc)) })
}

// runResolutionAgainstDismissal runs the design_document_updated outcome beside
// the dismissal of the design's only proposal. Before the closure the outcome
// is refused, because no replacement is confirmed. After it, the closed drift
// replays. The drift closes once in either order.
func runResolutionAgainstDismissal(t *testing.T, w *archiveWorld) {
	resolve := func(id string) (monitor.Drift, error) {
		return w.monitor.ResolveDrift(w.as("resolver"), id, "design_document_updated", "")
	}
	replayed := func(t *testing.T, label string, got monitor.Drift, err error) {
		t.Helper()
		if err != nil || got.Outcome != "document_archived" || got.ResolvedAt.IsZero() {
			t.Fatalf("%s=%+v err=%v, want the archive's closure", label, got, err)
		}
	}
	doc := w.document(t, archiveDesign, "serial", false)
	drift := w.drift(t, "serial-drift", monitor.LineagedMerge, "", doc.id)
	w.quiet(t, "resolution before the dismissal", func() {
		if got, err := resolve(drift.ID); err == nil {
			t.Fatalf("resolution without a confirmed replacement=%+v", got)
		}
	})
	dismissal := func(doc archiveDoc, drift monitor.Drift) func(archiveRecord) []archiveEvent {
		return func(after archiveRecord) []archiveEvent {
			return append(w.dismissed("dismisser", doc, 1), w.closed(t, after, "dismisser", drift, doc)...)
		}
	}
	rows := func(doc archiveDoc, drift monitor.Drift) []string {
		return []string{"document " + doc.id, "versions " + doc.id, "drift " + drift.ID}
	}
	w.step(t, "dismissal", func() { requireOK(t, w.dismiss(w.as("dismisser"), doc, 1)) }, rows(doc, drift), dismissal(doc, drift))
	w.quiet(t, "resolution after the dismissal", func() {
		got, err := resolve(drift.ID)
		replayed(t, "replay", got, err)
	})
	for round := range 6 {
		doc := w.document(t, archiveDesign, fmt.Sprintf("raced-%d", round), false)
		drift := w.drift(t, fmt.Sprintf("raced-drift-%d", round), monitor.LineagedMerge, "", doc.id)
		var got monitor.Drift
		w.step(t, "resolution beside the dismissal", func() {
			errs := raceArchive(
				func() error { return w.dismiss(w.as("dismisser"), doc, 1) },
				func() (err error) { got, err = resolve(drift.ID); return err },
			)
			requireOK(t, errs[0])
			// A database conflict is neither the refusal nor the replay.
			if errors.Is(errs[1], store.ErrRetryable) {
				t.Fatalf("round %d: resolution conflicted with the dismissal: %v", round, errs[1])
			}
			if errs[1] == nil {
				replayed(t, "raced replay", got, nil)
			} else if !strings.Contains(errs[1].Error(), "confirmed replacement") {
				t.Fatalf("round %d: resolution error=%v, want the replacement refusal", round, errs[1])
			}
		}, rows(doc, drift), dismissal(doc, drift))
	}
}

func runSubmissionGovernanceArchiveEligibility(t *testing.T, factory SystemDesignDriftFactory) {
	t.Helper()
	paths := []string{"internal/dispatch/dispatch.go"}

	t.Run("submission attachment excludes archived designs", func(t *testing.T) {
		st, ctx, workspace := factory(t)
		delivery := createDriftTask(t, st, ctx, workspace, "submission-archive-exclusion")
		live := createConfirmedDesign(t, st, ctx, "DESIGN-submission-live", "internal/dispatch/**")
		archived := createConfirmedDesign(t, st, ctx, "DESIGN-submission-archived", "internal/dispatch/**")
		if err := st.ArchiveSystemDesign(ctx, archived.ID, "operator", []string{live.ID}); err != nil {
			t.Fatal(err)
		}
		attribution := store.SubmissionGovernanceAttribution{WorkOrderID: delivery.ID + "-implement", SessionID: "worker-session"}
		attached, err := st.AttachSubmissionGovernance(ctx, delivery.ID, "conveyor", paths, attribution)
		if err != nil || len(attached.Attached) != 1 || attached.Attached[0].ID != live.ID || attached.Attached[0].Version != 1 {
			t.Fatalf("submission attachment=%+v err=%v", attached, err)
		}
		if events := designAdded(t, st, ctx, delivery.ID, archived.ID); len(events) != 0 {
			t.Fatalf("archived design attached: %+v", events)
		}
		liveEvents := designAdded(t, st, ctx, delivery.ID, live.ID)
		if len(liveEvents) != 1 {
			t.Fatalf("live design events=%+v", liveEvents)
		}
		var payload struct {
			Version       int      `json:"version"`
			Source        string   `json:"source"`
			WorkOrderID   string   `json:"work_order_id"`
			SessionID     string   `json:"session_id"`
			MatchingPaths []string `json:"matching_paths"`
		}
		if err = json.Unmarshal(liveEvents[0].Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if payload.Version != 1 || payload.Source != "submission_diff" || payload.WorkOrderID != attribution.WorkOrderID || payload.SessionID != attribution.SessionID || !slices.Equal(payload.MatchingPaths, paths) {
			t.Fatalf("live attachment payload=%+v", payload)
		}

		// A repeated submission neither duplicates the live pin nor admits the
		// archived design.
		again, err := st.AttachSubmissionGovernance(ctx, delivery.ID, "conveyor", paths, attribution)
		if err != nil || len(again.Attached) != 0 {
			t.Fatalf("repeat submission attachment=%+v err=%v", again, err)
		}
		if live, archivedEvents := designAdded(t, st, ctx, delivery.ID, live.ID), designAdded(t, st, ctx, delivery.ID, archived.ID); len(live) != 1 || len(archivedEvents) != 0 {
			t.Fatalf("after repeat live=%+v archived=%+v", live, archivedEvents)
		}
	})

	t.Run("submission attachment keeps pins attached before archive", func(t *testing.T) {
		st, ctx, workspace := factory(t)
		delivery := createDriftTask(t, st, ctx, workspace, "submission-archive-history")
		document := createConfirmedDesign(t, st, ctx, "DESIGN-submission-historical", "internal/dispatch/**")
		attribution := store.SubmissionGovernanceAttribution{WorkOrderID: delivery.ID + "-implement", SessionID: "worker-session"}
		attached, err := st.AttachSubmissionGovernance(ctx, delivery.ID, "conveyor", paths, attribution)
		if err != nil || len(attached.Attached) != 1 || attached.Attached[0].ID != document.ID {
			t.Fatalf("submission attachment=%+v err=%v", attached, err)
		}
		before := designAdded(t, st, ctx, delivery.ID, document.ID)
		if len(before) != 1 {
			t.Fatalf("attachment events=%+v", before)
		}
		if err = st.ArchiveSystemDesign(ctx, document.ID, "operator", nil); err != nil {
			t.Fatal(err)
		}
		again, err := st.AttachSubmissionGovernance(ctx, delivery.ID, "conveyor", paths, attribution)
		if err != nil || len(again.Attached) != 0 {
			t.Fatalf("post-archive submission attachment=%+v err=%v", again, err)
		}
		after := designAdded(t, st, ctx, delivery.ID, document.ID)
		if len(after) != 1 || after[0].ID != before[0].ID || !slices.Equal(after[0].Payload, before[0].Payload) {
			t.Fatalf("historical attachment rewritten: before=%+v after=%+v", before, after)
		}
		taskContext, err := store.TaskContextForTask(ctx, st, delivery.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(taskContext.Designs) != 1 || taskContext.Designs[0].ID != document.ID || taskContext.Designs[0].Version != 1 || !taskContext.Designs[0].Archived {
			t.Fatalf("historical pin context=%+v", taskContext.Designs)
		}
	})

	t.Run("submission skip records an event and never attaches", func(t *testing.T) {
		st, ctx, workspace := factory(t)
		delivery := createDriftTask(t, st, ctx, workspace, "submission-skip")
		document := createConfirmedDesign(t, st, ctx, "DESIGN-submission-skip", "internal/dispatch/**")
		attribution := store.SubmissionGovernanceAttribution{WorkOrderID: delivery.ID + "-implement", SessionID: "worker-session", Skips: map[string]string{document.ID: "invariants do not apply"}}
		result, err := st.AttachSubmissionGovernance(ctx, delivery.ID, "conveyor", paths, attribution)
		if err != nil || len(result.Attached) != 0 || len(result.Skipped) != 1 || result.Skipped[0].ID != document.ID || result.Skipped[0].Reason != "invariants do not apply" {
			t.Fatalf("skip result=%+v err=%v", result, err)
		}
		if events := designAdded(t, st, ctx, delivery.ID, document.ID); len(events) != 0 {
			t.Fatalf("skip attached: %+v", events)
		}
		events, err := st.ListTaskDesignContextEvents(ctx, delivery.ID)
		if err != nil {
			t.Fatal(err)
		}
		skipped := 0
		for _, event := range events {
			if event.Kind != store.TaskContextDesignSkipped {
				continue
			}
			var payload struct {
				ID            string   `json:"id"`
				Version       int      `json:"version"`
				Source        string   `json:"source"`
				WorkOrderID   string   `json:"work_order_id"`
				SessionID     string   `json:"session_id"`
				MatchingPaths []string `json:"matching_paths"`
				Reason        string   `json:"reason"`
			}
			if json.Unmarshal(event.Payload, &payload) != nil {
				t.Fatalf("payload=%s", event.Payload)
			}
			if payload.ID != document.ID || payload.Version != 1 || payload.Source != store.TaskContextSourceSubmissionDiff || payload.WorkOrderID != attribution.WorkOrderID || payload.SessionID != attribution.SessionID || payload.Reason != "invariants do not apply" || !slices.Equal(payload.MatchingPaths, paths) {
				t.Fatalf("skip payload=%+v", payload)
			}
			skipped++
		}
		if skipped != 1 {
			t.Fatalf("skipped events=%d", skipped)
		}
		taskContext, err := store.TaskContextForTask(ctx, st, delivery.ID)
		if err != nil || len(taskContext.Designs) != 0 {
			t.Fatalf("skip attached in context=%+v err=%v", taskContext, err)
		}
	})
}

// runNoPathSystemDesignConformance proves that a document declaring a
// repository with an empty path list can be created and confirmed, is not
// repository governance, attaches to a task only explicitly, and raises no
// drift, while non-empty controls keep the existing rules
// (req-task-authority-boundary REQ-5, AC-5.1, AC-5.2; DEC-101(5)).
func runNoPathSystemDesignConformance(t *testing.T, factory SystemDesignDriftFactory) {
	t.Helper()
	const (
		noPath         = "DESIGN-no-path"
		emptyHere      = "DESIGN-empty-here"
		emptyElsewhere = "DESIGN-empty-elsewhere"
		control        = "DESIGN-control"
		noPathFence    = "- repo: conveyor\n  paths: []"
	)
	dispatchPath := "internal/dispatch/dispatch.go"
	seed := func(t *testing.T, st store.Store, ctx context.Context) {
		t.Helper()
		createConfirmedFencedDesign(t, st, ctx, noPath, noPathFence)
		createConfirmedFencedDesign(t, st, ctx, emptyHere, "- repo: conveyor\n  paths: []\n- repo: other\n  paths:\n    - internal/dispatch/**")
		createConfirmedFencedDesign(t, st, ctx, emptyElsewhere, "- repo: conveyor\n  paths:\n    - internal/dispatch/**\n- repo: other\n  paths: []")
		createConfirmedFencedDesign(t, st, ctx, control, "- repo: conveyor\n  paths:\n    - internal/dispatch/**")
	}
	listed := func(t *testing.T, st store.Store, ctx context.Context, repository string) []string {
		t.Helper()
		designs, err := st.ListGovernanceDesigns(ctx, repository)
		if err != nil {
			t.Fatal(err)
		}
		ids := make([]string, 0, len(designs))
		for _, design := range designs {
			if design.Content == "" {
				t.Fatalf("governance listing omitted content: %+v", design)
			}
			ids = append(ids, design.ID)
		}
		return ids
	}
	governanceIDs := func(designs []core.GovernanceDesignContext) []string {
		ids := make([]string, 0, len(designs))
		for _, design := range designs {
			ids = append(ids, design.ID)
		}
		return ids
	}

	t.Run("no-path document is created and confirmed", func(t *testing.T) {
		st, ctx, _ := factory(t)
		document, version, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: noPath, Title: "No path", Category: "Feature design"}, core.SystemDesignVersion{Content: fencedDesignContent(noPathFence), Origin: core.SystemDesignOriginOperator})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err = st.ConfirmSystemDesignVersion(ctx, document.ID, version.Version); err != nil {
			t.Fatal(err)
		}
		stored, err := st.GetSystemDesign(ctx, document.ID)
		if err != nil || stored.CurrentVersion != 1 {
			t.Fatalf("document=%+v err=%v", stored, err)
		}
		confirmed, err := st.GetSystemDesignVersion(ctx, document.ID, 1)
		if err != nil || !confirmed.Confirmed {
			t.Fatalf("version=%+v err=%v", confirmed, err)
		}
		if len(confirmed.Governs) != 1 || confirmed.Governs[0].Repository != "conveyor" || len(confirmed.Governs[0].Paths) != 0 {
			t.Fatalf("stored governs=%+v", confirmed.Governs)
		}
		for name, test := range map[string]struct{ content, reason string }{
			"no fence":        {"# Design", "exactly one conveyor:governs fence"},
			"two fences":      {fencedDesignContent(noPathFence) + "\n" + fencedDesignContent("- repo: other\n  paths: []"), "exactly one conveyor:governs fence"},
			"no repository":   {fencedDesignContent("[]"), "at least one repository scope"},
			"absent paths":    {fencedDesignContent("- repo: conveyor"), "must declare a paths list"},
			"character class": {fencedDesignContent("- repo: conveyor\n  paths:\n    - src/[ab]/*.go"), "unsupported character-class syntax"},
		} {
			id := "DESIGN-refused-" + strings.ReplaceAll(name, " ", "-")
			if _, _, refused := st.CreateSystemDesign(ctx, core.SystemDesign{ID: id, Title: name, Category: "Feature design"}, core.SystemDesignVersion{Content: test.content, Origin: core.SystemDesignOriginOperator}); refused == nil || !strings.Contains(refused.Error(), test.reason) {
				t.Fatalf("%s error=%v want %q", name, refused, test.reason)
			}
		}
	})

	t.Run("governance listing requires paths in the requested repository", func(t *testing.T) {
		st, ctx, workspace := factory(t)
		seed(t, st, ctx)
		for repository, want := range map[string][]string{
			"conveyor": {control, emptyElsewhere},
			"other":    {emptyHere},
			"absent":   {},
		} {
			if got := listed(t, st, ctx, repository); !slices.Equal(got, want) {
				t.Fatalf("%s listing=%v want %v", repository, got, want)
			}
			snapshot, err := store.GovernanceForRepository(ctx, st, repository)
			if err != nil {
				t.Fatal(err)
			}
			if got := governanceIDs(snapshot.Designs); !slices.Equal(got, want) {
				t.Fatalf("%s repository snapshot=%v want %v", repository, got, want)
			}
		}
		if got := listed(t, st, store.WithWorkspace(ctx, workspace+"-sibling"), "conveyor"); len(got) != 0 {
			t.Fatalf("sibling workspace listing=%v", got)
		}
		if err := st.ArchiveSystemDesign(ctx, control, "operator", nil); err != nil {
			t.Fatal(err)
		}
		if got := listed(t, st, ctx, "conveyor"); !slices.Equal(got, []string{emptyElsewhere}) {
			t.Fatalf("listing after archive=%v", got)
		}
	})

	t.Run("governance listing follows the current confirmed version", func(t *testing.T) {
		st, ctx, _ := factory(t)
		createConfirmedFencedDesign(t, st, ctx, control, "- repo: conveyor\n  paths:\n    - internal/dispatch/**")
		createConfirmedFencedDesign(t, st, ctx, noPath, noPathFence)
		retiring, err := st.ProposeSystemDesignVersion(ctx, core.SystemDesignVersion{DocumentID: control, Content: fencedDesignContent(noPathFence), Origin: core.SystemDesignOriginOperator})
		if err != nil {
			t.Fatal(err)
		}
		gaining, err := st.ProposeSystemDesignVersion(ctx, core.SystemDesignVersion{DocumentID: noPath, Content: fencedDesignContent("- repo: conveyor\n  paths:\n    - cmd/**"), Origin: core.SystemDesignOriginOperator})
		if err != nil {
			t.Fatal(err)
		}
		if got := listed(t, st, ctx, "conveyor"); !slices.Equal(got, []string{control}) {
			t.Fatalf("pending proposals changed listing: %v", got)
		}
		if _, _, err = st.ConfirmSystemDesignVersion(ctx, control, retiring.Version); err != nil {
			t.Fatal(err)
		}
		if _, _, err = st.ConfirmSystemDesignVersion(ctx, noPath, gaining.Version); err != nil {
			t.Fatal(err)
		}
		if got := listed(t, st, ctx, "conveyor"); !slices.Equal(got, []string{noPath}) {
			t.Fatalf("listing after confirmation=%v", got)
		}
	})

	t.Run("submitted diff attaches only path matches", func(t *testing.T) {
		st, ctx, workspace := factory(t)
		seed(t, st, ctx)
		delivery := createDriftTask(t, st, ctx, workspace, "no-path-submission")
		attribution := store.SubmissionGovernanceAttribution{WorkOrderID: delivery.ID + "-implement", SessionID: "worker-session"}
		attached, err := st.AttachSubmissionGovernance(ctx, delivery.ID, "conveyor", []string{dispatchPath, "README.md"}, attribution)
		if err != nil {
			t.Fatal(err)
		}
		if len(attached.Attached) != 2 || attached.Attached[0].ID != control || attached.Attached[1].ID != emptyElsewhere {
			t.Fatalf("conveyor submission attachment=%+v", attached)
		}
		for _, id := range []string{noPath, emptyHere} {
			if events := designAdded(t, st, ctx, delivery.ID, id); len(events) != 0 {
				t.Fatalf("%s attached by diff: %+v", id, events)
			}
		}
		snapshot, err := store.GovernanceForTask(ctx, st, delivery.ID, "conveyor")
		if err != nil {
			t.Fatal(err)
		}
		if got := governanceIDs(snapshot.Designs); !slices.Equal(got, []string{control, emptyElsewhere}) {
			t.Fatalf("task governance=%v", got)
		}
		other := createDriftTask(t, st, ctx, workspace, "no-path-submission-other-repository")
		attached, err = st.AttachSubmissionGovernance(ctx, other.ID, "other", []string{dispatchPath}, store.SubmissionGovernanceAttribution{WorkOrderID: other.ID + "-implement", SessionID: "worker-session"})
		if err != nil || len(attached.Attached) != 1 || attached.Attached[0].ID != emptyHere {
			t.Fatalf("other submission attachment=%+v err=%v", attached, err)
		}
	})

	t.Run("explicit attachment pins and delivers a no-path document", func(t *testing.T) {
		st, ctx, workspace := factory(t)
		seed(t, st, ctx)
		attachedTask := createDriftTask(t, st, ctx, workspace, "no-path-explicit")
		unattachedTask := createDriftTask(t, st, ctx, workspace, "no-path-unattached")
		if err := st.AppendEvent(ctx, core.Event{TaskID: attachedTask.ID, Kind: store.TaskContextDesignAdded, Payload: core.JSONPayload(map[string]any{"id": noPath, "version": 1})}); err != nil {
			t.Fatal(err)
		}
		// The submission path neither duplicates nor removes the explicit pin.
		if _, err := st.AttachSubmissionGovernance(ctx, attachedTask.ID, "conveyor", []string{dispatchPath}, store.SubmissionGovernanceAttribution{WorkOrderID: attachedTask.ID + "-implement", SessionID: "worker-session"}); err != nil {
			t.Fatal(err)
		}
		if events := designAdded(t, st, ctx, attachedTask.ID, noPath); len(events) != 1 {
			t.Fatalf("explicit attachment events=%+v", events)
		}
		revision, err := st.ProposeSystemDesignVersion(ctx, core.SystemDesignVersion{DocumentID: noPath, Content: "# Revised\n\n```conveyor:governs\n" + noPathFence + "\n```", Origin: core.SystemDesignOriginOperator})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err = st.ConfirmSystemDesignVersion(ctx, noPath, revision.Version); err != nil {
			t.Fatal(err)
		}
		taskContext, err := store.TaskContextForTask(ctx, st, attachedTask.ID)
		if err != nil {
			t.Fatal(err)
		}
		pinned := false
		for _, design := range taskContext.Designs {
			pinned = pinned || (design.ID == noPath && design.Version == 1)
		}
		if !pinned {
			t.Fatalf("task context=%+v", taskContext.Designs)
		}
		snapshot, err := store.GovernanceForTask(ctx, st, attachedTask.ID, "conveyor")
		if err != nil {
			t.Fatal(err)
		}
		delivered := false
		for _, design := range snapshot.Designs {
			if design.ID == noPath {
				delivered = design.Version == 1 && design.Content == fencedDesignContent(noPathFence)
			}
		}
		if !delivered {
			t.Fatalf("attached governance=%+v", snapshot.Designs)
		}
		snapshot, err = store.GovernanceForTask(ctx, st, unattachedTask.ID, "conveyor")
		if err != nil {
			t.Fatal(err)
		}
		if got := governanceIDs(snapshot.Designs); !slices.Equal(got, []string{control, emptyElsewhere}) {
			t.Fatalf("unattached governance=%v", got)
		}
	})

	for _, test := range []struct {
		name     string
		kind     monitor.SignalKind
		attached bool
	}{
		{name: "lineaged merge of an unattached task", kind: monitor.LineagedMerge},
		{name: "lineaged merge of an attached task", kind: monitor.LineagedMerge, attached: true},
		{name: "external merge with no attachment", kind: monitor.ExternalPRMerge},
		{name: "external merge with an attachment", kind: monitor.ExternalPRMerge, attached: true},
	} {
		t.Run(test.name+" raises no drift against a no-path document", func(t *testing.T) {
			st, ctx, workspace := factory(t)
			service := driftService(t, st, ctx, workspace, time.Date(2026, 11, 4, 8, 0, 0, 0, time.UTC))
			seed(t, st, ctx)
			delivery := createDriftTask(t, st, ctx, workspace, "no-path-merge")
			if test.attached {
				for _, id := range []string{noPath, emptyHere} {
					if err := st.AppendEvent(ctx, core.Event{TaskID: delivery.ID, Kind: store.TaskContextDesignAdded, Payload: core.JSONPayload(map[string]any{"id": id, "version": 1})}); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := st.AppendEvent(ctx, core.Event{TaskID: delivery.ID, Kind: "merge.confirmed", Payload: core.JSONPayload(map[string]any{"repository": "kidus-tiliksew/conveyor", "head_sha": "no-path-head"})}); err != nil {
				t.Fatal(err)
			}
			observation := monitor.Observation{Repository: "conveyor", Kind: test.kind, OccurrenceID: "pr:900", SourceURL: "https://example.test/pull/900", CommitSHA: "no-path-head", ChangedPaths: []string{dispatchPath, "README.md"}, CausalEventID: latestEventID(t, st, ctx, delivery.ID, "merge.confirmed")}
			// Re-evaluation is expected after recovery and stays free of drift.
			for range 2 {
				var err error
				if test.kind == monitor.LineagedMerge {
					_, err = service.ProcessDesignMerge(ctx, observation, delivery.ID)
				} else {
					_, err = service.Process(ctx, observation)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			status, err := service.Status(ctx)
			if err != nil {
				t.Fatal(err)
			}
			drifted := []string{}
			for _, drift := range status.Drift {
				if drift.SystemDesignID == "" {
					continue
				}
				drifted = append(drifted, drift.SystemDesignID)
				if !slices.Equal(drift.MatchingPaths, []string{dispatchPath}) {
					t.Fatalf("drift matching paths=%+v", drift)
				}
			}
			slices.Sort(drifted)
			if !slices.Equal(drifted, []string{control, emptyElsewhere}) {
				t.Fatalf("design drift=%v status=%+v", drifted, status.Drift)
			}
			for _, id := range []string{noPath, emptyHere} {
				events, err := st.ListSystemDesignEvents(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				for _, event := range events {
					if strings.HasPrefix(event.Kind, "system_design.drift") || event.Kind == "system_design.consulted" {
						t.Fatalf("%s merge event %s: %s", id, event.Kind, event.Payload)
					}
				}
			}
		})
	}
}

// designAdded returns the task's context-attachment events for one document.
func designAdded(t *testing.T, st store.Store, ctx context.Context, taskID, documentID string) []core.Event {
	t.Helper()
	events, err := st.ListEvents(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	var matched []core.Event
	for _, event := range events {
		var payload struct {
			ID string `json:"id"`
		}
		if event.Kind == store.TaskContextDesignAdded && json.Unmarshal(event.Payload, &payload) == nil && payload.ID == documentID {
			matched = append(matched, event)
		}
	}
	return matched
}

// driftsPastRetiredCap exceeds the five unresolved drift records a task could
// once hold, so these cases prove a sixth and later record is written
// (req-delivery-and-forge AC-4.4; component-monitor-drift invariant 21).
const driftsPastRetiredCap = 8

var errInjectedDriftWrite = errors.New("injected drift write failure")

// failingDriftStore fails the next RecordDrift calls, which models a drift
// write failing after its observation linked a task
// (req-delivery-and-forge AC-4.10).
type failingDriftStore struct {
	monitor.Store
	failures atomic.Int32
}

func (s *failingDriftStore) RecordDrift(ctx context.Context, drift monitor.Drift) (monitor.Drift, bool, error) {
	if s.failures.Add(-1) >= 0 {
		return monitor.Drift{}, false, errInjectedDriftWrite
	}
	return s.Store.RecordDrift(ctx, drift)
}

func driftService(t *testing.T, st store.Store, ctx context.Context, workspace string, now time.Time) *monitor.Service {
	t.Helper()
	service := &monitor.Service{Store: st.(monitor.Store), WorkspaceID: workspace, Enabled: true, Repositories: map[string]struct{}{"conveyor": {}}, Now: func() time.Time { return now }}
	service.Intake = func(ctx context.Context, request monitor.TaskRequest) (monitor.IntakeResult, error) {
		id := core.NewTaskID()
		task := core.Task{ID: id, Workspace: workspace, Repo: request.Repository, BaseBranch: "main", Branch: "conveyor/task-" + id, Source: request.Source, IntakeKey: request.IntakeKey, State: core.TaskQueued, NextStage: core.StageTriage, CreatedAt: now}
		return monitor.IntakeResult{Task: task, Created: true}, st.CreateTask(ctx, task)
	}
	return service
}

func createDriftTask(t *testing.T, st store.Store, ctx context.Context, workspace, suffix string) core.Task {
	t.Helper()
	id := core.NewTaskID()
	task := core.Task{ID: id, Workspace: workspace, Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/task-" + id, Title: suffix, State: core.TaskQueued, NextStage: core.StageTriage, CreatedAt: time.Now().UTC()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	return task
}

func createConfirmedDesign(t *testing.T, st store.Store, ctx context.Context, id, path string) core.SystemDesign {
	t.Helper()
	return createConfirmedFencedDesign(t, st, ctx, id, "- repo: conveyor\n  paths:\n    - "+path)
}

func seedFor(seeds []monitor.Drift, id string) monitor.Drift {
	for _, seed := range seeds {
		if seed.ID == id {
			return seed
		}
	}
	panic("missing drift seed " + id)
}

func replayDrift(t *testing.T, st monitor.Store, ctx context.Context, seed monitor.Drift) monitor.Drift {
	t.Helper()
	recorded, _, err := st.RecordDrift(ctx, seed)
	if err != nil {
		t.Fatal(err)
	}
	return recorded
}

func countEventKind(t *testing.T, st store.Store, ctx context.Context, taskID, kind string) int {
	t.Helper()
	events, err := st.ListEvents(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, event := range events {
		if event.Kind == kind {
			count++
		}
	}
	return count
}

func countDocumentEventKind(t *testing.T, st store.Store, ctx context.Context, documentID, kind string) int {
	t.Helper()
	events, err := st.ListSystemDesignEvents(ctx, documentID)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, event := range events {
		if event.Kind == kind {
			count++
		}
	}
	return count
}

func fencedDesignContent(fence string) string {
	return "# Design\n\n```conveyor:governs\n" + fence + "\n```"
}

func createConfirmedFencedDesign(t *testing.T, st store.Store, ctx context.Context, id, fence string) core.SystemDesign {
	t.Helper()
	document, version, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: id, Title: strings.ReplaceAll(id, "-", " "), Category: "Architecture"}, core.SystemDesignVersion{Content: fencedDesignContent(fence), Origin: core.SystemDesignOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmSystemDesignVersion(ctx, document.ID, version.Version, 0); err != nil {
		t.Fatal(err)
	}
	return document
}

func proposeDesignRevision(t *testing.T, st store.Store, ctx context.Context, documentID, taskID string) {
	t.Helper()
	content := "# Revised design\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/dispatch/**\n```"
	if _, err := st.ProposeSystemDesignVersion(ctx, core.SystemDesignVersion{DocumentID: documentID, Content: content, Origin: core.SystemDesignOriginImplementation, OriginTaskID: taskID}); err != nil {
		t.Fatal(err)
	}
}

func latestEventID(t *testing.T, st store.Store, ctx context.Context, taskID, kind string) int64 {
	t.Helper()
	events, err := st.ListEvents(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Kind == kind {
			return events[i].ID
		}
	}
	t.Fatalf("task %s has no %s event", taskID, kind)
	return 0
}
