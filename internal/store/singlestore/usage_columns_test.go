package singlestore

import (
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// dropUsageColumns leaves every usage column that a report can set out of a
// lifecycle write, and leaves the rest of the order in it, progress included
// (req-usage-telemetry REQ-1, AC-2.4).
func TestLifecycleWritesNameNoUsageColumn(t *testing.T) {
	reported := orderValues(core.WorkOrder{})
	all := len(reported)
	dropUsageColumns(reported)
	if len(reported) != all-len(reportedUsageColumns) {
		t.Fatalf("dropped %d of %d usage columns", all-len(reported), len(reportedUsageColumns))
	}
	for _, column := range reportedUsageColumns {
		if _, named := reported[column]; named {
			t.Errorf("a lifecycle write names %s", column)
		}
	}
	for _, column := range []string{"state", "model", "progress", "lease_expires_at"} {
		if _, named := reported[column]; !named {
			t.Errorf("a lifecycle write lost %s", column)
		}
	}
}
