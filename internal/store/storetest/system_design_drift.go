package storetest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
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
		wantDrift        bool
		wantJudgment     bool
		// readBeforeMerge records a session's read of the design under the
		// delivering task's work order, which drift judgment never consults.
		readBeforeMerge bool
	}{
		{name: "submission-attached lineaged merge records a merge judgment", attachBefore: true, submissionAttach: true, wantJudgment: true},
		{name: "unattached lineaged merge records drift", wantDrift: true},
		{name: "attachment after merge does not rewrite causal context", attachAfter: true, wantDrift: true},
		{name: "session read does not suppress drift for an unattached design", readBeforeMerge: true, wantDrift: true},
		{name: "session read does not replace attached delivery judgment", attachBefore: true, submissionAttach: true, readBeforeMerge: true, wantJudgment: true},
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
			documentEvents := func() map[int64]core.Event {
				events, err := st.ListSystemDesignEvents(ctx, document.ID)
				if err != nil {
					t.Fatal(err)
				}
				byID := map[int64]core.Event{}
				for _, event := range events {
					byID[event.ID] = event
				}
				return byID
			}
			suppressions := func(status monitor.Status) int {
				count := 0
				for _, activity := range status.Activity {
					if activity.Kind == "system_design.drift_suppressed" && fmt.Sprint(activity.Payload["document_id"]) == document.ID {
						count++
					}
				}
				return count
			}
			before := documentEvents()
			// Re-evaluation is expected after recovery and must not duplicate the
			// append-only delivery judgment.
			for _, pass := range []string{"first evaluation", "retry"} {
				if _, err := service.ProcessDesignMerge(ctx, observation, delivery.ID); err != nil {
					t.Fatal(err)
				}
				judgments := 0
				for id, event := range documentEvents() {
					if _, old := before[id]; old {
						continue
					}
					// Only events the hand-off wrote are counted, so an ordinary
					// reading from before the merge stays out of the count.
					if event.Kind == "system_design.consulted" {
						t.Fatalf("%s wrote a consultation: %+v", pass, event)
					}
					if event.Kind != "system_design.merge_judged" {
						continue
					}
					judgments++
					var payload struct {
						Version        int      `json:"version"`
						DeliveryTaskID string   `json:"delivery_task_id"`
						MergeEventID   int64    `json:"merge_event_id"`
						MergeHeadSHA   string   `json:"merge_head_sha"`
						MatchingPaths  []string `json:"matching_paths"`
					}
					if err := json.Unmarshal(event.Payload, &payload); err != nil {
						t.Fatal(err)
					}
					if payload.Version != 1 || payload.DeliveryTaskID != delivery.ID || payload.MergeEventID != mergeEventID || payload.MergeHeadSHA != "lineaged-head" || !slices.Equal(payload.MatchingPaths, []string{"internal/dispatch/dispatch.go"}) {
						t.Fatalf("%s judgment payload=%+v", pass, payload)
					}
				}
				wantJudgments := 0
				if test.wantJudgment {
					wantJudgments = 1
				}
				if judgments != wantJudgments {
					t.Fatalf("%s judgments=%d want=%d", pass, judgments, wantJudgments)
				}
				status, err := service.Status(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if got := suppressions(status); got != 0 {
					t.Fatalf("%s suppression records=%d want none: %+v", pass, got, status.Activity)
				}
				drifts := 0
				for _, drift := range status.Drift {
					if drift.SystemDesignID == document.ID {
						drifts++
					}
				}
				wantDrifts := 0
				if test.wantDrift {
					wantDrifts = 1
				}
				if drifts != wantDrifts {
					t.Fatalf("%s design drift=%d want=%d: %+v", pass, drifts, wantDrifts, status.Drift)
				}
			}
			after := documentEvents()
			readings := 0
			for id, event := range before {
				if event.Kind != "system_design.consulted" {
					continue
				}
				readings++
				var payload struct {
					SessionID   string `json:"session_id"`
					WorkOrderID string `json:"work_order_id"`
				}
				if err := json.Unmarshal(event.Payload, &payload); err != nil {
					t.Fatal(err)
				}
				if payload.SessionID != "reader-session" || payload.WorkOrderID != delivery.ID+"-implement-read" || after[id].Kind != event.Kind || !bytes.Equal(after[id].Payload, event.Payload) {
					t.Fatalf("session reading changed: before=%+v after=%+v", event, after[id])
				}
			}
			if want := map[bool]int{true: 1}[test.readBeforeMerge]; readings != want {
				t.Fatalf("session readings=%d want=%d", readings, want)
			}
			if test.wantJudgment {
				sibling := store.WithWorkspace(ctx, workspace+"-sibling")
				judgment, err := st.(monitor.Store).ResolveCausalSystemDesignMerge(sibling, document.ID, "conveyor", "lineaged-head", mergeEventID, "sibling-drift", []string{"internal/dispatch/dispatch.go"}, true)
				if err != nil || judgment.CausalEventValid || judgment.Judged {
					t.Fatalf("workspace-isolated judgment=%+v err=%v", judgment, err)
				}
			}
		})
	}
	runMergeJudgmentConformance(t, factory)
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
			if judged := countDocumentEventKind(t, st, ctx, document.ID, "system_design.merge_judged"); judged != 0 {
				t.Fatalf("%s wrote %d merge judgments, want none outside a hand-off", kind, judged)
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
			// A design the change matches and the task holds shows that this
			// hand-off writes judgments, so their absence below means something.
			judged := ""
			if test.attached && test.kind == monitor.LineagedMerge {
				judged = createConfirmedDesign(t, st, ctx, "DESIGN-no-path-judged", "internal/dispatch/**").ID
				if err := st.AppendEvent(ctx, core.Event{TaskID: delivery.ID, Kind: store.TaskContextDesignAdded, Payload: core.JSONPayload(map[string]any{"id": judged, "version": 1})}); err != nil {
					t.Fatal(err)
				}
			}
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
			if judged != "" {
				if got := countDocumentEventKind(t, st, ctx, judged, "system_design.merge_judged"); got != 1 {
					t.Fatalf("matched held design judgments=%d want=1", got)
				}
			}
			for _, id := range []string{noPath, emptyHere} {
				events, err := st.ListSystemDesignEvents(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				for _, event := range events {
					if strings.HasPrefix(event.Kind, "system_design.drift") || event.Kind == "system_design.consulted" || event.Kind == "system_design.merge_judged" {
						t.Fatalf("%s merge event %s: %s", id, event.Kind, event.Payload)
					}
				}
			}
		})
	}
}

