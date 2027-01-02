package httpapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/pack"
	"github.com/kidus-tiliksew/conveyor/internal/pipeline"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/testsupport/kitisolation"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

func verificationHTTPFixture(t *testing.T) (*Server, context.Context, string) {
	t.Helper()
	return verificationHTTPFixtureWith(t, nil)
}

// verificationHTTPFixtureWith claims the verify order with the given
// governance snapshot, whose designs become governing pins.
func verificationHTTPFixtureWith(t *testing.T, governance *core.GovernanceSnapshot) (*Server, context.Context, string) {
	t.Helper()
	b := store.NewVolatileBackend()
	t.Cleanup(b.Close)
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	cfg := &config.Config{Workspace: "demo", Repos: []config.Repo{{Name: "repo", URL: "https://github.com/org/repo", GitHub: "org/repo", Base: "main"}}}
	if _, err := b.BootstrapWorkspaceConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	task := core.Task{ID: "verification-http", Workspace: "demo", Repo: "repo", Title: "verification", Branch: "conveyor/http", State: core.TaskRunning, NextStage: core.StageVerify, ReviewedHeadSHA: strings.Repeat("a", 40), CreatedAt: time.Now().UTC()}
	task.SetupContract.VerifyStage = true
	task.SetupContract.MaxBounces = 10
	if err := b.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	job := core.Job{ID: task.ID + "-verify-1", TaskID: task.ID, Stage: core.StageVerify, State: core.JobPending}
	o := core.WorkOrder{ID: job.ID, JobID: job.ID, TaskID: task.ID, Stage: core.StageVerify, State: core.WorkOrderQueued, HeadSHA: task.ReviewedHeadSHA, CreatedAt: task.CreatedAt}
	if _, err := storetest.CreateStageWorkOrder(ctx, b, job, o); err != nil {
		t.Fatal(err)
	}
	if _, err := storetest.ClaimWorkOrder(ctx, b, o.ID, core.WorkOrderClaim{Requirements: verificationHTTPRequirements(), Governance: governance, ClaimantID: core.TaskRunClaimantID("fixture"), SessionID: "session", ClientToken: "token", Lease: time.Hour, ExecutionTimeout: time.Hour}); err != nil {
		t.Fatal(err)
	}
	ctx = withCredentialActor(ctx, core.AuthenticatedCredential{ID: "pat-fixture", OwnerUserID: "fixture", Kind: core.CredentialUser, Scope: core.CredentialScopeUser})
	s := NewServer(b)
	s.Workspace = "demo"
	s.WorkOrders = &workorder.Service{Store: b, ConfigProvider: func(context.Context) (*config.Config, error) { return cfg, nil }}
	return s, ctx, o.ID
}

// verificationHTTPRequirements is the served fixture requirement the verify
// order pins. A review seat of a verify-on task takes it from the verify order
// at its first claim (DEC-185(4)).
func verificationHTTPRequirements() []core.ServedRequirementContext {
	return []core.ServedRequirementContext{{ID: "req-fixture", Version: 1, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Observe", AcceptanceCriteria: []core.AcceptanceCriterion{{ID: "AC-1.1", Statement: "Retain the observation"}}}}}}
}

func verificationRESTCall(s *Server, ctx context.Context, id, name string, args map[string]any) *httptest.ResponseRecorder {
	raw, _ := json.Marshal(args)
	r := httptest.NewRequest(http.MethodPost, "/v1/work-orders/"+id+"/verification/"+name, bytes.NewReader(raw)).WithContext(ctx)
	r.Header.Set("X-Workspace-ID", "demo")
	route := chi.NewRouteContext()
	route.URLParams.Add("id", id)
	route.URLParams.Add("operation", name)
	r = r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, route))
	w := httptest.NewRecorder()
	s.verificationOrder(w, r)
	return w
}
func TestVerificationMCPRESTParityAndScope(t *testing.T) {
	s, ctx, id := verificationHTTPFixture(t)
	base := map[string]any{"workspace_id": "demo", "work_order_id": id, "session_id": "session", "client_token": "token", "request_key": "prepare"}
	request := httptest.NewRequest(http.MethodPost, "/mcp", nil).WithContext(ctx)
	result, err := s.callMCPTool(request, "prepare_verification", base)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := result.(store.VerificationSnapshot)
	response := verificationRESTCall(s, ctx, id, "prepare_verification", base)
	if response.Code != 200 {
		t.Fatalf("REST: %d %s", response.Code, response.Body)
	}
	var rest store.VerificationSnapshot
	if err = json.Unmarshal(response.Body.Bytes(), &rest); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(snapshot, rest) {
		t.Fatal("REST/MCP preparation returned different snapshots")
	}
	// Each transport retries the same immutable command and must return the
	// same receipt, including chunks and standalone artifact finalization.
	parity := func(name string, payload map[string]any) any {
		t.Helper()
		payload["workspace_id"], payload["work_order_id"], payload["session_id"], payload["client_token"] = "demo", id, "session", "token"
		got, err := s.callMCPTool(request, name, payload)
		if err != nil {
			t.Fatalf("MCP %s: %v", name, err)
		}
		response := verificationRESTCall(s, ctx, id, name, payload)
		encoded, _ := json.Marshal(got)
		var left, right any
		json.Unmarshal(encoded, &left)
		json.Unmarshal(response.Body.Bytes(), &right)
		if name == "start_verification_attempt" && response.Code == 200 {
			l, r := left.(map[string]any), right.(map[string]any)
			if l["LaunchAuthorized"] != true || r["LaunchAuthorized"] != false {
				t.Fatal("start receipt replay authorized another launch")
			}
			l["LaunchAuthorized"] = false
		}
		if response.Code != 200 || !reflect.DeepEqual(left, right) {
			t.Fatalf("%s parity: %d %s", name, response.Code, response.Body)
		}
		return got
	}
	contextID := snapshot.Contexts[0].ID
	obligation := parity("register_verification_obligation", map[string]any{"context_id": contextID, "obligation_id": "observe", "description": "Observe fixture", "sources": []any{map[string]any{"document_id": "req-fixture", "version": 1, "section_id": "REQ-1"}}, "observation_procedure": "Read fixture state", "contract": map[string]any{"id": "observe", "kind": "observation", "argv": []string{}, "cwd": ".", "timeout_seconds": 30, "stages": []string{"verify"}, "prerequisites": []any{}, "permissions": []any{}, "inputs": []any{}, "required_assertions": []string{}, "retry_policy": "safe_to_replay", "safety_basis": "read only", "operations": []any{}, "evidence_outputs": []any{map[string]any{"type": "state_observation", "schema_version": 1, "minimum_items": 1}}, "supports": []any{}}}).(store.VerificationReceipt)
	run := parity("start_verification_attempt", map[string]any{"effective_actions": []core.VerificationPermission{}, "coverage": store.VerificationCoverage{ObligationIDs: []string{"observe"}, Justification: "Fixture coverage", Sources: []store.VerificationCoverageSource{{Source: store.VerificationCoverageReference{DocumentID: "req-fixture", Version: 1, SectionID: "REQ-1"}, Disposition: "covered", Explanation: "Current observation covers the fixture", Subjects: []core.VerificationSubject{{Kind: "ordinary", ObligationID: "observe", ContractDigest: obligation.Digest}}}}}, "context_id": contextID, "start_key": "start", "subject": core.VerificationSubject{Kind: "ordinary", ObligationID: "observe", ContractDigest: obligation.Digest}, "environment": core.VerificationEnvironment{Target: "fixture", OS: "unknown", Architecture: "unknown", Runtime: "unknown", Deployment: "unknown"}, "effective_permissions": []any{}, "safe_inputs": map[string]any{}}).(store.VerificationReceipt)
	content := []byte("captured fixture output")
	parity("upload_verification_artifact", map[string]any{"context_id": contextID, "run_id": run.ID, "upload_id": "output", "index": 0, "content": content})
	parity("upload_verification_artifact", map[string]any{"context_id": contextID, "run_id": run.ID, "upload_id": "output", "finalize": map[string]any{"name": "output.txt", "content_type": "text/plain", "size_bytes": len(content), "sha256": fmt.Sprintf("%x", sha256.Sum256(content))}})
	order, err := s.Store.GetWorkOrder(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC().Format(time.RFC3339Nano)
	hash := fmt.Sprintf("%x", sha256.Sum256(content))
	envelope := core.VerificationEvidence{SchemaVersion: 1, ID: "captured-state", SubmissionKey: "captured", Type: "state_observation", CapturedAt: at, CapturedBy: core.VerificationCaptureActor{Identity: "fixture", Kind: "tool", Version: "1", Attribution: "self_reported"}, WorkspaceID: "demo", TaskID: order.TaskID, WorkOrderID: id, WorkOrderAttemptID: order.AttemptID, ContextID: contextID, RunID: run.ID, Subject: core.VerificationSubject{Kind: "ordinary", ObligationID: "observe", ContractDigest: obligation.Digest}, Revisions: snapshot.Contexts[0].Revisions, GoverningPins: snapshot.Contexts[0].GoverningPins, SafeInputs: map[string]json.RawMessage{}, Environment: core.VerificationEnvironment{Target: "fixture", OS: "unknown", Architecture: "unknown", Runtime: "unknown", Deployment: "unknown"}, Artifacts: []core.VerificationArtifactReference{{ArtifactID: hash, SHA256: hash, MediaType: "text/plain"}}, Payload: core.JSONPayload(core.StateObservationPayload{Target: "fixture", Method: "read", CapturedAt: at, Value: core.JSONPayload("observed")})}
	parity("submit_verification_evidence", map[string]any{"context_id": contextID, "run_id": run.ID, "submission_key": "captured", "evidence": []core.VerificationEvidence{envelope}})
	parity("read_verification_evidence", map[string]any{"context_id": contextID, "evidence_id": envelope.ID})
	parity("read_verification_evidence", map[string]any{"context_id": contextID, "evidence_id": envelope.ID, "artifact_id": hash})
	parity("get_evidence_schemas", map[string]any{})

	parity("report_verification_outcome", map[string]any{"context_id": contextID, "run_id": run.ID, "state": "failed", "explanation": "Fixture stopped before observation"})
	parity("get_verification_context", map[string]any{"context_id": contextID})
	parity("get_verification_publication", map[string]any{"context_id": contextID})

	for _, name := range []string{"prepare_verification_operation", "reconcile_verification_operation", "submit_verification", "get_verification_context", "get_verification_publication", "register_verification_obligation", "start_verification_attempt", "report_verification_outcome", "submit_verification_evidence", "upload_verification_artifact", "read_verification_evidence", "prepare_verification"} {
		t.Run(name, func(t *testing.T) {
			typed := workorder.VerificationRequestType(name)
			raw, _ := json.Marshal(typed)
			args := map[string]any{}
			json.Unmarshal(raw, &args)
			// Supply the required shape while testing that scope refusal precedes any
			// inspection or mutation of the named verification record.
			args["workspace_id"], args["work_order_id"], args["session_id"], args["client_token"] = "demo", id, "session", "token"
			if name == "prepare_verification" {
				args["request_key"] = "prepare"
			}
			if _, ok := args["context_id"]; ok {
				args["context_id"] = snapshot.Contexts[0].ID
			}
			for _, field := range []string{"workspace_id", "work_order_id", "session_id", "client_token"} {
				invalid := map[string]any{}
				for k, v := range args {
					invalid[k] = v
				}
				invalid[field] = "foreign"
				_, err := s.callMCPTool(request, name, invalid)
				// Foreign requests always fail without returning record content.
				if !errors.Is(err, store.ErrVerificationAccess) {
					t.Fatalf("%s: %v", field, err)
				}
				response := verificationRESTCall(s, ctx, id, name, invalid)
				if response.Code < 400 || strings.Contains(response.Body.String(), snapshot.Contexts[0].ID) {
					t.Fatalf("REST %s disclosed content: %d %s", field, response.Code, response.Body)
				}
			}
		})
	}
	unknown := map[string]any{}
	for k, v := range base {
		unknown[k] = v
	}
	unknown["authority"] = true
	if _, err = s.callMCPTool(request, "prepare_verification", unknown); !errors.Is(err, store.ErrVerificationInvalid) {
		t.Fatalf("unknown field: %v", err)
	}
}
func TestVerificationToolSchemasMatchRequestTypes(t *testing.T) {
	for _, tool := range verificationMCPTools() {
		name := tool["name"].(string)
		schema := tool["inputSchema"].(map[string]any)
		props := schema["properties"].(map[string]any)
		expected := core.VerificationJSONSchema(reflect.TypeOf(workorder.VerificationRequestType(name)))["properties"].(map[string]any)
		for field, shape := range expected {
			published := props[field]
			// Descriptions annotate the published mapping (component-verification-service); shape must match.
			if annotated, ok := published.(map[string]any); ok {
				published = map[string]any{}
				for k, v := range annotated {
					if k != "description" {
						published.(map[string]any)[k] = v
					}
				}
			}
			if !reflect.DeepEqual(published, shape) {
				t.Fatalf("%s field %s schema drift", name, field)
			}
		}
		if schema["additionalProperties"] != false {
			t.Fatalf("%s accepts unknown fields", name)
		}
		// Reads keep session_id and client_token optional for member reads,
		// and their descriptions state that a claim read needs both
		// (component-verification-service).
		if verificationRead(name) && name != "get_evidence_schemas" {
			if !strings.Contains(tool["description"].(string), verificationClaimReadCredentials) {
				t.Fatalf("%s description omits the claim-read credential rule", name)
			}
			for _, field := range []string{"session_id", "client_token"} {
				if slices.Contains(schema["required"].([]string), field) {
					t.Fatalf("%s requires %s, which refuses member reads", name, field)
				}
				if description, _ := props[field].(map[string]any)["description"].(string); !strings.Contains(description, "claim-bound read") {
					t.Fatalf("%s field %s lacks the claim-read description", name, field)
				}
			}
		}
	}
}

func TestVerificationSealedReviewSurfaceReads(t *testing.T) {
	s, ctx, id := verificationHTTPFixture(t)
	request := httptest.NewRequest(http.MethodPost, "/mcp", nil).WithContext(ctx)
	prepare := func(key string) store.VerificationSnapshot {
		result, err := s.callMCPTool(request, "prepare_verification", map[string]any{"workspace_id": "demo", "work_order_id": id, "session_id": "session", "client_token": "token", "request_key": key})
		if err != nil {
			t.Fatal(err)
		}
		return result.(store.VerificationSnapshot)
	}
	sealed, unsealed := prepare("sealed"), prepare("unsealed")
	order, err := s.Store.GetWorkOrder(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	access := store.VerificationAccess{TaskID: order.TaskID, WorkOrderID: id, WorkOrderAttemptID: order.AttemptID, ClientToken: "token", Claim: core.WorkOrderClaimIdentity{ClaimantID: core.TaskRunClaimantID("fixture"), SessionID: "session"}}
	sealed.Contexts[0] = storetest.SealEmptyVerificationFixture(t, ctx, s.Store.(store.VerificationStore), access, sealed.Contexts[0], "REQ-1")
	job := core.Job{ID: order.TaskID + "-review-1", TaskID: order.TaskID, Stage: core.StageReview, State: core.JobPending}
	review := core.WorkOrder{ID: job.ID, JobID: job.ID, TaskID: order.TaskID, Stage: core.StageReview, ReviewRound: 1, ReviewSeat: 1, HeadSHA: order.HeadSHA, State: core.WorkOrderQueued, CreatedAt: time.Now().UTC()}
	if err = storetest.CreateReviewRound(ctx, s.Store, order.TaskID, []core.Job{job}, []core.WorkOrder{review}); err != nil {
		t.Fatal(err)
	}
	if _, err = storetest.ClaimWorkOrder(ctx, s.Store, review.ID, core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID("reviewer"), SessionID: "review-session", ClientToken: "review-token", Lease: time.Hour, ExecutionTimeout: time.Hour}); err != nil {
		t.Fatal(err)
	}
	ctx = withCredentialActor(ctx, core.AuthenticatedCredential{ID: "pat-reviewer", OwnerUserID: "reviewer", Kind: core.CredentialUser, Scope: core.CredentialScopeUser})
	request = request.WithContext(ctx)
	for _, vc := range []store.VerificationContext{sealed.Contexts[0], unsealed.Contexts[0]} {
		for _, name := range []string{"get_verification_context", "get_verification_publication"} {
			args := map[string]any{"workspace_id": "demo", "work_order_id": review.ID, "session_id": "review-session", "client_token": "review-token", "context_id": vc.ID}
			_, err = s.callMCPTool(request, name, args)
			response := verificationRESTCall(s, ctx, review.ID, name, args)
			if vc.ID == sealed.Contexts[0].ID {
				if err != nil || response.Code != 200 {
					t.Fatalf("sealed %s: %v, HTTP %d", name, err, response.Code)
				}
			} else if !errors.Is(err, store.ErrVerificationAccess) || response.Code != 404 || strings.Contains(response.Body.String(), vc.ID) {
				t.Fatalf("unsealed %s disclosed context: %v HTTP %d", name, err, response.Code)
			}
		}
	}
}

func TestVerificationOperationToolsAndSealing(t *testing.T) {
	s, ctx, id := verificationHTTPFixture(t)
	request := httptest.NewRequest(http.MethodPost, "/mcp", nil).WithContext(ctx)
	invoke := func(name string, input any) (any, map[string]any, error) {
		args := map[string]any{}
		if err := json.Unmarshal(core.JSONPayload(input), &args); err != nil {
			t.Fatal(err)
		}
		args["workspace_id"], args["work_order_id"], args["session_id"], args["client_token"] = "demo", id, "session", "token"
		out, err := s.callMCPTool(request, name, args)
		return out, args, err
	}
	out, _, err := invoke("prepare_verification", workorder.VerificationPrepareRequest{RequestKey: "operation"})
	if err != nil {
		t.Fatal(err)
	}
	vc := out.(store.VerificationSnapshot).Contexts[0]
	contract := verification.Exercise{ID: "mutate", Kind: "script", Argv: []string{"fixture"}, TimeoutSeconds: 30, RequiredAssertions: []verification.Assertion{}, RetryPolicy: "reconciliation_required", Operations: []verification.Operation{{ID: "step", TargetBinding: "fixture"}}}
	out, _, err = invoke("register_verification_obligation", workorder.VerificationObligationRequest{ContextID: vc.ID, ObligationID: "mutate", Description: "Fixture action", Sources: []workorder.VerificationSource{{DocumentID: "req-fixture", Version: 1, SectionID: "REQ-1"}}, Contract: contract})
	if err != nil {
		t.Fatal(err)
	}
	subject := core.VerificationSubject{Kind: "ordinary", ObligationID: "mutate", ContractDigest: out.(store.VerificationReceipt).Digest}
	coverage := store.VerificationCoverage{ObligationIDs: []string{"mutate"}, Justification: "Fixture source is covered", Sources: []store.VerificationCoverageSource{{Source: store.VerificationCoverageReference{DocumentID: "req-fixture", Version: 1, SectionID: "REQ-1"}, Disposition: "covered", Explanation: "Declared fixture action", Subjects: []core.VerificationSubject{subject}}}}
	out, _, err = invoke("start_verification_attempt", workorder.VerificationStartRequest{EffectiveActions: []core.VerificationPermission{}, ContextID: vc.ID, StartKey: "operation-run", Subject: subject, Environment: core.VerificationEnvironment{Target: "fixture", OS: "unknown", Architecture: "unknown", Runtime: "unknown", Deployment: "unknown"}, EffectivePermissions: []verification.Permission{}, SafeInputs: map[string]json.RawMessage{}, Coverage: coverage})
	if err != nil {
		t.Fatal(err)
	}
	run := out.(store.VerificationReceipt).ID
	operation := workorder.VerificationOperationRequest{ContextID: vc.ID, RunID: run, Action: "prepare", Key: "logical-action", StepID: "step", Target: "fixture", InputDigest: fmt.Sprintf("%x", sha256.Sum256([]byte("{}")))}
	out, args, err := invoke("prepare_verification_operation", operation)
	if err != nil {
		t.Fatal(err)
	}
	op := out.(store.VerificationReceipt)
	if response := verificationRESTCall(s, ctx, id, "prepare_verification_operation", args); response.Code != 200 {
		t.Fatal(response.Body.String())
	}
	operation = workorder.VerificationOperationRequest{ContextID: vc.ID, RunID: run, Action: "dispatching", OperationID: op.ID, Source: "runner", CapturedAt: time.Now().UTC()}
	out, args, err = invoke("prepare_verification_operation", operation)
	if err != nil || !out.(store.VerificationReceipt).DispatchAuthorized {
		t.Fatalf("dispatch: %v", err)
	}
	response := verificationRESTCall(s, ctx, id, "prepare_verification_operation", args)
	var receipt store.VerificationReceipt
	if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &receipt) != nil || receipt.DispatchAuthorized {
		t.Fatal("REST replay authorized another provider call")
	}
	if _, _, err = invoke("report_verification_outcome", workorder.VerificationOutcomeRequest{ContextID: vc.ID, RunID: run, State: "failed", Explanation: "Provider acknowledgement lost"}); err != nil {
		t.Fatal(err)
	}
	reconcile := workorder.VerificationReconcileRequest{ContextID: vc.ID, OperationID: op.ID, Outcome: "applied", Source: "provider inspection", CapturedAt: time.Now().UTC(), ProviderReference: "https://user:password@provider.test/resource?token=private"}
	out, args, err = invoke("reconcile_verification_operation", reconcile)
	if err != nil || out.(store.VerificationReceipt).DispatchAuthorized {
		t.Fatalf("reconciliation: %v", err)
	}
	if response = verificationRESTCall(s, ctx, id, "reconcile_verification_operation", args); response.Code != 200 {
		t.Fatal(response.Body.String())
	}
	_, args, err = invoke("submit_verification", workorder.VerificationSubmitRequest{ContextID: vc.ID, Outcome: "succeeded", Coverage: coverage})
	if !errors.Is(err, store.ErrVerificationState) {
		t.Fatalf("incomplete result sealed: %v", err)
	}
	if response = verificationRESTCall(s, ctx, id, "submit_verification", args); response.Code == 200 {
		t.Fatal("REST accepted incomplete result")
	}
	for _, name := range []string{"prepare_verification_operation", "reconcile_verification_operation", "submit_verification"} {
		if mcpCapabilities[name] != core.CapabilityClaimWork {
			t.Fatalf("%s gained operator capability", name)
		}
		_, _, err = invoke(name, map[string]any{"context_id": vc.ID, "actor": "user:forged", "operate_gates": true})
		if !errors.Is(err, store.ErrVerificationInvalid) {
			t.Fatalf("%s accepted forged fields: %v", name, err)
		}
	}
}

