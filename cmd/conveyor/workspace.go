package main

// conveyor workspace archives a workspace, lists the archived workspaces that
// the person operates, restores one, and shows or sets a workspace's default
// decision mode. The server decides who can act and
// keeps every record. An archived workspace looks missing to every ordinary
// read, so no command here depends on a live or default workspace.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/spf13/cobra"
)

const (
	workspaceTargetNote = "These commands use no default workspace and ignore --workspace."

	workspaceArgumentText  = "Check the command and its arguments. Run conveyor workspace --help."
	workspaceSettingsText  = "Conveyor cannot read your settings. Check the server address and your local settings."
	workspaceSignInText    = "Sign in first. Run conveyor auth login."
	workspaceRefusedText   = "Conveyor refused the request. Check the command and your access to this server."
	workspacePreviewText   = "Conveyor cannot read the counts and workspace name. Conveyor archived nothing. Check the workspace ID and try again."
	workspaceTerminalText  = "Conveyor archived nothing. Run this command in a terminal."
	workspaceInputText     = "Conveyor archived nothing. Run the command again and type the full workspace name."
	workspaceMismatchText  = "The name does not match. Conveyor archived nothing. Check the workspace name and try again."
	workspaceListText      = "Conveyor cannot show the full list. Run conveyor workspace archived again."
	workspaceOutputText    = "Conveyor cannot show the result. Check your terminal."
	workspaceUncertainText = "Conveyor cannot confirm the change. Run conveyor workspace archived to check the result."

	workspaceListLimit = 100
)

func workspaceCmd() *cobra.Command {
	command := workspaceCommand("workspace", "Archive, list or restore workspaces, or set a decision mode.", cobra.NoArgs, func(cmd *cobra.Command, _ []string) error {
		return cmd.Help()
	})
	command.AddCommand(
		workspaceCommand("archive <id>", "Check unfinished tasks and live claims. Type the exact workspace name in a terminal to archive it.", workspaceArgs(1), func(cmd *cobra.Command, args []string) error {
			return runWorkspaceArchive(cmd, newClient(), args[0], restartInputIsTerminal(cmd.InOrStdin()))
		}),
		workspaceCommand("archived", "List the archived workspaces you operate.", workspaceArgs(0), func(cmd *cobra.Command, _ []string) error {
			return runWorkspaceArchived(cmd, newClient())
		}),
		workspaceCommand("restore <id>", "Restore an archived workspace.", workspaceArgs(1), func(cmd *cobra.Command, args []string) error {
			return runWorkspaceRestore(cmd, newClient(), args[0])
		}),
		decisionModeCmd("workspace", "workspaces", newClient, nil),
	)
	return command
}

func workspaceCommand(use, text string, args cobra.PositionalArgs, run func(*cobra.Command, []string) error) *cobra.Command {
	return &cobra.Command{Use: use, Short: text, Long: text + "\n\n" + workspaceTargetNote, Args: args, RunE: run}
}

// workspaceArgs accepts exactly count arguments. An ID becomes one path
// segment, so an ID that a server or proxy could read as another path is
// refused before any request. The server trims an ID, so its answer would not
// match one with space around it.
func workspaceArgs(count int) cobra.PositionalArgs {
	return func(_ *cobra.Command, args []string) error {
		if len(args) != count {
			return errors.New(workspaceArgumentText)
		}
		for _, id := range args {
			if id == "" || strings.TrimSpace(id) != id || id == "." || id == ".." || strings.Contains(id, "/") || strings.ContainsFunc(id, unicode.IsControl) {
				return errors.New(workspaceArgumentText)
			}
		}
		return nil
	}
}

// inWorkspace returns a copy of the client that names only id, or no workspace
// when id is empty. The caller's client keeps its own workspace.
func (c *client) inWorkspace(id string) *client {
	target := *c
	target.workspace = id
	return &target
}