// mergeJudgmentSeeder is the test-only writer each concrete backend adds in its
// own test files. It appends one task-less workspace event through the store's
// normal writer, so a case can start from a record an earlier release wrote.
type mergeJudgmentSeeder interface {
	SeedMergeJudgmentHistory(context.Context, core.Event) error
}

// seedMergeJudgment appends one workspace event about a document and returns
// the stored event, found as the only new event of that document.
func seedMergeJudgment(t *testing.T, st store.Store, ctx context.Context, documentID string, event core.Event) core.Event {
	t.Helper()
	seeder, ok := st.(mergeJudgmentSeeder)
	if !ok {
		t.Fatalf("%T has no SeedMergeJudgmentHistory", st)
	}
	before, err := st.ListSystemDesignEvents(ctx, documentID)
	if err != nil {
		t.Fatal(err)
	}
	if err = seeder.SeedMergeJudgmentHistory(ctx, event); err != nil {
		t.Fatal(err)
	}
	after, err := st.ListSystemDesignEvents(ctx, documentID)
	if err != nil {
		t.Fatal(err)
	}
	var added []core.Event
	for _, candidate := range after {
		if !slices.ContainsFunc(before, func(old core.Event) bool { return old.ID == candidate.ID }) {
			added = append(added, candidate)
		}
	}
	if len(added) != 1 || added[0].Kind != event.Kind {
		t.Fatalf("seeded %s, document gained %+v", event.Kind, added)
	}
	return added[0]
}

// legacyMergeJudgmentPayload is the payload earlier releases stored for a
// merge judgment. The new event carries the same fields without consultation.
func legacyMergeJudgmentPayload(workspace, documentID string, version int, taskID string, mergeEventID int64, head string, paths []string) map[string]any {
	return map[string]any{
		"workspace_id": workspace, "document_id": documentID, "version": version, "delivery_task_id": taskID,
		"merge_event_id": mergeEventID, "merge_head_sha": head, "matching_paths": paths, "consultation": "delivery_no_revision",
	}
}

// mergeJudgmentFixture is one delivering task with three designs that govern
// the changed path. A case sets up the subject. The other two are controls: the
// task holds and revised one, and never held the other, so every hand-off in
// the fixture shows a judgment, a suppression record and a drift as well.
type mergeJudgmentFixture struct {
	st              store.Store
	ctx             context.Context
	workspace       string
	service         *monitor.Service
	delivery        core.Task
	subject         string
	heldControl     string
	unheldControl   string
	mergeAt         time.Time
	matchingPaths   []string
	requestedChange []string
}

