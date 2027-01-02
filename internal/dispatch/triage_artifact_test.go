package dispatch

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/inprocess"
	"github.com/kidus-tiliksew/conveyor/internal/pack"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// artifactReadCountingStore records body reads so a test can prove that an
// omitted artifact was never fetched.
type artifactReadCountingStore struct {
	store.Store
	mu    sync.Mutex
	reads map[string]int
}

func (s *artifactReadCountingStore) GetArtifact(ctx context.Context, id string) (core.Artifact, []byte, error) {
	s.mu.Lock()
	s.reads[id]++
	s.mu.Unlock()
	return s.Store.GetArtifact(ctx, id)
}

func (s *artifactReadCountingStore) readCount(id string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reads[id]
}

type unsupportedArtifactFixture struct {
	d       *Dispatcher
	st      *artifactReadCountingStore
	ctx     context.Context
	agent   *capturingInputAgent
	sibling core.Task
}

func newUnsupportedArtifactFixture(t *testing.T) *unsupportedArtifactFixture {
	t.Helper()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := &artifactReadCountingStore{Store: store.NewMemory(), reads: map[string]int{}}
	sibling := core.Task{ID: "adjacent-sibling", Workspace: "demo", Repo: "api", State: core.TaskQueued, CreatedAt: time.Now()}
	if err := st.CreateTask(ctx, sibling); err != nil {
		t.Fatal(err)
	}
	agent := &capturingInputAgent{}
	cfg := &config.Config{Workspace: "demo", MaxBounces: 2, Routing: config.Routing{Triage: config.TriageRoute{Model: "gpt", Timeout: time.Minute}}}
	d := New(st, cfg, agent)
	var err error
	d.Pack, err = pack.Load("../../pack")
	if err != nil {
		t.Fatal(err)
	}
	return &unsupportedArtifactFixture{d: d, st: st, ctx: ctx, agent: agent, sibling: sibling}
}

// task creates a triage task whose lineage reaches the sibling's artifacts
// through a dependency edge.
func (f *unsupportedArtifactFixture) task(t *testing.T, id, body string) core.Task {
	t.Helper()
	task := core.Task{ID: id, Workspace: "demo", Repo: "api", Title: "Adjacent artifact", Body: body, PolicyVersion: 1, State: core.TaskQueued, NextStage: core.StageTriage, CreatedAt: time.Now()}
	if err := f.st.CreateTask(f.ctx, task); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.AddTaskDependency(f.ctx, store.DependencyAdditionRequest{TaskID: task.ID, DependsOnTaskID: f.sibling.ID, Reason: "context", RequestID: id + "-dependency"}); err != nil {
		t.Fatal(err)
	}
	return task
}

func (f *unsupportedArtifactFixture) artifact(t *testing.T, owner, name, contentType string, content []byte) core.Artifact {
	t.Helper()
	artifact, err := f.st.CreateArtifact(f.ctx, core.Artifact{Name: name, ContentType: contentType, TaskID: owner, Role: core.ArtifactRoleTaskContext}, content)
	if err != nil {
		t.Fatal(err)
	}
	return artifact
}

func unsupportedOmissionNote(artifact core.Artifact) string {
	return fmt.Sprintf("Context artifact body omitted as unsupported model input: %q (%q, %d bytes, id %s) from task %s; this attachment kind is not supported model input; the body is unread;", artifact.Name, artifact.ContentType, artifact.SizeBytes, artifact.ID, artifact.TaskID)
}

func attachmentByID(attachments []inprocess.Attachment, id string) (inprocess.Attachment, bool) {
	for _, attachment := range attachments {
		if attachment.ID == id {
			return attachment, true
		}
	}
	return inprocess.Attachment{}, false
}

func deliveryByID(freshness core.ContextFreshness, id string) (core.ContextDelivery, bool) {
	for _, delivery := range freshness.Deliveries {
		if delivery.ArtifactID == id {
			return delivery, true
		}
	}
	return core.ContextDelivery{}, false
}