// runWorkspaceArchive shows what an archive stops, asks for the workspace's
// name, and sends one archive request when the answer is the exact name.
func runWorkspaceArchive(cmd *cobra.Command, c *client, id string, terminal bool) error {
	out := cmd.OutOrStdout()
	c = c.inWorkspace(id)
	unfinished, claims, err := c.workspaceArchiveCounts(id)
	if err != nil {
		return err
	}
	name, err := c.workspaceName(id)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintln(out, "This workspace will disappear for everyone. All work in it will stop. Conveyor will delete nothing."); err != nil {
		return errors.New(workspaceOutputText)
	}
	if _, err := fmt.Fprintf(out, "Unfinished tasks: %d\nLive claims: %d\n", unfinished, claims); err != nil {
		return errors.New(workspaceOutputText)
	}
	var answer string
	confirm := func() error {
		if !terminal {
			return errors.New(workspaceTerminalText)
		}
		if _, err := fmt.Fprintf(out, "Type the workspace name exactly: %s\n", printableName(name)); err != nil {
			return errors.New(workspaceOutputText)
		}
		// A name can hold line breaks, so the answer has as many lines.
		var err error
		if answer, err = readWorkspaceAnswer(cmd.InOrStdin(), strings.Count(name, "\n")+1); err != nil {
			return errors.New(workspaceInputText)
		}
		if answer != name {
			return errors.New(workspaceMismatchText)
		}
		return nil
	}
	post := func() error { return c.archiveWorkspace(id, answer) }
	for _, step := range []func() error{confirm, post} {
		if err := step(); err != nil {
			return err
		}
	}
	// The hint names the server, because a later command without --server can
	// resolve another one.
	if _, err := fmt.Fprintf(out, "Conveyor archived workspace %s. Your default workspace stays the same.\n", terminalToken(id)); err != nil {
		return errors.New(workspaceUncertainText)
	}
	if _, err := fmt.Fprintf(out, "To restore this workspace, run conveyor --server %s workspace restore %s.\n", shellWord(c.base), terminalToken(id)); err != nil {
		return errors.New(workspaceUncertainText)
	}
	return nil
}

// readWorkspaceAnswer reads the given number of complete lines and removes
// only the last line ending. An answer that ends without one is refused,
// because the input can have stopped in the middle of the name.
func readWorkspaceAnswer(in io.Reader, lines int) (string, error) {
	reader := bufio.NewReader(in)
	var answer strings.Builder
	for range lines {
		line, err := reader.ReadString('\n')
		if err != nil {
			return "", err
		}
		answer.WriteString(line)
	}
	text := strings.TrimSuffix(strings.TrimSuffix(answer.String(), "\n"), "\r")
	if text == "" {
		return "", errors.New("empty answer")
	}
	return text, nil
}

func (c *client) workspaceArchiveCounts(id string) (unfinished, claims int64, err error) {
	body, _, err := c.workspaceReply(http.MethodGet, "/v1/workspaces/"+url.PathEscape(id)+"/archive-preview", nil, workspacePreviewText)
	if err != nil {
		return 0, 0, err
	}
	// Pointers tell a count of zero from a count that the answer leaves out.
	var preview struct {
		UnfinishedTasks *int64 `json:"unfinished_tasks"`
		LiveClaims      *int64 `json:"live_claims"`
	}
	if json.Unmarshal(body, &preview) != nil || preview.UnfinishedTasks == nil || preview.LiveClaims == nil || *preview.UnfinishedTasks < 0 || *preview.LiveClaims < 0 {
		return 0, 0, errors.New(workspacePreviewText)
	}
	return *preview.UnfinishedTasks, *preview.LiveClaims, nil
}

func (c *client) workspaceName(id string) (string, error) {
	body, _, err := c.workspaceReply(http.MethodGet, "/v1/workspaces/"+url.PathEscape(id), nil, workspacePreviewText)
	if err != nil {
		return "", err
	}
	var record struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if json.Unmarshal(body, &record) != nil || record.ID != id || record.Name == "" {
		return "", errors.New(workspacePreviewText)
	}
	return record.Name, nil
}

