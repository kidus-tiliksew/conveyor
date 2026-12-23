package workorder

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// These tests hold the transcript upload and report rules that only code
// states: the byte bound, redaction before storage, the forced artifact name,
// and what a failed event does to each call (req-security-boundaries REQ-3).

const (
	fa2ddeSecret = "fa2dde-seeded-app-key-value"
	fa2ddeMarker = "fa2dde harmless marker"
)

var errFa2ddeEvent = errors.New("fa2dde event write failed")

// fa2ddeRecorder delegates every write of an upload or a report, records
// their order, and can fail the event of either.
type fa2ddeRecorder struct {
	store.Backend
	calls     []string
	eventErr  error
	reportErr error
	reports   []store.WorkOrderReport
}

func (r *fa2ddeRecorder) CreateArtifact(ctx context.Context, artifact core.Artifact, content []byte) (core.Artifact, error) {
	r.calls = append(r.calls, "artifact")
	return r.Backend.CreateArtifact(ctx, artifact, content)
}

func (r *fa2ddeRecorder) UpsertTranscript(ctx context.Context, transcript core.Transcript) error {
	r.calls = append(r.calls, "transcript")
	return r.Backend.UpsertTranscript(ctx, transcript)
}

func (r *fa2ddeRecorder) AppendEvent(ctx context.Context, event core.Event) error {
	if event.Kind != "transcript.self_reported" {
		return r.Backend.AppendEvent(ctx, event)
	}
	r.calls = append(r.calls, "event")
	if r.eventErr != nil {
		return r.eventErr
	}
	return r.Backend.AppendEvent(ctx, event)
}

// ReportWorkOrderCommand carries the report and its event together. The event
// has no append call of its own, so this command is the only place where a
// report's event can fail.
func (r *fa2ddeRecorder) ReportWorkOrderCommand(ctx context.Context, lease taskops.TaskLease, report store.WorkOrderReport) (core.WorkOrder, error) {
	r.reports = append(r.reports, report)
	if r.reportErr != nil {
		return core.WorkOrder{}, r.reportErr
	}
	return r.Backend.ReportWorkOrderCommand(ctx, lease, report)
}

// fa2ddeState is everything an upload can write.
type fa2ddeState struct {
	Artifacts  []core.Artifact
	Transcript *core.Transcript
	Events     []core.Event
}

type fa2ddeEnv struct {
	*lateSubmissionFixture
	recorder *fa2ddeRecorder
	service  *Service
	order    core.WorkOrder
}

// newFa2ddeEnv claims a fresh implement order for its owner.
func newFa2ddeEnv(t *testing.T) *fa2ddeEnv {
	t.Helper()
	f := newLateSubmissionFixture(t)
	recorder := &fa2ddeRecorder{Backend: f.st}
	service := f.service(recorder)
	service.RedactionSecrets = progressSecretSource{values: []string{fa2ddeSecret}}
	return &fa2ddeEnv{lateSubmissionFixture: f, recorder: recorder, service: service, order: f.claim(t, "", "owner-token")}
}

func (e *fa2ddeEnv) upload(text string) (core.Artifact, error) {
	return e.service.UploadTranscript(e.opCtx, e.jobID, e.session, text)
}

