package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

type admissionPair struct {
	tool, suffix string
	capability   core.Capability
}

// admissionPairs maps each claim-bound delivery route to the agent tool that
// does the same work, with the permission that both ask for after they
// resolve the workspace. The submission template route has no tool, and
// TestFa2ddeTemplate covers it.
var admissionPairs = []admissionPair{
	{"submit_for_review", "submit-for-review", core.CapabilityClaimWork},
	{"submit_review_verdict", "verdict", core.CapabilityClaimWork},
	{"refresh_work_order_context", "context-refresh", core.CapabilityClaimWork},
	{"report_usage", "usage", core.CapabilityClaimWork},
	{"get_verification_context", "verification/get-verification-context", core.CapabilityViewWorkspace},
	{"get_evidence_schemas", "verification/get-evidence-schemas", core.CapabilityViewWorkspace},
	{"read_verification_evidence", "verification/read-verification-evidence", core.CapabilityViewWorkspace},
	{"get_verification_publication", "verification/get-verification-publication", core.CapabilityViewWorkspace},
	{"prepare_verification_operation", "verification/prepare-verification-operation", core.CapabilityClaimWork},
	{"reconcile_verification_operation", "verification/reconcile-verification-operation", core.CapabilityClaimWork},
	{"submit_verification", "verification/submit-verification", core.CapabilityClaimWork},
	{"prepare_verification", "verification/prepare-verification", core.CapabilityClaimWork},
	{"register_verification_obligation", "verification/register-verification-obligation", core.CapabilityClaimWork},
	{"start_verification_attempt", "verification/start-verification-attempt", core.CapabilityClaimWork},
	{"report_verification_outcome", "verification/report-verification-outcome", core.CapabilityClaimWork},
	{"submit_verification_evidence", "verification/submit-verification-evidence", core.CapabilityClaimWork},
	{"upload_verification_artifact", "verification/upload-verification-artifact", core.CapabilityClaimWork},
}

const (
	admissionOAuthToken     = "cv_oat_admission"
	admissionCompanionToken = store.CompanionTokenPrefix + "admission"
)

// admissionOwner verifies one live credential of each kind for one person.
type admissionOwner struct {
	store.OAuthStore
	store.InvitationSessionStore
	store.CompanionStore
	user, workspace string
}

func (o admissionOwner) credential(method core.CredentialMethod) core.AuthenticatedCredential {
	return core.AuthenticatedCredential{ID: "admission", OwnerUserID: o.user, Kind: core.CredentialUser, Scope: core.CredentialScopeUser, Method: method}
}

func (o admissionOwner) VerifyOAuthAccessToken(_ context.Context, value string) (core.AuthenticatedCredential, error) {
	if value != admissionOAuthToken {
		return core.AuthenticatedCredential{}, core.ErrInvalidCredential
	}
	return o.credential(core.CredentialMethodOAuthMCP), nil
}

func (o admissionOwner) ListOwnOAuthGrants(context.Context, string) ([]core.OAuthGrant, error) {
	return []core.OAuthGrant{{ID: "admission", UserID: o.user, Resource: oauthTestAudience}}, nil
}

func (o admissionOwner) VerifyDashboardSession(_ context.Context, value string) (core.AuthenticatedCredential, error) {
	if value != "admission-session" {
		return core.AuthenticatedCredential{}, core.ErrInvalidCredential
	}
	return o.credential(core.CredentialMethodSession), nil
}

func (o admissionOwner) VerifyCompanionToken(_ context.Context, value string) (store.CompanionConnection, error) {
	if value != admissionCompanionToken {
		return store.CompanionConnection{}, store.ErrCompanionUnauthorized
	}
	return store.CompanionConnection{ID: "admission", WorkspaceID: o.workspace, OwnerUserID: o.user, Capabilities: []core.Capability{core.CapabilityClaimWork}}, nil
}

// admissionDelivery is one claimed order at the stage that a tool works on,
// the tool's valid arguments, and a reader of everything the tool can change.
type admissionDelivery struct {
	handler         http.Handler
	members         *fa2ddeMemberships
	user, workspace string
	order           string
	args            map[string]any
	records         func() any
}

