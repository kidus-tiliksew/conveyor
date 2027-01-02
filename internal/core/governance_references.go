package core

import (
	"bytes"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	// DecisionSummaryMaxRunes and DecisionSummaryMaxBytes bound one decision
	// summary, visible ellipsis included, so multibyte statements cannot
	// multiply the list's size (req-design-delivery AC-1.3; DEC-103).
	DecisionSummaryMaxRunes = 240
	DecisionSummaryMaxBytes = 240

	decisionSummaryEllipsis = "…"
)

// GovernanceDesignGroup names why a design is listed on a work order. The
// groups render in declaration order (req-design-delivery AC-1.2).
type GovernanceDesignGroup string

const (
	GovernanceDesignAttached   GovernanceDesignGroup = "attached"
	GovernanceDesignDiffScoped GovernanceDesignGroup = "diff_scoped"
	GovernanceDesignRepository GovernanceDesignGroup = "repository"
)

// GovernanceDesignReference names one design version without its body.
type GovernanceDesignReference struct {
	ID                 string                `json:"id"`
	Title              string                `json:"title"`
	Version            int                   `json:"version"`
	Group              GovernanceDesignGroup `json:"group,omitempty"`
	PinnedAtAttachment bool                  `json:"pinned_at_attachment,omitempty"`
	Archived           bool                  `json:"archived,omitempty"`
	SupersededBy       []string              `json:"superseded_by,omitempty"`
	Source             string                `json:"source,omitempty"`
	MatchingPaths      []string              `json:"matching_paths,omitempty"`
}

// GovernanceDecisionReference names one decision without its record. Only a
// confirmed decision carries a summary; a superseded one keeps the identity
// and status its citation diagnostics need and is never active authority.
type GovernanceDecisionReference struct {
	ID           string         `json:"id"`
	Status       DecisionStatus `json:"status"`
	Summary      string         `json:"summary,omitempty"`
	SupersededBy string         `json:"superseded_by,omitempty"`
}

// GovernanceReferences is the outbound list a work order delivers in place of
// GovernanceSnapshot, which stays complete on the server for verdict
// validation and freshness comparison (req-design-delivery REQ-1; DEC-103).
type GovernanceReferences struct {
	Designs        []GovernanceDesignReference   `json:"designs"`
	Decisions      []GovernanceDecisionReference `json:"decisions"`
	SkippedDesigns []GovernanceSkippedDesign     `json:"skipped_designs,omitempty"`
}

// GovernanceSkippedDesign is one design a submitting session skipped, without
// its body (req-task-centric-delivery AC-6.2, AC-6.3).
type GovernanceSkippedDesign struct {
	ID            string   `json:"id"`
	Version       int      `json:"version"`
	MatchingPaths []string `json:"matching_paths,omitempty"`
	Reason        string   `json:"reason,omitempty"`
	WorkOrderID   string   `json:"work_order_id,omitempty"`
}

// GovernanceDesignProvenance is what a task's attachment history says about
// its designs: operator or intake attachments in attachment order, the
// designs a submission attached because its diff reached them, matching paths
// for those diff-derived attachments, and the latest skip per design ID
// (req-task-centric-delivery AC-6.3; req-design-delivery AC-1.2).
type GovernanceDesignProvenance struct {
	Attached      []string
	DiffScoped    []string
	MatchingPaths map[string][]string
	Skipped       []GovernanceSkippedDesign
}

// DecisionSummary derives the deterministic one-line summary of a decision
// statement: whitespace is normalized, and a statement over the bound is cut
// at a code point with a visible ellipsis counted within both bounds
// (req-design-delivery AC-1.3).
func DecisionSummary(statement string) string {
	line := strings.Join(strings.Fields(strings.ToValidUTF8(statement, "\uFFFD")), " ")
	if len(line) <= DecisionSummaryMaxBytes && utf8.RuneCountInString(line) <= DecisionSummaryMaxRunes {
		return line
	}
	keepBytes := DecisionSummaryMaxBytes - len(decisionSummaryEllipsis)
	keepRunes := DecisionSummaryMaxRunes - utf8.RuneCountInString(decisionSummaryEllipsis)
	cut, runes := 0, 0
	for index := range line {
		if index > keepBytes || runes > keepRunes {
			break
		}
		cut = index
		runes++
	}
	return strings.TrimRight(line[:cut], " ") + decisionSummaryEllipsis
}

