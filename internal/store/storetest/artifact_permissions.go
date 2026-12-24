package storetest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/testimage"
)

// ArtifactOwnerKind names what an artifact is attached to.
type ArtifactOwnerKind string

const (
	ArtifactOwnerTask        ArtifactOwnerKind = "task"
	ArtifactOwnerRequirement ArtifactOwnerKind = "requirement"
	ArtifactOwnerSession     ArtifactOwnerKind = "planning session"
)

// runArtifactPermissions covers the artifact rules that only code holds: which
// writes are typed refusals, that a refused write leaves nothing behind, and
// who can read a session's file or repair a stored type.
func runArtifactPermissions(t *testing.T, x Fixture) {
	if x.ArtifactRowCounts == nil || x.ArtifactOwnerReason == nil || x.SeedArtifact == nil || x.ArtifactRepairEvents == nil {
		t.Fatal("conformance fixture must provide ArtifactRowCounts, ArtifactOwnerReason, SeedArtifact, and ArtifactRepairEvents")
	}
	t.Run("Role", func(t *testing.T) { runArtifactPermissionRole(t, x) })
	t.Run("Media", func(t *testing.T) { runArtifactPermissionMedia(t, x) })
	t.Run("PixelMedia", func(t *testing.T) { runArtifactPermissionPixelMedia(t, x) })
	t.Run("PixelIntake", func(t *testing.T) { runArtifactPermissionPixelIntake(t, x) })
	t.Run("Owners", func(t *testing.T) { runArtifactPermissionOwners(t, x) })
	t.Run("Target", func(t *testing.T) { runArtifactPermissionTarget(t, x) })
	t.Run("LineageControl", func(t *testing.T) { runArtifactPermissionLineageControl(t, x) })
	t.Run("Session", func(t *testing.T) { runArtifactPermissionSession(t, x) })
	t.Run("RepairActor", func(t *testing.T) { runArtifactPermissionRepairActor(t, x) })
}

func artifactPermissionRequireRows(t *testing.T, label string, x Fixture, ctx context.Context, content []byte, artifacts, links int) {
	t.Helper()
	workspace, _ := store.WorkspaceFromContext(ctx)
	gotArtifacts, gotLinks := x.ArtifactRowCounts(t, ctx, workspace, verificationSHA(content))
	if gotArtifacts != artifacts || gotLinks != links {
		t.Fatalf("%s: workspace %s holds %d files and %d links, want %d and %d", label, workspace, gotArtifacts, gotLinks, artifacts, links)
	}
}

// artifactPermissionRequireRefused proves that the write is a typed refusal
// with exactly reason, and that it stores no file and no link.
func artifactPermissionRequireRefused(t *testing.T, x Fixture, artifact core.Artifact, content []byte, reason string) {
	t.Helper()
	artifactPermissionRequireRows(t, "before the refused write", x, x.Context, content, 0, 0)
	got, err := x.Backend.CreateArtifact(x.Context, artifact, content)
	var refusal *store.ArtifactRefusal
	if !errors.As(err, &refusal) {
		t.Fatalf("artifact=%+v err=%v, want a typed refusal", got, err)
	}
	if err.Error() != reason || refusal.Error() != reason {
		t.Fatalf("refusal=%q, want %q", err, reason)
	}
	if !reflect.DeepEqual(got, core.Artifact{}) {
		t.Fatalf("the refused write returned %+v", got)
	}
	artifactPermissionRequireRows(t, "after the refused write", x, x.Context, content, 0, 0)
}

// artifactPermissionRequireStored proves that the write stores one file with
// the sent bytes and one link.
func artifactPermissionRequireStored(t *testing.T, x Fixture, ctx context.Context, artifact core.Artifact, content []byte) core.Artifact {
	t.Helper()
	artifactPermissionRequireRows(t, "before the accepted write", x, ctx, content, 0, 0)
	stored, err := x.Backend.CreateArtifact(ctx, artifact, content)
	requireOK(t, err)
	_, raw, err := x.Backend.GetArtifact(ctx, verificationSHA(content))
	requireOK(t, err)
	if stored.ID != verificationSHA(content) || !bytes.Equal(raw, content) {
		t.Fatalf("stored artifact=%+v with %d bytes, want the %d sent", stored, len(raw), len(content))
	}
	artifactPermissionRequireRows(t, "after the accepted write", x, ctx, content, 1, 1)
	return stored
}

