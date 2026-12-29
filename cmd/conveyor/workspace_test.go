package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"unsafe"

	"github.com/spf13/cobra"
)

const (
	workspaceTestTime = "2026-12-24T09:30:00Z"

	alphaPreview = "GET /v1/workspaces/alpha/archive-preview"
	alphaRecord  = "GET /v1/workspaces/alpha"
	alphaArchive = "POST /v1/workspaces/alpha/archive"
	alphaRestore = "POST /v1/archived-workspaces/alpha/restore"
	firstPage    = "GET /v1/archived-workspaces?limit=100&offset=0"

	// The answer of the server for a workspace that the caller cannot see.
	hiddenWorkspaceBody = `{"error":"workspace_not_found","message":"Conveyor cannot open this workspace.","unchanged":"This request changed nothing.","next_step":{"actor":"operator","text":"Choose a workspace from your workspace list."}}`
	hiddenWorkspaceText = "Conveyor cannot open this workspace. This request changed nothing. Next: The operator: Choose a workspace from your workspace list."

	badPreviewText     = "Conveyor cannot read the counts and workspace name. Conveyor archived nothing. Check the workspace ID and try again."
	badInputText       = "Conveyor archived nothing. Run the command again and type the full workspace name."
	wrongNameText      = "The name does not match. Conveyor archived nothing. Check the workspace name and try again."
	noTerminalText     = "Conveyor archived nothing. Run this command in a terminal."
	badListText        = "Conveyor cannot show the full list. Run conveyor workspace archived again."
	uncertainText      = "Conveyor cannot confirm the change. Run conveyor workspace archived to check the result."
	badOutputText      = "Conveyor cannot show the result. Check your terminal."
	plainRefusalText   = "Conveyor refused the request. Check the command and your access to this server."
	badArgumentsText   = "Check the command and its arguments. Run conveyor workspace --help."
	emptyArchiveList   = "You have no archived workspaces.\n"
	archivedListHeader = "Workspace ID\tName\tArchived by\tArchive time (UTC)\n"
)

type workspaceTestRecord struct {
	ID, Name       string
	Unfinished     int
	Claims         int
	Archived       bool
	ArchivedAt     string
	ArchivedBy     string
	ArchivedByName string
	Operator       string
}

type workspaceTestRequest struct {
	Label, Body, Workspace, Authorization, ContentType string
	Length                                             int64
}

// workspaceServer keeps workspaces and events as the real routes do, and
// records every request in the trace that it shares with the terminal.
type workspaceServer struct {
	*httptest.Server
	mu         sync.Mutex
	workspaces []*workspaceTestRecord
	events     []string
	requests   []workspaceTestRequest
	trace      []string
	pageSize   int
	// answers replaces the answer to one request, by its label.
	answers map[string]func(http.ResponseWriter)
	// arrive runs before the server handles a request.
	arrive func(label string)
}

func newWorkspaceServer(t *testing.T) *workspaceServer {
	t.Helper()
	s := &workspaceServer{}
	s.reset()
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
}

// reset returns the server to its first state and forgets every record.
func (s *workspaceServer) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.workspaces = []*workspaceTestRecord{
		{ID: "alpha", Name: "Alpha  Ops", Unfinished: 3, Claims: 2, Operator: "usr-owner"},
		{ID: "beta", Name: "Beta", Unfinished: 7, Claims: 5, Operator: "usr-owner"},
		{ID: "foreign", Name: "Foreign", Unfinished: 11, Claims: 13, Operator: "usr-other"},
		{ID: "foreign-old", Name: "Foreign old", Archived: true, ArchivedAt: workspaceTestTime, ArchivedBy: "usr-other", ArchivedByName: "Other", Operator: "usr-other"},
	}
	s.events, s.requests, s.trace, s.pageSize = nil, nil, nil, 100
	s.answers, s.arrive = map[string]func(http.ResponseWriter){}, nil
}

func (s *workspaceServer) record(entry string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.trace = append(s.trace, entry)
}

func (s *workspaceServer) find(id string) *workspaceTestRecord {
	for _, item := range s.workspaces {
		if item.ID == id {
			return item
		}
	}
	return nil
}

// state is every workspace and event as text, for a whole comparison.
func (s *workspaceServer) state() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, _ := json.Marshal(map[string]any{"workspaces": s.workspaces, "events": s.events})
	return string(data)
}

func answerWith(status int, body string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

// brokenAnswer promises more bytes than it sends.
func brokenAnswer(body string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.Header().Set("Content-Length", strconv.Itoa(len(body)+10))
		_, _ = io.WriteString(w, body)
	}
}

func lostAnswer(http.ResponseWriter) { panic(http.ErrAbortHandler) }

// singleConnections gives each request its own connection. Go's client sends a
// read again when a connection that it uses again breaks, which would double a
// step. It never repeats a write, so the tests of the writes do not need this.
func (s *workspaceServer) singleConnections() { s.Config.SetKeepAlivesEnabled(false) }

func (s *workspaceServer) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	label := r.Method + " " + r.URL.EscapedPath()
	if r.URL.RawQuery != "" {
		label += "?" + r.URL.RawQuery
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.trace = append(s.trace, label)
	s.requests = append(s.requests, workspaceTestRequest{Label: label, Body: string(body), Workspace: strings.Join(r.Header.Values("X-Workspace-ID"), ","), Authorization: r.Header.Get("Authorization"), ContentType: r.Header.Get("Content-Type"), Length: r.ContentLength})
	if s.arrive != nil {
		s.arrive(label)
	}
	if answer := s.answers[label]; answer != nil {
		answer(w)
		return
	}
	caller := map[string]string{"Bearer owner-token": "usr-owner", "Bearer other-token": "usr-other"}[r.Header.Get("Authorization")]
	if caller == "" {
		answerWith(http.StatusUnauthorized, "unauthorized\n")(w)
		return
	}
	hidden := answerWith(http.StatusNotFound, hiddenWorkspaceBody+"\n")
	reply := func(value any) { _ = json.NewEncoder(w).Encode(value) }
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v1/tasks":
		w.Header().Set("X-Conveyor-Total", "0")
		_, _ = io.WriteString(w, "[]")
	case r.Method == http.MethodGet && r.URL.Path == "/v1/archived-workspaces":
		s.list(w, r, caller)
	case len(parts) == 4 && parts[1] == "archived-workspaces" && parts[3] == "restore" && r.Method == http.MethodPost:
		item := s.find(parts[2])
		if len(bytes.TrimSpace(body)) != 0 {
			answerWith(http.StatusBadRequest, "a restore takes no request body\n")(w)
			return
		}
		if named := r.Header.Get("X-Workspace-ID"); named != "" && named != parts[2] {
			answerWith(http.StatusBadRequest, `{"error":"workspace_conflict","message":"path workspace conflicts with supplied context"}`)(w)
			return
		}
		if item == nil || !item.Archived || item.Operator != caller {
			hidden(w)
			return
		}
		item.Archived, item.ArchivedAt, item.ArchivedBy, item.ArchivedByName = false, "", "", ""
		s.events = append(s.events, "workspace.restored "+item.ID+" by "+caller)
		reply(map[string]any{"id": item.ID, "archived": false})
	case len(parts) >= 3 && parts[1] == "workspaces":
		if named := r.Header.Get("X-Workspace-ID"); named != "" && named != parts[2] {
			answerWith(http.StatusBadRequest, `{"error":"workspace_conflict","message":"path workspace conflicts with supplied context"}`)(w)
			return
		}
		item := s.find(parts[2])
		if item == nil || item.Archived || item.Operator != caller {
			hidden(w)
			return
		}
		switch action := strings.Join(parts[3:], "/"); {
		case r.Method == http.MethodGet && action == "":
			reply(map[string]any{"id": item.ID, "name": item.Name, "config_version": 1})
		case r.Method == http.MethodGet && action == "archive-preview":
			reply(map[string]any{"unfinished_tasks": item.Unfinished, "live_claims": item.Claims})
		case r.Method == http.MethodPost && action == "archive":
			var request struct{ Name string }
			decoder := json.NewDecoder(bytes.NewReader(body))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&request); err != nil {
				answerWith(http.StatusBadRequest, "invalid JSON body\n")(w)
				return
			}
			if request.Name != item.Name {
				answerWith(http.StatusBadRequest, `{"error":"workspace_name_mismatch","message":"The typed name does not match the workspace name. The workspace is not archived. Send the exact workspace name."}`)(w)
				return
			}
			item.Archived, item.ArchivedAt, item.ArchivedBy, item.ArchivedByName = true, workspaceTestTime, caller, "Owner"
			s.events = append(s.events, "workspace.archived "+item.ID+" by "+caller)
			reply(map[string]any{"id": item.ID, "archived": true, "archived_at": item.ArchivedAt, "archived_by": item.ArchivedBy})
		default:
			http.NotFound(w, r)
		}
	default:
		http.NotFound(w, r)
	}
}

