package singlestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

var _ store.FeedbackStatusStore = (*Store)(nil)

// feedbackStatusClaimKey names the claim row that serializes the feedback
// status writes of one workspace.
func feedbackStatusClaimKey(ws string) string { return "feedback_status:" + ws }

// feedbackStatusClaim is the claim a write holds and the revision the last
// write stamped on feedback_status_state, 0 before the first. Every feedback
// table shares the workspace shard key, so when the witness row shows the
// revision, every row of that write is visible too (component-persistence
// invariant 8).
type feedbackStatusClaim struct {
	ws   string
	last int64
}

func claimFeedbackStatus(ctx context.Context, tx *sql.Tx, ws string) (feedbackStatusClaim, error) {
	claim := feedbackStatusClaim{ws: ws}
	holder, err := claimKey(ctx, tx, feedbackStatusClaimKey(ws))
	if err != nil || holder == "" {
		return claim, err
	}
	if claim.last, err = strconv.ParseInt(holder, 10, 64); err != nil {
		return claim, fmt.Errorf("feedback status claim holder names no revision")
	}
	visible, err := awaitClaimedVisibility(ctx, func() (bool, error) {
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM feedback_status_state WHERE workspace_id=? AND revision>=?`, ws, claim.last).Scan(&count); err != nil {
			return false, err
		}
		return count > 0, nil
	})
	if err != nil {
		return claim, err
	}
	if !visible {
		return claim, fmt.Errorf("%w: the last feedback status write is not visible", store.ErrRetryable)
	}
	return claim, nil
}

// stamp writes the next revision on the witness and names it on the claim.
func (c feedbackStatusClaim) stamp(ctx context.Context, tx *sql.Tx) error {
	next := c.last + 1
	if _, err := tx.ExecContext(ctx, `INSERT INTO feedback_status_state (workspace_id,revision) VALUES (?,?) ON DUPLICATE KEY UPDATE revision=VALUES(revision)`, c.ws, next); err != nil {
		return err
	}
	return setClaim(ctx, tx, feedbackStatusClaimKey(c.ws), strconv.FormatInt(next, 10))
}

// withFeedbackStatusClaim runs fn under the workspace feedback claim.
func (s *Store) withFeedbackStatusClaim(ctx context.Context, fn func(*sql.Tx, string) error) error {
	ws, err := workspace(ctx)
	if err != nil {
		return err
	}
	return s.withTx(ctx, func(tx *sql.Tx) error {
		claim, err := claimFeedbackStatus(ctx, tx, ws)
		if err != nil {
			return err
		}
		if err := fn(tx, ws); err != nil {
			return err
		}
		return claim.stamp(ctx, tx)
	})
}

const feedbackResolutionColumns = `environment_id,service,reported_repository,reported_commit,reported_version,resolved_repository,resolved_commit,reason,attempted_at,next_attempt_at,COALESCE(resolved_github_repository,'')`

func scanFeedbackResolution(row interface{ Scan(...any) error }) (store.FeedbackResolution, error) {
	var resolution store.FeedbackResolution
	var next sql.NullTime
	if err := row.Scan(&resolution.EnvironmentID, &resolution.Service, &resolution.Repository, &resolution.Commit, &resolution.Version, &resolution.ResolvedRepository, &resolution.ResolvedCommit, &resolution.Reason, &resolution.AttemptedAt, &next, &resolution.ResolvedGitHubRepository); err != nil {
		return store.FeedbackResolution{}, err
	}
	resolution.AttemptedAt = store.EnvironmentTime(resolution.AttemptedAt)
	if next.Valid {
		resolution.NextAttemptAt = store.EnvironmentTime(next.Time)
	}
	return resolution, nil
}

func readFeedbackResolution(ctx context.Context, tx *sql.Tx, ws string, ref store.FeedbackVersionRef) (store.FeedbackResolution, bool, error) {
	resolution, err := scanFeedbackResolution(tx.QueryRowContext(ctx, `SELECT `+feedbackResolutionColumns+` FROM feedback_resolutions WHERE workspace_id=? AND environment_id=? AND service_digest=? AND version_digest=?`,
		ws, ref.EnvironmentID, store.FeedbackServiceDigest(ref.Service), ref.Digest()))
	if errors.Is(err, sql.ErrNoRows) {
		return store.FeedbackResolution{}, false, nil
	}
	return resolution, err == nil, err
}

func writeFeedbackResolution(ctx context.Context, tx *sql.Tx, ws string, resolution store.FeedbackResolution) error {
	var next any
	if !resolution.Resolved() {
		next = resolution.NextAttemptAt
	}
	// A resolution with no recorded GitHub repository stores NULL.
	var github any
	if resolution.ResolvedGitHubRepository != "" {
		github = resolution.ResolvedGitHubRepository
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO feedback_resolutions (workspace_id,environment_id,service_digest,version_digest,service,reported_repository,reported_commit,reported_version,resolved_repository,resolved_commit,reason,attempted_at,next_attempt_at,resolved_github_repository) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON DUPLICATE KEY UPDATE resolved_repository=VALUES(resolved_repository),resolved_commit=VALUES(resolved_commit),reason=VALUES(reason),attempted_at=VALUES(attempted_at),next_attempt_at=VALUES(next_attempt_at),resolved_github_repository=VALUES(resolved_github_repository)`,
		ws, resolution.EnvironmentID, store.FeedbackServiceDigest(resolution.Service), resolution.Digest(), resolution.Service, resolution.Repository, resolution.Commit, resolution.Version,
		resolution.ResolvedRepository, resolution.ResolvedCommit, resolution.Reason, resolution.AttemptedAt, next, github)
	return err
}

// ClaimFeedbackResolution implements store.FeedbackStatusStore.
func (s *Store) ClaimFeedbackResolution(ctx context.Context, ref store.FeedbackVersionRef, signalAt, now time.Time) (bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ClaimFeedbackResolution")
	if ref.EnvironmentID == "" || ref.Service == "" {
		return false, fmt.Errorf("a feedback resolution needs its environment and service")
	}
	claimed := false
	err := s.withFeedbackStatusClaim(ctx, func(tx *sql.Tx, ws string) error {
		stored, found, err := readFeedbackResolution(ctx, tx, ws, ref)
		if err != nil || !store.FeedbackClaimable(stored, found, store.EnvironmentTime(signalAt)) {
			return err
		}
		claimed = true
		return writeFeedbackResolution(ctx, tx, ws, store.FeedbackPendingResolution(ref, now))
	})
	return claimed && err == nil, err
}

// RecordFeedbackResolution implements store.FeedbackStatusStore.
func (s *Store) RecordFeedbackResolution(ctx context.Context, resolution store.FeedbackResolution) error {
	ctx = dbmetrics.WithReadLabel(ctx, "RecordFeedbackResolution")
	resolution, err := store.NormalizeFeedbackResolution(resolution)
	if err != nil {
		return err
	}
	return s.withFeedbackStatusClaim(ctx, func(tx *sql.Tx, ws string) error {
		stored, found, err := readFeedbackResolution(ctx, tx, ws, resolution.FeedbackVersionRef)
		if err != nil || (found && stored.Resolved()) {
			return err
		}
		if err := writeFeedbackResolution(ctx, tx, ws, resolution); err != nil || !resolution.Resolved() {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE feedback_running_versions SET resolved=1 WHERE workspace_id=? AND environment_id=? AND service_digest=? AND version_digest=?`,
			ws, resolution.EnvironmentID, store.FeedbackServiceDigest(resolution.Service), resolution.Digest()); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE feedback_deploys SET resolved=1 WHERE workspace_id=? AND environment_id=? AND service=? AND reported_repository=? AND reported_commit=? AND reported_version=?`,
			ws, resolution.EnvironmentID, resolution.Service, resolution.Repository, resolution.Commit, resolution.Version)
		return err
	})
}

// ReadFeedbackInputs implements store.FeedbackStatusStore.
func (s *Store) ReadFeedbackInputs(ctx context.Context, environmentIDs []string) (store.FeedbackInputs, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ReadFeedbackInputs")
	inputs := store.FeedbackInputs{Running: map[string][]store.FeedbackRunningVersion{}, Deploys: map[string][]store.FeedbackDeploy{}, Resolutions: []store.FeedbackResolution{}}
	signals, err := s.ListFeedbackSignals(ctx, environmentIDs)
	if err != nil {
		return store.FeedbackInputs{}, err
	}
	inputs.Signals = signals
	if len(environmentIDs) == 0 {
		return inputs, nil
	}
	ws, err := workspace(ctx)
	if err != nil {
		return store.FeedbackInputs{}, err
	}
	err = eachFeedbackChunk(environmentIDs, func(part []string) error {
		list, args := feedbackList(part)
		args = append([]any{ws}, args...)
		rows, err := documentRows(ctx, s.db, `SELECT environment_id,service,reported_repository,reported_commit,reported_version,resolved,deploy_id,deployed_at,reported_at FROM feedback_running_versions WHERE workspace_id=? AND environment_id IN (`+list+`)`, args...)
		if err != nil {
			return err
		}
		running, err := collectFeedbackRunning(rows)
		if err != nil {
			return err
		}
		for _, version := range running {
			inputs.Running[version.EnvironmentID] = append(inputs.Running[version.EnvironmentID], version)
		}
		if rows, err = documentRows(ctx, s.db, `SELECT id,environment_id,service,reported_repository,reported_commit,reported_version,resolved,deployed_at,source,source_label,actor_id,report,stopped_at,stop_source,stop_source_label,stop_actor_id,stop_report FROM feedback_deploys WHERE workspace_id=? AND environment_id IN (`+list+`)`, args...); err != nil {
			return err
		}
		deploys, err := collectFeedbackDeploys(rows)
		if err != nil {
			return err
		}
		for _, deploy := range deploys {
			inputs.Deploys[deploy.EnvironmentID] = append(inputs.Deploys[deploy.EnvironmentID], deploy)
		}
		if rows, err = documentRows(ctx, s.db, `SELECT `+feedbackResolutionColumns+` FROM feedback_resolutions WHERE workspace_id=? AND environment_id IN (`+list+`)`, args...); err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			resolution, err := scanFeedbackResolution(rows)
			if err != nil {
				return err
			}
			inputs.Resolutions = append(inputs.Resolutions, resolution)
		}
		return rows.Err()
	})
	if err != nil {
		return store.FeedbackInputs{}, err
	}
	for id := range inputs.Running {
		store.SortFeedbackRunningVersions(inputs.Running[id])
	}
	for id := range inputs.Deploys {
		store.SortFeedbackDeploys(inputs.Deploys[id])
	}
	store.SortFeedbackResolutions(inputs.Resolutions)
	return inputs, nil
}