// ProjectGovernanceReferences builds the delivered list from a snapshot and
// never writes to it. Versions come from the snapshot, so a pinned order names
// its pins. Attached designs keep attachment order and win an overlap; the
// other groups sort by ID. A design in diffScoped or covered by changedPaths
// is diff-scoped; with neither, that group is absent. A skipped design stays
// in the repository group and is listed in skipped_designs
// (req-design-delivery AC-1.2, AC-1.4; req-task-centric-delivery AC-6.2).
func ProjectGovernanceReferences(snapshot GovernanceSnapshot, repository string, provenance GovernanceDesignProvenance, changedPaths []string) GovernanceReferences {
	skippedIDs := make(map[string]bool, len(provenance.Skipped))
	for _, item := range provenance.Skipped {
		skippedIDs[item.ID] = true
	}
	inDiff := make(map[string]bool, len(provenance.DiffScoped))
	for _, id := range provenance.DiffScoped {
		inDiff[id] = true
	}
	for _, match := range ResolveGovernedDesigns(snapshot.Designs, repository, changedPaths) {
		if skippedIDs[match.Design.ID] {
			continue
		}
		inDiff[match.Design.ID] = true
	}
	diffScoped := make(map[string]bool, len(provenance.DiffScoped))
	for _, id := range provenance.DiffScoped {
		diffScoped[id] = true
	}
	attachedRank := make(map[string]int, len(provenance.Attached))
	for _, id := range provenance.Attached {
		if _, seen := attachedRank[id]; !seen {
			attachedRank[id] = len(attachedRank)
		}
	}
	designs := make([]GovernanceDesignReference, 0, len(snapshot.Designs))
	seen := make(map[string]bool, len(snapshot.Designs))
	for _, design := range snapshot.Designs {
		if seen[design.ID] {
			continue
		}
		seen[design.ID] = true
		group := GovernanceDesignRepository
		if _, attached := attachedRank[design.ID]; attached {
			group = GovernanceDesignAttached
		} else if inDiff[design.ID] {
			group = GovernanceDesignDiffScoped
		}
		reference := GovernanceDesignReference{ID: design.ID, Title: design.Title, Version: design.Version, Group: group,
			PinnedAtAttachment: design.PinnedAtAttachment, Archived: design.Archived, SupersededBy: append([]string(nil), design.SupersededBy...)}
		if diffScoped[design.ID] {
			reference.Source = SubmissionGovernanceSource
			reference.MatchingPaths = append([]string(nil), provenance.MatchingPaths[design.ID]...)
		}
		designs = append(designs, reference)
	}
	groupRank := map[GovernanceDesignGroup]int{GovernanceDesignAttached: 0, GovernanceDesignDiffScoped: 1, GovernanceDesignRepository: 2}
	sort.SliceStable(designs, func(i, j int) bool {
		left, right := designs[i], designs[j]
		if left.Group != right.Group {
			return groupRank[left.Group] < groupRank[right.Group]
		}
		if left.Group == GovernanceDesignAttached {
			return attachedRank[left.ID] < attachedRank[right.ID]
		}
		return left.ID < right.ID
	})
	decisions := make([]GovernanceDecisionReference, 0, len(snapshot.Decisions))
	for _, decision := range sortedGovernanceDecisions(snapshot.Decisions) {
		reference := GovernanceDecisionReference{ID: decision.ID, Status: decision.Status, SupersededBy: decision.SupersededBy}
		if decision.Status == DecisionConfirmed {
			reference.Summary = DecisionSummary(decision.Statement)
		}
		decisions = append(decisions, reference)
	}
	skipped := make([]GovernanceSkippedDesign, 0, len(provenance.Skipped))
	covered := map[string]bool{}
	if changedPaths != nil {
		for _, match := range ResolveGovernedDesigns(snapshot.Designs, repository, changedPaths) {
			covered[match.Design.ID] = true
		}
	}
	for _, item := range provenance.Skipped {
		if changedPaths != nil && !covered[item.ID] {
			continue
		}
		skipped = append(skipped, GovernanceSkippedDesign{
			ID:            item.ID,
			Version:       item.Version,
			MatchingPaths: append([]string(nil), item.MatchingPaths...),
			Reason:        item.Reason,
			WorkOrderID:   item.WorkOrderID,
		})
	}
	if len(skipped) == 0 {
		skipped = nil
	}
	return GovernanceReferences{Designs: designs, Decisions: decisions, SkippedDesigns: skipped}
}

