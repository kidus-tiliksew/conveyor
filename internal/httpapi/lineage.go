package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/lineagecontext"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

func (s *Server) rebuildLineage(w http.ResponseWriter, r *http.Request) {
	var request core.LineageRebuildRequest
	if err := decodeBoundedJSON(w, r, taskRouteBodyLimit, &request); err != nil {
		writeBodyDecodeError(w, err)
		return
	}
	if strings.TrimSpace(request.Reason) == "" {
		request.Reason = ""
	}
	if strings.TrimSpace(request.RequestID) == "" {
		http.Error(w, "lineage rebuild request_id is required", http.StatusBadRequest)
		return
	}
	result, err := s.Store.RebuildLineage(r.Context(), request)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrLineageRebuildValidation):
			http.Error(w, err.Error(), http.StatusBadRequest)
		case errors.Is(err, store.ErrLineageRebuildConflict):
			http.Error(w, err.Error(), http.StatusConflict)
		default:
			writeStoreFailure(w, r, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// getLineage exposes the same bounded, deterministic graph walk used for
// agent context. The graph remains a read-only projection of events; callers
// cannot volunteer edges through this surface (req-260802-72fc68 REQ-1).
// Direction, kind, node-type, and include parameters are additive: a request
// without them answers exactly as before (component-lineage).
func (s *Server) getLineage(w http.ResponseWriter, r *http.Request) {
	root := core.LineageNode{
		Type: core.LineageNodeType(strings.TrimSpace(exactURLParam(r, "type"))),
		ID:   strings.TrimSpace(exactURLParam(r, "id")),
	}
	request, err := parseLineageWalkQuery(r, root)
	if err != nil {
		writeLineageError(w, r, err)
		return
	}
	graph, err := s.walkLineage(r, request)
	if err != nil {
		writeLineageError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, graph)
}

func boundedLineageQueryValue(r *http.Request, name string, fallback int) (int, error) {
	value := strings.TrimSpace(r.URL.Query().Get(name))
	if value == "" {
		return fallback, nil
	}
	parsed, err := strconv.Atoi(value)
	if err != nil || parsed <= 0 {
		return 0, fmt.Errorf("%s must be a positive integer", name)
	}
	return parsed, nil
}

func (s *Server) lineageGraph(r *http.Request, root core.LineageNode, budget core.LineageTraversalBudget) (core.LineageTraversal, error) {
	workspace, _ := store.WorkspaceFromContext(r.Context())
	budget.Workspace = workspace
	// The store runs the same walk, so fetching with the traversal budget
	// returns every link the traversal examines (component-lineage).
	budget = budget.Normalized()
	links, err := s.Store.ListLineageNeighborhood(r.Context(), []core.LineageNode{root}, budget)
	if err != nil {
		return core.LineageTraversal{}, err
	}
	graph, err := core.TraverseLineage(links, []core.LineageNode{root}, budget)
	if err != nil {
		return core.LineageTraversal{}, err
	}
	labels, err := s.lineageNodeLabels(r, graph.Nodes, nil, nil)
	if err != nil {
		return core.LineageTraversal{}, err
	}
	applyLineageLabels(&graph, labels)
	return graph, nil
}

func (s *Server) effectiveLineageBudget(ctx context.Context) (lineagecontext.Budget, error) {
	if s.ConfigProvider == nil {
		return lineagecontext.BudgetFromConfig(nil), nil
	}
	cfg, err := s.ConfigProvider(ctx)
	if err != nil {
		return lineagecontext.Budget{}, err
	}
	return lineagecontext.BudgetFromConfig(cfg), nil
}

func (s *Server) lineageNodeExists(r *http.Request, node core.LineageNode) (bool, error) {
	found := false
	var err error
	switch node.Type {
	case core.LineageTask, core.LineageBlueprint:
		_, err = s.Store.GetTask(r.Context(), node.ID)
		found = err == nil
	case core.LineageRequirement:
		_, err = s.Store.GetRequirement(r.Context(), node.ID)
		found = err == nil
	case core.LineageReferenceDocument:
		_, err = s.Store.GetReferenceDocument(r.Context(), node.ID)
		found = err == nil
	case core.LineageSystemDesign:
		_, err = s.Store.GetSystemDesign(r.Context(), node.ID)
		found = err == nil
	case core.LineageDecision:
		_, err = s.Store.GetDecision(r.Context(), node.ID)
		found = err == nil
	case core.LineageRepositoryPath:
		return s.Store.LineageNodeExists(r.Context(), node)
	case core.LineagePlanningSession:
		_, err = s.Store.GetPlanningSession(r.Context(), node.ID)
		found = err == nil
	case core.LineagePlanningBundle:
		_, err = s.Store.GetPlanningBundle(r.Context(), node.ID)
		found = err == nil
	case core.LineageWorkOrder:
		_, err = s.Store.GetWorkOrder(r.Context(), node.ID)
		found = err == nil
	case core.LineageEvidence:
		_, _, err = s.Store.GetArtifact(r.Context(), node.ID)
		found = err == nil
	case core.LineageBlueprintVersion:
		id, version, ok := versionNodeID(node.ID)
		if ok {
			_, found, err = s.Store.GetSpecVersion(r.Context(), id, version)
		}
	case core.LineageRequirementVersion:
		id, version, ok := versionNodeID(node.ID)
		if ok {
			_, err = s.Store.GetRequirementVersion(r.Context(), id, version)
			found = err == nil
		}
	case core.LineageReferenceDocumentVersion:
		id, version, ok := versionNodeID(node.ID)
		if ok {
			_, err = s.Store.GetReferenceDocumentVersion(r.Context(), id, version)
			found = err == nil
		}
	case core.LineageSystemDesignVersion:
		id, version, ok := versionNodeID(node.ID)
		if ok {
			_, err = s.Store.GetSystemDesignVersion(r.Context(), id, version)
			found = err == nil
		}
	case core.LineagePullRequest, core.LineageCommitRange, core.LineageVerdict:
		return s.Store.LineageNodeExists(r.Context(), node)
	}
	// Only a missing record lets the walk look for a link. The generic reader
	// refuses typed verification evidence, which a link still names. Any other
	// error is a failed read and never means that the record is missing.
	if err != nil && !errors.Is(err, store.ErrNotFound) && !errors.Is(err, store.ErrVerificationAccess) {
		return false, err
	}
	if found {
		return true, nil
	}
	// A root without a record exists only on a link. One indexed probe of
	// the root's source and destination sides answers that, so a made-up ID
	// never reads the workspace's links (component-lineage).
	return s.Store.LineageNodeExists(r.Context(), node)
}

// lineageNodeLabels resolves every label with a fixed set of workspace-scoped
// reads. Requirement and task views can label a whole bounded neighborhood
// without turning each rendered node into another database round trip.
func (s *Server) lineageNodeLabels(r *http.Request, nodes []core.LineageNode, preloadedArtifacts []core.Artifact, preloadedSessions []core.PlanningSession) (map[core.LineageNode]string, error) {
	recordNodes := nodes
	if preloadedSessions != nil {
		recordNodes = make([]core.LineageNode, 0, len(nodes))
		for _, node := range nodes {
			if node.Type != core.LineagePlanningSession {
				recordNodes = append(recordNodes, node)
			}
		}
	}
	records, err := s.Store.ListLineageNodeRecords(r.Context(), recordNodes)
	if err != nil {
		return nil, err
	}
	if preloadedSessions != nil {
		wanted := make(map[string]core.LineageNode)
		for _, node := range nodes {
			if node.Type == core.LineagePlanningSession {
				wanted[node.ID] = node
			}
		}
		for _, session := range preloadedSessions {
			if node, ok := wanted[session.ID]; ok {
				records[node] = store.LineageNodeRecord{Title: session.Title}
			}
		}
	}
	artifacts := preloadedArtifacts
	if artifacts == nil {
		artifacts, err = s.Store.ListArtifactsForLineage(r.Context(), nodes)
		if err != nil {
			return nil, err
		}
	}
	artifactByID := make(map[string]core.Artifact, len(artifacts))
	for _, artifact := range artifacts {
		artifactByID[artifact.ID] = artifact
	}
	labels := make(map[core.LineageNode]string, len(nodes))
	for _, node := range nodes {
		labels[node] = lineageNodeLabel(node, records, artifactByID)
	}
	return labels, nil
}

func lineageNodeLabel(
	node core.LineageNode,
	records map[core.LineageNode]store.LineageNodeRecord,
	artifacts map[string]core.Artifact,
) string {
	record, exists := records[node]
	switch node.Type {
	case core.LineageTask, core.LineageBlueprint:
		if exists {
			return firstLabel(record.Title, node.ID)
		}
	case core.LineageRequirement:
		if exists {
			return firstLabel(record.Title, record.Slug, node.ID)
		}
	case core.LineagePlanningSession:
		if exists {
			return firstLabel(record.Title, "Planning session "+node.ID)
		}
	case core.LineageWorkOrder:
		if exists {
			return fmt.Sprintf("%s work order for %s", record.Stage, record.TaskID)
		}
	case core.LineageEvidence:
		if artifact, ok := artifacts[node.ID]; ok {
			return firstLabel(artifact.Name, "Evidence "+node.ID)
		}
	case core.LineageBlueprintVersion:
		if id, version, ok := versionNodeID(node.ID); ok {
			if exists {
				return fmt.Sprintf("%s blueprint v%d", firstLabel(record.Title, id), version)
			}
		}
	case core.LineageRequirementVersion:
		if id, version, ok := versionNodeID(node.ID); ok {
			if exists {
				return fmt.Sprintf("%s requirement v%d", firstLabel(record.Title, id), version)
			}
		}
	case core.LineageReferenceDocument:
		if exists {
			return firstLabel(record.Title, "Reference document "+node.ID)
		}
	case core.LineageReferenceDocumentVersion:
		if id, version, ok := versionNodeID(node.ID); ok && exists {
			return fmt.Sprintf("%s reference document v%d", firstLabel(record.Title, id), version)
		}
	case core.LineageSystemDesign:
		if exists {
			return firstLabel(record.Title, record.Slug, node.ID)
		}
	case core.LineageSystemDesignVersion:
		if id, version, ok := versionNodeID(node.ID); ok && exists {
			return fmt.Sprintf("%s system design v%d", firstLabel(record.Title, id), version)
		}
	case core.LineageDecision:
		if exists {
			return firstLabel(record.Title, "Decision "+node.ID)
		}
	case core.LineageRepositoryPath:
		if exists {
			return firstLabel(record.Title, node.ID)
		}
	case core.LineagePullRequest:
		return "Pull request " + node.ID
	case core.LineageCommitRange:
		return "Commit range " + node.ID
	case core.LineageVerdict:
		return "Review verdict " + strings.TrimPrefix(node.ID, "review:")
	}
	return strings.ReplaceAll(string(node.Type), "_", " ") + " " + node.ID
}

func applyLineageLabels(graph *core.LineageTraversal, labels map[core.LineageNode]string) {
	for index := range graph.Nodes {
		graph.Nodes[index].Label = labels[graph.Nodes[index]]
	}
	for index := range graph.Roots {
		graph.Roots[index].Label = labels[graph.Roots[index]]
	}
}

func versionNodeID(value string) (string, int, bool) {
	index := strings.LastIndex(value, ":v")
	if index <= 0 {
		return "", 0, false
	}
	version, err := strconv.Atoi(value[index+2:])
	return value[:index], version, err == nil && version > 0
}
func firstLabel(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return "Unknown lineage node"
}