func runArtifactPermissionRole(t *testing.T, x Fixture) {
	task := newAggregateTask(t, x)
	content := []byte("artifact permission role")
	artifact := core.Artifact{Name: "role.txt", ContentType: "text/plain", TaskID: task.ID, Role: "operator_notes"}
	artifactPermissionRequireRefused(t, x, artifact, content, `invalid artifact role "operator_notes"`)

	// Only the scoped verification writer creates the typed role, and its
	// refusal keeps its own sentinel.
	artifact.Role = core.ArtifactRoleTypedVerificationEvidence
	got, err := x.Backend.CreateArtifact(x.Context, artifact, content)
	var refusal *store.ArtifactRefusal
	if !errors.Is(err, store.ErrVerificationAccess) || errors.As(err, &refusal) || !reflect.DeepEqual(got, core.Artifact{}) {
		t.Fatalf("typed role: artifact=%+v err=%v, want the verification access refusal", got, err)
	}
	artifactPermissionRequireRows(t, "after the typed role", x, x.Context, content, 0, 0)

	artifact.Role = core.ArtifactRoleTaskContext
	if stored := artifactPermissionRequireStored(t, x, x.Context, artifact, content); stored.Role != core.ArtifactRoleTaskContext {
		t.Fatalf("stored role=%q", stored.Role)
	}
}

func runArtifactPermissionMedia(t *testing.T, x Fixture) {
	task := newAggregateTask(t, x)
	png := testimage.PNG("artifact permission media")
	// The bytes after the image keep it valid and take it over the limit.
	large := append(bytes.Clone(png), make([]byte, core.MaxVerificationScreenshotBytes)...)
	for _, tc := range []struct {
		name, contentType string
		role              core.ArtifactRole
		content           []byte
		reason            string
	}{
		{"declared and detected types differ", "image/jpeg", core.ArtifactRoleTaskContext, png,
			`artifact media declared "image/jpeg", detected "image/png": declared and detected image types differ; use image/png`},
		{"unsupported image", "image/svg+xml", core.ArtifactRoleTaskContext, []byte("artifact permission svg"),
			`artifact media declared "image/svg+xml", detected "text/plain": unsupported or invalid image; supported types are PNG, JPEG, GIF and WebP`},
		{"invalid type", "text/plain; charset", core.ArtifactRoleTaskContext, []byte("artifact permission invalid type"),
			`artifact media declared "text/plain; charset", detected "text/plain": invalid media type: mime: invalid media parameter`},
		{"corrupt image", "image/png", core.ArtifactRoleTaskContext, png[:len(png)-20],
			`artifact media declared "image/png", detected "image/png": corrupt image: png: invalid format: unexpected EOF`},
		{"over the file limit", "application/octet-stream", core.ArtifactRoleTaskContext, make([]byte, core.MaxArtifactBytes+1),
			`artifact media declared "application/octet-stream", detected "application/octet-stream": artifact exceeds 25 MiB`},
		{"unsupported evidence", "text/plain", core.ArtifactRoleVerificationEvidence, []byte("artifact permission text evidence"),
			`verification evidence content type "text/plain" is unsupported; use image/png, image/jpeg, image/webp, video/mp4, or video/webm`},
		{"empty evidence", "video/mp4", core.ArtifactRoleVerificationEvidence, []byte{},
			`verification evidence must not be empty`},
		{"evidence over its limit", "image/png", core.ArtifactRoleVerificationEvidence, large,
			fmt.Sprintf("verification evidence image/png exceeds the %d byte limit", core.MaxVerificationScreenshotBytes)},
		{"evidence container", "video/mp4", core.ArtifactRoleVerificationEvidence, []byte("artifact permission mp4"),
			`verification evidence video/mp4: invalid MP4 container`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			artifactPermissionRequireRefused(t, x, core.Artifact{Name: "media", ContentType: tc.contentType, TaskID: task.ID, Role: tc.role}, tc.content, tc.reason)
		})
	}
	artifactPermissionRequireStored(t, x, x.Context, core.Artifact{Name: "media.png", ContentType: "image/png", TaskID: task.ID, Role: core.ArtifactRoleVerificationEvidence}, png)
}

const artifactPixelReason = `artifact media declared "image/png", detected "image/png": the image claims 8000 x 8000 pixels, and the limit is 25,600,000 pixels`

