package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/playbookcheck"
	"github.com/spf13/pflag"
)

type statusStatement02f0 struct {
	Name         string `json:"name"`
	Kind         string `json:"kind"`
	Gate         string `json:"gate"`
	CurrentOrder string `json:"current_order"`
	Choices      []struct {
		ID        string `json:"id"`
		Method    string `json:"method"`
		Path      string `json:"path"`
		Direction string `json:"direction"`
		Command   string `json:"command"`
	} `json:"choices"`
}

type statusTable02f0 struct {
	Task         string                `json:"task"`
	Order        string                `json:"order"`
	Statements   []statusStatement02f0 `json:"statements"`
	UnusualPaths []statusStatement02f0 `json:"unusual_paths"`
}

func readStatusTable02f0(t *testing.T) statusTable02f0 {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "internal", "nextaction", "testdata", "choice_commands.json"))
	if err != nil {
		t.Fatal(err)
	}
	var table statusTable02f0
	if err := json.Unmarshal(raw, &table); err != nil {
		t.Fatal(err)
	}
	if len(table.Statements) == 0 || len(table.UnusualPaths) == 0 {
		t.Fatal("the expected table is empty")
	}
	return table
}

// The status prints, for each statement of the shared table, exactly the
// commands that the table states. The recovery refusal is held to the same
// table in internal/httpapi, so the two outputs cannot differ.
func TestStatusChoiceParity02f0(t *testing.T) {
	table := readStatusTable02f0(t)
	for _, statement := range slices.Concat(table.Statements, table.UnusualPaths) {
		t.Run(statement.Name, func(t *testing.T) {
			action := nextActionView{Label: "L", Summary: "S", Actor: "operator", Kind: statement.Kind, Details: nextActionDetails{GateKind: statement.Gate}}
			after := "deadline:      none\n"
			if statement.CurrentOrder != "" {
				action.CurrentOrder = &nextActionOrder{ID: statement.CurrentOrder, Stage: "implement", State: "queued"}
				after += "current order: " + statement.CurrentOrder + " (implement, queued)\n"
			}
			block := ""
			for i, choice := range statement.Choices {
				if i == 0 {
					block = "choices:\n"
				}
				action.Choices = append(action.Choices, nextActionChoice{ID: choice.ID, Label: "Label " + choice.ID, Effect: "Effect.", Method: choice.Method, Path: choice.Path, Allowed: true, Direction: choice.Direction})
				line := "cli: " + choice.Command
				if choice.Command == "" {
					line = "no CLI command; use the dashboard: " + choice.Method + " " + choice.Path
				}
				block += "  - Label " + choice.ID + ": Effect.\n      " + line + "\n"
			}
			after += "kind:          " + statement.Kind + "\n"
			if statement.Gate != "" {
				after += "gate kind:     " + statement.Gate + "\n"
			}
			var out bytes.Buffer
			if err := writeTaskStatus(&out, table.Task, action); err != nil {
				t.Fatal(err)
			}
			if want := "L\nS\n\nactor:         operator\n" + block + after; out.String() != want {
				t.Fatalf("status\n got:\n%s\nwant:\n%s", out.String(), want)
			}
		})
	}
}

// commandExample02f0 is what one printed command must do once a person fills
// in its placeholders. <resolution> and <disposition> in the expected values
// stand for the alternative that the run uses.
type commandExample02f0 struct {
	leaf      string            // the full command path, by its registered names
	args      []string          // the positional arguments
	flags     map[string]string // each flag that the command sets, by its full name
	shorthand map[string]string // each one-letter flag and the full name it must mean
	reads     []string          // the reads before the act, in order
	method    string
	path      string
	payload   string // the JSON body, with a generated request ID as <generated>
	input     string // what the person types at the confirmation
	prompt    string // the confirmation that must appear
	stop      string // the error that ends the command before its act
}

