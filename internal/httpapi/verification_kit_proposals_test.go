package httpapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

const kitProposalsPath = "/v1/workspaces/alpha/verification-kits/proposals"

// kitProposalHarness serves the routes with real credentials over a fixture
// repository. headA and headB hold the same kits, but another check file.
type kitProposalHarness struct {
	*environmentHarness
	forge        *kitForge
	headA, headB string
}

func criterionPinsYAML(criteria string) string {
	return "      acceptance_criteria: [" + criteria + "]\n"
}

func checkoutStatements(ids ...string) []core.RequirementStatement {
	statement := core.RequirementStatement{ID: "REQ-1", Statement: "A buyer checks out."}
	for _, id := range ids {
		statement.AcceptanceCriteria = append(statement.AcceptanceCriteria, core.AcceptanceCriterion{ID: id, Statement: "The shop keeps " + id + "."})
	}
	return []core.RequirementStatement{statement}
}

func newKitProposalHarness(t *testing.T) *kitProposalHarness {
	t.Helper()
	h := &kitProposalHarness{environmentHarness: newEnvironmentHarness(t), headA: fixtureSHA("proposals", "a"), headB: fixtureSHA("proposals", "b")}
	// Version 1 holds two criteria. The current version 2 drops the second one.
	_, _, err := h.st.CreateRequirement(h.ctx, core.Requirement{ID: "req-checkout", Title: "Checkout"}, core.RequirementVersion{Content: "# Checkout", Statements: checkoutStatements("AC-1.1", "AC-1.2"), Origin: core.RequirementOriginOperator})
	requireOKHTTP(t, err)
	h.confirm(1)
	h.propose(checkoutStatements("AC-1.1"))
	h.confirm(2)
	h.propose(checkoutStatements("AC-1.1", "AC-1.3"))

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	requireOKHTTP(t, err)
	private := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	h.st.ConfigureGitHubAppKeyEncryptionKey(bytes.Repeat([]byte{41}, 32))
	_, err = h.st.StoreWorkspaceGitHubApp(h.ctx, "alpha", core.WorkspaceGitHubAppCredential{WorkspaceGitHubAppStatus: core.WorkspaceGitHubAppStatus{AppID: 41, AppSlug: "conveyor-alpha", ClientID: "client"}, PrivateKey: private})
	requireOKHTTP(t, err)
	_, err = h.st.RecordWorkspaceGitHubAppInstallation(h.ctx, "alpha", 41, 12, "org")
	requireOKHTTP(t, err)

	criterion := func(version, id string) string {
		return criterionPinsYAML("{document_id: req-checkout, version: " + version + ", acceptance_criterion_id: " + id + "}")
	}
	pins := map[string]string{
		"k-current": criterion("2", "AC-1.1"), "k-behind": criterion("1", "AC-1.1"), "k-dropped": criterion("1", "AC-1.2"), "k-pending": criterion("3", "AC-1.3"), "k-absent": criterion("2", "AC-1.9"),
		"k-foreign": criterionPinsYAML("{document_id: req-other, version: 1, acceptance_criterion_id: AC-1.1}"), "k-unpinned": pinsYAML("", ""),
		"k-mixed": pinsYAML("{document_id: req-checkout, version: 2}", "") + criterion("2", "AC-1.9"), "k-no-root": criterion("2", "AC-1.1"),
	}
	kits, roots := [][2]string{}, []string{}
	for id, yaml := range pins {
		kits = append(kits, [2]string{id, yaml})
		if id != "k-no-root" {
			roots = append(roots, ".conveyor/kits/"+id)
		}
	}
	manifest := kitManifest(2, kits...)
	changed := strings.Replace(manifest, "Exercises the k-current fixture.", "Exercises the changed fixture.", 1)
	h.forge = newKitForge(t, private, map[string]*kitForgeRepo{"org/app": {head: h.headA, manifests: map[string]string{h.headA: manifest, h.headB: changed}, roots: map[string][]string{h.headA: roots, h.headB: roots}}})
	cfg := &config.Config{Workspace: "alpha", Repos: []config.Repo{{Name: "app", GitHub: "org/app", URL: "https://github.com/org/app", Base: "main"}, {Name: "gone", GitHub: "org/gone", Base: "main"}}}
	h.server.ConfigProvider = func(context.Context) (*config.Config, error) { return cfg, nil }
	h.server.GitHubApps = github.NewAppClient(h.forge.server.Client(), h.forge.server.URL)
	return h
}

