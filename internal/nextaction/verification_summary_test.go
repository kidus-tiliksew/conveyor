package nextaction

import (
	"reflect"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// A stopped verification summary asks for a person's judgment, states its error
// class, the fixed text and the extra rounds, and offers only the retry, to a
// person who can recover work. A review round that also needs recovery adds no
// choice. Any other forge failure stays as it was.
func TestSummaryChoice(t *testing.T) {
	roles := map[string]struct {
		caps    map[core.Capability]bool
		allowed bool
	}{
		"recover work only":  {map[core.Capability]bool{core.CapabilityRecoverWork: true}, true},
		"operate gates only": {map[core.Capability]bool{core.CapabilityOperateGates: true}, false},
		"view only":          {map[core.Capability]bool{core.CapabilityViewWorkspace: true}, false},
	}
	stopped := StoppedVerificationDelivery{ErrorClass: "forge", ErrorMessage: "GitHub publication could not be verified.", AutomaticRounds: 1}
	markers := map[string]Markers{
		"no review recovery":         {},
		"review recovery":            {ReviewRecovery: true},
		"interrupted review":         {InterruptedReview: true},
		"both review recovery marks": {ReviewRecovery: true, InterruptedReview: true},
	}
	check := func(role struct {
		caps    map[core.Capability]bool
		allowed bool
	}, marked Markers) func(*testing.T) {
		return func(t *testing.T) {
			marked.ForgeFailure, marked.StoppedVerificationDelivery = true, &stopped
			got := Project(Input{Task: core.Task{ID: "t-1", State: core.TaskRunning}, Capabilities: role.caps, Markers: marked})
			if got.Kind != KindForgeFailure || got.Actor != ActorOperator || !got.Judgment || got.Question == "" || got.Details.ReasonCode != StoppedDelivery {
				t.Fatalf("stopped summary: %+v", got)
			}
			if got.Details.VerificationDelivery == nil || !reflect.DeepEqual(*got.Details.VerificationDelivery, stopped) {
				t.Fatalf("details: %+v", got.Details.VerificationDelivery)
			}
			if !strings.Contains(got.Summary, stopped.ErrorMessage) || !strings.Contains(got.Summary, "1 extra round") {
				t.Fatalf("summary: %q", got.Summary)
			}
			want := Choice{ID: "retry_delivery", Label: "Retry summary", Effect: "Retries every failed verification summary of this task.", Method: "POST", Path: "/v1/tasks/t-1/verification/deliveries/retry", Capability: string(core.CapabilityRecoverWork), Allowed: role.allowed}
			if !reflect.DeepEqual(got.Choices, []Choice{want}) || len(got.Details.Refusals) != 0 {
				t.Fatalf("offered choices\n got %+v refusals %+v\nwant only %+v", got.Choices, got.Details.Refusals, want)
			}
		}
	}
	for name, role := range roles {
		for mark, marked := range markers {
			t.Run(name+"/"+mark, check(role, marked))
		}
	}
	none := stopped
	none.AutomaticRounds = 0
	if got := Project(Input{Task: core.Task{ID: "t-1", State: core.TaskRunning}, Markers: Markers{ForgeFailure: true, StoppedVerificationDelivery: &none}}); !strings.Contains(got.Summary, "no extra round") {
		t.Fatalf("summary without an extra round: %q", got.Summary)
	}
	// The round choices, refusals and texts of every other forge failure.
	retryRound := Choice{ID: "retry_round", Label: "Retry round", Effect: "Retries the review round.", Method: "POST", Path: "/v1/tasks/t-1/review-round/retry", Capability: string(core.CapabilityOperateGates)}
	recoverRound := Choice{ID: "recover_round", Label: "Recover round", Effect: "Recovers the interrupted review round.", Method: "POST", Path: "/v1/tasks/t-1/review-round/recover", Capability: string(core.CapabilityRecoverWork)}
	refused := []Refusal{{Choice: "recover_round", Text: "review-round recover is refused without an interrupted round"}}
	for mark, want := range map[string]struct {
		choices  []Choice
		refusals []Refusal
	}{
		"no review recovery":         {[]Choice{retryRound}, refused},
		"review recovery":            {[]Choice{retryRound, recoverRound}, nil},
		"interrupted review":         {[]Choice{retryRound, recoverRound}, nil},
		"both review recovery marks": {[]Choice{retryRound, recoverRound}, nil},
	} {
		t.Run("another forge failure/"+mark, func(t *testing.T) {
			marked := markers[mark]
			marked.ForgeFailure = true
			got := Project(Input{Task: core.Task{ID: "t-1", State: core.TaskRunning}, Markers: marked})
			if got.Kind != KindForgeFailure || got.Judgment || got.Label != "Forge failure" || got.Summary != "A forge write failed." || got.Question != "" || got.IfIgnored != "The forge failure stays until it is retried." || got.Details.VerificationDelivery != nil || got.Details.ReasonCode != "" {
				t.Fatalf("another forge failure changed: %+v", got)
			}
			if !reflect.DeepEqual(got.Choices, want.choices) || !reflect.DeepEqual(got.Details.Refusals, want.refusals) {
				t.Fatalf("choices %+v refusals %+v, want %+v and %+v", got.Choices, got.Details.Refusals, want.choices, want.refusals)
			}
		})
	}
}
