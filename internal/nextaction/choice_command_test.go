package nextaction

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// choiceCommands02f0 is the expected table of testdata/choice_commands.json.
// The recovery refusal and the task status read the same file in their own
// packages, so each is compared with written-out commands and not only with
// the mapping that both of them call.
type choiceCommands02f0 struct {
	Task         string                `json:"task"`
	Order        string                `json:"order"`
	Statements   []choiceStatement02f0 `json:"statements"`
	UnusualPaths []choiceStatement02f0 `json:"unusual_paths"`
}

type choiceStatement02f0 struct {
	Name         string `json:"name"`
	Kind         string `json:"kind"`
	Gate         string `json:"gate"`
	CurrentOrder string `json:"current_order"`
	Choices      []struct {
		ID        string `json:"id"`
		Method    string `json:"method"`
		Route     string `json:"route"`
		Path      string `json:"path"`
		Direction string `json:"direction"`
		Command   string `json:"command"`
	} `json:"choices"`
}

func readChoiceCommands02f0(t *testing.T) choiceCommands02f0 {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "choice_commands.json"))
	if err != nil {
		t.Fatal(err)
	}
	var table choiceCommands02f0
	if err := json.Unmarshal(raw, &table); err != nil {
		t.Fatal(err)
	}
	if len(table.Statements) == 0 || len(table.UnusualPaths) == 0 {
		t.Fatal("the expected table is empty")
	}
	return table
}

// choiceKey02f0 names one choice that the catalogue can offer. suggested
// separates an answer that carries a direction from one that does not.
type choiceKey02f0 struct {
	kind, gate, id, method, route string
	suggested                     bool
}

// offeredKeys02f0 walks every catalogue entry and the two builders that adapt
// an agent question, so a choice added to either appears here by itself.
func offeredKeys02f0() map[choiceKey02f0]bool {
	gates := map[string]bool{}
	for _, gate := range GateKinds() {
		gates[string(gate)] = true
	}
	offered := map[choiceKey02f0]bool{}
	add := func(kind string, specs []ChoiceSpec) {
		gate := ""
		if gates[kind] {
			gate = kind
		}
		for _, spec := range specs {
			offered[choiceKey02f0{kind, gate, spec.ID, spec.Method, spec.Path, spec.Direction != ""}] = true
		}
	}
	for key, entry := range catalogueTable {
		kind := key.kind
		if kind == "" {
			// A release entry has no kind of its own and serves the question of
			// a released order.
			kind = KindAgentQuestion
		}
		add(kind, entry.Choices)
	}
	add(KindAgentQuestion, citedProposalChoices([]ProposalRef{
		{Tier: decisionTier, ID: "DEC-3", Supersedes: "DEC-1"},
		{Tier: "requirement", ID: "req/x", Version: 2},
		{Tier: "system_design", ID: "design-x", Version: 3},
	}))
	add(KindAgentQuestion, authorityAnswerChoices(answerChoices(), built{}, nil))
	add(KindAgentQuestion, authorityAnswerChoices(answerChoices(), built{direction: "Continue."}, nil))
	return offered
}

