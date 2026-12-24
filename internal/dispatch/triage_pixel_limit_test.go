package dispatch

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/inprocess"
	"github.com/kidus-tiliksew/conveyor/internal/pack"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/testimage"
)

// pixelClaimStore serves files that were stored as images before the size
// limit existed. Intake refuses them now, so a test stores the bytes as a
// declared document, under their real digest, and this store reads them back
// with the image type.
type pixelClaimStore struct {
	store.Backend
	types map[string]string
}

func (s *pixelClaimStore) retype(artifacts []core.Artifact) {
	for i := range artifacts {
		if media := s.types[artifacts[i].ID]; media != "" {
			artifacts[i].ContentType = media
		}
	}
}

func (s *pixelClaimStore) GetArtifact(ctx context.Context, id string) (core.Artifact, []byte, error) {
	artifact, content, err := s.Backend.GetArtifact(ctx, id)
	one := []core.Artifact{artifact}
	s.retype(one)
	return one[0], content, err
}

func (s *pixelClaimStore) ListArtifacts(ctx context.Context) ([]core.Artifact, error) {
	artifacts, err := s.Backend.ListArtifacts(ctx)
	s.retype(artifacts)
	return artifacts, err
}

func (s *pixelClaimStore) ListArtifactsForLineage(ctx context.Context, nodes []core.LineageNode) ([]core.Artifact, error) {
	artifacts, err := s.Backend.ListArtifactsForLineage(ctx, nodes)
	s.retype(artifacts)
	return artifacts, err
}

type pixelClaimFixture struct {
	d       *Dispatcher
	st      *pixelClaimStore
	ctx     context.Context
	task    core.Task
	sibling core.Task
}

func newPixelClaimFixture(t *testing.T, agent inprocess.Agent) *pixelClaimFixture {
	t.Helper()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	backend := store.NewVolatileBackend()
	t.Cleanup(backend.Close)
	f := &pixelClaimFixture{st: &pixelClaimStore{Backend: backend, types: map[string]string{}}, ctx: ctx}
	cfg := &config.Config{Workspace: "demo", MaxBounces: 2, Repos: []config.Repo{{Name: "api", URL: "https://github.com/org/api", GitHub: "org/api", Base: "main"}},
		Routing: config.Routing{Triage: config.TriageRoute{Model: "gpt", Timeout: time.Minute}}}
	if _, err := backend.BootstrapWorkspaceConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	f.sibling = core.Task{ID: "pixel-sibling", Workspace: "demo", Repo: "api", State: core.TaskQueued, CreatedAt: time.Now()}
	f.task = core.Task{ID: "pixel-task", Workspace: "demo", Repo: "api", Title: "Read the images", Body: "Exact task intent.", PolicyVersion: 1, State: core.TaskQueued, NextStage: core.StageTriage, CreatedAt: time.Now()}
	for _, task := range []core.Task{f.sibling, f.task} {
		if err := f.st.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.st.AddTaskDependency(ctx, store.DependencyAdditionRequest{TaskID: f.task.ID, DependsOnTaskID: f.sibling.ID, Reason: "context", RequestID: "pixel-dependency"}); err != nil {
		t.Fatal(err)
	}
	f.d = New(f.st, cfg, agent)
	var err error
	if f.d.Pack, err = pack.Load("../../pack"); err != nil {
		t.Fatal(err)
	}
	return f
}

// stored returns a file that the store serves as media whatever its bytes are.
func (f *pixelClaimFixture) stored(t *testing.T, owner, name, media string, content []byte) core.Artifact {
	t.Helper()
	artifact, err := f.st.CreateArtifact(f.ctx, core.Artifact{Name: name, ContentType: "application/x-historical", TaskID: owner, Role: core.ArtifactRoleTaskContext}, content)
	if err != nil {
		t.Fatal(err)
	}
	f.st.types[artifact.ID] = media
	artifact.ContentType = media
	return artifact
}

// pixelClaimRequest is what one provider request carries.
type pixelClaimRequest struct {
	text   string
	images [][]byte
}

// pixelClaimProvider answers the first request with a tool call and the second
// with a verdict, so a run sends the same attachments twice.
func pixelClaimProvider(t *testing.T) (*inprocess.OpenAI, func() []pixelClaimRequest) {
	t.Helper()
	var requests []pixelClaimRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input []json.RawMessage `json:"input"`
		}
		var user struct {
			Content []struct {
				Type string `json:"type"`
				URL  string `json:"image_url"`
				Text string `json:"text"`
			} `json:"content"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Input) == 0 {
			t.Errorf("provider request: %v with %d inputs", err, len(body.Input))
			return
		}
		if err := json.Unmarshal(body.Input[0], &user); err != nil {
			t.Error(err)
			return
		}
		var got pixelClaimRequest
		for _, content := range user.Content {
			if content.Type != "input_image" {
				got.text += content.Text
				continue
			}
			_, encoded, _ := strings.Cut(content.URL, ";base64,")
			image, err := base64.StdEncoding.DecodeString(encoded)
			if err != nil {
				t.Error(err)
			}
			got.images = append(got.images, image)
		}
		requests = append(requests, got)
		w.Header().Set("Content-Type", "application/json")
		if len(requests) == 1 {
			io.WriteString(w, `{"output":[{"type":"function_call","id":"fc1","call_id":"list","name":"list_requirements","arguments":"{}"}]}`)
			return
		}
		output := "```conveyor:triage\n{\"class\":\"chore\",\"route\":\"proceed\",\"summary\":\"Ready.\"}\n```"
		json.NewEncoder(w).Encode(map[string]any{"output": []any{map[string]any{"type": "message", "content": []any{map[string]any{"type": "output_text", "text": output}}}}})
	}))
	t.Cleanup(server.Close)
	return &inprocess.OpenAI{APIKey: "test", BaseURL: server.URL, Client: server.Client()}, func() []pixelClaimRequest { return requests }
}

