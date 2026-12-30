package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

const (
	decisionModeClaimText     = "Conveyor changed nothing. An agent that holds a work order cannot change a decision mode. Ask a person to change it."
	decisionModeReadText      = "Conveyor cannot read the decision mode. Try again."
	decisionModeUncertainText = "Conveyor cannot confirm the change. Run the command again without a mode to check it."

	decisionModeInherit = "inherit"
)

// decisionModeSetting is the answer of a decision mode route.
type decisionModeSetting struct {
	Mode          *core.DecisionMode `json:"mode"`
	EffectiveMode core.DecisionMode  `json:"effective_mode"`
	Source        string             `json:"source"`
}

// decisionModeWord is a mode as the commands spell it, or "" for a value that
// this build does not know.
func decisionModeWord(mode core.DecisionMode) string {
	switch mode {
	case core.DecisionModeAsk, core.DecisionModeAuto:
		return string(mode)
	case core.DecisionModeProductOnly:
		return "product-only"
	}
	return ""
}

func parseDecisionModeWord(word string, inherit bool) (*core.DecisionMode, error) {
	for _, mode := range []core.DecisionMode{core.DecisionModeAsk, core.DecisionModeAuto, core.DecisionModeProductOnly} {
		if word == decisionModeWord(mode) {
			return &mode, nil
		}
	}
	if inherit && word == decisionModeInherit {
		return nil, nil
	}
	choices := "ask, auto or product-only"
	if inherit {
		choices = "ask, auto, product-only or inherit"
	}
	return nil, fmt.Errorf("Conveyor changed nothing. The mode must be %s.", choices) //nolint:staticcheck // a full sentence for a person
}

// decisionModeCmd reads or sets the mode of one level. collection is the route
// segment and the level's name in the plural.
func decisionModeCmd(level, collection string, connect func() *client, asJSON *bool) *cobra.Command {
	inherit := level != "workspace"
	choices := "ask|auto|product-only"
	if inherit {
		choices += "|" + decisionModeInherit
	}
	text := "Show or set the decision mode of a " + level + "."
	long := text + "\n\nWithout a mode, the command shows the mode. A mode states which decisions Conveyor can make without a person. Agents can record choices within the mode, and each choice takes effect when its task merges. The mode also sets which approvals new tasks start with: a Product-only task needs no plan approval and no merge approval, unless the workspace turns one on. Existing tasks keep their approvals. A person who can confirm decisions can change it."
	if inherit {
		long += "\ninherit removes the choice, so the parent's choice applies again."
	} else {
		long += "\n\n" + workspaceTargetNote
	}
	return &cobra.Command{
		Use: "decision-mode <" + level + "-id> [" + choices + "]", Short: text, Long: long,
		SilenceUsage: true,
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) != 1 && len(args) != 2 {
				return fmt.Errorf("Check the command and its arguments. Run conveyor %s decision-mode --help.", level) //nolint:staticcheck // a full sentence for a person
			}
			return workspaceArgs(1)(nil, args[:1])
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			id := args[0]
			method, payload, failed := http.MethodGet, []byte(nil), decisionModeReadText
			var want *core.DecisionMode
			if len(args) == 2 {
				var err error
				if want, err = parseDecisionModeWord(args[1], inherit); err != nil {
					return err
				}
				// The server decides who can change a mode. This stops an agent
				// that runs the command with its person's credential before any
				// request leaves.
				for _, name := range []string{"CONVEYOR_WORK_ORDER_ID", "CONVEYOR_SESSION_ID", "CONVEYOR_CLIENT_TOKEN"} {
					if os.Getenv(name) != "" {
						return errors.New(decisionModeClaimText)
					}
				}
				method, failed = http.MethodPut, decisionModeUncertainText
				if payload, err = json.Marshal(map[string]any{"mode": want}); err != nil {
					return errors.New(failed)
				}
			}
			c := connect()
			if !inherit {
				c = c.inWorkspace(id)
			}
			body, _, err := c.workspaceReply(method, "/v1/"+collection+"/"+url.PathEscape(id)+"/decision-mode", payload, failed)
			if err != nil {
				return err
			}
			setting, ok := readDecisionModeSetting(body)
			if !ok || (len(args) == 2 && !sameDecisionMode(setting.Mode, want)) {
				return errors.New(failed)
			}
			if asJSON != nil && *asJSON {
				_, err = fmt.Fprintln(cmd.OutOrStdout(), strings.TrimSpace(string(body)))
				return err
			}
			return printDecisionMode(cmd.OutOrStdout(), level, id, setting)
		},
	}
}

// readDecisionModeSetting refuses an answer that leaves a field out or holds a
// value this build does not know, so the command never shows a guess.
func readDecisionModeSetting(body []byte) (setting decisionModeSetting, ok bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(body, &fields) != nil || json.Unmarshal(body, &setting) != nil {
		return setting, false
	}
	_, present := fields["mode"]
	known := setting.Mode == nil || decisionModeWord(*setting.Mode) != ""
	return setting, present && known && decisionModeWord(setting.EffectiveMode) != "" &&
		slices.Contains([]string{"task", "crate", "workspace", "default"}, setting.Source)
}

func sameDecisionMode(a, b *core.DecisionMode) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func printDecisionMode(out io.Writer, level, id string, setting decisionModeSetting) error {
	own := "none"
	if setting.Mode != nil {
		own = decisionModeWord(*setting.Mode)
	}
	_, err := fmt.Fprintf(out, "Decision mode of %s %s\nSet here: %s\nIn effect: %s\nSource: %s\n", level, terminalToken(id), own, decisionModeWord(setting.EffectiveMode), setting.Source)
	return err
}
