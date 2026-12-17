package httpapi

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

type taskRecoverRequest struct {
	// The verification object decodes strictly: unknown fields and top-level
	// reason are refused (component-verification-service invariant 45).
	Verification *store.VerificationRecovery `json:"verification,omitempty"`
	RequestID    string                      `json:"request_id"`
	Direction    string                      `json:"direction"`
}

func (s *Server) recoverTask(w http.ResponseWriter, r *http.Request) {
	var request taskRecoverRequest
	raw, err := readBoundedBody(w, r, 1<<20)
	if errors.Is(err, errBodyTooLarge) {
		writeBodyTooLarge(w)
		return
	}
	if err != nil {
		http.Error(w, "invalid recovery request", http.StatusBadRequest)
		return
	}
	if len(strings.TrimSpace(string(raw))) > 0 {
		if err := core.DecodeVerificationRequest(raw, &request); err != nil {
			http.Error(w, "invalid recovery request", http.StatusBadRequest)
			return
		}
	}
	if request.RequestID == "" {
		request.RequestID = r.Header.Get("X-Idempotency-Key")
	}
	if _, err := core.NormalizeWorkOrderOperatorDirection(request.Direction); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	r, releaseRouting := s.holdRouting(r)
	defer releaseRouting()

	taskID := chi.URLParam(r, "id")
	task, err := s.Store.GetTask(r.Context(), taskID)
	if err != nil {
		writeTaskReadFailure(w, r, err)
		return
	}

	opts, err := s.nextActionOptions(r)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	inputs, err := s.Store.ReadActivityInputs(r.Context(), []string{task.ID}, opts.Now)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	opts.MarkersLoaded, opts.Markers = true, inputs.Markers
	opts.OrdersLoaded, opts.Orders = true, inputs.Orders
	projected, err := store.ReadNextActions(r.Context(), s.Store, []core.Task{task}, opts)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	action := projected[task.ID]

	if _, ok := findTaskRecoverChoice(action, func(c nextaction.Choice) bool {
		return strings.HasSuffix(c.Path, "/review-round/recover")
	}); ok {
		if request.Verification != nil {
			http.Error(w, "verification dispositions are only valid when recovering a verification order", http.StatusBadRequest)
			return
		}
		if strings.TrimSpace(request.RequestID) == "" {
			http.Error(w, "interrupted review recovery request_id is required", http.StatusBadRequest)
			return
		}
		if s.WorkOrders == nil {
			http.Error(w, "work-order service unavailable", http.StatusServiceUnavailable)
			return
		}
		result, err := s.WorkOrders.RecoverInterruptedReviewRound(r.Context(), taskID, request.RequestID)
		if err != nil {
			writeOperationError(w, r, err, http.StatusConflict)
			return
		}
		s.participate(r.Context(), "", taskID)
		writeJSON(w, http.StatusOK, result)
		return
	}

	if action.Kind != nextaction.KindAgentQuestion {
		if choice, ok := findTaskRecoverChoice(action, func(c nextaction.Choice) bool {
			return (c.ID == "recover" || c.ID == "record_dispositions") &&
				strings.HasPrefix(c.Path, "/v1/work-orders/") &&
				strings.HasSuffix(c.Path, "/recover")
		}); ok {
			if request.Verification != nil && action.Kind != nextaction.KindVerificationDisposition {
				http.Error(w, "verification dispositions are only valid when recovering a verification order", http.StatusBadRequest)
				return
			}
			if (choice.ID == "record_dispositions" || action.Kind == nextaction.KindVerificationDisposition) && request.Verification == nil {
				http.Error(w, "verification dispositions are required when recovering a verification order", http.StatusBadRequest)
				return
			}
			if s.WorkOrders == nil {
				http.Error(w, "work-order service unavailable", http.StatusServiceUnavailable)
				return
			}
			orderID := workOrderIDFromRecoverPath(choice.Path)
			order, err := s.WorkOrders.RecoverVerification(r.Context(), orderID, request.RequestID, request.Direction, request.Verification)
			if err != nil {
				writeOperationError(w, r, err, http.StatusConflict)
				return
			}
			s.participate(r.Context(), "", order.TaskID)
			writeJSON(w, http.StatusOK, order)
			return
		}
	}

	if _, ok := findTaskRecoverChoice(action, func(c nextaction.Choice) bool {
		return (c.ID == "recover" || c.ID == "redispatch") && strings.HasSuffix(c.Path, "/redispatch")
	}); ok {
		if request.Verification != nil {
			http.Error(w, "verification dispositions are only valid when recovering a verification order", http.StatusBadRequest)
			return
		}
		s.performTaskRedispatch(w, r, taskID)
		return
	}

	if action.Kind == nextaction.KindQueued || action.Kind == nextaction.KindWorking {
		if request.Verification != nil {
			http.Error(w, "verification dispositions are only valid when recovering a verification order", http.StatusBadRequest)
			return
		}
		message := "Task is already queued and needs no recovery."
		if action.Kind == nextaction.KindWorking {
			message = "Task is already running and needs no recovery."
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"status":  "healthy",
			"kind":    action.Kind,
			"task_id": task.ID,
			"message": message,
		})
		return
	}

	http.Error(w, taskRecoverRefusalMessage(task.ID, action), http.StatusConflict)
}

