package store

import (
	"cmp"
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

type memoryArtifact struct {
	meta    core.Artifact
	content []byte
	links   []core.Artifact
}

type memoryArtifactKey struct {
	workspace string
	id        string
}

// ArtifactMetadataPageSize bounds one chunk of a chunked artifact metadata read.
const ArtifactMetadataPageSize = 100

// ArtifactOwners names the task, requirement, planning-session, and crate IDs
// a scoped metadata read may return.
type ArtifactOwners struct {
	TaskIDs        []string
	RequirementIDs []string
	SessionIDs     []string
	CrateIDs       []string
}

// ArtifactOwnerReader selects association metadata for named owners without a
// workspace-wide listing.
type ArtifactOwnerReader interface {
	ListArtifactsForOwners(context.Context, ArtifactOwners) ([]core.Artifact, error)
}

// ArtifactListPageHook, when set by tests, runs after the listing's
// high-water read and before its listing statement, so a concurrent insert
// can prove the bound.
var ArtifactListPageHook func()

// ArtifactOwnerIDs returns unique non-empty owner IDs in first-seen order.
func ArtifactOwnerIDs(ids []string) []string {
	ids = UniqueTaskIDs(ids)
	n := 0
	for _, id := range ids {
		if id == "" {
			continue
		}
		ids[n] = id
		n++
	}
	return ids[:n]
}

func ownerIDSet(ids []string) map[string]struct{} {
	ids = ArtifactOwnerIDs(ids)
	out := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		out[id] = struct{}{}
	}
	return out
}

func artifactOwnedBy(artifact core.Artifact, tasks, requirements, sessions, crates map[string]struct{}) bool {
	if artifact.CrateID != "" {
		if _, ok := crates[artifact.CrateID]; ok {
			return true
		}
	}
	if artifact.TaskID != "" {
		if _, ok := tasks[artifact.TaskID]; ok {
			return true
		}
	}
	if artifact.RequirementID != "" {
		if _, ok := requirements[artifact.RequirementID]; ok {
			return true
		}
	}
	if artifact.PlanningSessionID != "" {
		if _, ok := sessions[artifact.PlanningSessionID]; ok {
			return true
		}
	}
	return false
}

func RunArtifactListPageHook() {
	if ArtifactListPageHook != nil {
		ArtifactListPageHook()
	}
}

// ArtifactRefusal is a CreateArtifact error that the caller's own input
// caused, such as a bad role, media type, or attachment target. Each store
// marks one only at the check that found the fault, so an error without the
// mark is a store failure, also when it wraps ErrNotFound. Error and Unwrap
// keep the text and the sentinels of the marked error.
type ArtifactRefusal struct{ cause error }

// RefuseArtifact marks err as an ArtifactRefusal.
func RefuseArtifact(err error) error { return &ArtifactRefusal{cause: err} }

func (r *ArtifactRefusal) Error() string { return r.cause.Error() }

func (r *ArtifactRefusal) Unwrap() error { return r.cause }

