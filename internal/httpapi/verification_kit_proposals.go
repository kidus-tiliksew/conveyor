package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
)

// kitProposalBodyLimit leaves room for escapes around two texts of the largest
// size.
const kitProposalBodyLimit = 128 << 10

var (
	kitProposalFields = []string{"repository", "source_sha", "kit_id", "kit_digest", "scenario", "expected_result"}
	// errKitProposalsUnavailable answers a store without proposal records.
	errKitProposalsUnavailable = errors.New("verification kit proposals are not available on this store")
)

// kitProposalRefusal is a request that cannot succeed as sent. Each transport
// answers its code and message.
type kitProposalRefusal struct {
	status        int
	code, message string
}

func (e *kitProposalRefusal) Error() string { return e.code + ": " + e.message }

func refuseKitProposal(status int, code, format string, args ...any) error {
	return &kitProposalRefusal{status, code, fmt.Sprintf(format, args...)}
}

func (s *Server) mountVerificationKitProposalRoutes(r chi.Router) {
	const base = "/workspaces/{workspace_id}/verification-kits/proposals"
	view := r.With(s.requireWorkspaceAuth, s.resolveWorkspaceContext, s.requireWorkspaceCapability(core.CapabilityViewWorkspace))
	view.Get(base, s.listVerificationKitProposals)
	view.Get(base+"/{proposal_id}", s.getVerificationKitProposal)
	view.With(s.requireWorkspaceCapability(core.CapabilityProposeDocuments)).Post(base, s.postVerificationKitProposal)
	view.With(s.requireMutationCapability(core.CapabilityOperateGates)).Post(base+"/{proposal_id}/decision", s.decideVerificationKitProposal)
}

func (s *Server) kitProposalStore() (store.VerificationKitProposalStore, error) {
	backend, ok := s.Store.(store.VerificationKitProposalStore)
	if !ok {
		return nil, errKitProposalsUnavailable
	}
	return backend, nil
}

// proposeVerificationKit serves both transports. It stores what it reads from
// the repository at the named commit and from the confirmed documents. The
// caller supplies only the two texts and the identity that must match.
func (s *Server) proposeVerificationKit(ctx context.Context, in store.VerificationKitProposalInput) (store.VerificationKitProposal, bool, error) {
	none := store.VerificationKitProposal{}
	backend, err := s.kitProposalStore()
	if err != nil {
		return none, false, err
	}
	if err := store.CheckVerificationKitText(in.Scenario, in.ExpectedResult); err != nil {
		return none, false, err
	}
	// A credential in the text is replaced before a person can read it, and
	// before the text gives the proposal its ID.
	redactor, err := s.mcpReadRedactor(ctx)
	if err != nil {
		return none, false, err
	}
	in.Scenario, _ = redactor.Redact(in.Scenario)
	in.ExpectedResult, _ = redactor.Redact(in.ExpectedResult)
	kit, digest, err := s.readProposedKit(ctx, in)
	if err != nil {
		return none, false, err
	}
	if digest != in.KitDigest {
		return none, false, refuseKitProposal(http.StatusConflict, "kit_digest_mismatch", "The kit at this commit has the digest %s, and the proposal names another one.", digest)
	}
	if in.Targets, err = s.kitProposalTargets(ctx, verification.KitPins(kit)); err != nil {
		return none, false, err
	}
	if len(in.Targets) == 0 {
		return none, false, refuseKitProposal(http.StatusConflict, "kit_unpinned", "The kit pins no requirement, acceptance criterion or System Design, so Conveyor never selects it.")
	}
	if in.Kit, err = verification.NormalizeKit(kit); err != nil {
		return none, false, err
	}
	return backend.CreateVerificationKitProposal(ctx, in)
}

