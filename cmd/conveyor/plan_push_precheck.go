package main

// Read-only pre-checks for `conveyor plan push` (feature-local-planning-drafts
// LP-5 pre-check table; req-local-planning AC-3.2, AC-3.8, AC-3.11, AC-3.12,
// AC-3.15). Every rule reads the factory and posts nothing; any refusal stops
// the whole layer before its first post.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/pipeline"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

var planDecisionTokenPattern = regexp.MustCompile(`\bDEC-[1-9][0-9]*\b`)

// planRuleDesignCreation names the confirmed criterion that ends new designs.
const planRuleDesignCreation = "req-task-authority-boundary REQ-6"

// planIntakeKeyLimit is the factory's intake key bound
// (conveyor:internal/httpapi/task_intake.go#createTaskRecord).
const planIntakeKeyLimit = 200

func (p *planPusher) refuse(itemID, rule, format string, args ...any) {
	p.refusals = append(p.refusals, PlanDiagnostic{ItemID: itemID, Rule: rule, Reason: fmt.Sprintf(format, args...)})
}

// loadRequirements lists every requirement, archived ones included, once.
func (p *planPusher) loadRequirements(ctx context.Context) (map[string]core.Requirement, error) {
	if p.requirements != nil {
		return p.requirements, nil
	}
	listed, err := p.api.requirements(ctx)
	if err != nil {
		return nil, fmt.Errorf("list requirements: %w", err)
	}
	p.requirements = map[string]core.Requirement{}
	for _, requirement := range listed {
		p.requirements[requirement.ID] = requirement
	}
	return p.requirements, nil
}

// loadSystemDesigns lists every System Design document, archived ones
// included, once.
func (p *planPusher) loadSystemDesigns(ctx context.Context) (map[string]core.SystemDesign, error) {
	if p.designs != nil {
		return p.designs, nil
	}
	listed, err := p.api.systemDesigns(ctx)
	if err != nil {
		return nil, fmt.Errorf("list system designs: %w", err)
	}
	p.designs = map[string]core.SystemDesign{}
	for _, design := range listed {
		p.designs[design.ID] = design
	}
	return p.designs, nil
}

// loadDecisions lists every decision. refresh rereads the listing, which a
// decision ID collision needs (LP-5 decision row).
func (p *planPusher) loadDecisions(ctx context.Context, refresh bool) (map[string]core.Decision, error) {
	if p.decisions != nil && !refresh {
		return p.decisions, nil
	}
	listed, err := p.api.decisions(ctx)
	if err != nil {
		return nil, fmt.Errorf("list decisions: %w", err)
	}
	p.decisions = map[string]core.Decision{}
	for _, decision := range listed {
		p.decisions[decision.ID] = decision
		if number, ok := planDecisionNumber(decision.ID); ok && number > p.highestDecision {
			p.highestDecision = number
		}
	}
	return p.decisions, nil
}

func planDecisionNumber(id string) (int, bool) {
	if !planDecisionIDPattern.MatchString(id) {
		return 0, false
	}
	var number int
	if _, err := fmt.Sscanf(id, "DEC-%d", &number); err != nil {
		return 0, false
	}
	return number, true
}

