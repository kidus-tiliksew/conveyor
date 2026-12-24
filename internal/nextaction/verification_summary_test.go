package nextaction

import (
	"reflect"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// A stopped verification summary asks for a person's judgment, states its error
// class, the fixed text and the extra rounds, and offers the retry to a person
// who can recover work. Any other forge failure stays as it was.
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
	for name, role := range roles {
		t.Run(name, func(t *testing.T) {
			got := Project(Input{Task: core.Task{ID: "t-1", State: core.TaskRunning}, Capabilities: role.caps, Markers: Markers{ForgeFailure: true, StoppedVerificationDelivery: &stopped}})
			if got.Kind != KindForgeFailure || got.Actor != ActorOperator || !got.Judgment || got.Question == "" || got.Details.ReasonCode != StoppedDelivery {
				t.Fatalf("stopped summary: %+v", got)
			}
			if got.Details.VerificationDelivery == nil || !reflect.DeepEqual(*got.Details.VerificationDelivery, stopped) {
				t.Fatalf("details: %+v", got.Details.VerificationDelivery)
			}
			if !strings.Contains(got.Summary, stopped.ErrorMessage) || !strings.Contains(got.Summary, "1 extra round") {
				t.Fatalf("summary: %q", got.Summary)
			}
			var ids []string
			for _, choice := range got.Choices {
				ids = append(ids, choice.ID)
			}
			if strings.Join(ids, " ") != "retry_delivery retry_round" {
				t.Fatalf("choices: %v", ids)
			}
			want := Choice{ID: "retry_delivery", Label: "Retry summary", Effect: "Retries every failed verification summary of this task.", Method: "POST", Path: "/v1/tasks/t-1/verification/deliveries/retry", Capability: string(core.CapabilityRecoverWork), Allowed: role.allowed}
			if got.Choices[0] != want {
				t.Fatalf("retry choice\n got %+v\nwant %+v", got.Choices[0], want)
			}
		})
	}
	none := stopped
	none.AutomaticRounds = 0
	if got := Project(Input{Task: core.Task{ID: "t-1", State: core.TaskRunning}, Markers: Markers{ForgeFailure: true, StoppedVerificationDelivery: &none}}); !strings.Contains(got.Summary, "no extra round") {
		t.Fatalf("summary without an extra round: %q", got.Summary)
	}
	other := Project(Input{Task: core.Task{ID: "t-1", State: core.TaskRunning}, Markers: Markers{ForgeFailure: true}})
	if other.Kind != KindForgeFailure || other.Judgment || other.Question != "" || other.Details.VerificationDelivery != nil || other.Details.ReasonCode != "" || other.Summary != "A forge write failed." {
		t.Fatalf("another forge failure changed: %+v", other)
	}
	for _, choice := range other.Choices {
		if choice.ID == "retry_delivery" {
			t.Fatal("another forge failure offers the summary retry")
		}
	}
}