func newAdmissionDelivery(t *testing.T, tool string) *admissionDelivery {
	t.Helper()
	var server *Server
	f := &admissionDelivery{}
	if slices.Contains(verificationTools, tool) {
		v := newFa2ddeVerification(t)
		server, f.user, f.workspace, f.order = v.server, "fixture", "demo", v.order.ID
		f.args = v.claimed(t, admissionVerificationInput(t, v, tool))
		f.records = func() any {
			records := v.records(t)
			// The store lists runs and publications by their random ID.
			slices.SortFunc(records.Verification.Attempts, func(a, b store.VerificationAttempt) int { return strings.Compare(a.StartKey, b.StartKey) })
			slices.SortFunc(records.Verification.Publications, func(a, b store.VerificationPublication) int { return a.Generation - b.Generation })
			return records
		}
	} else {
		w := newWo49946cClaim(t, tool)
		server, f.user, f.workspace, f.order = w.server, w.person.OwnerUserID, "alpha", w.order
		f.args = w.args
		f.records = func() any { return w.records(t) }
	}
	f.members = &fa2ddeMemberships{membershipFixture: &membershipFixture{workspaces: []core.Workspace{{ID: f.workspace}, {ID: "beta"}},
		roles: map[string]map[string]core.WorkspaceRole{f.user: {f.workspace: core.WorkspaceRoleExecutor}}}}
	owner := admissionOwner{user: f.user, workspace: f.workspace}
	server.Workspaces, server.Memberships = f.members, f.members
	server.Credentials = staticCredentialVerifier{"admission-token": owner.credential("")}
	server.OAuth, server.InvitationSessions, server.CompanionStore = owner, owner, owner
	server.InvitationDelivery.PublicURL = oauthTestIssuer
	f.handler = server.Handler()
	return f
}

// admissionVerificationInput is a request of the tool that the seeded context
// accepts. Three tools first need the steps that come before them.
func admissionVerificationInput(t *testing.T, v *fa2ddeVerification, tool string) any {
	t.Helper()
	stored := v.snapshot(t, v.contextID)
	run, coverage, operation, at := stored.Attempts[0], stored.Contexts[0].Coverage, stored.Operations[0].ID, time.Now().UTC()
	dispatch := workorder.VerificationOperationRequest{ContextID: v.contextID, RunID: v.runID, Action: "dispatching", OperationID: operation, Source: "runner", CapturedAt: at}
	outcome := workorder.VerificationOutcomeRequest{ContextID: v.contextID, RunID: v.runID, State: "failed", Explanation: "The fixture stopped."}
	reconcile := workorder.VerificationReconcileRequest{ContextID: v.contextID, OperationID: operation, Outcome: "applied", Source: "provider read", CapturedAt: at}
	obligation := workorder.VerificationObligationRequest{ContextID: v.contextID, ObligationID: "second", Description: "Observe it again",
		Sources: []workorder.VerificationSource{{DocumentID: "req-fixture", Version: 1, SectionID: "REQ-1"}}, Contract: verification.Exercise{ID: "second", Kind: "script", Argv: []string{"fixture"}, TimeoutSeconds: 30, RequiredAssertions: []verification.Assertion{}, RetryPolicy: "reconciliation_required"}}
	switch tool {
	case "get_evidence_schemas":
		return map[string]any{}
	case "get_verification_context", "get_verification_publication":
		return map[string]any{"context_id": v.contextID}
	case "read_verification_evidence":
		return map[string]any{"context_id": v.contextID, "evidence_id": v.evidenceID}
	case "prepare_verification":
		return workorder.VerificationPrepareRequest{RequestKey: "again"}
	case "register_verification_obligation":
		return obligation
	case "start_verification_attempt":
		var second store.VerificationReceipt
		v.post(t, "register_verification_obligation", obligation, &second)
		subject := core.VerificationSubject{Kind: "ordinary", ObligationID: "second", ContractDigest: second.Digest}
		coverage := store.VerificationCoverage{ObligationIDs: []string{"observe", "second"}, Justification: "Both obligations", Sources: []store.VerificationCoverageSource{{
			Source: store.VerificationCoverageReference{DocumentID: "req-fixture", Version: 1, SectionID: "REQ-1"}, Disposition: "covered", Explanation: "Both cover it", Subjects: []core.VerificationSubject{run.Subject, subject}}}}
		return workorder.VerificationStartRequest{ContextID: v.contextID, StartKey: "second", Subject: subject, EffectiveActions: []core.VerificationPermission{}, EffectivePermissions: []verification.Permission{},
			SafeInputs: map[string]json.RawMessage{}, Environment: fa2ddeEnvironment(), Coverage: coverage}
	case "submit_verification_evidence":
		envelope := stored.Evidence[0].Envelope
		envelope.ID, envelope.SubmissionKey = "second-evidence", "second"
		return map[string]any{"context_id": v.contextID, "run_id": v.runID, "submission_key": "second", "evidence": []any{envelope}}
	case "upload_verification_artifact":
		// A finished upload stores an artifact, and a chunk alone shows nowhere.
		return workorder.VerificationArtifactRequest{ContextID: v.contextID, RunID: v.runID, UploadID: "staged",
			Finalize: &workorder.VerificationArtifactFinalize{Name: "staged.txt", ContentType: "text/plain", SizeBytes: int64(len(fa2ddeStaged)), SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(fa2ddeStaged)))}}
	case "prepare_verification_operation":
		return dispatch
	case "report_verification_outcome":
		return outcome
	case "reconcile_verification_operation":
		v.post(t, "prepare_verification_operation", dispatch, nil)
		v.post(t, "report_verification_outcome", outcome, nil)
		return reconcile
	case "submit_verification":
		v.post(t, "prepare_verification_operation", dispatch, nil)
		v.post(t, "report_verification_outcome", outcome, nil)
		v.post(t, "reconcile_verification_operation", reconcile, nil)
		return workorder.VerificationSubmitRequest{ContextID: v.contextID, Outcome: "feedback", Coverage: *coverage, Feedback: "The fixture stopped."}
	}
	t.Fatalf("no request for %s", tool)
	return nil
}

