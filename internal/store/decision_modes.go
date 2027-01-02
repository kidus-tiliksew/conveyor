package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// DecisionModeScope is the level at which a person sets a decision mode.
type DecisionModeScope string

const (
	DecisionModeWorkspace DecisionModeScope = "workspace"
	DecisionModeCrate     DecisionModeScope = "crate"
	DecisionModeTask      DecisionModeScope = "task"
)

// DecisionModeTarget names one level: the bound workspace itself, one of its
// crates, or one of its tasks.
type DecisionModeTarget struct {
	Scope DecisionModeScope
	ID    string
}

// DecisionModeSource is the level that decided the effective mode. It is
// default when no level sets one.
type DecisionModeSource string

const decisionModeDefault DecisionModeSource = "default"

// DecisionModeSetting is one level's own choice with the mode that applies
// there. Mode is nil when the level sets none.
type DecisionModeSetting struct {
	Mode          *core.DecisionMode `json:"mode"`
	EffectiveMode core.DecisionMode  `json:"effective_mode"`
	Source        DecisionModeSource `json:"source"`
}

// DecisionModeChangedEvent records one real change of a level's own choice. A
// task's event belongs to the task. The other two have no task.
const DecisionModeChangedEvent = "decision_mode.changed"

var (
	// ErrDecisionModeInvalid refuses a mode or level that Conveyor does not know,
	// and a workspace write that names no mode.
	ErrDecisionModeInvalid = errors.New("invalid decision mode")
	// ErrDecisionModeActor refuses a write by anyone but a person. The routes
	// check the credential first, and this holds for every other caller.
	ErrDecisionModeActor = errors.New("only a person can change a decision mode")
)

// DecisionModeStore holds the mode that a person sets on a workspace, a crate
// or a task. Every read resolves against the current rows, so a parent's change
// or a task's move to another crate shows at once and no level keeps a copy.
type DecisionModeStore interface {
	// GetDecisionMode returns ErrNotFound for a target outside the bound
	// workspace, also when the target sets no mode.
	GetDecisionMode(context.Context, DecisionModeTarget) (DecisionModeSetting, error)
	// SetDecisionMode stores mode and its audit event together. An empty mode
	// clears a crate's or a task's choice, and a workspace always needs one. A
	// write that changes nothing records nothing.
	SetDecisionMode(context.Context, DecisionModeTarget, core.DecisionMode) (DecisionModeSetting, error)
	// TaskDecisionModes returns the three stored levels that decide a task's
	// mode, as trusted input for a decision policy.
	TaskDecisionModes(context.Context, string) (core.DecisionModes, error)
}

// CheckDecisionModeTarget accepts a known level with an ID. The workspace level
// has only the bound workspace, so any other ID reads as missing.
func CheckDecisionModeTarget(workspace string, target DecisionModeTarget) error {
	if workspace == "" {
		return ErrWorkspaceRequired
	}
	switch target.Scope {
	case DecisionModeWorkspace:
		if target.ID != workspace {
			return DecisionModeTargetNotFound(target)
		}
	case DecisionModeCrate, DecisionModeTask:
		if target.ID == "" {
			return DecisionModeTargetNotFound(target)
		}
	default:
		return fmt.Errorf("%w: unknown level %q", ErrDecisionModeInvalid, target.Scope)
	}
	return nil
}

// CheckDecisionModeWrite refuses a write before any backend reads or locks a
// row. actor is the one RequireActor returned.
func CheckDecisionModeWrite(actor Actor, workspace string, target DecisionModeTarget, mode core.DecisionMode) error {
	if actor.Role != core.ActorHuman {
		return ErrDecisionModeActor
	}
	if err := CheckDecisionModeTarget(workspace, target); err != nil {
		return err
	}
	switch mode {
	case core.DecisionModeAsk, core.DecisionModeAuto, core.DecisionModeProductOnly:
		return nil
	case "":
		if target.Scope != DecisionModeWorkspace {
			return nil
		}
		return fmt.Errorf("%w: a workspace needs a mode", ErrDecisionModeInvalid)
	}
	return fmt.Errorf("%w: %q", ErrDecisionModeInvalid, mode)
}

func DecisionModeTargetNotFound(target DecisionModeTarget) error {
	return fmt.Errorf("%w: %s %s", ErrNotFound, target.Scope, target.ID)
}