func (h *kitProposalHarness) propose(statements []core.RequirementStatement) {
	h.t.Helper()
	_, err := h.st.ProposeRequirementVersion(h.ctx, core.RequirementVersion{RequirementID: "req-checkout", Content: "# Checkout", Statements: statements, Origin: core.RequirementOriginOperator})
	requireOKHTTP(h.t, err)
}

func (h *kitProposalHarness) confirm(version int) {
	h.t.Helper()
	_, _, err := h.st.ConfirmRequirementVersion(h.ctx, "req-checkout", version)
	requireOKHTTP(h.t, err)
}

// inventory reads the kits of the app repository at its base branch.
func (h *kitProposalHarness) inventory() map[string]kitRegistryKit {
	h.t.Helper()
	var body kitRegistryResponse
	requireOKHTTP(h.t, json.Unmarshal(h.want(http.StatusOK, http.MethodGet, "/v1/workspaces/alpha/verification-kits", "").Body.Bytes(), &body))
	kits := map[string]kitRegistryKit{}
	for _, kit := range body.Repositories[0].Kits {
		kits[kit.ID] = kit
	}
	return kits
}

// request is a valid proposal body for one kit, with changes.
func (h *kitProposalHarness) request(kit, digest string, changes ...string) string {
	h.t.Helper()
	fields := map[string]string{"repository": "app", "source_sha": h.headA, "kit_id": kit, "kit_digest": digest, "scenario": "A buyer pays once.", "expected_result": "The shop shows one receipt."}
	for i := 0; i < len(changes); i += 2 {
		fields[changes[i]] = changes[i+1]
	}
	raw, err := json.Marshal(fields)
	requireOKHTTP(h.t, err)
	return string(raw)
}

func (h *kitProposalHarness) decode(response *httptest.ResponseRecorder, status int) store.VerificationKitProposal {
	h.t.Helper()
	var p store.VerificationKitProposal
	if response.Code != status || json.Unmarshal(response.Body.Bytes(), &p) != nil {
		h.t.Fatalf("%d %s, want %d", response.Code, response.Body, status)
	}
	return p
}

func (h *kitProposalHarness) recordedKits() string {
	h.t.Helper()
	page, err := h.st.ListVerificationKitProposals(h.ctx, store.VerificationKitProposalQuery{Limit: 100})
	requireOKHTTP(h.t, err)
	events, err := h.st.ListEvents(h.ctx, "")
	requireOKHTTP(h.t, err)
	raw, _ := json.Marshal(page)
	for _, event := range events {
		if strings.HasPrefix(event.Kind, "verification_kit.") {
			raw = append(raw, event.Kind+event.ActorID+string(event.Payload)...)
		}
	}
	return string(raw)
}