// artifactPixelClaim is a header that states 8000 x 8000 pixels. seed makes its
// bytes distinct, so each case looks up its own file.
func artifactPixelClaim(seed string) []byte {
	return append(testimage.PNGClaim(8000, 8000, 8, 0, 0), testimage.PNGChunk("teXt", []byte(seed))...)
}

func runArtifactPermissionPixelMedia(t *testing.T, x Fixture) {
	task := newAggregateTask(t, x)
	for _, role := range []core.ArtifactRole{core.ArtifactRoleTaskContext, core.ArtifactRoleVerificationEvidence} {
		artifact := core.Artifact{Name: "pixels.png", ContentType: "image/png", TaskID: task.ID, Role: role}
		artifactPermissionRequireStored(t, x, x.Context, artifact, testimage.PNG("artifact pixel media "+string(role)))
		artifactPermissionRequireRefused(t, x, artifact, artifactPixelClaim("media "+string(role)), artifactPixelReason)
	}
}

// runArtifactPermissionPixelIntake: one image over the limit refuses the whole
// filing, with its other file and its task.
func runArtifactPermissionPixelIntake(t *testing.T, x Fixture) {
	file := func(images ...[]byte) (string, []store.ArtifactUpload, error) {
		task := core.Task{ID: fixtureTaskID(), Workspace: x.Workspace, Repo: "conveyor", Title: "Pixel intake", BaseBranch: "main", State: core.TaskQueued, NextStage: core.StageTriage, CreatedAt: time.Now().UTC()}
		task.Branch = "conveyor/task-" + task.ID
		uploads := []store.ArtifactUpload{{Name: "note.txt", ContentType: "text/plain", Content: []byte("pixel intake " + task.ID)}}
		for _, image := range images {
			uploads = append(uploads, store.ArtifactUpload{Name: "image.png", ContentType: "image/png", Content: image})
		}
		return task.ID, uploads, x.Backend.CreateTaskWithAttachments(x.Context, task, nil, store.TaskContextInput{}, uploads)
	}
	id, uploads, err := file(testimage.PNG("artifact pixel intake"))
	requireOK(t, err)
	if _, err = x.Backend.GetTask(x.Context, id); err != nil {
		t.Fatalf("the accepted task: %v", err)
	}
	for _, upload := range uploads {
		artifactPermissionRequireRows(t, "after the accepted filing", x, x.Context, upload.Content, 1, 1)
	}

	id, uploads, err = file(testimage.PNG("artifact pixel intake neighbor"), artifactPixelClaim("intake"))
	var limit *core.ArtifactImageLimitError
	if !errors.As(err, &limit) || err.Error() != `attachment "image.png": `+artifactPixelReason {
		t.Fatalf("filing with an image over the limit: %v", err)
	}
	if _, err = x.Backend.GetTask(x.Context, id); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the refused task: %v, want not found", err)
	}
	for _, upload := range uploads {
		artifactPermissionRequireRows(t, "after the refused filing", x, x.Context, upload.Content, 0, 0)
	}
}

// artifactPermissionOwner is one stored owner in one workspace.
type artifactPermissionOwner struct {
	kind   ArtifactOwnerKind
	id     string
	attach func(*core.Artifact, string)
	exists func(context.Context) error
}