// Every choice that the catalogue can offer has a row in the expected table,
// and every row is a choice that the catalogue can offer. A new choice fails
// here until its row states its command, or states that it has none.
func TestChoiceCatalogue02f0(t *testing.T) {
	table := readChoiceCommands02f0(t)
	offered := offeredKeys02f0()
	listed := map[choiceKey02f0]bool{}
	for _, statement := range table.Statements {
		for _, choice := range statement.Choices {
			listed[choiceKey02f0{statement.Kind, statement.Gate, choice.ID, choice.Method, choice.Route, choice.Direction != ""}] = true
			if want := replaceTask(replaceOrder(choice.Route, table.Order), table.Task); choice.Path != want && !strings.Contains(choice.Route, "{dependency_id}") {
				t.Errorf("%s: %s path = %q, want its route with the IDs in place %q", statement.Name, choice.ID, choice.Path, want)
			}
		}
	}
	for key := range offered {
		if !listed[key] {
			t.Errorf("the catalogue offers a choice that the expected table does not list: %+v", key)
		}
	}
	for key := range listed {
		if !offered[key] {
			t.Errorf("the expected table lists a choice that the catalogue does not offer: %+v", key)
		}
	}
	for _, statement := range slices.Concat(table.Statements, table.UnusualPaths) {
		for _, choice := range statement.Choices {
			got, ok := OfferedCommand(table.Task, statement.Gate, statement.CurrentOrder, Choice{ID: choice.ID, Method: choice.Method, Path: choice.Path, Direction: choice.Direction})
			if got != choice.Command || ok != (choice.Command != "") {
				t.Errorf("%s: %s command = (%q, %t), want %q", statement.Name, choice.ID, got, ok, choice.Command)
			}
		}
	}
}

// A person pastes the printed command into a shell. Each suggested answer must
// reach the command as one word with the same bytes, or the shell would run
// part of the answer. The shell runs only printf here, never a printed command.
func TestChoiceQuote02f0(t *testing.T) {
	const prefix = "conveyor order recover order-1 --direction "
	for _, tc := range []struct{ name, value, word string }{
		{"plain word", "continue", "continue"},
		{"sentence", "Continue under DEC-1 by DEC-2.", "'Continue under DEC-1 by DEC-2.'"},
		{"single quote", "it's", `'it'\''s'`},
		{"only a single quote", "'", `''\'''`},
		{"double quote", `say "go"`, `'say "go"'`},
		{"dollar sign", "$HOME ${HOME} $(id)", "'$HOME ${HOME} $(id)'"},
		{"backtick", "`id`", "'`id`'"},
		{"backslash", `a\b\`, `'a\b\'`},
		{"semicolon", "a; id", "'a; id'"},
		{"line break", "a\nid\n", "'a\nid\n'"},
		{"leading dash", "--json", "--json"},
		{"leading dash and space", "-x id", "'-x id'"},
		{"blank", " \t ", "' \t '"},
		{"every character together", "-'\"$(id)`id`\\;\n", `'-'\''"$(id)` + "`id`" + `\;` + "\n'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			command, ok := OfferedCommand("task-1", "", "", Choice{ID: "answer", Path: "/v1/work-orders/order-1/recover", Direction: tc.value})
			if !ok || command != prefix+tc.word {
				// Wrong text stops here, because the shell would run part of it.
				t.Fatalf("quoted bytes differ: command = %q, want %q", command, prefix+tc.word)
			}
			requireOneShellWord02f0(t, strings.TrimPrefix(command, prefix), tc.value)
		})
	}
	t.Run("empty", func(t *testing.T) {
		// No suggestion leaves the placeholder, which is one word as well. The
		// quoted form of empty text is still a word and never disappears.
		command, ok := OfferedCommand("task-1", "", "", Choice{ID: "answer", Path: "/v1/work-orders/order-1/recover"})
		if !ok || command != prefix+`"<answer>"` {
			t.Fatalf("command without a suggestion = %q", command)
		}
		requireOneShellWord02f0(t, strings.TrimPrefix(command, prefix), "<answer>")
		if quoteWord("") != "''" {
			t.Fatalf("quoted empty text = %q", quoteWord(""))
		}
		requireOneShellWord02f0(t, quoteWord(""), "")
	})
}

// requireOneShellWord02f0 has a real shell print its arguments, each between
// brackets. The last argument is fixed, so a word that vanishes, splits, or
// runs changes the output.
func requireOneShellWord02f0(t *testing.T, word, want string) {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "sh", "-c", "printf '[%s]' "+word+" end").CombinedOutput()
	if err != nil {
		t.Fatalf("sh: %v: %s", err, out)
	}
	if string(out) != "["+want+"][end]" {
		t.Fatalf("the shell passed %q, want the one word %q", out, want)
	}
}