func newMergeJudgmentFixture(t *testing.T, factory SystemDesignDriftFactory) *mergeJudgmentFixture {
	t.Helper()
	st, ctx, workspace := factory(t)
	f := &mergeJudgmentFixture{st: st, ctx: ctx, workspace: workspace,
		service:  driftService(t, st, ctx, workspace, time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)),
		delivery: createDriftTask(t, st, ctx, workspace, "merge-judgment-delivery"),
		// A merge in the future of the test clock keeps the merge time apart
		// from the time the judgment is written.
		mergeAt:         time.Now().UTC().Truncate(time.Microsecond).Add(time.Hour),
		matchingPaths:   []string{"internal/dispatch/a.go", "internal/dispatch/z.go"},
		requestedChange: []string{"internal/dispatch/z.go", "README.md", "internal/dispatch/a.go", "internal/dispatch/z.go"},
	}
	f.subject = createConfirmedDesign(t, st, ctx, "DESIGN-judged-subject", "internal/dispatch/**").ID
	f.heldControl = createConfirmedDesign(t, st, ctx, "DESIGN-judged-held-control", "internal/dispatch/**").ID
	f.unheldControl = createConfirmedDesign(t, st, ctx, "DESIGN-judged-unheld-control", "internal/dispatch/**").ID
	f.hold(t, f.heldControl)
	proposeDesignRevision(t, st, ctx, f.heldControl, f.delivery.ID)
	return f
}

func (f *mergeJudgmentFixture) hold(t *testing.T, documentID string) {
	t.Helper()
	if err := f.st.AppendEvent(f.ctx, core.Event{TaskID: f.delivery.ID, Kind: store.TaskContextDesignAdded, Payload: core.JSONPayload(map[string]any{"id": documentID, "version": 1})}); err != nil {
		t.Fatal(err)
	}
}

// merge records one confirmed merge of the delivering task and returns its
// observation as a Conveyor hand-off.
func (f *mergeJudgmentFixture) merge(t *testing.T, number int) monitor.Observation {
	t.Helper()
	head := fmt.Sprintf("judged-head-%d", number)
	f.mergeAt = f.mergeAt.Add(time.Minute)
	if err := f.st.AppendEvent(f.ctx, core.Event{TaskID: f.delivery.ID, Kind: "merge.confirmed", At: f.mergeAt, Payload: core.JSONPayload(map[string]any{"repository": "kidus-tiliksew/conveyor", "head_sha": head})}); err != nil {
		t.Fatal(err)
	}
	return monitor.Observation{WorkspaceID: f.workspace, Repository: "conveyor", Kind: monitor.LineagedMerge, OccurrenceID: fmt.Sprintf("pr:%d", number), SourceURL: fmt.Sprintf("https://example.test/pull/%d", number), CommitSHA: head, ChangedPaths: slices.Clone(f.requestedChange), CausalEventID: latestEventID(t, f.st, f.ctx, f.delivery.ID, "merge.confirmed")}
}

func (f *mergeJudgmentFixture) driftID(documentID string, observation monitor.Observation) string {
	return "design:" + documentID + ":" + observation.Identity()
}

// proposal returns the event of the task's latest proposal on a document.
func (f *mergeJudgmentFixture) proposal(t *testing.T, documentID string) int64 {
	t.Helper()
	events, err := f.st.ListSystemDesignEvents(f.ctx, documentID)
	if err != nil {
		t.Fatal(err)
	}
	found := int64(0)
	for _, event := range events {
		var payload struct {
			OriginTaskID string `json:"origin_task_id"`
		}
		if event.Kind == "system_design.version_proposed" && json.Unmarshal(event.Payload, &payload) == nil && payload.OriginTaskID == f.delivery.ID {
			found = event.ID
		}
	}
	if found == 0 {
		t.Fatalf("task %s has no proposal on %s", f.delivery.ID, documentID)
	}
	return found
}

// suppression writes the record an earlier release left for a proposal that
// spared the drift of this observation.
func (f *mergeJudgmentFixture) suppression(t *testing.T, documentID string, observation monitor.Observation) {
	t.Helper()
	if err := f.st.(monitor.Store).AuditMonitor(f.ctx, "system_design.drift_suppressed", map[string]any{
		"document_id": documentID, "drift_id": f.driftID(documentID, observation), "merge_event_id": observation.CausalEventID,
		"proposal_event_id": f.proposal(t, documentID), "proposal_status": "pending", "proposal_version": 2, "matching_paths": f.matchingPaths,
	}); err != nil {
		t.Fatal(err)
	}
}

// mergeJudgmentRecords is every record the hand-off can write, keyed by
// identity. Each value is the whole record, with its time in UTC microseconds.
type mergeJudgmentRecords struct {
	raw        map[string]string
	events     map[string]core.Event
	activities map[string]monitor.Activity
	drifts     map[string]monitor.Drift
	links      map[string]core.LineageLink
}