// checkEarlierLayers applies AC-3.8 and AC-3.14: every item of an earlier
// layer that is still in the draft and cited by an item in the requested layer
// is posted and confirmed. Uncited earlier-layer items and removed items do not
// block the requested layer.
func (p *planPusher) checkEarlierLayers(ctx context.Context, rank int) error {
	earlierByID := map[string]PlanItem{}
	var earlierIDs []string
	for _, item := range p.draft.Items {
		if planLayerRank(item.Layer) < rank {
			earlierByID[item.ID] = item
			earlierIDs = append(earlierIDs, item.ID)
		}
	}
	if len(earlierByID) == 0 {
		return nil
	}
	sort.Strings(earlierIDs)

	cited := map[string]bool{}
	for _, item := range p.draft.Items {
		if planLayerRank(item.Layer) != rank {
			continue
		}
		text := planCitationText(item)
		for _, id := range planDraftLocalCitations(text) {
			if _, ok := earlierByID[id]; ok {
				cited[id] = true
			}
		}
		for _, match := range planRequirementDocPattern.FindAllStringIndex(text, -1) {
			if planTokenBoundary(text, match[0], match[1]) {
				id := text[match[0]:match[1]]
				if _, ok := earlierByID[id]; ok {
					cited[id] = true
				}
			}
		}
		for _, id := range planHeldTokens(text, earlierIDs) {
			cited[id] = true
		}
		for _, id := range item.Task.RequirementIDs {
			if _, ok := earlierByID[id]; ok {
				cited[id] = true
			}
		}
		for _, id := range item.Task.SystemDesignIDs {
			if _, ok := earlierByID[id]; ok {
				cited[id] = true
			}
		}
		for _, id := range item.Task.DependsOn {
			if _, ok := earlierByID[id]; ok {
				cited[id] = true
			}
		}
		for _, id := range planDecisionLinkedRequirements(item) {
			if _, ok := earlierByID[id]; ok {
				cited[id] = true
			}
		}
		if item.Kind == PlanKindDecision {
			if supersedes, present, err := planSupersedes(item.Decision.Supersedes); err == nil && present {
				if _, ok := earlierByID[supersedes]; ok {
					cited[supersedes] = true
				}
			}
		}
	}

	for _, item := range p.draft.Items {
		if planLayerRank(item.Layer) >= rank || !cited[item.ID] {
			continue
		}
		record, ok := p.draft.State.Pushes[item.ID]
		switch {
		case !ok:
			p.refuse(item.ID, "AC-3.8", "the %s item is unpushed; run conveyor plan push --layer %s first", item.Layer, item.Layer)
			continue
		case record.Phase != PlanPushPosted:
			p.refuse(item.ID, "AC-3.8", "the %s item's push did not finish (phase %s); rerun conveyor plan push --layer %s", item.Layer, record.Phase, item.Layer)
			continue
		}
		state, err := p.proposalState(ctx, item, record)
		if err != nil {
			return err
		}
		switch state.State {
		case planProposalConfirmed, planProposalCreated:
		case planProposalPending:
			p.refuse(item.ID, "AC-3.8", "the %s item's proposal %s is pending; it must be confirmed first", item.Layer, state.Detail)
		default:
			p.refuse(item.ID, "AC-3.8", "the %s item's proposal %s is %s; change and push it again, or remove the item from the draft", item.Layer, state.Detail, state.State)
		}
	}
	return nil
}

// planDecisionLinkedRequirements returns the normalized requirement IDs that a
// decision item links. A linked requirement must be confirmed before the
// decision posts, as a cited one must, also when no prose names it. An item
// whose links fail normalization returns none, because building its request
// fails first.
func planDecisionLinkedRequirements(item PlanItem) []string {
	if item.Kind != PlanKindDecision || !item.Decision.linked() {
		return nil
	}
	record, err := planDecisionRecord(item)
	if err != nil {
		return nil
	}
	return record.RequirementIDs
}

