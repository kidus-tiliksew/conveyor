package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"unicode"

	"github.com/spf13/cobra"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

const (
	decisionScopeArgumentText  = "Check the command and its arguments. Run conveyor decision set-scope --help."
	decisionScopeClaimText     = "Conveyor changed nothing. An agent that holds a work order cannot change what a decision governs. Ask a person to change it."
	decisionScopeFileText      = "Conveyor changed nothing. The file must hold one JSON object with only a requirement_ids list and a governs list."
	decisionScopeReadFileText  = "Conveyor changed nothing. Conveyor cannot read the file. Check the path and try again."
	decisionScopeUncertainText = "Conveyor cannot confirm the change. Check the decision's current links before you run the command again, because someone else can have changed them since."

	// decisionScopeFileLimit matches the server's limit for the request body.
	decisionScopeFileLimit = 1 << 20
	// decisionScopeRefusalLimit bounds the server text that the command repeats.
	decisionScopeRefusalLimit = 512
)

const decisionScopeLong = `Replace the requirements and code paths that a decision in effect governs.
Conveyor gives a decision to each task that serves one of its requirements or
changes one of its code paths.

The file holds the whole new set, and it replaces the old set:

  {"requirement_ids": ["req-example"],
   "governs": [{"repository": "app", "paths": ["src/**"]}]}

Send both lists. An empty list clears that kind of link. The decision must keep
at least one requirement or code path. Each requirement must be confirmed in
this workspace, and each repository must belong to it.

The decision keeps its text, status, owner, and history. Conveyor records who
changed the links, with the old links and the new links.

Only a person who can confirm decisions can change the links. The command
sends nothing when CONVEYOR_WORK_ORDER_ID, CONVEYOR_SESSION_ID or
CONVEYOR_CLIENT_TOKEN is set, and the server refuses a request that carries a
work order's client token.

A repeat records nothing only while the decision still holds the same links.
When the command cannot confirm the change, check the decision's current links
first. Someone else can have changed them since, and a repeat would replace
their change.`

// decisionScopeFile is the link set as the file and the request state it. The
// pointers tell a missing or null list from an empty one.
type decisionScopeFile struct {
	RequirementIDs *[]string                `json:"requirement_ids"`
	Governs        *[]decisionScopeLinkRepo `json:"governs"`
}

type decisionScopeLinkRepo struct {
	Repository string   `json:"repository"`
	Paths      []string `json:"paths"`
}

func decisionCmd() *cobra.Command {
	command := &cobra.Command{Use: "decision", Short: "Change a decision in effect"}
	command.AddCommand(decisionSetScopeCmd(newClient))
	return command
}

func decisionSetScopeCmd(connect func() *client) *cobra.Command {
	var file string
	var asJSON bool
	command := &cobra.Command{
		Use:          "set-scope <decision-id> --file <json-file>",
		Short:        "Replace the requirements and code paths that a decision governs",
		Long:         decisionScopeLong,
		SilenceUsage: true,
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) != 1 || args[0] == "" || strings.TrimSpace(args[0]) != args[0] || strings.ContainsFunc(args[0], unicode.IsControl) {
				return errors.New(decisionScopeArgumentText)
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if file == "" {
				return errors.New(decisionScopeArgumentText)
			}
			// The server decides who can change the links. This stops an agent
			// that runs the command with its person's credential before any
			// request leaves.
			for _, name := range []string{"CONVEYOR_WORK_ORDER_ID", "CONVEYOR_SESSION_ID", "CONVEYOR_CLIENT_TOKEN"} {
				if os.Getenv(name) != "" {
					return errors.New(decisionScopeClaimText)
				}
			}
			payload, err := readDecisionScopeFile(file)
			if err != nil {
				return err
			}
			body, err := sendDecisionScope(connect(), args[0], payload)
			if err != nil {
				return err
			}
			var saved core.Decision
			if json.Unmarshal(body, &saved) != nil || saved.ID != args[0] {
				return errors.New(decisionScopeUncertainText)
			}
			if asJSON {
				_, err = fmt.Fprintln(cmd.OutOrStdout(), strings.TrimSpace(string(body)))
				return err
			}
			return printDecisionScope(cmd.OutOrStdout(), saved)
		},
	}
	command.Flags().StringVar(&file, "file", "", "JSON file that holds the whole new link set")
	command.Flags().BoolVar(&asJSON, "json", false, "print the saved decision as JSON")
	return command
}

