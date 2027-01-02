package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// MaxPlanningArtifacts bounds the planning files one work order lists, for
// the task and its crate together. The list holds metadata only, so the
// order stays small whatever the files weigh.
const MaxPlanningArtifacts = 50

// PlanningArtifactWriter attaches a planning file to an open task or crate.
// Each backend checks the target under the same locks that a claim and a
// crate edit take, so no claim or close can commit between the check and
// the write.
type PlanningArtifactWriter interface {
	AttachPlanningArtifact(ctx context.Context, artifact core.Artifact, content []byte) (core.Artifact, error)
}

// errPlanningArtifactPath refuses a planning file on the ordinary artifact
// write, which does not check that work has not started.
var errPlanningArtifactPath = fmt.Errorf("a planning file must be attached through the planning file upload")

// RefusePlanningArtifactPath is the CreateArtifact refusal of a planning file.
func RefusePlanningArtifactPath() error { return RefuseArtifact(errPlanningArtifactPath) }

// PreparePlanningArtifact checks the parts of a planning file that need no
// stored state: its role, its one owner, and its type and bytes. It returns
// the artifact with its bare media type.
func PreparePlanningArtifact(artifact core.Artifact, content []byte) (core.Artifact, error) {
	if artifact.Role == "" {
		artifact.Role = core.ArtifactRolePlanningContext
	}
	if artifact.Role != core.ArtifactRolePlanningContext {
		return core.Artifact{}, RefuseArtifact(fmt.Errorf("a planning file has role %s, not %s", core.ArtifactRolePlanningContext, artifact.Role))
	}
	if err := artifact.ValidateAttachmentTarget(); err != nil {
		return core.Artifact{}, RefuseArtifact(err)
	}
	media, err := core.ValidateArtifactMedia(artifact.ContentType, content)
	if err != nil {
		return core.Artifact{}, RefuseArtifact(err)
	}
	media, err = core.ValidatePlanningArtifact(media, content)
	if err != nil {
		return core.Artifact{}, RefuseArtifact(err)
	}
	artifact.ContentType = media
	return artifact, nil
}

// CheckPlanningArtifactTask refuses a planning file for a finished task and
// for a task whose implement, verify, or review work has been claimed, so a
// file never changes what a worker already read.
func CheckPlanningArtifactTask(task core.Task, orders []core.WorkOrder) error {
	if core.TaskTerminal(task.State) {
		return RefuseArtifact(fmt.Errorf("task %s is %s, so it takes no planning file. Nothing changed", task.ID, task.State))
	}
	if order, started := TaskWorkStarted(orders); started {
		return RefuseArtifact(fmt.Errorf("task %s takes no planning file because its %s work order %s has been claimed. Nothing changed", task.ID, order.Stage, order.ID))
	}
	return nil
}

// CheckPlanningArtifactCrate refuses a planning file for a closed crate.
func CheckPlanningArtifactCrate(crateID string, state CrateState) error {
	if state != CrateOpen {
		return RefuseArtifact(fmt.Errorf("crate %s is closed, so it takes no planning file. Nothing changed", crateID))
	}
	return nil
}

// PlanningArtifactCrateRefusal turns the crate lock's missing and closed
// answers into planning file refusals and keeps every other error.
func PlanningArtifactCrateRefusal(crateID string, err error) error {
	var missing *CrateNotFoundError
	if errors.As(err, &missing) {
		return RefusePlanningArtifactTarget("crate", crateID)
	}
	var closed *CrateClosedError
	if errors.As(err, &closed) {
		return CheckPlanningArtifactCrate(crateID, CrateClosed)
	}
	return err
}

// RefusePlanningArtifactTarget refuses a planning file whose task or crate the
// workspace does not have.
func RefusePlanningArtifactTarget(kind, id string) error {
	return RefuseArtifact(fmt.Errorf("%w: %s %s", ErrNotFound, kind, id))
}

// SelectPlanningArtifacts keeps the planning files of one task and its crate
// from an owner read, oldest first, at most MaxPlanningArtifacts. more is
// true when the read held more. A content address attached to both keeps
// only its task link.
func SelectPlanningArtifacts(links []core.Artifact, taskID, crateID string) (selected []core.Artifact, more bool) {
	seen := map[string]bool{}
	selected = []core.Artifact{}
	keep := func(match func(core.Artifact) bool) {
		for _, link := range links {
			if link.Role != core.ArtifactRolePlanningContext || seen[link.ID] || !match(link) {
				continue
			}
			seen[link.ID] = true
			if len(selected) == MaxPlanningArtifacts {
				more = true
				continue
			}
			selected = append(selected, link)
		}
	}
	keep(func(link core.Artifact) bool { return taskID != "" && link.TaskID == taskID })
	keep(func(link core.Artifact) bool { return crateID != "" && link.CrateID == crateID })
	return selected, more
}
