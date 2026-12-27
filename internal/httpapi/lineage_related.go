package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// Related read bounds (component-lineage invariants 40, 42, and 44). A
// relation and a join each keep their newest lineageRelatedMaxLinks links, and
// a System Design's tasks come from its newest lineageRelatedMaxVersions
// confirmed versions. One more link than the bound is read to detect a cut.
const (
	lineageRelatedDefaultLimit = 10
	lineageRelatedMaxLimit     = 50
	lineageRelatedMaxLinks     = 1000
	lineageRelatedMaxVersions  = core.LineageKindLinkMaxNodes
)

// relatedStart names the nodes one read starts from.
type relatedStart int

const (
	// relatedFromRoot is the root record.
	relatedFromRoot relatedStart = iota
	// relatedFromCurrent is the root document's current confirmed version.
	relatedFromCurrent
	// relatedFromVersions is the root document's newest confirmed versions.
	relatedFromVersions
	// relatedFromVerdicts is every verdict the verdict join kept.
	relatedFromVerdicts
	// relatedFromListedVersions is, for each listed document, the version its
	// item names, or the document's current version when it names none.
	relatedFromListedVersions
	// relatedFromListedRequirements is each listed requirement.
	relatedFromListedRequirements
	// relatedFromListed is the relation's own items under the display limit.
	relatedFromListed
	// relatedFromCounted is every item the relation counted.
	relatedFromCounted
)

// relatedRead is one kind-link read. Near is the endpoint the read starts
// from and far is the other one, whichever way the link points.
type relatedRead struct {
	from    relatedStart
	inbound bool
	kind    string
	far     core.LineageNodeType
}

// relatedRelation is one row of the closed relation table: the links that form
// the group, and how those links and the row's joins fill an item.
type relatedRelation struct {
	root  core.LineageNodeType
	name  string
	reads []relatedRead

	// nearVersion takes an item's version from the near endpoint. A version
	// node at the far endpoint always gives its item that version.
	nearVersion bool
	// nearOwner names the record at the near endpoint as the item's owner.
	nearOwner bool
	// nearThrough names every near record of an item in its through list.
	nearThrough bool
	// splitNear forms one group for each near record.
	splitNear bool

	// versionRead finds the version recorded between the root and an item.
	versionRead *relatedRead
	// verdictRead finds the verdict of each work order.
	verdictRead *relatedRead
	// ownerReads walk from each listed item of type ownerOf to its owner.
	ownerOf    core.LineageNodeType
	ownerReads []relatedRead
}

// indirect reports that the relation reaches its items through listed records.
func (relation relatedRelation) indirect() bool {
	return relation.reads[0].from == relatedFromListedVersions || relation.reads[0].from == relatedFromListedRequirements
}

// relatedBundleOwner walks a planning bundle back to the session that
// produced it.
var relatedBundleOwner = []relatedRead{{relatedFromListed, true, "produced_bundle", core.LineagePlanningSession}}

// relatedConfirmedVersions reads the versions of a System Design root. Each
// versions link records one confirmation.
var relatedConfirmedVersions = relatedRead{relatedFromRoot, false, "versions", core.LineageSystemDesignVersion}