// readDecisionScopeFile checks the file's shape before any request leaves, so
// a typo costs no round trip. The server checks the links themselves.
func readDecisionScopeFile(path string) ([]byte, error) {
	handle, err := os.Open(path)
	if err != nil {
		return nil, errors.New(decisionScopeReadFileText)
	}
	defer handle.Close()
	raw, err := io.ReadAll(io.LimitReader(handle, decisionScopeFileLimit+1))
	if err != nil {
		return nil, errors.New(decisionScopeReadFileText)
	}
	if len(raw) > decisionScopeFileLimit {
		return nil, errors.New(decisionScopeFileText)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var links decisionScopeFile
	if decoder.Decode(&links) != nil || decoder.Decode(new(any)) != io.EOF || links.RequirementIDs == nil || links.Governs == nil {
		return nil, errors.New(decisionScopeFileText)
	}
	return json.Marshal(links)
}

// sendDecisionScope returns the body of a saved change. A refusal keeps the
// server's plain-text reason. A lost answer or a server failure leaves the outcome
// unknown, and the text says so.
func sendDecisionScope(c *client, id string, payload []byte) ([]byte, error) {
	if c.configErr != nil {
		return nil, errors.New(workspaceSettingsText)
	}
	if c.token == "" {
		return nil, errors.New(workspaceSignInText)
	}
	resp, err := c.sendWithoutRedirect(http.MethodPost, "/v1/decisions/"+url.PathEscape(id)+"/scope", payload)
	if err != nil {
		var status *apiStatusError
		switch {
		case !errors.As(err, &status), status.Status < 400, status.Status >= 500:
			return nil, errors.New(decisionScopeUncertainText)
		case status.Status == http.StatusUnauthorized || status.Code != "" || json.Valid(status.Body):
			// A structured body is not a sentence for a person. The shared
			// reader turns it into one.
			return nil, c.workspaceRequestError(err, decisionScopeUncertainText)
		}
		return nil, decisionScopeRefusal(status.Body)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK {
		return nil, errors.New(decisionScopeUncertainText)
	}
	return body, nil
}

// decisionScopeRefusal repeats one bounded line of the server's reason, with
// control characters shown as escapes.
func decisionScopeRefusal(body []byte) error {
	reason := strings.TrimSpace(string(body))
	if line, _, cut := strings.Cut(reason, "\n"); cut {
		reason = strings.TrimSpace(line)
	}
	if len(reason) > decisionScopeRefusalLimit {
		reason = strings.ToValidUTF8(reason[:decisionScopeRefusalLimit], "") + "…"
	}
	if reason == "" {
		return errors.New(workspaceRefusedText)
	}
	return fmt.Errorf("Conveyor changed nothing. %s", printableName(reason)) //nolint:staticcheck // a full sentence for a person
}

func printDecisionScope(out io.Writer, decision core.Decision) error {
	var text strings.Builder
	fmt.Fprintf(&text, "Decision %s now governs:\n", terminalToken(decision.ID))
	requirements := "none"
	if len(decision.RequirementIDs) > 0 {
		quoted := make([]string, 0, len(decision.RequirementIDs))
		for _, id := range decision.RequirementIDs {
			quoted = append(quoted, terminalToken(id))
		}
		requirements = strings.Join(quoted, ", ")
	}
	fmt.Fprintf(&text, "Requirements: %s\n", requirements)
	if len(decision.Governs) == 0 {
		text.WriteString("Code paths: none\n")
	}
	if len(decision.Governs) > 0 {
		text.WriteString("Code paths:\n")
	}
	for _, scope := range decision.Governs {
		paths := make([]string, 0, len(scope.Paths))
		for _, path := range scope.Paths {
			paths = append(paths, printableName(path))
		}
		fmt.Fprintf(&text, "  %s: %s\n", terminalToken(scope.Repository), strings.Join(paths, ", "))
	}
	_, err := io.WriteString(out, text.String())
	return err
}