// checkCitations applies AC-3.2 to one item that will post: every
// requirement, decision, and System Design document it cites outside the
// requested layer is confirmed on the server. Draft items of earlier layers
// are covered by AC-3.8 and are skipped here.
func (p *planPusher) checkCitations(ctx context.Context, item PlanItem) error {
	text := planCitationText(item)
	requirements, err := p.loadRequirements(ctx)
	if err != nil {
		return err
	}
	designs, err := p.loadSystemDesigns(ctx)
	if err != nil {
		return err
	}
	decisions, err := p.loadDecisions(ctx, false)
	if err != nil {
		return err
	}
	draftIDs := map[string]bool{}
	// draftRequirements holds the draft's requirement items, which the
	// earlier-layer check covers. Another draft item with a cited
	// requirement's ID is no requirement, so the server must hold that ID.
	draftRequirements := map[string]bool{}
	for _, other := range p.draft.Items {
		draftIDs[other.ID] = true
		if other.Kind == PlanKindRequirement {
			draftRequirements[other.ID] = true
		}
	}

	var citedRequirements []string
	for _, match := range planRequirementDocPattern.FindAllStringIndex(text, -1) {
		if planTokenBoundary(text, match[0], match[1]) {
			citedRequirements = append(citedRequirements, text[match[0]:match[1]])
		}
	}
	citedRequirements = append(citedRequirements, item.Task.RequirementIDs...)
	citedRequirements = append(citedRequirements, planDecisionLinkedRequirements(item)...)
	citedRequirements = append(citedRequirements, planHeldTokens(text, planSortedKeys(requirements))...)
	for _, id := range planUnique(citedRequirements) {
		if draftRequirements[id] {
			continue
		}
		requirement, held := requirements[id]
		switch {
		case !held:
			p.refuse(item.ID, "AC-3.2", "cites requirement %s, which the server does not hold", id)
		case requirement.CurrentVersion == 0:
			p.refuse(item.ID, "AC-3.2", "cites requirement %s, which has no confirmed version", id)
		}
	}

	citedDesigns := append([]string(nil), item.Task.SystemDesignIDs...)
	citedDesigns = append(citedDesigns, planHeldTokens(text, planSortedKeys(designs))...)
	for _, id := range planUnique(citedDesigns) {
		if draftIDs[id] {
			continue
		}
		design, held := designs[id]
		switch {
		case !held:
			p.refuse(item.ID, "AC-3.2", "cites System Design document %s, which the server does not hold", id)
		case design.CurrentVersion == 0:
			p.refuse(item.ID, "AC-3.2", "cites System Design document %s, which has no confirmed version", id)
		}
	}

	for _, id := range planUnique(planDecisionTokenPattern.FindAllString(text, -1)) {
		decision, held := decisions[id]
		switch {
		case !held:
			p.refuse(item.ID, "AC-3.2", "cites decision %s, which the server does not hold", id)
		case decision.Status != core.DecisionConfirmed:
			p.refuse(item.ID, "AC-3.2", "cites decision %s, which is %s, not confirmed", id, decision.Status)
		}
	}

	if item.Kind == PlanKindDecision {
		supersedes, present, err := planSupersedes(item.Decision.Supersedes)
		if err == nil && present {
			decision, held := decisions[supersedes]
			switch {
			case !held:
				p.refuse(item.ID, "AC-3.15", "supersedes %s, which the server does not hold", supersedes)
			case decision.Status != core.DecisionConfirmed:
				p.refuse(item.ID, "AC-3.15", "supersedes %s, which is %s, not confirmed", supersedes, decision.Status)
			}
		}
	}
	return nil
}

// checkParent refuses a requirement whose stated parent the factory cannot
// accept, before the layer's first post. actions holds what the push does with
// each item of the layer. The factory checks the link again.
func (p *planPusher) checkParent(ctx context.Context, item PlanItem, actions map[string]planPushAction) error {
	if item.ParentID == nil || *item.ParentID == "" {
		return nil
	}
	requirements, err := p.loadRequirements(ctx)
	if err != nil {
		return err
	}
	drafted := map[string]*string{}
	for _, other := range p.draft.Items {
		if other.Kind == PlanKindRequirement {
			drafted[other.ID] = other.ParentID
		}
	}
	parent := *item.ParentID
	if requirements[item.ID].ParentID == parent {
		// The link holds already, and the factory keeps it as it is.
		return nil
	}
	// A posted parent is created or reopened before this item. A parent that the
	// push only reports stays as the server holds it.
	if _, inDraft := drafted[parent]; !inDraft || actions[parent] != planActionPost {
		held, found := requirements[parent]
		switch {
		case !found:
			p.refuse(item.ID, planRuleParent, "names parent %s, which the server does not hold", parent)
			return nil
		case held.Archived:
			p.refuse(item.ID, planRuleParent, "names parent %s, which is archived", parent)
			return nil
		case p.draft.migrates() && held.CurrentVersion == 0:
			p.refuse(item.ID, planRuleParent, "names parent %s, which has no confirmed version; a person must confirm the parent before this conversion continues", parent)
			return nil
		case p.opts.Confirm && !inDraft && held.CurrentVersion == 0:
			p.refuse(item.ID, planRuleParent, "names parent %s, which has no confirmed version, so --confirm cannot confirm this item", parent)
			return nil
		}
	}
	// The factory follows confirmed links. A push that also confirms has
	// confirmed the draft's parents by the time it posts this item.
	visited := map[string]bool{item.ID: true}
	for id := parent; id != ""; {
		if visited[id] {
			p.refuse(item.ID, planRuleParent, "names parent %s, which makes a cycle with the confirmed requirements", parent)
			return nil
		}
		visited[id] = true
		next := requirements[id].ParentID
		if stated := drafted[id]; p.opts.Confirm && stated != nil {
			next = *stated
		}
		id = next
	}
	return nil
}