func (m *memory) CreateArtifact(ctx context.Context, artifact core.Artifact, content []byte) (core.Artifact, error) {
	if artifact.Role == core.ArtifactRoleTypedVerificationEvidence {
		return core.Artifact{}, ErrVerificationAccess
	}
	if artifact.Role == core.ArtifactRolePlanningContext {
		return core.Artifact{}, RefusePlanningArtifactPath()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	// A bound claim act writes its artifact only for the order it was
	// judged for (component-mcp-protocol v48 invariant 8).
	if _, bound := ClaimBindingFromContext(ctx); bound {
		if err := m.claimBindingRefusalLocked(ctx, artifact.TaskID, ""); err != nil {
			return core.Artifact{}, err
		}
	}
	return m.createArtifactLocked(ctx, artifact, content)
}

func (m *memory) createArtifactLocked(ctx context.Context, artifact core.Artifact, content []byte) (core.Artifact, error) {
	media, err := core.ValidateArtifactMedia(artifact.ContentType, content)
	if err != nil {
		return core.Artifact{}, RefuseArtifact(err)
	}
	artifact.ContentType = media
	workspace := workspaceOrDefault(ctx, artifact.Workspace)
	if artifact.Workspace != "" && artifact.Workspace != workspace {
		return core.Artifact{}, fmt.Errorf("artifact workspace mismatch")
	}
	artifact.Workspace = workspace
	if artifact.Role == "" {
		artifact.Role = core.ArtifactRoleTaskContext
	}
	if !artifact.Role.Valid() {
		return core.Artifact{}, RefuseArtifact(fmt.Errorf("invalid artifact role %q", artifact.Role))
	}
	artifact.ID = fmt.Sprintf("%x", sha256.Sum256(content))
	artifact.SizeBytes = int64(len(content))
	if err := artifact.ValidateAttachmentTarget(); err != nil {
		return core.Artifact{}, RefuseArtifact(err)
	}
	if artifact.RequirementID != "" {
		if _, ok := m.requirements[memoryScopedKey{workspace: artifact.Workspace, id: artifact.RequirementID}]; !ok {
			return core.Artifact{}, RefuseArtifact(fmt.Errorf("artifact attachment does not belong to workspace %s", artifact.Workspace))
		}
	}
	if artifact.PlanningSessionID != "" {
		if _, ok := m.planningSessions[memoryScopedKey{workspace: artifact.Workspace, id: artifact.PlanningSessionID}]; !ok {
			return core.Artifact{}, RefuseArtifact(fmt.Errorf("artifact attachment does not belong to workspace %s", artifact.Workspace))
		}
	}
	if artifact.CrateID != "" {
		if _, ok := m.crates[memoryScopedKey{workspace: artifact.Workspace, id: artifact.CrateID}]; !ok {
			return core.Artifact{}, RefuseArtifact(fmt.Errorf("artifact attachment does not belong to workspace %s", artifact.Workspace))
		}
	}
	if artifact.Role == core.ArtifactRoleTypedVerificationEvidence {
		if artifact.TaskID == "" {
			return core.Artifact{}, fmt.Errorf("typed evidence requires a task")
		}
		if _, err := core.ValidateTypedVerificationArtifact(artifact.ContentType, content); err != nil {
			return core.Artifact{}, err
		}
	}
	if artifact.Role == core.ArtifactRoleVerificationEvidence {
		if artifact.TaskID == "" {
			return core.Artifact{}, RefuseArtifact(fmt.Errorf("verification evidence must be attached directly to one task"))
		}
		task, ok := m.tasks[artifact.TaskID]
		if !ok || task.Workspace != artifact.Workspace {
			return core.Artifact{}, RefuseArtifact(fmt.Errorf("verification evidence task does not belong to workspace %s", artifact.Workspace))
		}
		normalized, err := core.ValidateVerificationEvidenceArtifact(artifact.ContentType, content)
		if err != nil {
			return core.Artifact{}, RefuseArtifact(err)
		}
		artifact.ContentType = normalized
	}
	if artifact.CreatedAt.IsZero() {
		artifact.CreatedAt = time.Now().UTC()
	}
	key := memoryArtifactKey{workspace: artifact.Workspace, id: artifact.ID}
	if existing, ok := m.artifacts[key]; ok {
		artifact.Name, artifact.ContentType, artifact.SizeBytes, artifact.CreatedAt = existing.meta.Name, existing.meta.ContentType, existing.meta.SizeBytes, existing.meta.CreatedAt
		for _, link := range existing.links {
			if link.Workspace == artifact.Workspace && link.TaskID == artifact.TaskID && link.RequirementID == artifact.RequirementID && link.PlanningSessionID == artifact.PlanningSessionID && link.CrateID == artifact.CrateID && link.Role == artifact.Role {
				return link, nil
			}
		}
		existing.links = append(existing.links, artifact)
		m.artifacts[key] = existing
		return artifact, nil
	}
	m.artifacts[key] = memoryArtifact{meta: artifact, content: append([]byte(nil), content...), links: []core.Artifact{artifact}}
	return artifact, nil
}

func (m *memory) artifactForRead(ctx context.Context, id string) (memoryArtifact, bool) {
	if workspace, scoped := WorkspaceFromContext(ctx); scoped {
		artifact, ok := m.artifacts[memoryArtifactKey{workspace: workspace, id: id}]
		return artifact, ok
	}
	var match memoryArtifact
	found := false
	for key, artifact := range m.artifacts {
		if key.id != id {
			continue
		}
		if found {
			return memoryArtifact{}, false
		}
		match = artifact
		found = true
	}
	return match, found
}

func (m *memory) GetArtifact(ctx context.Context, id string) (core.Artifact, []byte, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	artifact, ok := m.artifactForRead(ctx, id)
	if !ok {
		return core.Artifact{}, nil, fmt.Errorf("%w: artifact %s", ErrNotFound, id)
	}
	// Content-addressed bytes may have several roles. Any typed evidence link
	// requires the provenance-scoped reader, regardless of insertion order.
	if artifact.meta.Role == core.ArtifactRoleTypedVerificationEvidence {
		return core.Artifact{}, nil, ErrVerificationAccess
	}
	for _, link := range artifact.links {
		if link.Role == core.ArtifactRoleTypedVerificationEvidence {
			return core.Artifact{}, nil, ErrVerificationAccess
		}
	}
	return artifact.meta, append([]byte(nil), artifact.content...), nil
}

func (m *memory) GetArtifactForPlanningSession(ctx context.Context, id, sessionID string) (core.Artifact, []byte, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	artifact, ok := m.artifactForRead(ctx, id)
	if !ok {
		return core.Artifact{}, nil, fmt.Errorf("%w: artifact %s", ErrNotFound, id)
	}
	for _, link := range artifact.links {
		if sessionID != "" && link.PlanningSessionID == sessionID {
			return link, append([]byte(nil), artifact.content...), nil
		}
	}
	return core.Artifact{}, nil, fmt.Errorf("%w: artifact %s", ErrNotFound, id)
}

func (m *memory) ListArtifacts(ctx context.Context) ([]core.Artifact, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []core.Artifact
	workspace, scoped := WorkspaceFromContext(ctx)
	for key, artifact := range m.artifacts {
		if scoped && workspace != "" && key.workspace != workspace {
			continue
		}
		out = append(out, artifact.links...)
	}
	// Equal creation times keep a stable (id, role) order, the SQL listings'
	// ORDER BY a.created_at,a.id,l.role (component-persistence).
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		if out[i].ID != out[j].ID {
			return out[i].ID < out[j].ID
		}
		return out[i].Role < out[j].Role
	})
	return out, nil
}

