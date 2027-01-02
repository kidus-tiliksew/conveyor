package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/httpapi"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

// referenceTestFactory is a real HTTP API over a memory store, reached through
// the same client that the commands use.
type referenceTestFactory struct {
	store store.Store
	ctx   context.Context
	api   *planAPI
	// transport lets a test drop or fail one request.
	transport *referenceFaultTransport
}

const referenceTestOwner = "local-operator"

func newReferenceTestFactory(t *testing.T) *referenceTestFactory {
	t.Helper()
	st := store.NewMemory()
	server := httpapi.NewServer(st)
	server.BearerToken = "token"
	server.Workspace = "demo"
	ts := httptest.NewServer(server.Handler())
	t.Cleanup(ts.Close)
	transport := &referenceFaultTransport{next: ts.Client().Transport}
	api := &planAPI{base: ts.URL, token: "token", workspace: "demo", httpClient: &http.Client{Transport: transport}}
	ctx := store.WithWorkspace(store.WithActor(context.Background(), store.SystemActor()), "demo")
	return &referenceTestFactory{store: st, ctx: ctx, api: api, transport: transport}
}

// referenceFaultTransport forwards requests. fail, when set, decides for each
// POST whether to fail it before sending or to drop its answer after sending.
type referenceFaultTransport struct {
	next http.RoundTripper
	mu   sync.Mutex
	fail func(posts int) (before, after bool)
	post int
}

func (t *referenceFaultTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	before, after := false, false
	if request.Method == http.MethodPost {
		t.mu.Lock()
		t.post++
		if t.fail != nil {
			before, after = t.fail(t.post)
		}
		t.mu.Unlock()
	}
	if before {
		return nil, errors.New("connection refused before sending")
	}
	response, err := t.next.RoundTrip(request)
	if err == nil && after {
		response.Body.Close()
		return nil, errors.New("connection reset after sending")
	}
	return response, err
}

func (f *referenceTestFactory) versions(t *testing.T, documentID string) []core.ReferenceDocumentVersion {
	t.Helper()
	versions, err := f.store.ListReferenceDocumentVersions(f.ctx, documentID)
	if err != nil {
		t.Fatal(err)
	}
	return versions
}