func (e *fa2ddeEnv) state(t *testing.T) fa2ddeState {
	t.Helper()
	artifacts, err := e.st.ListArtifacts(e.system)
	if err != nil {
		t.Fatal(err)
	}
	events, err := e.st.ListEvents(e.system, e.order.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	state := fa2ddeState{Artifacts: artifacts, Events: events}
	if transcript, err := e.st.GetTranscript(e.system, e.jobID); err == nil {
		state.Transcript = &transcript
	}
	return state
}

// eventsOf returns the task's events of kind.
func (e *fa2ddeEnv) eventsOf(t *testing.T, kind string) []core.Event {
	t.Helper()
	var found []core.Event
	for _, event := range e.state(t).Events {
		if event.Kind == kind {
			found = append(found, event)
		}
	}
	return found
}

// stored reads the bytes and the pointer that an upload left behind, never
// the values that the upload returned.
func (e *fa2ddeEnv) stored(t *testing.T) (core.Artifact, string) {
	t.Helper()
	transcript, err := e.st.GetTranscript(e.system, e.jobID)
	if err != nil {
		t.Fatalf("no stored transcript pointer: %v", err)
	}
	id, ok := strings.CutPrefix(transcript.URI, "artifact://")
	if !ok {
		t.Fatalf("stored transcript pointer = %q, want an artifact pointer", transcript.URI)
	}
	artifact, content, err := e.st.GetArtifact(e.system, id)
	if err != nil {
		t.Fatalf("read stored transcript: %v", err)
	}
	return artifact, string(content)
}

// requireUploaded checks one complete upload: the three writes in order and
// one event that names the artifact.
func (e *fa2ddeEnv) requireUploaded(t *testing.T, artifact core.Artifact, err error) {
	t.Helper()
	if err != nil || artifact.ID == "" {
		t.Fatalf("valid upload: artifact=%q err=%v, want a stored artifact", artifact.ID, err)
	}
	if want := []string{"artifact", "transcript", "event"}; !reflect.DeepEqual(e.recorder.calls, want) {
		t.Fatalf("upload writes = %v, want %v", e.recorder.calls, want)
	}
	events := e.eventsOf(t, "transcript.self_reported")
	if len(events) != 1 {
		t.Fatalf("transcript.self_reported events = %d, want 1", len(events))
	}
	fa2ddeRequirePayload(t, events[0], map[string]any{"artifact_id": artifact.ID, "self_reported": true})
	if stored, _ := e.stored(t); stored.ID != artifact.ID || events[0].JobID != e.jobID {
		t.Fatalf("stored artifact=%q event job=%q, want %q and %q", stored.ID, events[0].JobID, artifact.ID, e.jobID)
	}
}

func fa2ddeRequirePayload(t *testing.T, event core.Event, want map[string]any) {
	t.Helper()
	var got, expected map[string]any
	if err := json.Unmarshal(event.Payload, &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(core.JSONPayload(want), &expected); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, expected) {
		t.Fatalf("%s payload = %v, want %v", event.Kind, got, expected)
	}
}

func TestFa2ddeTranscript(t *testing.T) {
	const bound = 4 << 20
	if MaxTranscriptBytes != bound {
		t.Fatalf("MaxTranscriptBytes = %d, want %d", MaxTranscriptBytes, bound)
	}
	line := "one plain transcript line\n"
	exact := strings.Repeat(line, bound/len(line)+1)[:bound]

	t.Run("exact", func(t *testing.T) {
		e := newFa2ddeEnv(t)
		artifact, err := e.upload(exact)
		if err != nil {
			t.Fatalf("4 MiB not stored intact: err=%v", err)
		}
		stored, content := e.stored(t)
		if content != exact || stored.SizeBytes != bound {
			t.Fatalf("4 MiB not stored intact: %d bytes with size %d, want %d", len(content), stored.SizeBytes, bound)
		}
		e.requireUploaded(t, artifact, err)
	})

	t.Run("over", func(t *testing.T) {
		e := newFa2ddeEnv(t)
		before := e.state(t)
		artifact, err := e.upload(exact + "x")
		if after := e.state(t); err == nil || !reflect.DeepEqual(artifact, core.Artifact{}) || len(e.recorder.calls) != 0 || !reflect.DeepEqual(before, after) {
			t.Fatalf("oversize accepted or wrote data: err=%v artifact=%q writes=%v state changed=%t, want a refusal and no write",
				err, artifact.ID, e.recorder.calls, !reflect.DeepEqual(before, after))
		}
		if want := fmt.Sprintf("transcript exceeds %d bytes", bound); err.Error() != want {
			t.Fatalf("oversize refusal = %q, want %q", err, want)
		}
		artifact, err = e.upload("a short transcript")
		e.requireUploaded(t, artifact, err)
	})

	t.Run("redact", func(t *testing.T) {
		e := newFa2ddeEnv(t)
		artifact, err := e.upload(fa2ddeMarker + " before " + fa2ddeSecret + " after")
		e.requireUploaded(t, artifact, err)
		_, content := e.stored(t)
		if hasMarker, hasSecret := strings.Contains(content, fa2ddeMarker), strings.Contains(content, fa2ddeSecret); !hasMarker || hasSecret {
			t.Fatalf("stored marker missing or secret present: marker=%t secret=%t, want true and false", hasMarker, hasSecret)
		}
		transcript, err := e.st.GetTranscript(e.system, e.jobID)
		if err != nil || transcript.RedactionStats.Total() != 1 {
			t.Fatalf("stored redaction count = %d err=%v, want 1", transcript.RedactionStats.Total(), err)
		}
	})

	// The service takes no file name, so the hostile name can only sit in the
	// transcript text. The agent tool's extra argument is
	// TestFa2ddeUploadName in internal/httpapi.
	t.Run("name", func(t *testing.T) {
		e := newFa2ddeEnv(t)
		text := "filename: ../../etc/passwd\nContent-Disposition: attachment; filename=\"evil.sh\"\n"
		artifact, err := e.upload(text)
		e.requireUploaded(t, artifact, err)
		stored, content := e.stored(t)
		if want := e.jobID + "-self-reported-transcript.txt"; stored.Name != want || artifact.Name != want {
			t.Fatalf("wrong stored transcript name: stored=%q returned=%q, want %q", stored.Name, artifact.Name, want)
		}
		if content != text {
			t.Fatalf("stored text = %q, want the uploaded text", content)
		}
	})

	t.Run("event", func(t *testing.T) {
		e := newFa2ddeEnv(t)
		e.recorder.eventErr = errFa2ddeEvent
		artifact, err := e.upload(fa2ddeMarker)
		if err != nil || artifact.ID == "" {
			t.Fatalf("event failure hid committed artifact: artifact=%q err=%v, want the artifact and no error", artifact.ID, err)
		}
		e.requireCommittedWithoutEvent(t, artifact.ID)
		e.requireCleanRetry(t)
	})

	t.Run("lost", func(t *testing.T) {
		e := newFa2ddeEnv(t)
		e.recorder.eventErr = fmt.Errorf("append event: %w", store.ErrWorkOrderClaimUnauthorized)
		artifact, err := e.upload(fa2ddeMarker)
		if !errors.Is(err, store.ErrWorkOrderClaimUnauthorized) || !reflect.DeepEqual(artifact, core.Artifact{}) {
			t.Fatalf("lost claim did not fail with empty result: artifact=%q err=%v, want no artifact and %v", artifact.ID, err, store.ErrWorkOrderClaimUnauthorized)
		}
		e.requireCommittedWithoutEvent(t, "")
		e.requireCleanRetry(t)
	})
}

// requireCommittedWithoutEvent checks what a failed event leaves: the bytes
// and the pointer, and no event. A nonempty id names the returned artifact.
func (e *fa2ddeEnv) requireCommittedWithoutEvent(t *testing.T, id string) {
	t.Helper()
	if want := []string{"artifact", "transcript", "event"}; !reflect.DeepEqual(e.recorder.calls, want) {
		t.Fatalf("upload writes = %v, want %v", e.recorder.calls, want)
	}
	stored, content := e.stored(t)
	if content != fa2ddeMarker || (id != "" && stored.ID != id) {
		t.Fatalf("committed artifact=%q with %d bytes, want %q with %d bytes", stored.ID, len(content), id, len(fa2ddeMarker))
	}
	if events := e.eventsOf(t, "transcript.self_reported"); len(events) != 0 {
		t.Fatalf("a failed event landed %d times, want 0", len(events))
	}
}

// requireCleanRetry repeats the upload with a working event.
func (e *fa2ddeEnv) requireCleanRetry(t *testing.T) {
	t.Helper()
	committed, _ := e.stored(t)
	e.recorder.eventErr, e.recorder.calls = nil, nil
	artifact, err := e.upload(fa2ddeMarker)
	e.requireUploaded(t, artifact, err)
	if artifact.ID != committed.ID {
		t.Fatalf("retried artifact = %q, want the committed %q", artifact.ID, committed.ID)
	}
}

// A report and its event are one store command, and the event has no append
// call of its own. Each case therefore fails that one command, and proves
// that the service returns the failure instead of an accepted report.
func TestFa2ddeReports(t *testing.T) {
	cost := 0.25
	for _, tc := range []struct {
		name, kind string
		payload    map[string]any
		send       func(*fa2ddeEnv) (core.WorkOrder, error)
		landed     func(core.WorkOrder) bool
	}{
		{"progress", "work_order.progress_reported", map[string]any{"message": "halfway there"},
			func(e *fa2ddeEnv) (core.WorkOrder, error) {
				return e.service.Progress(e.opCtx, e.jobID, e.session, "halfway there")
			},
			func(order core.WorkOrder) bool { return order.Progress == "halfway there" }},
		{"usage", "work_order.usage_reported", map[string]any{"tokens_in": 120, "tokens_out": 30, "cost_usd": cost, "resolved_model": "model-x", "rate_limit": nil, "self_reported": true},
			func(e *fa2ddeEnv) (core.WorkOrder, error) {
				return e.service.ReportUsage(e.opCtx, e.jobID, e.session, UsageReport{TokensIn: 120, TokensOut: 30, CostUSD: &cost, Model: "model-x"})
			},
			func(order core.WorkOrder) bool {
				return order.UsageReported && order.TokensIn == 120 && order.TokensOut == 30 && order.CostUSD == cost && order.ResolvedModel == "model-x"
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newFa2ddeEnv(t)
			tc.payload["work_order_id"] = e.jobID
			order := func() core.WorkOrder {
				t.Helper()
				order, err := e.st.GetWorkOrder(e.system, e.jobID)
				if err != nil {
					t.Fatal(err)
				}
				return order
			}
			beforeOrder, before := order(), e.state(t)
			e.recorder.reportErr = errFa2ddeEvent
			result, err := tc.send(e)
			if !errors.Is(err, errFa2ddeEvent) || !reflect.DeepEqual(result, core.WorkOrder{}) {
				t.Fatalf("%s swallowed event error: order=%q err=%v, want no order and %v", tc.name, result.ID, err, errFa2ddeEvent)
			}
			if len(e.recorder.reports) != 1 || e.recorder.reports[0].Event.Kind != tc.kind {
				t.Fatalf("%s failed commands = %+v, want one that carries %s", tc.name, e.recorder.reports, tc.kind)
			}
			fa2ddeRequirePayload(t, e.recorder.reports[0].Event, tc.payload)
			if !reflect.DeepEqual(order(), beforeOrder) || !reflect.DeepEqual(e.state(t), before) {
				t.Fatalf("a failed %s report changed the store", tc.name)
			}

			e.recorder.reportErr = nil
			result, err = tc.send(e)
			if err != nil || !tc.landed(result) || !tc.landed(order()) {
				t.Fatalf("%s after the failure: err=%v returned=%t stored=%t, want an accepted report", tc.name, err, tc.landed(result), tc.landed(order()))
			}
			events := e.eventsOf(t, tc.kind)
			if len(events) != 1 {
				t.Fatalf("%s events = %d, want 1", tc.kind, len(events))
			}
			fa2ddeRequirePayload(t, events[0], tc.payload)
		})
	}
}