// relatedRelations is the one table of relations, in response order within each
// root (component-lineage invariant 41). Links it does not name form no group
// (invariant 45).
var relatedRelations = []relatedRelation{
	{root: core.LineageTask, name: "depends_on", reads: []relatedRead{{relatedFromRoot, false, "depends_on", core.LineageTask}}},
	{root: core.LineageTask, name: "needed_by", reads: []relatedRead{{relatedFromRoot, true, "depends_on", core.LineageTask}}},
	{root: core.LineageTask, name: "succeeded_by", reads: []relatedRead{{relatedFromRoot, false, "succeeded_by", core.LineageTask}}},
	{root: core.LineageTask, name: "succeeds", reads: []relatedRead{{relatedFromRoot, true, "succeeded_by", core.LineageTask}}},
	{root: core.LineageTask, name: "requirements", reads: []relatedRead{{relatedFromRoot, true, "serves", core.LineageRequirement}},
		versionRead: &relatedRead{relatedFromRoot, true, "serves", core.LineageRequirementVersion}},
	{root: core.LineageTask, name: "designs", reads: []relatedRead{{relatedFromRoot, true, "governs", core.LineageSystemDesignVersion}}},
	{root: core.LineageTask, name: "pull_requests", reads: []relatedRead{{relatedFromRoot, false, "submitted_as", core.LineagePullRequest}}},
	{root: core.LineageTask, name: "merged_ranges", reads: []relatedRead{{relatedFromRoot, false, "merged_range", core.LineageCommitRange}}},
	{root: core.LineageTask, name: "plan", reads: []relatedRead{{relatedFromRoot, true, "plans", core.LineageBlueprint}},
		versionRead: &relatedRead{relatedFromListed, false, "versions", core.LineageBlueprintVersion}},
	{root: core.LineageTask, name: "work_orders", reads: []relatedRead{{relatedFromRoot, false, "dispatches", core.LineageWorkOrder}}, nearOwner: true,
		verdictRead: &relatedRead{relatedFromCounted, false, "produced_verdict", core.LineageVerdict}},
	{root: core.LineageTask, name: "evidence", reads: []relatedRead{{relatedFromVerdicts, true, "supports", core.LineageEvidence}}},
	{root: core.LineageTask, name: "origins", reads: []relatedRead{
		{relatedFromRoot, true, "creates", core.LineagePlanningBundle},
		{relatedFromRoot, true, "materializes", core.LineageBlueprintVersion},
	}, ownerOf: core.LineagePlanningBundle, ownerReads: relatedBundleOwner},
	{root: core.LineageTask, name: "indirect_decisions", reads: []relatedRead{{relatedFromListedVersions, false, "cites", core.LineageDecision}}, nearThrough: true},
	{root: core.LineageTask, name: "sibling_tasks", reads: []relatedRead{{relatedFromListedRequirements, false, "serves", core.LineageTask}}, splitNear: true},

	{root: core.LineageRequirement, name: "tasks", reads: []relatedRead{{relatedFromRoot, false, "serves", core.LineageTask}},
		versionRead: &relatedRead{relatedFromListed, true, "serves", core.LineageRequirementVersion}},
	{root: core.LineageRequirement, name: "blueprints", reads: []relatedRead{{relatedFromRoot, false, "serves", core.LineageBlueprint}}},
	{root: core.LineageRequirement, name: "decisions", reads: []relatedRead{{relatedFromCurrent, false, "cites", core.LineageDecision}}},
	{root: core.LineageRequirement, name: "sources", reads: []relatedRead{{relatedFromCurrent, false, "derived_from", core.LineageReferenceDocumentVersion}}},
	{root: core.LineageRequirement, name: "origins", reads: []relatedRead{
		{relatedFromRoot, true, "produced_requirement", core.LineagePlanningSession},
		{relatedFromCurrent, true, "proposes", core.LineagePlanningBundle},
	}, ownerOf: core.LineagePlanningBundle, ownerReads: relatedBundleOwner},

	{root: core.LineageSystemDesign, name: "tasks", reads: []relatedRead{{relatedFromVersions, false, "governs", core.LineageTask}}, nearVersion: true},
	{root: core.LineageSystemDesign, name: "decisions", reads: []relatedRead{{relatedFromCurrent, false, "cites", core.LineageDecision}}},
	{root: core.LineageSystemDesign, name: "paths", reads: []relatedRead{{relatedFromCurrent, false, "governs", core.LineageRepositoryPath}}, nearOwner: true},
	{root: core.LineageSystemDesign, name: "origins", reads: []relatedRead{
		{relatedFromCurrent, false, "proposed_by", core.LineageTask},
		{relatedFromCurrent, false, "proposed_by", core.LineagePlanningSession},
		{relatedFromRoot, true, "produced_design", core.LineagePlanningSession},
		{relatedFromCurrent, true, "proposes", core.LineagePlanningBundle},
	}, ownerOf: core.LineagePlanningBundle, ownerReads: relatedBundleOwner},

	{root: core.LineageDecision, name: "superseded_by", reads: []relatedRead{{relatedFromRoot, true, "supersedes", core.LineageDecision}}},
	{root: core.LineageDecision, name: "supersedes", reads: []relatedRead{{relatedFromRoot, false, "supersedes", core.LineageDecision}}},
	{root: core.LineageDecision, name: "documents", reads: []relatedRead{
		{relatedFromRoot, true, "cites", core.LineageRequirementVersion},
		{relatedFromRoot, true, "cites", core.LineageSystemDesignVersion},
	}},
	{root: core.LineageDecision, name: "verdicts", reads: []relatedRead{
		{relatedFromRoot, true, "cites", core.LineageVerdict},
		{relatedFromRoot, true, "flags_superseded", core.LineageVerdict},
	}, ownerOf: core.LineageVerdict, ownerReads: []relatedRead{
		{relatedFromListed, true, "produced_verdict", core.LineageWorkOrder},
		{relatedFromListed, true, "dispatches", core.LineageTask},
	}},
	{root: core.LineageDecision, name: "origins", reads: []relatedRead{
		{relatedFromRoot, false, "proposed_by", core.LineageTask},
		{relatedFromRoot, false, "proposed_by", core.LineagePlanningSession},
		{relatedFromRoot, true, "proposes", core.LineagePlanningBundle},
	}, ownerOf: core.LineagePlanningBundle, ownerReads: relatedBundleOwner},
}