func findTaskRecoverChoice(action nextaction.NextAction, match func(nextaction.Choice) bool) (nextaction.Choice, bool) {
	for _, choice := range action.Choices {
		if match(choice) {
			return choice, true
		}
	}
	return nextaction.Choice{}, false
}

func workOrderIDFromRecoverPath(path string) string {
	trimmed := strings.TrimPrefix(path, "/v1/work-orders/")
	trimmed = strings.TrimSuffix(trimmed, "/recover")
	if unescaped, err := url.PathUnescape(trimmed); err == nil {
		return unescaped
	}
	return trimmed
}

func taskRecoverRefusalMessage(taskID string, action nextaction.NextAction) string {
	label := strings.TrimSpace(action.Label)
	if label == "" {
		label = action.Kind
	}
	commands := taskRecoverAlternativeCommands(taskID, action)
	if len(commands) == 0 {
		return fmt.Sprintf("Task %s cannot be recovered right now because it is at %s (%s). Run: conveyor task status %s", taskID, label, action.Kind, taskID)
	}
	if len(commands) == 1 {
		return fmt.Sprintf("Task %s cannot be recovered right now because it is at %s (%s). Run: %s", taskID, label, action.Kind, commands[0])
	}
	return fmt.Sprintf("Task %s cannot be recovered right now because it is at %s (%s). Choose one of: %s", taskID, label, action.Kind, strings.Join(commands, "; "))
}

func taskRecoverAlternativeCommands(taskID string, action nextaction.NextAction) []string {
	var commands []string
	seen := make(map[string]struct{}, len(action.Choices))
	add := func(cmd string) {
		if cmd == "" {
			return
		}
		if _, ok := seen[cmd]; ok {
			return
		}
		seen[cmd] = struct{}{}
		commands = append(commands, cmd)
	}
	for _, choice := range action.Choices {
		add(taskRecoverChoiceCommand(taskID, action.Details.GateKind, choice))
	}
	if len(commands) == 0 && action.Kind == nextaction.KindAgentQuestion && action.CurrentOrder != nil && action.CurrentOrder.ID != "" {
		add(fmt.Sprintf("conveyor order recover %s --direction \"<answer>\"", action.CurrentOrder.ID))
	}
	return commands
}

func taskRecoverChoiceCommand(taskID, gateKind string, choice nextaction.Choice) string {
	onTask := strings.HasPrefix(choice.Path, "/v1/tasks/")
	onOrder := strings.HasPrefix(choice.Path, "/v1/work-orders/")
	switch {
	case onTask && strings.HasSuffix(choice.Path, "/review") && choice.ID == "approve":
		return "conveyor task approve " + taskID
	case onTask && strings.HasSuffix(choice.Path, "/review") && choice.ID == "redirect":
		return "conveyor task redirect " + taskID + " --reason changes-requested -m <direction>"
	case onTask && strings.HasSuffix(choice.Path, "/review") && choice.ID == "approve_revision":
		return "conveyor task redirect " + taskID + " --reason plan-revision-approved -m <comment>"
	case onTask && strings.HasSuffix(choice.Path, "/review") && choice.ID == "decline":
		return "conveyor task redirect " + taskID + " --reason plan-revision-declined -m <direction>"
	case onTask && strings.HasSuffix(choice.Path, "/review") && choice.ID == "reject" && gateKind == nextaction.KindPlanRevision:
		return "conveyor task plan-revision reject " + taskID
	case onTask && strings.HasSuffix(choice.Path, "/review") && choice.ID == "reject":
		return "conveyor task reject " + taskID + " --reason <reason>"
	case onTask && choice.ID == "merge":
		return "conveyor task merge " + taskID
	case onTask && choice.ID == "request_changes":
		return "conveyor task request-changes " + taskID + " -f <feedback>"
	case onTask && choice.ID == "start_over":
		return "conveyor task restart " + taskID
	case onTask && choice.ID == "close":
		return "conveyor task close " + taskID
	case onTask && choice.ID == "remove_dependency":
		if dep := taskRecoverPathSegmentAfter(choice.Path, "dependencies"); dep != "" {
			return "conveyor task unlink " + taskID + " " + dep
		}
	case onOrder && choice.ID == "answer":
		if orderID := taskRecoverPathSegmentAfter(choice.Path, "work-orders"); orderID != "" {
			return fmt.Sprintf("conveyor order recover %s --direction \"<answer>\"", orderID)
		}
	}
	return ""
}

func taskRecoverPathSegmentAfter(path, segment string) string {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	for i := 0; i+1 < len(parts); i++ {
		if parts[i] == segment {
			if value, err := url.PathUnescape(parts[i+1]); err == nil {
				return value
			}
			return parts[i+1]
		}
	}
	return ""
}
