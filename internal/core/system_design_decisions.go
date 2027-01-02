package core

import (
	"fmt"
	"path"
	"slices"
	"sort"
	"strings"
)

// DecisionKind tells a routine engineering choice from an architecture choice.
type DecisionKind string

const (
	DecisionStandard     DecisionKind = "standard"
	DecisionArchitecture DecisionKind = "architecture"
)

// DecisionParty names who authored a decision or who owns it now.
type DecisionParty string

const (
	DecisionHuman   DecisionParty = "human"
	DecisionFactory DecisionParty = "factory"
)

// DecisionLifecycle states whether a decision is in effect. It always follows
// from the stored status, so the two can never disagree.
type DecisionLifecycle string

const (
	DecisionPending DecisionLifecycle = "pending"
	DecisionActive  DecisionLifecycle = "active"
	DecisionLapsed  DecisionLifecycle = "lapsed"
)

// LifecycleForDecisionStatus maps a stored status to its effect. A dismissed
// and a replaced decision are both lapsed, and the status keeps the reason.
func LifecycleForDecisionStatus(status DecisionStatus) DecisionLifecycle {
	switch status {
	case DecisionProposed:
		return DecisionPending
	case DecisionConfirmed:
		return DecisionActive
	}
	return DecisionLapsed
}

// IsActive reports whether the decision is authority now: confirmed and not
// replaced. A pinned record from before the lifecycle field judges alike.
func (d Decision) IsActive() bool {
	return d.Status == DecisionConfirmed && d.SupersededBy == ""
}

// BoundToTask reports a factory decision that waits for its own task to merge
// or close. No proposal confirmation can put it into effect earlier.
func (d Decision) BoundToTask() bool {
	return d.AuthorKind == DecisionFactory && d.Status == DecisionProposed
}

// Linked reports whether the decision names a requirement or a code path. A
// repository scope without a path points at no code, so it does not count.
func (d Decision) Linked() bool {
	return len(d.RequirementIDs) > 0 ||
		slices.ContainsFunc(d.Governs, func(scope GovernedScope) bool { return len(scope.Paths) > 0 })
}

// UnlinkedDecisionIDs returns, in number order, each cited decision that is
// active and not linked. A cited ID without a record is left out.
func UnlinkedDecisionIDs(cited []string, decisions []Decision) []string {
	var ids []string
	for _, decision := range decisions {
		if decision.IsActive() && !decision.Linked() && slices.Contains(cited, decision.ID) {
			ids = append(ids, decision.ID)
		}
	}
	SortDecisionIDs(ids)
	return slices.Compact(ids)
}

// Clone returns a decision that shares no slice with d.
func (d Decision) Clone() Decision {
	d.RequirementIDs = slices.Clone(d.RequirementIDs)
	d.Governs = slices.Clone(d.Governs)
	for i := range d.Governs {
		d.Governs[i].Paths = slices.Clone(d.Governs[i].Paths)
	}
	d.Sweep.Entries = slices.Clone(d.Sweep.Entries)
	return d
}

// WithDefaults returns the decision as a live read serves it. A record from
// before these fields is a standard choice that a person wrote and owns, and
// one bounded line of its statement stands in for the missing summary. The stored record and any
// pinned snapshot stay as they were written.
func (d Decision) WithDefaults() Decision {
	d = d.Clone()
	if d.Kind == "" {
		d.Kind = DecisionStandard
	}
	if strings.TrimSpace(d.Summary) == "" {
		d.Summary = DecisionSummary(d.Statement)
	}
	if d.AuthorKind == "" {
		d.AuthorKind = DecisionHuman
	}
	if d.OwnerKind == "" {
		d.OwnerKind = d.AuthorKind
	}
	d.Lifecycle = LifecycleForDecisionStatus(d.Status)
	return d
}

// scoped reports whether the caller used any of the fields that a decision
// from an older client does not know.
func (d Decision) scoped() bool {
	return d.Kind != "" || d.Summary != "" || d.RequirementIDs != nil || d.Governs != nil ||
		d.TargetState != "" || d.TransitionRules != "" || d.RollbackPlan != ""
}

