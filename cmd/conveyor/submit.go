package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/gitx"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
	"github.com/spf13/cobra"
)

const submitCredentialRemedy = "set CONVEYOR_GIT_TOKEN, or configure git credential fill for https://github.com on this machine"

func submitCmd() *cobra.Command {
	var reviewSeatsFlag int
	var governancePreview bool
	var skipDesigns, attachDesigns []string
	var findingDispositionsFile string
	var notesFlag, notesFile string
	cmd := &cobra.Command{Use: "submit <task-id>", Short: "Push the task branch, open its pull request locally, and submit for review", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		// --review-seats declares the next round's review seat count only when
		// set; an invalid count is refused before any credential, template,
		// push, or pull-request effect (feature-review-seat-minimum RS-4).
		var reviewSeats *int
		if cmd.Flags().Changed("review-seats") {
			if reviewSeatsFlag < 1 {
				return fmt.Errorf("--review-seats must be at least 1")
			}
			declared := reviewSeatsFlag
			reviewSeats = &declared
		}
		dispositions, err := parseSubmitGovernanceFlags(governancePreview, skipDesigns, attachDesigns)
		if err != nil {
			return err
		}
		// Notes are read and checked before any credential, template, push,
		// or pull-request effect, so a bad flag leaves the branch untouched.
		notes, err := submitNotesFromFlags(cmd.Flags().Changed("notes"), notesFlag, cmd.Flags().Changed("notes-file"), notesFile, governancePreview)
		if err != nil {
			return err
		}
		c, err := newClient().withLocalGitCredential()
		if err != nil {
			return err
		}
		directory, err := os.Getwd()
		if err != nil {
			return err
		}
		var findingDispositions []core.FindingDisposition
		if strings.TrimSpace(findingDispositionsFile) != "" {
			raw, readErr := os.ReadFile(findingDispositionsFile)
			if readErr != nil {
				return fmt.Errorf("read finding dispositions: %w", readErr)
			}
			if decErr := json.Unmarshal(raw, &findingDispositions); decErr != nil {
				return fmt.Errorf("parse finding dispositions: %w", decErr)
			}
		}
		result, err := c.submitTaskWithOptions(cmd.Context(), args[0], os.Getenv("CONVEYOR_WORK_ORDER_ID"), os.Getenv("CONVEYOR_SESSION_ID"), directory, reviewSeats, governancePreview, dispositions, findingDispositions, notes)
		if err != nil {
			return err
		}
		if raw, ok := result["context_freshness"]; ok {
			data, _ := json.Marshal(raw)
			var f core.ContextFreshness
			if json.Unmarshal(data, &f) == nil {
				_, summary := contextFreshnessSummary(f)
				if summary != "" {
					fmt.Fprintln(cmd.ErrOrStderr(), summary)
				}
			}
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
	}}
	cmd.Flags().IntVar(&reviewSeatsFlag, "review-seats", 0, "declare the next review round's seat count (at least the task's seat floor); omitted unless set")
	cmd.Flags().BoolVar(&governancePreview, "governance-preview", false, "list unattached governs-matched designs without submitting")
	cmd.Flags().StringArrayVar(&skipDesigns, "skip-design", nil, "skip a candidate as id=reason; repeatable")
	cmd.Flags().StringArrayVar(&attachDesigns, "attach-design", nil, "attach a candidate by id; repeatable")
	cmd.Flags().StringVar(&findingDispositionsFile, "finding-dispositions-file", "", "path to JSON array of finding dispositions")
	cmd.Flags().StringVar(&notesFlag, "notes", "", "review handoff notes for the reviewers of this head, stored in Conveyor and not in the pull request")
	cmd.Flags().StringVar(&notesFile, "notes-file", "", "path to a UTF-8 text file of review handoff notes; cannot be combined with --notes")
	return cmd
}

// submitNotesFromFlags returns the submission notes that --notes or
// --notes-file supplies, normalized by the server's own rule so the command
// refuses the same notes the server would. Each flag counts when it is given,
// even with an empty value, so an unset shell variable in --notes-file cannot
// turn into a submission without notes. Both flags together, notes with
// --governance-preview, an empty file path, and an unreadable file are
// refused. No flag returns empty notes, and the request then carries no
// submission_notes field.
func submitNotesFromFlags(notesSet bool, notes string, fileSet bool, notesFile string, preview bool) (string, error) {
	if notesSet && fileSet {
		return "", fmt.Errorf("--notes and --notes-file cannot be combined; choose one")
	}
	if !notesSet && !fileSet {
		return "", nil
	}
	if preview {
		return "", fmt.Errorf("--governance-preview cannot be combined with --notes or --notes-file")
	}
	if fileSet {
		if strings.TrimSpace(notesFile) == "" {
			return "", fmt.Errorf("--notes-file requires a file path")
		}
		raw, err := os.ReadFile(notesFile)
		if err != nil {
			return "", fmt.Errorf("read submission notes: %w", err)
		}
		notes = string(raw)
	}
	normalized, err := store.NormalizeSubmissionNotes(notes)
	if err != nil {
		return "", err
	}
	return normalized, nil
}