// relatedRelationsFor returns the table rows of one root type, in order.
func relatedRelationsFor(root core.LineageNodeType) []relatedRelation {
	var relations []relatedRelation
	for _, relation := range relatedRelations {
		if relation.root == root {
			relations = append(relations, relation)
		}
	}
	return relations
}

type lineageRelatedView struct {
	Root   relatedNodeView    `json:"root"`
	Limit  int                `json:"limit"`
	Groups []relatedGroupView `json:"groups"`
}

type relatedGroupView struct {
	Relation string `json:"relation"`
	// Through is the requirement a sibling_tasks group was reached through.
	Through *relatedNodeView `json:"through,omitempty"`
	// Total counts distinct records, not links. It is a lower bound when
	// TotalCapped is true.
	Total       int               `json:"total"`
	TotalCapped bool              `json:"total_capped"`
	Items       []relatedItemView `json:"items"`
}

type relatedItemView struct {
	Node     relatedNodeView     `json:"node"`
	LinkedAt time.Time           `json:"linked_at"`
	Version  int                 `json:"version,omitempty"`
	Through  []relatedNodeView   `json:"through,omitempty"`
	Owner    *relatedNodeView    `json:"owner,omitempty"`
	Stage    core.Stage          `json:"stage,omitempty"`
	Verdict  *relatedVerdictView `json:"verdict,omitempty"`
}

// relatedNodeView carries the status shape of its node class, or no status for
// a class without one and for a record without a row.
type relatedNodeView struct {
	Type   core.LineageNodeType `json:"type"`
	ID     string               `json:"id"`
	Label  string               `json:"label"`
	Status any                  `json:"status,omitempty"`
}

type relatedStateView struct {
	State string `json:"state"`
}

type relatedDocumentView struct {
	CurrentVersion int  `json:"current_version"`
	Archived       bool `json:"archived"`
}

type relatedVerdictView struct {
	Outcome     string `json:"outcome"`
	ReviewRound int    `json:"review_round"`
	ReviewSeat  int    `json:"review_seat"`
}