func TestPixelClaimTriage(t *testing.T) {
	local := func(f *pixelClaimFixture) string { return f.task.ID }
	for _, tc := range []struct {
		name        string
		owner       func(*pixelClaimFixture) string
		file, media string
		content     []byte
		size        string
	}{
		{"Local", local, "claim.png", "image/png", testimage.PNGClaim(8000, 8000, 8, 0, 0), "8000 x 8000"},
		{"Lineage", func(f *pixelClaimFixture) string { return f.sibling.ID }, "claim.png", "image/png", testimage.PNGClaim(8000, 8000, 8, 0, 0), "8000 x 8000"},
		// The file ends right after the size of its lossy frame.
		{"ShortWebP", local, "claim.webp", "image/webp", testimage.WebPFile(testimage.WebPLossy(6401, 4000))[:30], "6401 x 4000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agent, requests := pixelClaimProvider(t)
			f := newPixelClaimFixture(t, agent)
			neighbor := testimage.PNG("pixel claim neighbor")
			valid, err := f.st.CreateArtifact(f.ctx, core.Artifact{Name: "valid.png", ContentType: "image/png", TaskID: tc.owner(f), Role: core.ArtifactRoleTaskContext}, neighbor)
			if err != nil {
				t.Fatal(err)
			}
			claim := f.stored(t, tc.owner(f), tc.file, tc.media, tc.content)
			if err := f.d.DispatchNow(f.ctx, f.task.ID); err != nil {
				t.Fatal(err)
			}

			sent := requests()
			if len(sent) != 2 {
				t.Fatalf("provider requests=%d, want the first one and its continuation", len(sent))
			}
			supplied := func(a core.Artifact) string {
				return "Context artifact supplied as image input: " + artifactIdentity(a.Name, a.ContentType, int(a.SizeBytes), a.ID)
			}
			note := "\nImage " + claim.ID + " omitted: " + tc.size + " pixels; limit 25600000; " + artifactUntrustedNote(claim) + "\n"
			for i, request := range sent {
				if len(request.images) != 1 || !bytes.Equal(request.images[0], neighbor) {
					t.Fatalf("request %d carries %d images, want only the valid neighbor", i+1, len(request.images))
				}
				if !strings.Contains(request.text, supplied(valid)) || strings.Contains(request.text, supplied(claim)) || strings.Count(request.text, note) != 1 {
					t.Fatalf("request %d does not say that one image is supplied and the other one is left out:\n%s", i+1, request.text)
				}
				if !strings.Contains(request.text, "Exact task intent.") || !strings.Contains(request.text, tc.file) {
					t.Fatalf("request %d lost the task or the name of the image", i+1)
				}
			}

			events, err := f.st.ListEvents(f.ctx, f.task.ID)
			if err != nil {
				t.Fatal(err)
			}
			outcomes, completed := map[string]string{}, 0
			for _, event := range events {
				switch event.Kind {
				case "context.artifact_fetch_observed":
					var observation core.ContextObservation
					if err := json.Unmarshal(event.Payload, &observation); err != nil {
						t.Fatal(err)
					}
					outcomes[observation.ArtifactID] = observation.Outcome
				case "triage.completed":
					completed++
				case "job.failed", "dispatch.failed":
					t.Fatalf("%s: %s", event.Kind, event.Payload)
				}
			}
			if outcomes[valid.ID] != "fetched" || outcomes[claim.ID] != "omitted" || completed != 1 {
				t.Fatalf("recorded reads=%v completed verdicts=%d, want the neighbor fetched, the claim omitted and one verdict", outcomes, completed)
			}
		})
	}

	// The note replaces text that the budget already counted, so it must never
	// be longer. The shortest text to replace has an empty name.
	id := strings.Repeat("a", 64)
	shortest := "Context artifact supplied as image input: " + artifactIdentity("", "image/png", 10, id)
	for _, limit := range []core.ArtifactImageLimitError{
		{Measure: core.ArtifactImagePixels, Width: 1<<31 - 1, Height: 1<<31 - 1, Limit: 25_600_000},
		{Measure: core.ArtifactDeepPNGPixels, Width: 1<<31 - 1, Height: 1<<31 - 1, Limit: 12_800_000},
		{Measure: core.ArtifactGIFFramePixels, Count: 256_000_000 + 65535*65535, Limit: 256_000_000},
		{Measure: core.ArtifactGIFFrames, Count: 4097, Limit: 4096},
		{Measure: core.ArtifactWebPGroups, Count: 65536, Limit: 4096},
	} {
		if note := fmt.Sprintf("Image %s omitted: %s", id, limit.Brief()); len(note) > len(shortest) {
			t.Errorf("the note %q has %d bytes and replaces %d", note, len(note), len(shortest))
		}
	}
}