func artifactPermissionOwners(t *testing.T, x Fixture, ctx context.Context) []artifactPermissionOwner {
	t.Helper()
	workspace, _ := store.WorkspaceFromContext(ctx)
	taskID := fixtureTaskID()
	requireOK(t, x.Backend.CreateTask(ctx, core.Task{ID: taskID, Workspace: workspace, Repo: "conveyor", Title: taskID, BaseBranch: "main", Branch: "conveyor/task-" + taskID, State: core.TaskQueued, CreatedAt: time.Now().UTC()}))
	requirement, _, err := x.Backend.CreateRequirement(ctx, core.Requirement{ID: "req-" + fixtureTaskID(), Title: "Artifact owner " + taskID}, core.RequirementVersion{Content: "# Artifact owner", Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Own a file."}}, Origin: core.RequirementOriginOperator})
	requireOK(t, err)
	session, err := x.Backend.CreatePlanningSession(ctx, core.PlanningSession{ID: "session-" + fixtureTaskID(), Goal: core.PlanningGoalBundle})
	requireOK(t, err)
	return []artifactPermissionOwner{
		// The memory store checks the task of evidence only, so evidence is the
		// role that proves the task check on every store.
		{ArtifactOwnerTask, taskID, func(a *core.Artifact, id string) { a.TaskID, a.Role = id, core.ArtifactRoleVerificationEvidence }, func(ctx context.Context) error {
			_, err := x.Backend.GetTask(ctx, taskID)
			return err
		}},
		{ArtifactOwnerRequirement, requirement.ID, func(a *core.Artifact, id string) { a.RequirementID = id }, func(ctx context.Context) error {
			_, err := x.Backend.GetRequirement(ctx, requirement.ID)
			return err
		}},
		{ArtifactOwnerSession, session.ID, func(a *core.Artifact, id string) { a.PlanningSessionID = id }, func(ctx context.Context) error {
			_, err := x.Backend.GetPlanningSession(ctx, session.ID)
			return err
		}},
	}
}

func runArtifactPermissionOwners(t *testing.T, x Fixture) {
	foreignWorkspace := x.Workspace + "-owners"
	foreign := store.WithWorkspace(x.Context, foreignWorkspace)
	if _, err := x.Backend.BootstrapWorkspaceConfig(foreign, &config.Config{Workspace: foreignWorkspace, Repos: x.Config.Repos}); err != nil {
		t.Fatal(err)
	}
	own, other := artifactPermissionOwners(t, x, x.Context), artifactPermissionOwners(t, x, foreign)
	base := core.Artifact{Name: "owner.png", ContentType: "image/png"}
	for i, owner := range own {
		t.Run(string(owner.kind), func(t *testing.T) {
			requireOK(t, other[i].exists(foreign))
			for _, target := range []struct{ name, id string }{{"absent", "absent-" + fixtureTaskID()}, {"foreign", other[i].id}} {
				artifact := base
				owner.attach(&artifact, target.id)
				artifactPermissionRequireRefused(t, x, artifact, testimage.PNG(string(owner.kind)+target.name), x.ArtifactOwnerReason(owner.kind, x.Workspace, target.id))
			}
			artifact := base
			owner.attach(&artifact, owner.id)
			artifactPermissionRequireStored(t, x, x.Context, artifact, testimage.PNG(string(owner.kind)+" own"))
		})
	}
	t.Run("several owners", func(t *testing.T) {
		artifact := base
		for _, owner := range own {
			owner.attach(&artifact, owner.id)
		}
		artifactPermissionRequireRefused(t, x, artifact, testimage.PNG("several owners"), "artifact attaches to one of a task, requirement, or planning session, not 3 of them")
	})
	t.Run("workspace mismatch", func(t *testing.T) {
		// The server sets the workspace, so a mismatch is not the caller's
		// fault. The several-owners case above proves that errors.As finds a
		// real refusal.
		content := testimage.PNG("workspace mismatch")
		artifact := base
		own[0].attach(&artifact, own[0].id)
		artifact.Workspace = foreignWorkspace
		got, err := x.Backend.CreateArtifact(x.Context, artifact, content)
		var refusal *store.ArtifactRefusal
		if err == nil || err.Error() != "artifact workspace mismatch" || errors.As(err, &refusal) || !reflect.DeepEqual(got, core.Artifact{}) {
			t.Fatalf("artifact=%+v err=%v, want the unmarked mismatch", got, err)
		}
		artifactPermissionRequireRows(t, "after the mismatch", x, x.Context, content, 0, 0)
		artifactPermissionRequireRows(t, "after the mismatch", x, foreign, content, 0, 0)
		artifact.Workspace = x.Workspace
		artifactPermissionRequireStored(t, x, x.Context, artifact, content)
	})
}

// runArtifactPermissionTarget: evidence with valid image bytes and no task is
// refused by the target check, and neither the file nor a link is written.
func runArtifactPermissionTarget(t *testing.T, x Fixture) {
	task := newAggregateTask(t, x)
	content := testimage.PNG("artifact permission target " + task.ID)
	media, err := core.ValidateArtifactMedia("image/png", content)
	requireOK(t, err)
	_, err = core.ValidateVerificationEvidenceArtifact(media, content)
	requireOK(t, err)
	artifact := core.Artifact{Name: "target.png", ContentType: "image/png", Role: core.ArtifactRoleVerificationEvidence}
	artifactPermissionRequireRefused(t, x, artifact, content, "verification evidence must be attached directly to one task")
	artifact.TaskID = task.ID
	stored := artifactPermissionRequireStored(t, x, x.Context, artifact, content)
	if stored.TaskID != task.ID || stored.Role != core.ArtifactRoleVerificationEvidence || stored.ContentType != "image/png" {
		t.Fatalf("stored evidence=%+v", stored)
	}
}

// runArtifactPermissionLineageControl: the lineage read of evidence nodes
// leaves out a file whose stored type is not an evidence type. The exact
// comparison of the two SQL stores has its own integration tests, because the
// memory store normalizes the stored type first.
func runArtifactPermissionLineageControl(t *testing.T, x Fixture) {
	task := newAggregateTask(t, x)
	var stored []core.Artifact
	var nodes []core.LineageNode
	for _, seed := range []string{"canonical", "unsupported"} {
		artifact := artifactPermissionRequireStored(t, x, x.Context, core.Artifact{Name: seed + ".png", ContentType: "image/png", TaskID: task.ID, Role: core.ArtifactRoleVerificationEvidence}, testimage.PNG("lineage control "+seed))
		stored = append(stored, artifact)
		nodes = append(nodes, core.LineageNode{Type: core.LineageEvidence, ID: artifact.ID})
	}
	selected := func() []string {
		t.Helper()
		artifacts, err := x.Backend.ListArtifactsForLineage(x.Context, nodes)
		requireOK(t, err)
		ids := []string{}
		for _, artifact := range artifacts {
			ids = append(ids, artifact.ID)
		}
		return ids
	}
	if got, want := selected(), []string{stored[0].ID, stored[1].ID}; !reflect.DeepEqual(got, want) {
		t.Fatalf("evidence read=%q, want both files %q", got, want)
	}
	changed := stored[1]
	changed.ContentType = "image/gif"
	x.SeedArtifact(t, x.Context, changed, testimage.PNG("lineage control unsupported"))
	if read, _, err := x.Backend.GetArtifact(x.Context, changed.ID); err != nil || read.ContentType != "image/gif" {
		t.Fatalf("seeded type=%q, %v", read.ContentType, err)
	}
	if got, want := selected(), []string{stored[0].ID}; !reflect.DeepEqual(got, want) {
		t.Fatalf("evidence read=%q, want only the canonical file %q", got, want)
	}
}

// runArtifactPermissionSession: a planning session reads a file only through
// its own link. A typed evidence link on the same bytes closes the general
// read, and it changes nothing for either session.
func runArtifactPermissionSession(t *testing.T, x Fixture) {
	v := newVerificationFixture(t, x)
	type owned struct {
		session  string
		artifact core.Artifact
		content  []byte
	}
	var files []owned
	for _, name := range []string{"first", "second"} {
		session, err := x.Backend.CreatePlanningSession(x.Context, core.PlanningSession{ID: name + "-" + fixtureTaskID(), Goal: core.PlanningGoalBundle})
		requireOK(t, err)
		content := []byte("artifact permission session " + session.ID)
		files = append(files, owned{session.ID, artifactPermissionRequireStored(t, x, x.Context, core.Artifact{Name: name + ".txt", ContentType: "text/plain", PlanningSessionID: session.ID}, content), content})
	}
	requireSessions := func(when string) {
		t.Helper()
		for i, file := range files {
			artifact, content, err := x.Backend.GetArtifactForPlanningSession(x.Context, file.artifact.ID, file.session)
			if err != nil || artifact.ID != file.artifact.ID || artifact.PlanningSessionID != file.session || artifact.Role != core.ArtifactRoleTaskContext || !bytes.Equal(content, file.content) {
				t.Fatalf("%s: session %s read its own file as %+v with %d bytes, %v", when, file.session, artifact, len(content), err)
			}
			other := files[1-i]
			artifact, content, err = x.Backend.GetArtifactForPlanningSession(x.Context, file.artifact.ID, other.session)
			if err == nil || !reflect.DeepEqual(artifact, core.Artifact{}) || len(content) != 0 {
				t.Fatalf("%s: session %s read another session's file: %+v with %d bytes, %v", when, other.session, artifact, len(content), err)
			}
		}
	}
	requireSessions("before typed evidence")

	shared := files[0]
	v.apply(t, store.VerificationCommand{Kind: store.VerificationStageChunk, Chunk: &store.VerificationUploadChunk{UploadID: "session-upload", Content: shared.content}})
	evidence := v.envelope("session-"+v.runID, "session-batch", "observed")
	evidence.Artifacts = []core.VerificationArtifactReference{{ArtifactID: shared.artifact.ID, SHA256: shared.artifact.ID, MediaType: "text/plain"}}
	v.apply(t, store.VerificationCommand{Kind: store.VerificationWriteEvidence, Key: evidence.SubmissionKey, Evidence: []json.RawMessage{verificationBytes(evidence)}, Artifacts: []store.VerificationArtifactInput{{UploadID: "session-upload", Name: "shared.txt", ContentType: "text/plain", SizeBytes: int64(len(shared.content)), SHA256: shared.artifact.ID}}})
	artifact, content, err := x.Backend.GetArtifact(x.Context, shared.artifact.ID)
	if !errors.Is(err, store.ErrVerificationAccess) || !reflect.DeepEqual(artifact, core.Artifact{}) || len(content) != 0 {
		t.Fatalf("general read of typed evidence: %+v with %d bytes, %v", artifact, len(content), err)
	}
	artifact, content, err = x.Backend.ReadVerificationArtifact(v.ctx, v.access, evidence.ID, shared.artifact.ID)
	if err != nil || artifact.Role != core.ArtifactRoleTypedVerificationEvidence || !bytes.Equal(content, shared.content) {
		t.Fatalf("scoped read of typed evidence: %+v with %d bytes, %v", artifact, len(content), err)
	}
	requireSessions("with typed evidence")
}

// runArtifactPermissionRepairActor: only a user repairs a stored type. An agent
// or the system sends the same valid request and changes nothing.
func runArtifactPermissionRepairActor(t *testing.T, x Fixture) {
	task := newAggregateTask(t, x)
	content := testimage.JPEG("artifact permission repair")
	artifact := artifactPermissionRequireStored(t, x, x.Context, core.Artifact{Name: "repair.jpg", ContentType: "image/jpeg", TaskID: task.ID}, content)
	artifact.ContentType = "image/png"
	x.SeedArtifact(t, x.Context, artifact, content)
	request := store.ArtifactRepairRequest{ArtifactID: artifact.ID, ExpectedOldContentType: "image/png", NewContentType: "image/jpeg", RequestID: "repair-actor"}
	type state struct {
		Metadata core.Artifact
		Content  []byte
		Links    []core.Artifact
		Events   []core.Event
	}
	read := func() state {
		t.Helper()
		var s state
		var err error
		s.Metadata, s.Content, err = x.Backend.GetArtifact(x.Context, artifact.ID)
		requireOK(t, err)
		s.Links, err = x.Backend.ListArtifacts(x.Context)
		requireOK(t, err)
		s.Events, err = x.ArtifactRepairEvents(x.Context)
		requireOK(t, err)
		return s
	}
	before := read()
	if before.Metadata.ContentType != "image/png" || !bytes.Equal(before.Content, content) {
		t.Fatalf("the seeded file is %+v", before.Metadata)
	}
	for _, actor := range []store.Actor{{ID: "agent:repair", Role: core.ActorAgent}, store.SystemActor()} {
		result, err := x.Backend.RepairArtifactMetadata(store.WithWorkspace(store.WithActor(x.Context, actor), x.Workspace), request)
		if !errors.Is(err, store.ErrArtifactRepairInvalid) || result != (store.ArtifactRepairResult{}) {
			t.Fatalf("actor %s: result=%+v err=%v, want an invalid repair", actor.Role, result, err)
		}
		if after := read(); !reflect.DeepEqual(before, after) {
			t.Fatalf("actor %s changed the store:\nbefore=%+v\nafter=%+v", actor.Role, before, after)
		}
	}
	result, err := x.Backend.RepairArtifactMetadata(store.WithWorkspace(repairActor(x.Context), x.Workspace), request)
	if err != nil || !result.WouldChange {
		t.Fatalf("user repair: %+v, %v", result, err)
	}
	after := read()
	if after.Metadata.ContentType != "image/jpeg" || !bytes.Equal(after.Content, content) {
		t.Fatalf("the repaired file is %+v", after.Metadata)
	}
	repairs := func(events []core.Event) (count int) {
		for _, event := range events {
			if event.Kind == "artifact.metadata_repaired" && event.ActorID == "user:repair-operator" && bytes.Contains(event.Payload, []byte(artifact.ID)) {
				count++
			}
		}
		return count
	}
	if repairs(before.Events) != 0 || repairs(after.Events) != 1 {
		t.Fatalf("repair events before=%d after=%d, want 0 and 1", repairs(before.Events), repairs(after.Events))
	}
}
