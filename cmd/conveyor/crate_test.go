package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// crateServerCall is one request the test server received.
type crateServerCall struct {
	method, path, query, workspace, auth string
	body                                 map[string]any
	rawBody                              string
}

// crateTestServer answers each route with a fixed body and records the
// requests, so a test sees exactly what a command sent.
type crateTestServer struct {
	*httptest.Server
	mu      sync.Mutex
	calls   []crateServerCall
	status  int
	reply   string
	replyOf map[string]string
}

func newCrateTestServer(t *testing.T) *crateTestServer {
	t.Helper()
	s := &crateTestServer{status: http.StatusOK, replyOf: map[string]string{}}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		call := crateServerCall{method: r.Method, path: r.URL.Path, query: r.URL.RawQuery, workspace: r.Header.Get("X-Workspace-ID"), auth: r.Header.Get("Authorization"), rawBody: string(raw)}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &call.body); err != nil {
				t.Errorf("request body %q: %v", raw, err)
			}
		}
		s.mu.Lock()
		s.calls = append(s.calls, call)
		status, reply := s.status, s.reply
		if specific, ok := s.replyOf[r.Method+" "+r.URL.Path]; ok {
			reply = specific
		}
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(reply))
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *crateTestServer) run(t *testing.T, args ...string) (string, error) {
	t.Helper()
	command := crateCmdWith(func() *client { return &client{base: s.URL, token: "crate-token", workspace: "alpha"} })
	var out bytes.Buffer
	command.SetOut(&out)
	command.SetErr(io.Discard)
	command.SetArgs(args)
	err := command.Execute()
	return out.String(), err
}

func (s *crateTestServer) only(t *testing.T) crateServerCall {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.calls) != 1 {
		t.Fatalf("calls = %+v, want one", s.calls)
	}
	call := s.calls[0]
	s.calls = nil
	return call
}

const crateRowBody = `{"id":"crate-261118-abcdef","name":"Spring release","target_date":"2026-12-01","state":"open","shipped":false,"created_by":"user:usr_1","created_at":"2026-11-18T10:00:00Z","closed_at":null,"open_task_count":2,"merged_task_count":1,"total_task_count":3}`