func TestVerificationOperationPrepareMismatchSurfaces(t *testing.T) {
	s, ctx, id := verificationHTTPFixture(t)
	request := httptest.NewRequest(http.MethodPost, "/mcp", nil).WithContext(ctx)
	invoke := func(name string, input any) (any, map[string]any, error) {
		args := map[string]any{}
		if err := json.Unmarshal(core.JSONPayload(input), &args); err != nil {
			t.Fatal(err)
		}
		args["workspace_id"], args["work_order_id"], args["session_id"], args["client_token"] = "demo", id, "session", "token"
		out, err := s.callMCPTool(request, name, args)
		return out, args, err
	}
	out, _, err := invoke("prepare_verification", workorder.VerificationPrepareRequest{RequestKey: "mismatch"})
	if err != nil {
		t.Fatal(err)
	}
	vc := out.(store.VerificationSnapshot).Contexts[0]
	contract := verification.Exercise{ID: "mutate", Kind: "script", Argv: []string{"fixture"}, TimeoutSeconds: 30, RequiredAssertions: []verification.Assertion{}, RetryPolicy: "reconciliation_required", Operations: []verification.Operation{{ID: "step", TargetBinding: "fixture"}, {ID: "other", TargetBinding: "fixture"}}}
	out, _, err = invoke("register_verification_obligation", workorder.VerificationObligationRequest{ContextID: vc.ID, ObligationID: "mutate", Description: "Fixture action", Sources: []workorder.VerificationSource{{DocumentID: "req-fixture", Version: 1, SectionID: "REQ-1"}}, Contract: contract})
	if err != nil {
		t.Fatal(err)
	}
	subject := core.VerificationSubject{Kind: "ordinary", ObligationID: "mutate", ContractDigest: out.(store.VerificationReceipt).Digest}
	coverage := store.VerificationCoverage{ObligationIDs: []string{"mutate"}, Justification: "Fixture source is covered", Sources: []store.VerificationCoverageSource{{Source: store.VerificationCoverageReference{DocumentID: "req-fixture", Version: 1, SectionID: "REQ-1"}, Disposition: "covered", Explanation: "Declared fixture action", Subjects: []core.VerificationSubject{subject}}}}
	emptyDigest := fmt.Sprintf("%x", sha256.Sum256([]byte("{}")))
	out, _, err = invoke("start_verification_attempt", workorder.VerificationStartRequest{EffectiveActions: []core.VerificationPermission{}, ContextID: vc.ID, StartKey: "mismatch-run", Subject: subject, Environment: core.VerificationEnvironment{Target: "fixture", OS: "unknown", Architecture: "unknown", Runtime: "unknown", Deployment: "unknown"}, EffectivePermissions: []verification.Permission{}, SafeInputs: map[string]json.RawMessage{}, Coverage: coverage})
	if err != nil {
		t.Fatal(err)
	}
	run := out.(store.VerificationReceipt).ID
	if _, _, err = invoke("prepare_verification_operation", workorder.VerificationOperationRequest{ContextID: vc.ID, RunID: run, Action: "prepare", Key: "owned-key", StepID: "step", Target: "fixture", InputDigest: emptyDigest}); err != nil {
		t.Fatal(err)
	}
	order, err := s.Store.GetWorkOrder(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	refuse := func(input workorder.VerificationOperationRequest, code, field string, class error) {
		t.Helper()
		before, listErr := s.Store.ListEvents(ctx, order.TaskID)
		if listErr != nil {
			t.Fatal(listErr)
		}
		_, args, mcpErr := invoke("prepare_verification_operation", input)
		var refusal *store.VerificationRefusal
		if !errors.As(mcpErr, &refusal) || refusal.Code != code || refusal.Field != field || refusal.Rule == "" || refusal.Remedy == "" || !errors.Is(mcpErr, class) || !strings.Contains(mcpErr.Error(), code+" at "+field+": ") {
			t.Fatalf("MCP %s: %v, want %s at %s", code, mcpErr, code, field)
		}
		response := verificationRESTCall(s, ctx, id, "prepare_verification_operation", args)
		body, ok := decodeVerificationRESTRefusal(response, refusal)
		if response.Code != http.StatusConflict || !ok || body.Code != code || body.Field != field {
			t.Fatalf("REST %s: %d %s", code, response.Code, response.Body)
		}
		after, listErr := s.Store.ListEvents(ctx, order.TaskID)
		if listErr != nil || !reflect.DeepEqual(before, after) {
			t.Fatalf("%s refusal wrote events", code)
		}
	}
	refuse(workorder.VerificationOperationRequest{ContextID: vc.ID, RunID: run, Action: "prepare", Key: "digest-key", StepID: "step", Target: "fixture", InputDigest: fmt.Sprintf("%x", sha256.Sum256([]byte(`{"note":true}`)))}, store.VerificationCodeOperationAttemptInputMismatch, "input_digest", store.ErrVerificationConflict)
	refuse(workorder.VerificationOperationRequest{ContextID: vc.ID, RunID: run, Action: "prepare", Key: "owned-key", StepID: "other", Target: "fixture", InputDigest: emptyDigest}, store.VerificationCodeOperationIdentityMismatch, "key", store.ErrVerificationConflict)
	refuse(workorder.VerificationOperationRequest{ContextID: vc.ID, RunID: run, Action: "prepare", Key: "owned-key", StepID: "step", Target: "fixture", InputDigest: emptyDigest, IdempotencyScope: "changed-scope", IdempotencyValidUntil: time.Now().UTC().Add(time.Hour)}, store.VerificationCodeOperationPolicyMismatch, "key", store.ErrVerificationConflict)
	refuse(workorder.VerificationOperationRequest{ContextID: vc.ID, RunID: run, Action: "prepare", Key: "other-key", StepID: "step", Target: "fixture", InputDigest: emptyDigest}, store.VerificationCodeOperationUnresolved, "step_id", store.ErrVerificationState)
	wrongRun := workorder.VerificationOperationRequest{ContextID: vc.ID, RunID: "missing-run", Action: "prepare", Key: "owned-key", StepID: "step", Target: "fixture", InputDigest: emptyDigest}
	_, args, mcpErr := invoke("prepare_verification_operation", wrongRun)
	var refusal *store.VerificationRefusal
	if !errors.Is(mcpErr, store.ErrVerificationAccess) || errors.As(mcpErr, &refusal) {
		t.Fatalf("wrong run MCP: %v", mcpErr)
	}
	response := verificationRESTCall(s, ctx, id, "prepare_verification_operation", args)
	if response.Code != http.StatusNotFound || strings.TrimSpace(response.Body.String()) != "verification access refused" || strings.Contains(response.Body.String(), "verification_operation_") {
		t.Fatalf("wrong run REST: %d %s", response.Code, response.Body)
	}
}

func TestVerificationNoKitSubmissionSurface(t *testing.T) {
	s, ctx, id := verificationHTTPFixture(t)
	order, err := s.Store.GetWorkOrder(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	access := store.VerificationAccess{TaskID: order.TaskID, WorkOrderID: id, WorkOrderAttemptID: order.AttemptID, ClientToken: "token", Claim: core.WorkOrderClaimIdentity{ClaimantID: core.TaskRunClaimantID("fixture"), SessionID: "session"}}
	vc := store.VerificationContext{Revisions: []core.VerificationRevision{{Repository: "repo", RemoteIdentity: "https://github.com/org/repo", SHA: order.HeadSHA}}, GoverningPins: []core.VerificationPin{{Kind: "requirement", DocumentID: "req-fixture", Version: 1}}, Discovery: []json.RawMessage{core.JSONPayload(map[string]any{"repository": "repo", "revision": order.HeadSHA, "state": "no_manifest"})}}
	selected := &store.VerificationSelection{Receipt: verification.SelectionReceipt{SchemaVersion: 1, Stage: "verify", ContextPins: []verification.Pin{{Kind: "requirement", DocumentID: "req-fixture", Version: 1}}, Kits: []verification.KitReceipt{}}, Subjects: []store.VerificationSubjectContract{}}
	created, err := s.Store.(store.VerificationStore).ApplyVerification(ctx, store.VerificationCommand{Kind: store.VerificationCreateContext, Key: "no-kit-surface", Access: access, Context: &vc, Selection: selected})
	if err != nil {
		t.Fatal(err)
	}
	coverage := store.VerificationCoverage{ObligationIDs: []string{}, Justification: "Empty fixture scope", Sources: []store.VerificationCoverageSource{{Source: store.VerificationCoverageReference{DocumentID: "req-fixture", Version: 1, SectionID: "REQ-1"}, Disposition: "not_applicable", Explanation: "No check applies to this fixture", Subjects: []core.VerificationSubject{}}}}
	args := map[string]any{"workspace_id": "demo", "work_order_id": id, "session_id": "session", "client_token": "token", "context_id": created.ID, "outcome": "succeeded", "coverage": coverage}
	request := httptest.NewRequest(http.MethodPost, "/mcp", nil).WithContext(ctx)
	if _, err = s.callMCPTool(request, "submit_verification", args); err != nil {
		t.Fatal(err)
	}
	if response := verificationRESTCall(s, ctx, id, "submit_verification", args); response.Code != 200 {
		t.Fatal(response.Body.String())
	}
	task, err := s.Store.GetTask(ctx, order.TaskID)
	if err != nil || task.NextStage != core.StageReview {
		t.Fatal("submission did not advance to review")
	}
}

// The recover route decodes its verification object strictly: the former
// single-attempt object, an unknown or duplicate field, and a dispositions
// value that is not a list are invalid requests, and a well-formed object from
// a caller without operate_gates is refused before any change
// (component-verification-service invariant 45; DEC-133(1)).
func TestVerificationRecoveryStrictAndWorkerRefusal(t *testing.T) {
	s, ctx, id := verificationHTTPFixture(t)
	before, err := s.Store.ListEvents(ctx, "verification-http")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		body   string
		status int
	}{
		{`{"request_id":"r","verification":{"actor":"user:forged"}}`, 400},
		{`{"request_id":"r","request_id":"other"}`, 400},
		{`{"request_id":"r"} {"direction":"other"}`, 400},
		// The former single-attempt object is refused as an invalid request
		// (component-verification-service invariant 45; DEC-133(1)).
		{`{"request_id":"r","verification":{"context_id":"context","run_id":"run","operation_ids":[],"input_digest":"digest","disposition":"not_applied","reason":"operator claim"}}`, 400},
		{`{"request_id":"r","verification":{"reason":"operator claim","disposition":"applied","dispositions":[]}}`, 400},
		{`{"request_id":"r","verification":{"reason":"operator claim","dispositions":[{"context_id":"context","run_id":"run","operation_ids":[],"input_digest":"digest","disposition":"applied","reason":"entry reason"}]}}`, 400},
		{`{"request_id":"r","verification":{"reason":"operator claim","dispositions":[{"context_id":"context","run_id":"run","run_id":"other","operation_ids":[],"input_digest":"digest","disposition":"applied"}]}}`, 400},
		{`{"request_id":"r","verification":{"reason":"operator claim","dispositions":{"context_id":"context"}}}`, 400},
		{`{"request_id":"r","verification":{"reason":"operator claim","dispositions":[{"context_id":"context","run_id":"run","operation_ids":[],"input_digest":"digest","disposition":"not_applied"}]}}`, 409},
	} {
		route := chi.NewRouteContext()
		route.URLParams.Add("id", id)
		request := httptest.NewRequest(http.MethodPost, "/v1/work-orders/"+id+"/recover", strings.NewReader(tc.body)).WithContext(context.WithValue(ctx, chi.RouteCtxKey, route))
		response := httptest.NewRecorder()
		s.recoverWorkOrder(response, request)
		if response.Code != tc.status {
			t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
		}
	}
	after, err := s.Store.ListEvents(ctx, "verification-http")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatal("refused recovery changed events")
	}
}

// component-verification-service: one remedy over REST and MCP, then a pre-execution checkpoint.
func TestVerificationCheckpointRemedyAndMissingGrant(t *testing.T) {
	s, ctx, id := verificationHTTPFixture(t)
	request := httptest.NewRequest(http.MethodPost, "/mcp", nil).WithContext(ctx)
	invoke := func(name string, input any) (any, map[string]any, error) {
		args := map[string]any{}
		if err := json.Unmarshal(core.JSONPayload(input), &args); err != nil {
			t.Fatal(err)
		}
		args["workspace_id"], args["work_order_id"], args["session_id"], args["client_token"] = "demo", id, "session", "token"
		out, err := s.callMCPTool(request, name, args)
		return out, args, err
	}
	for _, tool := range verificationMCPTools() {
		if tool["name"] != "submit_verification" {
			continue
		}
		props := tool["inputSchema"].(map[string]any)["properties"].(map[string]any)
		if !strings.Contains(tool["description"].(string), store.VerificationOutcomeMapping) || props["required_action"] == nil || props["outcome"].(map[string]any)["description"] != store.VerificationOutcomeMapping {
			t.Fatal("submit_verification does not publish the outcome mapping")
		}
	}
	order, err := s.Store.GetWorkOrder(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	access := store.VerificationAccess{TaskID: order.TaskID, WorkOrderID: id, WorkOrderAttemptID: order.AttemptID, ClientToken: "token", Claim: core.WorkOrderClaimIdentity{ClaimantID: core.TaskRunClaimantID("fixture"), SessionID: "session"}}
	vc := store.VerificationContext{Revisions: []core.VerificationRevision{{Repository: "repo", RemoteIdentity: "https://github.com/org/repo", SHA: order.HeadSHA}}, GoverningPins: []core.VerificationPin{{Kind: "requirement", DocumentID: "req-fixture", Version: 1}}, Discovery: []json.RawMessage{core.JSONPayload(map[string]any{"repository": "repo", "revision": order.HeadSHA, "state": "no_manifest"})}}
	selected := &store.VerificationSelection{Receipt: verification.SelectionReceipt{SchemaVersion: 1, Stage: "verify", ContextPins: []verification.Pin{{Kind: "requirement", DocumentID: "req-fixture", Version: 1}}, Kits: []verification.KitReceipt{}}, Subjects: []store.VerificationSubjectContract{}}
	created, err := s.Store.(store.VerificationStore).ApplyVerification(ctx, store.VerificationCommand{Kind: store.VerificationCreateContext, Key: "checkpoint-surface", Access: access, Context: &vc, Selection: selected})
	if err != nil {
		t.Fatal(err)
	}
	vc.ID = created.ID
	contract := verification.Exercise{ID: "network", Kind: "script", Argv: []string{"fixture"}, TimeoutSeconds: 30, RequiredAssertions: []verification.Assertion{}, RetryPolicy: "safe_to_replay", SafetyBasis: "read-only", Permissions: []verification.Permission{{Kind: "network", TargetBinding: "fixture"}}}
	out, _, err := invoke("register_verification_obligation", workorder.VerificationObligationRequest{ContextID: vc.ID, ObligationID: "network", Description: "Needs network", Sources: []workorder.VerificationSource{{DocumentID: "req-fixture", Version: 1, SectionID: "REQ-1"}}, Contract: contract})
	if err != nil {
		t.Fatal(err)
	}
	subject := core.VerificationSubject{Kind: "ordinary", ObligationID: "network", ContractDigest: out.(store.VerificationReceipt).Digest}
	coverage := store.VerificationCoverage{ObligationIDs: []string{"network"}, Justification: "Fixture source is covered", Sources: []store.VerificationCoverageSource{{Source: store.VerificationCoverageReference{DocumentID: "req-fixture", Version: 1, SectionID: "REQ-1"}, Disposition: "covered", Explanation: "Declared fixture check", Subjects: []core.VerificationSubject{subject}}}}
	events, err := s.Store.ListEvents(ctx, "verification-http")
	if err != nil {
		t.Fatal(err)
	}
	for _, outcome := range []string{"blocked", "waiting", "failed"} {
		_, args, err := invoke("submit_verification", workorder.VerificationSubmitRequest{ContextID: vc.ID, Outcome: outcome, Coverage: coverage, Feedback: "missing local binding", RequiredAction: "add the network binding"})
		var remedy *store.VerificationRemedyError
		if !errors.As(err, &remedy) || remedy.Code != "verification_outcome_unsupported" || !strings.Contains(err.Error(), "report_verification_outcome.state") {
			t.Fatalf("MCP %s: %v", outcome, err)
		}
		response := verificationRESTCall(s, ctx, id, "submit_verification", args)
		var body verificationRESTRefusal
		if response.Code != http.StatusBadRequest || json.Unmarshal(response.Body.Bytes(), &body) != nil || body.Code != "verification_outcome_unsupported" || body.Error != body.Code || body.Remedy != store.VerificationOutcomeRemedy || strings.Contains(response.Body.String(), vc.ID) {
			t.Fatalf("REST %s: %d %s", outcome, response.Code, response.Body)
		}
		args["session_id"] = "foreign"
		if response = verificationRESTCall(s, ctx, id, "submit_verification", args); response.Code != http.StatusNotFound || strings.Contains(response.Body.String(), "verification_outcome_unsupported") {
			t.Fatalf("foreign scope received the remedy: %d %s", response.Code, response.Body)
		}
	}
	_, args, err := invoke("submit_verification", workorder.VerificationSubmitRequest{ContextID: vc.ID, Outcome: "operator_action_required", Coverage: coverage, Feedback: "missing local binding"})
	var remedy *store.VerificationRemedyError
	if !errors.As(err, &remedy) || remedy.Code != "verification_checkpoint_incomplete" {
		t.Fatalf("incomplete checkpoint: %v", err)
	}
	after, err := s.Store.ListEvents(ctx, "verification-http")
	if err != nil || len(after) != len(events) {
		t.Fatal("refused outcomes wrote events")
	}
	args["required_action"] = "Add the network binding to the local kit_permissions, then recover the verify order."
	response := verificationRESTCall(s, ctx, id, "submit_verification", args)
	var receipt store.VerificationReceipt
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &receipt) != nil || receipt.State != "operator_action_required" {
		t.Fatalf("REST checkpoint: %d %s", response.Code, response.Body)
	}
	order, err = s.Store.GetWorkOrder(ctx, id)
	if err != nil || order.State != core.WorkOrderQueued || !order.RetrySuppressed || order.Checkpoint == nil || order.Checkpoint.Verification == nil || order.Checkpoint.Verification.ContextID != vc.ID || len(order.Checkpoint.Verification.Grounds) != 1 || order.Checkpoint.Verification.Grounds[0].Kind != store.VerificationGroundAdmissionRefused || order.Checkpoint.Verification.Grounds[0].ServerVerified || order.VerificationContextID != "" {
		t.Fatalf("checkpoint order = %+v", order)
	}
	task, err := s.Store.GetTask(ctx, order.TaskID)
	if err != nil || task.NextStage != core.StageVerify {
		t.Fatal("checkpoint left verify")
	}
	if receipt.NextStage != "verify" || len(receipt.Grounds) != 1 {
		t.Fatalf("checkpoint receipt = %+v", receipt)
	}
	// component-verification-service: the task activity projection keeps the context reference.
	views, err := s.checkpointWorkOrderViews(ctx, []core.WorkOrder{order}, nil)
	if err != nil {
		t.Fatal(err)
	}
	projected, _ := json.Marshal(views[0])
	if !strings.Contains(string(projected), `"verification":{"context_id":"`+vc.ID+`"`) || !strings.Contains(string(projected), `"kind":"admission_refused"`) {
		t.Fatalf("activity projection dropped the checkpoint reference: %s", projected)
	}
	// component-verification-service: the retained claim replays after release.
	events, err = s.Store.ListEvents(ctx, "verification-http")
	if err != nil {
		t.Fatal(err)
	}
	out, err = s.callMCPTool(request, "submit_verification", args)
	if err != nil || !reflect.DeepEqual(out, receipt) {
		t.Fatalf("MCP replay = %+v, %v", out, err)
	}
	if response = verificationRESTCall(s, ctx, id, "submit_verification", args); response.Code != http.StatusOK {
		t.Fatalf("REST replay: %d %s", response.Code, response.Body)
	}
	for name, mutate := range map[string]func(map[string]any){
		"changed":       func(a map[string]any) { a["required_action"] = "different act" },
		"stale session": func(a map[string]any) { a["session_id"] = "stale" },
		"wrong token":   func(a map[string]any) { a["client_token"] = "wrong" },
		"unsupported":   func(a map[string]any) { a["outcome"] = "blocked" },
	} {
		changed := map[string]any{}
		for k, v := range args {
			changed[k] = v
		}
		mutate(changed)
		response = verificationRESTCall(s, ctx, id, "submit_verification", changed)
		if response.Code == http.StatusOK || strings.Contains(response.Body.String(), "verification_outcome_unsupported") {
			t.Fatalf("%s replay: %d %s", name, response.Code, response.Body)
		}
	}
	after, err = s.Store.ListEvents(ctx, "verification-http")
	if err != nil || len(after) != len(events) {
		t.Fatal("checkpoint replays wrote events")
	}
}

// noEligibleKitFixture is a claimed verify order with an approved plan whose
// done criterion DC-1 a verifier can cite (component-verification-service v6).
type noEligibleKitFixture struct {
	t     *testing.T
	s     *Server
	ctx   context.Context
	id    string
	order core.WorkOrder
	plan  core.SpecVersion
}