func parseSubmitGovernanceFlags(preview bool, skips, attaches []string) ([]core.SubmissionGovernanceDisposition, error) {
	if preview && (len(skips) > 0 || len(attaches) > 0) {
		return nil, fmt.Errorf("--governance-preview cannot be combined with --skip-design or --attach-design")
	}
	var out []core.SubmissionGovernanceDisposition
	for _, raw := range attaches {
		id := strings.TrimSpace(raw)
		if id == "" {
			return nil, fmt.Errorf("--attach-design requires a design id")
		}
		out = append(out, core.SubmissionGovernanceDisposition{DesignID: id, Disposition: core.SubmissionGovernanceAttach})
	}
	for _, raw := range skips {
		id, reason, ok := strings.Cut(raw, "=")
		id = strings.TrimSpace(id)
		if !ok || id == "" {
			return nil, fmt.Errorf("--skip-design requires id=reason")
		}
		out = append(out, core.SubmissionGovernanceDisposition{DesignID: id, Disposition: core.SubmissionGovernanceSkip, Reason: reason})
	}
	if err := core.ValidateSubmissionGovernanceDispositions(out); err != nil {
		return nil, err
	}
	return out, nil
}

// submitTask keeps all forge credentials local. Every potentially credential-
// bearing diagnostic is scrubbed before returning it to the caller.
func (c *client) submitTask(ctx context.Context, taskID, orderID, session, directory string, reviewSeats *int) (result map[string]any, retErr error) {
	return c.submitTaskWith(ctx, taskID, orderID, session, directory, reviewSeats, false, nil)
}

func (c *client) submitTaskWith(ctx context.Context, taskID, orderID, session, directory string, reviewSeats *int, preview bool, dispositions []core.SubmissionGovernanceDisposition) (result map[string]any, retErr error) {
	return c.submitTaskWithOptions(ctx, taskID, orderID, session, directory, reviewSeats, preview, dispositions, nil, "")
}