// getLineageRelated answers "what relates to this record, and how": one
// record's recorded relationships, grouped and counted (component-lineage;
// req-document-operating-surfaces AC-3.2 to AC-3.6).
func (s *Server) getLineageRelated(w http.ResponseWriter, r *http.Request) {
	root, limit, err := parseLineageRelated(r)
	if err != nil {
		writeLineageError(w, r, err)
		return
	}
	view, err := s.lineageRelated(r.Context(), root, limit)
	if err != nil {
		writeLineageError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func parseLineageRelated(r *http.Request) (core.LineageNode, int, error) {
	root := core.LineageNode{
		Type: core.LineageNodeType(strings.TrimSpace(chi.URLParam(r, "type"))),
		ID:   strings.TrimSpace(chi.URLParam(r, "id")),
	}
	if len(relatedRelationsFor(root.Type)) == 0 {
		return root, 0, lineageRequestError{"related lineage reads a task, requirement, system_design, or decision root"}
	}
	if root.ID == "" {
		return root, 0, lineageRequestError{"a lineage node id is required"}
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return root, 0, lineageRequestError{"the query string is malformed"}
	}
	values, present := query["limit"]
	if !present {
		return root, lineageRelatedDefaultLimit, nil
	}
	limit, err := strconv.ParseUint(values[0], 10, 32)
	if err != nil || len(values) > 1 || limit < 1 || limit > lineageRelatedMaxLimit {
		return root, 0, lineageRequestError{fmt.Sprintf("limit must be one integer from 1 to %d", lineageRelatedMaxLimit)}
	}
	return root, int(limit), nil
}

// relatedLink is a link with its endpoints named from the read's side.
type relatedLink struct {
	core.LineageLink
	near, far core.LineageNode
}

// relatedItem is one related record before labels and statuses are read.
type relatedItem struct {
	node    core.LineageNode
	newest  relatedLink
	version int
	through []core.LineageNode
	owner   *core.LineageNode
	verdict *core.LineageNode
}

// relatedGroup holds every counted item, newest first. Only the first limit
// items are listed.
type relatedGroup struct {
	relation relatedRelation
	through  *core.LineageNode
	items    []*relatedItem
	listed   []*relatedItem
	capped   bool
}

// relatedReader runs one related read. Every store call goes through links,
// readStatuses, or view, and each error ends the read.
type relatedReader struct {
	store     store.Store
	root      core.LineageNode
	limit     int
	relations []relatedRelation
	// groups holds each relation's nonempty groups by table position.
	groups [][]*relatedGroup
	// verdicts holds the verdicts of the counted work orders, and verdictsCut
	// reports that the task dispatched older orders too.
	verdicts    []core.LineageNode
	verdictsCut bool
	// statuses holds what the store returned, and asked holds every node it
	// was asked for, so no node is read twice.
	statuses map[core.LineageNode]core.LineageNodeStatus
	asked    map[core.LineageNode]bool
}

// lineageRelated reads the root's relations in a fixed number of store calls:
// at most 24 for a task, 11 for a requirement, 12 for a System Design, and 15
// for a decision (component-lineage invariant 46). It returns no view with an
// error.
func (s *Server) lineageRelated(ctx context.Context, root core.LineageNode, limit int) (lineageRelatedView, error) {
	reader := &relatedReader{store: s.Store, root: root, limit: limit, relations: relatedRelationsFor(root.Type),
		statuses: map[core.LineageNode]core.LineageNodeStatus{}, asked: map[core.LineageNode]bool{}}
	if err := reader.readStatuses(ctx, []core.LineageNode{root}); err != nil {
		return lineageRelatedView{}, err
	}
	if _, exists := reader.statuses[root]; !exists {
		return lineageRelatedView{}, errLineageRootNotFound
	}
	if err := reader.readGroups(ctx); err != nil {
		return lineageRelatedView{}, err
	}
	return reader.view(ctx)
}

// readGroups fills the groups in three passes: the relations that start at the
// root or its versions, then the joins and the relations those joins feed, and
// last the relations reached through listed records.
func (r *relatedReader) readGroups(ctx context.Context) error {
	r.groups = make([][]*relatedGroup, len(r.relations))
	exclude := map[core.LineageNode]bool{r.root: true}
	read := func(index int) (err error) {
		r.groups[index], err = r.readRelation(ctx, r.relations[index], exclude)
		return err
	}
	joined := func(relation relatedRelation) bool { return relation.reads[0].from == relatedFromVerdicts }
	for index, relation := range r.relations {
		if relation.indirect() || joined(relation) {
			continue
		}
		if err := read(index); err != nil {
			return err
		}
	}
	for index, relation := range r.relations {
		if joined(relation) {
			if err := read(index); err != nil {
				return err
			}
		}
		for _, group := range r.groups[index] {
			if err := r.join(ctx, group); err != nil {
				return err
			}
		}
	}
	if !slices.ContainsFunc(r.relations, relatedRelation.indirect) {
		return nil
	}
	// A record a direct group counts is neither repeated nor counted in an
	// indirect one, listed or not (component-lineage invariant 44).
	direct := map[core.LineageNode]bool{r.root: true}
	for _, groups := range r.groups {
		for _, group := range groups {
			for _, item := range group.items {
				direct[item.node] = true
			}
		}
	}
	exclude = direct
	if err := r.readStatuses(ctx, r.listedNodes(core.LineageRequirement, core.LineageSystemDesign)); err != nil {
		return err
	}
	for index, relation := range r.relations {
		if relation.indirect() {
			if err := read(index); err != nil {
				return err
			}
		}
	}
	return nil
}

// readRelation reads one relation's links as one window and folds them.
func (r *relatedReader) readRelation(ctx context.Context, relation relatedRelation, exclude map[core.LineageNode]bool) ([]*relatedGroup, error) {
	starts := make([][]core.LineageNode, len(relation.reads))
	startsCut := false
	for index, read := range relation.reads {
		var err error
		var cut bool
		if starts[index], cut, err = r.starts(ctx, read.from); err != nil {
			return nil, err
		}
		startsCut = startsCut || cut
	}
	links, cut, err := r.links(ctx, lineageRelatedMaxLinks, relation.reads, starts)
	if err != nil {
		return nil, err
	}
	var groups []*relatedGroup
	add := func(through *core.LineageNode, links []relatedLink) {
		items := foldRelated(relation, links, exclude)
		if len(items) == 0 {
			return
		}
		groups = append(groups, &relatedGroup{relation: relation, through: through, items: items,
			listed: items[:min(r.limit, len(items))], capped: cut || startsCut})
	}
	if !relation.splitNear {
		add(nil, links)
		if relation.nearThrough {
			r.orderThrough(groups)
		}
		return groups, nil
	}
	for _, near := range starts[0] {
		add(&near, slices.DeleteFunc(slices.Clone(links), func(link relatedLink) bool { return link.near != near }))
	}
	return groups, nil
}

// starts returns the nodes a relation's read starts from. The flag reports
// that older start nodes exist, so the relation's total is a lower bound.
func (r *relatedReader) starts(ctx context.Context, from relatedStart) ([]core.LineageNode, bool, error) {
	switch from {
	case relatedFromRoot:
		return []core.LineageNode{r.root}, false, nil
	case relatedFromCurrent:
		return relatedVersionNodes(r.root, r.statuses[r.root].CurrentVersion), false, nil
	case relatedFromVersions:
		links, cut, err := r.links(ctx, lineageRelatedMaxVersions, []relatedRead{relatedConfirmedVersions}, [][]core.LineageNode{{r.root}})
		versions := make([]core.LineageNode, 0, len(links))
		for _, link := range links {
			versions = append(versions, link.far)
		}
		return versions, cut, err
	case relatedFromVerdicts:
		return r.verdicts, r.verdictsCut, nil
	case relatedFromListedRequirements:
		return r.listedNodes(core.LineageRequirement), false, nil
	case relatedFromListedVersions:
		var versions []core.LineageNode
		for _, item := range r.listedItems(core.LineageRequirement, core.LineageSystemDesign) {
			version := item.version
			if version == 0 {
				version = r.statuses[item.node].CurrentVersion
			}
			versions = append(versions, relatedVersionNodes(item.node, version)...)
		}
		return versions, false, nil
	}
	return nil, false, fmt.Errorf("related lineage relation starts from unsupported selector %d", from)
}

// links runs each read that has start nodes and merges the results newest
// first. All reads share one window of keep links, and one link more than that
// proves the cut (component-lineage invariant 42).
func (r *relatedReader) links(ctx context.Context, keep int, reads []relatedRead, starts [][]core.LineageNode) ([]relatedLink, bool, error) {
	var links []relatedLink
	for index, read := range reads {
		if len(starts[index]) == 0 {
			continue
		}
		found, err := r.store.ListLineageKindLinks(ctx, core.LineageKindLinkQuery{Nodes: starts[index], Kind: read.kind, Inbound: read.inbound, FarType: read.far, Limit: keep + 1, Newest: true})
		if err != nil {
			return nil, false, err
		}
		for _, link := range found {
			near, far := core.LineageNode{Type: link.SrcType, ID: link.SrcID}, core.LineageNode{Type: link.DstType, ID: link.DstID}
			if read.inbound {
				near, far = far, near
			}
			links = append(links, relatedLink{LineageLink: link, near: near, far: far})
		}
	}
	sort.Slice(links, func(i, j int) bool { return core.LineageKindLinkBefore(links[j].LineageLink, links[i].LineageLink) })
	if len(links) > keep {
		return links[:keep], true, nil
	}
	return links, false, nil
}

// foldRelated folds links, newest first, into distinct records in display
// order: the newest link's event descending, then the node key ascending. A
// version node folds into its record, and the highest version stays.
func foldRelated(relation relatedRelation, links []relatedLink, exclude map[core.LineageNode]bool) []*relatedItem {
	byNode := map[core.LineageNode]*relatedItem{}
	var items []*relatedItem
	for _, link := range links {
		node, version := relatedRecord(link.far)
		if exclude[node] {
			continue
		}
		near, nearVersion := relatedRecord(link.near)
		if relation.nearVersion {
			version = nearVersion
		}
		item := byNode[node]
		if item == nil {
			item = &relatedItem{node: node, newest: link}
			if relation.nearOwner {
				item.owner = &near
			}
			byNode[node] = item
			items = append(items, item)
		}
		item.version = max(item.version, version)
		if relation.nearThrough && !slices.Contains(item.through, near) {
			item.through = append(item.through, near)
		}
	}
	sort.SliceStable(items, func(i, j int) bool {
		left, right := items[i], items[j]
		if left.newest.CreatedByEventID != right.newest.CreatedByEventID {
			return left.newest.CreatedByEventID > right.newest.CreatedByEventID
		}
		if left.node.Type != right.node.Type {
			return left.node.Type < right.node.Type
		}
		return left.node.ID < right.node.ID
	})
	return items
}

// orderThrough puts each item's through list in the listed documents' order.
func (r *relatedReader) orderThrough(groups []*relatedGroup) {
	listed := r.listedNodes(core.LineageRequirement, core.LineageSystemDesign)
	for _, group := range groups {
		for _, item := range group.items {
			slices.SortFunc(item.through, func(left, right core.LineageNode) int {
				return slices.Index(listed, left) - slices.Index(listed, right)
			})
		}
	}
}

// listedItems returns the listed items of the given types from the direct
// groups, in display order.
func (r *relatedReader) listedItems(types ...core.LineageNodeType) []*relatedItem {
	var items []*relatedItem
	for index, groups := range r.groups {
		if r.relations[index].indirect() {
			continue
		}
		for _, group := range groups {
			for _, item := range group.listed {
				if slices.Contains(types, item.node.Type) {
					items = append(items, item)
				}
			}
		}
	}
	return items
}

func (r *relatedReader) listedNodes(types ...core.LineageNodeType) []core.LineageNode {
	return relatedItemNodes(r.listedItems(types...))
}

func relatedItemNodes(items []*relatedItem) []core.LineageNode {
	nodes := make([]core.LineageNode, 0, len(items))
	for _, item := range items {
		nodes = append(nodes, item.node)
	}
	return nodes
}

// join fills versions, verdicts, and owners from recorded links. Each read
// keeps its newest links, and what lies beyond them is left out
// (component-lineage invariant 44).
func (r *relatedReader) join(ctx context.Context, group *relatedGroup) error {
	follow := func(read relatedRead, starts []core.LineageNode) ([]relatedLink, error) {
		links, _, err := r.links(ctx, lineageRelatedMaxLinks, []relatedRead{read}, [][]core.LineageNode{starts})
		return links, err
	}
	starts := map[relatedStart][]core.LineageNode{
		relatedFromRoot:    {r.root},
		relatedFromListed:  relatedItemNodes(group.listed),
		relatedFromCounted: relatedItemNodes(group.items),
	}
	if read := group.relation.versionRead; read != nil {
		links, err := follow(*read, starts[read.from])
		if err != nil {
			return err
		}
		versions := map[core.LineageNode]int{}
		for _, link := range links {
			// The edge must join the root and this item. A version of any
			// other document at a listed task says nothing about the root.
			item := link.near
			document, version := relatedRecord(link.far)
			if link.near == r.root {
				item = document
			} else if document != r.root && document != link.near {
				continue
			}
			versions[item] = max(versions[item], version)
		}
		for _, item := range group.listed {
			item.version = max(item.version, versions[item.node])
		}
	}
	if read := group.relation.verdictRead; read != nil {
		links, err := follow(*read, starts[read.from])
		if err != nil {
			return err
		}
		r.verdictsCut = group.capped
		verdicts := map[core.LineageNode]core.LineageNode{}
		for _, link := range links {
			if _, exists := verdicts[link.near]; !exists {
				verdicts[link.near] = link.far
			}
			r.verdicts = append(r.verdicts, link.far)
		}
		for _, item := range group.listed {
			if verdict, ok := verdicts[item.node]; ok {
				item.verdict = &verdict
			}
		}
	}
	if len(group.relation.ownerReads) == 0 {
		return nil
	}
	// reached maps each listed item to the record its owner walk stands on.
	reached := map[*relatedItem]core.LineageNode{}
	for _, item := range group.listed {
		if item.node.Type == group.relation.ownerOf {
			reached[item] = item.node
		}
	}
	for _, read := range group.relation.ownerReads {
		var nodes []core.LineageNode
		for _, item := range group.listed {
			if node, ok := reached[item]; ok && !slices.Contains(nodes, node) {
				nodes = append(nodes, node)
			}
		}
		links, err := follow(read, nodes)
		if err != nil {
			return err
		}
		next := map[core.LineageNode]core.LineageNode{}
		for _, link := range links {
			if _, exists := next[link.near]; !exists {
				next[link.near] = link.far
			}
		}
		for item, node := range reached {
			if far, ok := next[node]; ok {
				reached[item] = far
			} else {
				delete(reached, item)
			}
		}
	}
	for item, owner := range reached {
		item.owner = &owner
	}
	return nil
}

// readStatuses reads the statuses of the nodes not read before, in one call,
// and makes no call when none remain. A class without a status is not asked.
func (r *relatedReader) readStatuses(ctx context.Context, nodes []core.LineageNode) error {
	var wanted []core.LineageNode
	for _, node := range nodes {
		if !r.asked[node] && relatedStatus(node.Type, core.LineageNodeStatus{}) != nil {
			r.asked[node] = true
			wanted = append(wanted, node)
		}
	}
	if len(wanted) == 0 {
		return nil
	}
	statuses, err := r.store.ListLineageNodeStatuses(ctx, wanted)
	if err != nil {
		return err
	}
	for node, status := range statuses {
		r.statuses[node] = status
	}
	return nil
}

// view reads the labels and statuses of the returned nodes only, one batch
// each, and renders the groups in table order.
func (r *relatedReader) view(ctx context.Context) (lineageRelatedView, error) {
	nodes, evidence, verdicts := r.returned()
	records, err := r.store.ListLineageNodeRecords(ctx, nodes)
	if err != nil {
		return lineageRelatedView{}, err
	}
	if err = r.readStatuses(ctx, append(slices.Clone(nodes), verdicts...)); err != nil {
		return lineageRelatedView{}, err
	}
	artifacts := map[string]core.Artifact{}
	if len(evidence) > 0 {
		found, err := r.store.ListArtifactsForLineage(ctx, evidence)
		if err != nil {
			return lineageRelatedView{}, err
		}
		for _, artifact := range found {
			artifacts[artifact.ID] = artifact
		}
	}
	render := func(node core.LineageNode) relatedNodeView {
		view := relatedNodeView{Type: node.Type, ID: node.ID, Label: relatedLabel(node, records, artifacts)}
		if status, ok := r.statuses[node]; ok {
			view.Status = relatedStatus(node.Type, status)
		}
		return view
	}
	optional := func(node *core.LineageNode) *relatedNodeView {
		if node == nil {
			return nil
		}
		view := render(*node)
		return &view
	}
	view := lineageRelatedView{Root: render(r.root), Limit: r.limit, Groups: []relatedGroupView{}}
	for _, groups := range r.groups {
		for _, group := range groups {
			rendered := relatedGroupView{Relation: group.relation.name, Through: optional(group.through), Total: len(group.items), TotalCapped: group.capped}
			for _, item := range group.listed {
				itemView := relatedItemView{Node: render(item.node), LinkedAt: item.newest.CreatedAt.UTC(), Version: item.version, Owner: optional(item.owner), Stage: records[item.node].Stage}
				for _, through := range item.through {
					itemView.Through = append(itemView.Through, render(through))
				}
				if item.verdict != nil {
					if status, ok := r.statuses[*item.verdict]; ok {
						itemView.Verdict = relatedVerdict(status)
					}
				}
				rendered.Items = append(rendered.Items, itemView)
			}
			view.Groups = append(view.Groups, rendered)
		}
	}
	return view, nil
}

// returned lists each node of the response once, then the listed evidence and
// the verdicts of the listed work orders.
func (r *relatedReader) returned() (nodes, evidence, verdicts []core.LineageNode) {
	seen := map[core.LineageNode]bool{}
	add := func(node core.LineageNode) {
		if !seen[node] {
			seen[node] = true
			nodes = append(nodes, node)
			if node.Type == core.LineageEvidence {
				evidence = append(evidence, node)
			}
		}
	}
	add(r.root)
	for _, groups := range r.groups {
		for _, group := range groups {
			if group.through != nil {
				add(*group.through)
			}
			for _, item := range group.listed {
				add(item.node)
				for _, through := range item.through {
					add(through)
				}
				if item.owner != nil {
					add(*item.owner)
				}
				if item.verdict != nil {
					verdicts = append(verdicts, *item.verdict)
				}
			}
		}
	}
	return nodes, evidence, verdicts
}

// relatedRecordTypes names the record class of each version class.
var relatedRecordTypes = map[core.LineageNodeType]core.LineageNodeType{
	core.LineageRequirementVersion:       core.LineageRequirement,
	core.LineageSystemDesignVersion:      core.LineageSystemDesign,
	core.LineageReferenceDocumentVersion: core.LineageReferenceDocument,
	core.LineageBlueprintVersion:         core.LineageBlueprint,
}

// relatedRecord folds a version node into its record and version. Any other
// node is its own record.
func relatedRecord(node core.LineageNode) (core.LineageNode, int) {
	recordType, versioned := relatedRecordTypes[node.Type]
	if !versioned {
		return node, 0
	}
	id, version := store.LineageVersionNodeParts(node)
	return core.LineageNode{Type: recordType, ID: id}, version
}

// relatedVersionNodes names one version of a requirement or System Design, or
// nothing when the document has no such version.
func relatedVersionNodes(document core.LineageNode, version int) []core.LineageNode {
	if version <= 0 {
		return nil
	}
	if document.Type == core.LineageRequirement {
		return []core.LineageNode{{Type: core.LineageRequirementVersion, ID: core.RequirementVersionLineageID(document.ID, version)}}
	}
	return []core.LineageNode{{Type: core.LineageSystemDesignVersion, ID: core.SystemDesignVersionLineageID(document.ID, version)}}
}

// relatedLabel labels a node as the walk does. A record without a row takes
// its ID. A pull request, commit range, or verdict has no row of its own.
func relatedLabel(node core.LineageNode, records map[core.LineageNode]store.LineageNodeRecord, artifacts map[string]core.Artifact) string {
	exists := false
	switch node.Type {
	case core.LineagePullRequest, core.LineageCommitRange, core.LineageVerdict:
		exists = true
	case core.LineageEvidence:
		_, exists = artifacts[node.ID]
	default:
		_, exists = records[node]
	}
	if !exists {
		return node.ID
	}
	return lineageNodeLabel(node, records, artifacts)
}

// relatedStatus keeps a class's zero values, which core.LineageNodeStatus
// drops. Versions fold into records, so no version status is returned.
func relatedStatus(nodeType core.LineageNodeType, status core.LineageNodeStatus) any {
	switch nodeType {
	case core.LineageTask, core.LineageBlueprint, core.LineageWorkOrder, core.LineageDecision, core.LineagePlanningSession, core.LineagePlanningBundle:
		return relatedStateView{State: status.State}
	case core.LineageRequirement, core.LineageSystemDesign, core.LineageReferenceDocument:
		return relatedDocumentView{CurrentVersion: status.CurrentVersion, Archived: status.Archived}
	case core.LineageVerdict:
		return relatedVerdict(status)
	}
	return nil
}

func relatedVerdict(status core.LineageNodeStatus) *relatedVerdictView {
	return &relatedVerdictView{Outcome: status.Outcome, ReviewRound: status.ReviewRound, ReviewSeat: status.ReviewSeat}
}