func commandExamples02f0(table statusTable02f0) map[string]commandExample02f0 {
	task, order := table.Task, table.Order
	onTask, onOrder := "/v1/tasks/"+task, "/v1/work-orders/"+order
	review := func(action, reason, comment string) string {
		return fmt.Sprintf(`{"action":%q,"reason_code":%q,"comment":%q}`, action, reason, comment)
	}
	examples := map[string]commandExample02f0{
		"conveyor task approve " + task: {leaf: "conveyor task approve", args: []string{task},
			method: "POST", path: onTask + "/review", payload: review("approve", "approved", "")},
		"conveyor task redirect " + task + " --reason changes-requested -m <direction>": {leaf: "conveyor task redirect", args: []string{task},
			flags: map[string]string{"reason": "changes-requested", "message": "example direction"}, shorthand: map[string]string{"m": "message"},
			method: "POST", path: onTask + "/review", payload: review("redirect", "changes-requested", "example direction")},
		"conveyor task reject " + task + " --reason <reason>": {leaf: "conveyor task reject", args: []string{task},
			flags:  map[string]string{"reason": "example reason"},
			method: "POST", path: onTask + "/review", payload: review("reject", "example reason", "")},
		"conveyor task adjudicate " + task + ` --finding <id> --resolution <upheld|overruled|wont_fix> --rationale "<rationale>"`: {leaf: "conveyor task adjudicate", args: []string{task},
			flags:  map[string]string{"finding": "F-1-1-1", "resolution": "<resolution>", "rationale": "example rationale"},
			method: "POST", path: onTask + "/adjudicate-findings", payload: `{"adjudications":[{"finding_id":"F-1-1-1","resolution":"<resolution>","rationale":"example rationale"}],"approve_if_cleared":false}`},
		"conveyor task plan-revision approve " + task: {leaf: "conveyor task plan-revision approve", args: []string{task}, reads: []string{onTask},
			method: "POST", path: onTask + "/review", payload: review("redirect", "plan-revision-approved", "")},
		"conveyor task plan-revision decline " + task + " -m <direction>": {leaf: "conveyor task plan-revision decline", args: []string{task}, reads: []string{onTask},
			flags: map[string]string{"direction": "example direction"}, shorthand: map[string]string{"m": "direction"},
			method: "POST", path: onTask + "/review", payload: review("redirect", "plan-revision-declined", "example direction")},
		"conveyor task plan-revision reject " + task: {leaf: "conveyor task plan-revision reject", args: []string{task}, reads: []string{onTask},
			method: "POST", path: onTask + "/review", payload: review("reject", "plan-revision-rejected", "")},
		"conveyor task merge " + task: {leaf: "conveyor task merge", args: []string{task}, reads: []string{onTask + "/activity"},
			input: "yes\n", prompt: "Approve and merge? Type yes to continue: ",
			method: "POST", path: onTask + "/merge", payload: `{}`},
		"conveyor task request-changes " + task + " -f <feedback>": {leaf: "conveyor task request-changes", args: []string{task},
			flags: map[string]string{"feedback": "example feedback"}, shorthand: map[string]string{"f": "feedback"},
			method: "POST", path: onTask + "/request-changes", payload: `{"feedback":"example feedback"}`},
		"conveyor task close " + task: {leaf: "conveyor task close", args: []string{task},
			method: "POST", path: onTask + "/close", payload: `{"reason":""}`},
		// The restart asks at a terminal, and a test has none, so the command
		// must pass its own checks, show the whole preview, and stop there.
		"conveyor task restart " + task + " --reason <reason>": {leaf: "conveyor task restart", args: []string{task},
			flags: map[string]string{"reason": "example reason"}, input: "y\n",
			reads: []string{onTask, onTask + "/activity", "/v1/workspace/config", "https://api.github.com/repos/acme/app/pulls"},
			stop:  "stdin is not a terminal; restart was not sent; pass --yes to confirm"},
		"conveyor task redispatch " + task: {leaf: "conveyor task redispatch", args: []string{task},
			method: "POST", path: onTask + "/redispatch", payload: `{}`},
		"conveyor order redispatch " + order: {leaf: "conveyor order redispatch", args: []string{order}, reads: []string{onOrder},
			method: "POST", path: onTask + "/redispatch", payload: `{"request_id":"<generated>"}`},
		"conveyor order recover " + order: {leaf: "conveyor order recover", args: []string{order},
			method: "POST", path: onOrder + "/recover", payload: `{"request_id":"<generated>"}`},
		"conveyor order recover " + order + ` --direction "<answer>"`: {leaf: "conveyor order recover", args: []string{order},
			flags:  map[string]string{"direction": "example answer"},
			method: "POST", path: onOrder + "/recover", payload: `{"request_id":"<generated>","direction":"example answer"}`},
		"conveyor order recover " + order + ` --disposition <applied|not_applied> --reason "<reason>"`: {leaf: "conveyor order recover", args: []string{order},
			flags: map[string]string{"disposition": "<disposition>", "reason": "example reason"}, reads: []string{onOrder, onTask + "/next-action"},
			method: "POST", path: onOrder + "/recover",
			payload: `{"request_id":"<generated>","verification":{"reason":"example reason","dispositions":[{"context_id":"context-1","run_id":"run-1","operation_ids":["op-1"],"input_digest":"digest-1","disposition":"<disposition>"}]}}`},
		// The refusal names this one when no choice has a command.
		"conveyor task status " + task: {leaf: "conveyor task status", args: []string{task}, reads: []string{onTask + "/next-action"}},
	}
	for _, dependency := range []string{"261011-bbbbbb", "{dependency_id}"} {
		examples["conveyor task unlink "+task+" "+dependency] = commandExample02f0{leaf: "conveyor task unlink", args: []string{task, dependency},
			method: "DELETE", path: onTask + "/dependencies/" + dependency, payload: `{"reason":"","request_id":"<generated>"}`}
	}
	for _, statement := range table.Statements {
		for _, choice := range statement.Choices {
			if choice.Direction == "" {
				continue
			}
			payload, _ := json.Marshal(map[string]string{"request_id": "<generated>", "direction": choice.Direction})
			examples[choice.Command] = commandExample02f0{leaf: "conveyor order recover", args: []string{order},
				flags: map[string]string{"direction": choice.Direction}, method: "POST", path: onOrder + "/recover", payload: string(payload)}
		}
	}
	return examples
}