// A person reads the scenario, the expected result and the resolved target of a
// pending kit, and only their approval puts the exact kit in the baseline.
//
// case: req-verification-kits AC-8.5
func TestVerificationKitProposalLifecycle(t *testing.T) {
	h := newKitProposalHarness(t)
	contributor, maintainer, viewer := h.tokens[core.WorkspaceRoleContributor], h.tokens[core.WorkspaceRoleMaintainer], h.tokens[core.WorkspaceRoleViewer]
	kit := h.inventory()["k-current"]
	if kit.Status != "current" || kit.Approval == nil || kit.Approval.State != "not_approved" {
		t.Fatalf("kit before a proposal: %+v", kit)
	}
	body := h.request("k-current", kit.Digest)
	created := h.decode(h.do(contributor, http.MethodPost, kitProposalsPath, body), http.StatusCreated)
	if created.State != store.VerificationKitPending || created.Scenario != "A buyer pays once." || created.ExpectedResult != "The shop shows one receipt." || created.KitDigest != kit.Digest ||
		len(created.Targets) != 1 || created.Targets[0].Statement != "The shop keeps AC-1.1." || created.Targets[0].Title != "Checkout" || !strings.Contains(string(created.Kit), `"argv":["./check.sh"]`) {
		t.Fatalf("created %+v", created)
	}
	path := kitProposalsPath + "/" + created.ID
	if again := h.decode(h.do(contributor, http.MethodPost, kitProposalsPath, body), http.StatusOK); again.ID != created.ID {
		t.Fatalf("a retry made another proposal: %+v", again)
	}
	if read := h.decode(h.do(viewer, http.MethodGet, path, ""), http.StatusOK); read.Scenario != created.Scenario || len(read.Kit) == 0 {
		t.Fatalf("read %+v", read)
	}
	var page store.VerificationKitProposalPage
	requireOKHTTP(t, json.Unmarshal(h.do(viewer, http.MethodGet, kitProposalsPath+"?state=pending&repository=app&limit=5", "").Body.Bytes(), &page))
	if page.Total != 1 || page.Items[0].ExpectedResult != created.ExpectedResult || page.Items[0].Kit != nil {
		t.Fatalf("pending list %+v", page)
	}
	if after := h.inventory()["k-current"]; after.Approval.State != "not_approved" {
		t.Fatalf("a pending proposal changed the inventory: %+v", after.Approval)
	}

	otherEvents := func() (count int) {
		events, err := h.st.ListEvents(h.ctx, "")
		requireOKHTTP(t, err)
		for _, event := range events {
			if !strings.HasPrefix(event.Kind, "verification_kit.") {
				count++
			}
		}
		return count
	}
	requirement, err := h.st.GetRequirement(h.ctx, "req-checkout")
	requireOKHTTP(t, err)
	others := otherEvents()
	decision := `{"decision":"approve","kit_digest":"` + kit.Digest + `","reason":"It shows the receipt."}`
	approved := h.decode(h.do(maintainer, http.MethodPost, path+"/decision", decision), http.StatusOK)
	if approved.State != store.VerificationKitApproved || !strings.HasPrefix(approved.DecidedBy, "user:") || approved.DecidedBy == approved.ProposedBy || approved.DecisionReason != "It shows the receipt." {
		t.Fatalf("approved %+v", approved)
	}
	// An approval accepts nothing: the requirement and every other record stay.
	if after, err := h.st.GetRequirement(h.ctx, "req-checkout"); err != nil || !reflect.DeepEqual(after, requirement) || otherEvents() != others {
		t.Fatalf("an approval changed %+v to %+v, %v", requirement, after, err)
	}
	recorded := h.recordedKits()
	h.decode(h.do(maintainer, http.MethodPost, path+"/decision", decision), http.StatusOK)
	if response := h.do(maintainer, http.MethodPost, path+"/decision", `{"decision":"reject","kit_digest":"`+kit.Digest+`"}`); response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), "kit_proposal_decided") {
		t.Fatalf("second decision: %d %s", response.Code, response.Body)
	}
	if h.recordedKits() != recorded {
		t.Fatal("a repeated decision wrote a record")
	}
	if after := h.inventory()["k-current"]; after.Approval.State != "approved" || after.Approval.ProposalID != created.ID || after.Status != "current" {
		t.Fatalf("approved kit in the inventory: %+v", after)
	}
	// The approval covers this content only.
	h.forge.mu.Lock()
	h.forge.repos["org/app"].head = h.headB
	h.forge.mu.Unlock()
	if after := h.inventory()["k-current"]; after.Digest == kit.Digest || after.Approval.State != "not_approved" {
		t.Fatalf("an approval covers changed content: %+v", after)
	}
}