func TestPixelClaimMandatory(t *testing.T) {
	// Each file is within its own limit. Together they pass 50 MiB only while
	// the image counts.
	claim := make([]byte, 20<<20)
	copy(claim, testimage.PNGClaim(8000, 8000, 8, 0, 0))
	for _, tc := range []struct {
		name  string
		sizes []int
		over  bool
	}{
		{"within the budget", []int{20 << 20, 10 << 20}, false},
		{"over the budget", []int{20 << 20, 11 << 20}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agent := &capturingInputAgent{}
			f := newPixelClaimFixture(t, agent)
			image := f.stored(t, f.task.ID, "claim.png", "image/png", claim)
			for i, size := range tc.sizes {
				content := bytes.Repeat([]byte{byte('a' + i)}, size)
				if _, err := f.st.CreateArtifact(f.ctx, core.Artifact{Name: fmt.Sprintf("%d.pdf", i), ContentType: "application/pdf", TaskID: f.task.ID, Role: core.ArtifactRoleTaskContext}, content); err != nil {
					t.Fatal(err)
				}
			}
			err := f.d.DispatchNow(f.ctx, f.task.ID)
			if tc.over {
				if err == nil || !strings.Contains(err.Error(), "raw attachment combined") || agent.calls != 0 {
					t.Fatalf("err=%v calls=%d, want the combined budget to stop the run", err, agent.calls)
				}
				return
			}
			if err != nil || agent.calls != 1 || len(agent.input.Attachments) != len(tc.sizes) || !strings.Contains(agent.input.Prompt, "Image "+image.ID+" omitted: ") {
				t.Fatalf("err=%v calls=%d attachments=%d, want one call without the image", err, agent.calls, len(agent.input.Attachments))
			}
		})
	}
}

func TestPixelClaimCorrupt(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content []byte
		corrupt bool
	}{
		{"a valid image", testimage.PNG("pixel claim valid"), false},
		{"an image without a header", []byte("\x89PNG\r\n\x1a\n"), true},
		{"an image without its pixels", testimage.PNGClaim(8, 8, 8, 0, 0), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agent, requests := pixelClaimProvider(t)
			f := newPixelClaimFixture(t, agent)
			f.stored(t, f.task.ID, "image.png", "image/png", tc.content)
			if err := f.d.DispatchNow(f.ctx, f.task.ID); err != nil {
				t.Fatal(err)
			}
			sent := requests()
			events, err := f.st.ListEvents(f.ctx, f.task.ID)
			if err != nil {
				t.Fatal(err)
			}
			failures := []string{}
			for _, event := range events {
				if event.Kind == "job.failed" {
					failures = append(failures, string(event.Payload))
				}
			}
			if !tc.corrupt {
				if len(failures) != 0 || len(sent) != 2 || len(sent[0].images) != 1 {
					t.Fatalf("failures=%v requests=%d, want a complete run with the image", failures, len(sent))
				}
				return
			}
			if len(failures) != 1 || !strings.Contains(failures[0], "corrupt image") || !strings.Contains(failures[0], "attachment_validation") || len(sent) != 0 {
				t.Fatalf("failures=%v requests=%d, want a corrupt image before any request", failures, len(sent))
			}
		})
	}
}
