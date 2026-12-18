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