// ListArtifactPage pages the ListArtifacts rows. The owner columns break ties
// between the links of one artifact that share a role.
func (m *memory) ListArtifactPage(ctx context.Context, page PageQuery) ([]core.Artifact, int, error) {
	if err := page.Validate(); err != nil {
		return nil, 0, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	links := m.artifactLinksLocked(ctx, func(core.Artifact) bool { return true })
	window, total := memoryWindow(page, links, func(a, b core.Artifact) int {
		return cmp.Or(compareArtifactRows(a, b), cmp.Compare(a.TaskID, b.TaskID),
			cmp.Compare(a.RequirementID, b.RequirementID), cmp.Compare(a.PlanningSessionID, b.PlanningSessionID), cmp.Compare(a.CrateID, b.CrateID))
	})
	return window, total, nil
}

// artifactLinksLocked collects the workspace's artifact links that keep
// selects, unordered. The caller holds the read lock.
func (m *memory) artifactLinksLocked(ctx context.Context, keep func(core.Artifact) bool) []core.Artifact {
	links := []core.Artifact{}
	workspace, scoped := WorkspaceFromContext(ctx)
	for key, artifact := range m.artifacts {
		if scoped && workspace != "" && key.workspace != workspace {
			continue
		}
		for _, link := range artifact.links {
			if keep(link) {
				links = append(links, link)
			}
		}
	}
	return links
}

// compareArtifactRows is the SQL listings' ORDER BY
// a.created_at,a.id,l.role (component-persistence).
func compareArtifactRows(a, b core.Artifact) int {
	return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID), cmp.Compare(a.Role, b.Role))
}

