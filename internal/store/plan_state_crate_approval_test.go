package store

import (
	"errors"
	"reflect"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// TestHydrateMaterializedChildren proves a failed read after a materializing
// approval committed is reported as committed and still names every child, so
// the caller can finish the act (req-task-plan-state AC-3.6).
func TestHydrateMaterializedChildren(t *testing.T) {
	written := []core.Task{{ID: "one"}, {ID: "two"}}
	hydrated, err := HydrateMaterializedChildren(written, func(id string) (core.Task, error) { return core.Task{ID: id, Title: "read"}, nil })
	if err != nil || !reflect.DeepEqual(hydrated, []core.Task{{ID: "one", Title: "read"}, {ID: "two", Title: "read"}}) {
		t.Fatalf("hydrated=%+v err=%v", hydrated, err)
	}
	failure := errors.New("read failed")
	for _, failing := range []string{"one", "two"} {
		children, err := HydrateMaterializedChildren(written, func(id string) (core.Task, error) {
			if id == failing {
				return core.Task{}, failure
			}
			return core.Task{ID: id, Title: "read"}, nil
		})
		var committed *SpecApprovalCommittedError
		if !errors.As(err, &committed) || !errors.Is(err, failure) || !reflect.DeepEqual(children, written) {
			t.Fatalf("failing %s: children=%+v err=%v", failing, children, err)
		}
	}
}