// planHeldTokens returns the IDs that occur in text as whole tokens.
func planHeldTokens(text string, ids []string) []string {
	var found []string
	for _, id := range ids {
		if len(planTokenPositions(text, id)) > 0 {
			found = append(found, id)
		}
	}
	return found
}

func planSortedKeys[V any](values map[string]V) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func planUnique(values []string) []string {
	seen := map[string]bool{}
	var result []string
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		result = append(result, value)
	}
	return result
}

// checkDocument applies AC-3.11 and AC-3.12 to a requirement or System
// Design item that will post.
func (p *planPusher) checkDocument(ctx context.Context, item PlanItem) error {
	if item.Mode == PlanModeCreate {
		return p.checkCreatedDocument(ctx, item)
	}
	if item.Kind == PlanKindRequirement {
		requirement, found, err := p.api.requirement(ctx, item.ID)
		if err != nil {
			return fmt.Errorf("read requirement %s: %w", item.ID, err)
		}
		if !p.checkRevisedDocument(item, found, requirement.Archived, requirement.CurrentVersion) {
			return nil
		}
		versions, err := p.api.requirementVersions(ctx, item.ID)
		if err != nil {
			return fmt.Errorf("read requirement %s versions: %w", item.ID, err)
		}
		contents := map[int]string{}
		var issued []string
		for _, version := range versions {
			contents[version.Version] = version.Content
			for _, statement := range version.Statements {
				issued = append(issued, statement.ID)
				for _, criterion := range statement.AcceptanceCriteria {
					issued = append(issued, criterion.ID)
				}
			}
		}
		p.checkBaseContent(item, contents)
		document, err := planRequirementContent(item.Content)
		if err != nil {
			p.refuse(item.ID, "AC-3.12", "%v", err)
			return nil
		}
		if err := core.ValidateRequirementRevision(requirement.StatementHighWaterMark, issued, document.Statements); err != nil {
			p.refuse(item.ID, "AC-3.12", "%v", err)
			return nil
		}
		return p.checkRequirementReplacements(ctx, item, document, versions)
	}
	design, found, err := p.api.systemDesign(ctx, item.ID)
	if err != nil {
		return fmt.Errorf("read system design %s: %w", item.ID, err)
	}
	if !p.checkRevisedDocument(item, found, design.Archived, design.CurrentVersion) {
		return nil
	}
	versions, err := p.api.systemDesignVersions(ctx, item.ID)
	if err != nil {
		return fmt.Errorf("read system design %s versions: %w", item.ID, err)
	}
	contents := map[int]string{}
	for _, version := range versions {
		contents[version.Version] = version.Content
	}
	p.checkBaseContent(item, contents)
	return nil
}

// checkRequirementReplacements applies the server's own conversion rules
// before the first post. Each destination must be confirmed already, because
// the server only finds a wrong criterion or place in a confirmed one.
func (p *planPusher) checkRequirementReplacements(ctx context.Context, item PlanItem, document pipeline.RequirementDocument, versions []core.RequirementVersion) error {
	if item.Format == "" && item.LegacyReplacements == nil {
		return nil
	}
	versions = slices.Clone(versions)
	slices.SortFunc(versions, func(a, b core.RequirementVersion) int { return cmp.Compare(a.Version, b.Version) })
	state := store.RequirementMetadataStateOf(versions)
	version := core.RequirementVersion{
		RequirementID: item.ID, Content: document.Markdown, Statements: document.Statements,
		RequirementMetadata: core.RequirementMetadata{Format: item.Format, LegacyReplacements: slices.Clone(item.LegacyReplacements)},
	}
	err := store.ResolveRequirementMetadata(&version, state)
	var readErr error
	if err == nil {
		err = store.ValidateRequirementMetadata(&version, state, true, func(id string) (store.RequirementMetadataNode, error) {
			node, err := p.metadataNode(ctx, id)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				readErr = err
			}
			return node, err
		})
	}
	if readErr != nil {
		return readErr
	}
	if err != nil {
		p.refuse(item.ID, planRuleReplacements, "%v", err)
		return nil
	}
	return p.checkMigrationDestinations(ctx, item)
}