// NormalizeDecision validates a decision that a caller wants to record and
// returns it with its links trimmed, deduplicated and in a stable order. An
// older client sends none of the scope fields, and its decision stays a
// standard one without links. A client that sends any of them must state a
// summary and at least one requirement or code path.
func NormalizeDecision(d Decision) (Decision, error) {
	if err := ValidateDecision(d); err != nil {
		return d, err
	}
	d = d.Clone()
	if !d.scoped() {
		d.Kind = DecisionStandard
		return d, nil
	}
	if d.Kind == "" {
		d.Kind = DecisionStandard
	}
	if d.Kind != DecisionStandard && d.Kind != DecisionArchitecture {
		return d, fmt.Errorf("invalid decision kind %q: use standard or architecture", d.Kind)
	}
	if d.Summary = strings.TrimSpace(d.Summary); d.Summary == "" {
		return d, fmt.Errorf("decision summary must not be blank")
	}
	d.TargetState, d.TransitionRules, d.RollbackPlan = strings.TrimSpace(d.TargetState), strings.TrimSpace(d.TransitionRules), strings.TrimSpace(d.RollbackPlan)
	if d.Kind == DecisionArchitecture {
		// Each section stands in its own field or, as the writing guidance
		// shows it, as text under its heading in the context. A heading alone
		// states nothing.
		written := architectureContextSections(d.Context)
		for index, field := range []struct{ name, text string }{{"target_state", d.TargetState}, {"transition_rules", d.TransitionRules}, {"rollback_plan", d.RollbackPlan}} {
			if heading := architectureSections[index]; field.text == "" && !written[heading] {
				return d, fmt.Errorf("an architecture decision requires %s, or text under a %q heading in its context", field.name, heading)
			}
		}
	} else if d.TargetState != "" || d.TransitionRules != "" || d.RollbackPlan != "" {
		return d, fmt.Errorf("only an architecture decision takes target_state, transition_rules, or rollback_plan")
	}
	links, err := NormalizeDecisionLinks(d.Links())
	if err != nil {
		return d, err
	}
	d.RequirementIDs, d.Governs = links.RequirementIDs, links.Governs
	return d, nil
}

// DecisionLinks names what a decision governs: the requirements and the code
// paths that deliver it to a task. A person can replace them on a decision in
// effect without writing a new decision.
type DecisionLinks struct {
	RequirementIDs []string        `json:"requirement_ids"`
	Governs        []GovernedScope `json:"governs"`
}

// Links returns a copy of the decision's requirements and code paths.
func (d Decision) Links() DecisionLinks {
	d = d.Clone()
	return DecisionLinks{RequirementIDs: d.RequirementIDs, Governs: d.Governs}
}

// Equal reports whether both hold the same links. A nil and an empty list are
// the same link set.
func (l DecisionLinks) Equal(other DecisionLinks) bool {
	if !slices.Equal(l.RequirementIDs, other.RequirementIDs) || len(l.Governs) != len(other.Governs) {
		return false
	}
	for i := range l.Governs {
		if l.Governs[i].Repository != other.Governs[i].Repository || !slices.Equal(l.Governs[i].Paths, other.Governs[i].Paths) {
			return false
		}
	}
	return true
}

// NormalizeDecisionLinks validates the links of a decision and returns them
// trimmed, deduplicated and in a stable order. It checks only their shape. The
// store checks that each requirement and repository exists in the workspace.
// A decision must keep at least one link, because an unlinked decision reaches
// no task once the System Designs that cite it retire.
func NormalizeDecisionLinks(links DecisionLinks) (DecisionLinks, error) {
	var out DecisionLinks
	var err error
	if out.RequirementIDs, err = normalizeDecisionRequirements(links.RequirementIDs); err != nil {
		return DecisionLinks{}, err
	}
	if out.Governs, err = normalizeDecisionScopes(links.Governs); err != nil {
		return DecisionLinks{}, err
	}
	if len(out.RequirementIDs) == 0 && len(out.Governs) == 0 {
		return DecisionLinks{}, fmt.Errorf("a decision must name at least one requirement or code path that it governs")
	}
	return out, nil
}