func TestTriageOmitsUnsupportedAdjacentArtifact(t *testing.T) {
	f := newUnsupportedArtifactFixture(t)
	task := f.task(t, "adjacent-omit", "Exact task intent.")
	gzip := f.artifact(t, f.sibling.ID, "attempt.manifest.json.gz", "application/gzip", []byte("\x1f\x8b\x08\x00compressed manifest"))
	notes := []byte("Supported adjacent evidence.")
	text := f.artifact(t, f.sibling.ID, "notes.txt", "text/plain", notes)

	input, err := f.d.buildStageInput(f.ctx, f.d.Cfg, core.StageTriage, task)
	if err != nil {
		t.Fatalf("buildStageInput error = %v, want adjacent unsupported artifact omitted", err)
	}
	if _, ok := attachmentByID(input.Attachments, gzip.ID); ok {
		t.Fatal("unsupported adjacent artifact was attached")
	}
	if got := f.st.readCount(gzip.ID); got != 0 {
		t.Fatalf("unsupported adjacent artifact body reads = %d, want 0", got)
	}
	supported, ok := attachmentByID(input.Attachments, text.ID)
	if !ok || string(supported.Content) != string(notes) || supported.Kind != inprocess.AttachmentDocument {
		t.Fatalf("supported adjacent attachment = %+v present=%t", supported, ok)
	}
	note := unsupportedOmissionNote(gzip)
	if strings.Count(input.Prompt, note) != 1 {
		t.Fatalf("prompt carries %d copies of omission note %q", strings.Count(input.Prompt, note), note)
	}
	if !strings.Contains(input.Prompt, "Exact task intent.") {
		t.Fatal("task intent missing from prompt")
	}
	omitted, ok := deliveryByID(input.ContextFreshness, gzip.ID)
	if !ok || !omitted.Omitted || omitted.Fetched || omitted.State == "fetched" {
		t.Fatalf("unsupported artifact delivery = %+v present=%t, want omitted and not fetched", omitted, ok)
	}
	if delivered, ok := deliveryByID(input.ContextFreshness, text.ID); !ok || delivered.Omitted {
		t.Fatalf("supported artifact delivery = %+v present=%t, want not omitted", delivered, ok)
	}
	if input.ContextFreshness.ObservationRevision != core.ContextDigest(input.ContextFreshness.Deliveries) {
		t.Fatal("observation revision does not match the prepared deliveries")
	}

	// The provider-input observation reads the prepared input through the
	// memory store's in-process observation boundary.
	observeCtx := store.WithActor(store.WithWorkspace(t.Context(), "demo"), store.Actor{ID: "dispatcher", Role: core.ActorSystem})
	job := core.Job{ID: task.ID + "-triage-observe", TaskID: task.ID, State: core.JobRunning, Stage: core.StageTriage, Runner: "in-process", StartedAt: time.Now()}
	if err = f.st.Store.CreateJob(observeCtx, job); err != nil {
		t.Fatal(err)
	}
	observed := (&Dispatcher{Store: f.st.Store}).observeInProcessInput(observeCtx, task, job, input)
	if !observed.ObservationRecorded {
		t.Fatalf("provider-input observation not recorded: %+v", observed)
	}
	if delivery, ok := deliveryByID(observed, gzip.ID); !ok || !delivery.Omitted || delivery.Fetched {
		t.Fatalf("observed unsupported delivery = %+v present=%t, want omitted", delivery, ok)
	}
	if delivery, ok := deliveryByID(observed, text.ID); !ok || !delivery.Fetched {
		t.Fatalf("observed supported delivery = %+v present=%t, want fetched", delivery, ok)
	}
	events, err := f.st.ListEvents(f.ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	outcomes := map[string]string{}
	for _, event := range events {
		if event.Kind != "context.artifact_fetch_observed" {
			continue
		}
		var observation core.ContextObservation
		if json.Unmarshal(event.Payload, &observation) != nil {
			t.Fatalf("invalid observation payload: %s", event.Payload)
		}
		outcomes[observation.ArtifactID] = observation.Outcome
	}
	if outcomes[gzip.ID] != "omitted" || outcomes[text.ID] != "fetched" {
		t.Fatalf("provider-input observations = %v, want gzip omitted and text fetched", outcomes)
	}

	if err = f.d.DispatchNow(f.ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	if f.agent.calls != 1 {
		t.Fatalf("agent calls = %d, want 1", f.agent.calls)
	}
	if _, ok := attachmentByID(f.agent.input.Attachments, gzip.ID); ok {
		t.Fatal("provider input carries the unsupported adjacent artifact")
	}
	if _, ok := attachmentByID(f.agent.input.Attachments, text.ID); !ok {
		t.Fatal("provider input lost the supported adjacent artifact")
	}
	if !strings.Contains(f.agent.input.Prompt, note) {
		t.Fatal("provider prompt lost the omission note")
	}
	if got := f.st.readCount(gzip.ID); got != 0 {
		t.Fatalf("unsupported adjacent artifact body reads after dispatch = %d, want 0", got)
	}
	if events, err = f.st.ListEvents(f.ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Kind == "artifact.context_failed" || event.Kind == "dispatch.failed" {
			t.Fatalf("unexpected %s event: %s", event.Kind, event.Payload)
		}
	}
}

func TestTriageTaskLocalUnsupportedArtifactStillFails(t *testing.T) {
	f := newUnsupportedArtifactFixture(t)
	task := f.task(t, "local-unsupported", "Exact task intent.")
	f.artifact(t, task.ID, "attempt.manifest.json.gz", "application/gzip", []byte("\x1f\x8b\x08\x00compressed manifest"))

	if _, err := f.d.buildStageInput(f.ctx, f.d.Cfg, core.StageTriage, task); err == nil || !strings.Contains(err.Error(), "unsupported context artifact") {
		t.Fatalf("buildStageInput error = %v, want unsupported context artifact", err)
	}
	if err := f.d.DispatchNow(f.ctx, task.ID); err == nil || !strings.Contains(err.Error(), "unsupported context artifact") || f.agent.calls != 0 {
		t.Fatalf("DispatchNow error = %v calls = %d, want failure before model execution", err, f.agent.calls)
	}
}

func TestNonTriageStageAdjacentUnsupportedArtifactStillFails(t *testing.T) {
	f := newUnsupportedArtifactFixture(t)
	task := f.task(t, "spec-unsupported", "Exact task intent.")
	f.artifact(t, f.sibling.ID, "attempt.manifest.json.gz", "application/gzip", []byte("\x1f\x8b\x08\x00compressed manifest"))

	if _, err := f.d.buildStageInput(f.ctx, f.d.Cfg, core.StageSpec, task); err == nil || !strings.Contains(err.Error(), "unsupported context artifact") {
		t.Fatalf("spec buildStageInput error = %v, want unsupported context artifact", err)
	}
}

// The unsupported-artifact note is prompt text, so it is charged to the
// text/history allowance and can evict an admitted optional body; the byte
// limits themselves stay unchanged (component-triage).
func TestTriageUnsupportedOmissionNoteCountsTowardTextBudget(t *testing.T) {
	evidence := []byte(strings.Repeat("adjacent evidence ", 4<<10))
	// Each probe uses a fresh store, so inputs differ only by the task body.
	build := func(body string) (inprocess.Input, core.Artifact, core.Artifact) {
		t.Helper()
		f := newUnsupportedArtifactFixture(t)
		gzip := f.artifact(t, f.sibling.ID, "attempt.manifest.json.gz", "application/gzip", []byte("\x1f\x8b\x08\x00compressed manifest"))
		text := f.artifact(t, f.sibling.ID, "evidence.txt", "text/plain", evidence)
		input, err := f.d.buildStageInput(f.ctx, f.d.Cfg, core.StageTriage, f.task(t, "budget-probe", body))
		if err != nil {
			t.Fatalf("buildStageInput error = %v", err)
		}
		return input, gzip, text
	}
	short, gzip, text := build("x")
	long, _, _ := build("x" + strings.Repeat("y", 1000))
	note := unsupportedOmissionNote(gzip)
	for _, probe := range []inprocess.Input{short, long} {
		if _, ok := attachmentByID(probe.Attachments, text.ID); !ok || !strings.Contains(probe.Prompt, note) {
			t.Fatal("probe did not admit the supported body beside the note")
		}
	}
	base := measureTriageInput(short).TextBytes
	// Lineage timestamps in the prompt render with RFC 3339 nanoseconds, whose
	// trailing zeros are trimmed, so two fresh fixtures can differ by a few
	// bytes besides the body. Rounding keeps that jitter out of the per-byte
	// cost; the straddle below has half a note of margin.
	perByte := (measureTriageInput(long).TextBytes - base + 500) / 1000
	if perByte < 1 {
		t.Fatalf("text bytes per body byte = %d", perByte)
	}
	// Overshoot by half the note: the padded input fits without the note and
	// exceeds the allowance with it.
	pad := (maxTriageInitialBytes - base + len(note)/2 + perByte - 1) / perByte
	unbounded := base + pad*perByte
	if unbounded <= maxTriageInitialBytes || unbounded-len(note) > maxTriageInitialBytes {
		t.Fatalf("fixture text bytes = %d with a %d-byte note do not straddle the %d-byte limit", unbounded, len(note), maxTriageInitialBytes)
	}
	got, _, _ := build("x" + strings.Repeat("z", pad))
	if _, ok := attachmentByID(got.Attachments, text.ID); ok {
		t.Fatal("supported body still attached although the omission note exhausted the text allowance")
	}
	if !strings.Contains(got.Prompt, note) {
		t.Fatal("unsupported omission note missing after eviction")
	}
	if !strings.Contains(got.Prompt, fmt.Sprintf("Context artifact body omitted by triage byte budget: %q (%q, %d bytes, id %s)", text.Name, text.ContentType, len(evidence), text.ID)) {
		t.Fatal("evicted supported body has no budget omission note")
	}
	if measured := measureTriageInput(got).TextBytes; measured > maxTriageInitialBytes {
		t.Fatalf("bounded input text bytes = %d exceed %d", measured, maxTriageInitialBytes)
	}
}

// emptyBodyNote is the prompt note for a document or audio artifact whose body
// has no bytes (component-triage).
func emptyBodyNote(artifact core.Artifact) string {
	return fmt.Sprintf("Context artifact body omitted: %q (%q, 0 bytes, id %s) from task %s. The body is empty. %s", artifact.Name, artifact.ContentType, artifact.ID, artifact.TaskID, artifactUntrustedNote(artifact))
}

// recordedProviderRequest is one request the recording provider received,
// recorded before the stub replied.
type recordedProviderRequest struct {
	path   string
	prompt string
	files  []recordedInputFile
}

type recordedInputFile struct {
	filename string
	fileData string
}

// recordingProvider serves the Responses and transcription paths. It answers an
// empty data URL with the HTTP 400 the provider reported in the failed triage
// job and any other Responses request with a proceed verdict.
type recordingProvider struct {
	t        *testing.T
	mu       sync.Mutex
	requests []recordedProviderRequest
}

func (p *recordingProvider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	recorded := recordedProviderRequest{path: r.URL.Path}
	if r.URL.Path == "/audio/transcriptions" {
		p.record(recorded)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"Invalid file: empty audio upload","code":400}}`)
		return
	}
	var request struct {
		Input []json.RawMessage `json:"input"`
	}
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil || len(request.Input) == 0 {
		p.t.Errorf("decode provider request: %v", err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	var user struct {
		Content []struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			Filename string `json:"filename"`
			FileData string `json:"file_data"`
		} `json:"content"`
	}
	if err := json.Unmarshal(request.Input[0], &user); err != nil {
		p.t.Errorf("decode provider user message: %v", err)
	}
	emptyDataURL := false
	for _, content := range user.Content {
		switch content.Type {
		case "input_text":
			recorded.prompt += content.Text
		case "input_file":
			recorded.files = append(recorded.files, recordedInputFile{filename: content.Filename, fileData: content.FileData})
			if strings.HasSuffix(content.FileData, ";base64,") {
				emptyDataURL = true
			}
		}
	}
	p.record(recorded)
	if emptyDataURL {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"Invalid base64 data URL: missing mime type or base64 content","code":400}}`)
		return
	}
	output := "```conveyor:triage\n{\"class\":\"bug\",\"route\":\"proceed\",\"summary\":\"Ready.\"}\n```"
	_ = json.NewEncoder(w).Encode(map[string]any{"output": []any{map[string]any{"type": "message", "content": []any{map[string]any{"type": "output_text", "text": output}}}}})
}