// list serves at most pageSize rows, so a page can be shorter than its limit.
func (s *workspaceServer) list(w http.ResponseWriter, r *http.Request, caller string) {
	rows := []map[string]any{}
	for _, item := range s.workspaces {
		if item.Archived && item.Operator == caller {
			rows = append(rows, map[string]any{"id": item.ID, "name": item.Name, "archived_at": item.ArchivedAt, "archived_by": item.ArchivedBy, "archived_by_name": item.ArchivedByName})
		}
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	w.Header().Set("X-Conveyor-Total", strconv.Itoa(len(rows)))
	w.Header().Set("X-Conveyor-Limit", strconv.Itoa(limit))
	w.Header().Set("X-Conveyor-Offset", strconv.Itoa(offset))
	start := min(offset, len(rows))
	end := min(start+min(limit, s.pageSize), len(rows))
	_ = json.NewEncoder(w).Encode(rows[start:end])
}

// workspaceTerminal is the output sink and the input of one command. Both
// write to the server's trace, so one list holds the order of every step.
type workspaceTerminal struct {
	server    *workspaceServer
	out       strings.Builder
	failWrite string // the write that starts with this text fails
	input     string
	inputErr  error
}

func (w *workspaceTerminal) Write(p []byte) (int, error) {
	if w.failWrite != "" && strings.HasPrefix(string(p), w.failWrite) {
		w.server.record("failed write")
		return 0, errors.New("terminal is gone")
	}
	w.server.record("write " + string(p))
	return w.out.Write(p)
}

func (w *workspaceTerminal) Read(p []byte) (int, error) {
	w.server.record("read")
	if w.input == "" {
		if w.inputErr != nil {
			return 0, w.inputErr
		}
		return 0, io.EOF
	}
	n := copy(p, w.input)
	w.input = w.input[n:]
	return n, nil
}

type workspaceFixture struct {
	*workspaceServer
	t    *testing.T
	root string
}

// newWorkspaceFixture signs the owner in to one server, with beta as the
// saved default workspace.
func newWorkspaceFixture(t *testing.T) *workspaceFixture {
	t.Helper()
	f := &workspaceFixture{t: t, root: isolateLocalAuthTest(t), workspaceServer: newWorkspaceServer(t)}
	t.Setenv("CONVEYOR_ADDR", f.URL)
	f.saveLogin(f.URL, "owner-token", "beta")
	return f
}

func (f *workspaceFixture) saveLogin(server, token, workspace string) {
	f.t.Helper()
	if err := updateLocalServerConfig(server, func(entry *localServerConfig) { entry.Token, entry.Workspace = token, workspace }); err != nil {
		f.t.Fatal(err)
	}
}

func (f *workspaceFixture) settings() string {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.root, "conveyor", "credentials.json"))
	if err != nil {
		f.t.Fatal(err)
	}
	return string(data)
}

func (f *workspaceFixture) forget() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests, f.trace = nil, nil
}

// run executes the real command tree.
func (f *workspaceFixture) run(args ...string) (string, error) {
	terminal := &workspaceTerminal{server: f.workspaceServer}
	return terminal.run(terminal, args...)
}

func (w *workspaceTerminal) run(input io.Reader, args ...string) (string, error) {
	root := newRootCmd()
	root.SetArgs(args)
	root.SetIn(input)
	root.SetOut(w)
	root.SetErr(io.Discard)
	err := root.Execute()
	return w.out.String(), err
}

// archive runs the archive with input that counts as a terminal.
func (f *workspaceFixture) archive(id, input string) (string, error) {
	return f.archiveOn(&workspaceTerminal{server: f.workspaceServer, input: input}, id)
}

func (f *workspaceFixture) archiveOn(terminal *workspaceTerminal, id string) (string, error) {
	command := &cobra.Command{}
	command.SetOut(terminal)
	command.SetIn(terminal)
	err := runWorkspaceArchive(command, newClient(), id, true)
	return terminal.out.String(), err
}

// steps is the trace with one short word for each known text.
func (f *workspaceFixture) steps() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var steps []string
	for _, entry := range f.trace {
		for prefix, word := range map[string]string{
			"write This workspace will disappear": "warning", "write Unfinished tasks": "counts", "write Type the workspace name": "prompt",
			"write Conveyor archived workspace": "archived", "write To restore this workspace": "hint", "write Conveyor restored workspace": "restored",
			"write Workspace ID": "rows", "write You have no archived": "empty",
		} {
			if strings.HasPrefix(entry, prefix) {
				entry = word
			}
		}
		if entry == "read" && len(steps) > 0 && steps[len(steps)-1] == "read" {
			continue // one answer can take more than one read
		}
		steps = append(steps, entry)
	}
	return steps
}

func (f *workspaceFixture) wantSteps(name string, want ...string) {
	f.t.Helper()
	if got := f.steps(); !slices.Equal(got, want) {
		f.t.Fatalf("%s: steps = %q, want %q", name, got, want)
	}
}

// refused runs a command that must fail with exactly this text after exactly
// these steps, and must change no workspace, event or local setting.
func (f *workspaceFixture) refused(name, text string, steps []string, run func() (string, error)) string {
	f.t.Helper()
	f.forget()
	before, settings := f.state(), f.settings()
	output, err := run()
	if err == nil || err.Error() != text {
		f.t.Fatalf("%s: error = %v, want %q; steps %q", name, err, text, f.steps())
	}
	f.wantSteps(name, steps...)
	if strings.Contains(output, "Conveyor archived workspace") || strings.Contains(output, "Conveyor restored workspace") {
		f.t.Fatalf("%s: false success in %q", name, output)
	}
	if f.state() != before {
		f.t.Fatalf("%s: state changed\nfrom %s\nto   %s", name, before, f.state())
	}
	if f.settings() != settings {
		f.t.Fatalf("%s: local settings changed", name)
	}
	return output
}

// archives proves on this fixture that the exact name reaches the archive
// request and that the fixture sees it. It then resets the server, so a
// refusal in the same test cannot pass because nothing ran.
func (f *workspaceFixture) archives(id, name string) {
	f.t.Helper()
	if _, err := f.archive(id, name+"\n"); err != nil || !f.find(id).Archived || len(f.events) != 1 {
		f.t.Fatalf("control archive of %s: error = %v, events = %q, steps = %q", id, err, f.events, f.steps())
	}
	f.reset()
}

// restores proves the same for the archived list and the restore request.
func (f *workspaceFixture) restores(id, name string) {
	f.t.Helper()
	if _, err := f.archive(id, name+"\n"); err != nil {
		f.t.Fatal(err)
	}
	if output, err := f.run("workspace", "archived"); err != nil || !strings.Contains(output, "\n"+id+"\t") {
		f.t.Fatalf("control list: error = %v, output = %q", err, output)
	}
	if _, err := f.run("workspace", "restore", id); err != nil || f.find(id).Archived || len(f.events) != 2 {
		f.t.Fatalf("control restore of %s: error = %v, events = %q, steps = %q", id, err, f.events, f.steps())
	}
	f.reset()
}

// control proves that an ordinary command still sends the selected workspace.
func (f *workspaceFixture) control(want string) {
	f.t.Helper()
	f.forget()
	if _, err := f.run("task", "list"); err != nil || len(f.requests) != 1 || f.requests[0].Workspace != want {
		f.t.Fatalf("control request: error = %v, requests = %+v, want workspace %q", err, f.requests, want)
	}
	f.forget()
}

var archiveSteps = []string{alphaPreview, alphaRecord, "warning", "counts", "prompt", "read", alphaArchive, "archived", "hint"}

func TestWorkspacePreviewOrder(t *testing.T) {
	f := newWorkspaceFixture(t)
	output, err := f.archive("alpha", "Alpha  Ops\n")
	if err != nil {
		t.Fatal(err)
	}
	if counts, prompt := strings.Index(output, "Unfinished tasks: 3\nLive claims: 2\n"), strings.Index(output, "Type the workspace name exactly: Alpha  Ops\n"); counts < 0 || prompt < counts {
		t.Fatalf("prompt precedes counts: %q", output)
	}
	f.wantSteps("archive", archiveSteps...)
	if !f.find("alpha").Archived || f.find("beta").Archived {
		t.Fatalf("state = %s", f.state())
	}
}

func TestWorkspaceCounts(t *testing.T) {
	f := newWorkspaceFixture(t)
	f.singleConnections()
	for _, counts := range [][2]int{{0, 0}, {0, 4}, {9, 0}, {12, 1}} {
		f.reset()
		f.find("alpha").Unfinished, f.find("alpha").Claims = counts[0], counts[1]
		output, err := f.archive("alpha", "Alpha  Ops\n")
		if want := fmt.Sprintf("Unfinished tasks: %d\nLive claims: %d\n", counts[0], counts[1]); err != nil || !strings.Contains(output, want) || !f.find("alpha").Archived {
			t.Fatalf("counts %v: error = %v, output = %q", counts, err, output)
		}
	}
	f.reset()
	bad := map[string]func(http.ResponseWriter){
		"absent unfinished_tasks": answerWith(200, `{"live_claims":2}`),
		"absent live_claims":      answerWith(200, `{"unfinished_tasks":3}`),
		"both absent":             answerWith(200, `{}`),
		"null body":               answerWith(200, `null`),
		"empty body":              answerWith(200, ``),
		"cut JSON":                answerWith(200, `{"unfinished_tasks":3,"live_claims":2`),
		"second document":         answerWith(200, `{"unfinished_tasks":3,"live_claims":2} {}`),
		"cut connection":          brokenAnswer(`{"unfinished_tasks":3,"live_claims":2}`),
		"lost connection":         lostAnswer,
		"server error":            answerWith(500, "internal server error\n"),
		"other success status":    answerWith(201, `{"unfinished_tasks":3,"live_claims":2}`),
	}
	for _, value := range []string{`null`, `-1`, `"2"`, `1.5`, `true`, `[]`, `99999999999999999999`} {
		bad["unfinished_tasks "+value] = answerWith(200, `{"unfinished_tasks":`+value+`,"live_claims":2}`)
		bad["live_claims "+value] = answerWith(200, `{"unfinished_tasks":3,"live_claims":`+value+`}`)
	}
	for name, answer := range bad {
		f.answers[alphaPreview] = answer
		f.forget()
		output, _ := f.archive("alpha", "Alpha  Ops\n")
		if strings.Contains(output, "Type the workspace name") {
			t.Fatalf("%s: unexpected prompt: %q", name, output)
		}
		f.reset()
		f.answers[alphaPreview] = answer
		f.refused(name, badPreviewText, []string{alphaPreview}, func() (string, error) { return f.archive("alpha", "Alpha  Ops\n") })
	}
}