// archiveWorkspace sends the name that the person typed. The server compares
// it again, so a rename since the preview archives nothing.
func (c *client) archiveWorkspace(id, name string) error {
	payload, err := json.Marshal(map[string]string{"name": name})
	if err != nil {
		return errors.New(workspaceInputText)
	}
	body, _, err := c.workspaceReply(http.MethodPost, "/v1/workspaces/"+url.PathEscape(id)+"/archive", payload, workspaceUncertainText)
	if err != nil {
		return err
	}
	var receipt struct {
		ID         string    `json:"id"`
		Archived   *bool     `json:"archived"`
		ArchivedAt time.Time `json:"archived_at"`
		ArchivedBy string    `json:"archived_by"`
	}
	if json.Unmarshal(body, &receipt) != nil || receipt.ID != id || receipt.Archived == nil || !*receipt.Archived || receipt.ArchivedBy == "" || receipt.ArchivedAt.IsZero() {
		return errors.New(workspaceUncertainText)
	}
	if _, offset := receipt.ArchivedAt.Zone(); offset != 0 {
		return errors.New(workspaceUncertainText)
	}
	return nil
}

func runWorkspaceRestore(cmd *cobra.Command, c *client, id string) error {
	c = c.inWorkspace("") // the default can be the archived workspace itself
	body, _, err := c.workspaceReply(http.MethodPost, "/v1/archived-workspaces/"+url.PathEscape(id)+"/restore", nil, workspaceUncertainText)
	if err != nil {
		return err
	}
	var receipt struct {
		ID       string `json:"id"`
		Archived *bool  `json:"archived"`
	}
	if json.Unmarshal(body, &receipt) != nil || receipt.ID != id || receipt.Archived == nil || *receipt.Archived {
		return errors.New(workspaceUncertainText)
	}
	if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Conveyor restored workspace %s.\n", terminalToken(id)); err != nil {
		return errors.New(workspaceUncertainText)
	}
	return nil
}

type archivedWorkspaceRow struct {
	ID             string    `json:"id"`
	Name           string    `json:"name"`
	ArchivedAt     time.Time `json:"archived_at"`
	ArchivedBy     string    `json:"archived_by"`
	ArchivedByName *string   `json:"archived_by_name"`
}

func (r archivedWorkspaceRow) valid() bool {
	return r.ID != "" && r.Name != "" && !r.ArchivedAt.IsZero() && r.ArchivedBy != "" && r.ArchivedByName != nil
}

// actor shows the person's name with the stable ID, because two people can
// have the same name. A person without a name shows as the ID.
func (r archivedWorkspaceRow) actor() string {
	if *r.ArchivedByName == "" {
		return terminalToken(r.ArchivedBy)
	}
	return printableName(*r.ArchivedByName) + " (" + terminalToken(r.ArchivedBy) + ")"
}

func runWorkspaceArchived(cmd *cobra.Command, c *client) error {
	c = c.inWorkspace("") // the default can be one of the archived workspaces
	rows, err := c.archivedWorkspaces()
	if err != nil {
		return err
	}
	text := "You have no archived workspaces.\n"
	if len(rows) > 0 {
		text = "Workspace ID\tName\tArchived by\tArchive time (UTC)\n"
		for _, row := range rows {
			text += strings.Join([]string{terminalToken(row.ID), printableName(row.Name), row.actor(), row.ArchivedAt.UTC().Format(time.RFC3339)}, "\t") + "\n"
		}
	}
	if _, err := io.WriteString(cmd.OutOrStdout(), text); err != nil {
		return errors.New(workspaceOutputText)
	}
	return nil
}