// GovernanceReferencePin is the part of a pinned GovernanceSnapshot that
// ProjectGovernanceReferences reads without changed paths: each design's ID,
// title, version, attachment pin, archive flag, and successors, and each
// decision's ID, status, statement, and successor, in snapshot order. It
// carries no design body, category, governed scope, decision rationale, or
// retired proposal evidence, and its slices are never nil. A durable backend
// projects exactly these fields in its own read, so a claim or renewal
// response lists the pinned documents without the snapshot body leaving the
// database (component-work-orders invariants 23 and 24).
func GovernanceReferencePin(snapshot GovernanceSnapshot) GovernanceSnapshot {
	pin := GovernanceSnapshot{Designs: make([]GovernanceDesignContext, 0, len(snapshot.Designs)), Decisions: make([]Decision, 0, len(snapshot.Decisions))}
	for _, design := range snapshot.Designs {
		pin.Designs = append(pin.Designs, GovernanceDesignContext{ID: design.ID, Title: design.Title, Version: design.Version, PinnedAtAttachment: design.PinnedAtAttachment, Archived: design.Archived, SupersededBy: append([]string(nil), design.SupersededBy...)})
	}
	for _, decision := range snapshot.Decisions {
		pin.Decisions = append(pin.Decisions, Decision{ID: decision.ID, Status: decision.Status, Statement: decision.Statement, SupersededBy: decision.SupersededBy})
	}
	return pin
}

// GovernanceEventReferences is the identity-only list a new work_order.claimed
// or work_order.updated event carries: IDs, titles, versions, and statuses,
// with no summary, so a pinned order's events stay small. Events hold no
// attachment history, so designs sort by ID without groups. The persisted
// snapshot, named by its digest, stays the authority source.
func GovernanceEventReferences(snapshot GovernanceSnapshot) GovernanceReferences {
	designs := make([]GovernanceDesignReference, 0, len(snapshot.Designs))
	for _, design := range snapshot.Designs {
		designs = append(designs, GovernanceDesignReference{ID: design.ID, Title: design.Title, Version: design.Version})
	}
	sort.Slice(designs, func(i, j int) bool { return designs[i].ID < designs[j].ID })
	decisions := make([]GovernanceDecisionReference, 0, len(snapshot.Decisions))
	for _, decision := range sortedGovernanceDecisions(snapshot.Decisions) {
		decisions = append(decisions, GovernanceDecisionReference{ID: decision.ID, Status: decision.Status, SupersededBy: decision.SupersededBy})
	}
	return GovernanceReferences{Designs: designs, Decisions: decisions}
}

// ClaimDecisionReadNote tells an MCP session how to read a decision that a
// list leaves out. The claim response and the instructions share the text, so
// the two cannot give different advice.
const ClaimDecisionReadNote = "Use list_decisions to find decisions. Use get_decision with an ID for the full record. Pass include_history: true for a superseded decision. A Companion connection passes this order's work_order_id and session_id, and it reads only active decisions."

// UnlistedDecisionNote is the note of a renewal, an acknowledgement, or a
// refresh, which list no decision.
const UnlistedDecisionNote = "The claim response and get_work_order instructions list cited decisions. " + ClaimDecisionReadNote

// UnsavedDecisionNote replaces both notes for a claim that an older server
// made. That claim saved no list, which differs from a saved empty list.
const UnsavedDecisionNote = ClaimDecisionReadNote + " This claim predates saved lists."

// QueuedDecisionNote is the note of a preview of an order that nobody has
// claimed. Only a claim selects decisions.
const QueuedDecisionNote = ClaimDecisionReadNote + " No claim has saved a list for this order yet."

// InProcessDecisionNote is the note of a model call that has no tools.
const InProcessDecisionNote = "This call cannot read other decisions."