func TestWorkspaceNameRead(t *testing.T) {
	f := newWorkspaceFixture(t)
	f.singleConnections()
	f.archives("alpha", "Alpha  Ops")
	for name, answer := range map[string]func(http.ResponseWriter){
		"other record":    answerWith(200, `{"id":"beta","name":"Alpha  Ops"}`),
		"no ID":           answerWith(200, `{"name":"Alpha  Ops"}`),
		"no name":         answerWith(200, `{"id":"alpha"}`),
		"empty name":      answerWith(200, `{"id":"alpha","name":""}`),
		"wrong type":      answerWith(200, `{"id":"alpha","name":7}`),
		"cut JSON":        answerWith(200, `{"id":"alpha","name":"Alpha  Ops"`),
		"cut connection":  brokenAnswer(`{"id":"alpha","name":"Alpha  Ops"}`),
		"lost connection": lostAnswer,
		"server error":    answerWith(503, "busy"),
	} {
		f.answers[alphaRecord] = answer
		f.forget()
		if output, _ := f.archive("alpha", "Alpha  Ops\n"); strings.Contains(output, "Type the workspace name") {
			t.Fatalf("%s: prompt for the wrong record: %q", name, output)
		}
		f.refused(name, badPreviewText, []string{alphaPreview, alphaRecord}, func() (string, error) { return f.archive("alpha", "Alpha  Ops\n") })
	}
}

func TestWorkspaceExactName(t *testing.T) {
	f := newWorkspaceFixture(t)
	for _, name := range []string{"Alpha  Ops", "Équipe ሀ 東京", `back\slash "quoted" <b>&`, "a"} {
		f.reset()
		f.find("alpha").Name = name
		f.archives("alpha", name)
	}
	composed, decomposed := "Caf\u00e9", "Cafe\u0301"
	for _, tc := range []struct{ name, stored, answer string }{
		{"extra space at the end", "Alpha  Ops", "Alpha  Ops "},
		{"extra space at the start", "Alpha  Ops", " Alpha  Ops"},
		{"extra tab", "Alpha  Ops", "Alpha  Ops\t"},
		{"one inner space", "Alpha  Ops", "Alpha Ops"},
		{"other case", "Alpha  Ops", "alpha  ops"},
		{"the ID", "Alpha  Ops", "alpha"},
		{"another workspace", "Alpha  Ops", "Beta"},
		{"first part", "Alpha  Ops", "Alpha"},
		{"other Unicode form", composed, decomposed},
		{"extra carriage return", "Alpha  Ops", "Alpha  Ops\r\r"},
	} {
		f.reset()
		f.find("alpha").Name = tc.stored
		_, _ = f.archive("alpha", tc.answer+"\n")
		if slices.Contains(f.steps(), alphaArchive) {
			t.Fatalf("%s reaches POST", tc.name)
		}
		f.refused(tc.name, wrongNameText, archiveSteps[:6], func() (string, error) { return f.archive("alpha", tc.answer+"\n") })
	}
}

func TestWorkspaceInput(t *testing.T) {
	f := newWorkspaceFixture(t)
	const lines = "First\nSecond\n\nFourth"
	for _, tc := range []struct{ stored, input string }{
		{"Alpha", "Alpha\n"}, {"Alpha", "Alpha\r\n"}, {"Alpha", "Alpha\nmore text"}, {lines, lines + "\n"}, {lines, lines + "\r\n"},
	} {
		f.reset()
		f.find("alpha").Name = tc.stored
		if _, err := f.archive("alpha", tc.input); err != nil || !f.find("alpha").Archived {
			t.Fatalf("answer %q to %q: error = %v", tc.input, tc.stored, err)
		}
	}
	broken := errors.New("input broke: Alpha")
	for _, tc := range []struct {
		name, stored, input string
		err                 error
		text                string
	}{
		{"unterminated exact name", "Alpha", "Alpha", nil, badInputText},
		{"no input", "Alpha", "", nil, badInputText},
		{"empty line", "Alpha", "\n", nil, badInputText},
		{"empty line with CRLF", "Alpha", "\r\n", nil, badInputText},
		{"failed input", "Alpha", "", broken, badInputText},
		{"failed input after the name", "Alpha", "Alpha", broken, badInputText},
		{"first line only", lines, "First\n", nil, badInputText},
		{"unterminated last line", lines, lines, nil, badInputText},
		{"CRLF inside the name", lines, "First\r\nSecond\n\nFourth\n", nil, wrongNameText},
		{"wrong last line", lines, "First\nSecond\n\nfourth\n", nil, wrongNameText},
	} {
		f.reset()
		f.find("alpha").Name = tc.stored
		run := func() (string, error) {
			return f.archiveOn(&workspaceTerminal{server: f.workspaceServer, input: tc.input, inputErr: tc.err}, "alpha")
		}
		if _, _ = run(); f.find("alpha").Archived {
			t.Fatalf("%s archives", tc.name)
		}
		f.refused(tc.name, tc.text, archiveSteps[:6], run)
	}
}

// openWorkspaceTerminal opens a real pseudo-terminal. It returns the side
// where a person types and the side that a command reads.
func openWorkspaceTerminal(t *testing.T) (keyboard, input *os.File) {
	t.Helper()
	keyboard, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { keyboard.Close() })
	const unlock, number = 0x40045431, 0x80045430 // TIOCSPTLCK and TIOCGPTN on Linux
	var zero, pts int32
	for request, value := range map[uintptr]*int32{unlock: &zero, number: &pts} {
		if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, keyboard.Fd(), request, uintptr(unsafe.Pointer(value))); errno != 0 {
			t.Fatal(errno)
		}
	}
	input, err = os.OpenFile(fmt.Sprintf("/dev/pts/%d", pts), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { input.Close() })
	return keyboard, input
}

func TestWorkspaceTerminal(t *testing.T) {
	f := newWorkspaceFixture(t)
	f.archives("alpha", "Alpha  Ops")
	if runtime.GOOS == "linux" {
		keyboard, input := openWorkspaceTerminal(t)
		if _, err := io.WriteString(keyboard, "Alpha  Ops\n"); err != nil {
			t.Fatal(err)
		}
		output, err := (&workspaceTerminal{server: f.workspaceServer}).run(input, "workspace", "archive", "alpha")
		if err != nil || !f.find("alpha").Archived || !strings.Contains(output, "Conveyor archived workspace alpha.") {
			t.Fatalf("a real terminal: error = %v, output = %q", err, output)
		}
		f.reset()
	}
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	if _, err := io.WriteString(write, "Alpha  Ops\n"); err != nil {
		t.Fatal(err)
	}
	write.Close()
	device, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer device.Close()
	through := func(input io.Reader) func() (string, error) {
		return func() (string, error) {
			return (&workspaceTerminal{server: f.workspaceServer}).run(input, "workspace", "archive", "alpha")
		}
	}
	_, pipeErr := through(read)()
	if left, err := io.ReadAll(read); err != nil || string(left) != "Alpha  Ops\n" {
		t.Fatalf("pipe reaches read: %q left, error = %v, command error = %v", left, err, pipeErr)
	}
	for name, input := range map[string]io.Reader{"pipe": read, "character device": device, "reader": strings.NewReader("Alpha  Ops\n")} {
		output := f.refused(name, noTerminalText, archiveSteps[:4], through(input))
		if !strings.Contains(output, "Unfinished tasks: 3\nLive claims: 2\n") {
			t.Fatalf("%s: counts are missing in %q", name, output)
		}
	}
}

func TestWorkspaceConfirmationOrder(t *testing.T) {
	f := newWorkspaceFixture(t)
	_, err := f.archive("alpha", "Alpha  Ops\n")
	steps := f.steps()
	read, post := slices.Index(steps, "read"), slices.Index(steps, alphaArchive)
	if post >= 0 && (read < 0 || post < read) {
		t.Fatalf("POST precedes input: %q", steps)
	}
	if err != nil || read < 0 || post < 0 {
		t.Fatalf("error = %v, steps = %q", err, steps)
	}
	if posts := len(slices.DeleteFunc(steps, func(step string) bool { return step != alphaArchive })); posts != 1 {
		t.Fatalf("%d archive requests, want 1", posts)
	}
}

func TestWorkspaceArchiveTarget(t *testing.T) {
	f := newWorkspaceFixture(t)
	const odd = "odd id%2F?#ü"
	for _, tc := range []struct{ name, saved, environment, flag, selected string }{
		{"another saved default", "beta", "", "", "beta"},
		{"no selection", "", "", "", ""},
		{"the target as default", "alpha", "", "", "alpha"},
		{"another environment value", "beta", "foreign", "", "foreign"},
		{"another flag", "beta", "foreign", "foreign-old", "foreign-old"},
	} {
		f.reset()
		f.saveLogin(f.URL, "owner-token", tc.saved)
		t.Setenv("CONVEYOR_WORKSPACE", tc.environment)
		// The real tree with a pipe reads the counts, so it covers the flag.
		var flags []string
		if tc.flag != "" {
			flags = []string{"--workspace", tc.flag}
		}
		if _, err := f.run(append(flags, "task", "list")...); err != nil || len(f.requests) != 1 || f.requests[0].Workspace != tc.selected {
			t.Fatalf("%s: control request: error = %v, requests = %+v", tc.name, err, f.requests)
		}
		f.forget()
		piped := func() (string, error) { return f.run(append(flags, "workspace", "archive", "alpha")...) }
		_, _ = piped()
		for _, request := range f.requests {
			if request.Workspace != "alpha" {
				t.Fatalf("%s: conflicting header on %s: %q", tc.name, request.Label, request.Workspace)
			}
		}
		f.refused(tc.name, noTerminalText, archiveSteps[:4], piped)
		// The terminal runner covers all three requests with the same choice.
		f.forget()
		workspaceFlag, workspaceFlagExplicit = tc.flag, tc.flag != ""
		if _, err := f.archive("alpha", "Alpha  Ops\n"); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		workspaceFlag, workspaceFlagExplicit = "", false
		want := []workspaceTestRequest{
			{Label: alphaPreview, Workspace: "alpha", Authorization: "Bearer owner-token"},
			{Label: alphaRecord, Workspace: "alpha", Authorization: "Bearer owner-token"},
			{Label: alphaArchive, Workspace: "alpha", Authorization: "Bearer owner-token", ContentType: "application/json", Body: `{"name":"Alpha  Ops"}`, Length: 21},
		}
		if !slices.Equal(f.requests, want) {
			t.Fatalf("%s: requests = %+v, want %+v", tc.name, f.requests, want)
		}
	}
	// An unusual ID stays one path segment in each request.
	t.Setenv("CONVEYOR_WORKSPACE", "")
	f.reset()
	f.workspaces = append(f.workspaces, &workspaceTestRecord{ID: odd, Name: "Odd", Operator: "usr-owner"})
	if _, err := f.archive(odd, "Odd\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.run("workspace", "restore", odd); err != nil {
		t.Fatal(err)
	}
	const segment = "odd%20id%252F%3F%23%C3%BC"
	f.wantSteps("unusual ID", "GET /v1/workspaces/"+segment+"/archive-preview", "GET /v1/workspaces/"+segment, "warning", "counts", "prompt", "read", "POST /v1/workspaces/"+segment+"/archive", "archived", "hint", "POST /v1/archived-workspaces/"+segment+"/restore", "restored")
}