// readProposedKit reads one valid kit and its digest at the exact commit. It
// runs nothing from the repository.
func (s *Server) readProposedKit(ctx context.Context, in store.VerificationKitProposalInput) (verification.Kit, string, error) {
	none := verification.Kit{}
	if s.ConfigProvider == nil {
		return none, "", errors.New("workspace configuration is not available")
	}
	cfg, err := s.ConfigProvider(ctx)
	if err != nil {
		return none, "", err
	}
	repo, ok := cfg.Repo(in.Repository)
	if !ok {
		return none, "", refuseKitProposal(http.StatusBadRequest, "invalid_kit_proposal", "The repository is not in this workspace.")
	}
	if len(in.SourceSHA) != 40 || strings.Trim(in.SourceSHA, "0123456789abcdef") != "" {
		return none, "", refuseKitProposal(http.StatusBadRequest, "invalid_kit_proposal", "source_sha must be a full commit ID of 40 lowercase hexadecimal characters.")
	}
	workspace, _ := store.WorkspaceFromContext(ctx)
	connected, err := s.kitAppConnected(ctx, workspace)
	if err != nil {
		return none, "", err
	}
	unavailable := func(reason string) error {
		return refuseKitProposal(http.StatusConflict, "kit_source_unavailable", "Conveyor cannot read the kit at this commit (%s).", reason)
	}
	if !connected {
		return none, "", unavailable("no_app")
	}
	discoverCtx, cancel := context.WithTimeout(ctx, kitRegistryRepositoryLimit)
	defer cancel()
	d := s.discoverRepositoryKits(discoverCtx, workspace, repo, in.SourceSHA)
	switch d.State {
	case "present", "malformed", "no_manifest":
	default:
		return none, "", unavailable(kitRegistryReason(discoverCtx, d.State))
	}
	invalid := func(detail string) error {
		return refuseKitProposal(http.StatusConflict, "kit_invalid", "The kit at this commit is not valid: %s.", detail)
	}
	if d.Manifest == nil {
		if d.State == "malformed" {
			return none, "", invalid("the manifest cannot be read")
		}
		return none, "", refuseKitProposal(http.StatusConflict, "kit_not_found", "The commit declares no kit with this ID.")
	}
	receipt := verification.Evaluate(d.Manifest, verification.SelectionContext{Stage: "verify", ManifestRevision: in.SourceSHA, SourceRevision: in.SourceSHA}, d.Trees)
	if len(receipt.Diagnostics) > 0 {
		return none, "", invalid(receipt.Diagnostics[0].Error())
	}
	for i, k := range receipt.Kits {
		if k.KitID != in.KitID {
			continue
		}
		// A duplicate ID makes every copy invalid, so the first match decides.
		if k.Eligibility == "invalid" {
			return none, "", invalid(k.Reasons[0].Path + ": " + k.Reasons[0].Message)
		}
		return d.Manifest.Kits[i], k.Digest, nil
	}
	return none, "", refuseKitProposal(http.StatusConflict, "kit_not_found", "The commit declares no kit with this ID.")
}

// kitProposalTargets resolves every pin against the confirmed documents. One
// pin that no longer resolves refuses the whole kit.
func (s *Server) kitProposalTargets(ctx context.Context, pins []verification.Pin) ([]store.VerificationKitTarget, error) {
	resolver := newKitPinResolver(s.Store)
	targets := []store.VerificationKitTarget{}
	for _, pin := range pins {
		d, err := resolver.document(ctx, pin.Kind, pin.DocumentID)
		if err != nil {
			return nil, err
		}
		if status, _ := pinStatus(d, pin); status != "current" && status != "behind" {
			name := strings.TrimSpace(pin.DocumentID + " " + pin.AcceptanceCriterionID)
			return nil, refuseKitProposal(http.StatusConflict, "kit_target_unavailable", "The kit pins %s at version %d, and no active confirmed document holds that.", name, pin.Version)
		}
		targets = append(targets, store.VerificationKitTarget{Pin: pin, Title: d.title, Statement: d.criteria[pin.Version][pin.AcceptanceCriterionID]})
	}
	return targets, nil
}

func writeKitProposalError(w http.ResponseWriter, r *http.Request, err error) {
	refusal := kitProposalRefusalOf(err)
	switch {
	case refusal != nil:
		writeJSON(w, refusal.status, map[string]string{"error": refusal.code, "message": refusal.message})
	case errors.Is(err, errKitProposalsUnavailable):
		http.Error(w, err.Error(), http.StatusNotImplemented)
	default:
		writeStoreFailure(w, r, err)
	}
}