// metadataNode reads what the conversion rules need to know about a target.
func (p *planPusher) metadataNode(ctx context.Context, id string) (store.RequirementMetadataNode, error) {
	requirements, err := p.loadRequirements(ctx)
	if err != nil {
		return store.RequirementMetadataNode{}, err
	}
	requirement, held := requirements[id]
	if !held {
		return store.RequirementMetadataNode{}, store.ErrNotFound
	}
	node := store.RequirementMetadataNode{ParentID: requirement.ParentID, Archived: requirement.Archived, CurrentVersion: requirement.CurrentVersion}
	if requirement.CurrentVersion == 0 {
		return node, nil
	}
	versions, err := p.api.requirementVersions(ctx, id)
	if err != nil {
		return node, fmt.Errorf("read requirement %s versions: %w", id, err)
	}
	for _, version := range versions {
		if version.Version == requirement.CurrentVersion {
			node.Format, node.Statements = version.Format, version.Statements
			return node, nil
		}
	}
	return node, fmt.Errorf("the server holds no version v%d of requirement %s", requirement.CurrentVersion, id)
}

// checkRevisedDocument applies the AC-3.12 missing and archived rules and the
// AC-3.11 current-version rule; it reports whether the base content check
// can run.
func (p *planPusher) checkRevisedDocument(item PlanItem, found, archived bool, current int) bool {
	noun := planDocumentNoun(item.Kind)
	switch {
	case !found:
		p.refuse(item.ID, "AC-3.12", "revises %s %s, which the server does not hold", noun, item.ID)
		return false
	case archived:
		p.refuse(item.ID, "AC-3.12", "revises %s %s, which is archived", noun, item.ID)
		return false
	case current != item.BaseVersion:
		currentText := "none"
		if current > 0 {
			currentText = fmt.Sprintf("v%d", current)
		}
		p.refuse(item.ID, "AC-3.11", "base version is v%d but the current confirmed version is %s", item.BaseVersion, currentText)
		return false
	}
	return true
}

// checkBaseContent applies the AC-3.11 content rule: the server's base
// version equals the item's `.base.md` copy after the factory normalization.
func (p *planPusher) checkBaseContent(item PlanItem, contents map[int]string) {
	content, ok := contents[item.BaseVersion]
	if !ok {
		p.refuse(item.ID, "AC-3.11", "base version v%d is not on the server; the current confirmed version is v%d", item.BaseVersion, item.BaseVersion)
		return
	}
	if planNormalizeContent(item.Kind, content) != planNormalizeContent(item.Kind, planItemBaseText(item)) {
		p.refuse(item.ID, "AC-3.11", "the server's base version v%d differs from %s/%s%s; the current confirmed version is v%d", item.BaseVersion, item.Layer, item.Name, planBaseSuffix, item.BaseVersion)
	}
}

// checkCreatedDocument applies AC-3.12 to a created document: neither its ID
// nor the slug of its title is held, archived documents included
// (conveyor:internal/core/requirement.go#RequirementSlug). A document archived
// because its never-confirmed draft was dismissed holds neither, because the
// factory lets the created document reuse them.
func (p *planPusher) checkCreatedDocument(ctx context.Context, item PlanItem) error {
	type held struct{ id, slug string }
	var documents []held
	title, slug := item.Title, ""
	if item.Kind == PlanKindRequirement {
		requirements, err := p.loadRequirements(ctx)
		if err != nil {
			return err
		}
		for _, id := range planSortedKeys(requirements) {
			if requirement := requirements[id]; !requirement.DismissedDraft() {
				documents = append(documents, held{id, requirement.Slug})
			}
		}
		document, err := planRequirementContent(item.Content)
		if err == nil {
			title, _ = core.DocumentHeadingTitle(document.Markdown)
		}
	} else {
		designs, err := p.loadSystemDesigns(ctx)
		if err != nil {
			return err
		}
		for _, id := range planSortedKeys(designs) {
			if design := designs[id]; !design.DismissedDraft() {
				documents = append(documents, held{id, design.Slug})
			}
		}
		// A reopened design takes its title from the heading of the text, so
		// the factory compares that title's slug and not the item's.
		if draft, found := designs[item.ID]; found && draft.DismissedDraft() {
			slug = p.reopenedDesignSlug(item, draft)
			// The checks above leave out dismissed drafts, so two items of the
			// layer that reopen under one slug are found only here.
			if holder := p.reopenedSlugs[slug]; holder != "" {
				p.refuse(item.ID, "AC-3.12", "reopens a System Design document with title slug %q, which %s of the same layer also takes", slug, holder)
			}
			if p.reopenedSlugs == nil {
				p.reopenedSlugs = map[string]string{}
			}
			p.reopenedSlugs[slug] = item.ID
		}
	}
	noun := planDocumentNoun(item.Kind)
	if slug == "" {
		slug = core.RequirementSlug(title)
	}
	for _, document := range documents {
		if document.id == item.ID {
			p.refuse(item.ID, "AC-3.12", "creates %s %s, but the server already holds that ID", noun, item.ID)
		}
		if document.slug == slug {
			p.refuse(item.ID, "AC-3.12", "creates %s with title slug %q, which %s %s already holds", noun, slug, noun, document.id)
		}
	}
	return nil
}