func normalizeDecisionRequirements(ids []string) ([]string, error) {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if !systemDesignIDPattern.MatchString(id) {
			return nil, fmt.Errorf("decision requirement id %q is not a requirement document id", id)
		}
		out = append(out, id)
	}
	sort.Strings(out)
	out = slices.Compact(out)
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// normalizeDecisionScopes applies the path rules of a System Design's governed
// scope. Unlike a design, a decision may repeat a repository or a path, which
// merge here, and it may not declare an empty path list, because its scope is a
// link and a link to nothing says nothing.
func normalizeDecisionScopes(scopes []GovernedScope) ([]GovernedScope, error) {
	byRepository := map[string][]string{}
	for _, scope := range scopes {
		repository := strings.TrimSpace(scope.Repository)
		if repository == "" || strings.ContainsAny(repository, "/\\") {
			return nil, fmt.Errorf("governed repository must be a configured repository name")
		}
		if len(scope.Paths) == 0 {
			return nil, fmt.Errorf("governed repository %q must name at least one path", repository)
		}
		for _, raw := range scope.Paths {
			glob, err := normalizeGovernedGlob(raw)
			if err != nil {
				return nil, err
			}
			if strings.HasSuffix(glob, "/..") {
				return nil, fmt.Errorf("governed path %q must be repository-relative", glob)
			}
			if _, err = CompileGovernedPath(glob); err != nil {
				return nil, fmt.Errorf("invalid governed path glob %q: %w", glob, err)
			}
			byRepository[repository] = append(byRepository[repository], glob)
		}
	}
	if len(byRepository) == 0 {
		return nil, nil
	}
	out := make([]GovernedScope, 0, len(byRepository))
	for repository, paths := range byRepository {
		sort.Strings(paths)
		out = append(out, GovernedScope{Repository: repository, Paths: slices.Compact(paths)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Repository < out[j].Repository })
	return out, nil
}

// normalizeGovernedGlob checks one repository-relative path glob. System
// Designs and decisions share it, so one path means the same in both.
func normalizeGovernedGlob(glob string) (string, error) {
	glob = strings.TrimSpace(strings.ReplaceAll(glob, "\\", "/"))
	if glob == "" || strings.HasPrefix(glob, "/") || glob == ".." || strings.HasPrefix(glob, "../") || strings.Contains(glob, "/../") {
		return "", fmt.Errorf("governed path %q must be repository-relative", glob)
	}
	if strings.ContainsAny(glob, "[]") {
		return "", fmt.Errorf("governed path glob %q uses unsupported character-class syntax", glob)
	}
	if _, err := path.Match(strings.ReplaceAll(glob, "**", "*"), "validation"); err != nil {
		return "", fmt.Errorf("invalid governed path glob %q: %w", glob, err)
	}
	return glob, nil
}

// MatchesQuery reports whether the lowercase query occurs in the decision's
// ID, statement, summary, or one of its links.
func (d Decision) MatchesQuery(query string) bool {
	fields := append([]string{d.ID, d.Statement, d.Summary}, d.RequirementIDs...)
	for _, scope := range d.Governs {
		fields = append(append(fields, scope.Repository), scope.Paths...)
	}
	return slices.ContainsFunc(fields, func(field string) bool { return strings.Contains(strings.ToLower(field), query) })
}

// DecisionMode states which decisions the factory can make by itself.
type DecisionMode string

const (
	DecisionModeAsk         DecisionMode = "ask"
	DecisionModeAuto        DecisionMode = "auto"
	DecisionModeProductOnly DecisionMode = "product_only"
)

// DecisionModes holds the mode set at each level. An empty level sets none.
type DecisionModes struct {
	Task, Crate, Workspace DecisionMode
}

// Effective returns the mode that applies: the task's, then the crate's, then
// the workspace's. Nothing set, or a value this build does not know, is Ask,
// so an unreadable setting never widens what the factory can do.
func (m DecisionModes) Effective() DecisionMode {
	for _, mode := range []DecisionMode{m.Task, m.Crate, m.Workspace} {
		switch mode {
		case "":
			continue
		case DecisionModeAuto, DecisionModeProductOnly:
			return mode
		}
		return DecisionModeAsk
	}
	return DecisionModeAsk
}

// DecisionStop names an effect that always needs a person, in every mode.
type DecisionStop string

const (
	DecisionStopRequirement  DecisionStop = "requirement_change"
	DecisionStopCost         DecisionStop = "cost"
	DecisionStopDataAccess   DecisionStop = "data_access"
	DecisionStopIrreversible DecisionStop = "irreversible_act"
	DecisionStopHumanOwned   DecisionStop = "human_decision"
)

// DecisionPolicy is what trusted server code knows about one factory decision.
// The zero value permits nothing.
type DecisionPolicy struct {
	Modes DecisionModes
	// SafetyAssessed is true only when the stops were looked for. Stops then
	// lists the ones that were found.
	SafetyAssessed bool
	Stops          []DecisionStop
	// SafetyGap names the evidence that was missing when SafetyAssessed is
	// false, so an author can supply it.
	SafetyGap string
}

// Refusal states why the factory cannot make a decision of this kind, or
// returns an empty string when it can.
func (p DecisionPolicy) Refusal(kind DecisionKind) string {
	switch p.Modes.Effective() {
	case DecisionModeAuto:
		if kind != DecisionStandard && kind != "" {
			return "auto mode needs a person for an architecture decision"
		}
	case DecisionModeProductOnly:
	default:
		return "ask mode needs a person for every decision"
	}
	if len(p.Stops) > 0 {
		reasons := make([]string, len(p.Stops))
		for i, stop := range p.Stops {
			if reasons[i] = decisionStopReasons[stop]; reasons[i] == "" {
				reasons[i] = "it has the effect " + string(stop)
			}
		}
		return "the decision needs a person because " + strings.Join(reasons, ", and ")
	}
	if !p.SafetyAssessed {
		reason := "the decision was not checked for effects that need a person"
		if p.SafetyGap != "" {
			reason += ": " + p.SafetyGap
		}
		return reason
	}
	return ""
}

// ModePermits reports whether the mode alone allows a decision of this kind.
func (m DecisionModes) ModePermits(kind DecisionKind) bool {
	switch m.Effective() {
	case DecisionModeAuto:
		return kind == DecisionStandard || kind == ""
	case DecisionModeProductOnly:
		return true
	}
	return false
}