func newNoEligibleKitFixture(t *testing.T) *noEligibleKitFixture {
	t.Helper()
	s, ctx, id := verificationHTTPFixture(t)
	order, err := s.Store.GetWorkOrder(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	b := s.Store.(store.Backend)
	plan, err := b.CreateSpecVersion(ctx, core.SpecVersion{TaskID: order.TaskID, Content: "## Done criteria\n\n1. **DC-1 — Fixture.** The fixture records the operator decision.\n", Acceptance: json.RawMessage(`[]`), Decomposition: json.RawMessage(`[]`)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = b.ApproveSpecVersionAndMaterialize(ctx, order.TaskID, plan.Version); err != nil {
		t.Fatal(err)
	}
	return &noEligibleKitFixture{t: t, s: s, ctx: ctx, id: id, order: order, plan: plan}
}

func (f *noEligibleKitFixture) access() store.VerificationAccess {
	return store.VerificationAccess{TaskID: f.order.TaskID, WorkOrderID: f.id, WorkOrderAttemptID: f.order.AttemptID, ClientToken: "token", Claim: core.WorkOrderClaimIdentity{ClaimantID: core.TaskRunClaimantID("fixture"), SessionID: "session"}}
}

// context records discovery as the service would after GitHub App discovery.
func (f *noEligibleKitFixture) context(key, state string, kits []verification.KitReceipt, diagnostics []verification.Diagnostic) string {
	f.t.Helper()
	vc := store.VerificationContext{Revisions: []core.VerificationRevision{{Repository: "repo", RemoteIdentity: "https://github.com/org/repo", SHA: f.order.HeadSHA}}, GoverningPins: []core.VerificationPin{{Kind: "requirement", DocumentID: "req-fixture", Version: 1}}, Discovery: []json.RawMessage{core.JSONPayload(map[string]any{"repository": "repo", "revision": f.order.HeadSHA, "state": state})}}
	selected := &store.VerificationSelection{Receipt: verification.SelectionReceipt{SchemaVersion: 1, Stage: "verify", ContextPins: []verification.Pin{{Kind: "requirement", DocumentID: "req-fixture", Version: 1}}, Kits: kits, Diagnostics: diagnostics}, Subjects: []store.VerificationSubjectContract{}}
	created, err := f.s.Store.(store.VerificationStore).ApplyVerification(f.ctx, store.VerificationCommand{Kind: store.VerificationCreateContext, Key: key, Access: f.access(), Context: &vc, Selection: selected})
	if err != nil {
		f.t.Fatalf("context %s: %v", key, err)
	}
	return created.ID
}

// call invokes one tool over MCP and the same arguments over REST.
func (f *noEligibleKitFixture) call(name string, input any, rest bool) (map[string]any, error, *httptest.ResponseRecorder) {
	f.t.Helper()
	args := map[string]any{}
	if err := json.Unmarshal(core.JSONPayload(input), &args); err != nil {
		f.t.Fatal(err)
	}
	args["workspace_id"], args["work_order_id"], args["session_id"], args["client_token"] = "demo", f.id, "session", "token"
	_, err := f.s.callMCPTool(httptest.NewRequest(http.MethodPost, "/mcp", nil).WithContext(f.ctx), name, args)
	var response *httptest.ResponseRecorder
	if rest {
		response = verificationRESTCall(f.s, f.ctx, f.id, name, args)
	}
	return args, err, response
}

// refused requires the same correctable refusal over MCP and REST with no write.
func (f *noEligibleKitFixture) refused(name string, input any, code, field string, status int) {
	f.t.Helper()
	before, err := f.s.Store.ListEvents(f.ctx, f.order.TaskID)
	if err != nil {
		f.t.Fatal(err)
	}
	_, err, response := f.call(name, input, true)
	var refusal *store.VerificationRefusal
	if !errors.As(err, &refusal) || refusal.Code != code || refusal.Field != field || refusal.Rule == "" || refusal.Remedy == "" || !strings.Contains(err.Error(), code+" at "+field+": ") {
		f.t.Fatalf("%s MCP: %v, want %s at %s", name, err, code, field)
	}
	body, ok := decodeVerificationRESTRefusal(response, refusal)
	if response.Code != status || !ok || body.Code != code || body.Field != field {
		f.t.Fatalf("%s REST: %d %s, want %d %s", name, response.Code, response.Body, status, code)
	}
	after, err := f.s.Store.ListEvents(f.ctx, f.order.TaskID)
	if err != nil || !reflect.DeepEqual(before, after) {
		f.t.Fatalf("%s refusal wrote events", code)
	}
}

func (f *noEligibleKitFixture) planSource() store.VerificationCoverageReference {
	return store.VerificationCoverageReference{DocumentID: "approved_plan", Version: f.plan.Version, SectionID: "DC-1"}
}

// coverage maps the approved plan to subjects and marks the requirement not applicable.
func (f *noEligibleKitFixture) coverage(subjects ...core.VerificationSubject) store.VerificationCoverage {
	ids := []string{}
	plan := store.VerificationCoverageSource{Source: f.planSource(), Disposition: "not_applicable", Explanation: "Plan finding", Subjects: []core.VerificationSubject{}}
	for _, subject := range subjects {
		ids = append(ids, subject.ObligationID)
		plan.Disposition, plan.Explanation = "covered", "Plan check"
		plan.Subjects = append(plan.Subjects, subject)
	}
	return store.VerificationCoverage{ObligationIDs: ids, Justification: "The approved plan's done criterion is assessed", Sources: []store.VerificationCoverageSource{plan, {Source: store.VerificationCoverageReference{DocumentID: "req-fixture", Version: 1, SectionID: "REQ-1"}, Disposition: "not_applicable", Explanation: "Not exercised", Subjects: []core.VerificationSubject{}}}}
}

func (f *noEligibleKitFixture) register(contextID, obligation string) core.VerificationSubject {
	f.t.Helper()
	contract := verification.Exercise{ID: obligation, Kind: "script", Argv: []string{"check"}, TimeoutSeconds: 30, RequiredAssertions: []verification.Assertion{}, RetryPolicy: "operator_action_required"}
	if _, err, _ := f.call("register_verification_obligation", workorder.VerificationObligationRequest{ContextID: contextID, ObligationID: obligation, Description: "Plan check", Sources: []workorder.VerificationSource{{DocumentID: "approved_plan", Version: f.plan.Version, SectionID: "DC-1"}}, Contract: contract}, false); err != nil {
		f.t.Fatal(err)
	}
	snapshot, err := f.s.Store.(store.VerificationStore).ReadVerification(f.ctx, f.access(), contextID)
	if err != nil {
		f.t.Fatal(err)
	}
	return core.VerificationSubject{Kind: "ordinary", ObligationID: obligation, ContractDigest: snapshot.Obligations[0].Digest}
}

func (f *noEligibleKitFixture) start(contextID, key string, subject core.VerificationSubject, coverage store.VerificationCoverage) workorder.VerificationStartRequest {
	return workorder.VerificationStartRequest{ContextID: contextID, StartKey: key, Subject: subject, EffectiveActions: []core.VerificationPermission{}, Environment: core.VerificationEnvironment{Target: "fixture", OS: "unknown", Architecture: "unknown", Runtime: "unknown", Deployment: "unknown"}, EffectivePermissions: []verification.Permission{}, SafeInputs: map[string]json.RawMessage{}, Coverage: coverage}
}

func (f *noEligibleKitFixture) intervention() string {
	f.t.Helper()
	task, err := f.s.Store.GetTask(f.ctx, f.order.TaskID)
	if err != nil || task.NextStage != core.StageImplement {
		f.t.Fatalf("feedback did not reopen implement: %+v %v", task.NextStage, err)
	}
	interventions, err := f.s.Store.ListInterventions(f.ctx, f.order.TaskID)
	if err != nil || len(interventions) != 1 {
		f.t.Fatalf("interventions = %+v %v", interventions, err)
	}
	return interventions[0].Comment
}

var malformedIntegrationsKit = []verification.KitReceipt{{KitID: "integrations", Pins: []verification.Pin{}, Eligibility: "invalid", Reasons: []verification.SelectionReason{{Code: "invalid_entry", Path: "manifest.kits[0].exercises[0].supports[0]", Message: `support must name an AC within a declared requirement pin: document "req-x" version 2 matches no requirement pin this kit declares`}}}}
var malformedIntegrationsDiagnostics = []verification.Diagnostic{{Path: "discovery.repo", Message: "malformed"}, {Path: "discovery.repo.manifest.kits[0].exercises[0].supports[0]", Message: `.conveyor/kits/manifest.yaml: kit integrations, exercise go-test: support must name an AC within a declared requirement pin: document "req-x" version 2 matches no requirement pin this kit declares`}}

// Task 261020-cadfba: the funnelflux-pro incident shapes of 2026-10-20 and
// both no-kit paths (component-verification-service v6; req-verification-kits
// AC-1.2, AC-1.3, AC-3.2, AC-8.3).
func TestVerificationNoEligibleKitOutcomes(t *testing.T) {
	t.Run("MalformedDeclarationFeedback", func(t *testing.T) {
		f := newNoEligibleKitFixture(t)
		contextID := f.context("malformed", "malformed", malformedIntegrationsKit, malformedIntegrationsDiagnostics)
		subject := f.register(contextID, "plan-drift")
		coverage := f.coverage(subject)
		// The incident's attempt 1, under DEC-175(2): a start needs no grant,
		// but an action outside the frozen contract names the action rule.
		undeclared := f.start(contextID, "plan-drift-1", subject, coverage)
		undeclared.EffectiveActions = []core.VerificationPermission{{Kind: "network", Binding: "api", Target: "https://api.test:443"}}
		undeclared.LocalActions = undeclared.EffectiveActions
		f.refused("start_verification_attempt", undeclared, store.VerificationCodeActionsUncovered, "effective_actions", http.StatusConflict)
		// Success is never admitted over a malformed declaration (AC-1.3).
		f.refused("submit_verification", workorder.VerificationSubmitRequest{ContextID: contextID, Outcome: "succeeded", Coverage: coverage}, store.VerificationCodeDiscoveryNotValid, "outcome", http.StatusConflict)
		finding := store.VerificationFinding{Source: f.planSource(), Statement: "The approved plan omits the operator decision."}
		args, err, response := f.call("submit_verification", workorder.VerificationSubmitRequest{ContextID: contextID, Outcome: "feedback", Coverage: coverage, Feedback: "Return to implementation.", Findings: []store.VerificationFinding{finding}}, false)
		if err != nil {
			t.Fatal(err)
		}
		if response = verificationRESTCall(f.s, f.ctx, f.id, "submit_verification", args); response.Code != http.StatusOK {
			t.Fatalf("REST replay: %d %s", response.Code, response.Body)
		}
		text := f.intervention()
		for _, want := range []string{"Return to implementation.", "approved_plan v1 DC-1: The approved plan omits the operator decision.", "declaration defect in repo: .conveyor/kits/manifest.yaml: kit integrations, exercise go-test", "supports[0]"} {
			if !strings.Contains(text, want) {
				t.Fatalf("delivered feedback lacks %q: %s", want, text)
			}
		}
		snapshot, err := f.s.Store.(store.VerificationStore).ReadVerification(f.ctx, f.access(), contextID)
		if err != nil || len(snapshot.Attempts) != 0 || snapshot.Contexts[0].Result.Disposition != "discovery_failed" || len(snapshot.Contexts[0].Result.Feedback.MissingSubjects) != 1 {
			t.Fatalf("feedback seal = %+v %v", snapshot.Contexts[0].Result, err)
		}
	})
	t.Run("MalformedDeclarationCheckpoint", func(t *testing.T) {
		f := newNoEligibleKitFixture(t)
		contextID := f.context("malformed", "malformed", malformedIntegrationsKit, malformedIntegrationsDiagnostics)
		subject := f.register(contextID, "plan-drift")
		_, err, response := f.call("submit_verification", workorder.VerificationSubmitRequest{ContextID: contextID, Outcome: "operator_action_required", Coverage: f.coverage(subject), Feedback: "The plan check could not start on the verifier host.", RequiredAction: "Correct the verifier host, then recover the verify order."}, true)
		if err != nil || response.Code != http.StatusOK {
			t.Fatalf("checkpoint: %v %d %s", err, response.Code, response.Body)
		}
		order, err := f.s.Store.GetWorkOrder(f.ctx, f.id)
		if err != nil || !order.RetrySuppressed || order.VerificationContextID != "" || order.Checkpoint.Verification.Grounds[0].Kind != store.VerificationGroundAdmissionRefused || order.Checkpoint.Verification.Grounds[0].ServerVerified {
			t.Fatalf("checkpoint order = %+v %v", order.Checkpoint, err)
		}
	})
	for _, discovery := range []struct {
		name, state string
		kits        []verification.KitReceipt
	}{
		{"no_manifest", "no_manifest", []verification.KitReceipt{}},
		{"ineligible", "present", []verification.KitReceipt{{KitID: "other", Pins: []verification.Pin{{Kind: "requirement", DocumentID: "req-other", Version: 1}}, StageMatch: true, Eligibility: "ineligible", Reasons: []verification.SelectionReason{{Code: "pin_not_authoritative"}}}}},
	} {
		t.Run("PlanFeedback/"+discovery.name, func(t *testing.T) {
			f := newNoEligibleKitFixture(t)
			contextID := f.context("plan-"+discovery.name, discovery.state, discovery.kits, []verification.Diagnostic{})
			coverage := f.coverage()
			f.refused("submit_verification", workorder.VerificationSubmitRequest{ContextID: contextID, Outcome: "feedback", Coverage: coverage, Feedback: "No finding"}, store.VerificationCodeFeedbackUngrounded, "outcome", http.StatusConflict)
			finding := store.VerificationFinding{Source: f.planSource(), Statement: "The operator decision is missing."}
			if _, err, _ := f.call("submit_verification", workorder.VerificationSubmitRequest{ContextID: contextID, Outcome: "feedback", Coverage: coverage, Feedback: "DC-1 is unmet.", Findings: []store.VerificationFinding{finding}}, false); err != nil {
				t.Fatal(err)
			}
			if text := f.intervention(); !strings.Contains(text, "approved_plan v1 DC-1: The operator decision is missing.") {
				t.Fatalf("delivered feedback lost the finding: %s", text)
			}
		})
		t.Run("Success/"+discovery.name, func(t *testing.T) {
			f := newNoEligibleKitFixture(t)
			contextID := f.context("success-"+discovery.name, discovery.state, discovery.kits, []verification.Diagnostic{})
			subject := f.register(contextID, "plan-check")
			coverage := f.coverage(subject)
			f.refused("submit_verification", workorder.VerificationSubmitRequest{ContextID: contextID, Outcome: "succeeded", Coverage: coverage}, store.VerificationCodeSubjectUnstarted, "outcome", http.StatusConflict)
			if _, err, _ := f.call("start_verification_attempt", f.start(contextID, "plan-check-1", subject, coverage), false); err != nil {
				t.Fatal(err)
			}
			snapshot, err := f.s.Store.(store.VerificationStore).ReadVerification(f.ctx, f.access(), contextID)
			if err != nil {
				t.Fatal(err)
			}
			run, vc := snapshot.Attempts[0].ID, snapshot.Contexts[0]
			f.refused("submit_verification", workorder.VerificationSubmitRequest{ContextID: contextID, Outcome: "succeeded", Coverage: coverage}, store.VerificationCodeAttemptRunning, "context_id", http.StatusConflict)
			at := time.Now().UTC().Format(time.RFC3339Nano)
			zero, no := 0, false
			report := core.VerificationEvidence{ID: "report", Type: "execution_report", SchemaVersion: 1, SubmissionKey: "evidence", CapturedAt: at, ReceivedAt: at, SubmittedBy: "user:fixture", CapturedBy: core.VerificationCaptureActor{Identity: "fixture", Kind: "tool", Version: "1", Attribution: "self_reported"}, WorkspaceID: "demo", TaskID: f.order.TaskID, WorkOrderID: f.id, WorkOrderAttemptID: f.order.AttemptID, ContextID: contextID, RunID: run, Subject: subject, Revisions: vc.Revisions, GoverningPins: vc.GoverningPins, SafeInputs: map[string]json.RawMessage{}, Environment: core.VerificationEnvironment{Target: "fixture", OS: "unknown", Architecture: "unknown", Runtime: "unknown", Deployment: "unknown"}}
			report.Payload = core.JSONPayload(core.ExecutionReportPayload{Argv: []string{"check"}, Tool: "check", ToolVersion: "1", Runtime: "fixture", StartedAt: at, EndedAt: at, ExitCode: &zero, TimedOut: &no, Cancelled: &no, StdoutSHA256: strings.Repeat("a", 64), StderrSHA256: strings.Repeat("b", 64), StdoutTruncated: &no, StderrTruncated: &no})
			if _, err, _ = f.call("submit_verification_evidence", workorder.VerificationEvidenceRequest{ContextID: contextID, RunID: run, SubmissionKey: "evidence", Evidence: []json.RawMessage{core.JSONPayload(report)}}, false); err != nil {
				t.Fatal(err)
			}
			if _, err, _ = f.call("report_verification_outcome", workorder.VerificationOutcomeRequest{ContextID: contextID, RunID: run, State: "succeeded", ExitCode: &zero}, false); err != nil {
				t.Fatal(err)
			}
			_, err, response := f.call("submit_verification", workorder.VerificationSubmitRequest{ContextID: contextID, Outcome: "succeeded", Coverage: coverage}, true)
			if err != nil || response.Code != http.StatusOK {
				t.Fatalf("success: %v %d %s", err, response.Code, response.Body)
			}
			task, err := f.s.Store.GetTask(f.ctx, f.order.TaskID)
			order, orderErr := f.s.Store.GetWorkOrder(f.ctx, f.id)
			if err != nil || orderErr != nil || task.NextStage != core.StageReview || order.VerificationContextID != contextID || order.HeadSHA != f.order.HeadSHA {
				t.Fatalf("success did not reach review: %s %+v", task.NextStage, order)
			}
		})
	}
	t.Run("DiscoveryUnavailableCheckpoint", func(t *testing.T) {
		f := newNoEligibleKitFixture(t)
		contextID := f.context("unavailable", "permission", []verification.KitReceipt{}, []verification.Diagnostic{{Path: "discovery.repo", Message: "permission"}})
		coverage := f.coverage()
		f.refused("submit_verification", workorder.VerificationSubmitRequest{ContextID: contextID, Outcome: "succeeded", Coverage: coverage}, store.VerificationCodeDiscoveryNotValid, "outcome", http.StatusConflict)
		_, err, response := f.call("submit_verification", workorder.VerificationSubmitRequest{ContextID: contextID, Outcome: "operator_action_required", Coverage: coverage, Feedback: "Discovery has no repository access.", RequiredAction: "Grant the GitHub App access, then recover the verify order."}, true)
		if err != nil || response.Code != http.StatusOK {
			t.Fatalf("checkpoint: %v %d %s", err, response.Code, response.Body)
		}
		order, err := f.s.Store.GetWorkOrder(f.ctx, f.id)
		if err != nil || !order.RetrySuppressed || order.Checkpoint.Verification.Grounds[0].Kind != store.VerificationGroundDiscoveryUnavailable {
			t.Fatalf("checkpoint order = %+v %v", order.Checkpoint, err)
		}
		task, err := f.s.Store.GetTask(f.ctx, f.order.TaskID)
		if err != nil || task.NextStage != core.StageVerify {
			t.Fatal("checkpoint left verify")
		}
	})
}

// component-verification-service v6 "Correctable refusals": each family names
// its code and field over MCP and REST, after scope authentication only.
func TestVerificationCorrectableRefusals(t *testing.T) {
	f := newNoEligibleKitFixture(t)
	contextID := f.context("refusals", "no_manifest", []verification.KitReceipt{}, []verification.Diagnostic{})
	subject := f.register(contextID, "plan-check")
	valid := f.coverage(subject)
	// An action outside the frozen contract is refused at effective_actions
	// over MCP and REST alike (component-verification-service invariant 18).
	undeclared := f.start(contextID, "start-1", subject, valid)
	undeclared.EffectiveActions = []core.VerificationPermission{{Kind: "network", Binding: "api", Target: "https://api.test:443"}}
	undeclared.LocalActions = undeclared.EffectiveActions
	submit := func(mutate func(*store.VerificationCoverage)) workorder.VerificationSubmitRequest {
		c := valid
		c.Sources = append([]store.VerificationCoverageSource{}, valid.Sources...)
		mutate(&c)
		return workorder.VerificationSubmitRequest{ContextID: contextID, Outcome: "feedback", Coverage: c, Feedback: "finding"}
	}
	cases := []struct {
		name, code, field string
		status            int
		input             any
	}{
		{"sources null", store.VerificationCodeFieldRequired, "coverage.sources", 400, submit(func(c *store.VerificationCoverage) { c.Sources = nil })},
		{"sources empty", store.VerificationCodePlanMissing, "coverage.sources", 400, submit(func(c *store.VerificationCoverage) { c.Sources = []store.VerificationCoverageSource{} })},
		{"obligation ids null", store.VerificationCodeFieldRequired, "coverage.obligation_ids", 400, submit(func(c *store.VerificationCoverage) { c.ObligationIDs = nil })},
		{"subjects null", store.VerificationCodeFieldRequired, "coverage.sources[1].subjects", 400, submit(func(c *store.VerificationCoverage) {
			c.Sources[1] = store.VerificationCoverageSource{Source: c.Sources[1].Source, Disposition: "not_applicable", Explanation: "Not exercised"}
		})},
		{"pin without section", store.VerificationCodeCitationUnresolved, "coverage.sources[1].source", 400, submit(func(c *store.VerificationCoverage) {
			c.Sources[1] = store.VerificationCoverageSource{Source: store.VerificationCoverageReference{DocumentID: "req-fixture", Version: 1}, Disposition: "not_applicable", Explanation: "Not exercised", Subjects: []core.VerificationSubject{}}
		})},
		{"approved plan omitted", store.VerificationCodePlanMissing, "coverage.sources", 400, submit(func(c *store.VerificationCoverage) { c.Sources = c.Sources[1:] })},
		{"stale subject digest", store.VerificationCodeSubjectUnknown, "coverage.sources[0].subjects[0]", 400, submit(func(c *store.VerificationCoverage) {
			stale := subject
			stale.ContractDigest = strings.Repeat("0", 64)
			c.Sources[0] = store.VerificationCoverageSource{Source: c.Sources[0].Source, Disposition: "covered", Explanation: "Plan check", Subjects: []core.VerificationSubject{stale}}
		})},
		{"obligation omitted", store.VerificationCodeObligationsMismatch, "coverage.obligation_ids", 409, submit(func(c *store.VerificationCoverage) { c.ObligationIDs = []string{} })},
		{"feedback ungrounded", store.VerificationCodeFeedbackUngrounded, "outcome", 409, submit(func(*store.VerificationCoverage) {})},
		{"finding on success", store.VerificationCodeFindingInvalid, "findings", 400, workorder.VerificationSubmitRequest{ContextID: contextID, Outcome: "succeeded", Coverage: valid, Findings: []store.VerificationFinding{{Source: f.planSource(), Statement: "x"}}}},
		{"finding unmapped", store.VerificationCodeCitationUnresolved, "findings[0].source", 400, workorder.VerificationSubmitRequest{ContextID: contextID, Outcome: "feedback", Coverage: valid, Feedback: "x", Findings: []store.VerificationFinding{{Source: store.VerificationCoverageReference{DocumentID: "approved_plan", Version: f.plan.Version, SectionID: "DC-9"}, Statement: "x"}}}},
		{"feedback too long", store.VerificationCodeFeedbackTooLong, "feedback", 400, workorder.VerificationSubmitRequest{ContextID: contextID, Outcome: "feedback", Coverage: valid, Feedback: strings.Repeat("x", store.VerificationCheckpointTextLimit+1)}},
		{"unstarted on success", store.VerificationCodeSubjectUnstarted, "outcome", 409, workorder.VerificationSubmitRequest{ContextID: contextID, Outcome: "succeeded", Coverage: valid}},
		{"checkpoint ungrounded", store.VerificationCodeCheckpointUngrounded, "outcome", 409, workorder.VerificationSubmitRequest{ContextID: contextID, Outcome: "operator_action_required", Coverage: store.VerificationCoverage{}, Feedback: "x", RequiredAction: "y"}},
		{"action undeclared", store.VerificationCodeActionsUncovered, "effective_actions", 409, undeclared},
		{"start key missing", store.VerificationCodeFieldRequired, "start_key", 400, f.start(contextID, "", subject, valid)},
	}
	for _, tc := range cases {
		if tc.name == "checkpoint ungrounded" {
			// A checkpoint over the registered, unstarted obligation is grounded by
			// admission_refused, so this case seals no subject: use a fresh context.
			g := newNoEligibleKitFixture(t)
			fresh := g.context("ungrounded", "no_manifest", []verification.KitReceipt{}, []verification.Diagnostic{})
			g.refused("submit_verification", workorder.VerificationSubmitRequest{ContextID: fresh, Outcome: "operator_action_required", Coverage: g.coverage(), Feedback: "x", RequiredAction: "y"}, tc.code, tc.field, tc.status)
			continue
		}
		name := "submit_verification"
		if _, ok := tc.input.(workorder.VerificationStartRequest); ok {
			name = "start_verification_attempt"
		}
		t.Run(tc.name, func(t *testing.T) { f.t = t; f.refused(name, tc.input, tc.code, tc.field, tc.status) })
	}
	f.t = t
	// Foreign scope keeps the one generic refusal and no detail.
	args, _, _ := f.call("submit_verification", submit(func(c *store.VerificationCoverage) { c.Sources = nil }), false)
	args["session_id"] = "foreign"
	if response := verificationRESTCall(f.s, f.ctx, f.id, "submit_verification", args); response.Code != http.StatusNotFound || strings.Contains(response.Body.String(), "verification_") || strings.Contains(response.Body.String(), "coverage") {
		t.Fatalf("foreign scope received detail: %d %s", response.Code, response.Body)
	}
	// An unknown context of an authenticated claim is generic too, whatever is
	// wrong with the coverage or outcome (component-verification-service v6).
	unknown := "0123456789abcdef0123456789abcdef"
	for name, input := range map[string]workorder.VerificationSubmitRequest{
		"null sources":      submit(func(c *store.VerificationCoverage) { c.Sources = nil }),
		"plan omitted":      submit(func(c *store.VerificationCoverage) { c.Sources = c.Sources[1:] }),
		"unresolved source": submit(func(c *store.VerificationCoverage) { c.Sources[1].Source.SectionID = "missing" }),
		"unsupported":       {Coverage: valid, Outcome: "blocked"},
		"incomplete":        {Coverage: valid, Outcome: "operator_action_required"},
	} {
		input.ContextID = unknown
		for _, obligation := range []bool{false, true} {
			tool := "submit_verification"
			var payload any = input
			if obligation {
				tool = "register_verification_obligation"
				payload = workorder.VerificationObligationRequest{ContextID: unknown, ObligationID: "other", Description: "x", Sources: []workorder.VerificationSource{{DocumentID: "req-fixture", Version: 1, SectionID: "missing"}}, Contract: verification.Exercise{ID: "other", Kind: "script", Argv: []string{"x"}, TimeoutSeconds: 1, RequiredAssertions: []verification.Assertion{}}}
			}
			_, err, response := f.call(tool, payload, true)
			var refusal *store.VerificationRefusal
			if !errors.Is(err, store.ErrVerificationAccess) || errors.As(err, &refusal) || response.Code != http.StatusNotFound || strings.Contains(response.Body.String(), "verification_") {
				t.Fatalf("unknown context %s via %s: MCP %v, REST %d %s", name, tool, err, response.Code, response.Body)
			}
		}
	}
	// Refusal rules never echo caller text, so neither a recognized token nor a
	// configured or arbitrary secret value can leave in a rule.
	for _, secret := range []string{"sk-abcdefghijklmnopqrstuvwxyz012345", "configured-secret-value-6f1c"} {
		inputs := map[string]struct {
			tool  string
			input any
		}{
			"coverage":   {"submit_verification", submit(func(c *store.VerificationCoverage) { c.Sources[1].Source.SectionID = secret })},
			"finding":    {"submit_verification", workorder.VerificationSubmitRequest{ContextID: contextID, Outcome: "feedback", Coverage: valid, Feedback: "x", Findings: []store.VerificationFinding{{Source: store.VerificationCoverageReference{DocumentID: "approved_plan", Version: f.plan.Version, SectionID: secret}, Statement: "x"}}}},
			"obligation": {"register_verification_obligation", workorder.VerificationObligationRequest{ContextID: contextID, ObligationID: "other", Description: "x", Sources: []workorder.VerificationSource{{DocumentID: secret, Version: 1, SectionID: secret}}, Contract: verification.Exercise{ID: "other", Kind: "script", Argv: []string{"x"}, TimeoutSeconds: 1, RequiredAssertions: []verification.Assertion{}}}},
			"subject": {"submit_verification", submit(func(c *store.VerificationCoverage) {
				c.Sources[0].Subjects = []core.VerificationSubject{{Kind: "ordinary", ObligationID: secret, ContractDigest: strings.Repeat("0", 64)}}
			})},
			"obligation id": {"submit_verification", submit(func(c *store.VerificationCoverage) { c.ObligationIDs = []string{secret} })},
		}
		for name, tc := range inputs {
			_, err, response := f.call(tc.tool, tc.input, true)
			var refusal *store.VerificationRefusal
			if !errors.As(err, &refusal) || strings.Contains(err.Error(), secret) || strings.Contains(response.Body.String(), secret) || response.Code == http.StatusOK {
				t.Fatalf("%s refusal echoed caller text: MCP %v, REST %d %s", name, err, response.Code, response.Body)
			}
		}
	}
}

// TestVerificationRequestShapeRefusals: after claim authentication a malformed
// start_verification_attempt names verification_request_shape with the exact
// JSON path over MCP and REST and writes nothing; an unauthenticated caller
// keeps the one generic refusal (component-verification-service "Correctable
// refusals").
func TestVerificationRequestShapeRefusals(t *testing.T) {
	f := newNoEligibleKitFixture(t)
	contextID := f.context("shape", "no_manifest", []verification.KitReceipt{}, []verification.Diagnostic{})
	subject := f.register(contextID, "plan-check")
	start := func(mutate func(map[string]any)) map[string]any {
		args := map[string]any{}
		if err := json.Unmarshal(core.JSONPayload(f.start(contextID, "shape-start", subject, f.coverage(subject))), &args); err != nil {
			t.Fatal(err)
		}
		mutate(args)
		return args
	}
	environment := func(args map[string]any) map[string]any { return args["environment"].(map[string]any) }
	attempts := func() int {
		snapshot, err := f.s.Store.(store.VerificationStore).ReadVerification(f.ctx, f.access(), contextID)
		if err != nil {
			t.Fatal(err)
		}
		return len(snapshot.Attempts)
	}
	before := attempts()
	secret := "sk-abcdefghijklmnopqrstuvwxyz012345"
	cases := []struct {
		name, field string
		input       map[string]any
	}{
		{"unknown argument", "bogus_argument", start(func(a map[string]any) { a["bogus_argument"] = true })},
		{"missing environment", "environment", start(func(a map[string]any) { delete(a, "environment") })},
		{"blank deployment", "environment.deployment", start(func(a map[string]any) { environment(a)["deployment"] = "" })},
		{"missing deployment", "environment.deployment", start(func(a map[string]any) { delete(environment(a), "deployment") })},
		{"unknown nested property", "environment.region", start(func(a map[string]any) { environment(a)["region"] = "eu" })},
		{"number as string", "coverage.sources[0].source.version", start(func(a map[string]any) {
			a["coverage"].(map[string]any)["sources"].([]any)[0].(map[string]any)["source"].(map[string]any)["version"] = "1"
		})},
		{"withheld property name", "request", start(func(a map[string]any) { a["bad name"] = 1 })},
		{"start key over 128 bytes", "start_key", start(func(a map[string]any) { a["start_key"] = strings.Repeat("k", 129) })},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f.t = t
			f.refused("start_verification_attempt", tc.input, store.VerificationCodeRequestShape, tc.field, http.StatusBadRequest)
		})
	}
	f.t = t
	// A credential-like property name never leaves in the field or rule.
	_, err, response := f.call("start_verification_attempt", start(func(a map[string]any) { a[secret] = 1 }), true)
	var refusal *store.VerificationRefusal
	if !errors.As(err, &refusal) || refusal.Code != store.VerificationCodeRequestShape || strings.Contains(err.Error(), secret) || strings.Contains(response.Body.String(), secret) || response.Code != http.StatusBadRequest {
		t.Fatalf("credential-like property: MCP %v, REST %d %s", err, response.Code, response.Body)
	}
	if after := attempts(); after != before {
		t.Fatalf("refused starts wrote attempts: %d -> %d", before, after)
	}
	// Unauthenticated callers keep the generic refusal with no code, whatever
	// is wrong with the request.
	for _, malformed := range []map[string]any{cases[0].input, cases[1].input, cases[2].input} {
		for _, caller := range []struct {
			name, order, session, token string
		}{{"foreign session", f.id, "foreign", "token"}, {"wrong token", f.id, "session", "wrong"}, {"unknown order", "unknown-order", "session", "token"}} {
			args := map[string]any{}
			for k, v := range malformed {
				args[k] = v
			}
			args["workspace_id"], args["work_order_id"], args["session_id"], args["client_token"] = "demo", caller.order, caller.session, caller.token
			_, err := f.s.callMCPTool(httptest.NewRequest(http.MethodPost, "/mcp", nil).WithContext(f.ctx), "start_verification_attempt", args)
			var refusal *store.VerificationRefusal
			if !errors.Is(err, store.ErrVerificationAccess) || errors.As(err, &refusal) || strings.Contains(err.Error(), "verification_") {
				t.Fatalf("%s MCP got detail: %v", caller.name, err)
			}
			response := verificationRESTCall(f.s, f.ctx, caller.order, "start_verification_attempt", args)
			if response.Code != http.StatusNotFound || strings.Contains(response.Body.String(), "verification_") || strings.Contains(response.Body.String(), "environment") {
				t.Fatalf("%s REST got detail: %d %s", caller.name, response.Code, response.Body)
			}
		}
	}
	// Under the live claim, a malformed request naming an unknown context or
	// another task's context keeps the generic refusal: request-shape detail
	// follows context authentication, not claim authentication alone.
	foreign := f.foreignContext()
	unknown := "0123456789abcdef0123456789abcdef"
	events, err := f.s.Store.ListEvents(f.ctx, f.order.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	generic := func(label, tool string, args map[string]any) {
		t.Helper()
		_, err, response := f.call(tool, args, true)
		var refusal *store.VerificationRefusal
		if err == nil || errors.As(err, &refusal) || strings.Contains(err.Error(), "verification_") {
			t.Fatalf("%s MCP got detail: %v", label, err)
		}
		if response.Code == http.StatusOK || strings.Contains(response.Body.String(), "verification_") || strings.Contains(response.Body.String(), "environment") || strings.Contains(response.Body.String(), "bogus") {
			t.Fatalf("%s REST got detail: %d %s", label, response.Code, response.Body)
		}
	}
	for _, named := range []struct{ name, id string }{{"unknown context", unknown}, {"foreign context", foreign}} {
		for _, malformed := range cases[:3] {
			args := map[string]any{}
			for k, v := range malformed.input {
				args[k] = v
			}
			args["context_id"] = named.id
			generic(named.name+" "+malformed.name, "start_verification_attempt", args)
		}
		bogus := func(input any) map[string]any {
			args := map[string]any{}
			if err := json.Unmarshal(core.JSONPayload(input), &args); err != nil {
				t.Fatal(err)
			}
			args["context_id"], args["bogus_argument"] = named.id, true
			return args
		}
		for tool, input := range map[string]any{
			"register_verification_obligation": workorder.VerificationObligationRequest{ObligationID: "other", Description: "x", Sources: []workorder.VerificationSource{{DocumentID: "approved_plan", Version: f.plan.Version, SectionID: "DC-1"}}, Contract: verification.Exercise{ID: "other", Kind: "script", Argv: []string{"x"}, TimeoutSeconds: 1, RequiredAssertions: []verification.Assertion{}}},
			"report_verification_outcome":      workorder.VerificationOutcomeRequest{RunID: "run", State: "failed", Explanation: "x"},
			"submit_verification":              workorder.VerificationSubmitRequest{Outcome: "feedback", Coverage: f.coverage(subject), Feedback: "x"},
			"get_verification_context":         workorder.VerificationContextRequest{},
		} {
			generic(named.name+" "+tool, tool, bogus(input))
		}
	}
	if after, err := f.s.Store.ListEvents(f.ctx, f.order.TaskID); err != nil || !reflect.DeepEqual(events, after) {
		t.Fatal("refused context-bearing requests wrote events")
	}
	if after := attempts(); after != before {
		t.Fatalf("refused context-bearing requests wrote attempts: %d -> %d", before, after)
	}
	// The same tools naming the claim's own context keep the detail.
	for tool, input := range map[string]any{
		"submit_verification":      workorder.VerificationSubmitRequest{ContextID: contextID, Outcome: "feedback", Coverage: f.coverage(subject), Feedback: "x"},
		"get_verification_context": workorder.VerificationContextRequest{ContextID: contextID},
	} {
		args := map[string]any{}
		if err := json.Unmarshal(core.JSONPayload(input), &args); err != nil {
			t.Fatal(err)
		}
		args["bogus_argument"] = true
		f.t = t
		f.refused(tool, args, store.VerificationCodeRequestShape, "bogus_argument", http.StatusBadRequest)
	}
	// get_evidence_schemas authenticates no claim, so its malformed call stays generic.
	_, err = f.s.callMCPTool(httptest.NewRequest(http.MethodPost, "/mcp", nil).WithContext(f.ctx), "get_evidence_schemas", map[string]any{"workspace_id": "demo", "bogus_argument": true})
	if !errors.Is(err, store.ErrVerificationInvalid) || errors.As(err, &refusal) {
		t.Fatalf("get_evidence_schemas malformed call: %v", err)
	}
}

// foreignContext prepares a context of another task in the same workspace,
// claimed by a different session (component-verification-service).
func (f *noEligibleKitFixture) foreignContext() string {
	f.t.Helper()
	b := f.s.Store.(store.Backend)
	admin := store.WithWorkspace(store.WithActor(f.t.Context(), store.SystemActor()), "demo")
	task := core.Task{ID: "verification-foreign", Workspace: "demo", Repo: "repo", Title: "foreign", Branch: "conveyor/foreign", State: core.TaskRunning, NextStage: core.StageVerify, ReviewedHeadSHA: strings.Repeat("b", 40), CreatedAt: time.Now().UTC()}
	task.SetupContract.VerifyStage = true
	if err := b.CreateTask(admin, task); err != nil {
		f.t.Fatal(err)
	}
	job := core.Job{ID: task.ID + "-verify-1", TaskID: task.ID, Stage: core.StageVerify, State: core.JobPending}
	o := core.WorkOrder{ID: job.ID, JobID: job.ID, TaskID: task.ID, Stage: core.StageVerify, State: core.WorkOrderQueued, HeadSHA: task.ReviewedHeadSHA, CreatedAt: task.CreatedAt}
	if _, err := storetest.CreateStageWorkOrder(admin, b, job, o); err != nil {
		f.t.Fatal(err)
	}
	o, err := storetest.ClaimWorkOrder(admin, b, o.ID, core.WorkOrderClaim{Requirements: []core.ServedRequirementContext{{ID: "req-fixture", Version: 1, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Observe"}}}}, ClaimantID: core.TaskRunClaimantID("fixture"), SessionID: "foreign-session", ClientToken: "foreign-token", Lease: time.Hour, ExecutionTimeout: time.Hour})
	if err != nil {
		f.t.Fatal(err)
	}
	access := store.VerificationAccess{TaskID: task.ID, WorkOrderID: o.ID, WorkOrderAttemptID: o.AttemptID, ClientToken: "foreign-token", Claim: core.WorkOrderClaimIdentity{ClaimantID: core.TaskRunClaimantID("fixture"), SessionID: "foreign-session"}}
	vc := store.VerificationContext{Revisions: []core.VerificationRevision{{Repository: "repo", RemoteIdentity: "https://github.com/org/repo", SHA: o.HeadSHA}}, GoverningPins: []core.VerificationPin{{Kind: "requirement", DocumentID: "req-fixture", Version: 1}}, Discovery: []json.RawMessage{core.JSONPayload(map[string]any{"repository": "repo", "revision": o.HeadSHA, "state": "no_manifest"})}}
	created, err := f.s.Store.(store.VerificationStore).ApplyVerification(f.ctx, store.VerificationCommand{Kind: store.VerificationCreateContext, Key: "foreign", Access: access, Context: &vc})
	if err != nil {
		f.t.Fatalf("foreign context: %v", err)
	}
	return created.ID
}

// reviewClaimFixture seals an empty context at the verify head, creates a
// review round through the store, and claims its seat as a distinct reviewer.
// It returns the server, the reviewer request, the review order, the sealed
// context ID, and the ID of an older unsealed context of the same task
// (component-verification-service).
func reviewClaimFixture(t *testing.T) (*Server, *http.Request, core.WorkOrder, string, string) {
	t.Helper()
	s, ctx, id := verificationHTTPFixture(t)
	request := httptest.NewRequest(http.MethodPost, "/mcp", nil).WithContext(ctx)
	result, err := s.callMCPTool(request, "prepare_verification", map[string]any{"workspace_id": "demo", "work_order_id": id, "session_id": "session", "client_token": "token", "request_key": "review-claim"})
	if err != nil {
		t.Fatal(err)
	}
	order, err := s.Store.GetWorkOrder(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	access := store.VerificationAccess{TaskID: order.TaskID, WorkOrderID: id, WorkOrderAttemptID: order.AttemptID, ClientToken: "token", Claim: core.WorkOrderClaimIdentity{ClaimantID: core.TaskRunClaimantID("fixture"), SessionID: "session"}}
	sealed := storetest.SealEmptyVerificationFixture(t, ctx, s.Store.(store.VerificationStore), access, result.(store.VerificationSnapshot).Contexts[0], "REQ-1")
	request, review := claimReviewSeat(t, s, ctx, order, &core.GovernanceSnapshot{}, false)
	return s, request, review, sealed.ID, result.(store.VerificationSnapshot).Contexts[0].ID
}

// claimReviewSeat creates review round 1 through the store, claims its seat
// as a distinct reviewer with the given governance snapshot, and wires the
// server for verdicts (component-verification-service). A seat of this
// verify-on task takes the sealed context's pins at its first claim and
// ignores the claim's snapshots (DEC-185(4)). When frozen is true, the round
// records the given snapshots on the seat before its claim, as a seat pinned
// before that rule holds them, and the claim keeps them.
func claimReviewSeat(t *testing.T, s *Server, ctx context.Context, order core.WorkOrder, governance *core.GovernanceSnapshot, frozen bool) (*http.Request, core.WorkOrder) {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	served := verificationHTTPRequirements()
	job := core.Job{ID: order.TaskID + "-review-1-seat-1", TaskID: order.TaskID, Stage: core.StageReview, State: core.JobPending}
	review := core.WorkOrder{ID: job.ID, JobID: job.ID, TaskID: order.TaskID, Stage: core.StageReview, ReviewRound: 1, ReviewSeat: 1, HeadSHA: order.HeadSHA, State: core.WorkOrderQueued, CreatedAt: time.Now().UTC()}
	if frozen {
		review.ServedRequirementSnapshot, review.GovernanceSnapshot = served, governance
	}
	if err := storetest.CreateReviewRound(ctx, s.Store, order.TaskID, []core.Job{job}, []core.WorkOrder{review}); err != nil {
		t.Fatal(err)
	}
	// get_work_order renders the review comparison from the recorded pull request.
	if err := s.Store.AppendEvent(ctx, core.Event{TaskID: order.TaskID, Kind: "pull_request.opened", Payload: core.JSONPayload(map[string]any{"base_sha": strings.Repeat("b", 40), "head_sha": order.HeadSHA})}); err != nil {
		t.Fatal(err)
	}
	review, err := storetest.ClaimWorkOrder(ctx, s.Store, review.ID, core.WorkOrderClaim{Requirements: served, Governance: governance, ClaimantID: core.TaskRunClaimantID("reviewer"), SessionID: "review-session", ClientToken: "review-token", Lease: time.Hour, ExecutionTimeout: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	ctx = withCredentialActor(ctx, core.AuthenticatedCredential{ID: "pat-reviewer", OwnerUserID: "reviewer", Kind: core.CredentialUser, Scope: core.CredentialScopeUser})
	bundle, err := pack.Load("../../pack")
	if err != nil {
		t.Fatal(err)
	}
	s.Workspace = "demo"
	s.WorkOrders.Pack = bundle
	cfg := &config.Config{Workspace: "demo", Repos: []config.Repo{{Name: "repo", URL: "https://github.com/org/repo", GitHub: "org/repo", Base: "main"}},
		Routing: config.Routing{Stages: map[string]config.StageRoute{"review": {Execution: config.ExecutionMCP}}}}
	dispatcher := dispatch.New(s.Store.(store.Store), cfg, nil)
	dispatcher.DisableMemoryQueueForTest()
	s.WorkOrders.Dispatcher = dispatcher
	return request.WithContext(ctx), review
}

func reviewClaimVerdict(contextID string) map[string]any {
	no := false
	review := pipeline.Review{Verdict: "approve", ReasonCode: "approved", Summary: "The sealed empty context was assessed.",
		VerificationAssessment: &core.VerificationAssessment{ContextIDs: []string{contextID}, RunIDs: []string{}, EvidenceIDs: []string{}, Mappings: []core.VerificationAssessmentMapping{{DocumentID: "req-fixture", Version: 1, AcceptanceCriterionID: "AC-1.1", EvidenceIDs: []string{}, Assessment: "No attempt ran; ordinary coverage is not applicable to this fixture."}}},
		RequirementCitations:   &core.RequirementCitationAssessment{Applicable: true, CitedIDs: []string{"REQ-1", "AC-1.1"}, UnknownIDs: []string{}, UnservedIDs: []string{}, Conflicts: []string{}},
		DoneCriteriaCoverage:   &core.DoneCriteriaAssessment{Applicable: false, Summary: "The fixture has no execution plan.", Satisfied: []string{}, Unsatisfied: []string{}, Unverified: []string{}, Conflicts: []string{}},
		GovernanceAssessment:   &core.GovernanceAssessment{DesignApplicable: &no, DecisionCitable: &no, CitedIDs: []string{}, UnknownIDs: []string{}, UngovernedIDs: []string{}, SupersededIDs: []string{}, Conflicts: []string{}}}
	args := map[string]any{}
	_ = json.Unmarshal(core.JSONPayload(review), &args)
	return args
}

// TestVerificationReviewClaimReadsSealedContext walks a review agent that has
// only its claim and MCP: the review order names the sealed context, the claim
// reads it, and a verdict citing it is accepted (req-verification-kits AC-4.2,
// AC-8.3; component-verification-service).
func TestVerificationReviewClaimReadsSealedContext(t *testing.T) {
	s, request, review, sealedID, _ := reviewClaimFixture(t)
	claim := map[string]any{"workspace_id": "demo", "work_order_id": review.ID, "session_id": "review-session", "client_token": "review-token"}
	// get_work_order returns this stored order as work_order; its review diff
	// needs a forge, so the vk10 scenario covers that read end to end.
	stored, err := s.Store.GetWorkOrder(request.Context(), review.ID)
	if err != nil {
		t.Fatal(err)
	}
	contextID := stored.VerificationContextID
	if contextID == "" || contextID != sealedID || review.VerificationContextID != sealedID {
		t.Fatalf("review order names context %q (claim %q), want the sealed context %q", contextID, review.VerificationContextID, sealedID)
	}
	read := map[string]any{"context_id": contextID}
	for k, v := range claim {
		read[k] = v
	}
	out, err := s.callMCPTool(request, "get_verification_context", read)
	if err != nil {
		t.Fatalf("review claim read of the named context: %v", err)
	}
	snapshot := out.(store.VerificationSnapshot)
	if len(snapshot.Contexts) != 1 || snapshot.Contexts[0].ID != contextID || snapshot.Contexts[0].SealedAt == nil {
		t.Fatalf("review claim read the wrong context: %+v", snapshot.Contexts)
	}
	delete(read, "client_token")
	if _, err = s.callMCPTool(request, "get_verification_context", read); !errors.Is(err, store.ErrVerificationAccess) {
		t.Fatalf("claim read without client_token: %v, want the generic access refusal", err)
	}
	verdict := reviewClaimVerdict(contextID)
	verdict["workspace_id"], verdict["work_order_id"], verdict["session_id"] = "demo", review.ID, "review-session"
	if _, err = s.callMCPTool(request, "submit_review_verdict", verdict); err != nil {
		t.Fatalf("verdict citing the named context: %v", err)
	}
	events, err := s.Store.ListEvents(request.Context(), review.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	accepted := false
	for _, e := range events {
		if e.Kind == "review.completed" && strings.Contains(string(e.Payload), contextID) {
			accepted = true
		}
	}
	if !accepted {
		t.Fatal("accepted verdict did not record the cited context")
	}
}

// TestVerificationReviewAssessmentRefusals sends one refused assessment per
// case over MCP. Each refusal names its code and field, an unknown context
// keeps the generic refusal, and no refusal writes (component-verification-service
// "Correctable refusals").
func TestVerificationReviewAssessmentRefusals(t *testing.T) {
	s, request, review, sealedID, staleID := reviewClaimFixture(t)
	type assessment = map[string]any
	mapping := func(edit func(map[string]any)) assessment {
		m := map[string]any{"document_id": "req-fixture", "version": 1, "acceptance_criterion_id": "AC-1.1", "evidence_ids": []any{}, "assessment": "Assessed."}
		if edit != nil {
			edit(m)
		}
		return m
	}
	base := func(edit func(assessment)) assessment {
		a := assessment{"context_ids": []any{sealedID}, "run_ids": []any{}, "evidence_ids": []any{}, "mappings": []any{mapping(nil)}}
		if edit != nil {
			edit(a)
		}
		return a
	}
	cases := []struct {
		name, code, field string
		assessment        any
	}{
		{"Absent", store.VerificationCodeFieldRequired, "verification_assessment", nil},
		{"NullRuns", store.VerificationCodeFieldRequired, "verification_assessment.run_ids", base(func(a assessment) { a["run_ids"] = nil })},
		{"NullMappings", store.VerificationCodeFieldRequired, "verification_assessment.mappings", base(func(a assessment) { a["mappings"] = nil })},
		{"NullMappingEvidence", store.VerificationCodeFieldRequired, "verification_assessment.mappings[0].evidence_ids", base(func(a assessment) {
			a["mappings"] = []any{mapping(func(m map[string]any) { m["evidence_ids"] = nil })}
		})},
		{"BlankAssessment", store.VerificationCodeFieldRequired, "verification_assessment.mappings[0].assessment", base(func(a assessment) {
			a["mappings"] = []any{mapping(func(m map[string]any) { m["assessment"] = "  " })}
		})},
		{"TwoContexts", store.VerificationCodeReviewContextCount, "verification_assessment.context_ids", base(func(a assessment) { a["context_ids"] = []any{sealedID, sealedID} })},
		{"UnsealedContext", store.VerificationCodeReviewContextNotCurrent, "verification_assessment.context_ids[0]", base(func(a assessment) { a["context_ids"] = []any{staleID} })},
		{"UnknownRun", store.VerificationCodeReviewRunUnknown, "verification_assessment.run_ids[0]", base(func(a assessment) { a["run_ids"] = []any{"sk-run-secret"} })},
		{"UnknownEvidence", store.VerificationCodeReviewEvidenceUnknown, "verification_assessment.evidence_ids[0]", base(func(a assessment) { a["evidence_ids"] = []any{"sk-evidence-secret"} })},
		{"UndeclaredMappingEvidence", store.VerificationCodeReviewEvidenceUnknown, "verification_assessment.mappings[0].evidence_ids[0]", base(func(a assessment) {
			a["mappings"] = []any{mapping(func(m map[string]any) { m["evidence_ids"] = []any{"sk-evidence-secret"} })}
		})},
		{"UnpinnedVersion", store.VerificationCodeReviewMappingUnpinned, "verification_assessment.mappings[0]", base(func(a assessment) {
			a["mappings"] = []any{mapping(func(m map[string]any) { m["version"] = 2 })}
		})},
		{"UnpinnedDocument", store.VerificationCodeReviewMappingUnpinned, "verification_assessment.mappings[0]", base(func(a assessment) {
			a["mappings"] = []any{mapping(func(m map[string]any) { m["document_id"] = "sk-document-secret" })}
		})},
		{"DuplicateMapping", store.VerificationCodeReviewMappingDuplicate, "verification_assessment.mappings[1]", base(func(a assessment) { a["mappings"] = []any{mapping(nil), mapping(nil)} })},
		{"CriterionOutsideServedVersion", store.VerificationCodeReviewCriterionUnknown, "verification_assessment.mappings[0].acceptance_criterion_id", base(func(a assessment) {
			a["mappings"] = []any{mapping(func(m map[string]any) { m["acceptance_criterion_id"] = "sk-criterion-secret" })}
		})},
		{"PinUnmapped", store.VerificationCodeReviewPinUnmapped, "verification_assessment.mappings", base(func(a assessment) { a["mappings"] = []any{} })},
	}
	state := func(t *testing.T) string {
		t.Helper()
		events, err := s.Store.ListEvents(request.Context(), review.TaskID)
		if err != nil {
			t.Fatal(err)
		}
		order, err := s.Store.GetWorkOrder(request.Context(), review.ID)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("%d %s %s", len(events), order.State, order.UpdatedAt)
	}
	submit := func(t *testing.T, a any) error {
		t.Helper()
		verdict := reviewClaimVerdict(sealedID)
		if a == nil {
			delete(verdict, "verification_assessment")
		} else {
			verdict["verification_assessment"] = a
		}
		verdict["workspace_id"], verdict["work_order_id"], verdict["session_id"] = "demo", review.ID, "review-session"
		before := state(t)
		_, err := s.callMCPTool(request, "submit_review_verdict", verdict)
		if after := state(t); after != before {
			t.Fatalf("refused verdict wrote state: %s -> %s", before, after)
		}
		return err
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := submit(t, tc.assessment)
			var refusal *store.VerificationRefusal
			if !errors.As(err, &refusal) || refusal.Code != tc.code || refusal.Field != tc.field {
				t.Fatalf("refusal = %v, want code %s at %s", err, tc.code, tc.field)
			}
			if !strings.HasPrefix(err.Error(), tc.code+" at "+tc.field+": ") || refusal.Remedy == "" || strings.Contains(err.Error(), "sk-") {
				t.Fatalf("refusal text %q lacks code, field and remedy or echoes caller input", err.Error())
			}
		})
	}
	t.Run("UnknownContextStaysGeneric", func(t *testing.T) {
		err := submit(t, base(func(a assessment) { a["context_ids"] = []any{"sk-unknown-context"} }))
		var refusal *store.VerificationRefusal
		if errors.As(err, &refusal) || !errors.Is(err, store.ErrVerificationState) || err.Error() != store.ErrVerificationState.Error() {
			t.Fatalf("unknown context refusal = %v, want the generic state refusal", err)
		}
	})
}

// attemptedReviewClaimFixture seals, over MCP, a context with a governing
// design pin and an ordinary obligation whose latest attempt succeeded with
// accepted execution evidence, then claims review seat 1. It returns the
// context, run and evidence IDs (component-verification-service).
func attemptedReviewClaimFixture(t *testing.T) (*Server, *http.Request, core.WorkOrder, string, string, string) {
	t.Helper()
	return attemptedReviewClaimFixtureSeatDesign(t, 3, false)
}

// attemptedReviewClaimFixtureSeatDesign seals the same context under
// component-fixture v3 and claims review seat 1 with the given version of that
// design, as a claim does that follows a newer confirmation. Unless frozen,
// the seat takes the sealed v3 pins and ignores the claim's version. When
// frozen is true, the seat already holds that version before its claim, as a
// seat pinned before seats took their context's versions (DEC-185(4)).
func attemptedReviewClaimFixtureSeatDesign(t *testing.T, seatDesignVersion int, frozen bool) (*Server, *http.Request, core.WorkOrder, string, string, string) {
	t.Helper()
	design := core.GovernanceDesignContext{ID: "component-fixture", Title: "Fixture", Category: "component", Version: 3, Content: "# Fixture\n\n## Fixture section\n\nThe fixture reads state.\n"}
	governance := &core.GovernanceSnapshot{Designs: []core.GovernanceDesignContext{design}}
	s, ctx, id := verificationHTTPFixtureWith(t, governance)
	order, err := s.Store.GetWorkOrder(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	call := func(name string, input any) any {
		t.Helper()
		args := map[string]any{}
		if err := json.Unmarshal(core.JSONPayload(input), &args); err != nil {
			t.Fatal(err)
		}
		args["workspace_id"], args["work_order_id"], args["session_id"], args["client_token"] = "demo", id, "session", "token"
		out, err := s.callMCPTool(httptest.NewRequest(http.MethodPost, "/mcp", nil).WithContext(ctx), name, args)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return out
	}
	access := store.VerificationAccess{TaskID: order.TaskID, WorkOrderID: id, WorkOrderAttemptID: order.AttemptID, ClientToken: "token", Claim: core.WorkOrderClaimIdentity{ClaimantID: core.TaskRunClaimantID("fixture"), SessionID: "session"}}
	pins := []core.VerificationPin{{Kind: "requirement", DocumentID: "req-fixture", Version: 1}, {Kind: "system_design", DocumentID: design.ID, Version: design.Version}}
	vc := store.VerificationContext{Revisions: []core.VerificationRevision{{Repository: "repo", RemoteIdentity: "https://github.com/org/repo", SHA: order.HeadSHA}}, GoverningPins: pins, Discovery: []json.RawMessage{core.JSONPayload(map[string]any{"repository": "repo", "revision": order.HeadSHA, "state": "no_manifest"})}}
	selection := &store.VerificationSelection{Receipt: verification.SelectionReceipt{SchemaVersion: 1, Stage: "verify", ContextPins: []verification.Pin{{Kind: "requirement", DocumentID: "req-fixture", Version: 1}, {Kind: "system_design", DocumentID: design.ID, Version: design.Version}}, Kits: []verification.KitReceipt{}}, Subjects: []store.VerificationSubjectContract{}}
	created, err := s.Store.(store.VerificationStore).ApplyVerification(ctx, store.VerificationCommand{Kind: store.VerificationCreateContext, Key: "attempted", Access: access, Context: &vc, Selection: selection})
	if err != nil {
		t.Fatal(err)
	}
	contextID := created.ID
	contract := verification.Exercise{ID: "observe", Kind: "script", Argv: []string{"check"}, TimeoutSeconds: 30, RequiredAssertions: []verification.Assertion{}, RetryPolicy: "operator_action_required"}
	call("register_verification_obligation", workorder.VerificationObligationRequest{ContextID: contextID, ObligationID: "observe", Description: "Observe the fixture state", Sources: []workorder.VerificationSource{{DocumentID: "req-fixture", Version: 1, SectionID: "REQ-1"}}, Contract: contract})
	snapshot, err := s.Store.(store.VerificationStore).ReadVerification(ctx, access, contextID)
	if err != nil {
		t.Fatal(err)
	}
	subject := core.VerificationSubject{Kind: "ordinary", ObligationID: "observe", ContractDigest: snapshot.Obligations[0].Digest}
	coverage := store.VerificationCoverage{ObligationIDs: []string{"observe"}, Justification: "The obligation observes the requirement; the design section needs no separate check.", Sources: []store.VerificationCoverageSource{
		{Source: store.VerificationCoverageReference{DocumentID: "req-fixture", Version: 1, SectionID: "REQ-1"}, Disposition: "covered", Explanation: "The obligation reads the state", Subjects: []core.VerificationSubject{subject}},
		{Source: store.VerificationCoverageReference{DocumentID: design.ID, Version: design.Version, SectionID: "Fixture section"}, Disposition: "not_applicable", Explanation: "Covered by the requirement check", Subjects: []core.VerificationSubject{}},
	}}
	environment := core.VerificationEnvironment{Target: "fixture", OS: "unknown", Architecture: "unknown", Runtime: "unknown", Deployment: "unknown"}
	run := call("start_verification_attempt", workorder.VerificationStartRequest{ContextID: contextID, StartKey: "observe-1", Subject: subject, EffectiveActions: []core.VerificationPermission{}, Environment: environment, EffectivePermissions: []verification.Permission{}, SafeInputs: map[string]json.RawMessage{}, Coverage: coverage}).(store.VerificationReceipt).ID
	at := time.Now().UTC().Format(time.RFC3339Nano)
	zero, no := 0, false
	report := core.VerificationEvidence{ID: "observe-report", Type: "execution_report", SchemaVersion: 1, SubmissionKey: "evidence", CapturedAt: at, ReceivedAt: at, SubmittedBy: "user:fixture", CapturedBy: core.VerificationCaptureActor{Identity: "fixture", Kind: "tool", Version: "1", Attribution: "self_reported"}, WorkspaceID: "demo", TaskID: order.TaskID, WorkOrderID: id, WorkOrderAttemptID: order.AttemptID, ContextID: contextID, RunID: run, Subject: subject, Revisions: vc.Revisions, GoverningPins: pins, SafeInputs: map[string]json.RawMessage{}, Environment: environment}
	report.Payload = core.JSONPayload(core.ExecutionReportPayload{Argv: []string{"check"}, Tool: "check", ToolVersion: "1", Runtime: "fixture", StartedAt: at, EndedAt: at, ExitCode: &zero, TimedOut: &no, Cancelled: &no, StdoutSHA256: strings.Repeat("a", 64), StderrSHA256: strings.Repeat("b", 64), StdoutTruncated: &no, StderrTruncated: &no})
	call("submit_verification_evidence", workorder.VerificationEvidenceRequest{ContextID: contextID, RunID: run, SubmissionKey: "evidence", Evidence: []json.RawMessage{core.JSONPayload(report)}})
	call("report_verification_outcome", workorder.VerificationOutcomeRequest{ContextID: contextID, RunID: run, State: "succeeded", ExitCode: &zero})
	call("submit_verification", workorder.VerificationSubmitRequest{ContextID: contextID, Outcome: "succeeded", Coverage: coverage})
	order, err = s.Store.GetWorkOrder(ctx, id)
	if err != nil || order.VerificationContextID != contextID {
		t.Fatalf("seal did not complete the verify order with its context: %+v %v", order, err)
	}
	seatDesign := design
	seatDesign.Version = seatDesignVersion
	request, review := claimReviewSeat(t, s, ctx, order, &core.GovernanceSnapshot{Designs: []core.GovernanceDesignContext{seatDesign}}, frozen)
	if review.VerificationContextID != contextID {
		t.Fatalf("review order names context %q, want %q", review.VerificationContextID, contextID)
	}
	return s, request, review, contextID, run, report.ID
}

// TestVerificationReviewAuthorityDrift seals a context under governing design
// component-fixture v3 and claims a legacy review seat that already holds v4
// from before seats took their context's versions. Over MCP, approve is
// refused with the coded drift refusal and no write; changes_requested citing
// the same context is accepted and bounces the task to implement without a
// restart, so the successor submission can re-verify the same head under v4
// (component-verification-service "Authority drift between seal and review";
// req-verification-kits AC-4.2; DEC-185(4)).
func TestVerificationReviewAuthorityDrift(t *testing.T) {
	s, request, review, contextID, run, evidence := attemptedReviewClaimFixtureSeatDesign(t, 4, true)
	if review.GovernanceSnapshot == nil || len(review.GovernanceSnapshot.Designs) != 1 || review.GovernanceSnapshot.Designs[0].Version != 4 {
		t.Fatalf("legacy seat pins %s, want its frozen component-fixture v4", core.JSONPayload(review.GovernanceSnapshot))
	}
	assessment := map[string]any{"context_ids": []any{contextID}, "run_ids": []any{run}, "evidence_ids": []any{evidence}, "mappings": []any{
		map[string]any{"document_id": "req-fixture", "version": 1, "acceptance_criterion_id": "AC-1.1", "evidence_ids": []any{evidence}, "assessment": "The succeeded run's execution report supports the criterion."},
		map[string]any{"document_id": "component-fixture", "version": 3, "acceptance_criterion_id": "", "evidence_ids": []any{}, "assessment": "The run observed the sealed v3 section; v4 has not been verified."},
	}}
	submit := func(t *testing.T, verdict string) error {
		t.Helper()
		args := reviewClaimVerdict(contextID)
		args["verdict"], args["verification_assessment"] = verdict, assessment
		if verdict == "changes_requested" {
			args["reason_code"], args["feedback"] = "reverify", "component-fixture v4 was confirmed after the seal; submit the same head again so verification runs under v4."
			args["findings"] = []any{map[string]any{"severity": "p2", "problem": "authority drift", "requested_fix": "submit the same head again so verification runs under v4"}}
		}
		args["governance_assessment"] = map[string]any{"design_applicable": true, "decision_citable": false, "cited_ids": []any{"component-fixture"}, "unknown_ids": []any{}, "ungoverned_ids": []any{}, "superseded_ids": []any{}, "conflicts": []any{}}
		args["workspace_id"], args["work_order_id"], args["session_id"] = "demo", review.ID, "review-session"
		_, err := s.callMCPTool(request, "submit_review_verdict", args)
		return err
	}
	state := func(t *testing.T) string {
		t.Helper()
		events, err := s.Store.ListEvents(request.Context(), review.TaskID)
		if err != nil {
			t.Fatal(err)
		}
		order, err := s.Store.GetWorkOrder(request.Context(), review.ID)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("%d %s %s", len(events), order.State, order.UpdatedAt)
	}
	before := state(t)
	err := submit(t, "approve")
	if after := state(t); after != before {
		t.Fatalf("refused approval wrote state: %s -> %s", before, after)
	}
	var refusal *store.VerificationRefusal
	field := "verification_assessment.context_ids[0]"
	if !errors.As(err, &refusal) || refusal.Code != store.VerificationCodeReviewAuthorityDrift || refusal.Field != field || !errors.Is(err, store.ErrVerificationAccess) {
		t.Fatalf("approve under drift = %v, want %s at %s", err, store.VerificationCodeReviewAuthorityDrift, field)
	}
	if !strings.HasPrefix(err.Error(), refusal.Code+" at "+field+": ") || !strings.Contains(refusal.Rule, "component-fixture v3") || !strings.Contains(refusal.Rule, "v4") || !strings.Contains(refusal.Remedy, "changes_requested") || !strings.HasSuffix(err.Error(), refusal.Remedy) {
		t.Fatalf("drift refusal text %q lacks both versions or the changes_requested remedy", err.Error())
	}
	if err := submit(t, "changes_requested"); err != nil {
		t.Fatalf("changes_requested under drift: %v", err)
	}
	task, err := s.Store.GetTask(request.Context(), review.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if task.NextStage != core.StageImplement || core.TaskTerminal(task.State) {
		t.Fatalf("task after changes_requested = state %s next_stage %s, want a live bounce to implement", task.State, task.NextStage)
	}
	events, err := s.Store.ListEvents(request.Context(), review.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		if e.Kind == "review.completed" && strings.Contains(string(e.Payload), contextID) && strings.Contains(string(e.Payload), "changes_requested") {
			return
		}
	}
	t.Fatal("accepted changes_requested did not record the cited context")
}

// TestVerificationReviewSeatTakesSealedVersions seals a context under
// component-fixture v3 and claims a new review seat with v4, as a claim that
// follows a newer confirmation does. The seat takes the sealed v3 pins and the
// verify order's digest, and an ordinary approve over MCP that cites the
// sealed v3 versions is accepted with no drift recorded (DEC-185(4);
// feature-stops-clear-themselves change 4).
func TestVerificationReviewSeatTakesSealedVersions(t *testing.T) {
	s, request, review, contextID, run, evidence := attemptedReviewClaimFixtureSeatDesign(t, 4, false)
	verify, err := s.Store.GetWorkOrder(request.Context(), "verification-http-verify-1")
	if err != nil {
		t.Fatal(err)
	}
	if review.GovernanceSnapshot == nil || len(review.GovernanceSnapshot.Designs) != 1 || review.GovernanceSnapshot.Designs[0].Version != 3 || review.GovernanceSnapshotDigest != verify.GovernanceSnapshotDigest || !reflect.DeepEqual(review.ServedRequirementSnapshot, verify.ServedRequirementSnapshot) {
		t.Fatalf("seat pins %s digest %q, want the verify order's v3 pins and digest %q", core.JSONPayload(review.GovernanceSnapshot), review.GovernanceSnapshotDigest, verify.GovernanceSnapshotDigest)
	}
	verdict := reviewClaimVerdict(contextID)
	verdict["verification_assessment"] = map[string]any{"context_ids": []any{contextID}, "run_ids": []any{run}, "evidence_ids": []any{evidence}, "mappings": []any{
		map[string]any{"document_id": "req-fixture", "version": 1, "acceptance_criterion_id": "AC-1.1", "evidence_ids": []any{evidence}, "assessment": "The succeeded run's execution report supports the criterion."},
		map[string]any{"document_id": "component-fixture", "version": 3, "acceptance_criterion_id": "", "evidence_ids": []any{}, "assessment": "The run observed the sealed v3 section."},
	}}
	verdict["governance_assessment"] = map[string]any{"design_applicable": true, "decision_citable": false, "cited_ids": []any{"component-fixture"}, "unknown_ids": []any{}, "ungoverned_ids": []any{}, "superseded_ids": []any{}, "conflicts": []any{}}
	verdict["workspace_id"], verdict["work_order_id"], verdict["session_id"] = "demo", review.ID, "review-session"
	if _, err := s.callMCPTool(request, "submit_review_verdict", verdict); err != nil {
		t.Fatalf("approve under the sealed versions: %v", err)
	}
	events, err := s.Store.ListEvents(request.Context(), review.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		if e.Kind == "review.completed" && strings.Contains(string(e.Payload), contextID) {
			if strings.Contains(string(e.Payload), `"authority_drift":true`) {
				t.Fatalf("accepted approve recorded drift: %s", e.Payload)
			}
			return
		}
	}
	t.Fatal("accepted approve did not record the cited context")
}

// TestVerificationReviewAssessmentOnAttemptedContext submits, over MCP, the
// two refusal cases that need a latest attempt and a governing design pin,
// then the complete assessment (component-verification-service "Correctable
// refusals"; req-verification-kits AC-4.2, AC-8.3).
func TestVerificationReviewAssessmentOnAttemptedContext(t *testing.T) {
	s, request, review, contextID, run, evidence := attemptedReviewClaimFixture(t)
	requirement := map[string]any{"document_id": "req-fixture", "version": 1, "acceptance_criterion_id": "AC-1.1", "evidence_ids": []any{evidence}, "assessment": "The succeeded run's execution report supports the criterion."}
	design := map[string]any{"document_id": "component-fixture", "version": 3, "acceptance_criterion_id": "", "evidence_ids": []any{}, "assessment": "The design section needs no separate observation."}
	complete := func() map[string]any {
		return map[string]any{"context_ids": []any{contextID}, "run_ids": []any{run}, "evidence_ids": []any{evidence}, "mappings": []any{requirement, design}}
	}
	state := func(t *testing.T) string {
		t.Helper()
		events, err := s.Store.ListEvents(request.Context(), review.TaskID)
		if err != nil {
			t.Fatal(err)
		}
		order, err := s.Store.GetWorkOrder(request.Context(), review.ID)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("%d %s %s", len(events), order.State, order.UpdatedAt)
	}
	submit := func(t *testing.T, assessment map[string]any) error {
		t.Helper()
		verdict := reviewClaimVerdict(contextID)
		verdict["verification_assessment"] = assessment
		// The fixture pins a governing design, so the governance assessment cites it.
		verdict["governance_assessment"] = map[string]any{"design_applicable": true, "decision_citable": false, "cited_ids": []any{"component-fixture"}, "unknown_ids": []any{}, "ungoverned_ids": []any{}, "superseded_ids": []any{}, "conflicts": []any{}}
		verdict["workspace_id"], verdict["work_order_id"], verdict["session_id"] = "demo", review.ID, "review-session"
		_, err := s.callMCPTool(request, "submit_review_verdict", verdict)
		return err
	}
	for _, tc := range []struct {
		name, code, field string
		edit              func(map[string]any)
	}{
		{"LatestRunMissing", store.VerificationCodeReviewRunMissing, "verification_assessment.run_ids", func(a map[string]any) {
			a["run_ids"], a["evidence_ids"] = []any{}, []any{}
			a["mappings"] = []any{map[string]any{"document_id": "req-fixture", "version": 1, "acceptance_criterion_id": "AC-1.1", "evidence_ids": []any{}, "assessment": "Assessed without the run."}, design}
		}},
		{"DesignMappingCriterion", store.VerificationCodeReviewCriterionUnexpected, "verification_assessment.mappings[1].acceptance_criterion_id", func(a map[string]any) {
			withCriterion := map[string]any{}
			for k, v := range design {
				withCriterion[k] = v
			}
			withCriterion["acceptance_criterion_id"] = "AC-1.1"
			a["mappings"] = []any{requirement, withCriterion}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assessment := complete()
			tc.edit(assessment)
			before := state(t)
			err := submit(t, assessment)
			if after := state(t); after != before {
				t.Fatalf("refused verdict wrote state: %s -> %s", before, after)
			}
			var refusal *store.VerificationRefusal
			if !errors.As(err, &refusal) || refusal.Code != tc.code || refusal.Field != tc.field || !errors.Is(err, store.ErrVerificationInvalid) {
				t.Fatalf("refusal = %v, want code %s at %s", err, tc.code, tc.field)
			}
			if !strings.HasPrefix(err.Error(), tc.code+" at "+tc.field+": ") || refusal.Rule == "" || refusal.Remedy == "" || !strings.HasSuffix(err.Error(), refusal.Remedy) {
				t.Fatalf("refusal text %q lacks code, field, rule and remedy", err.Error())
			}
		})
	}
	t.Run("CompleteAssessmentAccepted", func(t *testing.T) {
		if err := submit(t, complete()); err != nil {
			t.Fatalf("complete assessment: %v", err)
		}
		events, err := s.Store.ListEvents(request.Context(), review.TaskID)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range events {
			if e.Kind == "review.completed" && strings.Contains(string(e.Payload), contextID) && strings.Contains(string(e.Payload), run) {
				return
			}
		}
		t.Fatal("accepted verdict did not record the cited context and run")
	})
}

// TestVerificationLateRequirementReachesRecoveredVerifyOrder replays the
// late task-context case: a verify order claimed before the operator attaches
// a requirement pins no requirement, so a kit pinning it is ineligible. The
// refresh reports the divergence, and after release, operator recovery, and
// a new claim, prepare_verification pins the requirement at its current
// version and selects the kit (component-work-orders, Verify authority at
// claim; component-verification-service; req-verification-kits AC-2.1).
func TestVerificationLateRequirementReachesRecoveredVerifyOrder(t *testing.T) {
	b := store.NewVolatileBackend()
	t.Cleanup(b.Close)
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	private := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	head := fixtureSHA("late-requirement-head")
	forge := newKitForge(t, private, map[string]*kitForgeRepo{"org/repo": {head: head, manifests: map[string]string{head: kitManifest(2, [2]string{"k-late", pinsYAML("{document_id: req-late, version: 2}", "")})}, roots: map[string][]string{head: {".conveyor/kits/k-late"}}}})
	cfg := &config.Config{Workspace: "demo", Repos: []config.Repo{{Name: "repo", URL: "https://github.com/org/repo", GitHub: "org/repo", Base: "main"}}, Routing: config.Routing{Stages: map[string]config.StageRoute{"verify": {Execution: config.ExecutionMCP, TimeoutText: "1h", Timeout: time.Hour}}}}
	if _, err = b.BootstrapWorkspaceConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	b.ConfigureGitHubAppKeyEncryptionKey(bytes.Repeat([]byte{41}, 32))
	if _, err = b.StoreWorkspaceGitHubApp(ctx, "demo", core.WorkspaceGitHubAppCredential{WorkspaceGitHubAppStatus: core.WorkspaceGitHubAppStatus{AppID: 41, AppSlug: "conveyor-demo", ClientID: "client"}, PrivateKey: private}); err != nil {
		t.Fatal(err)
	}
	if _, err = b.RecordWorkspaceGitHubAppInstallation(ctx, "demo", 41, 12, "org"); err != nil {
		t.Fatal(err)
	}
	requirement := func(statement string) core.RequirementVersion {
		return core.RequirementVersion{RequirementID: "req-late", Content: "# req-late\n\n```conveyor:requirements\n- id: REQ-1\n  statement: " + statement + "\n```", Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: statement}}, Origin: core.RequirementOriginOperator}
	}
	if _, _, err = b.CreateRequirement(ctx, core.Requirement{ID: "req-late", Title: "Late"}, requirement("Observe the integration.")); err != nil {
		t.Fatal(err)
	}
	if _, _, err = b.ConfirmRequirementVersion(ctx, "req-late", 1); err != nil {
		t.Fatal(err)
	}
	if _, err = b.ProposeRequirementVersion(ctx, requirement("Observe the integration end to end.")); err != nil {
		t.Fatal(err)
	}
	if _, _, err = b.ConfirmRequirementVersion(ctx, "req-late", 2); err != nil {
		t.Fatal(err)
	}
	task := core.Task{ID: "late-requirement", Workspace: "demo", Repo: "repo", Title: "late requirement", Branch: "conveyor/late", State: core.TaskRunning, NextStage: core.StageVerify, ReviewedHeadSHA: head, CreatedAt: time.Now().UTC()}
	task.SetupContract.VerifyStage = true
	task.SetupContract.MaxBounces = 10
	if err = b.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	job := core.Job{ID: task.ID + "-verify-1", TaskID: task.ID, Stage: core.StageVerify, State: core.JobPending}
	if _, err = storetest.CreateStageWorkOrder(ctx, b, job, core.WorkOrder{ID: job.ID, JobID: job.ID, TaskID: task.ID, Stage: core.StageVerify, State: core.WorkOrderQueued, HeadSHA: head, CreatedAt: task.CreatedAt}); err != nil {
		t.Fatal(err)
	}
	bundle, err := pack.Load("")
	if err != nil {
		t.Fatal(err)
	}
	service := &workorder.Service{Store: b, Pack: bundle, ConfigProvider: func(context.Context) (*config.Config, error) { return cfg, nil }, GitHubApps: github.NewAppClient(forge.server.Client(), forge.server.URL), WorkspaceGitHubApps: b}
	s := NewServer(b)
	s.Workspace = "demo"
	s.WorkOrders = service
	workerCtx := store.WithActor(ctx, store.Actor{ID: store.UserActorID("fixture"), Role: core.ActorUser})
	claim := func(session string) core.WorkOrder {
		t.Helper()
		order, claimErr := service.Claim(workerCtx, job.ID, core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID("fixture"), SessionID: session, ClientToken: session + "-token", Lease: time.Hour})
		if claimErr != nil {
			t.Fatal(claimErr)
		}
		return order
	}
	prepare := func(session, requestKey string) store.VerificationSnapshot {
		t.Helper()
		w := verificationRESTCall(s, workerCtx, job.ID, "prepare_verification", map[string]any{"workspace_id": "demo", "work_order_id": job.ID, "session_id": session, "client_token": session + "-token", "request_key": requestKey})
		if w.Code != http.StatusOK {
			t.Fatalf("prepare_verification %s: %d %s", requestKey, w.Code, w.Body.String())
		}
		var snapshot store.VerificationSnapshot
		if decodeErr := json.Unmarshal(w.Body.Bytes(), &snapshot); decodeErr != nil || len(snapshot.Contexts) != 1 || len(snapshot.Selections) != 1 {
			t.Fatalf("prepare_verification %s: %v %s", requestKey, decodeErr, w.Body.String())
		}
		return snapshot
	}
	kit := func(snapshot store.VerificationSnapshot) verification.KitReceipt {
		t.Helper()
		kits := snapshot.Selections[0].Receipt.Kits
		if len(kits) != 1 || kits[0].KitID != "k-late" {
			t.Fatalf("selection kits = %+v", kits)
		}
		return kits[0]
	}

	first := claim("first")
	if first.ServedRequirementSnapshot == nil || len(first.ServedRequirementSnapshot) != 0 {
		t.Fatalf("first claim pinned %+v", first.ServedRequirementSnapshot)
	}
	before := kit(prepare("first", "before-attach"))
	if before.Eligibility != "ineligible" || len(before.Reasons) == 0 || before.Reasons[0].Code != "pin_not_authoritative" {
		t.Fatalf("kit before attachment = %+v", before)
	}
	if _, err = service.Get(workerCtx, job.ID, "first"); err != nil {
		t.Fatal(err)
	}

	// The operator confirms triage's task-context proposal while the claim is live.
	if _, _, err = b.ProposeTaskContext(ctx, core.TaskContextProposalInput{TaskID: task.ID, TargetKind: core.TaskContextProposalRequirement, TargetID: "req-late", Source: core.TaskContextProposalTriage, Justification: "The task fixes the integration exercise."}); err != nil {
		t.Fatal(err)
	}
	if _, err = b.ConfirmTaskContextProposal(ctx, task.ID, core.TaskContextProposalRequirement, "req-late"); err != nil {
		t.Fatal(err)
	}
	refresh, err := service.RefreshContext(workerCtx, job.ID, "first", "")
	if err != nil {
		t.Fatal(err)
	}
	if refresh.ComparisonStatus != core.ContextAuthorityDiverged || !slices.Contains(refresh.AuthorityDivergence, core.ContextAuthorityDivergence{Kind: "requirement", DocumentID: "req-late", PinnedVersion: 0, LiveVersion: 2}) {
		t.Fatalf("refresh = %q %+v", refresh.ComparisonStatus, refresh.AuthorityDivergence)
	}

	if _, err = storetest.ReleaseWorkerClaim(ctx, b, job.ID, "fixture", core.WorkOrderRelease{SessionID: "first", Reason: "pinned authority diverged", Cause: core.WorkOrderReleaseCauseOperatorAction, Outcome: core.WorkOrderOutcomeReleased}); err != nil {
		t.Fatal(err)
	}
	operator := store.WithActor(ctx, store.Actor{ID: store.UserActorID("operator"), Role: core.ActorUser})
	if _, err = storetest.RecoverWorkOrder(operator, b, job.ID, "recover-late-requirement", time.Hour); err != nil {
		t.Fatal(err)
	}
	second := claim("second")
	if len(second.ServedRequirementSnapshot) != 1 || second.ServedRequirementSnapshot[0].ID != "req-late" || second.ServedRequirementSnapshot[0].Version != 2 {
		t.Fatalf("recovered claim pinned %+v", second.ServedRequirementSnapshot)
	}
	after := prepare("second", "after-recovery")
	if !slices.Contains(after.Contexts[0].GoverningPins, core.VerificationPin{Kind: "requirement", DocumentID: "req-late", Version: 2}) {
		t.Fatalf("governing pins = %+v", after.Contexts[0].GoverningPins)
	}
	if selected := kit(after); selected.Eligibility != "eligible" {
		t.Fatalf("kit after recovery = %+v", selected)
	}
	if len(after.Selections[0].Subjects) != 1 || after.Selections[0].Subjects[0].Subject.KitID != "k-late" {
		t.Fatalf("selected subjects = %+v", after.Selections[0].Subjects)
	}
}

// TestVerificationDriftedKitPinIsSelectedWithWarning: a kit that pins an
// older version of a requirement the verify order holds is selected, and the
// claim's get_verification_context read carries the pin_version_drift warning
// with both versions, as a reviewer reads it (req-verification-kits AC-2.2;
// component-verification-kit-contract invariant 12; component-review
// invariant 23; DEC-111(1)).
func TestVerificationDriftedKitPinIsSelectedWithWarning(t *testing.T) {
	b := store.NewVolatileBackend()
	t.Cleanup(b.Close)
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	private := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	head := fixtureSHA("drifted-pin-head")
	forge := newKitForge(t, private, map[string]*kitForgeRepo{"org/repo": {head: head, manifests: map[string]string{head: kitManifest(2, [2]string{"k-drift", pinsYAML("{document_id: req-drift, version: 1}", "")})}, roots: map[string][]string{head: {".conveyor/kits/k-drift"}}}})
	cfg := &config.Config{Workspace: "demo", Repos: []config.Repo{{Name: "repo", URL: "https://github.com/org/repo", GitHub: "org/repo", Base: "main"}}, Routing: config.Routing{Stages: map[string]config.StageRoute{"verify": {Execution: config.ExecutionMCP, TimeoutText: "1h", Timeout: time.Hour}}}}
	if _, err = b.BootstrapWorkspaceConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	b.ConfigureGitHubAppKeyEncryptionKey(bytes.Repeat([]byte{41}, 32))
	if _, err = b.StoreWorkspaceGitHubApp(ctx, "demo", core.WorkspaceGitHubAppCredential{WorkspaceGitHubAppStatus: core.WorkspaceGitHubAppStatus{AppID: 41, AppSlug: "conveyor-demo", ClientID: "client"}, PrivateKey: private}); err != nil {
		t.Fatal(err)
	}
	if _, err = b.RecordWorkspaceGitHubAppInstallation(ctx, "demo", 41, 12, "org"); err != nil {
		t.Fatal(err)
	}
	requirement := func(statement string) core.RequirementVersion {
		return core.RequirementVersion{RequirementID: "req-drift", Content: "# req-drift\n\n```conveyor:requirements\n- id: REQ-1\n  statement: " + statement + "\n```", Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: statement}}, Origin: core.RequirementOriginOperator}
	}
	if _, _, err = b.CreateRequirement(ctx, core.Requirement{ID: "req-drift", Title: "Drift"}, requirement("Observe the integration.")); err != nil {
		t.Fatal(err)
	}
	if _, _, err = b.ConfirmRequirementVersion(ctx, "req-drift", 1); err != nil {
		t.Fatal(err)
	}
	if _, err = b.ProposeRequirementVersion(ctx, requirement("Observe the integration end to end.")); err != nil {
		t.Fatal(err)
	}
	if _, _, err = b.ConfirmRequirementVersion(ctx, "req-drift", 2); err != nil {
		t.Fatal(err)
	}
	task := core.Task{ID: "drifted-pin", Workspace: "demo", Repo: "repo", Title: "drifted pin", Branch: "conveyor/drifted-pin", State: core.TaskRunning, NextStage: core.StageVerify, ReviewedHeadSHA: head, CreatedAt: time.Now().UTC()}
	task.SetupContract.VerifyStage = true
	task.SetupContract.MaxBounces = 10
	if err = b.CreateTaskWithDependenciesAndContext(ctx, task, nil, store.TaskContextInput{RequirementIDs: []string{"req-drift"}}); err != nil {
		t.Fatal(err)
	}
	job := core.Job{ID: task.ID + "-verify-1", TaskID: task.ID, Stage: core.StageVerify, State: core.JobPending}
	if _, err = storetest.CreateStageWorkOrder(ctx, b, job, core.WorkOrder{ID: job.ID, JobID: job.ID, TaskID: task.ID, Stage: core.StageVerify, State: core.WorkOrderQueued, HeadSHA: head, CreatedAt: task.CreatedAt}); err != nil {
		t.Fatal(err)
	}
	bundle, err := pack.Load("")
	if err != nil {
		t.Fatal(err)
	}
	service := &workorder.Service{Store: b, Pack: bundle, ConfigProvider: func(context.Context) (*config.Config, error) { return cfg, nil }, GitHubApps: github.NewAppClient(forge.server.Client(), forge.server.URL), WorkspaceGitHubApps: b}
	s := NewServer(b)
	s.Workspace = "demo"
	s.WorkOrders = service
	workerCtx := store.WithActor(ctx, store.Actor{ID: store.UserActorID("fixture"), Role: core.ActorUser})
	order, err := service.Claim(workerCtx, job.ID, core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID("fixture"), SessionID: "drift", ClientToken: "drift-token", Lease: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if len(order.ServedRequirementSnapshot) != 1 || order.ServedRequirementSnapshot[0].ID != "req-drift" || order.ServedRequirementSnapshot[0].Version != 2 {
		t.Fatalf("claim pinned %+v", order.ServedRequirementSnapshot)
	}
	claim := map[string]any{"workspace_id": "demo", "work_order_id": job.ID, "session_id": "drift", "client_token": "drift-token"}
	prepare := map[string]any{"request_key": "drift"}
	for k, v := range claim {
		prepare[k] = v
	}
	w := verificationRESTCall(s, workerCtx, job.ID, "prepare_verification", prepare)
	if w.Code != http.StatusOK {
		t.Fatalf("prepare_verification: %d %s", w.Code, w.Body.String())
	}
	var prepared store.VerificationSnapshot
	if err = json.Unmarshal(w.Body.Bytes(), &prepared); err != nil || len(prepared.Contexts) != 1 {
		t.Fatalf("prepare_verification: %v %s", err, w.Body.String())
	}
	read := map[string]any{"context_id": prepared.Contexts[0].ID}
	for k, v := range claim {
		read[k] = v
	}
	out, err := s.callMCPTool(httptest.NewRequest(http.MethodPost, "/mcp", nil).WithContext(workerCtx), "get_verification_context", read)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := out.(store.VerificationSnapshot)
	if len(snapshot.Selections) != 1 || len(snapshot.Selections[0].Receipt.Kits) != 1 {
		t.Fatalf("selections = %+v", snapshot.Selections)
	}
	kit := snapshot.Selections[0].Receipt.Kits[0]
	pinned := verification.Pin{Kind: verification.PinRequirement, DocumentID: "req-drift", Version: 1}
	want := []verification.SelectionReason{{Code: verification.ReasonPinVersionDrift, Pin: &pinned, Message: "requirement req-drift: kit pins v1, authoritative v2"}}
	if kit.KitID != "k-drift" || kit.Eligibility != "eligible" || !reflect.DeepEqual(kit.Reasons, want) {
		t.Fatalf("drifted kit = %+v", kit)
	}
	if len(snapshot.Selections[0].Subjects) != 1 || snapshot.Selections[0].Subjects[0].Subject.KitID != "k-drift" {
		t.Fatalf("drifted kit was not selected for verify: %+v", snapshot.Selections[0].Subjects)
	}
}

// isolationPrepareFixture is a claimed verify order whose GitHub App reads the
// commits that a test names, over the volatile backend.
type isolationPrepareFixture struct {
	t     *testing.T
	s     *Server
	ctx   context.Context
	id    string
	task  string
	other string
}

func newIsolationPrepareFixture(t *testing.T, private string, files []kitisolation.File, other *kitForgeRepo) *isolationPrepareFixture {
	t.Helper()
	return newIsolationPrepareRepo(t, private, &kitForgeRepo{files: files}, other)
}

func newIsolationPrepareRepo(t *testing.T, private string, repo, other *kitForgeRepo) *isolationPrepareFixture {
	t.Helper()
	b := store.NewVolatileBackend()
	t.Cleanup(b.Close)
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	head := fixtureSHA("isolation-head")
	repo.head = head
	if other == nil {
		other = &kitForgeRepo{head: fixtureSHA("isolation-other"), files: []kitisolation.File{{Path: "README.md", Mode: "100644", Body: "none"}}}
	}
	forge := newKitForge(t, private, map[string]*kitForgeRepo{"org/repo": repo, "org/other": other})
	cfg := &config.Config{Workspace: "demo", Repos: []config.Repo{{Name: "repo", URL: "https://github.com/org/repo", GitHub: "org/repo", Base: "main"}, {Name: "other", URL: "https://github.com/org/other", GitHub: "org/other", Base: "main"}}, Routing: config.Routing{Stages: map[string]config.StageRoute{"verify": {Execution: config.ExecutionMCP, TimeoutText: "1h", Timeout: time.Hour}}}}
	_, err := b.BootstrapWorkspaceConfig(ctx, cfg)
	must(err)
	b.ConfigureGitHubAppKeyEncryptionKey(bytes.Repeat([]byte{41}, 32))
	_, err = b.StoreWorkspaceGitHubApp(ctx, "demo", core.WorkspaceGitHubAppCredential{WorkspaceGitHubAppStatus: core.WorkspaceGitHubAppStatus{AppID: 41, AppSlug: "conveyor-demo", ClientID: "client"}, PrivateKey: private})
	must(err)
	_, err = b.RecordWorkspaceGitHubAppInstallation(ctx, "demo", 41, 12, "org")
	must(err)
	_, _, err = b.CreateRequirement(ctx, core.Requirement{ID: kitisolation.Requirement, Title: "Isolated"}, core.RequirementVersion{RequirementID: kitisolation.Requirement, Content: "# Isolated\n\n```conveyor:requirements\n- id: REQ-1\n  statement: Observe.\n```", Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Observe."}}, Origin: core.RequirementOriginOperator})
	must(err)
	_, _, err = b.ConfirmRequirementVersion(ctx, kitisolation.Requirement, 1)
	must(err)
	task := core.Task{ID: "isolated-kits", Workspace: "demo", Repo: "repo", Title: "isolated kits", Branch: "conveyor/isolated-kits", State: core.TaskRunning, NextStage: core.StageVerify, ReviewedHeadSHA: head, CreatedAt: time.Now().UTC()}
	task.SetupContract.VerifyStage = true
	task.SetupContract.MaxBounces = 10
	must(b.CreateTaskWithDependenciesAndContext(ctx, task, nil, store.TaskContextInput{RequirementIDs: []string{kitisolation.Requirement}}))
	job := core.Job{ID: task.ID + "-verify-1", TaskID: task.ID, Stage: core.StageVerify, State: core.JobPending}
	_, err = storetest.CreateStageWorkOrder(ctx, b, job, core.WorkOrder{ID: job.ID, JobID: job.ID, TaskID: task.ID, Stage: core.StageVerify, State: core.WorkOrderQueued, HeadSHA: head, BaselineSHA: fixtureSHA("isolation-baseline"), CreatedAt: task.CreatedAt})
	must(err)
	bundle, err := pack.Load("")
	must(err)
	service := &workorder.Service{Store: b, Pack: bundle, ConfigProvider: func(context.Context) (*config.Config, error) { return cfg, nil }, GitHubApps: github.NewAppClient(forge.server.Client(), forge.server.URL), WorkspaceGitHubApps: b}
	s := NewServer(b)
	s.Workspace = "demo"
	s.WorkOrders = service
	workerCtx := store.WithActor(ctx, store.Actor{ID: store.UserActorID("fixture"), Role: core.ActorUser})
	_, err = service.Claim(workerCtx, job.ID, core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID("fixture"), SessionID: "session", ClientToken: "token", Lease: time.Hour})
	must(err)
	return &isolationPrepareFixture{t: t, s: s, ctx: workerCtx, id: job.ID, task: task.ID, other: other.head}
}

func (f *isolationPrepareFixture) call(name string, input any) *httptest.ResponseRecorder {
	f.t.Helper()
	args := map[string]any{}
	if err := json.Unmarshal(core.JSONPayload(input), &args); err != nil {
		f.t.Fatal(err)
	}
	args["workspace_id"], args["work_order_id"], args["session_id"], args["client_token"] = "demo", f.id, "session", "token"
	return verificationRESTCall(f.s, f.ctx, f.id, name, args)
}

func (f *isolationPrepareFixture) snapshot(name string, input any) store.VerificationSnapshot {
	f.t.Helper()
	w := f.call(name, input)
	var out store.VerificationSnapshot
	if err := json.Unmarshal(w.Body.Bytes(), &out); w.Code != http.StatusOK || err != nil || len(out.Contexts) != 1 || len(out.Selections) != 1 {
		f.t.Fatalf("%s: %d %v %s", name, w.Code, err, w.Body)
	}
	return out
}

// state is everything that a refused request must leave unchanged.
func (f *isolationPrepareFixture) state(contextID string) string {
	f.t.Helper()
	events, err := f.s.Store.ListEvents(f.ctx, f.task)
	if err != nil {
		f.t.Fatal(err)
	}
	return string(core.JSONPayload(f.snapshot("get_verification_context", workorder.VerificationContextRequest{ContextID: contextID}))) + string(core.JSONPayload(events))
}

// isolationSubjects lists the frozen subjects as kind:kit/exercise@digest.
func isolationSubjects(s store.VerificationSnapshot) []string {
	out := []string{}
	for _, subject := range s.Selections[0].Subjects {
		out = append(out, subject.Subject.Kind+":"+subject.Subject.KitID+"/"+subject.Subject.ExerciseID+"@"+subject.Subject.ContentDigest)
	}
	return out
}

// TestPrepareIsolatedKitEntries proves that preparation freezes the valid kits
// beside a broken one, never the broken one, and freezes no kit when anything
// but a kit entry is wrong.
func TestPrepareIsolatedKitEntries(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	private := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	valid := []string{
		"kit:" + kitisolation.GoodA + "/check@" + kitisolation.Digests[kitisolation.GoodA],
		"kit:" + kitisolation.GoodB + "/check@" + kitisolation.Digests[kitisolation.GoodB],
	}
	kitA, kitB := kitisolation.Kit(kitisolation.GoodA, "kits/"+kitisolation.GoodA), kitisolation.Kit(kitisolation.GoodB, "kits/"+kitisolation.GoodB)
	brokenKit := strings.Replace(kitisolation.Kit(kitisolation.Broken, "kits/"+kitisolation.Broken), "kind: script", "kind: robot", 1)
	brokenFile := kitisolation.File{Path: "kits/" + kitisolation.Broken + "/check.sh", Mode: "100755", Body: kitisolation.Script}
	prepare := workorder.VerificationPrepareRequest{RequestKey: "isolated"}
	summaries := func(s store.VerificationSnapshot) []string {
		out := []string{}
		for _, d := range s.Selections[0].Receipt.Diagnostics {
			if !strings.Contains(d.Path, ".manifest.") {
				out = append(out, d.Path+"="+d.Message)
			}
		}
		return out
	}
	coverage := func(s store.VerificationSnapshot) store.VerificationCoverage {
		source := store.VerificationCoverageSource{Source: store.VerificationCoverageReference{DocumentID: kitisolation.Requirement, Version: 1, SectionID: "REQ-1"}, Disposition: "covered", Explanation: "The valid kits check it", Subjects: []core.VerificationSubject{}}
		for _, subject := range s.Selections[0].Subjects {
			source.Subjects = append(source.Subjects, subject.Subject)
		}
		return store.VerificationCoverage{ObligationIDs: []string{}, Justification: "The kits observe the requirement", Sources: []store.VerificationCoverageSource{source}}
	}

	clean := newIsolationPrepareFixture(t, private, kitisolation.Clean(kitisolation.Script), nil).snapshot("prepare_verification", prepare)
	if got := isolationSubjects(clean); !slices.Equal(got, valid) || clean.Selections[0].Receipt.Invalid() || len(summaries(clean)) != 0 {
		t.Fatalf("clean control: subjects %v receipt %+v", got, clean.Selections[0].Receipt)
	}

	for _, shape := range kitisolation.Shapes() {
		t.Run("mixed/"+shape.Name, func(t *testing.T) {
			f := newIsolationPrepareFixture(t, private, shape.Commit(kitisolation.Script), nil)
			got := f.snapshot("prepare_verification", prepare)
			receipt := got.Selections[0].Receipt
			if subjects := isolationSubjects(got); !slices.Equal(subjects, valid) {
				t.Fatalf("frozen subjects = %v, want %v", subjects, valid)
			}
			if len(receipt.Kits) != 3 || receipt.Kits[1].KitID != kitisolation.Broken || receipt.Kits[1].Eligibility != "invalid" {
				t.Fatalf("broken kit = %+v", receipt.Kits)
			}
			state, detail, want := "malformed", "discovery.repo."+shape.Field, []string{"kit_entries.repo=malformed"}
			code := store.VerificationCodeDiscoveryNotValid
			if shape.DigestOnly {
				state, want, code = "present", []string{}, store.VerificationCodeSelectionInvalid
			} else if !slices.ContainsFunc(receipt.Diagnostics, func(d verification.Diagnostic) bool {
				return d.Path == detail && strings.Contains(d.Message, shape.Cause)
			}) {
				t.Fatalf("receipt lost %s %q: %+v", detail, shape.Cause, receipt.Diagnostics)
			}
			var discovery struct {
				State string `json:"state"`
			}
			if err := json.Unmarshal(got.Contexts[0].Discovery[0], &discovery); err != nil || discovery.State != state {
				t.Fatalf("stored discovery state %q %v, want %s", discovery.State, err, state)
			}
			if summary := summaries(got); !slices.Equal(summary, want) {
				t.Fatalf("receipt summary = %v, want %v", summary, want)
			}

			// The broken kit still blocks success, and the refusal writes nothing.
			contextID := got.Contexts[0].ID
			before := f.state(contextID)
			submit := workorder.VerificationSubmitRequest{ContextID: contextID, Outcome: "succeeded", Coverage: coverage(got)}
			if w := f.call("submit_verification", submit); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), code) {
				t.Fatalf("succeeded seal: %d %s, want %s", w.Code, w.Body, code)
			}
			if after := f.state(contextID); after != before {
				t.Fatalf("refused seal changed the record:\n%s\n%s", before, after)
			}
			// Feedback goes back to implementation and names the cause.
			submit.Outcome, submit.Feedback = "feedback", "Fix the broken kit."
			if w := f.call("submit_verification", submit); w.Code != http.StatusOK {
				t.Fatalf("feedback seal: %d %s", w.Code, w.Body)
			}
			interventions, err := f.s.Store.ListInterventions(f.ctx, f.task)
			if err != nil || len(interventions) != 1 || !strings.Contains(interventions[0].Comment, shape.Cause) {
				t.Fatalf("feedback lost the cause %q: %+v %v", shape.Cause, interventions, err)
			}
			access := store.VerificationAccess{TaskID: f.task, WorkOrderID: f.id, WorkOrderAttemptID: got.Contexts[0].WorkOrderAttemptID, ClientToken: "token", Claim: core.WorkOrderClaimIdentity{ClaimantID: core.TaskRunClaimantID("fixture"), SessionID: "session"}}
			sealed, err := f.s.Store.(store.VerificationStore).ReadVerification(f.ctx, access, contextID)
			if err != nil || sealed.Contexts[0].Result == nil || sealed.Contexts[0].Result.Feedback == nil {
				t.Fatalf("sealed feedback: %+v %v", sealed.Contexts, err)
			}
			grounds := sealed.Contexts[0].Result.Feedback.Grounds
			if len(grounds) == 0 || !slices.ContainsFunc(grounds, func(g store.VerificationFeedbackGround) bool { return strings.Contains(g.Message, shape.Cause) }) || slices.ContainsFunc(grounds, func(g store.VerificationFeedbackGround) bool {
				return g.Kind != store.VerificationFeedbackDeclarationDefect
			}) {
				t.Fatalf("feedback grounds = %+v", grounds)
			}
		})
	}

	for _, shape := range kitisolation.ValidShapes() {
		t.Run("valid/"+shape.Name, func(t *testing.T) {
			got := newIsolationPrepareFixture(t, private, shape.Commit(kitisolation.Script), nil).snapshot("prepare_verification", prepare)
			receipt := got.Selections[0].Receipt
			if len(receipt.Kits) != 3 || receipt.Invalid() || receipt.Kits[1].Eligibility != "eligible" {
				t.Fatalf("valid kit refused: %+v", receipt)
			}
			want := []string{valid[0], "kit:" + kitisolation.Broken + "/check@" + receipt.Kits[1].Digest, valid[1]}
			if subjects := isolationSubjects(got); !slices.Equal(subjects, want) {
				t.Fatalf("frozen subjects = %v, want %v", subjects, want)
			}
		})
	}

	for _, shape := range kitisolation.RefusedOutputs() {
		t.Run("refused/"+shape.Name, func(t *testing.T) {
			got := newIsolationPrepareFixture(t, private, shape.Commit(kitisolation.Script), nil).snapshot("prepare_verification", prepare)
			receipt := got.Selections[0].Receipt
			if subjects := isolationSubjects(got); !slices.Equal(subjects, valid) {
				t.Fatalf("frozen subjects = %v, want %v", subjects, valid)
			}
			if len(receipt.Kits) != 3 || receipt.Kits[1].Eligibility != "invalid" || !slices.Equal(summaries(got), []string{"kit_entries.repo=malformed"}) || !slices.ContainsFunc(receipt.Diagnostics, func(d verification.Diagnostic) bool {
				return d.Path == "discovery.repo."+shape.Field && strings.Contains(d.Message, shape.Cause)
			}) {
				t.Fatalf("output accepted: %+v", receipt)
			}
		})
	}

	for _, tc := range []struct {
		name     string
		manifest string
		extra    []kitisolation.File
		subjects []string
		summary  []string
	}{
		{"duplicates/kit", kitisolation.Manifest(kitA, kitisolation.Kit("twice", "kits/broken"), kitisolation.Kit("twice", "kits/broken"), kitB), []kitisolation.File{brokenFile}, valid, []string{"kit_entries.repo=malformed"}},
		{"duplicates/unnamed entries", kitisolation.Manifest(kitA, "  - {}\n", "  - {}\n", kitB), nil, valid, []string{"kit_entries.repo=malformed"}},
		{"schema/clean kits", strings.Replace(kitisolation.Manifest(kitA, kitB), "schema_version: 2", "schema_version: 3", 1), nil, []string{}, []string{"discovery.repo=malformed", "manifest.schema_version=unsupported schema; expected 1 or 2", "manifest.schema_version=unsupported schema"}},
		{"schema/root key beside a broken kit", kitisolation.Manifest(kitA, brokenKit, kitB) + "surprise: true\n", []kitisolation.File{brokenFile}, []string{}, []string{"manifest.surprise=unknown field", "discovery.repo=malformed"}},
		{"schema/unreadable manifest", "schema_version: [", nil, []string{}, []string{"manifest=unavailable", "discovery.repo=malformed"}},
		{"fallback/broken with valid kits", kitisolation.Manifest(kitA, kitB) + isolationFallback("./absent.sh"), nil, []string{}, []string{"discovery.repo=malformed"}},
		{"fallback/broken beside a broken kit", kitisolation.Manifest(kitA, brokenKit, kitB) + isolationFallback("./absent.sh"), []kitisolation.File{brokenFile}, []string{}, []string{"discovery.repo=malformed"}},
		{"fallback/valid beside a broken kit", kitisolation.Manifest(kitA, brokenKit, kitB) + isolationFallback("./kits/outside.sh"), []kitisolation.File{brokenFile}, valid, []string{"kit_entries.repo=malformed"}},
		{"fallback/selected but no valid kit", kitisolation.Manifest(brokenKit) + isolationFallback("./kits/outside.sh"), []kitisolation.File{brokenFile}, []string{}, []string{"kit_entries.repo=malformed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newIsolationPrepareFixture(t, private, kitisolation.Files(tc.manifest, kitisolation.Script, tc.extra...), nil)
			got := f.snapshot("prepare_verification", prepare)
			if subjects := isolationSubjects(got); !slices.Equal(subjects, tc.subjects) {
				t.Fatalf("frozen subjects = %v, want %v", subjects, tc.subjects)
			}
			summary := summaries(got)
			slices.Sort(summary)
			want := slices.Clone(tc.summary)
			slices.Sort(want)
			if !slices.Equal(summary, want) {
				t.Fatalf("receipt summary = %v, want %v", summary, want)
			}
			if strings.HasPrefix(tc.name, "schema/") {
				for _, kit := range got.Selections[0].Receipt.Kits {
					if kit.Eligibility != "invalid" || kit.Reasons[len(kit.Reasons)-1].Code != "invalid_manifest_or_context" {
						t.Fatalf("manifest problem left kit %+v", kit)
					}
				}
			}
		})
	}

	t.Run("unavailable", func(t *testing.T) {
		// A link that GitHub does not deliver stops the whole repository. It
		// blames no kit, and no valid kit runs on a partial read.
		for _, shape := range kitisolation.Shapes() {
			if shape.Name != "field" && shape.Name != "escape" && shape.Name != "gitlink" {
				continue
			}
			files := shape.Commit(kitisolation.Script)
			if got := newIsolationPrepareFixture(t, private, files, nil).snapshot("prepare_verification", prepare); !slices.Equal(isolationSubjects(got), valid) {
				t.Fatalf("%s: control froze %v", shape.Name, isolationSubjects(got))
			}
			lost := kitisolation.File{Mode: "120000", Body: "check.sh"}.OID()
			got := newIsolationPrepareRepo(t, private, &kitForgeRepo{files: files, lostBlob: lost}, nil).snapshot("prepare_verification", prepare)
			receipt := got.Selections[0].Receipt
			if len(isolationSubjects(got)) != 0 || len(receipt.Kits) != 0 || !slices.Equal(summaries(got), []string{"manifest=unavailable", "discovery.repo=unavailable"}) {
				t.Fatalf("%s: a failed read froze %v with receipt %+v", shape.Name, isolationSubjects(got), receipt)
			}
		}
	})

	t.Run("duplicates/two repositories", func(t *testing.T) {
		for _, tc := range []struct {
			name, id string
			code     int
		}{{"same ID", kitisolation.GoodA, http.StatusBadRequest}, {"separate IDs", "third", http.StatusOK}} {
			manifest := kitisolation.Manifest(kitisolation.Kit(tc.id, "kits/"+kitisolation.GoodA), "  - {}\n")
			f := newIsolationPrepareFixture(t, private, kitisolation.Files(kitisolation.Manifest(kitA, "  - {}\n", kitB), kitisolation.Script), &kitForgeRepo{head: fixtureSHA("isolation-other"), files: kitisolation.Files(manifest, kitisolation.Script)})
			w := f.call("prepare_verification", workorder.VerificationPrepareRequest{RequestKey: "two", AdditionalRevisions: []workorder.VerificationScopeRevision{{Repository: "other", SHA: f.other}}})
			if w.Code != tc.code {
				t.Fatalf("%s: %d %s, want %d", tc.name, w.Code, w.Body, tc.code)
			}
			if tc.code != http.StatusOK {
				continue
			}
			var got store.VerificationSnapshot
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || len(isolationSubjects(got)) != 3 || !slices.Equal(summaries(got), []string{"kit_entries.other=malformed", "kit_entries.repo=malformed"}) {
				t.Fatalf("%s: subjects %v receipt %+v %v", tc.name, isolationSubjects(got), got.Selections[0].Receipt.Diagnostics, err)
			}
		}
	})

	t.Run("replay", func(t *testing.T) {
		f := newIsolationPrepareFixture(t, private, kitisolation.Files(kitisolation.Manifest(kitA, brokenKit, kitB), kitisolation.Script, brokenFile), nil)
		first := f.snapshot("prepare_verification", prepare)
		again := f.snapshot("prepare_verification", prepare)
		read := f.snapshot("get_verification_context", workorder.VerificationContextRequest{ContextID: first.Contexts[0].ID})
		for name, got := range map[string]store.VerificationSnapshot{"first": first, "again": again, "read": read} {
			if !slices.Equal(summaries(got), []string{"kit_entries.repo=malformed"}) || !slices.Equal(isolationSubjects(got), valid) || got.Contexts[0].ID != first.Contexts[0].ID {
				t.Fatalf("%s: persisted summary %v subjects %v", name, summaries(got), isolationSubjects(got))
			}
			// A strict reader of the receipt knows every field.
			decoder := json.NewDecoder(bytes.NewReader(core.JSONPayload(got.Selections[0].Receipt)))
			decoder.DisallowUnknownFields()
			var receipt struct {
				SchemaVersion    int                       `json:"schema_version"`
				ManifestRevision string                    `json:"manifest_revision"`
				SourceRevision   string                    `json:"source_revision"`
				ContextPins      []verification.Pin        `json:"context_pins"`
				Stage            string                    `json:"stage"`
				Kits             []verification.KitReceipt `json:"kits"`
				Diagnostics      []verification.Diagnostic `json:"diagnostics"`
			}
			if err := decoder.Decode(&receipt); err != nil {
				t.Fatalf("%s: receipt has a new field: %v", name, err)
			}
		}
	})
}

func isolationFallback(entrypoint string) string {
	return "fallback:\n  description: Runs the fallback check.\n  argv: [" + entrypoint + "]\n  cwd: .\n  timeout_seconds: 60\n"
}

// TestVerificationEvidenceBindingRefusals: an authenticated claim holder's
// evidence that differs from its context or attempt, names an unknown run, or
// supplies another submitted_by gets the coded refusal over MCP and REST, with
// no value echoed; a foreign context keeps the generic refusal
// (component-verification-service invariants 7, 9, 27, 29;
// req-verification-evidence AC-1.3; req-verification-kits AC-7.2, AC-8.3).
func TestVerificationEvidenceBindingRefusals(t *testing.T) {
	const sentinel = "binding-sentinel-41c9"
	f := newNoEligibleKitFixture(t)
	contextID := f.context("binding", "no_manifest", []verification.KitReceipt{}, []verification.Diagnostic{})
	subject := f.register(contextID, "plan-check")
	coverage := f.coverage(subject)
	if _, err, _ := f.call("start_verification_attempt", f.start(contextID, "binding-1", subject, coverage), false); err != nil {
		t.Fatal(err)
	}
	snapshot, err := f.s.Store.(store.VerificationStore).ReadVerification(f.ctx, f.access(), contextID)
	if err != nil {
		t.Fatal(err)
	}
	run, vc := snapshot.Attempts[0].ID, snapshot.Contexts[0]
	at := time.Now().UTC().Format(time.RFC3339Nano)
	envelope := func(mutate func(*core.VerificationEvidence)) map[string]any {
		e := core.VerificationEvidence{ID: "observation", Type: "state_observation", SchemaVersion: 1, SubmissionKey: "binding", CapturedAt: at, ReceivedAt: at, SubmittedBy: "user:fixture", CapturedBy: core.VerificationCaptureActor{Identity: "fixture", Kind: "tool", Version: "1", Attribution: "self_reported"}, WorkspaceID: "demo", TaskID: f.order.TaskID, WorkOrderID: f.id, WorkOrderAttemptID: f.order.AttemptID, ContextID: contextID, RunID: run, Subject: subject, Revisions: vc.Revisions, GoverningPins: vc.GoverningPins, SafeInputs: map[string]json.RawMessage{}, Environment: core.VerificationEnvironment{Target: "fixture", OS: "unknown", Architecture: "unknown", Runtime: "unknown", Deployment: "unknown"}, Payload: core.JSONPayload(core.StateObservationPayload{Target: "fixture", Method: "read", CapturedAt: at, Value: core.JSONPayload("observed")})}
		mutate(&e)
		args := map[string]any{}
		if err := json.Unmarshal(core.JSONPayload(workorder.VerificationEvidenceRequest{ContextID: contextID, RunID: run, SubmissionKey: "binding", Evidence: []json.RawMessage{core.JSONPayload(e)}}), &args); err != nil {
			t.Fatal(err)
		}
		return args
	}
	hidden := func(name string, input map[string]any, values ...string) {
		t.Helper()
		_, err, response := f.call("submit_verification_evidence", input, true)
		for _, value := range append(values, sentinel) {
			if strings.Contains(err.Error(), value) || strings.Contains(response.Body.String(), value) {
				t.Fatalf("%s refusal disclosed %q: %v %s", name, value, err, response.Body)
			}
		}
	}
	cases := []struct {
		name, code, field string
		input             map[string]any
	}{
		{"workspace", store.VerificationCodeEvidenceBindingMismatch, "evidence[0].workspace_id", envelope(func(e *core.VerificationEvidence) { e.WorkspaceID = sentinel })},
		{"run is the work-order attempt", store.VerificationCodeEvidenceBindingMismatch, "evidence[0].run_id", envelope(func(e *core.VerificationEvidence) { e.RunID = f.order.AttemptID })},
		{"governing pins", store.VerificationCodeEvidenceBindingMismatch, "evidence[0].governing_pins", envelope(func(e *core.VerificationEvidence) {
			e.GoverningPins = []core.VerificationPin{{Kind: "requirement", DocumentID: sentinel, Version: 1}}
		})},
		{"submitted by", store.VerificationCodeEvidenceBindingMismatch, "evidence[0].submitted_by", envelope(func(e *core.VerificationEvidence) { e.SubmittedBy = "user:" + sentinel })},
		{"request run is the work-order attempt", store.VerificationCodeEvidenceRunUnknown, "run_id", func() map[string]any {
			args := envelope(func(e *core.VerificationEvidence) { e.RunID = f.order.AttemptID })
			args["run_id"] = f.order.AttemptID
			return args
		}()},
	}
	for _, tc := range cases {
		f.refused("submit_verification_evidence", tc.input, tc.code, tc.field, http.StatusConflict)
		hidden(tc.name, tc.input, contextID, run, f.order.AttemptID, f.order.TaskID)
	}
	oversized := envelope(func(e *core.VerificationEvidence) {
		e.SubmittedBy = ""
		e.Environment.Target = strings.Repeat("x", core.MaxVerificationEvidenceBytes)
	})
	f.refused("submit_verification_evidence", oversized, store.VerificationCodeEvidenceTooLarge, "evidence[0]", http.StatusBadRequest)
	// The foreign context's evidence names the claim's own run, so only the
	// context differs; a supplied submitted_by there keeps the generic refusal.
	foreign := f.foreignContext()
	before, err := f.s.Store.ListEvents(f.ctx, f.order.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	args := envelope(func(e *core.VerificationEvidence) { e.SubmittedBy, e.ContextID = "user:"+sentinel, foreign })
	args["context_id"] = foreign
	_, err, response := f.call("submit_verification_evidence", args, true)
	var refusal *store.VerificationRefusal
	if !errors.Is(err, store.ErrVerificationAccess) || errors.As(err, &refusal) || strings.Contains(err.Error(), "submitted_by") {
		t.Fatalf("foreign submitted_by MCP: %v", err)
	}
	if response.Code != http.StatusNotFound || strings.TrimSpace(response.Body.String()) != "verification access refused" {
		t.Fatalf("foreign submitted_by REST: %d %s", response.Code, response.Body)
	}
	if after, err := f.s.Store.ListEvents(f.ctx, f.order.TaskID); err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal("foreign submitted_by refusal wrote events")
	}
	// The exact envelope is accepted.
	if _, err, _ := f.call("submit_verification_evidence", envelope(func(*core.VerificationEvidence) {}), false); err != nil {
		t.Fatalf("exact envelope: %v", err)
	}
}

// companionVerifyFixture is one Companion connection's live verify claim over
// /mcp, with the served fixture requirement pinned.
type companionVerifyFixture struct {
	h       *forumHarness
	id      string
	token   string
	order   core.WorkOrder
	session string
	secret  string
}

func newCompanionVerifyFixture(t *testing.T, stages string) *companionVerifyFixture {
	t.Helper()
	h := newMCPForumHarness(t)
	record, token := h.createCompanion(h.operator(), "alpha", `{"name":"Verifier","capabilities":["claim_work"],"allowed_stages":`+stages+`}`)
	order := h.queuedOrder(core.StageVerify, "")
	owner := h.users[core.WorkspaceRoleOperator]
	claimed, err := storetest.For(h.st).ClaimWorkOrder(store.WithWorkspace(h.system, "alpha"), order.ID, core.WorkOrderClaim{
		Requirements: verificationHTTPRequirements(), ClaimantID: core.TaskRunClaimantID(owner), OwnerUserID: owner, CompanionID: record["id"].(string),
		SessionID: "verify-session", ClientToken: "verify-token", Lease: time.Hour, ExecutionTimeout: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	return &companionVerifyFixture{h: h, id: record["id"].(string), token: token, order: claimed, session: "verify-session", secret: "verify-token"}
}

// args is input with the claim fields of the fixture's own claim.
func (f *companionVerifyFixture) args(input any) map[string]any {
	f.h.t.Helper()
	args := map[string]any{}
	if err := json.Unmarshal(core.JSONPayload(input), &args); err != nil {
		f.h.t.Fatal(err)
	}
	args["workspace_id"], args["work_order_id"], args["session_id"], args["client_token"] = "alpha", f.order.ID, f.session, f.secret
	return args
}

// ok calls a verification tool as the Companion and decodes its result.
func (f *companionVerifyFixture) ok(name string, input any, out any) {
	f.h.t.Helper()
	answer := f.h.mcpCall(f.token, name, f.args(input))
	if answer.status != http.StatusOK || answer.isError || answer.rpcError != nil {
		f.h.t.Fatalf("%s: status=%d isError=%v text=%q", name, answer.status, answer.isError, answer.text)
	}
	if out != nil {
		if err := json.Unmarshal([]byte(answer.text), out); err != nil {
			f.h.t.Fatalf("%s result %q: %v", name, answer.text, err)
		}
	}
}

// companionActorID is the recorded actor of the fixture's connection.
func (f *companionVerifyFixture) companionActorID() string {
	return core.CompanionActor(f.id, f.h.users[core.WorkspaceRoleOperator], "").ID
}

// A Companion connection with a live verify claim runs every verification
// tool as itself, through submission, and its acts are recorded as the
// connection. After the submission its claim reads nothing, and a person
// never uses its claim.
//
// case: req-companion-connections REQ-6
func TestVerificationCompanionClaimRunsEveryTool(t *testing.T) {
	f := newCompanionVerifyFixture(t, `["verify"]`)
	h := f.h
	var schemas map[string]any
	f.ok("get_evidence_schemas", map[string]any{}, &schemas)
	if len(schemas) == 0 {
		t.Fatal("get_evidence_schemas returned no schema")
	}
	// The schema list needs the claim too.
	h.mcpRefused(f.token, "get_evidence_schemas", map[string]any{"workspace_id": "alpha"}, "verification access refused")

	var prepared store.VerificationSnapshot
	f.ok("prepare_verification", workorder.VerificationPrepareRequest{RequestKey: "companion"}, &prepared)
	vc := prepared.Contexts[0]
	if vc.CreatedBy != f.companionActorID() {
		t.Fatalf("context created by %q, want %q", vc.CreatedBy, f.companionActorID())
	}
	contract := verification.Exercise{ID: "mutate", Kind: "script", Argv: []string{"fixture"}, TimeoutSeconds: 30, RequiredAssertions: []verification.Assertion{}, RetryPolicy: "reconciliation_required", Operations: []verification.Operation{{ID: "step", TargetBinding: "fixture"}}}
	var registered store.VerificationReceipt
	f.ok("register_verification_obligation", workorder.VerificationObligationRequest{ContextID: vc.ID, ObligationID: "mutate", Description: "Fixture action", Sources: []workorder.VerificationSource{{DocumentID: "req-fixture", Version: 1, SectionID: "REQ-1"}}, Contract: contract}, &registered)
	subject := core.VerificationSubject{Kind: "ordinary", ObligationID: "mutate", ContractDigest: registered.Digest}
	coverage := store.VerificationCoverage{ObligationIDs: []string{"mutate"}, Justification: "Fixture source is covered", Sources: []store.VerificationCoverageSource{{Source: store.VerificationCoverageReference{DocumentID: "req-fixture", Version: 1, SectionID: "REQ-1"}, Disposition: "covered", Explanation: "Declared fixture action", Subjects: []core.VerificationSubject{subject}}}}
	environment := core.VerificationEnvironment{Target: "fixture", OS: "unknown", Architecture: "unknown", Runtime: "unknown", Deployment: "unknown"}
	var started store.VerificationReceipt
	f.ok("start_verification_attempt", workorder.VerificationStartRequest{EffectiveActions: []core.VerificationPermission{}, ContextID: vc.ID, StartKey: "companion-run", Subject: subject, Environment: environment, EffectivePermissions: []verification.Permission{}, SafeInputs: map[string]json.RawMessage{}, Coverage: coverage}, &started)
	run := started.ID
	var op store.VerificationReceipt
	f.ok("prepare_verification_operation", workorder.VerificationOperationRequest{ContextID: vc.ID, RunID: run, Action: "prepare", Key: "logical-action", StepID: "step", Target: "fixture", InputDigest: fmt.Sprintf("%x", sha256.Sum256([]byte("{}")))}, &op)
	var dispatched store.VerificationReceipt
	f.ok("prepare_verification_operation", workorder.VerificationOperationRequest{ContextID: vc.ID, RunID: run, Action: "dispatching", OperationID: op.ID, Source: "runner", CapturedAt: time.Now().UTC()}, &dispatched)
	if !dispatched.DispatchAuthorized {
		t.Fatal("the Companion's dispatch was not authorized")
	}
	index := 0
	f.ok("upload_verification_artifact", workorder.VerificationArtifactRequest{ContextID: vc.ID, RunID: run, UploadID: "companion-upload", Index: &index, Content: []byte("observed")}, nil)
	at := time.Now().UTC().Format(time.RFC3339Nano)
	evidence := core.VerificationEvidence{ID: "observation", Type: "state_observation", SchemaVersion: 1, SubmissionKey: "companion", CapturedAt: at, ReceivedAt: at, CapturedBy: core.VerificationCaptureActor{Identity: "fixture", Kind: "tool", Version: "1", Attribution: "self_reported"}, WorkspaceID: "alpha", TaskID: f.order.TaskID, WorkOrderID: f.order.ID, WorkOrderAttemptID: f.order.AttemptID, ContextID: vc.ID, RunID: run, Subject: subject, Revisions: vc.Revisions, GoverningPins: vc.GoverningPins, SafeInputs: map[string]json.RawMessage{}, Environment: environment, Payload: core.JSONPayload(core.StateObservationPayload{Target: "fixture", Method: "read", CapturedAt: at, Value: core.JSONPayload("observed")})}
	f.ok("submit_verification_evidence", workorder.VerificationEvidenceRequest{ContextID: vc.ID, RunID: run, SubmissionKey: "companion", Evidence: []json.RawMessage{core.JSONPayload(evidence)}}, nil)
	f.ok("report_verification_outcome", workorder.VerificationOutcomeRequest{ContextID: vc.ID, RunID: run, State: "failed", Explanation: "Provider acknowledgement lost"}, nil)
	f.ok("reconcile_verification_operation", workorder.VerificationReconcileRequest{ContextID: vc.ID, OperationID: op.ID, Outcome: "applied", Source: "provider inspection", CapturedAt: time.Now().UTC()}, nil)
	var read store.VerificationSnapshot
	f.ok("get_verification_context", workorder.VerificationContextRequest{ContextID: vc.ID}, &read)
	if len(read.Evidence) != 1 || read.Evidence[0].Envelope.SubmittedBy != f.companionActorID() {
		t.Fatalf("evidence = %+v, want one item submitted by %q", read.Evidence, f.companionActorID())
	}
	var record store.VerificationEvidenceRecord
	f.ok("read_verification_evidence", workorder.VerificationReadRequest{ContextID: vc.ID, EvidenceID: "observation"}, &record)
	if record.Envelope.SubmittedBy != f.companionActorID() {
		t.Fatalf("read evidence submitted by %q", record.Envelope.SubmittedBy)
	}
	f.ok("get_verification_publication", workorder.VerificationContextRequest{ContextID: vc.ID}, nil)

	// A person, the owner included, never uses the connection's claim, even
	// with its session and client token.
	owner := h.users[core.WorkspaceRoleOperator]
	request := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	request = request.WithContext(withCredentialActor(request.Context(), core.AuthenticatedCredential{ID: "owner-pat", OwnerUserID: owner, Kind: core.CredentialUser, Scope: core.CredentialScopeUser}))
	if _, err := h.server.callMCPTool(request, "get_verification_context", f.args(workorder.VerificationContextRequest{ContextID: vc.ID})); !errors.Is(err, store.ErrVerificationAccess) {
		t.Fatalf("owner on a Companion's verify claim = %v", err)
	}

	// The submission seals a context with no kit as the connection, and the
	// task moves on to review.
	sealCtx := store.WithActor(store.WithWorkspace(t.Context(), "alpha"), store.Actor{ID: f.companionActorID(), Role: core.ActorCompanion, CompanionID: f.id, OwnerUserID: owner})
	access := store.VerificationAccess{TaskID: f.order.TaskID, WorkOrderID: f.order.ID, WorkOrderAttemptID: f.order.AttemptID, ClientToken: f.secret, Claim: core.WorkOrderClaimIdentity{ClaimantID: f.order.ClaimantID, SessionID: f.session}}
	empty := store.VerificationContext{Revisions: vc.Revisions, GoverningPins: vc.GoverningPins, Discovery: []json.RawMessage{core.JSONPayload(map[string]any{"repository": "app", "revision": f.order.HeadSHA, "state": "no_manifest"})}}
	pins := []verification.Pin{}
	for _, pin := range vc.GoverningPins {
		pins = append(pins, verification.Pin{Kind: pin.Kind, DocumentID: pin.DocumentID, Version: pin.Version})
	}
	created, err := h.st.ApplyVerification(sealCtx, store.VerificationCommand{Kind: store.VerificationCreateContext, Key: "companion-empty", Access: access, Context: &empty,
		Selection: &store.VerificationSelection{Receipt: verification.SelectionReceipt{SchemaVersion: 1, Stage: "verify", ContextPins: pins, Kits: []verification.KitReceipt{}}, Subjects: []store.VerificationSubjectContract{}}})
	if err != nil {
		t.Fatal(err)
	}
	notApplicable := store.VerificationCoverage{ObligationIDs: []string{}, Justification: "No executable check applies", Sources: []store.VerificationCoverageSource{{Source: store.VerificationCoverageReference{DocumentID: "req-fixture", Version: 1, SectionID: "REQ-1"}, Disposition: "not_applicable", Explanation: "No executable check applies to this fixture", Subjects: []core.VerificationSubject{}}}}
	f.ok("submit_verification", workorder.VerificationSubmitRequest{ContextID: created.ID, Outcome: "succeeded", Coverage: notApplicable}, nil)
	if task := h.task(f.order.TaskID); task.NextStage != core.StageReview {
		t.Fatalf("task after the Companion's submission = %s", task.NextStage)
	}
	// Every verification act, the seal included, is recorded as the
	// connection and never as its owner.
	sealed := false
	events, err := h.st.ListEvents(store.WithWorkspace(h.system, "alpha"), f.order.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if !strings.HasPrefix(event.Kind, "verification.") {
			continue
		}
		sealed = sealed || event.Kind == "verification.context.seal"
		if event.ActorID != f.companionActorID() || event.ActorRole != core.ActorCompanion {
			t.Fatalf("%s recorded as %s %s", event.Kind, event.ActorRole, event.ActorID)
		}
	}
	if !sealed {
		t.Fatal("no seal event was recorded")
	}
	// A submitted claim is no longer live: a repeat submission and a read
	// are refused, and the person retry path stays closed to the connection.
	for _, name := range []string{"submit_verification", "get_verification_context", "get_evidence_schemas"} {
		h.mcpRefused(f.token, name, f.args(workorder.VerificationSubmitRequest{ContextID: created.ID, Outcome: "succeeded", Coverage: notApplicable}), "verification access refused")
	}
}

// A Companion connection's verification call is refused with the one access
// answer, and changes nothing, whenever the claim it names is not its own
// live claim at a stage it may verify or review.
//
// case: req-companion-connections AC-2.3
func TestVerificationCompanionClaimRefusals(t *testing.T) {
	f := newCompanionVerifyFixture(t, `["verify","implement"]`)
	h := f.h
	refused := func(label, token string, args map[string]any) {
		t.Helper()
		before := h.order(f.order.ID)
		answer := h.mcpCall(token, "prepare_verification", args)
		if answer.status != http.StatusOK || !answer.isError || (answer.text != "verification access refused" && answer.text != errMCPCompanionToolRefused.Error()) {
			t.Fatalf("%s: status=%d isError=%v text=%q", label, answer.status, answer.isError, answer.text)
		}
		if after := h.order(f.order.ID); after.State != before.State || after.LeaseExpiresAt != before.LeaseExpiresAt || after.SessionID != before.SessionID {
			t.Fatalf("%s changed the order", label)
		}
		snapshots, err := h.st.ListEvents(store.WithWorkspace(h.system, "alpha"), f.order.TaskID)
		if err != nil {
			t.Fatal(err)
		}
		for _, event := range snapshots {
			if strings.HasPrefix(event.Kind, "verification.") {
				t.Fatalf("%s recorded %s", label, event.Kind)
			}
		}
	}
	with := func(change func(map[string]any)) map[string]any {
		args := f.args(workorder.VerificationPrepareRequest{RequestKey: "refused"})
		change(args)
		return args
	}
	refused("wrong client token", f.token, with(func(a map[string]any) { a["client_token"] = "guess" }))
	refused("no client token", f.token, with(func(a map[string]any) { delete(a, "client_token") }))
	refused("wrong session", f.token, with(func(a map[string]any) { a["session_id"] = "other" }))
	refused("missing order", f.token, with(func(a map[string]any) { a["work_order_id"] = "missing" }))
	// A second connection of the same owner never uses the first one's claim.
	_, sibling := h.createCompanion(h.operator(), "alpha", `{"name":"Sibling","capabilities":["claim_work"],"allowed_stages":["verify"]}`)
	refused("sibling connection", sibling, with(func(map[string]any) {}))
	// A person's own verify claim is never a Companion's.
	person := h.queuedOrder(core.StageVerify, "")
	owner := h.users[core.WorkspaceRoleOperator]
	if _, err := storetest.For(h.st).ClaimWorkOrder(store.WithWorkspace(h.system, "alpha"), person.ID, core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID(owner), OwnerUserID: owner, SessionID: "person-session", ClientToken: "person-token", Lease: time.Hour, ExecutionTimeout: time.Hour}); err != nil {
		t.Fatal(err)
	}
	refused("person claim", f.token, map[string]any{"workspace_id": "alpha", "work_order_id": person.ID, "session_id": "person-session", "client_token": "person-token", "request_key": "person"})
	// A foreign workspace is refused before any lookup.
	h.mcpRefused(f.token, "prepare_verification", with(func(a map[string]any) { a["workspace_id"] = "beta" }), "workspace_not_found")
	// An implement claim runs no verification tool.
	implement := h.queuedOrder(core.StageImplement, "")
	h.mcpOK(f.token, "claim_work_order", map[string]any{"workspace_id": "alpha", "work_order_id": implement.ID, "session_id": "implement-session", "client_token": "implement-token", "agent": "v", "model": "v"})
	for _, name := range verificationTools {
		h.mcpRefused(f.token, name, map[string]any{"workspace_id": "alpha", "work_order_id": implement.ID, "session_id": "implement-session", "client_token": "implement-token", "context_id": "x"}, "verification access refused")
	}
	// Removing the verify stage, then claim_work, closes the tools at once.
	h.want(http.StatusOK, h.operator(), http.MethodPatch, "/v1/workspaces/alpha/companions/"+f.id, `{"allowed_stages":["implement"]}`)
	refused("stage removed", f.token, with(func(map[string]any) {}))
	h.want(http.StatusOK, h.operator(), http.MethodPatch, "/v1/workspaces/alpha/companions/"+f.id, `{"allowed_stages":["verify"],"capabilities":["forum_participate"]}`)
	refused("capability removed", f.token, with(func(map[string]any) {}))
	h.want(http.StatusOK, h.operator(), http.MethodPatch, "/v1/workspaces/alpha/companions/"+f.id, `{"capabilities":["claim_work"]}`)
	f.ok("prepare_verification", workorder.VerificationPrepareRequest{RequestKey: "restored"}, nil)
	// A lease that ran out ends the claim.
	expired := h.order(f.order.ID)
	expired.LeaseExpiresAt = time.Now().Add(-time.Minute)
	if err := storetest.For(h.st).UpdateWorkOrder(store.WithWorkspace(h.system, "alpha"), expired); err != nil {
		t.Fatal(err)
	}
	if answer := h.mcpCall(f.token, "get_verification_context", f.args(map[string]any{"context_id": "x"})); !answer.isError || answer.text != "verification access refused" {
		t.Fatalf("expired lease: %q", answer.text)
	}
	// Revoking the connection refuses its token.
	h.want(http.StatusOK, h.operator(), http.MethodPost, "/v1/workspaces/alpha/companions/"+f.id+"/revoke", "")
	if answer := h.mcpCall(f.token, "prepare_verification", with(func(map[string]any) {})); answer.status != http.StatusUnauthorized {
		t.Fatalf("revoked token = %d", answer.status)
	}
}

// A Companion connection's review claim reads only the sealed evidence of
// its own task, and runs no verification act.
//
// case: req-companion-connections REQ-6
func TestVerificationCompanionReviewReadsSealedEvidence(t *testing.T) {
	f := newCompanionVerifyFixture(t, `["verify"]`)
	h := f.h
	owner := h.users[core.WorkspaceRoleOperator]
	var unsealed store.VerificationSnapshot
	f.ok("prepare_verification", workorder.VerificationPrepareRequest{RequestKey: "unsealed"}, &unsealed)
	companionCtx := store.WithActor(store.WithWorkspace(t.Context(), "alpha"), store.Actor{ID: f.companionActorID(), Role: core.ActorCompanion, CompanionID: f.id, OwnerUserID: owner})
	access := store.VerificationAccess{TaskID: f.order.TaskID, WorkOrderID: f.order.ID, WorkOrderAttemptID: f.order.AttemptID, ClientToken: f.secret, Claim: core.WorkOrderClaimIdentity{ClaimantID: f.order.ClaimantID, SessionID: f.session}}
	sealed := storetest.SealEmptyVerificationFixture(t, companionCtx, h.st, access, unsealed.Contexts[0], "REQ-1")

	reviewRecord, reviewer := h.createCompanion(h.operator(), "alpha", `{"name":"Reviewer","capabilities":["claim_work"],"allowed_stages":["review"]}`)
	job := core.Job{ID: f.order.TaskID + "-review-1", TaskID: f.order.TaskID, Stage: core.StageReview, State: core.JobPending}
	review := core.WorkOrder{ID: job.ID, JobID: job.ID, TaskID: f.order.TaskID, Stage: core.StageReview, ReviewRound: 1, ReviewSeat: 1, HeadSHA: f.order.HeadSHA, State: core.WorkOrderQueued, CreatedAt: time.Now().UTC()}
	alpha := store.WithWorkspace(h.system, "alpha")
	if err := storetest.CreateReviewRound(alpha, h.st, f.order.TaskID, []core.Job{job}, []core.WorkOrder{review}); err != nil {
		t.Fatal(err)
	}
	if _, err := storetest.ClaimWorkOrder(alpha, h.st, review.ID, core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID(owner), OwnerUserID: owner, CompanionID: reviewRecord["id"].(string), SessionID: "review-session", ClientToken: "review-token", Lease: time.Hour, ExecutionTimeout: time.Hour}); err != nil {
		t.Fatal(err)
	}
	claim := func(fields map[string]any) map[string]any {
		fields["workspace_id"], fields["work_order_id"], fields["session_id"], fields["client_token"] = "alpha", review.ID, "review-session", "review-token"
		return fields
	}
	for _, name := range []string{"get_verification_context", "get_verification_publication"} {
		h.mcpOK(reviewer, name, claim(map[string]any{"context_id": sealed.ID}))
		h.mcpRefused(reviewer, name, claim(map[string]any{"context_id": unsealed.Contexts[0].ID}), "verification access refused")
	}
	h.mcpOK(reviewer, "get_evidence_schemas", claim(map[string]any{}))
	for _, name := range verificationTools {
		if workorder.CompanionVerificationStageAllows(name, core.StageReview) {
			continue
		}
		h.mcpRefused(reviewer, name, claim(map[string]any{"context_id": sealed.ID, "request_key": "review"}), "verification access refused")
	}
	// A review claim's stage grant is checked on every call.
	h.want(http.StatusOK, h.operator(), http.MethodPatch, "/v1/workspaces/alpha/companions/"+reviewRecord["id"].(string), `{"allowed_stages":["verify"]}`)
	h.mcpRefused(reviewer, "get_verification_context", claim(map[string]any{"context_id": sealed.ID}), "verification access refused")
}

// The stage rule of a Companion connection's verification tools: reads need
// a verify or review claim, and every other tool needs a verify claim.
func TestCompanionVerificationStageAllows(t *testing.T) {
	reads := map[string]bool{"get_verification_context": true, "get_verification_publication": true, "read_verification_evidence": true, "get_evidence_schemas": true}
	for _, name := range verificationTools {
		for _, stage := range []core.Stage{core.StageSpec, core.StageImplement, core.StageVerify, core.StageReview, core.StageRisk} {
			want := stage == core.StageVerify || (stage == core.StageReview && reads[name])
			if got := workorder.CompanionVerificationStageAllows(name, stage); got != want {
				t.Errorf("%s at %s = %v, want %v", name, stage, got, want)
			}
		}
	}
	if workorder.CompanionVerificationStageAllows("propose_verification_kit", core.StageVerify) {
		t.Error("a tool outside the verification set was allowed")
	}
}

// TestVerificationPermissionRoutesRemoved pins DEC-175(2): the permission
// routes and their tool are gone, and the start schema names no grant. The
// generic claim-bound operation route still answers its own way: a request
// without a personal bearer token gets the authentication refusal, and one
// with a bearer gets the unknown-operation 404 (component-http-api;
// component-mcp-protocol).
func TestVerificationPermissionRoutesRemoved(t *testing.T) {
	st := store.NewVolatileBackend()
	t.Cleanup(st.Close)
	system := store.WithActor(t.Context(), store.SystemActor())
	if _, err := st.BootstrapWorkspaceConfig(store.WithWorkspace(system, "demo"), &config.Config{Workspace: "demo", Repos: []config.Repo{{Name: "repo", URL: "https://example.test/repo", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	const ownerPAT = "verification-permissions-owner-token"
	if _, err := st.BootstrapIdentity(system, config.FirstOperatorIdentity{OrganizationName: "Verification", Email: "owner@example.test", DisplayName: "Owner"}, ownerPAT); err != nil {
		t.Fatal(err)
	}
	s := NewServer(st)
	s.Workspace = "demo"
	handler := s.Handler()
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		for _, bearer := range []string{"", ownerPAT} {
			request := httptest.NewRequest(method, "/v1/work-orders/order-1/verification/permissions?workspace_id=demo", strings.NewReader(`{"context_id":"ctx","request_key":"grant","subject":{},"actions":[]}`))
			if bearer != "" {
				request.Header.Set("Authorization", "Bearer "+bearer)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			want := http.StatusUnauthorized
			if bearer != "" {
				want = http.StatusNotFound
			}
			if response.Code != want || strings.Contains(response.Body.String(), "<html") {
				t.Fatalf("%s permissions with bearer %t: %d %s, want %d", method, bearer != "", response.Code, response.Body, want)
			}
		}
	}
	for _, tool := range verificationMCPTools() {
		name := tool["name"].(string)
		if strings.Contains(name, "permission") || strings.Contains(name, "grant") {
			t.Fatalf("MCP still offers %s", name)
		}
		schema := tool["inputSchema"].(map[string]any)
		if _, ok := schema["properties"].(map[string]any)["grant_id"]; ok {
			t.Fatalf("%s schema declares grant_id", name)
		}
	}

	// An older runner that sends grant_id is refused by the closed schema
	// over MCP and REST alike, and the refusal writes nothing.
	s, ctx, id := verificationHTTPFixture(t)
	base := map[string]any{"workspace_id": "demo", "work_order_id": id, "session_id": "session", "client_token": "token", "request_key": "prepare"}
	request := httptest.NewRequest(http.MethodPost, "/mcp", nil).WithContext(ctx)
	prepared, err := s.callMCPTool(request, "prepare_verification", base)
	if err != nil {
		t.Fatal(err)
	}
	contextID := prepared.(store.VerificationSnapshot).Contexts[0].ID
	subject := core.VerificationSubject{Kind: "ordinary", ObligationID: "observe", ContractDigest: strings.Repeat("b", 64)}
	start := map[string]any{"workspace_id": "demo", "work_order_id": id, "session_id": "session", "client_token": "token", "context_id": contextID, "start_key": "older-runner", "grant_id": contextID + ":grant", "subject": subject, "effective_actions": []core.VerificationPermission{}, "effective_permissions": []any{}, "safe_inputs": map[string]any{}, "environment": core.VerificationEnvironment{Target: "fixture", OS: "unknown", Architecture: "unknown", Runtime: "unknown", Deployment: "unknown"}, "coverage": store.VerificationCoverage{ObligationIDs: []string{"observe"}, Justification: "Fixture coverage", Sources: []store.VerificationCoverageSource{{Source: store.VerificationCoverageReference{DocumentID: "req-fixture", Version: 1, SectionID: "REQ-1"}, Disposition: "covered", Explanation: "Current observation", Subjects: []core.VerificationSubject{subject}}}}}
	events, err := s.Store.ListEvents(ctx, "verification-http")
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.callMCPTool(request, "start_verification_attempt", start)
	var refusal *store.VerificationRefusal
	if !errors.As(err, &refusal) || refusal.Code != store.VerificationCodeRequestShape || refusal.Field != "grant_id" {
		t.Fatalf("MCP start with grant_id: %v", err)
	}
	response := verificationRESTCall(s, ctx, id, "start_verification_attempt", start)
	var body verificationRESTRefusal
	if response.Code != http.StatusBadRequest || json.Unmarshal(response.Body.Bytes(), &body) != nil || body.Code != store.VerificationCodeRequestShape || body.Error != body.Code || body.Field != "grant_id" {
		t.Fatalf("REST start with grant_id: %d %s", response.Code, response.Body)
	}
	after, err := s.Store.ListEvents(ctx, "verification-http")
	if err != nil || len(after) != len(events) {
		t.Fatal("refused start wrote events")
	}
	snapshot, err := s.Store.(store.VerificationStore).ReadVerification(ctx, store.VerificationAccess{TaskID: "verification-http", WorkOrderID: id, WorkOrderAttemptID: prepared.(store.VerificationSnapshot).Contexts[0].WorkOrderAttemptID, ClientToken: "token", Claim: core.WorkOrderClaimIdentity{ClaimantID: core.TaskRunClaimantID("fixture"), SessionID: "session"}}, contextID)
	if err != nil || len(snapshot.Attempts) != 0 {
		t.Fatalf("refused start wrote an attempt: %+v %v", snapshot.Attempts, err)
	}
}

// verificationRESTRefusal is a verification refusal's REST body: the shared
// refusal fields and the verification code, field, rule, and remedy
// (feature-refusal-next-step change 1).
type verificationRESTRefusal struct {
	Error     string            `json:"error"`
	Message   string            `json:"message"`
	Unchanged string            `json:"unchanged"`
	NextStep  *core.RefusalStep `json:"next_step"`
	Code      string            `json:"code"`
	Field     string            `json:"field"`
	Rule      string            `json:"rule"`
	Remedy    string            `json:"remedy"`
}

// decodeVerificationRESTRefusal reads a verification refusal's REST body and
// reports whether it carries refusal as the shared shape: error is the code,
// message is the rule, the remedy is the next step unchanged, and the code
// header matches.
func decodeVerificationRESTRefusal(response *httptest.ResponseRecorder, refusal *store.VerificationRefusal) (verificationRESTRefusal, bool) {
	var body verificationRESTRefusal
	if json.Unmarshal(response.Body.Bytes(), &body) != nil || refusal == nil {
		return body, false
	}
	// A remedy that names several actors gives its one applicable step;
	// any other remedy is the step (feature-refusal-next-step change 3).
	wantStep := refusal.Remedy
	if refusal.Step != nil {
		wantStep = refusal.Step.Text
	}
	ok := body.Error == refusal.Code && body.Code == refusal.Code && body.Message == refusal.Rule && body.Rule == refusal.Rule &&
		body.Remedy == refusal.Remedy && body.Unchanged == verificationRefusalUnchanged && body.NextStep != nil &&
		body.NextStep.Text == wantStep && response.Header().Get(refusalErrorCodeHeader) == refusal.Code
	return body, ok
}