func TestVerificationKitProposalRefusals(t *testing.T) {
	h := newKitProposalHarness(t)
	contributor := h.tokens[core.WorkspaceRoleContributor]
	kits := h.inventory()
	for id, want := range map[string][2]string{
		"k-current": {"current", ""}, "k-behind": {"behind", ""}, "k-pending": {"pending", ""}, "k-dropped": {"unresolved", "criterion_missing"},
		"k-absent": {"unresolved", "criterion_missing"}, "k-foreign": {"unresolved", ""},
	} {
		if pin := kits[id].Pins[0]; kits[id].Status != want[0] || pin.Status != want[0] || pin.Reason != want[1] || pin.Kind != "acceptance_criterion" || pin.AcceptanceCriterionID == "" {
			t.Errorf("%s in the inventory: %+v", id, kits[id])
		}
	}
	// The parent requirement is current, and only the criterion is missing.
	if pins := kits["k-mixed"].Pins; pins[0].Status != "current" || pins[1].Reason != "criterion_missing" || kits["k-mixed"].Status != "unresolved" {
		t.Errorf("mixed kit in the inventory: %+v", kits["k-mixed"])
	}
	digest := kits["k-current"].Digest
	before := h.recordedKits()
	refused := func(name, body string, status int, code string) {
		t.Helper()
		response := h.do(contributor, http.MethodPost, kitProposalsPath, body)
		if response.Code != status || !strings.Contains(response.Body.String(), `"`+code+`"`) {
			t.Errorf("%s: %d %s, want %d %s", name, response.Code, response.Body, status, code)
		}
	}
	for _, id := range []string{"k-dropped", "k-pending", "k-absent", "k-foreign", "k-mixed"} {
		refused(id, h.request(id, kits[id].Digest), http.StatusConflict, "kit_target_unavailable")
	}
	refused("no pins", h.request("k-unpinned", kits["k-unpinned"].Digest), http.StatusConflict, "kit_unpinned")
	refused("no kit folder", h.request("k-no-root", digest), http.StatusConflict, "kit_invalid")
	refused("unknown kit", h.request("k-none", digest), http.StatusConflict, "kit_not_found")
	refused("forged digest", h.request("k-current", strings.Repeat("a", 64)), http.StatusConflict, "kit_digest_mismatch")
	refused("digest of another commit", h.request("k-current", digest, "source_sha", h.headB), http.StatusConflict, "kit_digest_mismatch")
	refused("unknown commit", h.request("k-current", digest, "source_sha", strings.Repeat("0", 40)), http.StatusConflict, "kit_source_unavailable")
	refused("branch name", h.request("k-current", digest, "source_sha", "main"), http.StatusBadRequest, "invalid_kit_proposal")
	refused("other repository", h.request("k-current", digest, "repository", "elsewhere"), http.StatusBadRequest, "invalid_kit_proposal")
	refused("blank scenario", h.request("k-current", digest, "scenario", "  "), http.StatusBadRequest, "invalid_kit_proposal")
	refused("blank result", h.request("k-current", digest, "expected_result", ""), http.StatusBadRequest, "invalid_kit_proposal")
	refused("long scenario", h.request("k-current", digest, "scenario", strings.Repeat("a", store.VerificationKitTextMax+1)), http.StatusBadRequest, "invalid_kit_proposal")
	valid := h.request("k-current", digest)
	for name, body := range map[string]string{
		"client state": strings.Replace(valid, "{", `{"state":"approved",`, 1), "client targets": strings.Replace(valid, "{", `{"targets":[],`, 1), "work order": strings.Replace(valid, "{", `{"work_order_id":"order",`, 1),
		"duplicate field": strings.Replace(valid, "{", `{"kit_id":"k-other",`, 1), "null": strings.Replace(valid, `"A buyer pays once."`, "null", 1), "half a surrogate pair": strings.Replace(valid, "A buyer", `\ud83d buyer`, 1),
		"no body": "", "list": "[]", "missing field": `{"repository":"app"}`,
	} {
		refused(name, body, http.StatusBadRequest, "invalid_request")
	}
	if response := h.do(contributor, http.MethodPost, kitProposalsPath, `{"scenario":"`+strings.Repeat("a", kitProposalBodyLimit)+`"}`); response.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized body: %d", response.Code)
	}
	for name, token := range map[string]string{"viewer": h.tokens[core.WorkspaceRoleViewer], "other workspace": h.foreign} {
		if response := h.do(token, http.MethodPost, kitProposalsPath, valid); response.Code != http.StatusNotFound {
			t.Errorf("proposal by %s: %d", name, response.Code)
		}
	}
	if response := h.do(h.foreign, http.MethodGet, kitProposalsPath, ""); response.Code != http.StatusNotFound {
		t.Errorf("foreign list: %d", response.Code)
	}
	for _, query := range []string{"?state=accepted", "?limit=0", "?limit=101", "?offset=-1", "?actor=me", "?state=pending&state=approved"} {
		if response := h.do(contributor, http.MethodGet, kitProposalsPath+query, ""); response.Code != http.StatusBadRequest {
			t.Errorf("list with %s: %d", query, response.Code)
		}
	}
	if after := h.recordedKits(); after != before {
		t.Fatalf("a refused proposal wrote a record:\n%s", after)
	}
	// Credentials never reach the stored text.
	secret := "ghp_" + strings.Repeat("a1B2", 9)
	stored := h.decode(h.do(contributor, http.MethodPost, kitProposalsPath, h.request("k-behind", kits["k-behind"].Digest, "scenario", "Sign in with "+secret)), http.StatusCreated)
	if strings.Contains(stored.Scenario, secret) || !strings.HasPrefix(stored.Scenario, "Sign in with ") {
		t.Fatalf("stored scenario %q", stored.Scenario)
	}
}