// kitProposalRefusalOf gives an error that the caller can act on its code, and
// nil for any other failure.
func kitProposalRefusalOf(err error) *kitProposalRefusal {
	var refusal *kitProposalRefusal
	switch {
	case errors.As(err, &refusal):
		return refusal
	case errors.Is(err, store.ErrVerificationKitProposalInvalid):
		return &kitProposalRefusal{http.StatusBadRequest, "invalid_kit_proposal", err.Error()}
	case errors.Is(err, store.ErrVerificationKitProposalDecided):
		return &kitProposalRefusal{http.StatusConflict, "kit_proposal_decided", "This proposal already has another decision, and nothing changed. Read the proposal again."}
	case errors.Is(err, store.ErrVerificationKitProposalChanged):
		return &kitProposalRefusal{http.StatusConflict, "kit_proposal_changed", "The decision names a different kit than this proposal, and nothing changed. Read the proposal again."}
	case errors.Is(err, store.ErrVerificationKitProposalActor):
		return &kitProposalRefusal{http.StatusForbidden, "person_required", "Only a person can propose or decide a verification kit."}
	case errors.Is(err, store.ErrNotFound):
		return &kitProposalRefusal{http.StatusNotFound, "kit_proposal_not_found", "The verification kit proposal was not found."}
	}
	return nil
}

// kitProposalBody reads one JSON object of strings. It holds every required
// field once, and no field outside both lists.
func kitProposalBody(w http.ResponseWriter, r *http.Request, required []string, optional ...string) (map[string]string, error) {
	invalid := func(format string, args ...any) error {
		return refuseKitProposal(http.StatusBadRequest, "invalid_request", format, args...)
	}
	for name := range r.URL.Query() {
		if name != "workspace_id" {
			return nil, invalid("%s is not a field of this request", name)
		}
	}
	raw, err := readBoundedBody(w, r, kitProposalBodyLimit)
	if err != nil {
		return nil, err
	}
	fields, duplicate, err := strictEnvironmentObject(raw)
	if err != nil {
		return nil, invalid("The body must be one JSON object.")
	}
	if duplicate != "" {
		return nil, invalid("%s appears more than once", duplicate)
	}
	out := map[string]string{}
	for name, value := range fields {
		if !slices.Contains(required, name) && !slices.Contains(optional, name) {
			return nil, invalid("%s is not a field of this request", name)
		}
		var text *string
		if !pairedEscapes(value) || json.Unmarshal(value, &text) != nil || text == nil {
			return nil, invalid("%s must be a string", name)
		}
		out[name] = *text
	}
	for _, name := range required {
		if _, present := out[name]; !present {
			return nil, invalid("%s is required", name)
		}
	}
	return out, nil
}

func kitProposalInput(fields map[string]string) store.VerificationKitProposalInput {
	return store.VerificationKitProposalInput{Repository: fields["repository"], SourceSHA: fields["source_sha"], KitID: fields["kit_id"], KitDigest: fields["kit_digest"], Scenario: fields["scenario"], ExpectedResult: fields["expected_result"]}
}

func (s *Server) postVerificationKitProposal(w http.ResponseWriter, r *http.Request) {
	fields, err := kitProposalBody(w, r, kitProposalFields)
	if err != nil {
		writeKitProposalBodyError(w, r, err)
		return
	}
	proposal, created, err := s.proposeVerificationKit(r.Context(), kitProposalInput(fields))
	if err != nil {
		writeKitProposalError(w, r, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, proposal)
}

// writeKitProposalBodyError keeps the shared answers for an oversized or
// unreadable body.
func writeKitProposalBodyError(w http.ResponseWriter, r *http.Request, err error) {
	if kitProposalRefusalOf(err) == nil {
		writeBodyDecodeError(w, err)
		return
	}
	writeKitProposalError(w, r, err)
}

func (s *Server) listVerificationKitProposals(w http.ResponseWriter, r *http.Request) {
	backend, err := s.kitProposalStore()
	if err != nil {
		writeKitProposalError(w, r, err)
		return
	}
	query := store.VerificationKitProposalQuery{State: store.VerificationKitProposalState(r.URL.Query().Get("state")), Repository: r.URL.Query().Get("repository")}
	limit, offset, err := interviewPageQuery(r)
	for name, values := range r.URL.Query() {
		if !slices.Contains([]string{"state", "repository", "limit", "offset", "workspace_id"}, name) {
			err = errors.New("the request holds an unknown query field")
		} else if len(values) != 1 {
			err = fmt.Errorf("%s appears more than once", name)
		}
	}
	if err == nil && query.State != "" && !query.State.Known() {
		err = errors.New("state must be pending, approved, or rejected")
	}
	if err != nil {
		writeKitProposalError(w, r, refuseKitProposal(http.StatusBadRequest, "invalid_request", "%s", err.Error()))
		return
	}
	query.Limit, query.Offset = limit, offset
	page, err := backend.ListVerificationKitProposals(r.Context(), query)
	if err != nil {
		writeKitProposalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		store.VerificationKitProposalPage
		Limit  int `json:"limit"`
		Offset int `json:"offset"`
	}{page, limit, offset})
}