// SelectClaimDecisionIDs returns the decisions that one claim lists: those
// that the task body, the approved plan, or a listed attached or
// diff-covering design names as a whole ID. A design that only governs the
// repository does not count, because every task of the repository lists it. An
// ID outside the snapshot's authority is left out. The order is the order the
// instructions print: confirmed decisions, then superseded ones, each in the
// order of the full list. The result is never nil, so a claim that cites
// nothing differs from a claim that saved no list.
func SelectClaimDecisionIDs(snapshot GovernanceSnapshot, designs []GovernanceDesignReference, body, plan string) []string {
	cited := map[string]bool{}
	cite := func(text string) {
		for _, id := range DecisionTokens(text) {
			cited[id] = true
		}
	}
	cite(body)
	cite(plan)
	type version struct {
		id      string
		version int
	}
	counted := map[version]bool{}
	for _, design := range designs {
		if design.Group == GovernanceDesignAttached || design.Group == GovernanceDesignDiffScoped {
			counted[version{design.ID, design.Version}] = true
		}
	}
	for _, design := range snapshot.Designs {
		if counted[version{design.ID, design.Version}] {
			cite(design.Content)
		}
	}
	selected := []string{}
	for _, status := range []DecisionStatus{DecisionConfirmed, DecisionSuperseded} {
		for _, decision := range sortedGovernanceDecisions(snapshot.Decisions) {
			if decision.Status == status && cited[decision.ID] {
				selected = append(selected, decision.ID)
			}
		}
	}
	return selected
}

// ParentItemDescriptor describes the text that lineage context takes from a
// child task's parent plan. A claim saves it, so a later refresh can compare
// the context without reading the plan again. Present is false when the parent
// plan version does not exist, which is a different fact from a claim that
// saved no descriptor.
type ParentItemDescriptor struct {
	Present    bool
	Digest     string
	Bytes      int
	FenceBytes int
}

// ClaimDelivery is what one claim saves for the attempt it starts: the
// decisions it lists, the designs that only the review diff put in the
// diff-covering group, and the parent plan descriptor. It holds IDs and sizes
// and no document text.
type ClaimDelivery struct {
	SelectedIDs   []string
	DiffDesignIDs []string
	Parent        ParentItemDescriptor
}

// Clone copies the record, so a caller cannot change the saved one.
func (d ClaimDelivery) Clone() ClaimDelivery {
	d.SelectedIDs = append([]string{}, d.SelectedIDs...)
	d.DiffDesignIDs = append([]string{}, d.DiffDesignIDs...)
	return d
}

// ClaimDeliveryInputs are the texts and paths that the service read for one
// claim. They never come from the client. Live is the authority of an
// implement claim, which pins none. A review or verify claim selects from the
// pin that the store keeps, so it sends none.
type ClaimDeliveryInputs struct {
	Body         string
	Plan         string
	Repository   string
	Provenance   GovernanceDesignProvenance
	ChangedPaths []string
	Live         *GovernanceSnapshot
	Parent       ParentItemDescriptor
	// Skipped is set when the order was not claimable at the service's read,
	// so the service read nothing and expects the store to refuse.
	Skipped bool
}

// PreparedClaimDelivery is what a committed claim answers with: its saved
// record and, for a stage that lists documents, the full references that the
// record selects from.
type PreparedClaimDelivery struct {
	ClaimDelivery
	References *GovernanceReferences
}

// GovernanceView is what one response or one set of instructions shows of an
// order's authority. It is built for delivery only. The pinned snapshot keeps
// every decision, and verdicts are checked against that snapshot. Its count
// and its note are always present, so a reader can tell a short list from a
// complete one.
type GovernanceView struct {
	GovernanceReferences
	OmittedDecisionCount int    `json:"omitted_decision_count"`
	DecisionListNote     string `json:"decision_list_note"`
	hasDecisions         bool
	selected             bool
}

// HasDecisions reports whether the authority behind the view holds a confirmed
// or superseded decision, listed or not.
func (v GovernanceView) HasDecisions() bool { return v.hasDecisions }

// Selected reports whether the view shows a saved selection. An empty selection
// means that nothing is cited. A view without a selection cannot say that.
func (v GovernanceView) Selected() bool { return v.selected }