func TestWorkspaceArchive(t *testing.T) {
	f := newWorkspaceFixture(t)
	settings := f.settings()
	output, err := f.archive("alpha", "Alpha  Ops\n")
	if last := f.requests[len(f.requests)-1]; last.Body != `{"name":"Alpha  Ops"}` {
		t.Fatalf("exact body differs: %s", last.Body)
	}
	if err != nil {
		t.Fatal(err)
	}
	want := "This workspace will disappear for everyone. All work in it will stop. Conveyor will delete nothing.\n" +
		"Unfinished tasks: 3\nLive claims: 2\n" +
		"Type the workspace name exactly: Alpha  Ops\n" +
		"Conveyor archived workspace alpha. Your default workspace stays the same.\n" +
		"To restore this workspace, run conveyor --server " + f.URL + " workspace restore alpha.\n"
	if output != want {
		t.Fatalf("output = %q\nwant     %q", output, want)
	}
	f.wantSteps("archive", archiveSteps...)
	const state = `{"events":["workspace.archived alpha by usr-owner"],"workspaces":[` +
		`{"ID":"alpha","Name":"Alpha  Ops","Unfinished":3,"Claims":2,"Archived":true,"ArchivedAt":"2026-12-24T09:30:00Z","ArchivedBy":"usr-owner","ArchivedByName":"Owner","Operator":"usr-owner"},` +
		`{"ID":"beta","Name":"Beta","Unfinished":7,"Claims":5,"Archived":false,"ArchivedAt":"","ArchivedBy":"","ArchivedByName":"","Operator":"usr-owner"},` +
		`{"ID":"foreign","Name":"Foreign","Unfinished":11,"Claims":13,"Archived":false,"ArchivedAt":"","ArchivedBy":"","ArchivedByName":"","Operator":"usr-other"},` +
		`{"ID":"foreign-old","Name":"Foreign old","Unfinished":0,"Claims":0,"Archived":true,"ArchivedAt":"2026-12-24T09:30:00Z","ArchivedBy":"usr-other","ArchivedByName":"Other","Operator":"usr-other"}]}`
	if got := f.state(); got != state {
		t.Fatalf("state = %s\nwant    %s", got, state)
	}
	if f.settings() != settings {
		t.Fatal("the archive changed the local settings")
	}
}

func TestWorkspaceRename(t *testing.T) {
	f := newWorkspaceFixture(t)
	f.archives("alpha", "Alpha  Ops")
	f.arrive = func(label string) {
		if label == alphaArchive {
			f.find("alpha").Name = "Renamed"
		}
	}
	output, err := f.archive("alpha", "Alpha  Ops\n")
	if err == nil || strings.Contains(output, "Conveyor archived workspace") {
		t.Fatalf("rename race reports success: error = %v, output = %q", err, output)
	}
	if err.Error() != wrongNameText || f.find("alpha").Archived || len(f.events) != 0 {
		t.Fatalf("error = %v, state = %s", err, f.state())
	}
	f.wantSteps("rename", archiveSteps[:7]...)
}

func TestWorkspaceArchiveDefault(t *testing.T) {
	f := newWorkspaceFixture(t)
	f.saveLogin(f.URL, "owner-token", "alpha")
	settings := f.settings()
	// A flag hides the saved default from this command, so the hint cannot
	// depend on it.
	for _, flag := range []string{"", "beta"} {
		f.reset()
		workspaceFlag, workspaceFlagExplicit = flag, flag != ""
		output, err := f.archive("alpha", "Alpha  Ops\n")
		workspaceFlag, workspaceFlagExplicit = "", false
		if err != nil || !f.find("alpha").Archived {
			t.Fatalf("flag %q: error = %v", flag, err)
		}
		if !strings.HasSuffix(output, "Conveyor archived workspace alpha. Your default workspace stays the same.\nTo restore this workspace, run conveyor --server "+f.URL+" workspace restore alpha.\n") {
			t.Fatalf("flag %q: missing recovery command: %q", flag, output)
		}
		if f.settings() != settings {
			t.Fatalf("flag %q: the default workspace changed", flag)
		}
	}
	f.control("alpha")
}

func TestWorkspaceHintServer(t *testing.T) {
	f := newWorkspaceFixture(t)
	other := newWorkspaceServer(t)
	f.saveLogin(other.URL, "owner-token", "")
	serverFlag, serverFlagExplicit = other.URL, true
	terminal := &workspaceTerminal{server: other, input: "Alpha  Ops\n"}
	output, err := f.archiveOn(terminal, "alpha")
	serverFlag, serverFlagExplicit = "", false
	if err != nil || !other.find("alpha").Archived || len(f.requests) != 0 {
		t.Fatalf("error = %v, requests to the default server = %+v", err, f.requests)
	}
	const start = "To restore this workspace, run conveyor "
	hint := output[strings.LastIndex(output, start)+len(start):]
	if hint != "--server "+other.URL+" workspace restore alpha.\n" {
		t.Fatalf("the hint does not name the server in use: %q", hint)
	}
	// The printed command, as a person copies it, restores on that server.
	if _, err := f.run(strings.Fields(strings.TrimSuffix(hint, ".\n"))...); err != nil || other.find("alpha").Archived || len(f.requests) != 0 {
		t.Fatalf("the printed command: error = %v, state = %s", err, other.state())
	}
	// A shell reads a server path with its own characters as one plain word.
	const base = "/team$USER"
	prefixed := httptest.NewServer(http.StripPrefix(base, http.HandlerFunc(other.serve)))
	defer prefixed.Close()
	f.saveLogin(prefixed.URL+base, "owner-token", "")
	other.reset()
	serverFlag, serverFlagExplicit = prefixed.URL+base, true
	output, err = f.archiveOn(&workspaceTerminal{server: other, input: "Alpha  Ops\n"}, "alpha")
	serverFlag, serverFlagExplicit = "", false
	if err != nil {
		t.Fatal(err)
	}
	server := strings.TrimSuffix(output[strings.LastIndex(output, "--server ")+len("--server "):], " workspace restore alpha.\n")
	if word, err := exec.Command("sh", "-c", "printf %s "+server).Output(); err != nil || string(word) != prefixed.URL+base {
		t.Fatalf("a shell reads the server %s as %q, error = %v", server, word, err)
	}
}

func TestWorkspaceOutput(t *testing.T) {
	f := newWorkspaceFixture(t)
	f.archives("alpha", "Alpha  Ops")
	f.restores("alpha", "Alpha  Ops")
	for i, start := range []string{"This workspace", "Unfinished", "Type the"} {
		f.refused(start, badOutputText, append(slices.Clone(archiveSteps[:2+i]), "failed write"), func() (string, error) {
			return f.archiveOn(&workspaceTerminal{server: f.workspaceServer, input: "Alpha  Ops\n", failWrite: start}, "alpha")
		})
	}
	// After the request the person cannot know the result from the output.
	for i, start := range []string{"Conveyor archived", "To restore"} {
		f.reset()
		_, err := f.archiveOn(&workspaceTerminal{server: f.workspaceServer, input: "Alpha  Ops\n", failWrite: start}, "alpha")
		if err == nil || err.Error() != uncertainText || !f.find("alpha").Archived {
			t.Fatalf("%s: error = %v", start, err)
		}
		f.wantSteps(start, append(slices.Clone(archiveSteps[:7+i]), "failed write")...)
	}
	f.refused("rows", badOutputText, []string{firstPage, "failed write"}, func() (string, error) {
		terminal := &workspaceTerminal{server: f.workspaceServer, failWrite: "Workspace ID"}
		return terminal.run(terminal, "workspace", "archived")
	})
	terminal := &workspaceTerminal{server: f.workspaceServer, failWrite: "Conveyor restored"}
	if _, err := terminal.run(terminal, "workspace", "restore", "alpha"); err == nil || err.Error() != uncertainText || f.find("alpha").Archived {
		t.Fatalf("restore: error = %v, state = %s", err, f.state())
	}
	f.refused("empty list", badOutputText, []string{firstPage, "failed write"}, func() (string, error) {
		terminal := &workspaceTerminal{server: f.workspaceServer, failWrite: "You have"}
		return terminal.run(terminal, "workspace", "archived")
	})
}

// addArchived gives the owner count archived workspaces.
func (f *workspaceFixture) addArchived(count int) (want string) {
	want = archivedListHeader
	for i := range count {
		id := fmt.Sprintf("old-%03d", i)
		f.workspaces = append(f.workspaces, &workspaceTestRecord{ID: id, Name: "Old " + id, Archived: true, ArchivedAt: workspaceTestTime, ArchivedBy: "usr-owner", ArchivedByName: "Owner", Operator: "usr-owner"})
		want += id + "\tOld " + id + "\tOwner (usr-owner)\t" + workspaceTestTime + "\n"
	}
	return want
}

