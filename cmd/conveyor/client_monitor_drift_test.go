package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/monitor"
)

// driftWalkRecords returns the drift records with the ids drift-from to
// drift-(to-1), oldest first.
func driftWalkRecords(from, to int) []monitor.Drift {
	records := make([]monitor.Drift, 0, to-from)
	for i := from; i < to; i++ {
		records = append(records, monitor.Drift{ID: fmt.Sprintf("drift-%03d", i), WorkspaceID: "demo", Repository: "conveyor", Kind: monitor.DirectPush, TaskID: fmt.Sprintf("task-%03d", i), DetectedAt: time.Date(2026, 12, 1, 0, i, 0, 0, time.UTC)})
	}
	return records
}

// TestMonitorStatusDriftPageWalk proves `conveyor monitor status` prints one
// report with every open drift record once, while the server pages the drift.
// It reads the default page and then fixed offsets, stops at the first page's
// count or at a page that adds nothing, keeps every other field of the first
// page, and prints nothing when a later page fails (component-monitor-drift;
// component-runtime; DEC-197).
func TestMonitorStatusDriftPageWalk(t *testing.T) {
	// status is one served page. Its health tells the first page from a later
	// one, so a field taken from a later page shows in the printed report.
	status := func(health string, count int, drift []monitor.Drift) monitor.Status {
		observations, activity := 7, 9
		return monitor.Status{
			WorkspaceID: "demo", Enabled: true, CurrentError: health, ForgeErrorCategory: health + "-category",
			LastSuccessfulAt: time.Date(2026, 12, 2, 0, 0, len(health), 0, time.UTC),
			Repositories:     []monitor.RepositoryStatus{{Repository: health}},
			Observations:     []monitor.ObservationRecord{{State: health}}, ObservationsTotal: &observations,
			Activity: []monitor.Activity{{ID: int64(len(health)), Kind: health}}, ActivityTotal: &activity,
			Drift: drift, DriftCount: count, OldestDriftAge: time.Duration(count) * time.Minute,
		}
	}
	const at50, at100 = "limit=50&offset=50", "limit=50&offset=100"
	repeated := append(driftWalkRecords(0, 49), driftWalkRecords(0, 1)...)
	for _, test := range []struct {
		name string
		// pages maps each raw query to its answer, a monitor.Status or the
		// body of a failure. A request outside the map fails the test.
		pages     map[string]any
		code      int
		requests  []string
		wantDrift []monitor.Drift
		wantErr   string
	}{
		{
			name:      "two full pages",
			pages:     map[string]any{"": status("first", 100, driftWalkRecords(0, 50)), at50: status("later", 100, driftWalkRecords(50, 100))},
			requests:  []string{"", at50},
			wantDrift: driftWalkRecords(0, 100),
		},
		{
			name:      "the list shrinks from 52 to 50 after the first page",
			pages:     map[string]any{"": status("first", 52, driftWalkRecords(0, 50)), at50: status("later", 50, driftWalkRecords(0, 0))},
			requests:  []string{"", at50},
			wantDrift: driftWalkRecords(0, 50),
		},
		{
			name:      "the second page holds only seen records",
			pages:     map[string]any{"": status("first", 120, driftWalkRecords(0, 50)), at50: status("later", 120, driftWalkRecords(0, 50))},
			requests:  []string{"", at50},
			wantDrift: driftWalkRecords(0, 50),
		},
		{
			name: "the second page overlaps the first",
			pages: map[string]any{
				"":    status("first", 103, driftWalkRecords(0, 50)),
				at50:  status("later", 103, driftWalkRecords(48, 98)),
				at100: status("later", 103, driftWalkRecords(98, 103)),
			},
			requests:  []string{"", at50, at100},
			wantDrift: driftWalkRecords(0, 103),
		},
		{
			name:      "the first page repeats a record",
			pages:     map[string]any{"": status("first", 50, repeated), at50: status("later", 50, driftWalkRecords(49, 50))},
			requests:  []string{"", at50},
			wantDrift: driftWalkRecords(0, 50),
		},
		{
			name:      "an older server returns every record at once",
			pages:     map[string]any{"": status("first", 120, driftWalkRecords(0, 120))},
			requests:  []string{""},
			wantDrift: driftWalkRecords(0, 120),
		},
		{
			name:      "no open drift",
			pages:     map[string]any{"": status("first", 0, driftWalkRecords(0, 0))},
			requests:  []string{""},
			wantDrift: driftWalkRecords(0, 0),
		},
		{
			name:     "a later page fails",
			pages:    map[string]any{"": status("first", 100, driftWalkRecords(0, 50)), at50: "internal server error"},
			code:     http.StatusInternalServerError,
			requests: []string{"", at50},
			wantErr:  "internal server error",
		},
		{
			name:     "a later page does not decode",
			pages:    map[string]any{"": status("first", 100, driftWalkRecords(0, 50)), at50: `{"drift":[`},
			code:     http.StatusOK,
			requests: []string{"", at50},
			wantErr:  "unexpected EOF",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var requests []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests = append(requests, r.URL.RawQuery)
				answer, ok := test.pages[r.URL.RawQuery]
				if r.Method != http.MethodGet || r.URL.Path != "/v1/monitor" || !ok || len(requests) > len(test.requests) {
					t.Errorf("unexpected request %d: %s %s", len(requests), r.Method, r.URL)
					http.Error(w, "unexpected request", http.StatusTeapot)
					return
				}
				if body, failed := answer.(string); failed {
					w.WriteHeader(test.code)
					_, _ = w.Write([]byte(body))
					return
				}
				_ = json.NewEncoder(w).Encode(answer)
			}))
			defer server.Close()
			t.Setenv("CONVEYOR_ADDR", server.URL)
			t.Setenv("CONVEYOR_API_TOKEN", "test-token")
			command := monitorCmd()
			command.SilenceUsage, command.SilenceErrors = true, true
			var stdout, stderr bytes.Buffer
			command.SetOut(&stdout)
			command.SetErr(&stderr)
			command.SetArgs([]string{"status"})
			err := command.Execute()
			if !slices.Equal(requests, test.requests) {
				t.Errorf("requests=%q, want %q", requests, test.requests)
			}
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) || stdout.Len() != 0 {
					t.Fatalf("err=%v stdout=%q, want an error with %q and nothing printed", err, stdout.String(), test.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			// The whole report is the first page with every record once.
			want := test.pages[""].(monitor.Status)
			want.Drift = test.wantDrift
			encoded, err := json.MarshalIndent(want, "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			if stdout.String() != string(encoded)+"\n" {
				var got monitor.Status
				if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
					t.Fatalf("printed %q: %v", stdout.String(), err)
				}
				ids := make([]string, 0, len(got.Drift))
				for _, record := range got.Drift {
					ids = append(ids, record.ID)
				}
				got.Drift = nil
				t.Fatalf("printed drift=%d %v, want %d\nother fields=%+v", len(ids), ids, len(test.wantDrift), got)
			}
		})
	}
}