// Each command that the status prints resolves in the real command tree, and
// it does the act that the choice promises when a person fills in the
// placeholders. A renamed command, flag, or one-letter flag fails here, and
// so does a printed command that leaves out an input the command requires.
func TestChoiceCobra02f0(t *testing.T) {
	table := readStatusTable02f0(t)
	examples := commandExamples02f0(table)
	// The table's command names the example, and the real output is what runs.
	status := "conveyor task status " + table.Task
	listed, printed := []string{status}, map[string]string{status: status}
	for _, statement := range table.Statements {
		action := nextActionView{Details: nextActionDetails{GateKind: statement.Gate}}
		if statement.CurrentOrder != "" {
			action.CurrentOrder = &nextActionOrder{ID: statement.CurrentOrder}
		}
		for _, choice := range statement.Choices {
			if choice.Command == "" || slices.Contains(listed, choice.Command) {
				continue
			}
			command, ok := choiceCommand(table.Task, action, nextActionChoice{ID: choice.ID, Method: choice.Method, Path: choice.Path, Direction: choice.Direction})
			if !ok {
				t.Errorf("%s: %s prints no command, want %s", statement.Name, choice.ID, choice.Command)
				continue
			}
			listed, printed[choice.Command] = append(listed, choice.Command), command
		}
	}
	for command := range examples {
		if !slices.Contains(listed, command) {
			t.Errorf("the example command is not in the table: %s", command)
		}
	}
	for _, name := range listed {
		example, ok := examples[name]
		if !ok {
			t.Errorf("the printed command has no example: %s", name)
			continue
		}
		command := printed[name]
		for alternative, argv := range exampleArguments02f0(t, command) {
			name := command
			if alternative != "" {
				name += " with " + alternative
			}
			t.Run(name, func(t *testing.T) {
				example := example.with(alternative)
				t.Run("resolves", func(t *testing.T) { example.requireResolves(t, argv) })
				t.Run("acts", func(t *testing.T) { example.requireActs(t, table, argv) })
			})
		}
	}
}

// with puts one alternative in place of the marker for it.
func (e commandExample02f0) with(alternative string) commandExample02f0 {
	replace := strings.NewReplacer("<resolution>", alternative, "<disposition>", alternative)
	flags := map[string]string{}
	for name, value := range e.flags {
		flags[name] = replace.Replace(value)
	}
	e.flags, e.payload = flags, replace.Replace(e.payload)
	return e
}