// TestCrateCommandsCallTheirRoutes: each crate command sends one request to
// the route that holds its rule, with the workspace and credential, and the
// payload its flags state. --json prints the route's response
// (component-crates invariant 15; req-crates AC-6.3).
func TestCrateCommandsCallTheirRoutes(t *testing.T) {
	taskBody := `{"id":"261118-aaaaaa","title":"A task","state":"queued","crate":{"id":"crate-261118-abcdef","name":"Spring release"}}`
	for _, tc := range []struct {
		name   string
		args   []string
		reply  string
		method string
		path   string
		query  string
		body   string
		text   []string
	}{
		{"list", []string{"list"}, "[" + crateRowBody + "]", http.MethodGet, "/v1/crates", "limit=200&offset=0", "", []string{"crate-261118-abcdef", "open", "2026-12-01", "no branch", "2 open, 1 merged, 3 total", "Spring release", "1 crates"}},
		{"list closed", []string{"list", "--state", "closed"}, "[]", http.MethodGet, "/v1/crates", "state=closed&limit=200&offset=0", "", []string{"0 crates"}},
		{"list all", []string{"list", "--state", "all"}, "[]", http.MethodGet, "/v1/crates", "state=all&limit=200&offset=0", "", []string{"0 crates"}},
		{"show", []string{"show", "crate-261118-abcdef"}, `{"id":"crate-261118-abcdef","name":"Spring release","target_date":null,"state":"open","shipped":true,"open_task_count":0,"merged_task_count":1,"total_task_count":1,"requirements":[{"id":"req-a","title":"Req A","task_count":0}],"undeclared_requirements":[{"id":"req-b","title":"Req B","task_count":1}],"tasks":[{"id":"261118-aaaaaa","title":"A task","state":"merged","branch":"b","pull_request":null,"next_action":{"label":"Merged"}}]}`, http.MethodGet, "/v1/crates/crate-261118-abcdef", "", "", []string{"no target date", "no branch", "Shipped", "req-a  0 tasks  Req A", "does not declare", "req-b  1 tasks  Req B", "261118-aaaaaa  merged  A task  Merged"}},
		{"show consolidated", []string{"show", "crate-261118-abcdef"}, `{"id":"crate-261118-abcdef","name":"Spring release","target_date":null,"consolidation_task_id":"261118-aaaaaa","state":"open","shipped":true,"open_task_count":1,"merged_task_count":1,"total_task_count":2,"requirements":[],"undeclared_requirements":[],"tasks":[]}`, http.MethodGet, "/v1/crates/crate-261118-abcdef", "", "", []string{"Consolidation task: 261118-aaaaaa", "Shipped: the consolidation task is merged."}},
		{"create", []string{"create", "--name", "Spring release", "--target-date", "2026-12-01", "--requirement", "req-a", "--requirement", "req-b"}, crateRowBody, http.MethodPost, "/v1/crates", "", `{"name":"Spring release","requirement_ids":["req-a","req-b"],"target_date":"2026-12-01"}`, []string{"Created crate crate-261118-abcdef."}},
		{"create with name only", []string{"create", "--name", "Plain"}, crateRowBody, http.MethodPost, "/v1/crates", "", `{"name":"Plain"}`, []string{"Created crate"}},
		{"create with branch", []string{"create", "--name", "Spring release", "--branch", "feature/wave"}, crateRowBody, http.MethodPost, "/v1/crates", "", `{"name":"Spring release","branch":"feature/wave"}`, []string{"Created crate"}},
		{"create with no branch", []string{"create", "--name", "Spring release", "--no-branch"}, crateRowBody, http.MethodPost, "/v1/crates", "", `{"name":"Spring release","branch":null}`, []string{"Created crate"}},
		{"edit name", []string{"edit", "crate-261118-abcdef", "--name", "Summer"}, crateRowBody, http.MethodPatch, "/v1/crates/crate-261118-abcdef", "", `{"name":"Summer"}`, []string{"Changed crate crate-261118-abcdef."}},
		{"edit date and list", []string{"edit", "crate-261118-abcdef", "--target-date", "2027-01-15", "--requirement", "req-c"}, crateRowBody, http.MethodPatch, "/v1/crates/crate-261118-abcdef", "", `{"requirement_ids":["req-c"],"target_date":"2027-01-15"}`, []string{"Changed crate"}},
		{"edit branch", []string{"edit", "crate-261118-abcdef", "--branch", "feature/wave"}, crateRowBody, http.MethodPatch, "/v1/crates/crate-261118-abcdef", "", `{"branch":"feature/wave"}`, []string{"Changed crate"}},
		{"edit clear branch", []string{"edit", "crate-261118-abcdef", "--clear-branch"}, crateRowBody, http.MethodPatch, "/v1/crates/crate-261118-abcdef", "", `{"branch":null}`, []string{"Changed crate"}},
		{"edit clears", []string{"edit", "crate-261118-abcdef", "--target-date", "", "--requirement", ""}, crateRowBody, http.MethodPatch, "/v1/crates/crate-261118-abcdef", "", `{"requirement_ids":[],"target_date":null}`, []string{"Changed crate"}},
		{"edit nothing", []string{"edit", "crate-261118-abcdef"}, crateRowBody, http.MethodPatch, "/v1/crates/crate-261118-abcdef", "", `{}`, []string{"Changed crate"}},
		{"close", []string{"close", "crate-261118-abcdef"}, crateRowBody, http.MethodPatch, "/v1/crates/crate-261118-abcdef", "", `{"state":"closed"}`, []string{"Closed crate crate-261118-abcdef."}},
		{"reopen", []string{"reopen", "crate-261118-abcdef"}, crateRowBody, http.MethodPatch, "/v1/crates/crate-261118-abcdef", "", `{"state":"open"}`, []string{"Reopened crate crate-261118-abcdef."}},
		{"add", []string{"add", "261118-aaaaaa", "crate-261118-abcdef"}, taskBody, http.MethodPut, "/v1/tasks/261118-aaaaaa/crate", "", `{"crate_id":"crate-261118-abcdef"}`, []string{"Task 261118-aaaaaa is in crate crate-261118-abcdef (Spring release)."}},
		{"remove", []string{"remove", "261118-aaaaaa"}, `{"id":"261118-aaaaaa","title":"A task","state":"queued"}`, http.MethodDelete, "/v1/tasks/261118-aaaaaa/crate", "", "", []string{"Task 261118-aaaaaa is in no crate."}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := newCrateTestServer(t)
			server.reply = tc.reply
			out, err := server.run(t, tc.args...)
			if err != nil {
				t.Fatal(err)
			}
			call := server.only(t)
			if call.method != tc.method || call.path != tc.path || call.query != tc.query {
				t.Fatalf("request = %s %s?%s, want %s %s?%s", call.method, call.path, call.query, tc.method, tc.path, tc.query)
			}
			if call.workspace != "alpha" || call.auth != "Bearer crate-token" {
				t.Fatalf("workspace %q, authorization %q", call.workspace, call.auth)
			}
			if tc.body == "" {
				if call.rawBody != "" {
					t.Fatalf("body = %s, want none", call.rawBody)
				}
			} else {
				var want map[string]any
				if err := json.Unmarshal([]byte(tc.body), &want); err != nil {
					t.Fatal(err)
				}
				got, _ := json.Marshal(call.body)
				wantJSON, _ := json.Marshal(want)
				if string(got) != string(wantJSON) {
					t.Fatalf("body = %s, want %s", got, wantJSON)
				}
			}
			for _, want := range tc.text {
				if !strings.Contains(out, want) {
					t.Fatalf("output lacks %q:\n%s", want, out)
				}
			}

			// --json prints the route's response body as sent.
			jsonOut, err := server.run(t, append(append([]string{}, tc.args...), "--json")...)
			if err != nil {
				t.Fatal(err)
			}
			server.only(t)
			if jsonOut != tc.reply+"\n" {
				t.Fatalf("--json output = %q, want %q", jsonOut, tc.reply+"\n")
			}
		})
	}
}