func (c *client) submitTaskWithOptions(ctx context.Context, taskID, orderID, session, directory string, reviewSeats *int, preview bool, dispositions []core.SubmissionGovernanceDisposition, findingDispositions []core.FindingDisposition, notes string) (result map[string]any, retErr error) {
	if orderID == "" || session == "" {
		return nil, fmt.Errorf("CONVEYOR_WORK_ORDER_ID and CONVEYOR_SESSION_ID are required; run from the claimed task session")
	}
	if reviewSeats != nil && *reviewSeats < 1 {
		return nil, fmt.Errorf("--review-seats must be at least 1")
	}
	if preview && notes != "" {
		return nil, fmt.Errorf("--governance-preview cannot be combined with --notes or --notes-file")
	}
	g := c.gitCredentials
	if g == nil {
		return nil, fmt.Errorf("local Git credentials are not initialized")
	}
	// The launcher passes the explicit startup token through child-only askpass.
	if g.token == "" && os.Getenv(gitAskPassModeEnv) == "1" {
		copy := *g
		copy.token = os.Getenv(gitAskPassTokenEnv)
		g = &copy
	}
	token := g.token
	defer func() {
		redactor := g.redactor(token, c.token)
		if retErr != nil {
			clean, _ := redactor.Redact(retErr.Error())
			retErr = fmt.Errorf("%s", clean)
		}
		if result != nil {
			raw, _ := json.Marshal(result)
			clean, _, err := redactor.RedactJSON(raw)
			if err != nil {
				result = nil
				retErr = err
			} else {
				_ = json.Unmarshal(clean, &result)
			}
		}
	}()
	endpoint := "/v1/work-orders/" + url.PathEscape(orderID)
	var template workorder.PullRequestTemplate
	query := "?session_id=" + url.QueryEscape(session) + "&workspace_id=" + url.QueryEscape(c.workspace)
	if err := c.workerDoContext(ctx, http.MethodGet, endpoint+"/pull-request-template"+query, nil, &template, c.token); err != nil {
		return nil, err
	}
	if template.TaskID != taskID || template.Branch == "" || template.Repository == "" || template.RepositoryURL == "" {
		return nil, fmt.Errorf("pull-request template does not match task %s", taskID)
	}
	git := func(args ...string) (string, error) {
		command := exec.CommandContext(ctx, "git", args...)
		command.Dir = directory
		command.Env = isolatedChildEnvironment(g.environment(), map[string]string{"GIT_TERMINAL_PROMPT": "0"})
		out, err := command.CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("git %s: %w: %s", args[0], err, out)
		}
		return strings.TrimSpace(string(out)), nil
	}
	root, err := git("rev-parse", "--show-toplevel")
	if err != nil {
		return nil, err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return nil, err
	}
	primary, err := primaryWorktreeRoot(ctx, root)
	if err != nil {
		return nil, err
	}
	if root == primary {
		return nil, fmt.Errorf("run conveyor submit from the dedicated task worktree resolved by conveyor checkout")
	}
	if _, err = requireSafeWorktree(ctx, root); err != nil {
		return nil, err
	}
	branch, err := git("symbolic-ref", "--short", "HEAD")
	if err != nil {
		return nil, err
	}
	if branch != template.Branch {
		return nil, fmt.Errorf("task branch mismatch: expected %s, observed %s", template.Branch, branch)
	}
	remote, err := git("remote", "get-url", "--push", "--all", "origin")
	if err != nil {
		return nil, err
	}
	expectedIdentity, expectedErr := gitx.NormalizeRepositoryIdentity(template.RepositoryURL)
	observedIdentity, observedErr := gitx.NormalizeRepositoryIdentity(remote)
	if strings.Contains(remote, "\n") || expectedErr != nil || observedErr != nil || expectedIdentity != observedIdentity {
		return nil, fmt.Errorf("origin push URL does not match the assigned repository")
	}
	if token != "" && !strings.HasPrefix(remote, "file://") {
		if err = requireHTTPSRemote(remote); err != nil {
			return nil, fmt.Errorf("explicit Git credential requires an HTTPS remote; %s", submitCredentialRemedy)
		}
	}
	head, err := git("rev-parse", "HEAD")
	if err != nil {
		return nil, err
	}
	if token == "" {
		credentialCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		fill := exec.CommandContext(credentialCtx, "git", "credential", "fill")
		fill.Dir = directory
		fill.Env = isolatedChildEnvironment(g.environment(), map[string]string{"GIT_TERMINAL_PROMPT": "0"})
		fill.Stdin = strings.NewReader("protocol=https\nhost=github.com\n\n")
		fill.Stderr = io.Discard
		raw, fillErr := fill.Output()
		if fillErr != nil {
			return nil, fmt.Errorf("resolve GitHub API credential: %s", submitCredentialRemedy)
		}
		for _, line := range strings.Split(string(raw), "\n") {
			if value, ok := strings.CutPrefix(line, "password="); ok {
				token = value
			}
		}
		if token == "" {
			return nil, fmt.Errorf("resolve GitHub API credential: %s", submitCredentialRemedy)
		}
	}
	// Push the exact observed commit, even if HEAD moves concurrently.
	if _, err = git("push", "--set-upstream", "origin", head+":refs/heads/"+template.Branch); err != nil {
		return nil, fmt.Errorf("push task branch: %w; %s", err, submitCredentialRemedy)
	}
	// A SHA refspec does not configure local branch tracking by itself.
	if _, err = git("config", "branch."+template.Branch+".remote", "origin"); err != nil {
		return nil, err
	}
	if _, err = git("config", "branch."+template.Branch+".merge", "refs/heads/"+template.Branch); err != nil {
		return nil, err
	}
	if _, err = github.EnsureSubmissionPRWithCredential(ctx, template.Repository, template.Branch, template.Base, template.Title, template.Body, token); err != nil {
		return nil, fmt.Errorf("open task pull request: %w; %s; pushed branch is preserved", err, submitCredentialRemedy)
	}
	request := map[string]any{"session_id": session, "head_sha": head, "workspace_id": c.workspace}
	if reviewSeats != nil {
		request["review_seats"] = *reviewSeats
	}
	if preview {
		request["governance_preview"] = true
	}
	if len(dispositions) > 0 {
		request["governance_dispositions"] = dispositions
	}
	if len(findingDispositions) > 0 {
		request["finding_dispositions"] = findingDispositions
	}
	if notes != "" {
		request["submission_notes"] = notes
	}
	body, _ := json.Marshal(request)
	err = c.workerDoContext(ctx, http.MethodPost, endpoint+"/submit-for-review", body, &result, c.token)
	return result, err
}