// CitedDecisionView lists the selected decisions of the full references in the
// selection's order and counts the confirmed ones that it leaves out.
func CitedDecisionView(references GovernanceReferences, selected []string, note string) GovernanceView {
	byID := make(map[string]GovernanceDecisionReference, len(references.Decisions))
	omitted := 0
	for _, decision := range references.Decisions {
		byID[decision.ID] = decision
		if decision.Status == DecisionConfirmed {
			omitted++
		}
	}
	view := GovernanceView{GovernanceReferences: references, DecisionListNote: note, hasDecisions: len(references.Decisions) > 0, selected: true}
	view.Decisions = make([]GovernanceDecisionReference, 0, len(selected))
	// The saved order is kept inside each status. A decision that was
	// superseded after the claim moves behind the confirmed ones, because it
	// is no longer active authority.
	for _, confirmed := range []bool{true, false} {
		for _, id := range selected {
			decision, ok := byID[id]
			if !ok || (decision.Status == DecisionConfirmed) != confirmed {
				continue
			}
			view.Decisions = append(view.Decisions, decision)
			if confirmed {
				omitted--
			}
		}
	}
	view.OmittedDecisionCount = omitted
	return view
}

// FullDecisionView lists every decision of the references.
func FullDecisionView(references GovernanceReferences, note string) GovernanceView {
	ids := make([]string, 0, len(references.Decisions))
	for _, decision := range references.Decisions {
		ids = append(ids, decision.ID)
	}
	return CitedDecisionView(references, ids, note)
}

// WithRecordedDiffGroup moves the designs that a review claim found through its
// diff from the repository group to the diff-covering group. A renewal has no
// diff to read, so it takes the group from the claim's record.
func WithRecordedDiffGroup(references GovernanceReferences, diffDesignIDs []string) GovernanceReferences {
	recorded := make(map[string]bool, len(diffDesignIDs))
	for _, id := range diffDesignIDs {
		recorded[id] = true
	}
	var before, diff, repository []GovernanceDesignReference
	for _, design := range references.Designs {
		switch {
		case design.Group == GovernanceDesignDiffScoped:
			diff = append(diff, design)
		case design.Group == GovernanceDesignRepository && recorded[design.ID]:
			design.Group = GovernanceDesignDiffScoped
			diff = append(diff, design)
		case design.Group == GovernanceDesignRepository:
			repository = append(repository, design)
		default:
			before = append(before, design)
		}
	}
	sort.SliceStable(diff, func(i, j int) bool { return diff[i].ID < diff[j].ID })
	references.Designs = append(append(append([]GovernanceDesignReference{}, before...), diff...), repository...)
	return references
}

// UnlistedDecisionView lists no decision and counts every confirmed one.
// Decisions is an empty list and not nil, so its JSON is [] and never null.
func UnlistedDecisionView(references GovernanceReferences, confirmed int, hasDecisions bool, note string) GovernanceView {
	references.Decisions = []GovernanceDecisionReference{}
	return GovernanceView{GovernanceReferences: references, OmittedDecisionCount: confirmed, DecisionListNote: note, hasDecisions: hasDecisions}
}

// ConfirmedDecisionCount counts the confirmed decisions of the references.
func (r GovernanceReferences) ConfirmedDecisionCount() int {
	count := 0
	for _, decision := range r.Decisions {
		if decision.Status == DecisionConfirmed {
			count++
		}
	}
	return count
}

func sortedGovernanceDecisions(decisions []Decision) []Decision {
	sorted := append([]Decision(nil), decisions...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].ID < sorted[j].ID })
	return sorted
}

// OutboundWorkOrder is the order as a response carries it: the pinned snapshot
// bodies stay on the server, and the digest still names them. The copy shares
// nothing it changes, so the caller's order keeps its pins (DEC-103).
func OutboundWorkOrder(order WorkOrder) WorkOrder {
	order.GovernanceSnapshot = nil
	order.ServedRequirementSnapshot = nil
	return order
}