// Every refused decision leaves the proposal pending.
//
// case: req-verification-kits AC-8.5
func TestVerificationKitDecisionRefusals(t *testing.T) {
	h := newKitProposalHarness(t)
	digest := h.inventory()["k-current"].Digest
	pending := h.decode(h.do(h.manager(), http.MethodPost, kitProposalsPath, h.request("k-current", digest)), http.StatusCreated)
	path := kitProposalsPath + "/" + pending.ID + "/decision"
	approve := `{"decision":"approve","kit_digest":"` + digest + `"}`
	companion := h.want(http.StatusCreated, http.MethodPost, "/v1/workspaces/alpha/companions", `{"name":"Scout","capabilities":["claim_work"],"allowed_stages":["implement"]}`)
	var record struct {
		BearerToken string `json:"bearer_token"`
	}
	decodeEnvironmentBody(t, companion, &record)
	before := h.recordedKits()
	refused := func(name string, response *httptest.ResponseRecorder, status int) {
		t.Helper()
		if response.Code != status {
			t.Errorf("%s: %d %s, want %d", name, response.Code, response.Body, status)
		}
		if h.recordedKits() != before {
			t.Fatalf("%s wrote a record", name)
		}
	}
	for name, token := range map[string]string{"viewer": h.tokens[core.WorkspaceRoleViewer], "contributor": h.tokens[core.WorkspaceRoleContributor], "other workspace": h.foreign} {
		refused(name, h.do(token, http.MethodPost, path, approve), http.StatusNotFound)
	}
	refused("Companion", h.do(record.BearerToken, http.MethodPost, path, approve), http.StatusUnauthorized)
	refused("no credential", h.do("unknown", http.MethodPost, path, approve), http.StatusUnauthorized)
	session := func(proof bool) *http.Request {
		request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(approve))
		request.AddCookie(&http.Cookie{Name: dashboardSessionCookie, Value: h.session})
		if proof {
			request.Header.Set("X-Conveyor-CSRF", "1")
			request.Header.Set("Origin", oauthTestIssuer)
		}
		return request
	}
	refused("session without proof", h.serve(session(false)), http.StatusForbidden)
	// A person's own credential does not carry a work-order session through.
	claim := httptest.NewRequest(http.MethodPost, path, strings.NewReader(approve))
	claim.Header.Set("Authorization", "Bearer "+h.manager())
	claim.Header.Set("X-Conveyor-Client-Token", "claim-token")
	refused("claim token", h.serve(claim), http.StatusForbidden)
	for _, query := range []string{"?work_order_id=order", "?session_id=session"} {
		refused(query, h.do(h.manager(), http.MethodPost, path+query, approve), http.StatusBadRequest)
	}
	for _, body := range []string{
		``, `{}`, `{"decision":"approve"}`, `{"kit_digest":"` + digest + `"}`, strings.Replace(approve, `"approve"`, `"approved"`, 1), strings.Replace(approve, `"approve"`, `true`, 1),
		strings.Replace(approve, "{", `{"work_order_id":"order","session_id":"session",`, 1), strings.Replace(approve, "{", `{"actor":"user:someone",`, 1), strings.Replace(approve, "{", `{"decision":"reject",`, 1),
		strings.Replace(approve, "}", `,"reason":"`+strings.Repeat("r", store.VerificationKitReasonMax+1)+`"}`, 1),
	} {
		refused(body, h.do(h.manager(), http.MethodPost, path, body), http.StatusBadRequest)
	}
	refused("substituted digest", h.do(h.manager(), http.MethodPost, path, strings.Replace(approve, digest, strings.Repeat("b", 64), 1)), http.StatusConflict)
	refused("missing proposal", h.do(h.manager(), http.MethodPost, kitProposalsPath+"/vkp_missing/decision", approve), http.StatusNotFound)
	// The criterion leaves the confirmed requirement while the proposal waits.
	h.propose(checkoutStatements("AC-1.4"))
	h.confirm(4)
	refused("stale target", h.do(h.manager(), http.MethodPost, path, approve), http.StatusConflict)
	rejected := h.serve(session(true))
	if rejected.Code != http.StatusConflict {
		t.Fatalf("stale target by session: %d", rejected.Code)
	}
	// A rejection needs no live target.
	if p := h.decode(h.do(h.manager(), http.MethodPost, path, strings.Replace(approve, "approve", "reject", 1)), http.StatusOK); p.State != store.VerificationKitRejected {
		t.Fatalf("rejected %+v", p)
	}
	if kit := h.inventory()["k-current"]; kit.Approval.State != "not_approved" {
		t.Fatalf("a rejected kit is approved: %+v", kit.Approval)
	}
}