// AdmitFeedbackComparisons implements store.FeedbackStatusStore. The
// workspace feedback claim serializes admissions across workers and
// replicas.
func (s *Store) AdmitFeedbackComparisons(ctx context.Context, keys []store.FeedbackComparisonKey, now time.Time, most int) ([]store.FeedbackComparisonKey, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "AdmitFeedbackComparisons")
	keys = store.NormalizeFeedbackComparisonKeys(keys)
	waited, asked := time.Now(), now
	var admitted []store.FeedbackComparisonKey
	err := s.withFeedbackStatusClaim(ctx, func(tx *sql.Tx, ws string) error {
		// The time is read after the claim is held, so a call that waited
		// counts and records when its request can start.
		now := store.FeedbackAdmissionTime(asked, waited)
		if _, err := tx.ExecContext(ctx, `DELETE FROM feedback_admissions WHERE workspace_id=? AND admitted_at<=?`, ws, now.Add(-store.FeedbackAttemptMemory)); err != nil {
			return err
		}
		used, err := countFeedbackAdmissions(ctx, tx, ws, now)
		if err != nil {
			return err
		}
		attempts := map[store.FeedbackComparisonKey]time.Time{}
		if err := eachFeedbackChunk(keys, func(part []store.FeedbackComparisonKey) error {
			conditions := make([]string, len(part))
			args := []any{ws}
			for i, key := range part {
				conditions[i] = `(repository=? AND base_commit=? AND head_ref=?)`
				args = append(args, key.Repository, key.Base, key.Head)
			}
			rows, err := tx.QueryContext(ctx, `SELECT repository,base_commit,head_ref,admitted_at FROM feedback_admissions WHERE workspace_id=? AND (`+strings.Join(conditions, " OR ")+`)`, args...)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var key store.FeedbackComparisonKey
				var at time.Time
				if err := rows.Scan(&key.Repository, &key.Base, &key.Head, &at); err != nil {
					return err
				}
				attempts[key] = store.EnvironmentTime(at)
			}
			return rows.Err()
		}); err != nil {
			return err
		}
		comparisons, err := listFeedbackComparisons(ctx, tx, ws, keys)
		if err != nil {
			return err
		}
		stored := map[store.FeedbackComparisonKey]bool{}
		for _, comparison := range comparisons {
			stored[comparison.FeedbackComparisonKey] = true
		}
		admitted = store.PlanFeedbackAdmission(keys, stored, attempts, used, now, most)
		for _, key := range admitted {
			if _, err := tx.ExecContext(ctx, `INSERT INTO feedback_admissions (workspace_id,repository,base_commit,head_ref,admitted_at) VALUES (?,?,?,?,?) ON DUPLICATE KEY UPDATE admitted_at=VALUES(admitted_at)`,
				ws, key.Repository, key.Base, key.Head, now); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return admitted, nil
}

// RecordFeedbackComparisons implements store.FeedbackStatusStore. An insert
// that meets a stored answer keeps it.
func (s *Store) RecordFeedbackComparisons(ctx context.Context, comparisons []store.FeedbackComparison) error {
	ctx = dbmetrics.WithReadLabel(ctx, "RecordFeedbackComparisons")
	normalized := make([]store.FeedbackComparison, 0, len(comparisons))
	for _, comparison := range comparisons {
		comparison, err := store.NormalizeFeedbackComparison(comparison)
		if err != nil {
			return err
		}
		normalized = append(normalized, comparison)
	}
	if len(normalized) == 0 {
		return nil
	}
	ws, err := workspace(ctx)
	if err != nil {
		return err
	}
	return eachFeedbackChunk(normalized, func(part []store.FeedbackComparison) error {
		var args []any
		for _, comparison := range part {
			args = append(args, ws, comparison.Repository, comparison.Base, comparison.Head, comparison.Status, comparison.ComparedAt)
		}
		_, err := backendExec(ctx, s.db, `INSERT INTO feedback_comparisons (workspace_id,repository,base_commit,head_commit,status,compared_at) VALUES `+feedbackRowList(`(?,?,?,?,?,?)`, len(part))+` ON DUPLICATE KEY UPDATE status=status`, args...)
		return err
	})
}

type feedbackStatusQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func listFeedbackComparisons(ctx context.Context, q feedbackStatusQuerier, ws string, keys []store.FeedbackComparisonKey) ([]store.FeedbackComparison, error) {
	out := []store.FeedbackComparison{}
	err := eachFeedbackChunk(keys, func(part []store.FeedbackComparisonKey) error {
		conditions := make([]string, len(part))
		args := []any{ws}
		for i, key := range part {
			conditions[i] = `(repository=? AND base_commit=? AND head_commit=?)`
			args = append(args, key.Repository, key.Base, key.Head)
		}
		rows, err := q.QueryContext(ctx, `SELECT repository,base_commit,head_commit,status,compared_at FROM feedback_comparisons WHERE workspace_id=? AND (`+strings.Join(conditions, " OR ")+`)`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var comparison store.FeedbackComparison
			if err := rows.Scan(&comparison.Repository, &comparison.Base, &comparison.Head, &comparison.Status, &comparison.ComparedAt); err != nil {
				return err
			}
			comparison.ComparedAt = store.EnvironmentTime(comparison.ComparedAt)
			out = append(out, comparison)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	store.SortFeedbackComparisons(out)
	return out, nil
}

// ListFeedbackComparisons implements store.FeedbackStatusStore.
func (s *Store) ListFeedbackComparisons(ctx context.Context, keys []store.FeedbackComparisonKey) ([]store.FeedbackComparison, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListFeedbackComparisons")
	ws, err := workspace(ctx)
	if err != nil {
		return nil, err
	}
	return listFeedbackComparisons(ctx, s.db, ws, store.NormalizeFeedbackComparisonKeys(keys))
}

// RecordFeedbackBranchHead implements store.FeedbackStatusStore.
func (s *Store) RecordFeedbackBranchHead(ctx context.Context, head store.FeedbackBranchHead) error {
	ctx = dbmetrics.WithReadLabel(ctx, "RecordFeedbackBranchHead")
	head, err := store.NormalizeFeedbackBranchHead(head)
	if err != nil {
		return err
	}
	ws, err := workspace(ctx)
	if err != nil {
		return err
	}
	_, err = backendExec(ctx, s.db, `INSERT INTO feedback_branch_heads (workspace_id,repository,branch,head_commit,observed_at) VALUES (?,?,?,?,?)
ON DUPLICATE KEY UPDATE head_commit=IF(observed_at<=VALUES(observed_at),VALUES(head_commit),head_commit),observed_at=IF(observed_at<=VALUES(observed_at),VALUES(observed_at),observed_at)`,
		ws, head.Repository, head.Branch, head.Commit, head.ObservedAt)
	return err
}

// ListFeedbackBranchHeads implements store.FeedbackStatusStore.
func (s *Store) ListFeedbackBranchHeads(ctx context.Context) ([]store.FeedbackBranchHead, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListFeedbackBranchHeads")
	ws, err := workspace(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := documentRows(ctx, s.db, `SELECT repository,branch,head_commit,observed_at FROM feedback_branch_heads WHERE workspace_id=?`, ws)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []store.FeedbackBranchHead{}
	for rows.Next() {
		var head store.FeedbackBranchHead
		if err := rows.Scan(&head.Repository, &head.Branch, &head.Commit, &head.ObservedAt); err != nil {
			return nil, err
		}
		head.ObservedAt = store.EnvironmentTime(head.ObservedAt)
		out = append(out, head)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	store.SortFeedbackBranchHeads(out)
	return out, nil
}

// ListFeedbackMergedTasks implements store.FeedbackStatusStore. It reads the
// merged tasks, then the merge events of those tasks, and keeps the latest
// event of each that records a usable merge commit.
func (s *Store) ListFeedbackMergedTasks(ctx context.Context, query store.FeedbackMergedTaskQuery) ([]store.FeedbackMergedTask, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListFeedbackMergedTasks")
	ws, err := workspace(ctx)
	if err != nil {
		return nil, err
	}
	sqlText := `SELECT id,repo_name FROM tasks WHERE workspace_id=? AND state='merged'`
	args := []any{ws}
	if len(query.TaskIDs) > 0 {
		list, ids := feedbackList(query.TaskIDs)
		sqlText += ` AND id IN (` + list + `)`
		args = append(args, ids...)
	}
	if query.CrateID != "" {
		sqlText += ` AND crate_id=?`
		args = append(args, query.CrateID)
	}
	if query.Repository != "" {
		sqlText += ` AND repo_name=?`
		args = append(args, query.Repository)
	}
	rows, err := documentRows(ctx, s.db, sqlText, args...)
	if err != nil {
		return nil, err
	}
	tasks := []store.FeedbackMergedTask{}
	index := map[string]int{}
	for rows.Next() {
		var task store.FeedbackMergedTask
		if err := rows.Scan(&task.TaskID, &task.Repository); err != nil {
			rows.Close()
			return nil, err
		}
		index[task.TaskID] = len(tasks)
		tasks = append(tasks, task)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	ids := make([]string, len(tasks))
	for i, task := range tasks {
		ids[i] = task.TaskID
	}
	type mergeEvent struct {
		sha         string
		at          time.Time
		id          int64
		pullRequest string
		repository  string
	}
	latest := map[string]mergeEvent{}
	err = eachFeedbackChunk(ids, func(part []string) error {
		list, values := feedbackList(part)
		rows, err := documentRows(ctx, s.db, `SELECT task_id,COALESCE(JSON_EXTRACT_JSON(payload_json,'merge_commit_sha'),''),at,id,COALESCE(JSON_EXTRACT_JSON(payload_json,'pull_request'),''),COALESCE(JSON_EXTRACT_JSON(payload_json,'repository'),'') FROM events_columnstore WHERE workspace_id=? AND event_shard_key IN (`+list+`) AND task_id=event_shard_key AND kind IN ('merge.confirmed','merge.reconciled')`, append([]any{ws}, values...)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var taskID, sha, pullRequest, repository string
			var at time.Time
			var id int64
			if err := rows.Scan(&taskID, &sha, &at, &id, &pullRequest, &repository); err != nil {
				return err
			}
			// The latest merge event wins before its commit is checked.
			current, seen := latest[taskID]
			if !seen || at.After(current.at) || (at.Equal(current.at) && id > current.id) {
				latest[taskID] = mergeEvent{sha, at, id, pullRequest, repository}
			}
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	for taskID, event := range latest {
		task := &tasks[index[taskID]]
		// Each member arrives as its raw JSON and is decoded once by the
		// shared merge-event decoders.
		task.MergeCommit, task.MergedAt, task.EventID = store.FeedbackMergeCommitJSON(event.sha), event.at.UTC(), event.id
		// The pull request number comes from the same latest event
		// (component-feedback-reports invariant 12).
		task.PullRequest = store.FeedbackMergePullRequestJSON(event.pullRequest)
		task.GitHubRepository = store.FeedbackMergeRepositoryJSON(event.repository)
	}
	store.SortFeedbackMergedTasks(tasks)
	return tasks, nil
}

// countFeedbackAdmissions counts the workspace's requests admitted in the
// minute before now. A fill retry time is no request and is never counted.
func countFeedbackAdmissions(ctx context.Context, tx *sql.Tx, ws string, now time.Time) (int, error) {
	var used int
	err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM feedback_admissions WHERE workspace_id=? AND admitted_at>? AND repository<>?`,
		ws, now.Add(-store.FeedbackComparisonWindow), store.FeedbackFillRetryRepository).Scan(&used)
	return used, err
}

// readFeedbackAdmission reads the time stored for one admission key.
func readFeedbackAdmission(ctx context.Context, tx *sql.Tx, ws string, key store.FeedbackComparisonKey) (time.Time, bool, error) {
	var at time.Time
	err := tx.QueryRowContext(ctx, `SELECT admitted_at FROM feedback_admissions WHERE workspace_id=? AND repository=? AND base_commit=? AND head_ref=?`,
		ws, key.Repository, key.Base, key.Head).Scan(&at)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	return store.EnvironmentTime(at), true, nil
}

// AdmitFeedbackFill implements store.FeedbackStatusStore. The workspace
// feedback claim serializes it with AdmitFeedbackComparisons and with every
// resolution write, so the allowance and the version's 10-minute limit hold
// across workers and replicas.
func (s *Store) AdmitFeedbackFill(ctx context.Context, ref store.FeedbackVersionRef, commit string, now time.Time) (bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "AdmitFeedbackFill")
	if err := store.CheckFeedbackFill(ref, commit); err != nil {
		return false, err
	}
	waited, asked := time.Now(), now
	attemptKey, retryKey := store.FeedbackFillKeys(ref)
	admitted := false
	err := s.withFeedbackStatusClaim(ctx, func(tx *sql.Tx, ws string) error {
		admitted = false
		// The time is read after the claim is held, as
		// AdmitFeedbackComparisons reads it, so a call that waited counts
		// and records when its request can start.
		now := store.FeedbackAdmissionTime(asked, waited)
		store.FeedbackFillLockHeld(ctx)
		// Admissions older than the attempt memory lapse, as in
		// AdmitFeedbackComparisons, and a retry time that has passed lapses.
		if _, err := tx.ExecContext(ctx, `DELETE FROM feedback_admissions WHERE workspace_id=? AND admitted_at<=?`, ws, now.Add(-store.FeedbackAttemptMemory)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM feedback_admissions WHERE workspace_id=? AND repository=? AND base_commit=? AND head_ref=? AND admitted_at<=?`,
			ws, retryKey.Repository, retryKey.Base, retryKey.Head, now); err != nil {
			return err
		}
		stored, found, err := readFeedbackResolution(ctx, tx, ws, ref)
		if err != nil || !store.FeedbackFillEligible(stored, found, commit) {
			return err
		}
		used, err := countFeedbackAdmissions(ctx, tx, ws, now)
		if err != nil {
			return err
		}
		last, attempted, err := readFeedbackAdmission(ctx, tx, ws, attemptKey)
		if err != nil {
			return err
		}
		retryAt, _, err := readFeedbackAdmission(ctx, tx, ws, retryKey)
		if err != nil {
			return err
		}
		if !store.FeedbackFillAdmissible(now, attempted, last, retryAt, used) {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO feedback_admissions (workspace_id,repository,base_commit,head_ref,admitted_at) VALUES (?,?,?,?,?) ON DUPLICATE KEY UPDATE admitted_at=VALUES(admitted_at)`,
			ws, attemptKey.Repository, attemptKey.Base, attemptKey.Head, now); err != nil {
			return err
		}
		admitted = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return admitted, nil
}

// RecordFeedbackFillRetry implements store.FeedbackStatusStore. The
// workspace feedback claim serializes it, and the later time is kept when
// two outcomes race.
func (s *Store) RecordFeedbackFillRetry(ctx context.Context, ref store.FeedbackVersionRef, retryAt time.Time) error {
	ctx = dbmetrics.WithReadLabel(ctx, "RecordFeedbackFillRetry")
	if ref.EnvironmentID == "" || ref.Service == "" || retryAt.IsZero() {
		return fmt.Errorf("a feedback fill retry time needs its environment, its service, and a time")
	}
	_, retryKey := store.FeedbackFillKeys(ref)
	retryAt = store.EnvironmentTime(retryAt)
	return s.withFeedbackStatusClaim(ctx, func(tx *sql.Tx, ws string) error {
		stored, found, err := readFeedbackAdmission(ctx, tx, ws, retryKey)
		if err != nil || (found && !stored.Before(retryAt)) {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO feedback_admissions (workspace_id,repository,base_commit,head_ref,admitted_at) VALUES (?,?,?,?,?) ON DUPLICATE KEY UPDATE admitted_at=VALUES(admitted_at)`,
			ws, retryKey.Repository, retryKey.Base, retryKey.Head, retryAt)
		return err
	})
}

// FillFeedbackGitHubRepository implements store.FeedbackStatusStore. Under
// the workspace feedback claim it reads the stored answer, and it sets only
// the GitHub repository with a statement guarded on the same commit and an
// empty repository.
func (s *Store) FillFeedbackGitHubRepository(ctx context.Context, ref store.FeedbackVersionRef, commit, slug string) (bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "FillFeedbackGitHubRepository")
	if err := store.CheckFeedbackFill(ref, commit); err != nil {
		return false, err
	}
	canonical := store.FeedbackRepositorySlug(slug)
	if canonical == "" {
		return false, fmt.Errorf("a feedback fill needs an owner/name GitHub repository")
	}
	filled := false
	err := s.withFeedbackStatusClaim(ctx, func(tx *sql.Tx, ws string) error {
		filled = false
		stored, found, err := readFeedbackResolution(ctx, tx, ws, ref)
		if err != nil || !store.FeedbackFillEligible(stored, found, commit) {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE feedback_resolutions SET resolved_github_repository=? WHERE workspace_id=? AND environment_id=? AND service_digest=? AND version_digest=? AND resolved_commit=? AND COALESCE(resolved_github_repository,'')=''`,
			canonical, ws, ref.EnvironmentID, store.FeedbackServiceDigest(ref.Service), ref.Digest(), commit)
		if err != nil {
			return err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return err
		}
		filled = affected == 1
		return nil
	})
	if err != nil {
		return false, err
	}
	return filled, nil
}