// TestCrateCreateRejectsBranchAndNoBranchTogether: --branch and --no-branch
// are exclusive, and the refusal sends no request (component-crates
// invariant 43; req-crates AC-7.6).
func TestCrateCreateRejectsBranchAndNoBranchTogether(t *testing.T) {
	server := newCrateTestServer(t)
	if _, err := server.run(t, "create", "--name", "Spring release", "--branch", "feature/wave", "--no-branch"); err == nil || !strings.Contains(err.Error(), "no-branch") {
		t.Fatalf("err = %v, want exclusive flags error", err)
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if len(server.calls) != 0 {
		t.Fatalf("calls = %+v, want none", server.calls)
	}
}

func TestCrateEditRejectsBranchAndClearTogether(t *testing.T) {
	server := newCrateTestServer(t)
	if _, err := server.run(t, "edit", "crate-261118-abcdef", "--branch", "feature/wave", "--clear-branch"); err == nil {
		t.Fatal("wanted exclusive flags error")
	}
}

// TestCrateCommandsReportRouteRefusals: a refused request returns the route's
// status and message as the command's error and prints nothing.
func TestCrateCommandsReportRouteRefusals(t *testing.T) {
	for _, tc := range []struct {
		name   string
		args   []string
		status int
		reply  string
	}{
		{"closed crate", []string{"add", "261118-aaaaaa", "crate-261118-abcdef"}, http.StatusConflict, `{"error":"crate_closed","crate_id":"crate-261118-abcdef","message":"crate crate-261118-abcdef is closed, so no task can join it"}`},
		{"second repository join", []string{"add", "261118-aaaaaa", "crate-261118-abcdef"}, http.StatusConflict, `{"error":"crate_repository_conflict","crate_id":"crate-261118-abcdef","message":"crate crate-261118-abcdef has branch feature/wave and holds tasks from repository api, so a task from repository ui cannot join it."}`},
		{"branch on a mixed crate", []string{"edit", "crate-261118-abcdef", "--branch", "feature/wave"}, http.StatusConflict, `{"error":"crate_repository_conflict","crate_id":"crate-261118-abcdef","message":"crate crate-261118-abcdef holds tasks from repositories api and ui, so it cannot take branch feature/wave."}`},
		{"missing crate", []string{"show", "crate-000000-000000"}, http.StatusNotFound, `{"error":"crate_not_found","crate_id":"crate-000000-000000","message":"crate crate-000000-000000 was not found"}`},
		{"empty name", []string{"create", "--name", " "}, http.StatusBadRequest, `{"error":"invalid_crate","field":"name","message":"name must not be empty"}`},
		{"no capability", []string{"close", "crate-261118-abcdef"}, http.StatusForbidden, `{"error":"forbidden"}`},
		{"bad state", []string{"list", "--state", "shipped", "--json"}, http.StatusBadRequest, `{"error":"invalid_crate","field":"state","message":"state must be open, closed, or all"}`},
		{"unknown requirement", []string{"edit", "crate-261118-abcdef", "--requirement", "req-missing"}, http.StatusBadRequest, `{"error":"invalid_context_reference","requirement":"req-missing"}`},
		{"remove missing task", []string{"remove", "261118-ffffff"}, http.StatusNotFound, `{"error":"task_not_found","message":"The task was not found."}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := newCrateTestServer(t)
			server.status, server.reply = tc.status, tc.reply
			out, err := server.run(t, tc.args...)
			if err == nil {
				t.Fatalf("command succeeded with output %q", out)
			}
			if !strings.Contains(err.Error(), tc.reply) || !strings.Contains(err.Error(), http.StatusText(tc.status)) {
				t.Fatalf("error = %q, want the route's %d answer %s", err, tc.status, tc.reply)
			}
			if out != "" {
				t.Fatalf("a refused command printed %q", out)
			}
			server.only(t)
		})
	}
}

// TestCrateCommandIsRegistered: the root command has the crate group with
// its ten commands.
func TestCrateCommandIsRegistered(t *testing.T) {
	root := newRootCmd()
	command, _, err := root.Find([]string{"crate"})
	if err != nil || command.Name() != "crate" {
		t.Fatalf("crate command: %v", err)
	}
	var names []string
	for _, sub := range command.Commands() {
		names = append(names, sub.Name())
	}
	want := []string{"add", "approve-plans", "close", "create", "decision-mode", "edit", "list", "remove", "reopen", "show"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("crate commands = %v, want %v", names, want)
	}
}

// TestCrateApprovePlans: approve-plans posts the reason to its route and
// prints the approved tasks and the skip count. After a failure it still
// prints the approvals that committed, names the failed task and the risk
// order, and returns an error, with --json too (req-task-plan-state AC-3.6;
// req-risk-based-review AC-4.8).
func TestCrateApprovePlans(t *testing.T) {
	const route = "/v1/crates/crate-1/approve-plans"
	s := newCrateTestServer(t)
	s.reply = `{"approved_task_ids":["261215-aaaaaa","261215-bbbbbb"],"skipped_count":3}`
	out, err := s.run(t, "approve-plans", "crate-1", "--reason", "Reviewed together.")
	call := s.only(t)
	if err != nil || call.method != http.MethodPost || call.path != route || call.body["reason"] != "Reviewed together." {
		t.Fatalf("err=%v call=%+v", err, call)
	}
	if out != "Approved plans: 2\n  261215-aaaaaa\n  261215-bbbbbb\nSkipped tasks with no plan to approve: 3\n" {
		t.Fatalf("out=%q", out)
	}
	if _, err = s.run(t, "approve-plans", "crate-1"); err != nil {
		t.Fatal(err)
	}
	if call = s.only(t); len(call.body) != 0 {
		t.Fatalf("a call without a reason sent %v", call.body)
	}
	if out, err = s.run(t, "approve-plans", "crate-1", "--json"); err != nil || strings.TrimSpace(out) != s.reply {
		t.Fatalf("json out=%q err=%v", out, err)
	}

	s.status = http.StatusConflict
	s.reply = `{"error":"plan_risk_rating_open","message":"The plan cannot be approved yet.","risk_work_order_id":"261215-bbbbbb-risk-1","plan_version":1,"task_id":"261215-bbbbbb","approved_task_ids":["261215-aaaaaa"],"skipped_count":1}`
	for _, asJSON := range []bool{false, true} {
		args := []string{"approve-plans", "crate-1"}
		want := "Approved plans: 1\n  261215-aaaaaa\nSkipped tasks with no plan to approve: 1\n"
		if asJSON {
			args, want = append(args, "--json"), s.reply+"\n"
		}
		out, err := s.run(t, args...)
		if err == nil || out != want {
			t.Fatalf("json=%t: out=%q err=%v", asJSON, out, err)
		}
		for _, part := range []string{"261215-bbbbbb", "plan_risk_rating_open", "261215-bbbbbb-risk-1"} {
			if !strings.Contains(err.Error(), part) {
				t.Fatalf("error %q does not name %s", err, part)
			}
		}
	}
	// A batch that failed before its first approval still states its counts.
	s.reply = `{"error":"internal_error","message":"internal server error","task_id":"261215-aaaaaa","approved_task_ids":[],"skipped_count":0}`
	if out, err := s.run(t, "approve-plans", "crate-1"); err == nil || !strings.HasPrefix(out, "Approved plans: 0\n") {
		t.Fatalf("out=%q err=%v", out, err)
	}
	// A refusal of the whole request prints no counts.
	s.status, s.reply = http.StatusNotFound, `{"error":"crate_not_found","crate_id":"crate-1","message":"crate crate-1 was not found"}`
	if out, err := s.run(t, "approve-plans", "crate-1"); err == nil || out != "" || !strings.Contains(err.Error(), "crate_not_found") {
		t.Fatalf("out=%q err=%v", out, err)
	}
}

// crateHistoryAnswer is one scripted answer to a crate list request.
type crateHistoryAnswer struct {
	rows   []string // each crate as raw JSON
	total  string   // the count header, or no header when empty
	status int      // a failure when set
	body   string   // the raw body when set
}

// TestCrateHistoryPages: crate list reads every page of the state it was asked
// for and prints each crate once, in text and as one JSON array that keeps
// every field and number as the server sent it. It stops at the count, at an
// answer that adds no crate, and at an answer with no count. A failed read
// prints nothing (DEC-197 rule 5; req-crates REQ-6).
func TestCrateHistoryPages(t *testing.T) {
	crates := func(from, to int) []string {
		rows := []string{}
		for n := from; n <= to; n++ {
			// The command knows no "extra" field, and 1.50 is not how Go
			// prints the number.
			rows = append(rows, fmt.Sprintf(`{"id":"crate-%03d","name":"Crate %03d","state":"open", "extra":{"cost":1.50}}`, n, n))
		}
		return rows
	}
	page := func(total int, rows ...string) crateHistoryAnswer {
		return crateHistoryAnswer{rows: rows, total: strconv.Itoa(total)}
	}
	for _, row := range []struct {
		name    string
		answers []crateHistoryAnswer
		offsets []string
		want    []string
		refusal string
	}{
		{"no count", []crateHistoryAnswer{{rows: crates(1, 200)}}, []string{"0"}, crates(1, 200), ""},
		{"two pages", []crateHistoryAnswer{page(201, crates(1, 200)...), page(201, crates(201, 201)...)}, []string{"0", "200"}, crates(1, 201), ""},
		{"empty second page", []crateHistoryAnswer{page(201, crates(1, 200)...), page(201)}, []string{"0", "200"}, crates(1, 200), ""},
		{"only repeats on the second page", []crateHistoryAnswer{page(401, crates(1, 200)...), page(401, crates(1, 200)...)}, []string{"0", "200"}, crates(1, 200), ""},
		{"list shrinks", []crateHistoryAnswer{page(401, crates(1, 200)...), page(201, append(crates(3, 200), crates(201, 201)...)...)}, []string{"0", "200"}, crates(1, 201), ""},
		{"list grows", []crateHistoryAnswer{page(201, crates(1, 200)...), page(401, crates(201, 400)...), page(401, crates(401, 401)...)}, []string{"0", "200", "400"}, crates(1, 401), ""},
		{"no count on the second page", []crateHistoryAnswer{page(401, crates(1, 200)...), {rows: crates(201, 210)}}, []string{"0", "200"}, crates(1, 210), ""},
		{"second page fails", []crateHistoryAnswer{page(201, crates(1, 200)...), {status: http.StatusInternalServerError}}, []string{"0", "200"}, nil, "500"},
		{"second page is no JSON", []crateHistoryAnswer{page(201, crates(1, 200)...), {body: "[{", total: "201"}}, []string{"0", "200"}, nil, "decode crates"},
		{"count is no number", []crateHistoryAnswer{{rows: crates(1, 1), total: "many"}}, []string{"0"}, nil, "is not a whole number"},
		{"count is negative", []crateHistoryAnswer{{rows: crates(1, 1), total: "-1"}}, []string{"0"}, nil, "is not a whole number"},
		{"crate twice in one answer", []crateHistoryAnswer{page(2, append(crates(1, 1), crates(1, 1)...)...)}, []string{"0"}, nil, `crate "crate-001" more than once`},
	} {
		t.Run(row.name, func(t *testing.T) {
			var offsets []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				query := r.URL.Query()
				if r.Method != http.MethodGet || r.URL.Path != "/v1/crates" || query.Get("state") != "all" || query.Get("limit") != "200" ||
					r.Header.Get("X-Workspace-ID") != "alpha" || r.Header.Get("Authorization") != "Bearer crate-token" {
					t.Errorf("unexpected request %s %s with headers %v", r.Method, r.URL, r.Header)
				}
				offsets = append(offsets, query.Get("offset"))
				if len(offsets) > len(row.answers) {
					t.Errorf("request %d has no scripted answer", len(offsets))
					http.Error(w, "unexpected request", http.StatusTeapot)
					return
				}
				answer := row.answers[len(offsets)-1]
				if answer.total != "" {
					w.Header().Set("X-Conveyor-Total", answer.total)
				}
				switch {
				case answer.status != 0:
					http.Error(w, "internal server error", answer.status)
				case answer.body != "":
					fmt.Fprint(w, answer.body)
				default:
					fmt.Fprint(w, "["+strings.Join(answer.rows, ",")+"]\n")
				}
			}))
			defer server.Close()
			pages := &crateTestServer{Server: server}
			for _, asJSON := range []bool{true, false} {
				offsets = nil
				args := []string{"list", "--state", "all"}
				want := "[" + strings.Join(row.want, ",") + "]\n"
				if asJSON {
					args = append(args, "--json")
				} else {
					var text strings.Builder
					for _, raw := range row.want {
						var crate crateRow
						if err := json.Unmarshal([]byte(raw), &crate); err != nil {
							t.Fatal(err)
						}
						fmt.Fprintln(&text, crateLine(crate))
					}
					want = fmt.Sprintf("%s%d crates\n", text.String(), len(row.want))
				}
				out, err := pages.run(t, args...)
				if !slices.Equal(offsets, row.offsets) {
					t.Fatalf("json=%t: offsets %v, want %v", asJSON, offsets, row.offsets)
				}
				if row.refusal != "" {
					if err == nil || !strings.Contains(err.Error(), row.refusal) || out != "" {
						t.Fatalf("json=%t: output %.200q, err %v, want only an error with %q", asJSON, out, err, row.refusal)
					}
					continue
				}
				if err != nil || out != want {
					t.Fatalf("json=%t: output %.300q, err %v, want %.300q", asJSON, out, err, want)
				}
			}
		})
	}
}