// OutboundContextFreshness keeps the digests, revisions, and comparison a
// client needs and drops the current authority references, which would list
// every design a second time. Prior references stay only where they differ
// from the current ones, so a detected change still names what moved.
func OutboundContextFreshness(freshness ContextFreshness) ContextFreshness {
	current := make(map[string]bool, len(freshness.Snapshot.AuthorityReferences))
	for _, reference := range freshness.Snapshot.AuthorityReferences {
		current[reference] = true
	}
	var prior []string
	for _, reference := range freshness.PriorAuthorityReferences {
		if !current[reference] {
			prior = append(prior, reference)
		}
	}
	freshness.PriorAuthorityReferences = prior
	freshness.Snapshot.AuthorityReferences = nil
	return freshness
}

// AppendJSONObjectField adds one rendered `"key":value` to a JSON object. A
// payload that is not an object is returned unchanged.
func AppendJSONObjectField(payload []byte, field string) []byte {
	trimmed := bytes.TrimRight(payload, " \n")
	if len(trimmed) < 2 || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		return payload
	}
	separator := ","
	if len(bytes.TrimSpace(trimmed[1:len(trimmed)-1])) == 0 {
		separator = ""
	}
	extended := append([]byte(nil), trimmed[:len(trimmed)-1]...)
	extended = append(extended, separator...)
	extended = append(extended, field...)
	return append(extended, '}')
}

// DiffChangedPaths reads the changed paths from a unified diff's file headers,
// so a review order's list can apply the governed-scope resolver to the diff
// it already holds. Hunk bodies are skipped, because a changed line can look
// like a header. Git C-quotes a path holding a tab, quote, backslash, or
// non-ASCII byte; quoted names are decoded.
func DiffChangedPaths(diff string) []string {
	seen := map[string]bool{}
	add := func(raw, prefix string) {
		path, ok := decodeDiffPath(raw, prefix)
		if ok && path != "" {
			seen[path] = true
		}
	}
	inHeader := false
	for _, line := range strings.Split(diff, "\n") {
		switch {
		case strings.HasPrefix(line, "diff --git "):
			inHeader = true
			rest := strings.TrimPrefix(line, "diff --git ")
			if strings.HasPrefix(rest, `"`) {
				if first, err := strconv.QuotedPrefix(rest); err == nil {
					add(first, "a/")
					add(strings.TrimPrefix(rest[len(first):], " "), "b/")
				}
			} else if plain := strings.TrimPrefix(rest, "a/"); plain != rest {
				if half := (len(plain) - len(" b/")) / 2; half > 0 && plain[half:] == " b/"+plain[:half] {
					add(plain[:half], "")
				}
			}
		case strings.HasPrefix(line, "@@"):
			inHeader = false
		case !inHeader:
		case strings.HasPrefix(line, "--- "):
			add(strings.TrimPrefix(line, "--- "), "a/")
		case strings.HasPrefix(line, "+++ "):
			add(strings.TrimPrefix(line, "+++ "), "b/")
		case strings.HasPrefix(line, "rename from "):
			add(strings.TrimPrefix(line, "rename from "), "")
		case strings.HasPrefix(line, "rename to "):
			add(strings.TrimPrefix(line, "rename to "), "")
		}
	}
	paths := make([]string, 0, len(seen))
	for path := range seen {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	return paths
}

// decodeDiffPath unquotes one header name and removes its side prefix. It
// refuses /dev/null, a name without the prefix, and a malformed quoted name.
func decodeDiffPath(raw, prefix string) (string, bool) {
	return DecodeDiffPath(raw, prefix)
}

// DecodeDiffPath unquotes one diff header name and removes its side prefix.
// It refuses /dev/null, a name without the prefix, and a malformed quoted
// name. The review change summary uses it, so the summary and
// DiffChangedPaths decode a path the same way.
func DecodeDiffPath(raw, prefix string) (string, bool) {
	path := raw
	if strings.HasPrefix(raw, `"`) {
		decoded, err := strconv.Unquote(raw)
		if err != nil {
			return "", false
		}
		path = decoded
	} else {
		// Git appends a trailing tab to unquoted ---/+++ header paths that
		// contain spaces, while paths containing a literal tab are C-quoted.
		path = strings.TrimSuffix(raw, "\t")
	}
	if path == "/dev/null" || !strings.HasPrefix(path, prefix) {
		return "", false
	}
	return strings.TrimPrefix(path, prefix), true
}