// reopenedDesignSlug returns the slug that the factory gives to a dismissed
// design when item reopens it. The heading can cite a draft-local ID, and the
// factory sees the server ID that push sends in its place.
func (p *planPusher) reopenedDesignSlug(item PlanItem, draft core.SystemDesign) string {
	content, _ := planReplaceDraftLocal(core.NormalizeSystemDesignContent(item.Content), p.resolveDraftLocal)
	_, slug := core.ReopenedDraftIdentity(draft.ID, draft.Title, draft.Slug, content)
	return slug
}

// checkDesignCreation refuses a System Design post that makes a new document.
// The push refuses it here, because an older server still accepts the post and
// a later refusal leaves half of the layer posted. A design that reopens keeps
// its stored identity, so a title or category that the version route cannot
// carry is refused too instead of being dropped.
func (p *planPusher) checkDesignCreation(entry *planPushEntry) {
	item := entry.Item
	if item.Kind != PlanKindSystemDesign {
		return
	}
	if _, isVersionPost := entry.destination(); !isVersionPost {
		p.refuse(item.ID, planRuleDesignCreation, "creates a new System Design document, and Conveyor accepts none; revise an existing design with mode: revise, or record the rule in a requirement or a decision")
		return
	}
	if !entry.Reopens {
		return
	}
	held := p.designs[item.ID]
	// The first heading of the text sets the title, so only a text without one
	// loses the title that the item states.
	if _, headed := core.DocumentHeadingTitle(core.NormalizeSystemDesignContent(item.Content)); !headed && item.Title != held.Title {
		p.refuse(item.ID, planRuleDesignCreation, "reopens the dismissed System Design document %q, and a revision cannot change its title to %q unless the text starts with that heading", held.Title, item.Title)
	}
	if item.Category != held.Category {
		p.refuse(item.ID, planRuleDesignCreation, "reopens a System Design document of category %q, and a revision cannot change it to %q", held.Category, item.Category)
	}
}

func planDocumentNoun(kind PlanItemKind) string {
	if kind == PlanKindRequirement {
		return "requirement"
	}
	return "System Design document"
}

// checkIntakeKey refuses a task whose intake key exceeds the factory bound.
func (p *planPusher) checkIntakeKey(item PlanItem, key string) {
	if len(key) > planIntakeKeyLimit {
		p.refuse(item.ID, "LP-5", "intake key %q is %d characters; the factory accepts at most %d, so shorten the task file name", key, len(key), planIntakeKeyLimit)
	}
}

// planCrateRead is one crate read the pre-check made.
type planCrateRead struct {
	crate planCrate
	found bool
}

// checkCrate refuses the tasks layer when a task item that will post names a
// crate that is missing or closed. Every item is checked before the layer's
// first post, so a refusal posts no task of the layer. A read that fails for
// another reason stops the push. The server checks the crate again in the
// transaction that creates the task (component-crates invariants 7 and 16;
// req-crates AC-6.4).
func (p *planPusher) checkCrate(ctx context.Context, item PlanItem) error {
	if item.Task.Crate == nil || *item.Task.Crate == "" {
		return nil
	}
	id := *item.Task.Crate
	read, ok := p.crates[id]
	if !ok {
		crate, found, err := p.api.crate(ctx, id)
		if err != nil {
			return fmt.Errorf("read crate %s: %w", id, err)
		}
		read = planCrateRead{crate: crate, found: found}
		if p.crates == nil {
			p.crates = map[string]planCrateRead{}
		}
		p.crates[id] = read
	}
	switch {
	case !read.found:
		p.refuse(item.ID, planRuleCrate, "names crate %s, which the server does not hold in this workspace", id)
	case read.crate.State != "open":
		p.refuse(item.ID, planRuleCrate, "names crate %s, which is %s. A task can join only an open crate", id, read.crate.State)
	}
	return nil
}