func (m *memory) ListArtifactsForOwners(ctx context.Context, owners ArtifactOwners) ([]core.Artifact, error) {
	tasks := ownerIDSet(owners.TaskIDs)
	requirements := ownerIDSet(owners.RequirementIDs)
	sessions := ownerIDSet(owners.SessionIDs)
	crates := ownerIDSet(owners.CrateIDs)
	if len(tasks)+len(requirements)+len(sessions)+len(crates) == 0 {
		return []core.Artifact{}, nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := m.artifactLinksLocked(ctx, func(link core.Artifact) bool {
		return artifactOwnedBy(link, tasks, requirements, sessions, crates)
	})
	slices.SortFunc(out, compareArtifactRows)
	return out, nil
}

func (m *memory) ListArtifactsForLineage(ctx context.Context, nodes []core.LineageNode) ([]core.Artifact, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	wanted := make(map[core.LineageNode]bool, len(nodes))
	rank := make(map[core.LineageNode]int, len(nodes))
	for index, node := range nodes {
		if !node.Valid() {
			continue
		}
		wanted[node] = true
		if _, exists := rank[node]; !exists {
			rank[node] = index
		}
	}
	workspace, scoped := WorkspaceFromContext(ctx)
	var out []core.Artifact
	artifactRanks := map[string]int{}
	for key, artifact := range m.artifacts {
		if scoped && workspace != "" && key.workspace != workspace {
			continue
		}
		for _, link := range artifact.links {
			matchedRank := len(nodes)
			matched := false
			for _, node := range []core.LineageNode{{Type: core.LineageTask, ID: link.TaskID}, {Type: core.LineageRequirement, ID: link.RequirementID}, {Type: core.LineagePlanningSession, ID: link.PlanningSessionID}, {Type: core.LineageEvidence, ID: link.ID}} {
				if node.Type == core.LineageEvidence && !link.EligibleVerificationEvidence() {
					continue
				}
				if wanted[node] && rank[node] < matchedRank {
					matched, matchedRank = true, rank[node]
				}
			}
			if matched {
				out = append(out, link)
				key := artifactLineageLinkKey(link)
				if prior, exists := artifactRanks[key]; !exists || matchedRank < prior {
					artifactRanks[key] = matchedRank
				}
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		leftRank := artifactRanks[artifactLineageLinkKey(out[i])]
		rightRank := artifactRanks[artifactLineageLinkKey(out[j])]
		if leftRank != rightRank {
			return leftRank < rightRank
		}
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return artifactLineageLinkKey(out[i]) < artifactLineageLinkKey(out[j])
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out, nil
}

func artifactLineageLinkKey(artifact core.Artifact) string {
	return strings.Join([]string{artifact.ID, string(artifact.Role), artifact.TaskID, artifact.RequirementID, artifact.PlanningSessionID, artifact.CrateID}, "\x00")
}

// AttachPlanningArtifact checks the target under the store lock, which every
// claim and crate edit also takes, and then writes the file and its link.
func (m *memory) AttachPlanningArtifact(ctx context.Context, artifact core.Artifact, content []byte) (core.Artifact, error) {
	artifact, err := PreparePlanningArtifact(artifact, content)
	if err != nil {
		return core.Artifact{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	workspace := workspaceOrDefault(ctx, artifact.Workspace)
	if artifact.TaskID != "" {
		task, ok := m.tasks[artifact.TaskID]
		if !ok || task.Workspace != workspace {
			return core.Artifact{}, RefusePlanningArtifactTarget("task", artifact.TaskID)
		}
		var orders []core.WorkOrder
		for _, order := range m.workOrders {
			if order.TaskID == task.ID {
				orders = append(orders, order)
			}
		}
		if err := CheckPlanningArtifactTask(task, orders); err != nil {
			return core.Artifact{}, err
		}
	} else {
		crate, ok := m.crates[memoryScopedKey{workspace: workspace, id: artifact.CrateID}]
		if !ok {
			return core.Artifact{}, RefusePlanningArtifactTarget("crate", artifact.CrateID)
		}
		if err := CheckPlanningArtifactCrate(crate.ID, crate.State); err != nil {
			return core.Artifact{}, err
		}
	}
	return m.createArtifactLocked(ctx, artifact, content)
}