// admissionOutcome is what one surface answered and which permissions it asked.
// body is the REST body or the tool's structured refusal.
type admissionOutcome struct {
	status  int
	refused bool
	body    []byte
	text    string
	asked   []fa2ddeGrant
}

// rest sends the arguments to the route. The path names the order.
func (f *admissionDelivery) rest(method, suffix string, args map[string]any, credential func(*http.Request)) admissionOutcome {
	args = maps.Clone(args)
	delete(args, "work_order_id")
	path := "/v1/work-orders/" + f.order + "/" + suffix
	raw, _ := json.Marshal(args)
	if method == http.MethodGet {
		query := url.Values{}
		for name, value := range args {
			query.Set(name, fmt.Sprint(value))
		}
		path, raw = path+"?"+query.Encode(), nil
	}
	request := httptest.NewRequest(method, path, bytes.NewReader(raw))
	credential(request)
	response := httptest.NewRecorder()
	f.members.grants = nil
	f.handler.ServeHTTP(response, request)
	return admissionOutcome{status: response.Code, refused: response.Code != http.StatusOK, body: response.Body.Bytes(), text: response.Body.String(), asked: f.members.grants}
}

// tool calls the tool over the agent connection.
func (f *admissionDelivery) tool(t *testing.T, name string, args map[string]any) admissionOutcome {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
	requireOKHTTP(t, err)
	request := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(raw))
	admissionBearer(admissionOAuthToken)(request)
	response := httptest.NewRecorder()
	f.members.grants = nil
	f.handler.ServeHTTP(response, request)
	var envelope struct {
		Result *struct {
			Content           []struct{ Text string }
			StructuredContent json.RawMessage
			IsError           bool
		}
	}
	if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil || envelope.Result == nil || len(envelope.Result.Content) != 1 {
		t.Fatalf("%s over the agent connection: %d %s", name, response.Code, response.Body)
	}
	return admissionOutcome{status: response.Code, refused: envelope.Result.IsError, body: envelope.Result.StructuredContent, text: envelope.Result.Content[0].Text, asked: f.members.grants}
}

func admissionBearer(token string) func(*http.Request) {
	return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+token) }
}

// admissionReceipts states what the first accepted call of each receipt act
// permits. Only a new run may launch, and only the first dispatching step may
// dispatch.
var admissionReceipts = map[string]store.VerificationReceipt{
	"prepare_verification_operation":   {State: "dispatching", DispatchAuthorized: true},
	"reconcile_verification_operation": {State: "applied"},
	"submit_verification":              {State: "feedback"},
	"start_verification_attempt":       {State: "running", LaunchAuthorized: true},
	"report_verification_outcome":      {State: "failed"},
}