func TestWorkspacePages(t *testing.T) {
	f := newWorkspaceFixture(t)
	if output, err := f.run("workspace", "archived"); err != nil || output != emptyArchiveList {
		t.Fatalf("empty list: error = %v, output = %q", err, output)
	}
	f.wantSteps("empty list", firstPage, "empty")
	for _, tc := range []struct {
		rows, page int
		offsets    []int
	}{{1, 100, []int{0}}, {100, 100, []int{0}}, {101, 100, []int{0, 100}}, {250, 100, []int{0, 100, 200}}, {95, 40, []int{0, 40, 80}}} {
		f.reset()
		f.pageSize = tc.page
		want := f.addArchived(tc.rows)
		output, err := f.run("workspace", "archived")
		if err != nil {
			t.Fatalf("%d rows: %v", tc.rows, err)
		}
		if last := fmt.Sprintf("old-%03d\t", tc.rows-1); !strings.Contains(output, last) {
			t.Fatalf("final operator row missing: %d rows in pages of %d end at %q", tc.rows, tc.page, output[max(0, len(output)-90):])
		}
		if output != want {
			t.Fatalf("%d rows: output = %q", tc.rows, output)
		}
		var steps []string
		for _, offset := range tc.offsets {
			steps = append(steps, fmt.Sprintf("GET /v1/archived-workspaces?limit=100&offset=%d", offset))
		}
		f.wantSteps("pages", append(steps, "rows")...)
	}
}

func TestWorkspacePageError(t *testing.T) {
	f := newWorkspaceFixture(t)
	f.singleConnections()
	const secondPage = "GET /v1/archived-workspaces?limit=100&offset=2"
	row := func(id string) string {
		return `{"id":"` + id + `","name":"N","archived_at":"2026-12-24T09:30:00Z","archived_by":"usr-owner","archived_by_name":""}`
	}
	page := func(total, limit, offset, body string) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) {
			for name, value := range map[string]string{"X-Conveyor-Total": total, "X-Conveyor-Limit": limit, "X-Conveyor-Offset": offset} {
				if value != "" {
					w.Header().Set(name, value)
				}
			}
			_, _ = io.WriteString(w, body)
		}
	}
	two := page("3", "100", "0", "["+row("a")+","+row("b")+"]")
	f.answers[firstPage], f.answers[secondPage] = two, page("3", "100", "2", "["+row("c")+"]")
	if output, err := f.run("workspace", "archived"); err != nil || strings.Count(output, "\n") != 4 {
		t.Fatalf("control pages: error = %v, output = %q", err, output)
	}
	check := func(name, text string, steps ...string) {
		t.Helper()
		if output, err := f.run("workspace", "archived"); err == nil {
			t.Fatalf("%s: partial success instead of an error: %q", name, output)
		}
		if output := f.refused(name, text, steps, func() (string, error) { return f.run("workspace", "archived") }); output != "" {
			t.Fatalf("%s: partial list %q", name, output)
		}
	}
	for name, answer := range map[string]func(http.ResponseWriter){
		"no total":             page("", "100", "0", "["+row("a")+"]"),
		"no limit":             page("1", "", "0", "["+row("a")+"]"),
		"no offset":            page("1", "100", "", "["+row("a")+"]"),
		"total is text":        page("many", "100", "0", "["+row("a")+"]"),
		"negative total":       page("-1", "100", "0", "[]"),
		"other limit":          page("1", "50", "0", "["+row("a")+"]"),
		"other offset":         page("1", "100", "1", "["+row("a")+"]"),
		"empty below total":    page("1", "100", "0", "[]"),
		"rows above total":     page("1", "100", "0", "["+row("a")+","+row("b")+"]"),
		"doubled row":          page("2", "100", "0", "["+row("a")+","+row("a")+"]"),
		"null list":            page("0", "100", "0", "null"),
		"cut JSON":             page("1", "100", "0", "["+row("a")),
		"object":               page("1", "100", "0", row("a")),
		"null row":             page("1", "100", "0", "[null]"),
		"row without ID":       page("1", "100", "0", "["+strings.Replace(row("a"), `"id":"a",`, "", 1)+"]"),
		"row without name":     page("1", "100", "0", "["+strings.Replace(row("a"), `"name":"N",`, "", 1)+"]"),
		"row without time":     page("1", "100", "0", "["+strings.Replace(row("a"), `"archived_at":"2026-12-24T09:30:00Z",`, "", 1)+"]"),
		"row with a bad time":  page("1", "100", "0", "["+strings.Replace(row("a"), "2026-12-24T09:30:00Z", "yesterday", 1)+"]"),
		"row without actor":    page("1", "100", "0", "["+strings.Replace(row("a"), `"archived_by":"usr-owner",`, "", 1)+"]"),
		"row without a name":   page("1", "100", "0", "["+strings.Replace(row("a"), `,"archived_by_name":""`, "", 1)+"]"),
		"cut connection":       brokenAnswer("[]"),
		"lost connection":      lostAnswer,
		"server error":         answerWith(500, "internal server error\n"),
		"other success status": answerWith(206, "[]"),
	} {
		f.answers[firstPage] = answer
		check(name, badListText, firstPage)
	}
	f.answers[firstPage] = two
	for name, answer := range map[string]func(http.ResponseWriter){
		"later empty page":    page("3", "100", "2", "[]"),
		"changed total":       page("4", "100", "2", "["+row("c")+"]"),
		"smaller total":       page("2", "100", "2", "[]"),
		"row of an old page":  page("3", "100", "2", "["+row("b")+"]"),
		"later server error":  answerWith(502, "bad gateway"),
		"later cut JSON":      page("3", "100", "2", "["+row("c")),
		"later lost answer":   lostAnswer,
		"later short headers": page("3", "", "2", "["+row("c")+"]"),
	} {
		f.answers[secondPage] = answer
		check(name, badListText, firstPage, secondPage)
	}
	f.answers[secondPage] = answerWith(404, hiddenWorkspaceBody)
	check("later refusal", hiddenWorkspaceText, firstPage, secondPage)
}

func TestWorkspacePageHeaders(t *testing.T) {
	f := newWorkspaceFixture(t)
	const secondPage = "GET /v1/archived-workspaces?limit=100&offset=2"
	row := func(id string) string {
		return `{"id":"` + id + `","name":"N","archived_at":"2026-12-24T09:30:00Z","archived_by":"usr-owner","archived_by_name":""}`
	}
	// Each page is right by itself. The extra pair adds a second header line.
	page := func(total, offset, body string, extra ...string) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) {
			w.Header().Add("X-Conveyor-Total", total)
			w.Header().Add("X-Conveyor-Limit", "100")
			w.Header().Add("X-Conveyor-Offset", offset)
			if len(extra) == 2 {
				w.Header().Add(extra[0], extra[1])
			}
			_, _ = io.WriteString(w, body)
		}
	}
	list := func() (string, error) { return f.run("workspace", "archived") }
	check := func(name string, steps ...string) {
		t.Helper()
		if output, err := list(); err == nil {
			t.Fatalf("%s: a doubled page header passes: %q", name, output)
		}
		if output := f.refused(name, badListText, steps, list); output != "" {
			t.Fatalf("%s: partial list %q", name, output)
		}
	}
	two, one := "["+row("a")+","+row("b")+"]", "["+row("c")+"]"
	f.answers[firstPage], f.answers[secondPage] = page("3", "0", two), page("3", "2", one)
	if output, err := list(); err != nil || strings.Count(output, "\n") != 4 {
		t.Fatalf("control pages: error = %v, output = %q", err, output)
	}
	for _, tc := range []struct{ header, same, first, later string }{
		{"X-Conveyor-Total", "3", "4", "4"}, {"X-Conveyor-Limit", "100", "2", "2"}, {"X-Conveyor-Offset", "2", "1", "0"},
	} {
		// The first value alone would make a whole list on one page.
		f.answers[firstPage] = page("2", "0", two, tc.header, tc.first)
		check("first page, other "+tc.header, firstPage)
		f.answers[firstPage] = page("3", "0", two)
		f.answers[secondPage] = page("3", "2", one, tc.header, tc.later)
		check("later page, other "+tc.header, firstPage, secondPage)
		// Two equal lines are still not one value.
		f.answers[secondPage] = page("3", "2", one, tc.header, tc.same)
		check("later page, equal "+tc.header, firstPage, secondPage)
	}
}

func TestWorkspaceRows(t *testing.T) {
	f := newWorkspaceFixture(t)
	add := func(id, name, at, by, byName string) {
		f.workspaces = append(f.workspaces, &workspaceTestRecord{ID: id, Name: name, Archived: true, ArchivedAt: at, ArchivedBy: by, ArchivedByName: byName, Operator: "usr-owner"})
	}
	add("one", "Same", "2026-12-24T11:30:00+02:00", "usr-1", "Sam")
	add("two", "Same", "2026-01-02T03:04:05.678901Z", "usr-2", "Sam")
	add("three", "Third", "2026-01-02T00:30:00-05:00", "usr-3", "")
	output, err := f.run("workspace", "archived")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output, "three\tThird\tusr-3\t") {
		t.Fatalf("blank actor instead of ID: %q", output)
	}
	want := "Workspace ID\tName\tArchived by\tArchive time (UTC)\n" +
		"one\tSame\tSam (usr-1)\t2026-12-24T09:30:00Z\n" +
		"two\tSame\tSam (usr-2)\t2026-01-02T03:04:05Z\n" +
		"three\tThird\tusr-3\t2026-01-02T05:30:00Z\n"
	if output != want {
		t.Fatalf("output = %q\nwant     %q", output, want)
	}
}

