package core

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"
)

func usagePrice(value float64) *float64 { return &value }

func usageJob(id, runner string, in, out, cacheRead, cacheWrite int64, cost *float64) Job {
	return Job{ID: id, TaskID: "task-1", Runner: runner, TokensIn: in, TokensOut: out, CacheReadTokens: cacheRead, CacheWriteTokens: cacheWrite, CostUSD: cost}
}

func usageOrder(id string, selfReported bool) WorkOrder {
	return WorkOrder{ID: id, TaskID: "task-1", JobID: id, SelfReported: selfReported}
}

func TestTaskJobUsageByOrigin(t *testing.T) {
	const (
		providerPaid = `"provider":{"tokens_in":11,"tokens_out":3,"cache_read_tokens":0,"cache_write_tokens":0,"cost_usd":4}`
		reportedPaid = `"self_reported":{"tokens_in":23,"tokens_out":7,"cache_read_tokens":5,"cache_write_tokens":2,"cost_usd":4}`
	)
	// A control job of the other source, whose known cost must stay.
	providerControl := func() Job { return usageJob("triage", "in-process", 11, 3, 0, 0, usagePrice(4)) }
	reportedControl := func() Job { return usageJob("control", "external", 23, 7, 5, 2, usagePrice(4)) }

	for _, tc := range []struct {
		name string
		// build returns fresh records, so the test can compare the inputs
		// after the call with records that the call never saw.
		build func() ([]Job, []WorkOrder)
		want  string
	}{
		{"mixed", func() ([]Job, []WorkOrder) {
			return []Job{
					usageJob("triage-1", "in-process", 6, 1, 0, 0, nil),
					usageJob("triage-2", "in-process", 5, 2, 0, 0, nil),
					usageJob("implement-1", "external", 20, 5, 4, 1, usagePrice(0)),
					usageJob("review-1", "external", 3, 2, 1, 1, usagePrice(0)),
				}, []WorkOrder{
					usageOrder("implement-1", true), usageOrder("review-1", true),
				}
		}, `{"provider":{"tokens_in":11,"tokens_out":3,"cache_read_tokens":0,"cache_write_tokens":0},"self_reported":{"tokens_in":23,"tokens_out":7,"cache_read_tokens":5,"cache_write_tokens":2,"cost_usd":0}}`},
		{"single", func() ([]Job, []WorkOrder) {
			return []Job{usageJob("implement-1", "external", 23, 7, 5, 2, usagePrice(0))}, []WorkOrder{usageOrder("implement-1", true)}
		}, `{"self_reported":{"tokens_in":23,"tokens_out":7,"cache_read_tokens":5,"cache_write_tokens":2,"cost_usd":0}}`},
		{"empty", func() ([]Job, []WorkOrder) { return nil, nil }, `{}`},
		{"only zero counts, one of them reported", func() ([]Job, []WorkOrder) {
			reported := usageOrder("implement-1", true)
			reported.UsageReported = true
			return []Job{
				usageJob("triage", "in-process", 0, 0, 0, 0, nil),
				usageJob("implement-1", "external", 0, 0, 0, 0, nil),
				usageJob("review-1", "external", 0, 0, 0, 0, nil),
			}, []WorkOrder{reported}
		}, `{}`},
		{"counts above 2^53 from cache alone", func() ([]Job, []WorkOrder) {
			return []Job{usageJob("implement-1", "external", 0, 0, 9007199254740993, 0, nil)}, []WorkOrder{usageOrder("implement-1", true)}
		}, `{"self_reported":{"tokens_in":0,"tokens_out":0,"cache_read_tokens":9007199254740993,"cache_write_tokens":0}}`},

		{"all costs known", func() ([]Job, []WorkOrder) {
			return []Job{
					providerControl(),
					usageJob("implement-1", "external", 20, 5, 4, 1, usagePrice(1)),
					usageJob("review-1", "external", 3, 2, 1, 1, usagePrice(2)),
				}, []WorkOrder{
					usageOrder("implement-1", true), usageOrder("review-1", true),
				}
		}, `{` + providerPaid + `,"self_reported":{"tokens_in":23,"tokens_out":7,"cache_read_tokens":5,"cache_write_tokens":2,"cost_usd":3}}`},
		{"one reported cost unknown", func() ([]Job, []WorkOrder) {
			return []Job{
					providerControl(),
					usageJob("implement-1", "external", 20, 5, 4, 1, nil),
					usageJob("review-1", "external", 3, 2, 1, 1, usagePrice(1)),
				}, []WorkOrder{
					usageOrder("implement-1", true), usageOrder("review-1", true),
				}
		}, `{` + providerPaid + `,"self_reported":{"tokens_in":23,"tokens_out":7,"cache_read_tokens":5,"cache_write_tokens":2}}`},
		{"one provider cost unknown", func() ([]Job, []WorkOrder) {
			return []Job{
				usageJob("triage-1", "in-process", 6, 1, 0, 0, nil),
				usageJob("triage-2", "in-process", 5, 2, 0, 0, usagePrice(1)),
				reportedControl(),
			}, []WorkOrder{usageOrder("control", true)}
		}, `{"provider":{"tokens_in":11,"tokens_out":3,"cache_read_tokens":0,"cache_write_tokens":0},` + reportedPaid + `}`},
		{"known zero alone", func() ([]Job, []WorkOrder) {
			return []Job{providerControl(), usageJob("implement-1", "external", 0, 0, 0, 0, usagePrice(0))}, []WorkOrder{usageOrder("implement-1", true)}
		}, `{` + providerPaid + `,"self_reported":{"tokens_in":0,"tokens_out":0,"cache_read_tokens":0,"cache_write_tokens":0,"cost_usd":0}}`},
		{"a job that never ran beside a paid one", func() ([]Job, []WorkOrder) {
			return []Job{
				providerControl(),
				usageJob("implement-1", "external", 23, 7, 5, 2, usagePrice(1)),
				usageJob("review-1", "external", 0, 0, 0, 0, nil),
			}, []WorkOrder{usageOrder("implement-1", true)}
		}, `{` + providerPaid + `,"self_reported":{"tokens_in":23,"tokens_out":7,"cache_read_tokens":5,"cache_write_tokens":2}}`},

		{"figures come from the job", func() ([]Job, []WorkOrder) {
			later := usageOrder("control", true)
			later.TokensIn, later.TokensOut, later.CacheReadTokens, later.CacheWriteTokens = 900001, 900002, 900003, 900004
			later.CostUSD, later.CostReported, later.UsageReported = 900005, true, true
			return []Job{providerControl(), reportedControl()}, []WorkOrder{later}
		}, `{` + providerPaid + `,` + reportedPaid + `}`},
		{"worker fallback on an external job", func() ([]Job, []WorkOrder) {
			fallback := usageOrder("implement-old", false)
			fallback.UsageReported = true
			return []Job{
				providerControl(), reportedControl(),
				usageJob("implement-old", "external", 700001, 700002, 700003, 700004, nil),
			}, []WorkOrder{fallback, usageOrder("control", true)}
		}, `{` + providerPaid + `,` + reportedPaid + `}`},
		{"missing and mismatched orders", func() ([]Job, []WorkOrder) {
			otherTask, otherJob, otherID := usageOrder("wrong-task", true), usageOrder("wrong-job", true), usageOrder("wrong-id", true)
			otherTask.TaskID, otherJob.JobID, otherID.ID = "task-2", "job-elsewhere", "order-elsewhere"
			return []Job{
				providerControl(), reportedControl(),
				usageJob("missing", "external", 700001, 0, 0, 0, usagePrice(700001)),
				usageJob("wrong-task", "external", 0, 700002, 0, 0, nil),
				usageJob("wrong-job", "external", 0, 0, 700003, 0, nil),
				usageJob("wrong-id", "external", 0, 0, 0, 700004, nil),
			}, []WorkOrder{otherTask, otherJob, otherID, usageOrder("control", true)}
		}, `{` + providerPaid + `,` + reportedPaid + `}`},
		{"worker and unknown runners", func() ([]Job, []WorkOrder) {
			return []Job{
					providerControl(), reportedControl(),
					usageJob("old-worker", "worker", 700001, 0, 0, 0, usagePrice(700001)),
					usageJob("old-docker", "local-docker", 700002, 0, 0, 0, nil),
					usageJob("no-runner", "", 700003, 0, 0, 0, nil),
				}, []WorkOrder{
					usageOrder("control", true), usageOrder("old-worker", true), usageOrder("old-docker", true), usageOrder("no-runner", true),
				}
		}, `{` + providerPaid + `,` + reportedPaid + `}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, reversed := range []bool{false, true} {
				jobs, orders := tc.build()
				wantJobs, wantOrders := tc.build()
				if reversed {
					slices.Reverse(jobs)
					slices.Reverse(wantJobs)
					slices.Reverse(orders)
					slices.Reverse(wantOrders)
				}
				got, err := json.Marshal(SumTaskJobUsage(jobs, orders))
				if err != nil {
					t.Fatal(err)
				}
				if string(got) != tc.want {
					t.Fatalf("usage (reversed=%v)\n got %s\nwant %s", reversed, got, tc.want)
				}
				if !reflect.DeepEqual(jobs, wantJobs) || !reflect.DeepEqual(orders, wantOrders) {
					t.Fatalf("the total changed its inputs (reversed=%v)", reversed)
				}
			}
		})
	}
}
