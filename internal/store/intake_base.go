package store

import (
	"context"
	"encoding/json"
)

// RetargetBaseBefore reads the before-value of a join or a workspace edit.
// Older membership events and edits of other tasks have no matching value.
func RetargetBaseBefore(workspace, taskID, kind string, payload []byte) (string, error) {
	if kind == TaskCrateSetEvent {
		var move TaskCrateMovePayload
		if err := json.Unmarshal(payload, &move); err != nil {
			return "", err
		}
		if move.TaskID == taskID {
			return move.PreviousBaseBranch, nil
		}
		return "", nil
	}
	var edit CrateEventPayload
	if err := json.Unmarshal(payload, &edit); err != nil {
		return "", err
	}
	if edit.WorkspaceID == workspace {
		for _, change := range edit.RetargetedTasks {
			if change.TaskID == taskID {
				return change.PreviousBaseBranch, nil
			}
		}
	}
	return "", nil
}

func (m *memory) FirstCrateRetargetBase(ctx context.Context, taskID string) (string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	ws := workspaceOrDefault(ctx, "")
	task, ok := m.tasks[taskID]
	if !ok || (ws != "" && task.Workspace != ws) {
		return "", nil
	}
	var first int64
	var base string
	for _, key := range []string{taskID, ""} {
		for _, event := range m.events[key] {
			switch event.Kind {
			case TaskCrateSetEvent, CrateUpdatedEvent, CrateClosedEvent, CrateReopenedEvent:
				before, err := RetargetBaseBefore(task.Workspace, taskID, event.Kind, event.Payload)
				if err != nil {
					return "", err
				}
				if before != "" && (first == 0 || event.ID < first) {
					first, base = event.ID, before
				}
			}
		}
	}
	return base, nil
}