func TestWorkspaceControls(t *testing.T) {
	f := newWorkspaceFixture(t)
	const name = "Red \x1b[31m\tline\nnext"
	const shown = `Red \x1b[31m\tline\nnext`
	f.workspaces = append(f.workspaces, &workspaceTestRecord{ID: "odd\x1bid", Name: name, Archived: true, ArchivedAt: workspaceTestTime, ArchivedBy: "usr\n1", ArchivedByName: "Eve\r\x07", Operator: "usr-owner"})
	output, err := f.run("workspace", "archived")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(output, "\n") != 2 || strings.ContainsAny(output, "\x1b\r\x07") || strings.Count(output, "\t") != 6 {
		t.Fatalf("extra line or escape byte in the list: %q", output)
	}
	if want := archivedListHeader + `"odd\x1bid"` + "\t" + shown + "\t" + `Eve\r\a ("usr\n1")` + "\t" + workspaceTestTime + "\n"; output != want {
		t.Fatalf("output = %q\nwant     %q", output, want)
	}
	// The prompt is safe too, and the comparison still uses the raw name.
	f.reset()
	f.find("alpha").Name = name
	output, err = f.archive("alpha", name+"\n")
	if err != nil || !f.find("alpha").Archived {
		t.Fatalf("raw name: error = %v", err)
	}
	if !strings.Contains(output, "Type the workspace name exactly: "+shown+"\n") || strings.Contains(output, "\x1b") {
		t.Fatalf("extra line or escape byte in the prompt: %q", output)
	}
	f.reset()
	f.find("alpha").Name = name
	f.refused("the shown form", badInputText, archiveSteps[:6], func() (string, error) { return f.archive("alpha", shown+"\n") })
}

// selections are the ways to name a workspace that the list and the restore
// must not send.
func (f *workspaceFixture) selections(run func(name string, flags []string)) {
	for _, tc := range []struct{ name, saved, environment, flag, selected string }{
		{"no selection", "", "", "", ""},
		{"archived default", "alpha", "", "", "alpha"},
		{"another environment value", "alpha", "beta", "", "beta"},
		{"another flag", "alpha", "foreign", "beta", "beta"},
	} {
		f.reset()
		f.saveLogin(f.URL, "owner-token", tc.saved)
		f.t.Setenv("CONVEYOR_WORKSPACE", tc.environment)
		var flags []string
		if tc.flag != "" {
			flags = []string{"--workspace", tc.flag}
		}
		if _, err := f.run(append(slices.Clone(flags), "task", "list")...); err != nil || len(f.requests) != 1 || f.requests[0].Workspace != tc.selected {
			f.t.Fatalf("%s: control request: error = %v, requests = %+v", tc.name, err, f.requests)
		}
		// The person has no live workspace at all.
		for _, id := range []string{"alpha", "beta"} {
			item := f.find(id)
			item.Archived, item.ArchivedAt, item.ArchivedBy, item.ArchivedByName = true, workspaceTestTime, "usr-owner", "Owner"
		}
		f.forget()
		run(tc.name, flags)
	}
	f.t.Setenv("CONVEYOR_WORKSPACE", "")
}

func TestWorkspaceListSelector(t *testing.T) {
	f := newWorkspaceFixture(t)
	f.selections(func(name string, flags []string) {
		output, err := f.run(append(slices.Clone(flags), "workspace", "archived")...)
		if len(f.requests) != 1 {
			t.Fatalf("%s: requests = %+v", name, f.requests)
		}
		if f.requests[0].Workspace != "" {
			t.Fatalf("%s: archived default leaks into header: %q", name, f.requests[0].Workspace)
		}
		if want := (workspaceTestRequest{Label: firstPage, Authorization: "Bearer owner-token"}); f.requests[0] != want {
			t.Fatalf("%s: request = %+v, want %+v", name, f.requests[0], want)
		}
		if want := archivedListHeader + "alpha\tAlpha  Ops\tOwner (usr-owner)\t" + workspaceTestTime + "\nbeta\tBeta\tOwner (usr-owner)\t" + workspaceTestTime + "\n"; err != nil || output != want {
			t.Fatalf("%s: error = %v, output = %q", name, err, output)
		}
	})
}

func TestWorkspaceRestore(t *testing.T) {
	f := newWorkspaceFixture(t)
	before := f.state()
	if _, err := f.archive("alpha", "Alpha  Ops\n"); err != nil {
		t.Fatal(err)
	}
	f.forget()
	settings := f.settings()
	output, err := f.run("workspace", "restore", "alpha")
	if len(f.requests) != 1 {
		t.Fatalf("requests = %+v, error = %v", f.requests, err)
	}
	if f.requests[0].Body != "" || f.requests[0].Length != 0 {
		t.Fatalf("nonempty restore body: %+v", f.requests[0])
	}
	if want := (workspaceTestRequest{Label: alphaRestore, Authorization: "Bearer owner-token"}); f.requests[0] != want {
		t.Fatalf("request = %+v, want %+v", f.requests[0], want)
	}
	if err != nil || output != "Conveyor restored workspace alpha.\n" {
		t.Fatalf("error = %v, output = %q", err, output)
	}
	f.wantSteps("restore", alphaRestore, "restored")
	want := strings.Replace(before, `"events":null`, `"events":["workspace.archived alpha by usr-owner","workspace.restored alpha by usr-owner"]`, 1)
	if got := f.state(); got != want {
		t.Fatalf("state = %s\nwant    %s", got, want)
	}
	if f.settings() != settings {
		t.Fatal("the restore changed the local settings")
	}
}

func TestWorkspaceRestoreSettings(t *testing.T) {
	f := newWorkspaceFixture(t)
	f.restores("alpha", "Alpha  Ops")
	const message = "The workspace was not restored and stays archived. Its settings do not load on this server. The person who runs the server has to look at the server log."
	if _, err := f.archive("alpha", "Alpha  Ops\n"); err != nil {
		t.Fatal(err)
	}
	refuse := func(body string) {
		f.answers[alphaRestore] = func(w http.ResponseWriter) {
			w.Header().Set("X-Conveyor-Error-Code", "workspace_settings_not_loaded")
			answerWith(409, body)(w)
		}
	}
	refuse(`{"error":"workspace_settings_not_loaded","message":"` + message + `"}`)
	restore := func() (string, error) { return f.run("workspace", "restore", "alpha") }
	if _, err := restore(); err == nil || !strings.Contains(err.Error(), "stays archived") {
		t.Fatalf("the server's reason is missing: %v", err)
	}
	f.refused("settings that do not load", message, []string{alphaRestore}, restore)
	if output, err := f.run("workspace", "archived"); err != nil || !strings.Contains(output, "\nalpha\tAlpha  Ops\t") {
		t.Fatalf("the workspace is not in the archived list: error = %v, output = %q", err, output)
	}
	// A message with an escape byte cannot change the terminal, and another
	// 409 keeps the general text.
	refuse(`{"error":"workspace_settings_not_loaded","message":"Stays\u001b[2J archived."}`)
	f.refused("escape byte", `Stays\x1b[2J archived.`, []string{alphaRestore}, restore)
	refuse(`{"error":"workspace_settings_not_loaded","message":" "}`)
	f.refused("blank message", plainRefusalText, []string{alphaRestore}, restore)
	refuse(`{"error":"other_conflict","message":"raw server text"}`)
	f.refused("another conflict", plainRefusalText, []string{alphaRestore}, restore)
	// After the person who runs the server corrects the settings, the same
	// command restores the workspace.
	delete(f.answers, alphaRestore)
	if _, err := restore(); err != nil || f.find("alpha").Archived {
		t.Fatalf("after the correction: error = %v", err)
	}
}

func TestWorkspaceRestoreDefault(t *testing.T) {
	f := newWorkspaceFixture(t)
	f.selections(func(name string, flags []string) {
		_, err := f.run(append(slices.Clone(flags), "workspace", "restore", "alpha")...)
		if len(f.requests) != 1 || f.requests[0].Workspace != "" {
			t.Fatalf("%s: default header present: %+v", name, f.requests)
		}
		if err != nil || f.find("alpha").Archived || !f.find("beta").Archived {
			t.Fatalf("%s: error = %v, state = %s", name, err, f.state())
		}
	})
	// One person with one workspace archives it, finds it and restores it. It
	// is the CLI's own default the whole time.
	f.reset()
	f.workspaces = f.workspaces[:1]
	f.saveLogin(f.URL, "owner-token", "alpha")
	settings := f.settings()
	if _, err := f.archive("alpha", "Alpha  Ops\n"); err != nil {
		t.Fatal(err)
	}
	if output, err := f.run("workspace", "archived"); err != nil || output != archivedListHeader+"alpha\tAlpha  Ops\tOwner (usr-owner)\t"+workspaceTestTime+"\n" {
		t.Fatalf("list: error = %v, output = %q", err, output)
	}
	if output, err := f.run("workspace", "restore", "alpha"); err != nil || output != "Conveyor restored workspace alpha.\n" || f.find("alpha").Archived {
		t.Fatalf("restore: error = %v, output = %q", err, output)
	}
	if output, err := f.run("workspace", "archived"); err != nil || output != emptyArchiveList {
		t.Fatalf("list after the restore: error = %v, output = %q", err, output)
	}
	if f.settings() != settings {
		t.Fatal("the default workspace changed")
	}
	f.control("alpha")
}