// admissionGenerated names the fields that hold an identifier which the server
// makes up for each claim, and every digest that covers such an identifier. A
// field that can also hold a fixed value stands with its whole path, so any
// other digest, such as that of an artifact's content, must be equal.
var admissionGenerated = map[string]bool{
	"ID": true, "attempt_id": true, "work_order_attempt_id": true, "WorkOrderAttemptID": true, "context_id": true, "ContextID": true,
	"run_id": true, "RunID": true, "observation_id": true, "delivery_id": true, "SourcePublicationID": true, "IdempotencyKey": true,
	"records.fa2dde-delivery events[context.refresh_observed].payload.id":         true,
	"records.fa2dde-delivery events[context.verdict_refresh_observed].payload.id": true,
	// An obligation's digest covers its context, and its subjects repeat it.
	"contract_digest": true,
	"register_verification_obligation answer.Digest":                  true,
	"records.Events[verification.obligation.register].payload.Digest": true,
	"records.Verification.Obligations[].Digest":                       true,
	"records.Verification.Attempts[].CoverageDigest":                  true,
	// An evidence digest covers its context, run and times.
	"submit_verification_evidence answer.Digest":                           true,
	"records.Events[verification.evidence.write, evidence].payload.Digest": true,
	"records.Verification.Evidence[].Digest":                               true,
	// A published summary names its context.
	"get_verification_publication answer[].BodyDigest":            true,
	"get_verification_publication answer[].Delivery.TargetDigest": true,
	"records.Verification.Publications[].BodyDigest":              true,
	"records.Verification.Publications[].Delivery.TargetDigest":   true,
}

var admissionIdentifier = regexp.MustCompile(`^(attempt-)?([0-9a-f]{32}|[0-9a-f]{64})$`)

// admissionComparison compares what one act answers and stores on two equal
// claims. Times and generated identifiers may differ, and one identifier of the
// route must always stand for the same one of the tool.
type admissionComparison struct {
	act             string
	toolOf, routeOf map[string]string
	differences     []string
}

func (c *admissionComparison) compare(path string, route, tool any) {
	switch left := route.(type) {
	case map[string]any:
		if right, ok := tool.(map[string]any); ok && slices.Equal(slices.Sorted(maps.Keys(left)), slices.Sorted(maps.Keys(right))) {
			for _, key := range slices.Sorted(maps.Keys(left)) {
				c.compare(path+"."+key, left[key], right[key])
			}
			return
		}
	case []any:
		if right, ok := tool.([]any); ok && len(left) == len(right) {
			for index := range left {
				// An event stands with its kind, and with whether it stores evidence.
				event, _ := left[index].(map[string]any)
				kind, _ := event["kind"].(string)
				payload, _ := event["payload"].(map[string]any)
				if evidence, _ := payload["EvidenceIDs"].([]any); len(evidence) != 0 {
					kind += ", evidence"
				}
				c.compare(path+"["+kind+"]", left[index], right[index])
			}
			return
		}
	case string:
		if right, ok := tool.(string); ok && (c.sameTime(left, right) || c.sameIdentifier(path, left, right)) {
			return
		}
	}
	if !reflect.DeepEqual(route, tool) {
		c.differences = append(c.differences, fmt.Sprintf("%s is %v by the route and %v by the tool", path, route, tool))
	}
}

// sameTime accepts two times that are both set.
func (c *admissionComparison) sameTime(route, tool string) bool {
	left, leftErr := time.Parse(time.RFC3339Nano, route)
	right, rightErr := time.Parse(time.RFC3339Nano, tool)
	return leftErr == nil && rightErr == nil && left.IsZero() == right.IsZero()
}

func (c *admissionComparison) sameIdentifier(path, route, tool string) bool {
	if !admissionGenerated[path[strings.LastIndex(path, ".")+1:]] && !admissionGenerated[path] && !admissionGenerated[c.act+" "+path] ||
		!admissionIdentifier.MatchString(route) || !admissionIdentifier.MatchString(tool) {
		return false
	}
	seenTool, routeSeen := c.toolOf[route]
	seenRoute, toolSeen := c.routeOf[tool]
	c.toolOf[route], c.routeOf[tool] = tool, route
	return routeSeen == toolSeen && (!routeSeen || seenTool == tool && seenRoute == route)
}

func admissionDecode(t *testing.T, text string) any {
	t.Helper()
	var value any
	requireOKHTTP(t, json.Unmarshal([]byte(text), &value))
	return value
}

