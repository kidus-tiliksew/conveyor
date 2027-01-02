package workorder

import (
	"context"
	"fmt"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// Planning file scopes name the owner a file came from.
const (
	PlanningArtifactScopeTask  = "task"
	PlanningArtifactScopeCrate = "crate"
)

// PlanningArtifactReference is the metadata of one planning file that a
// person attached to the order's task or to its crate. It carries no bytes,
// so a large mockup never weighs on the order. A worker reads the bytes with
// read_artifact. It is informative background, not authority, and it is kept
// apart from lineage context and review evidence.
type PlanningArtifactReference struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	ContentType string            `json:"content_type"`
	SizeBytes   int64             `json:"size_bytes"`
	SHA256      string            `json:"sha256"`
	Scope       string            `json:"scope"`
	Role        core.ArtifactRole `json:"role"`
	CreatedAt   time.Time         `json:"created_at"`
	WorkOrderID string            `json:"work_order_id"`
	ReadTool    string            `json:"read_tool"`
}

// planningArtifactStages are the stages whose orders list planning files.
// A risk order rates only its stored subject.
func planningArtifactStage(stage core.Stage) bool {
	switch stage {
	case core.StageSpec, core.StageImplement, core.StageVerify, core.StageReview:
		return true
	}
	return false
}

// planningArtifactsForOrder reads the planning files of the order's task and
// of its crate with one owner read, bounded by those two owners. more is
// true when more than store.MaxPlanningArtifacts exist.
func planningArtifactsForOrder(ctx context.Context, st store.Store, order core.WorkOrder, task core.Task) (selected []core.Artifact, more bool, err error) {
	if !planningArtifactStage(order.Stage) {
		return nil, false, nil
	}
	crateID := task.TaskCrateID()
	owners := store.ArtifactOwners{TaskIDs: []string{task.ID}}
	if crateID != "" {
		owners.CrateIDs = []string{crateID}
	}
	links, err := st.ListArtifactsForOwners(ctx, owners)
	if err != nil {
		return nil, false, fmt.Errorf("read planning files of task %s: %w", task.ID, err)
	}
	selected, more = store.SelectPlanningArtifacts(links, task.ID, crateID)
	return selected, more, nil
}

func planningArtifactReferences(orderID string, artifacts []core.Artifact) []PlanningArtifactReference {
	if len(artifacts) == 0 {
		return nil
	}
	out := make([]PlanningArtifactReference, 0, len(artifacts))
	for _, artifact := range artifacts {
		scope := PlanningArtifactScopeTask
		if artifact.CrateID != "" {
			scope = PlanningArtifactScopeCrate
		}
		out = append(out, PlanningArtifactReference{
			ID: artifact.ID, Name: artifact.Name, ContentType: artifact.ContentType, SizeBytes: artifact.SizeBytes,
			SHA256: artifact.ID, Scope: scope, Role: artifact.Role, CreatedAt: artifact.CreatedAt,
			WorkOrderID: orderID, ReadTool: "read_artifact",
		})
	}
	return out
}