func (f *referenceTestFactory) documents(t *testing.T) []core.ReferenceDocument {
	t.Helper()
	documents, err := f.store.ListReferenceDocuments(f.ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	return documents
}

// liveClaim stores a live claim for the server's legacy operator credential at
// stage and returns the order and session.
func (f *referenceTestFactory) liveClaim(t *testing.T, name string, stage core.Stage) (string, string) {
	t.Helper()
	taskID, orderID, session := "ref-task-"+name, "ref-order-"+name, "ref-session-"+name
	task := core.Task{ID: taskID, Workspace: "demo", Repo: "conveyor", State: core.TaskRunning, NextStage: stage, CreatedAt: time.Now()}
	task.SetupContract.VerifyStage = true
	task.ReviewedHeadSHA = strings.Repeat("c", 40)
	if err := f.store.CreateTask(f.ctx, task); err != nil {
		t.Fatal(err)
	}
	plan, err := f.store.CreateSpecVersion(f.ctx, core.SpecVersion{TaskID: taskID, Content: "approved plan"})
	if err != nil {
		t.Fatal(err)
	}
	if err = f.store.ApproveSpecVersion(f.ctx, taskID, plan.Version); err != nil {
		t.Fatal(err)
	}
	if err = f.store.CreateJob(f.ctx, core.Job{ID: orderID, TaskID: taskID, Stage: stage, State: core.JobPending}); err != nil {
		t.Fatal(err)
	}
	if err = storetest.For(f.store).CreateWorkOrder(f.ctx, core.WorkOrder{ID: orderID, TaskID: taskID, JobID: orderID, Stage: stage, State: core.WorkOrderQueued, HeadSHA: task.ReviewedHeadSHA}); err != nil {
		t.Fatal(err)
	}
	if _, err = storetest.For(f.store).ClaimWorkOrder(f.ctx, orderID, core.WorkOrderClaim{SessionID: session, ClientToken: "secret-" + session, ClaimantID: core.TaskRunClaimantID(referenceTestOwner), OwnerUserID: referenceTestOwner, Agent: "codex", Model: "model", Lease: time.Hour, ExecutionTimeout: time.Hour}); err != nil {
		t.Fatal(err)
	}
	return orderID, session
}

func writeReferenceTestFile(t *testing.T, name string, content []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func clearReferenceClaimEnv(t *testing.T) {
	t.Setenv("CONVEYOR_WORK_ORDER_ID", "")
	t.Setenv("CONVEYOR_SESSION_ID", "")
}

// The direct command creates a document and adds a version through the
// existing routes, and prints the ID and version, never the body.
func TestReferencePushCreatesAndSupersedes(t *testing.T) {
	clearReferenceClaimEnv(t)
	f := newReferenceTestFactory(t)
	var out bytes.Buffer
	if err := runReferencePush(t.Context(), f.api, writeReferenceTestFile(t, "guide.md", []byte("# Guide one\n")), "Guide", "", &out); err != nil {
		t.Fatal(err)
	}
	documents := f.documents(t)
	if len(documents) != 1 || out.String() != "published reference document "+documents[0].ID+" version 1\n" {
		t.Fatalf("documents=%+v out=%q", documents, out.String())
	}
	out.Reset()
	if err := runReferencePush(t.Context(), f.api, writeReferenceTestFile(t, "guide.md", []byte("# Guide two\n")), "", documents[0].ID, &out); err != nil {
		t.Fatal(err)
	}
	versions := f.versions(t, documents[0].ID)
	if len(versions) != 2 || versions[0].Content != "# Guide one" || versions[1].SupersedesVersion != 1 || strings.Contains(out.String(), "Guide two") {
		t.Fatalf("versions=%+v out=%q", versions, out.String())
	}
}

// The command refuses bad flags, half a claim, and an oversized file before
// it sends anything, and forwards a whole claim so the server refuses it.
func TestReferencePushRefusals(t *testing.T) {
	clearReferenceClaimEnv(t)
	f := newReferenceTestFactory(t)
	small := writeReferenceTestFile(t, "guide.md", []byte("# Guide\n"))
	exact := writeReferenceTestFile(t, "exact.md", bytes.Repeat([]byte("a"), core.MaxReferenceDocumentBytes))
	over := writeReferenceTestFile(t, "over.md", append(bytes.Repeat([]byte("a"), core.MaxReferenceDocumentBytes), '\n'))
	for _, test := range []struct {
		name, file, docName, documentID string
		env                             [2]string
		wantErr                         string
	}{
		{name: "no target", file: small, wantErr: "exactly one"},
		{name: "both targets", file: small, docName: "Guide", documentID: "ref-x", wantErr: "exactly one"},
		{name: "half a claim", file: small, docName: "Guide", env: [2]string{"order", ""}, wantErr: "both be set"},
		{name: "one byte over before trimming", file: over, docName: "Over", wantErr: "exceeds"},
		{name: "missing document", file: small, documentID: "ref-missing", wantErr: "404"},
	} {
		t.Setenv("CONVEYOR_WORK_ORDER_ID", test.env[0])
		t.Setenv("CONVEYOR_SESSION_ID", test.env[1])
		err := runReferencePush(t.Context(), f.api, test.file, test.docName, test.documentID, &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), test.wantErr) {
			t.Fatalf("%s: err=%v, want %q", test.name, err, test.wantErr)
		}
		if documents := f.documents(t); len(documents) != 0 {
			t.Fatalf("%s: refusal stored %+v", test.name, documents)
		}
	}
	clearReferenceClaimEnv(t)
	if err := runReferencePush(t.Context(), f.api, exact, "Exact", "", &bytes.Buffer{}); err != nil {
		t.Fatalf("exact 2 MiB: %v", err)
	}

	// Every live stage refuses the direct command, for a create and for a
	// new version, and stores nothing.
	existing := f.documents(t)[0]
	for _, stage := range []core.Stage{core.StageSpec, core.StageImplement, core.StageVerify, core.StageReview, core.StageRisk} {
		order, session := f.liveClaim(t, "direct-"+string(stage), stage)
		t.Setenv("CONVEYOR_WORK_ORDER_ID", order)
		t.Setenv("CONVEYOR_SESSION_ID", session)
		for _, target := range [][2]string{{"Claimed " + string(stage), ""}, {"", existing.ID}} {
			err := runReferencePush(t.Context(), f.api, small, target[0], target[1], &bytes.Buffer{})
			if err == nil || planAPIStatus(err) != http.StatusForbidden || !strings.Contains(err.Error(), "named_claim_live") {
				t.Fatalf("%s live claim target=%v err=%v", stage, target, err)
			}
		}
		if documents := f.documents(t); len(documents) != 1 || len(f.versions(t, existing.ID)) != 1 {
			t.Fatalf("%s live claim stored a change: %+v", stage, documents)
		}
	}
}