func (p *recordingProvider) record(request recordedProviderRequest) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.requests = append(p.requests, request)
}

func (p *recordingProvider) snapshot() []recordedProviderRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]recordedProviderRequest(nil), p.requests...)
}

// useRecordingProvider replaces the fixture's dispatcher with one that runs
// the real OpenAI client against a recording HTTP provider. It uses the
// memory store directly, because the read-counting wrapper hides the
// observation boundary that persists provider-input observations.
func (f *unsupportedArtifactFixture) useRecordingProvider(t *testing.T) *recordingProvider {
	t.Helper()
	provider := &recordingProvider{t: t}
	server := httptest.NewServer(provider)
	t.Cleanup(server.Close)
	d := New(f.st.Store, f.d.Cfg, &inprocess.OpenAI{APIKey: "test", BaseURL: server.URL, Client: server.Client(), RetryDelay: time.Millisecond})
	d.Pack = f.d.Pack
	f.d = d
	return provider
}

// requireTriageProceeded checks that the triage job finished and recorded a
// proceed verdict.
func requireTriageProceeded(t *testing.T, f *unsupportedArtifactFixture, task core.Task) {
	t.Helper()
	jobs, err := f.st.ListJobs(f.ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	triageJobs := 0
	for _, job := range jobs {
		if job.Stage != core.StageTriage {
			continue
		}
		triageJobs++
		if job.State != core.JobDone {
			t.Errorf("triage job %s state = %s, want %s", job.ID, job.State, core.JobDone)
		}
	}
	if triageJobs != 1 {
		t.Errorf("triage jobs = %d, want 1", triageJobs)
	}
	events, err := f.st.ListEvents(f.ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	proceeded := false
	for _, event := range events {
		if event.Kind == "triage.completed" && strings.Contains(string(event.Payload), `"route":"proceed"`) {
			proceeded = true
		}
	}
	if !proceeded {
		t.Error("no triage.completed event with a proceed verdict")
	}
}

// observedOutcomes reads the persisted provider-input observation of each
// artifact.
func observedOutcomes(t *testing.T, f *unsupportedArtifactFixture, task core.Task) map[string]string {
	t.Helper()
	events, err := f.st.ListEvents(f.ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	outcomes := map[string]string{}
	for _, event := range events {
		if event.Kind != "context.artifact_fetch_observed" {
			continue
		}
		var observation core.ContextObservation
		if json.Unmarshal(event.Payload, &observation) != nil {
			t.Fatalf("invalid observation payload: %s", event.Payload)
		}
		outcomes[observation.ArtifactID] = observation.Outcome
	}
	return outcomes
}

// A document body with no bytes never reaches the provider as an empty data
// URL, whether it comes from another task through lineage or from the task
// itself. The stage keeps its other input and triage completes
// (component-triage invariants 4, 16, and 17).
func TestTriageOmitsEmptyDocument(t *testing.T) {
	for _, tc := range []struct {
		name     string
		ownEmpty bool
	}{
		{"adjacent empty document", false},
		{"task-owned empty document", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newUnsupportedArtifactFixture(t)
			provider := f.useRecordingProvider(t)
			task := f.task(t, "empty-document", "Exact task intent.")
			emptyOwner := f.sibling.ID
			if tc.ownEmpty {
				emptyOwner = task.ID
			}
			empty := f.artifact(t, emptyOwner, "fmt-check.log.txt", "text/plain", nil)
			// One space is the smallest body with bytes; it keeps today's path.
			space := []byte(" ")
			kept := f.artifact(t, f.sibling.ID, "notes.txt", "text/plain", space)
			note := emptyBodyNote(empty)

			input, err := f.d.buildStageInput(f.ctx, f.d.Cfg, core.StageTriage, task)
			if err != nil {
				t.Fatalf("buildStageInput error = %v, want the empty body omitted", err)
			}
			if _, ok := attachmentByID(input.Attachments, empty.ID); ok {
				t.Error("prepared input attaches the empty document")
			}
			if got := strings.Count(input.Prompt, note); got != 1 {
				t.Errorf("prepared prompt carries %d copies of note %q, want 1", got, note)
			}
			if delivery, ok := deliveryByID(input.ContextFreshness, empty.ID); !ok || !delivery.Omitted || delivery.Fetched {
				t.Errorf("prepared empty delivery = %+v present=%t, want omitted and not fetched", delivery, ok)
			}
			if input.ContextFreshness.ObservationRevision != core.ContextDigest(input.ContextFreshness.Deliveries) {
				t.Error("observation revision does not match the prepared deliveries")
			}

			if err = f.d.DispatchNow(f.ctx, task.ID); err != nil {
				t.Errorf("DispatchNow error = %v", err)
			}
			requests := provider.snapshot()
			if len(requests) == 0 {
				t.Fatal("provider received no request")
			}
			first := requests[0]
			if len(first.files) != 1 {
				t.Errorf("provider request input_file count = %d, want 1", len(first.files))
			} else {
				want := "data:text/plain;base64," + base64.StdEncoding.EncodeToString(space)
				if first.files[0].filename != kept.Name || first.files[0].fileData != want {
					t.Errorf("provider input_file = %+v, want %s with %q", first.files[0], kept.Name, want)
				}
			}
			if got := strings.Count(first.prompt, note); got != 1 {
				t.Errorf("provider prompt carries %d copies of note %q, want 1", got, note)
			}
			outcomes := observedOutcomes(t, f, task)
			if outcomes[empty.ID] != "omitted" {
				t.Errorf("persisted empty delivery outcome = %q, want omitted", outcomes[empty.ID])
			}
			if outcomes[kept.ID] != "fetched" {
				t.Errorf("persisted kept delivery outcome = %q, want fetched", outcomes[kept.ID])
			}
			requireTriageProceeded(t, f, task)
		})
	}
}

// An audio body with no bytes gets no transcription call in triage or in any
// other stage that builds stage input, and it leaves the same note and omitted
// delivery. Empty bodies share one digest, so this fixture holds no empty
// document (component-triage invariants 4, 16, and 17).
func TestStageInputOmitsEmptyAudio(t *testing.T) {
	for _, tc := range []struct {
		name     string
		ownEmpty bool
	}{
		{"adjacent empty audio", false},
		{"task-owned empty audio", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newUnsupportedArtifactFixture(t)
			provider := f.useRecordingProvider(t)
			task := f.task(t, "empty-audio", "Exact task intent.")
			emptyOwner := f.sibling.ID
			if tc.ownEmpty {
				emptyOwner = task.ID
			}
			empty := f.artifact(t, emptyOwner, "voice.wav", "audio/wav", nil)
			note := emptyBodyNote(empty)

			plan, err := f.d.buildStageInput(f.ctx, f.d.Cfg, core.StageSpec, task)
			if err != nil {
				t.Errorf("plan-stage buildStageInput error = %v, want the empty body omitted", err)
			} else {
				if _, ok := attachmentByID(plan.Attachments, empty.ID); ok {
					t.Error("plan-stage input attaches the empty audio")
				}
				if got := strings.Count(plan.Prompt, note); got != 1 {
					t.Errorf("plan-stage prompt carries %d copies of note %q, want 1", got, note)
				}
				if delivery, ok := deliveryByID(plan.ContextFreshness, empty.ID); !ok || !delivery.Omitted || delivery.Fetched {
					t.Errorf("plan-stage empty delivery = %+v present=%t, want omitted and not fetched", delivery, ok)
				}
			}

			if err = f.d.DispatchNow(f.ctx, task.ID); err != nil {
				t.Errorf("DispatchNow error = %v", err)
			}
			transcriptions, responses := 0, 0
			for _, request := range provider.snapshot() {
				if request.path == "/audio/transcriptions" {
					transcriptions++
					continue
				}
				responses++
				if got := strings.Count(request.prompt, note); responses == 1 && got != 1 {
					t.Errorf("triage provider prompt carries %d copies of note %q, want 1", got, note)
				}
			}
			if transcriptions != 0 {
				t.Errorf("transcription requests = %d, want 0", transcriptions)
			}
			if responses == 0 {
				t.Error("triage made no Responses request")
			}
			if outcomes := observedOutcomes(t, f, task); outcomes[empty.ID] != "omitted" {
				t.Errorf("persisted empty delivery outcome = %q, want omitted", outcomes[empty.ID])
			}
			requireTriageProceeded(t, f, task)
		})
	}
}

// restrictedLineageStore adds artifact rows to every lineage listing that
// ordinary uploads cannot create, so a test can prove the dispatcher's own
// role filter keeps them out of model input. Their bodies are served to any
// reader, so a leak would carry real text rather than fail on a missing body.
type restrictedLineageStore struct {
	*artifactReadCountingStore
	rows     map[string][]core.Artifact
	bodies   map[string][]byte
	listings int
}

func (s *restrictedLineageStore) ListArtifactsForLineage(ctx context.Context, nodes []core.LineageNode) ([]core.Artifact, error) {
	out, err := s.artifactReadCountingStore.ListArtifactsForLineage(ctx, nodes)
	if err != nil {
		return nil, err
	}
	for _, node := range nodes {
		if node.Type == core.LineageTask && len(s.rows[node.ID]) > 0 {
			out = append(out, s.rows[node.ID]...)
			s.mu.Lock()
			s.listings++
			s.mu.Unlock()
		}
	}
	return out, nil
}

func (s *restrictedLineageStore) GetArtifact(ctx context.Context, id string) (core.Artifact, []byte, error) {
	body, ok := s.bodies[id]
	if !ok {
		return s.artifactReadCountingStore.GetArtifact(ctx, id)
	}
	s.mu.Lock()
	s.reads[id]++
	s.mu.Unlock()
	for _, rows := range s.rows {
		for _, row := range rows {
			if row.ID == id {
				return row, body, nil
			}
		}
	}
	return core.Artifact{}, nil, fmt.Errorf("restricted fixture %s has no row", id)
}

func (s *restrictedLineageStore) add(owner, name string, role core.ArtifactRole) core.Artifact {
	body := []byte(fmt.Sprintf("body of %s for %s only", name, owner))
	sum := sha256.Sum256(body)
	row := core.Artifact{ID: hex.EncodeToString(sum[:]), Workspace: "demo", Name: name, ContentType: "text/plain", SizeBytes: int64(len(body)), Role: role, TaskID: owner, CreatedAt: time.Now().UTC()}
	s.rows[owner] = append(s.rows[owner], row)
	s.bodies[row.ID] = body
	return row
}

// Only task-context files may become server model input. Audit, generated
// output, and both kinds of verification evidence stay out of the prompt and
// the attachments, from the task itself and from an adjacent task, and their
// bodies are never read.
func TestModelInputCarriesOnlyTaskContextArtifacts(t *testing.T) {
	base := newUnsupportedArtifactFixture(t)
	st := &restrictedLineageStore{artifactReadCountingStore: base.st, rows: map[string][]core.Artifact{}, bodies: map[string][]byte{}}
	agent := &capturingInputAgent{}
	d := New(st, base.d.Cfg, agent)
	d.Pack = base.d.Pack
	f := &unsupportedArtifactFixture{d: d, st: base.st, ctx: base.ctx, agent: agent, sibling: base.sibling}
	task := f.task(t, "role-filter", "Exact task intent.")

	localBody := []byte("uploaded task context for the local task")
	local := f.artifact(t, task.ID, "local-context.txt", "text/plain", localBody)
	// A task-context row served by the same wrapper is the positive control:
	// it proves the wrapper's rows reach lineage selection and the reader.
	served := st.add(f.sibling.ID, "adjacent-context.txt", core.ArtifactRoleTaskContext)
	allowed := map[string][]byte{local.ID: localBody, served.ID: st.bodies[served.ID]}
	var excluded []core.Artifact
	for _, owner := range []struct{ id, label string }{{task.ID, "local"}, {f.sibling.ID, "adjacent"}} {
		for _, role := range []core.ArtifactRole{core.ArtifactRoleGeneratedAudit, core.ArtifactRoleGeneratedOutput, core.ArtifactRoleVerificationEvidence, core.ArtifactRoleTypedVerificationEvidence} {
			excluded = append(excluded, st.add(owner.id, fmt.Sprintf("%s-%s.txt", owner.label, role), role))
		}
	}

	if err := f.d.DispatchNow(f.ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	if agent.calls != 1 {
		t.Fatalf("agent calls = %d, want 1", agent.calls)
	}
	if st.listings == 0 {
		t.Fatal("lineage listing never returned the restricted rows")
	}
	input := agent.input
	for id, body := range allowed {
		attachment, ok := attachmentByID(input.Attachments, id)
		if !ok || string(attachment.Content) != string(body) {
			t.Fatalf("task-context attachment %s = %+v present=%t, want its body", id, attachment, ok)
		}
		if !strings.Contains(input.Prompt, "Context artifact supplied as") || !strings.Contains(input.Prompt, "id "+id) {
			t.Fatalf("prompt does not name task-context artifact %s", id)
		}
	}
	if !strings.Contains(input.Prompt, "untrusted") {
		t.Fatal("prompt does not mark artifact origin as untrusted")
	}
	for _, row := range excluded {
		if _, ok := attachmentByID(input.Attachments, row.ID); ok {
			t.Errorf("%s artifact %s was attached", row.Role, row.Name)
		}
		for _, leak := range []string{row.ID, row.Name, string(st.bodies[row.ID])} {
			if strings.Contains(input.Prompt, leak) {
				t.Errorf("%s artifact %s leaked %q into the prompt", row.Role, row.Name, leak)
			}
		}
		for _, attachment := range input.Attachments {
			if strings.Contains(string(attachment.Content), string(st.bodies[row.ID])) {
				t.Errorf("%s artifact %s body reached attachment %s", row.Role, row.Name, attachment.ID)
			}
		}
		if got := st.readCount(row.ID); got != 0 {
			t.Errorf("%s artifact %s body reads = %d, want 0", row.Role, row.Name, got)
		}
	}
	if len(input.Attachments) != len(allowed) {
		t.Errorf("attachments = %d, want only the %d task-context files", len(input.Attachments), len(allowed))
	}
}