// TestAdmissionDelivery sends each delivery act to its REST route with a
// personal access token and to its tool with an OAuth token of the same person.
// Both ask for the same permissions and give the same refusals, which change
// nothing. Each accepts the holder of a claim of its own, and both then answer
// and store the same. The route takes no other credential of that person.
func TestAdmissionDelivery(t *testing.T) {
	captureOAuthLogs(t)
	token := admissionBearer("admission-token")
	session := func(r *http.Request) {
		r.AddCookie(&http.Cookie{Name: dashboardSessionCookie, Value: "admission-session"})
		r.Header.Set("X-Conveyor-CSRF", "1")
		r.Header.Set("Origin", oauthTestIssuer)
	}

	t.Run("credentials work on their own surface", func(t *testing.T) {
		f := newAdmissionDelivery(t, "report_usage")
		for _, live := range []struct {
			name, method, path, body string
			credential               func(*http.Request)
		}{
			{"session", http.MethodGet, "/v1/workspaces", "", session},
			{"Companion token", http.MethodPost, "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, admissionBearer(admissionCompanionToken)},
			{"OAuth token", http.MethodPost, "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, admissionBearer(admissionOAuthToken)},
		} {
			request := httptest.NewRequest(live.method, live.path, strings.NewReader(live.body))
			live.credential(request)
			response := httptest.NewRecorder()
			f.handler.ServeHTTP(response, request)
			if response.Code != http.StatusOK {
				t.Fatalf("the %s: %d %s, want 200", live.name, response.Code, response.Body)
			}
		}
	})

	for _, pair := range admissionPairs {
		t.Run(pair.tool, func(t *testing.T) {
			f := newAdmissionDelivery(t, pair.tool)
			before := f.records()
			verify, methods := slices.Contains(verificationTools, pair.tool), []string{http.MethodPost}
			if slices.Contains(fa2ddeVerificationReads, pair.tool) {
				methods = append(methods, http.MethodGet)
			}
			asked := []fa2ddeGrant{{f.user, f.workspace, core.CapabilityViewWorkspace, true}, {f.user, f.workspace, pair.capability, true}}
			unreachable := []fa2ddeGrant{{f.user, "beta", core.CapabilityViewWorkspace, false}}

			for _, method := range methods {
				for name, credential := range map[string]func(*http.Request){"session": session, "OAuth token": admissionBearer(admissionOAuthToken), "Companion token": admissionBearer(admissionCompanionToken)} {
					if got := f.rest(method, pair.suffix, f.args, credential); got.status != http.StatusUnauthorized || len(got.asked) != 0 {
						t.Fatalf("%s with the person's %s: %d %s after %+v, want 401 before any question", method, name, got.status, got.text, got.asked)
					}
				}
			}

			hidden, lost, lostStatus := canonicalWorkspaceNotFoundBody(), store.ErrWorkOrderClaimLost.Error()+"\n", http.StatusConflict
			if verify {
				hidden, lost, lostStatus = "verification access refused\n", "verification access refused\n", http.StatusNotFound
			}
			for _, wrong := range []struct {
				name   string
				change map[string]any
				refuse int
				status int
				answer string
				asked  []fa2ddeGrant
			}{
				{"another session", map[string]any{"session_id": "another-session"}, 0, lostStatus, lost, asked},
				{"a workspace out of reach", map[string]any{"workspace_id": "beta"}, 0, http.StatusNotFound, hidden, unreachable},
				{"no view of the workspace", nil, 1, http.StatusNotFound, hidden, []fa2ddeGrant{{f.user, f.workspace, core.CapabilityViewWorkspace, false}}},
				{"no permission for the act", nil, 2, http.StatusNotFound, hidden, []fa2ddeGrant{asked[0], {f.user, f.workspace, pair.capability, false}}},
			} {
				args := maps.Clone(f.args)
				maps.Copy(args, wrong.change)
				f.members.refuse = wrong.refuse
				tool := f.tool(t, pair.tool, args)
				// The schemas are the same for everyone, so this one read checks no
				// claim on either surface.
				open := pair.tool == "get_evidence_schemas" && wrong.name == "another session"
				for _, method := range methods {
					rest := f.rest(method, pair.suffix, args, token)
					if !reflect.DeepEqual(rest.asked, wrong.asked) || !reflect.DeepEqual(tool.asked, wrong.asked) {
						t.Fatalf("%s: %s asked %+v and the tool %+v, want %+v", wrong.name, method, rest.asked, tool.asked, wrong.asked)
					}
					if open {
						if rest.refused || tool.refused || rest.text != tool.text+"\n" {
							t.Fatalf("%s: %s answers %d and the tool refused=%t, want the same schemas", wrong.name, method, rest.status, tool.refused)
						}
						continue
					}
					if rest.status != wrong.status || rest.text != wrong.answer {
						t.Fatalf("%s: %s answers %d %q, want %d %q", wrong.name, method, rest.status, rest.text, wrong.status, wrong.answer)
					}
					// A refusal with parts has them all in the structured copy. Any
					// other refusal is its text.
					same := strings.TrimSpace(rest.text) == tool.text
					if len(tool.body) != 0 {
						same = strings.TrimSpace(rest.text) == string(tool.body)
					}
					if !tool.refused || !same {
						t.Fatalf("%s: the tool answers refused=%t %q %s, want the refusal of the route %q", wrong.name, tool.refused, tool.text, tool.body, rest.text)
					}
				}
			}
			f.members.refuse = 0
			if after := f.records(); !reflect.DeepEqual(after, before) {
				t.Fatalf("the refused requests changed the records from %+v to %+v", before, after)
			}

			// The claim holder's own request passes on both surfaces, each on an
			// order of its own.
			other := newAdmissionDelivery(t, pair.tool)
			tool := other.tool(t, pair.tool, other.args)
			if tool.refused || !reflect.DeepEqual(tool.asked, asked) {
				t.Fatalf("%s by the claim holder's tool: refused=%t %s after %+v, want it accepted after %+v", pair.tool, tool.refused, tool.text, tool.asked, asked)
			}
			for _, method := range methods {
				rest := f.rest(method, pair.suffix, f.args, token)
				if rest.refused || !reflect.DeepEqual(rest.asked, asked) {
					t.Fatalf("%s by the claim holder's %s: %d %s after %+v, want 200 after %+v", pair.tool, method, rest.status, rest.text, rest.asked, asked)
				}
				// TestVerificationMCPRESTParityAndScope already compares the whole
				// answers of the other three reads. It has no publication to read.
				read := slices.Contains(fa2ddeVerificationReads, pair.tool)
				if read && pair.tool != "get_verification_publication" {
					continue
				}
				for surface, answer := range map[string]string{"route": rest.text, "tool": tool.text} {
					want, receipt := admissionReceipts[pair.tool], store.VerificationReceipt{}
					if want.State == "" {
						continue
					}
					requireOKHTTP(t, json.Unmarshal([]byte(answer), &receipt))
					if receipt.State != want.State || receipt.DispatchAuthorized != want.DispatchAuthorized || receipt.LaunchAuthorized != want.LaunchAuthorized {
						t.Fatalf("%s by the %s: state %q, dispatch permitted=%t, launch permitted=%t, want %q, %t and %t", pair.tool, surface,
							receipt.State, receipt.DispatchAuthorized, receipt.LaunchAuthorized, want.State, want.DispatchAuthorized, want.LaunchAuthorized)
					}
				}
				mine, theirs := f.records(), other.records()
				if changed := !reflect.DeepEqual(mine, before); changed == read || rest.text == "null\n" {
					t.Fatalf("%s by the route changed the records=%t and answers %s, want records changed=%t and an answer", pair.tool, changed, rest.text, !read)
				}
				same := &admissionComparison{act: pair.tool, toolOf: map[string]string{}, routeOf: map[string]string{}}
				same.compare("answer", admissionDecode(t, rest.text), admissionDecode(t, tool.text))
				same.compare("records", admissionDecode(t, admissionJSON(t, mine, nil)), admissionDecode(t, admissionJSON(t, theirs, nil)))
				if len(same.differences) != 0 {
					t.Fatalf("%s differs between the surfaces: %s", pair.tool, strings.Join(same.differences, "; "))
				}
			}
		})
	}

	t.Run("every route and tool is paired", func(t *testing.T) {
		paired := map[string]bool{}
		for _, pair := range admissionPairs {
			if verb, _, verification := strings.Cut(pair.suffix, "/"); verification {
				paired[verb+"/{operation}"] = true
				continue
			}
			paired[pair.suffix] = true
		}
		for _, class := range admissionClasses {
			if class.name != "claim holder's token" {
				continue
			}
			for _, route := range strings.Fields(class.routes) {
				if suffix, delivery := strings.CutPrefix(route, "/v1/work-orders/{id}/"); delivery && suffix != "pull-request-template" && !paired[suffix] {
					t.Errorf("%s has no tool in admissionPairs", route)
				}
			}
		}
		for _, tool := range verificationTools {
			if !slices.ContainsFunc(admissionPairs, func(pair admissionPair) bool { return pair.tool == tool }) {
				t.Errorf("%s has no route in admissionPairs", tool)
			}
		}
	})
}