func (s *Server) getVerificationKitProposal(w http.ResponseWriter, r *http.Request) {
	backend, err := s.kitProposalStore()
	if err != nil {
		writeKitProposalError(w, r, err)
		return
	}
	proposal, err := backend.GetVerificationKitProposal(r.Context(), chi.URLParam(r, "proposal_id"))
	if err != nil {
		writeKitProposalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, proposal)
}

// decideVerificationKitProposal records a person's one decision. The person's
// own credential is the whole authority for it. A request that also names a
// work order, a session or a claim asks to act for an agent, so it is refused.
// No agent tool reaches this act.
func (s *Server) decideVerificationKitProposal(w http.ResponseWriter, r *http.Request) {
	if len(r.Header.Values("X-Conveyor-Client-Token")) > 0 {
		writeKitProposalError(w, r, refuseKitProposal(http.StatusForbidden, "person_required", "A work-order session cannot decide a verification kit proposal."))
		return
	}
	fields, err := kitProposalBody(w, r, []string{"decision", "kit_digest"}, "reason")
	if err != nil {
		writeKitProposalBodyError(w, r, err)
		return
	}
	state, known := map[string]store.VerificationKitProposalState{"approve": store.VerificationKitApproved, "reject": store.VerificationKitRejected}[fields["decision"]]
	if !known {
		writeKitProposalError(w, r, refuseKitProposal(http.StatusBadRequest, "invalid_request", "decision must be approve or reject"))
		return
	}
	proposal, err := s.applyKitDecision(r.Context(), store.VerificationKitDecision{ProposalID: chi.URLParam(r, "proposal_id"), KitDigest: fields["kit_digest"], State: state, Reason: fields["reason"]})
	if err != nil {
		writeKitProposalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, proposal)
}

func (s *Server) applyKitDecision(ctx context.Context, decision store.VerificationKitDecision) (store.VerificationKitProposal, error) {
	backend, err := s.kitProposalStore()
	if err != nil {
		return store.VerificationKitProposal{}, err
	}
	redactor, err := s.mcpReadRedactor(ctx)
	if err != nil {
		return store.VerificationKitProposal{}, err
	}
	decision.Reason, _ = redactor.Redact(decision.Reason)
	// The documents can change while a proposal waits. An approval needs every
	// target to be confirmed still, and a rejection needs none.
	if decision.State == store.VerificationKitApproved {
		proposal, err := backend.GetVerificationKitProposal(ctx, decision.ProposalID)
		if err != nil {
			return store.VerificationKitProposal{}, err
		}
		if proposal.State == store.VerificationKitPending {
			pins := make([]verification.Pin, len(proposal.Targets))
			for i, target := range proposal.Targets {
				pins[i] = target.Pin
			}
			if _, err := s.kitProposalTargets(ctx, pins); err != nil {
				return store.VerificationKitProposal{}, err
			}
		}
	}
	return backend.DecideVerificationKitProposal(ctx, decision)
}

// kitRegistryApproval states whether a person approved exactly this kit
// content. It never affects a kit's status or its selection.
type kitRegistryApproval struct {
	State      string `json:"state"`
	ProposalID string `json:"proposal_id,omitempty"`
}

// applyKitApprovals reads the approvals at request time, so the memo of a
// commit's content never holds a decision.
func (s *Server) applyKitApprovals(ctx context.Context, repository string, kits []kitRegistryKit) error {
	backend, err := s.kitProposalStore()
	if err != nil {
		return nil
	}
	refs := []store.VerificationKitRef{}
	for _, kit := range kits {
		if kit.Digest != "" {
			refs = append(refs, store.VerificationKitRef{KitID: kit.ID, Digest: kit.Digest})
		}
	}
	approved, err := backend.ApprovedVerificationKits(ctx, repository, refs)
	if err != nil {
		return err
	}
	for i := range kits {
		kits[i].Approval = &kitRegistryApproval{State: "not_approved"}
		if proposal, ok := approved[store.VerificationKitRef{KitID: kits[i].ID, Digest: kits[i].Digest}]; ok {
			kits[i].Approval = &kitRegistryApproval{State: string(store.VerificationKitApproved), ProposalID: proposal.ID}
		}
	}
	return nil
}