// archivedWorkspaces reads every page before anything prints, and fails on any
// sign that a row is missing or doubled. A short list would tell a person that
// a workspace they look for is gone.
func (c *client) archivedWorkspaces() ([]archivedWorkspaceRow, error) {
	incomplete := errors.New(workspaceListText)
	var rows []archivedWorkspaceRow
	seen := map[string]bool{}
	for first := 0; ; {
		offset := len(rows)
		body, header, err := c.workspaceReply(http.MethodGet, fmt.Sprintf("/v1/archived-workspaces?limit=%d&offset=%d", workspaceListLimit, offset), nil, workspaceListText)
		if err != nil {
			return nil, err
		}
		total, totalErr := strconv.Atoi(onlyHeader(header, "X-Conveyor-Total"))
		if totalErr != nil || total < 0 || onlyHeader(header, "X-Conveyor-Limit") != strconv.Itoa(workspaceListLimit) || onlyHeader(header, "X-Conveyor-Offset") != strconv.Itoa(offset) {
			return nil, incomplete
		}
		if offset == 0 {
			first = total
		}
		var page []archivedWorkspaceRow
		if json.Unmarshal(body, &page) != nil || page == nil || total != first || len(page) > workspaceListLimit {
			return nil, incomplete
		}
		for _, row := range page {
			if !row.valid() || seen[row.ID] {
				return nil, incomplete
			}
			seen[row.ID] = true
			rows = append(rows, row)
		}
		if len(rows) == total {
			return rows, nil
		}
		if len(page) == 0 || len(rows) > total {
			return nil, incomplete
		}
	}
}

// onlyHeader returns the value of a header that the answer holds exactly once.
// Any other count reads as no value, because two values can disagree.
func onlyHeader(header http.Header, name string) string {
	values := header.Values(name)
	if len(values) != 1 {
		return ""
	}
	return values[0]
}

// workspaceReply sends one request and returns the whole body of a 200 answer.
// failed is the text for an answer that neither confirms nor refuses the
// request: a lost connection, a server error, or a body that breaks off.
func (c *client) workspaceReply(method, path string, payload []byte, failed string) ([]byte, http.Header, error) {
	if c.configErr != nil {
		return nil, nil, errors.New(workspaceSettingsText)
	}
	if c.token == "" {
		return nil, nil, errors.New(workspaceSignInText)
	}
	resp, err := c.sendWithoutRedirect(method, path, payload)
	if err != nil {
		return nil, nil, c.workspaceRequestError(err, failed)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK {
		return nil, nil, errors.New(failed)
	}
	return body, resp.Header, nil
}

// sendWithoutRedirect sends the same request as send, but only to the address
// that the person selected. A redirect can name another workspace, and the
// client would repeat an archive or a restore there before the command sees
// any answer. The redirect itself comes back as a failed request.
func (c *client) sendWithoutRedirect(method, path string, payload []byte) (*http.Response, error) {
	req, err := http.NewRequest(method, c.base+path, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if c.workspace != "" {
		req.Header.Set("X-Workspace-ID", c.workspace)
	}
	// A copy, so every other command keeps its own redirect rule.
	direct := *http.DefaultClient
	direct.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := direct.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 300 {
		return resp, nil
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	refused := &apiStatusError{Status: resp.StatusCode, Body: body}
	if refusal, ok := core.ParseRefusalBody(body); ok {
		refused.Code, refused.message = refusal.Error, refusal.CommandText()
	}
	return nil, refused
}

// workspaceRequestError turns a failed request into one line with a next step.
// It never repeats a raw body, which can hold text that is not for a person.
func (c *client) workspaceRequestError(err error, failed string) error {
	var status *apiStatusError
	if !errors.As(err, &status) {
		return errors.New(failed)
	}
	if status.Status == http.StatusUnauthorized {
		text := "Conveyor rejected your sign-in. " + c.credentialDiagnostic()
		if !strings.Contains(text, "conveyor auth login") {
			text += ". Run conveyor auth login."
		}
		return errors.New(text)
	}
	if status.Code != "" {
		return status
	}
	if status.Status < 400 || status.Status >= 500 {
		return errors.New(failed)
	}
	// These two refusals carry a code and a message but no next step of their
	// own, so the shared refusal reader leaves them as plain bodies.
	var refusal struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	if json.Unmarshal(status.Body, &refusal) == nil {
		switch {
		case refusal.Error == "workspace_name_mismatch":
			return errors.New(workspaceMismatchText)
		case refusal.Error == "workspace_settings_not_loaded" && strings.TrimSpace(refusal.Message) != "":
			// The message says that the workspace stays archived and who has
			// to look at the server log.
			return errors.New(printableName(refusal.Message))
		}
	}
	return errors.New(workspaceRefusedText)
}