func TestWorkspaceReceipt(t *testing.T) {
	f := newWorkspaceFixture(t)
	f.archives("alpha", "Alpha  Ops")
	f.restores("alpha", "Alpha  Ops")
	const receipt = `{"id":"alpha","archived":true,"archived_at":"2026-12-24T09:30:00Z","archived_by":"usr-owner"}`
	archive := func() (string, error) { return f.archive("alpha", "Alpha  Ops\n") }
	restore := func() (string, error) { return f.run("workspace", "restore", "alpha") }
	f.answers[alphaArchive] = answerWith(200, receipt)
	if _, err := archive(); err != nil {
		t.Fatalf("control receipt: %v", err)
	}
	f.answers[alphaRestore] = answerWith(200, `{"id":"alpha","archived":false}`)
	if _, err := restore(); err != nil {
		t.Fatalf("control restore receipt: %v", err)
	}
	shared := map[string]func(http.ResponseWriter){
		"empty body": answerWith(200, ""), "empty object": answerWith(200, "{}"), "null": answerWith(200, "null"), "text": answerWith(200, "ok"),
		"no content": answerWith(204, ""), "server error": answerWith(500, "internal server error\n"), "gateway error": answerWith(504, "late"),
		"redirect without a target": answerWith(302, ""), "lost connection": lostAnswer,
	}
	both := func(label string, answers map[string]func(http.ResponseWriter), steps []string, run func() (string, error)) {
		for _, group := range []map[string]func(http.ResponseWriter){shared, answers} {
			for name, answer := range group {
				f.answers[label] = answer
				if _, err := run(); err == nil {
					t.Fatalf("incomplete receipt reports success: %s %s", label, name)
				}
				f.refused(label+" "+name, uncertainText, steps, run)
			}
		}
	}
	both(alphaArchive, map[string]func(http.ResponseWriter){
		"other status":     answerWith(202, receipt),
		"other ID":         answerWith(200, strings.Replace(receipt, `"alpha"`, `"beta"`, 1)),
		"no archived":      answerWith(200, strings.Replace(receipt, `"archived":true,`, "", 1)),
		"archived null":    answerWith(200, strings.Replace(receipt, `:true`, ":null", 1)),
		"archived false":   answerWith(200, strings.Replace(receipt, `:true`, ":false", 1)),
		"no archived_at":   answerWith(200, strings.Replace(receipt, `"archived_at":"2026-12-24T09:30:00Z",`, "", 1)),
		"time not in UTC":  answerWith(200, strings.Replace(receipt, "09:30:00Z", "11:30:00+02:00", 1)),
		"bad time":         answerWith(200, strings.Replace(receipt, "2026-12-24T09:30:00Z", "now", 1)),
		"no archived_by":   answerWith(200, strings.Replace(receipt, `,"archived_by":"usr-owner"`, "", 1)),
		"cut JSON":         answerWith(200, receipt[:len(receipt)-1]),
		"cut connection":   brokenAnswer(receipt),
		"second document":  answerWith(200, receipt+receipt),
		"archived as text": answerWith(200, strings.Replace(receipt, `:true`, `:"true"`, 1)),
	}, archiveSteps[:7], archive)
	both(alphaRestore, map[string]func(http.ResponseWriter){
		"other status":   answerWith(201, `{"id":"alpha","archived":false}`),
		"other ID":       answerWith(200, `{"id":"beta","archived":false}`),
		"no ID":          answerWith(200, `{"archived":false}`),
		"no archived":    answerWith(200, `{"id":"alpha"}`),
		"archived null":  answerWith(200, `{"id":"alpha","archived":null}`),
		"archived true":  answerWith(200, `{"id":"alpha","archived":true}`),
		"cut JSON":       answerWith(200, `{"id":"alpha","archived":false`),
		"cut connection": brokenAnswer(`{"id":"alpha","archived":false}`),
	}, []string{alphaRestore}, restore)
}

// workspaceRoutes are the five requests of these commands, each with the
// command that sends it, the steps up to it and the text of an unusable answer.
func (f *workspaceFixture) workspaceRoutes() []workspaceTestRoute {
	archive := func() (string, error) { return f.archive("alpha", "Alpha  Ops\n") }
	return []workspaceTestRoute{
		{alphaPreview, "", "alpha", archiveSteps[:1], badPreviewText, archive},
		{alphaRecord, "", "alpha", archiveSteps[:2], badPreviewText, archive},
		{alphaArchive, `{"name":"Alpha  Ops"}`, "alpha", archiveSteps[:7], uncertainText, archive},
		{firstPage, "", "", []string{firstPage}, badListText, func() (string, error) { return f.run("workspace", "archived") }},
		{alphaRestore, "", "", []string{alphaRestore}, uncertainText, func() (string, error) { return f.run("workspace", "restore", "alpha") }},
	}
}

type workspaceTestRoute struct {
	label, body, workspace string
	steps                  []string
	text                   string
	run                    func() (string, error)
}

func (r workspaceTestRoute) parts() (method, path string, payload []byte) {
	method, path, _ = strings.Cut(r.label, " ")
	if r.body != "" {
		payload = []byte(r.body)
	}
	return method, path, payload
}

func TestWorkspaceRedirect(t *testing.T) {
	f := newWorkspaceFixture(t)
	f.restores("alpha", "Alpha  Ops")
	second := newWorkspaceServer(t)
	// prepare makes each route succeed on the second server: its alpha is
	// archived for the list and the restore, and live for the other three.
	prepare := func(route workspaceTestRoute) {
		second.reset()
		if route.workspace == "" {
			item := second.find("alpha")
			item.Archived, item.ArchivedAt, item.ArchivedBy, item.ArchivedByName = true, workspaceTestTime, "usr-owner", "Owner"
		}
	}
	for _, route := range f.workspaceRoutes() {
		method, path, payload := route.parts()
		for _, status := range []int{301, 302, 303, 307, 308} {
			name := fmt.Sprintf("%d on %s", status, route.label)
			f.reset()
			f.answers[route.label] = func(w http.ResponseWriter) {
				w.Header().Set("Location", second.URL+path)
				w.WriteHeader(status)
			}
			// The second server records a direct request and serves it.
			prepare(route)
			direct := newClient().inWorkspace(route.workspace)
			direct.base = second.URL
			if _, _, err := direct.workspaceReply(method, path, payload, "failed"); err != nil || len(second.requests) != 1 || second.requests[0].Label != route.label {
				t.Fatalf("%s: direct request: error = %v, requests = %+v", name, err, second.requests)
			}
			// The Location is good: the shared client follows it to there.
			if status >= 307 {
				prepare(route)
				resp, err := newClient().inWorkspace(route.workspace).send(method, path, payload, nil)
				if err != nil || resp.StatusCode != http.StatusOK || len(second.requests) != 1 || second.requests[0].Body != route.body {
					t.Fatalf("%s: followed request: error = %v, requests = %+v", name, err, second.requests)
				}
				resp.Body.Close()
			}
			prepare(route)
			before := second.state()
			output, err := route.run()
			if len(second.requests) != 0 {
				t.Fatalf("%s: a second request left: %+v, output = %q, error = %v", name, second.requests, output, err)
			}
			f.refused(name, route.text, route.steps, route.run)
			if len(second.requests) != 0 || second.state() != before {
				t.Fatalf("%s: requests = %+v, state = %s", name, second.requests, second.state())
			}
		}
	}
	// The same server can also name another workspace of the same person.
	for _, status := range []int{307, 308} {
		f.reset()
		for _, id := range []string{"alpha", "beta"} {
			item := f.find(id)
			item.Archived, item.ArchivedAt, item.ArchivedBy, item.ArchivedByName = true, workspaceTestTime, "usr-owner", "Owner"
		}
		f.answers[alphaRestore] = func(w http.ResponseWriter) {
			w.Header().Set("Location", "/v1/archived-workspaces/beta/restore")
			w.WriteHeader(status)
		}
		f.refused("restore of another workspace", uncertainText, []string{alphaRestore}, func() (string, error) { return f.run("workspace", "restore", "alpha") })
		if !f.find("beta").Archived {
			t.Fatal("the redirect restored beta")
		}
		if _, err := f.run("workspace", "restore", "beta"); err != nil || f.find("beta").Archived {
			t.Fatalf("direct restore of beta: error = %v", err)
		}
	}
}

// Apart from redirects, these commands send exactly what the shared client
// sends, down to the headers that Go adds.
func TestWorkspaceRequestMatchesClient(t *testing.T) {
	f := newWorkspaceFixture(t)
	var seen []string
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		headers, _ := json.Marshal(r.Header) // sorted by name
		seen = append(seen, fmt.Sprintf("%s %s %s host=%s length=%d encoding=%v headers=%s body=%q", r.Method, r.RequestURI, r.Proto, r.Host, r.ContentLength, r.TransferEncoding, headers, body))
	}))
	defer server.Close()
	f.saveLogin(server.URL, "owner-token", "beta")
	t.Setenv("CONVEYOR_ADDR", server.URL)
	for _, route := range f.workspaceRoutes() {
		method, path, payload := route.parts()
		c := newClient().inWorkspace(route.workspace)
		seen = nil
		if _, _, err := c.workspaceReply(method, path, payload, "failed"); err != nil {
			t.Fatal(err)
		}
		resp, err := c.send(method, path, payload, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if len(seen) != 2 || seen[0] != seen[1] {
			t.Fatalf("%s: requests differ:\n%s", route.label, strings.Join(seen, "\n"))
		}
		if !strings.HasPrefix(seen[0], route.label+" HTTP/1.1 ") || !strings.Contains(seen[0], `"Authorization":["Bearer owner-token"]`) || strings.Contains(seen[0], `"X-Workspace-Id":["alpha"]`) != (route.workspace == "alpha") {
			t.Fatalf("%s: request = %s", route.label, seen[0])
		}
	}
}