// confirmBeforeDecision commits a document change after the request was read and
// just before the store writes the decision.
type confirmBeforeDecision struct {
	store.Backend
	confirm func()
}

func (c confirmBeforeDecision) DecideVerificationKitProposal(ctx context.Context, decision store.VerificationKitDecision) (store.VerificationKitProposal, error) {
	c.confirm()
	return c.Backend.DecideVerificationKitProposal(ctx, decision)
}

// A confirmation that lands between the request and the decision write refuses
// the approval, and leaves no approval and no event.
//
// case: req-verification-kits AC-8.5
func TestVerificationKitApprovalSeesALateConfirmation(t *testing.T) {
	h := newKitProposalHarness(t)
	digest := h.inventory()["k-current"].Digest
	pending := h.decode(h.do(h.manager(), http.MethodPost, kitProposalsPath, h.request("k-current", digest)), http.StatusCreated)
	before := h.recordedKits()
	h.server.Store = confirmBeforeDecision{h.st, func() {
		h.propose(checkoutStatements("AC-1.4"))
		h.confirm(4)
	}}
	response := h.do(h.manager(), http.MethodPost, kitProposalsPath+"/"+pending.ID+"/decision", `{"decision":"approve","kit_digest":"`+digest+`"}`)
	if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), "kit_target_unavailable") {
		t.Fatalf("approval beside a confirmation: %d %s", response.Code, response.Body)
	}
	h.server.Store = h.st
	if after := h.recordedKits(); after != before {
		t.Fatalf("the refused approval wrote a record:\n%s", after)
	}
	if kit := h.inventory()["k-current"]; kit.Approval.State != "not_approved" {
		t.Fatalf("the kit is approved: %+v", kit.Approval)
	}
}

