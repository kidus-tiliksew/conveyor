package core

import "errors"

// StatusStepText is the text of the default next step, status: the refused
// act has no next step of its own, so the step sends the actor to the task
// status read, which states what the task waits for and who acts next
// (req-refusal-next-step AC-1.2; DEC-184(1); feature-refusal-next-step).
const StatusStepText = "There is no action to take here. Check the task status."

// StatusStep is the status step for taskID, taken by actor. A person's route
// names RefusalOperator and an agent call names RefusalThisAgent. The tool and
// the command carry the real task ID (req-refusal-next-step AC-1.5). With no
// task ID, for a request that failed before it resolved a task, the step names
// the status read in words only and invents no ID.
func StatusStep(taskID string, actor RefusalActor) *RefusalStep {
	step := &RefusalStep{Actor: actor, Text: StatusStepText}
	if taskID != "" {
		step.Tool = `get_task_status({"task_id":"` + taskID + `"})`
		step.Command = "conveyor task status " + taskID
	}
	return step
}

// FactoryStep is a next step that Conveyor takes by itself: the text names the
// work the factory has scheduled (DEC-185; feature-stops-clear-themselves).
func FactoryStep(text string) *RefusalStep {
	return &RefusalStep{Actor: RefusalFactory, Text: text}
}

// OperatorStep is a next step that a person takes, with the command that does
// it when one exists.
func OperatorStep(text, command string) *RefusalStep {
	return &RefusalStep{Actor: RefusalOperator, Text: text, Command: command}
}

// WithActor returns a copy of r whose next step names actor. A refusal that a
// shared guard builds for both an agent call and a person's route takes the
// caller's actor this way. A step that Conveyor takes keeps its actor.
func (r *Refusal) WithActor(actor RefusalActor) *Refusal {
	if r == nil || r.NextStep == nil || r.NextStep.Actor == RefusalFactory || r.NextStep.Actor == actor {
		return r
	}
	copied := *r
	step := *r.NextStep
	step.Actor = actor
	copied.NextStep = &step
	return &copied
}

// RefusalCodeOf is the code of the typed refusal in err's chain, or empty
// when err holds none.
func RefusalCodeOf(err error) string {
	var refusal *Refusal
	if errors.As(err, &refusal) {
		return refusal.Code
	}
	return ""
}
