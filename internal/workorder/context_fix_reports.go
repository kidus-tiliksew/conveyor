package workorder

import (
	"context"
	"fmt"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/reports"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// fixReportsForTask reads the fix_reports field for one assembly from the
// records as they stand: the reports whose fix task is the order's task,
// read through one bounded store read and projected with no other I/O. It
// reads no live status and asks GitHub nothing, and the order stores none
// of it. A task that is no report's fix task gets no entry, and the caller
// then sets neither field. A failed read fails the assembly, as the crate
// read does, and the error names the task and no report text
// (component-feedback-reports invariant 34; req-production-feedback
// AC-10.5, AC-11.1; DEC-149(3)).
func fixReportsForTask(ctx context.Context, st store.Store, task core.Task) ([]reports.FixReportEntry, *bool, error) {
	backend, ok := st.(store.ReportStore)
	if !ok {
		// A store without the report capability holds no report, so no
		// report names this task as its fix task. Every production backend
		// keeps reports: store.Backend embeds store.ReportStore.
		return nil, nil, nil
	}
	read, err := backend.ReadFixTaskFeedbackReports(ctx, task.ID)
	if err != nil {
		return nil, nil, fmt.Errorf("read the reports of fix task %s: %w", task.ID, err)
	}
	if len(read.Reports) == 0 {
		return nil, nil, nil
	}
	entries, truncated := reports.FixReports(read)
	return entries, &truncated, nil
}