// An identical proposal returns the stored one after its criterion left the
// requirement and its commit became unreadable. A new text still needs both.
func TestVerificationKitProposalRetryAfterChange(t *testing.T) {
	h := newKitProposalHarness(t)
	contributor := h.tokens[core.WorkspaceRoleContributor]
	digest := h.inventory()["k-current"].Digest
	body := h.request("k-current", digest, "scenario", "Sign in with ghp_"+strings.Repeat("a1B2", 9))
	pending := h.decode(h.do(contributor, http.MethodPost, kitProposalsPath, body), http.StatusCreated)
	stored := h.decode(h.do(h.manager(), http.MethodPost, kitProposalsPath+"/"+pending.ID+"/decision", `{"decision":"approve","kit_digest":"`+digest+`"}`), http.StatusOK)
	h.propose(checkoutStatements("AC-1.4"))
	h.confirm(4)
	before := h.recordedKits()
	retry := func(step string) {
		t.Helper()
		if again := h.decode(h.do(contributor, http.MethodPost, kitProposalsPath, body), http.StatusOK); !reflect.DeepEqual(again, stored) {
			t.Fatalf("%s: %+v, want %+v", step, again, stored)
		}
		args := map[string]any{}
		requireOKHTTP(t, json.Unmarshal([]byte(body), &args))
		args["workspace_id"] = "alpha"
		if text, failed := h.callPropose(contributor, args); failed || !strings.Contains(text, stored.ID) || !strings.Contains(text, `"state":"approved"`) || !strings.Contains(text, `"created":false`) {
			t.Fatalf("%s through the tool: %t %s", step, failed, text)
		}
	}
	retry("after the criterion left")
	if response := h.do(contributor, http.MethodPost, kitProposalsPath, h.request("k-current", digest)); response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), "kit_target_unavailable") {
		t.Fatalf("new text: %d %s", response.Code, response.Body)
	}
	h.server.GitHubApps = github.NewAppClient(nil, "http://127.0.0.1:1")
	retry("after the repository became unreadable")
	for name, token := range map[string]string{"viewer": h.tokens[core.WorkspaceRoleViewer], "other workspace": h.foreign} {
		if response := h.do(token, http.MethodPost, kitProposalsPath, body); response.Code != http.StatusNotFound {
			t.Errorf("retry by %s: %d %s", name, response.Code, response.Body)
		}
	}
	if after := h.recordedKits(); after != before {
		t.Fatalf("a retry wrote a record:\n%s", after)
	}
}

// callPropose calls the proposal tool and returns its text and error flag.
func (h *kitProposalHarness) callPropose(token string, arguments map[string]any) (string, bool) {
	h.t.Helper()
	raw, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": mcpProposeVerificationKit, "arguments": arguments}})
	requireOKHTTP(h.t, err)
	response := h.do(token, http.MethodPost, "/mcp", string(raw))
	var envelope struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &envelope) != nil || len(envelope.Result.Content) == 0 {
		h.t.Fatalf("tool call: %d %s", response.Code, response.Body)
	}
	return envelope.Result.Content[0].Text, envelope.Result.IsError
}

// An agent can propose a kit through its person's connection. Its result says
// that the kit waits, and no tool decides it.
func TestMCPProposeVerificationKit(t *testing.T) {
	h := newKitProposalHarness(t)
	digest := h.inventory()["k-current"].Digest
	args := map[string]any{"workspace_id": "alpha"}
	requireOKHTTP(t, json.Unmarshal([]byte(h.request("k-current", digest)), &args))
	call := func(token string, changes map[string]any) (string, bool) {
		t.Helper()
		sent := map[string]any{}
		for name, value := range args {
			sent[name] = value
		}
		for name, value := range changes {
			sent[name] = value
		}
		return h.callPropose(token, sent)
	}
	contributor := h.tokens[core.WorkspaceRoleContributor]
	before := h.recordedKits()
	for name, c := range map[string]struct {
		token   string
		changes map[string]any
		want    string
	}{
		"work order": {contributor, map[string]any{"work_order_id": "order"}, "work_order_id is not an argument"}, "state": {contributor, map[string]any{"state": "approved"}, "state is not an argument"},
		"number": {contributor, map[string]any{"scenario": 4}, "scenario must be a string"}, "no scenario": {contributor, map[string]any{"scenario": ""}, "scenario is required"},
		"forged digest": {contributor, map[string]any{"kit_digest": strings.Repeat("a", 64)}, "kit_digest_mismatch"}, "viewer": {h.tokens[core.WorkspaceRoleViewer], nil, ""}, "other workspace": {h.foreign, nil, ""},
	} {
		if text, failed := call(c.token, c.changes); !failed || !strings.Contains(text, c.want) {
			t.Errorf("%s: %t %s", name, failed, text)
		}
	}
	if h.recordedKits() != before {
		t.Fatal("a refused call wrote a record")
	}
	text, failed := call(contributor, nil)
	if failed || !strings.Contains(text, `"state":"pending"`) || !strings.Contains(text, `"created":true`) {
		t.Fatalf("proposal: %t %s", failed, text)
	}
	for _, tool := range mcpTools() {
		if name := tool["name"].(string); strings.Contains(name, "kit") && name != mcpProposeVerificationKit {
			t.Errorf("tool %s acts on kits", name)
		}
	}
}