func (f *mergeJudgmentFixture) records(t *testing.T) mergeJudgmentRecords {
	t.Helper()
	records := mergeJudgmentRecords{raw: map[string]string{}, events: map[string]core.Event{}, activities: map[string]monitor.Activity{}, drifts: map[string]monitor.Drift{}, links: map[string]core.LineageLink{}}
	put := func(key string, value any) {
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if _, duplicate := records.raw[key]; duplicate {
			t.Fatalf("two records share the identity %s", key)
		}
		records.raw[key] = string(encoded)
	}
	utc := func(at time.Time) time.Time { return at.UTC().Truncate(time.Microsecond) }
	addEvents := func(events []core.Event, err error) {
		if err != nil {
			t.Fatal(err)
		}
		for _, event := range events {
			event.At = utc(event.At)
			key := fmt.Sprintf("event/%d", event.ID)
			put(key, event)
			records.events[key] = event
		}
	}
	for _, documentID := range []string{f.subject, f.heldControl, f.unheldControl} {
		addEvents(f.st.ListSystemDesignEvents(f.ctx, documentID))
	}
	addEvents(f.st.ListEvents(f.ctx, f.delivery.ID))
	status, err := f.service.Status(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, activity := range status.Activity {
		activity.At = utc(activity.At)
		key := fmt.Sprintf("activity/%d", activity.ID)
		put(key, activity)
		records.activities[key] = activity
	}
	for _, drift := range status.Drift {
		drift.DetectedAt, drift.ResolvedAt = utc(drift.DetectedAt), utc(drift.ResolvedAt)
		key := "drift/" + drift.ID
		put(key, drift)
		records.drifts[key] = drift
	}
	links, err := f.st.ListLineageLinks(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, link := range links {
		link.CreatedAt = utc(link.CreatedAt)
		key := strings.Join([]string{"link", string(link.SrcType), link.SrcID, link.Kind, string(link.DstType), link.DstID}, "/")
		put(key, link)
		records.links[key] = link
	}
	return records
}

// mergeJudgmentOutcome is what one pass writes for one design.
type mergeJudgmentOutcome struct {
	judged     bool
	suppressed bool
	drift      bool
	// noCause means the drift names no merge, because the observation's
	// cause is missing or is not this merge.
	noCause bool
}

// pass evaluates the observation once and checks exactly what it wrote for
// each design. It checks the wanted records before the absent ones, and each
// absent record has a control that does get one.
func (f *mergeJudgmentFixture) pass(t *testing.T, name string, observation monitor.Observation, want map[string]mergeJudgmentOutcome) {
	t.Helper()
	before := f.records(t)
	var err error
	handoff := observation.Kind == monitor.LineagedMerge
	if handoff {
		var observed monitor.ObservationRecord
		observed, err = f.service.ProcessDesignMerge(f.ctx, observation, f.delivery.ID)
		if err == nil && observed.Identity() != observation.Identity() {
			t.Fatalf("%s observed %s, want %s", name, observed.Identity(), observation.Identity())
		}
	} else {
		_, err = f.service.Process(f.ctx, observation)
	}
	if err != nil {
		t.Fatal(err)
	}
	after := f.records(t)
	for key, record := range before.raw {
		if after.raw[key] != record {
			t.Fatalf("%s changed %s:\nbefore %s\nafter  %s", name, key, record, after.raw[key])
		}
	}
	evaluations := 0
	judgments, readings := map[string][]core.Event{}, 0
	for key, event := range after.events {
		if _, old := before.events[key]; old {
			continue
		}
		var payload struct {
			DocumentID string `json:"document_id"`
		}
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		switch event.Kind {
		case "system_design.merge_judged":
			judgments[payload.DocumentID] = append(judgments[payload.DocumentID], event)
		case "system_design.consulted":
			readings++
		}
	}
	suppressions := map[string][]monitor.Activity{}
	for key, activity := range after.activities {
		if _, old := before.activities[key]; old {
			continue
		}
		switch activity.Kind {
		case "system_design.drift_evaluated":
			evaluations++
		case "system_design.drift_suppressed":
			documentID := fmt.Sprint(activity.Payload["document_id"])
			suppressions[documentID] = append(suppressions[documentID], activity)
		}
	}
	drifts := map[string][]monitor.Drift{}
	for key, drift := range after.drifts {
		if _, old := before.drifts[key]; !old && drift.SystemDesignID != "" {
			drifts[drift.SystemDesignID] = append(drifts[drift.SystemDesignID], drift)
		}
	}
	// The audit of each pass shows that the pass ran, also when it writes
	// nothing else.
	if handoff && evaluations != 1 {
		t.Fatalf("%s wrote %d evaluation audits, want 1", name, evaluations)
	}
	mergeAt := time.Time{}
	for _, event := range after.events {
		if event.ID == observation.CausalEventID {
			mergeAt = event.At
		}
	}
	wantLinks := map[string]core.LineageLink{}
	documents := []string{f.subject, f.heldControl, f.unheldControl}
	for _, documentID := range documents {
		outcome := want[documentID]
		if outcome.judged {
			if len(judgments[documentID]) != 1 {
				t.Fatalf("%s: %s gained %d taskless merge judgments, want 1", name, documentID, len(judgments[documentID]))
			}
			event := judgments[documentID][0]
			var payload map[string]any
			if err := json.Unmarshal(event.Payload, &payload); err != nil {
				t.Fatal(err)
			}
			var wantPayload map[string]any
			legacy := legacyMergeJudgmentPayload(f.workspace, documentID, 1, f.delivery.ID, observation.CausalEventID, observation.CommitSHA, f.matchingPaths)
			if _, marked := legacy["consultation"]; !marked {
				t.Fatal("the older payload carries no consultation marker to compare with")
			}
			delete(legacy, "consultation")
			if err := json.Unmarshal(core.JSONPayload(legacy), &wantPayload); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(payload, wantPayload) {
				t.Fatalf("%s: %s judgment payload=%v want %v", name, documentID, payload, wantPayload)
			}
			if event.TaskID != "" || event.JobID != "" || event.ActorID != store.SystemActor().ID {
				t.Fatalf("%s: %s judgment scope=%+v, want no task, no job and the system actor", name, documentID, event)
			}
			if mergeAt.IsZero() || !event.At.Equal(mergeAt) {
				t.Fatalf("%s: %s judgment at %s, want the merge time %s", name, documentID, event.At, mergeAt)
			}
			link := core.LineageLink{Workspace: f.workspace, SrcType: core.LineageTask, SrcID: f.delivery.ID, DstType: core.LineageSystemDesignVersion, DstID: core.SystemDesignVersionLineageID(documentID, 1), Kind: "merge_judged", CreatedByEventID: event.ID, CreatedAt: mergeAt}
			key := strings.Join([]string{"link", string(link.SrcType), link.SrcID, link.Kind, string(link.DstType), link.DstID}, "/")
			// A later judgment of the same version keeps the first link.
			if _, linked := before.links[key]; !linked {
				wantLinks[key] = link
			}
		}
		if outcome.suppressed {
			if len(suppressions[documentID]) != 1 {
				t.Fatalf("%s: %s gained %d suppression records, want 1", name, documentID, len(suppressions[documentID]))
			}
			payload := suppressions[documentID][0].Payload
			got := []string{fmt.Sprint(payload["drift_id"]), fmt.Sprint(payloadNumber(payload["merge_event_id"])), fmt.Sprint(payloadNumber(payload["proposal_event_id"])), fmt.Sprint(payload["proposal_status"])}
			if want := []string{f.driftID(documentID, observation), fmt.Sprint(observation.CausalEventID), fmt.Sprint(f.proposal(t, documentID)), "pending"}; !slices.Equal(got, want) {
				t.Fatalf("%s: %s suppression=%v want %v", name, documentID, got, want)
			}
		}
		if outcome.drift {
			if len(drifts[documentID]) != 1 {
				t.Fatalf("%s: %s gained %d drift records, want 1", name, documentID, len(drifts[documentID]))
			}
			drift := drifts[documentID][0]
			cause := observation.CausalEventID
			if outcome.noCause {
				cause = 0
			}
			if drift.ID != f.driftID(documentID, observation) || drift.CausalEventID != cause || drift.CommitSHA != observation.CommitSHA || drift.SystemDesignVersion != 1 || !slices.Equal(drift.MatchingPaths, f.matchingPaths) {
				t.Fatalf("%s: %s drift=%+v, want ID %s that names merge event %d", name, documentID, drift, f.driftID(documentID, observation), cause)
			}
		}
	}
	for _, documentID := range documents {
		outcome := want[documentID]
		if !outcome.judged && len(judgments[documentID]) != 0 {
			t.Fatalf("%s: %s gained unexpected merge judgments %+v", name, documentID, judgments[documentID])
		}
		if !outcome.suppressed && len(suppressions[documentID]) != 0 {
			t.Fatalf("%s: %s gained unexpected suppression records %+v", name, documentID, suppressions[documentID])
		}
		if !outcome.drift && len(drifts[documentID]) != 0 {
			t.Fatalf("%s: %s gained unexpected drift %+v", name, documentID, drifts[documentID])
		}
	}
	if readings != 0 {
		t.Fatalf("%s wrote %d consultations, want none", name, readings)
	}
	for key, link := range after.links {
		if !handoff && link.Kind != "merge_judged" && link.Kind != "consulted" {
			// A change outside a hand-off files a task, which has its own links.
			continue
		}
		if _, old := before.links[key]; !old && wantLinks[key] != link {
			t.Fatalf("%s wrote link %+v, want %+v", name, link, wantLinks[key])
		}
		delete(wantLinks, key)
	}
	if len(wantLinks) != 0 {
		t.Fatalf("%s wrote no link for %v", name, wantLinks)
	}
}

func payloadNumber(value any) int64 {
	switch number := value.(type) {
	case int64:
		return number
	case int:
		return int64(number)
	case float64:
		return int64(number)
	}
	return 0
}

// handOff runs the first evaluation and a retry of one Conveyor merge. The
// controls add their own outcomes: the held control's proposal is fresh only
// for the first merge, and the control the task never held always drifts.
func (f *mergeJudgmentFixture) handOff(t *testing.T, name string, observation monitor.Observation, subject mergeJudgmentOutcome, controlProposalFresh bool) {
	t.Helper()
	f.pass(t, name, observation, map[string]mergeJudgmentOutcome{
		f.subject: subject, f.heldControl: {judged: true, suppressed: controlProposalFresh}, f.unheldControl: {drift: true},
	})
	f.pass(t, name+" retry", observation, nil)
}

// mergeJudgmentStaleStore returns altered judgment results for one design, as
// a store with older records could, and forwards every other call.
type mergeJudgmentStaleStore struct {
	monitor.Store
	document string
	alter    func(*monitor.SystemDesignMergeJudgment)
	altered  int
}

func (s *mergeJudgmentStaleStore) ResolveCausalSystemDesignMerge(ctx context.Context, documentID, repository, commitSHA string, causalEventID int64, driftID string, matchingPaths []string, recordJudgment bool) (monitor.SystemDesignMergeJudgment, error) {
	judgment, err := s.Store.ResolveCausalSystemDesignMerge(ctx, documentID, repository, commitSHA, causalEventID, driftID, matchingPaths, recordJudgment)
	if err == nil && documentID == s.document {
		s.alter(&judgment)
		s.altered++
	}
	return judgment, err
}

// runMergeJudgmentConformance covers what a merge writes for a design: a
// judgment when the task held it, drift when the task did not, and a
// suppression record only beside a judgment or outside a hand-off.
func runMergeJudgmentConformance(t *testing.T, factory SystemDesignDriftFactory) {
	t.Run("held merge judgment", func(t *testing.T) {
		f := newMergeJudgmentFixture(t, factory)
		f.hold(t, f.subject)
		f.handOff(t, "hand-off", f.merge(t, 1), mergeJudgmentOutcome{judged: true}, true)
	})

	t.Run("held proposal judgment", func(t *testing.T) {
		f := newMergeJudgmentFixture(t, factory)
		f.hold(t, f.subject)
		proposeDesignRevision(t, f.st, f.ctx, f.subject, f.delivery.ID)
		first := f.merge(t, 1)
		f.handOff(t, "first merge", first, mergeJudgmentOutcome{judged: true, suppressed: true}, true)
		// The judgment answers in its own workspace and not in a sibling.
		for workspace, want := range map[string]bool{f.workspace: true, f.workspace + "-sibling": false} {
			judgment, err := f.st.(monitor.Store).ResolveCausalSystemDesignMerge(store.WithWorkspace(f.ctx, workspace), f.subject, "conveyor", first.CommitSHA, first.CausalEventID, "sibling-drift", f.matchingPaths, true)
			if err != nil || judgment.CausalEventValid != want || judgment.Judged != want {
				t.Fatalf("judgment read in %s = %+v err=%v, want it judged = %t", workspace, judgment, err, want)
			}
		}
		// One proposal serves one drift, so the next merge gets its own
		// judgment and no second suppression record.
		f.handOff(t, "second merge", f.merge(t, 2), mergeJudgmentOutcome{judged: true}, false)
	})

	t.Run("unheld proposal drift", func(t *testing.T) {
		f := newMergeJudgmentFixture(t, factory)
		proposeDesignRevision(t, f.st, f.ctx, f.subject, f.delivery.ID)
		f.handOff(t, "hand-off", f.merge(t, 1), mergeJudgmentOutcome{drift: true}, true)
		f.handOff(t, "second merge", f.merge(t, 2), mergeJudgmentOutcome{drift: true}, false)
	})

	t.Run("unheld suppression replay", func(t *testing.T) {
		f := newMergeJudgmentFixture(t, factory)
		proposeDesignRevision(t, f.st, f.ctx, f.subject, f.delivery.ID)
		observation := f.merge(t, 1)
		f.suppression(t, f.subject, observation)
		f.handOff(t, "hand-off", observation, mergeJudgmentOutcome{drift: true}, true)
	})
	for _, stale := range []struct {
		name  string
		alter func(*monitor.SystemDesignMergeJudgment)
	}{
		{"proposal", func(judgment *monitor.SystemDesignMergeJudgment) {
			judgment.Proposal = monitor.ProposalSuppression{EventID: 1, Status: "pending"}
		}},
		{"judgment", func(judgment *monitor.SystemDesignMergeJudgment) { judgment.Judged = true }},
	} {
		t.Run("unheld suppression replay through a stale "+stale.name, func(t *testing.T) {
			f := newMergeJudgmentFixture(t, factory)
			wrapper := &mergeJudgmentStaleStore{Store: f.st.(monitor.Store), document: f.subject, alter: stale.alter}
			f.service.Store = wrapper
			f.handOff(t, "hand-off", f.merge(t, 1), mergeJudgmentOutcome{drift: true}, true)
			if wrapper.altered != 2 {
				t.Fatalf("the service read %d stale results, want one for each pass", wrapper.altered)
			}
		})
	}

	t.Run("held suppression replay", func(t *testing.T) {
		f := newMergeJudgmentFixture(t, factory)
		f.hold(t, f.subject)
		proposeDesignRevision(t, f.st, f.ctx, f.subject, f.delivery.ID)
		observation := f.merge(t, 1)
		f.suppression(t, f.subject, observation)
		f.handOff(t, "hand-off", observation, mergeJudgmentOutcome{judged: true}, true)
	})

	for _, row := range []struct {
		name       string
		legacy     bool
		unheld     bool
		proposal   bool
		suppressed bool
	}{
		{name: "legacy judgment pair", legacy: true},
		{name: "legacy judgment pair with fresh proposal", legacy: true, proposal: true},
		{name: "legacy judgment pair with used proposal", legacy: true, proposal: true, suppressed: true},
		{name: "legacy judgment of an unheld design", legacy: true, unheld: true},
		{name: "new judgment pair"},
		{name: "new judgment pair with fresh proposal", proposal: true},
		{name: "new judgment pair with used proposal", proposal: true, suppressed: true},
		{name: "new judgment of an unheld design", unheld: true},
	} {
		t.Run(row.name, func(t *testing.T) {
			f := newMergeJudgmentFixture(t, factory)
			if !row.unheld {
				f.hold(t, f.subject)
			}
			if row.proposal {
				proposeDesignRevision(t, f.st, f.ctx, f.subject, f.delivery.ID)
			}
			observation := f.merge(t, 1)
			payload := legacyMergeJudgmentPayload(f.workspace, f.subject, 1, f.delivery.ID, observation.CausalEventID, observation.CommitSHA, f.matchingPaths)
			kind := "system_design.consulted"
			if !row.legacy {
				kind = "system_design.merge_judged"
				delete(payload, "consultation")
			}
			seedMergeJudgment(t, f.st, f.ctx, f.subject, core.Event{Kind: kind, At: f.mergeAt, Payload: core.JSONPayload(payload)})
			if row.suppressed {
				f.suppression(t, f.subject, observation)
			}
			first, second := mergeJudgmentOutcome{}, mergeJudgmentOutcome{judged: true, suppressed: row.proposal && !row.suppressed}
			if row.unheld {
				// A stored judgment of a design the task never held is not
				// valid history, and it must not hide the drift.
				first, second = mergeJudgmentOutcome{drift: true}, mergeJudgmentOutcome{drift: true}
			}
			f.handOff(t, "judged merge", observation, first, true)
			f.handOff(t, "second merge", f.merge(t, 2), second, false)
		})
	}

	t.Run("read beside judgment", func(t *testing.T) {
		f := newMergeJudgmentFixture(t, factory)
		f.hold(t, f.subject)
		observation := f.merge(t, 1)
		order := f.delivery.ID + "-implement-read"
		if err := f.st.CreateJob(f.ctx, core.Job{ID: order, TaskID: f.delivery.ID, Stage: core.StageImplement, State: core.JobPending}); err != nil {
			t.Fatal(err)
		}
		if err := CreateWorkOrder(f.ctx, f.st, core.WorkOrder{ID: order, TaskID: f.delivery.ID, JobID: order, Stage: core.StageImplement, State: core.WorkOrderQueued, QueueEnteredAt: time.Now().UTC(), QueueDeadline: time.Now().UTC().Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
		// This consultation names the merge and carries no judgment marker.
		control := legacyMergeJudgmentPayload(f.workspace, f.subject, 1, f.delivery.ID, observation.CausalEventID, observation.CommitSHA, f.matchingPaths)
		control["consultation"] = "delivery_revision"
		seedMergeJudgment(t, f.st, f.ctx, f.subject, core.Event{Kind: "system_design.consulted", Payload: core.JSONPayload(control)})
		// This judgment belongs to another merge and carries the reader's
		// session and order, which no real judgment does.
		synthetic := legacyMergeJudgmentPayload(f.workspace, f.subject, 1, f.delivery.ID, latestEventID(t, f.st, f.ctx, f.delivery.ID, store.TaskContextDesignAdded), "other-head", f.matchingPaths)
		delete(synthetic, "consultation")
		synthetic["session_id"], synthetic["work_order_id"] = "reader-session", order
		seedMergeJudgment(t, f.st, f.ctx, f.subject, core.Event{Kind: "system_design.merge_judged", Payload: core.JSONPayload(synthetic)})
		readings := func() []core.Event {
			t.Helper()
			var found []core.Event
			for _, event := range f.records(t).events {
				var payload struct {
					DocumentID  string `json:"document_id"`
					Version     int    `json:"version"`
					SessionID   string `json:"session_id"`
					WorkOrderID string `json:"work_order_id"`
				}
				if err := json.Unmarshal(event.Payload, &payload); err != nil {
					t.Fatal(err)
				}
				if event.Kind == "system_design.consulted" && payload.DocumentID == f.subject && payload.Version == 1 && payload.SessionID == "reader-session" && payload.WorkOrderID == order {
					found = append(found, event)
				}
			}
			return found
		}
		if before := readings(); len(before) != 0 {
			t.Fatalf("readings before the read=%+v", before)
		}
		for range 2 {
			if err := f.st.RecordSystemDesignConsulted(f.ctx, f.subject, 1, "reader-session", order); err != nil {
				t.Fatal(err)
			}
			if got := readings(); len(got) != 1 {
				t.Fatalf("work-order readings=%d want 1: %+v", len(got), got)
			}
		}
		recorded := readings()
		// The second task link of this design already exists through the
		// synthetic judgment, so the pass below checks the event itself.
		f.handOff(t, "hand-off", observation, mergeJudgmentOutcome{judged: true}, true)
		if after := readings(); !reflect.DeepEqual(after, recorded) {
			t.Fatalf("readings before=%+v after=%+v", recorded, after)
		}
	})

	for _, invalid := range []struct {
		name  string
		cause func(t *testing.T, f *mergeJudgmentFixture, observation *monitor.Observation)
	}{
		{"missing cause", func(_ *testing.T, _ *mergeJudgmentFixture, observation *monitor.Observation) {
			observation.CausalEventID = 0
		}},
		{"cause of another kind", func(t *testing.T, f *mergeJudgmentFixture, observation *monitor.Observation) {
			observation.CausalEventID = latestEventID(t, f.st, f.ctx, f.delivery.ID, "task.created")
		}},
		{"cause with another head", func(_ *testing.T, _ *mergeJudgmentFixture, observation *monitor.Observation) {
			observation.CommitSHA = "head-of-another-merge"
		}},
	} {
		t.Run("invalid handoff with a "+invalid.name, func(t *testing.T) {
			f := newMergeJudgmentFixture(t, factory)
			f.hold(t, f.subject)
			proposeDesignRevision(t, f.st, f.ctx, f.subject, f.delivery.ID)
			observation := f.merge(t, 1)
			invalid.cause(t, f, &observation)
			drift := mergeJudgmentOutcome{drift: true, noCause: true}
			f.pass(t, "invalid hand-off", observation, map[string]mergeJudgmentOutcome{f.subject: drift, f.heldControl: drift, f.unheldControl: drift})
			f.pass(t, "invalid hand-off retry", observation, nil)
			// The proposals are still unused, so a valid hand-off judges the
			// held designs and records both.
			f.handOff(t, "valid hand-off", f.merge(t, 2), mergeJudgmentOutcome{judged: true, suppressed: true}, true)
		})
	}

	for _, kind := range []monitor.SignalKind{monitor.DirectPush, monitor.ExternalPRMerge, monitor.Revert} {
		t.Run(string(kind)+" outside a hand-off", func(t *testing.T) {
			f := newMergeJudgmentFixture(t, factory)
			f.hold(t, f.subject)
			observation := f.merge(t, 1)
			observation.Kind = kind
			f.pass(t, "outside change", observation, map[string]mergeJudgmentOutcome{f.subject: {drift: true}, f.heldControl: {suppressed: true}, f.unheldControl: {drift: true}})
			f.pass(t, "outside change retry", observation, nil)
			used := f.merge(t, 2)
			used.Kind = kind
			f.pass(t, "outside change with a used proposal", used, map[string]mergeJudgmentOutcome{f.subject: {drift: true}, f.heldControl: {drift: true}, f.unheldControl: {drift: true}})
			unknown := f.merge(t, 3)
			unknown.Kind, unknown.CausalEventID = kind, 0
			drift := mergeJudgmentOutcome{drift: true, noCause: true}
			f.pass(t, "outside change with no cause", unknown, map[string]mergeJudgmentOutcome{f.subject: drift, f.heldControl: drift, f.unheldControl: drift})
			f.pass(t, "outside change with no cause retry", unknown, nil)
			// The same fixture still writes judgments in a hand-off.
			f.handOff(t, "hand-off", f.merge(t, 4), mergeJudgmentOutcome{judged: true}, false)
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