// exampleArguments02f0 splits a printed command into its arguments and puts an
// example value in place of each placeholder. A placeholder that lists
// alternatives gives one argument list for each. Quoted text stays as it is.
func exampleArguments02f0(t *testing.T, command string) map[string][]string {
	t.Helper()
	values := map[string]string{
		"<direction>": "example direction", "<reason>": "example reason", "<feedback>": "example feedback",
		"<answer>": "example answer", "<rationale>": "example rationale", "<id>": "F-1-1-1",
	}
	words := printedWords02f0(t, command)
	if words[0] != "conveyor" {
		t.Fatalf("the printed command does not start with conveyor: %q", command)
	}
	words = words[1:]
	alternatives, at := []string{""}, -1
	for i, word := range words {
		if value, ok := values[word]; ok {
			words[i] = value
		} else if strings.HasPrefix(word, "<") && strings.HasSuffix(word, ">") {
			if at >= 0 || !strings.Contains(word, "|") {
				t.Fatalf("no example value for %s in %q", word, command)
			}
			alternatives, at = strings.Split(strings.Trim(word, "<>"), "|"), i
		}
	}
	lists := map[string][]string{}
	for _, alternative := range alternatives {
		list := slices.Clone(words)
		if at >= 0 {
			list[at] = alternative
		}
		lists[alternative] = list
	}
	return lists
}

// printedWords02f0 splits a printed command on spaces and removes its quotes,
// as a shell does, without running one.
func printedWords02f0(t *testing.T, command string) []string {
	t.Helper()
	var words []string
	var word strings.Builder
	inWord, quote := false, byte(0)
	for i := 0; i < len(command); i++ {
		c := command[i]
		switch {
		case quote != 0 && c == quote:
			quote = 0
		case quote != 0:
			word.WriteByte(c)
		case c == '\'' || c == '"':
			quote, inWord = c, true
		case c == '\\' && i+1 < len(command):
			i++
			word.WriteByte(command[i])
			inWord = true
		case c == ' ':
			if inWord {
				words = append(words, word.String())
			}
			word.Reset()
			inWord = false
		default:
			word.WriteByte(c)
			inWord = true
		}
	}
	if quote != 0 {
		t.Fatalf("a quote stays open in %q", command)
	}
	if inWord {
		words = append(words, word.String())
	}
	return words
}

// requireResolves checks the arguments against a fresh command tree and runs
// nothing.
func (e commandExample02f0) requireResolves(t *testing.T, argv []string) {
	t.Helper()
	if err := playbookcheck.CheckCobra(newRootCmd(), argv); err != nil {
		t.Fatalf("the command tree refuses it: %v", err)
	}
	leaf, rest, err := newRootCmd().Find(argv)
	if err != nil {
		t.Fatalf("find: %v", err)
	}
	if leaf.CommandPath() != e.leaf || !leaf.Runnable() || !strings.HasPrefix("conveyor "+strings.Join(argv, " "), e.leaf+" ") {
		t.Fatalf("resolved %q (runnable %t), want the registered name %q", leaf.CommandPath(), leaf.Runnable(), e.leaf)
	}
	if err := leaf.ParseFlags(rest); err != nil {
		t.Fatalf("flags: %v", err)
	}
	args := leaf.Flags().Args()
	if !slices.Equal(args, e.args) {
		t.Fatalf("arguments = %q, want %q", args, e.args)
	}
	for _, err := range []error{leaf.ValidateArgs(args), leaf.ValidateRequiredFlags(), leaf.ValidateFlagGroups()} {
		if err != nil {
			t.Fatalf("validate: %v", err)
		}
	}
	set := map[string]string{}
	leaf.Flags().Visit(func(flag *pflag.Flag) {
		if !flag.Changed || strings.TrimSpace(flag.Value.String()) == "" {
			t.Errorf("--%s has no value", flag.Name)
		}
		set[flag.Name] = flag.Value.String()
	})
	if len(set) != len(e.flags) || (len(set) > 0 && !reflect.DeepEqual(set, e.flags)) {
		t.Fatalf("flags = %q, want %q", set, e.flags)
	}
	for letter, name := range e.shorthand {
		if flag := leaf.Flags().ShorthandLookup(letter); flag == nil || flag.Name != name || !slices.Contains(argv, "-"+letter) {
			t.Fatalf("-%s means %+v, want --%s", letter, flag, name)
		}
	}
}

type choiceTransport02f0 func(*http.Request) (*http.Response, error)