// ProjectDecisionMode gives one level's setting from the stored values of that
// level and its parents. A stored value that this build does not know counts as
// Ask at its own level. It never falls through to a parent that allows more.
func ProjectDecisionMode(scope DecisionModeScope, modes core.DecisionModes) DecisionModeSetting {
	setting := DecisionModeSetting{EffectiveMode: modes.Effective(), Source: decisionModeDefault}
	for _, level := range []struct {
		scope DecisionModeScope
		mode  core.DecisionMode
	}{{DecisionModeTask, modes.Task}, {DecisionModeCrate, modes.Crate}, {DecisionModeWorkspace, modes.Workspace}} {
		if level.mode == "" {
			continue
		}
		setting.Source = DecisionModeSource(level.scope)
		if level.scope == scope {
			mode := core.DecisionModes{Workspace: level.mode}.Effective()
			setting.Mode = &mode
		}
		break
	}
	return setting
}

// DecisionModeEvent is the audit event of a change from old to next. An unset
// value is null.
func DecisionModeEvent(target DecisionModeTarget, old, next core.DecisionMode) core.Event {
	optional := func(mode core.DecisionMode) any {
		if mode == "" {
			return nil
		}
		return mode
	}
	event := core.Event{Kind: DecisionModeChangedEvent, Payload: core.JSONPayload(map[string]any{
		"scope": target.Scope, "id": target.ID, "from": optional(old), "to": optional(next),
	})}
	if target.Scope == DecisionModeTask {
		event.TaskID = target.ID
	}
	return event
}

// TaskApprovalDefaults is what a new task takes for each routine approval that
// its request leaves out.
type TaskApprovalDefaults struct {
	PlanState     core.PlanState `json:"plan_state"`
	MergeApproval bool           `json:"merge_approval"`
}

// TaskApprovalDefaultsFor gives the defaults under one effective mode, and it
// is the only place that maps a mode's settings onto a task. Auto and
// Product-only leave both approvals off unless the workspace turned one on for
// that mode. Ask keeps the workspace's ordinary defaults, and a server without
// configuration asks for both approvals in Ask. A mode without its own pair,
// such as an unknown value, takes Ask's, so it never loses an approval.
func TaskApprovalDefaultsFor(cfg *config.Config, mode core.DecisionMode) TaskApprovalDefaults {
	if plan, merge, ok := modeApprovalChoices(cfg, mode); ok {
		defaults := TaskApprovalDefaults{PlanState: core.PlanNotRequired, MergeApproval: merge}
		if plan {
			defaults.PlanState = core.PlanNeeded
		}
		return defaults
	}
	defaults := TaskApprovalDefaults{PlanState: core.PlanNeeded, MergeApproval: true}
	if cfg != nil {
		defaults.MergeApproval = cfg.Execution.MergeApproval
		if state := core.PlanState(cfg.Execution.DefaultPlanState); state == core.PlanNotRequired {
			defaults.PlanState = state
		}
	}
	return defaults
}

// modeApprovalChoices reads the plan and merge choices of a mode whose
// approvals start off. It answers false for Ask, which keeps the ordinary
// defaults. A missing configuration leaves both off.
func modeApprovalChoices(cfg *config.Config, mode core.DecisionMode) (plan, merge, ok bool) {
	var execution config.ExecutionPolicy
	if cfg != nil {
		execution = cfg.Execution
	}
	switch mode {
	case core.DecisionModeAuto:
		return execution.AutoPlanApproval, execution.AutoMergeApproval, true
	case core.DecisionModeProductOnly:
		return execution.ProductOnlyPlanApproval, execution.ProductOnlyMergeApproval, true
	}
	return false, false, false
}

// ResolveTaskApprovalDefaults reads the mode that a new task of the bound
// workspace takes, from its crate when it names one, and gives its defaults. A
// failed read is an error, so it never turns an approval off or on. A backend
// that holds no modes has only the ordinary defaults.
func ResolveTaskApprovalDefaults(ctx context.Context, backend any, crateID string, cfg *config.Config) (TaskApprovalDefaults, error) {
	modes, ok := backend.(DecisionModeStore)
	workspace, bound := WorkspaceFromContext(ctx)
	if !ok || !bound || workspace == "" {
		return TaskApprovalDefaultsFor(cfg, core.DecisionModeAsk), nil
	}
	target := DecisionModeTarget{Scope: DecisionModeWorkspace, ID: workspace}
	if crateID != "" {
		target = DecisionModeTarget{Scope: DecisionModeCrate, ID: crateID}
	}
	setting, err := modes.GetDecisionMode(ctx, target)
	if err != nil {
		return TaskApprovalDefaults{}, err
	}
	return TaskApprovalDefaultsFor(cfg, setting.EffectiveMode), nil
}