func TestWorkspaceRefusal(t *testing.T) {
	f := newWorkspaceFixture(t)
	f.archives("alpha", "Alpha  Ops")
	f.restores("alpha", "Alpha  Ops")
	restore := func(id string) func() (string, error) {
		return func() (string, error) { return f.run("workspace", "restore", id) }
	}
	archive := func(id string) func() (string, error) {
		return func() (string, error) { return f.archive(id, "Foreign\n") }
	}
	list := func() (string, error) { return f.run("workspace", "archived") }
	// A missing workspace, one that another person operates, and one in the
	// wrong state read the same, so an answer never tells which one exists.
	for _, id := range []string{"missing", "foreign", "foreign-old"} {
		if _, err := archive(id)(); err == nil || err.Error() != hiddenWorkspaceText {
			t.Fatalf("hidden response differs for %s: %v", id, err)
		}
		f.refused("archive "+id, hiddenWorkspaceText, []string{"GET /v1/workspaces/" + id + "/archive-preview"}, archive(id))
	}
	for _, id := range []string{"missing", "foreign", "foreign-old", "alpha"} {
		f.refused("restore "+id, hiddenWorkspaceText, []string{"POST /v1/archived-workspaces/" + id + "/restore"}, restore(id))
	}
	// Another person archives it between the prompt and the request.
	f.answers[alphaArchive] = answerWith(404, hiddenWorkspaceBody)
	typed := func() (string, error) { return f.archive("alpha", "Alpha  Ops\n") }
	f.refused("archived in between", hiddenWorkspaceText, archiveSteps[:7], typed)
	requests := []struct {
		label string
		steps []string
		run   func() (string, error)
	}{
		{alphaPreview, archiveSteps[:1], typed}, {alphaRecord, archiveSteps[:2], typed}, {alphaArchive, archiveSteps[:7], typed},
		{firstPage, []string{firstPage}, list}, {alphaRestore, []string{alphaRestore}, restore("alpha")},
	}
	for name, tc := range map[string]struct {
		status     int
		body, text string
	}{
		"another typed step": {409, `{"error":"some_code","message":"M.","unchanged":"U.","next_step":{"actor":"this_agent","text":"Do it.","command":"conveyor do it"}}`, "M. U. Next: You: Do it. (conveyor do it)"},
		"plain 403":          {403, "raw-server-text", plainRefusalText},
		"plain 404":          {404, "404 page not found\n", plainRefusalText},
		"untyped 400":        {400, `{"error":"workspace_conflict","message":"raw-server-text"}`, plainRefusalText},
		"too many requests":  {429, "", plainRefusalText},
	} {
		for _, request := range requests {
			f.answers = map[string]func(http.ResponseWriter){request.label: answerWith(tc.status, tc.body)}
			f.refused(name+" on "+request.label, tc.text, request.steps, request.run)
		}
	}
}

func TestWorkspaceSignIn(t *testing.T) {
	f := newWorkspaceFixture(t)
	f.archives("alpha", "Alpha  Ops")
	f.restores("alpha", "Alpha  Ops")
	commands := map[string]func() (string, error){
		alphaPreview: func() (string, error) { return f.archive("alpha", "Alpha  Ops\n") },
		firstPage:    func() (string, error) { return f.run("workspace", "archived") },
		alphaRestore: func() (string, error) { return f.run("workspace", "restore", "alpha") },
	}
	check := func(name, text string, reaches bool) {
		t.Helper()
		for label, run := range commands {
			var steps []string
			if reaches {
				steps = []string{label}
				f.answers[label] = answerWith(401, "raw-body secret-token stale-token")
				if _, err := run(); err == nil || !strings.Contains(err.Error(), "; a stored credential exists for "+f.URL) {
					t.Fatalf("%s on %s: missing source: %v", name, label, err)
				}
			}
			f.refused(name+" on "+label, text, steps, run)
		}
	}
	f.saveLogin(f.URL, "stale-token", "alpha")
	check("stored token", "Conveyor rejected your sign-in. token from stored file; a stored credential exists for "+f.URL+". Run conveyor auth login.", true)
	t.Setenv("CONVEYOR_API_TOKEN", "secret-token")
	check("environment token", "Conveyor rejected your sign-in. token from environment CONVEYOR_API_TOKEN; a stored credential exists for "+f.URL+". Run conveyor auth login.", true)
	t.Setenv("CONVEYOR_API_TOKEN", "")
	// The diagnostic already names the sign-in command, so it appears once.
	unsigned := (&client{base: "http://unsigned"}).workspaceRequestError(&apiStatusError{Status: 401, message: "raw-body"}, "failed")
	if want := "Conveyor rejected your sign-in. no credential is configured for http://unsigned; run `conveyor auth login`"; unsigned.Error() != want {
		t.Fatalf("diagnostic = %q, want %q", unsigned, want)
	}
	f.saveLogin(f.URL, "", "alpha")
	check("missing token", "Sign in first. Run conveyor auth login.", false)
	const settingsText = "Conveyor cannot read your settings. Check the server address and your local settings."
	t.Setenv("CONVEYOR_ADDR", "ftp://user:secret-token@nowhere")
	check("bad server address", settingsText, false)
	t.Setenv("CONVEYOR_ADDR", f.URL)
	if err := os.WriteFile(filepath.Join(f.root, "conveyor", "credentials.json"), []byte(`{"servers": secret-token`), 0o600); err != nil {
		t.Fatal(err)
	}
	check("broken settings file", settingsText, false)
}

// The installed program prints a refusal on standard error and exits with 1.
func TestWorkspaceExit(t *testing.T) {
	f := newWorkspaceFixture(t)
	program := func(args ...string) (stdout, stderr string, status int) {
		t.Helper()
		home := t.TempDir()
		command := exec.Command(os.Args[0], "-test.run=^TestInitProcessHelper$")
		command.Dir = home
		command.Env = append(os.Environ(), initProcessHelperEnv+"=1", initProcessHelperArgsEnv+"="+strings.Join(args, "\x1f"), "HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, ".config"), "CONVEYOR_API_TOKEN=owner-token")
		var out, diagnostics bytes.Buffer
		command.Stdout, command.Stderr = &out, &diagnostics
		err := command.Run()
		var exit *exec.ExitError
		if err != nil && !errors.As(err, &exit) {
			t.Fatal(err)
		}
		return out.String(), diagnostics.String(), command.ProcessState.ExitCode()
	}
	if _, err := f.archive("alpha", "Alpha  Ops\n"); err != nil {
		t.Fatal(err)
	}
	if stdout, stderr, status := program("workspace", "restore", "alpha"); status != 0 || !strings.HasPrefix(stdout, "Conveyor restored workspace alpha.\n") || stderr != "" || f.find("alpha").Archived {
		t.Fatalf("restore: status = %d, stdout = %q, stderr = %q", status, stdout, stderr)
	}
	before := f.state()
	for _, tc := range []struct {
		text string
		args []string
	}{
		{hiddenWorkspaceText, []string{"workspace", "restore", "alpha"}},
		{noTerminalText, []string{"workspace", "archive", "alpha"}},
		{badArgumentsText, []string{"workspace", "restore"}},
		{`unknown command "delete" for "conveyor workspace"`, []string{"workspace", "delete", "alpha"}},
	} {
		if stdout, stderr, status := program(tc.args...); status != 1 || stderr != "error: "+tc.text+"\n" || strings.Contains(stdout, "Conveyor restored") || f.state() != before {
			t.Fatalf("%q: status = %d, stdout = %q, stderr = %q", tc.args, status, stdout, stderr)
		}
	}
}

func TestWorkspaceCommands(t *testing.T) {
	f := newWorkspaceFixture(t)
	// The recorder sees the working commands, so an empty trace of a refusal
	// below means that it sent nothing.
	f.archives("alpha", "Alpha  Ops")
	f.restores("alpha", "Alpha  Ops")
	const note = "These commands use no default workspace and ignore --workspace."
	for path, text := range map[string]string{
		"workspace":          "Archive, list or restore workspaces, or set a decision mode.",
		"workspace archive":  "Check unfinished tasks and live claims. Type the exact workspace name in a terminal to archive it.",
		"workspace archived": "List the archived workspaces you operate.",
		"workspace restore":  "Restore an archived workspace.",
	} {
		output, err := f.run(append(strings.Fields(path), "--help")...)
		if err != nil || !strings.HasPrefix(output, text+"\n\n"+note+"\n\nUsage:\n") || !strings.Contains(output, "Global Flags:\n      --server string ") {
			t.Fatalf("%s --help: error = %v, output = %q", path, err, output)
		}
		command, _, err := newRootCmd().Find(strings.Fields(path))
		if err != nil || command.CommandPath() != "conveyor "+path || command.Short != text {
			t.Fatalf("%s: found %q with %q, error = %v", path, command.CommandPath(), command.Short, err)
		}
		// Nothing skips the typed name, so these commands have no own flag.
		if command.LocalNonPersistentFlags().HasFlags() {
			t.Fatalf("%s has its own flags: %s", path, command.LocalNonPersistentFlags().FlagUsages())
		}
	}
	if output, err := f.run("workspace"); err != nil || !strings.Contains(output, "  archive ") || !strings.Contains(output, "  archived ") || !strings.Contains(output, "  restore ") {
		t.Fatalf("workspace: error = %v, output = %q", err, output)
	}
	refuse := func(text string, args ...string) {
		t.Helper()
		f.refused(strings.Join(args, " "), text, nil, func() (string, error) { return f.run(args...) })
	}
	for _, name := range []string{"delete", "remove", "purge", "list"} {
		if command, _, err := newRootCmd().Find([]string{"workspace", name}); err == nil && command.Name() == name {
			t.Fatalf("forbidden command resolves: %s", command.CommandPath())
		}
		refuse(fmt.Sprintf("unknown command %q for \"conveyor workspace\"", name), "workspace", name, "alpha")
	}
	for _, flag := range []string{"--yes", "--force", "--name"} {
		refuse("unknown flag: "+flag, "workspace", "archive", "alpha", flag)
	}
	for _, args := range [][]string{{"archive"}, {"archive", "alpha", "beta"}, {"archived", "alpha"}, {"restore"}, {"restore", "alpha", "beta"}} {
		refuse(badArgumentsText, append([]string{"workspace"}, args...)...)
	}
	for _, id := range []string{"", " ", " alpha", "alpha ", "\u00a0alpha", "\t", ".", "..", "a/b", "/", "../beta", "a\nb", "a\x1b", "a\x00", "\u0085x"} {
		refuse(badArgumentsText, "workspace", "archive", id)
		refuse(badArgumentsText, "workspace", "restore", id)
	}
}
