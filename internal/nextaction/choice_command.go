package nextaction

import (
	"net/url"
	"regexp"
	"strings"
)

// OfferedCommand returns the conveyor command that performs one offered
// choice, and false when no command does. The recovery refusal and
// `conveyor task status` both print what it returns, so one task never shows
// a person two different commands for the same choice.
//
// A command is matched on the choice ID and its route, because a label can
// change with the wording. gateKind separates the two reject acts, which share
// a route. currentOrderID is empty when the task has no current order. Text in
// angle brackets stands for input that the person must supply.
func OfferedCommand(taskID, gateKind, currentOrderID string, choice Choice) (string, bool) {
	onTask := strings.HasPrefix(choice.Path, "/v1/tasks/")
	onOrder := strings.HasPrefix(choice.Path, "/v1/work-orders/")
	onReview := onTask && strings.HasSuffix(choice.Path, "/review")
	switch {
	case onReview && choice.ID == "approve":
		return "conveyor task approve " + taskID, true
	case onReview && choice.ID == "redirect":
		return "conveyor task redirect " + taskID + " --reason changes-requested -m <direction>", true
	case onReview && choice.ID == "approve_revision":
		return "conveyor task plan-revision approve " + taskID, true
	case onReview && choice.ID == "decline":
		return "conveyor task plan-revision decline " + taskID + " -m <direction>", true
	case onReview && choice.ID == "reject" && gateKind == KindPlanRevision:
		return "conveyor task plan-revision reject " + taskID, true
	case onReview && choice.ID == "reject":
		return "conveyor task reject " + taskID + " --reason <reason>", true
	case onTask && strings.HasSuffix(choice.Path, "/adjudicate-findings") && choice.ID == "adjudicate_findings":
		return "conveyor task adjudicate " + taskID + ` --finding <id> --resolution <upheld|overruled|wont_fix> --rationale "<rationale>"`, true
	case onTask && choice.ID == "merge":
		return "conveyor task merge " + taskID, true
	case onTask && choice.ID == "request_changes":
		return "conveyor task request-changes " + taskID + " -f <feedback>", true
	case onTask && choice.ID == "start_over":
		return "conveyor task restart " + taskID + " --reason <reason>", true
	case onTask && choice.ID == "close":
		return "conveyor task close " + taskID, true
	case onTask && choice.ID == "remove_dependency":
		if dependency := pathSegmentAfter(choice.Path, "dependencies"); dependency != "" {
			return "conveyor task unlink " + taskID + " " + dependency, true
		}
	case onTask && strings.HasSuffix(choice.Path, "/redispatch") && (choice.ID == "recover" || choice.ID == "redispatch"):
		if currentOrderID != "" {
			return "conveyor order redispatch " + currentOrderID, true
		}
		return "conveyor task redispatch " + taskID, true
	case onOrder:
		if order := pathSegmentAfter(choice.Path, "work-orders"); order != "" {
			return orderChoiceCommand(order, choice)
		}
	}
	return "", false
}

// orderChoiceCommand maps the choices of the order recovery route. That route
// also takes a wait for another task, which no command sends.
func orderChoiceCommand(order string, choice Choice) (string, bool) {
	recoverOrder := "conveyor order recover " + order
	switch choice.ID {
	case "recover":
		return recoverOrder, true
	case "answer":
		if choice.Direction == "" {
			return recoverOrder + ` --direction "<answer>"`, true
		}
		return recoverOrder + " --direction " + quoteWord(choice.Direction), true
	case "record_dispositions":
		// The command reads the attempts to answer from the server, so the
		// person types only the answer and the reason.
		return recoverOrder + ` --disposition <applied|not_applied> --reason "<reason>"`, true
	}
	return "", false
}

// pathSegmentAfter returns the decoded path segment that follows segment, or
// "" when there is none. It splits before it decodes, so an escaped slash
// stays inside its own ID. An escape that does not decode stays as it is.
func pathSegmentAfter(path, segment string) string {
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

var plainWord = regexp.MustCompile(`^[A-Za-z0-9._/:=@%+,-]+$`)

// quoteWord writes value as exactly one POSIX shell word. A person pastes the
// printed command into a shell, so text that the shell would expand, split, or
// run must reach the command as plain bytes. Only a word of safe characters
// stays unquoted. A word that starts with a dash needs no more, because the
// flag before it takes the next word as its value whatever that word is.
func quoteWord(value string) string {
	if plainWord.MatchString(value) {
		return value
	}
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}
