package store

import (
	"context"
	"errors"
	"fmt"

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