func (f choiceTransport02f0) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// requireActs runs the arguments on a fresh command tree against a test server
// with a made-up credential. It never reads the machine's own credential file,
// and a request to any other host fails.
func (e commandExample02f0) requireActs(t *testing.T, table statusTable02f0, argv []string) {
	t.Helper()
	isolateLocalAuthTest(t)
	task, order := table.Task, table.Order
	answers := map[string]string{
		"/v1/tasks/" + task:                  `{"id":"` + task + `","title":"Example","repo":"app","branch":"conveyor/task-example","state":"awaiting_human","gate_kind":"plan_revision"}`,
		"/v1/tasks/" + task + "/activity":    `{"task":{"id":"` + task + `","state":"awaiting_human","gate_kind":"merge_approval","reviewed_head_sha":"head-1"},"merge_readiness":{"state":"MERGEABLE","number":7},"work_orders":[]}`,
		"/v1/tasks/" + task + "/next-action": `{"label":"L","actor":"operator","kind":"verification_disposition","summary":"S","choices":[],"current_order":{"id":"` + order + `","stage":"verify","state":"queued"},"details":{"dispositions":[{"context_id":"context-1","run_id":"run-1","operation_ids":["op-1"],"input_digest":"digest-1","subject":"kit:smoke","state":"unknown"}]}}`,
		"/v1/work-orders/" + order:           `{"id":"` + order + `","task_id":"` + task + `","state":"queued","stage":"implement"}`,
		"/v1/workspace/config":               `{"document":{"repos":[{"name":"app","github":"acme/app"}]}}`,
	}
	type act struct{ method, path, payload string }
	var reads []string
	var acts []act
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer example-token" {
			t.Errorf("%s %s does not carry the example credential", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			reads = append(reads, r.URL.Path)
			answer, ok := answers[r.URL.Path]
			if !ok {
				t.Errorf("unexpected read %s", r.URL.Path)
				http.NotFound(w, r)
				return
			}
			_, _ = io.WriteString(w, answer)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		acts = append(acts, act{r.Method, r.URL.Path, string(body)})
		state := "queued"
		if strings.HasSuffix(r.URL.Path, "/merge") {
			state = "merged"
		}
		_, _ = io.WriteString(w, `{"id":"`+task+`","state":"`+state+`","task":{"id":"`+task+`","state":"`+state+`"}}`)
	}))
	defer server.Close()
	previous := http.DefaultClient.Transport
	defer func() { http.DefaultClient.Transport = previous }()
	http.DefaultClient.Transport = choiceTransport02f0(func(r *http.Request) (*http.Response, error) {
		switch "http://" + r.URL.Host {
		case server.URL:
			return http.DefaultTransport.RoundTrip(r)
		case "http://api.github.com":
			reads = append(reads, "https://api.github.com"+r.URL.Path)
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`[]`)), Request: r}, nil
		}
		return nil, fmt.Errorf("the test reaches no host %s", r.URL.Host)
	})
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("CONVEYOR_ADDR", server.URL)
	t.Setenv("CONVEYOR_API_TOKEN", "example-token")
	t.Setenv("CONVEYOR_WORKSPACE", "demo")
	t.Setenv("CONVEYOR_GIT_TOKEN", "example-forge-token")

	root := newRootCmd()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetIn(strings.NewReader(e.input))
	root.SetArgs(argv)
	err := root.Execute()
	if e.stop != "" {
		if err == nil || err.Error() != e.stop {
			t.Fatalf("error = %v, want the command to stop at %q\n%s", err, e.stop, out.String())
		}
	} else if err != nil {
		t.Fatalf("the command refuses the printed input: %v\n%s", err, out.String())
	}
	if !slices.Equal(reads, e.reads) {
		t.Fatalf("reads = %q, want %q", reads, e.reads)
	}
	if !strings.Contains(out.String(), e.prompt) {
		t.Fatalf("the output lacks the confirmation %q:\n%s", e.prompt, out.String())
	}
	if e.method == "" {
		if len(acts) != 0 {
			t.Fatalf("the command sent %+v, want no act", acts)
		}
		return
	}
	if len(acts) != 1 || acts[0].method != e.method || acts[0].path != e.path {
		t.Fatalf("acts = %+v, want one %s %s", acts, e.method, e.path)
	}
	var got, want map[string]any
	if err := json.Unmarshal([]byte(acts[0].payload), &got); err != nil {
		t.Fatalf("payload %q: %v", acts[0].payload, err)
	}
	if err := json.Unmarshal([]byte(e.payload), &want); err != nil {
		t.Fatal(err)
	}
	// The command makes a request ID of its own, so only its presence is fixed.
	if id, ok := got["request_id"].(string); ok && strings.TrimSpace(id) != "" {
		got["request_id"] = "<generated>"
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("payload = %s, want %s", acts[0].payload, e.payload)
	}
}
