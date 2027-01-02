// Package github implements GitHub intake and delivery over the REST API.
// Control-plane forge requests authenticate with the workspace GitHub App's
// installation token, held only in memory and reused until five minutes before
// expiry. The submission helpers that `conveyor submit` calls run on the
// executing machine with a credential resolved there (DEC-8; DEC-59(2)-(4);
// component-git-delivery).
package github

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os/exec"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
)

// ReadyLabel dispatches an issue into the factory (DEC-8).
const ReadyLabel = "conveyor:ready"

// DispatchedLabel is the durable claim marker for a GitHub issue. Moving
// an issue from ReadyLabel to DispatchedLabel prevents a conveyord restart
// from replaying it after the Phase 1 in-memory store is lost.
const DispatchedLabel = "conveyor:dispatched"

// ReviewStatusContext is the portable commit-status context used for the
// aggregate review result. Commit statuses were chosen over Check Runs when
// publication used user-owned credentials; the workspace GitHub App now writes
// them like every other review publication (DEC-59(3); component-git-delivery).
const ReviewStatusContext = "Conveyor / Code review"

const reviewPublicationMarkerPrefix = "<!-- conveyor:review-publication "
const issueLifecycleMarkerPrefix = "<!-- conveyor:task="
const pullRequestLifecycleMarker = "<!-- conveyor:task-link -->"
const pullRequestLifecycleEndMarker = "<!-- conveyor:lifecycle-end -->"
const verificationEvidenceMarker = "<!-- conveyor:verification-evidence -->"
const verificationEvidenceFooter = "Evidence media remains in Conveyor's task-scoped artifact store. This PR mirror intentionally publishes durable metadata only—no control-plane credentials or private artifact URLs."

var legacyPullRequestLifecyclePattern = regexp.MustCompile(`^<!-- conveyor:task-link -->\r?\nConveyor task \x60[^\r\n]*\x60\r?\n\r?\nSource: [^\r\n]*(?:\r?\n\r?\nCloses #[0-9]+)?`)

var (
	ErrPullRequestNotFound        = errors.New("pull request not found")
	ErrIssueReconciliationPending = errors.New("GitHub issue reconciliation pending")
	ErrMutationUncertain          = errors.New("forge mutation outcome is uncertain")
)

// ForgeErrorCategory is the stable GitHub failure taxonomy recorded in
// operator evidence (component-git-delivery). It deliberately remains local to
// the one supported forge instead of introducing a provider abstraction.
type ForgeErrorCategory string

const (
	ForgeRequest     ForgeErrorCategory = "forge_request"
	ForgeStatus      ForgeErrorCategory = "forge_status"
	ForgeResponse    ForgeErrorCategory = "forge_response"
	ForgeRateLimited ForgeErrorCategory = "forge_rate_limited"
	ForgePermission  ForgeErrorCategory = "forge_permission"
)

// Error carries a stable category while preserving the underlying GitHub
// failure detail and errors.Is/errors.As behavior.
type Error struct {
	Category ForgeErrorCategory
	status   int // REST status, used only to distinguish definitive PATCH refusal.
	// RetryAt is when GitHub allows the next request, from the
	// Retry-After or X-RateLimit-Reset header of the failed response. It is
	// zero when GitHub named no time. REST calls set it only on
	// ForgeRateLimited; the line read sets it on every failure whose
	// response stated a time (StatedRetryAt).
	RetryAt time.Time
	Err     error
}

func (e *Error) Error() string { return e.Err.Error() }
func (e *Error) Unwrap() error { return e.Err }

// RateLimitedError returns a rate-limited failure that GitHub allows to be
// retried at retryAt; a zero retryAt names no time. Forge stubs use it to
// answer as a rate-limited REST response does.
func RateLimitedError(retryAt time.Time, err error) error {
	return &Error{Category: ForgeRateLimited, RetryAt: retryAt, Err: err}
}

// RateLimitRetryAt reports whether err is a rate-limited GitHub failure and
// when GitHub allows the next request. The time is zero when the response
// named none.
func RateLimitRetryAt(err error) (time.Time, bool) {
	var categorized *Error
	if !errors.As(err, &categorized) || categorized.Category != ForgeRateLimited {
		return time.Time{}, false
	}
	return categorized.RetryAt, true
}

// StatedRetryAt returns the retry time a GitHub failure carries, whatever
// its category, and zero when it carries none. A caller that honors it sends
// no request of the same token before that time.
func StatedRetryAt(err error) time.Time {
	var categorized *Error
	if !errors.As(err, &categorized) {
		return time.Time{}
	}
	return categorized.RetryAt
}

// rateLimitRetryAt reads when GitHub allows the next request from a
// rate-limited response: the later of Retry-After, in seconds or as an HTTP
// date, and X-RateLimit-Reset, in Unix seconds. It is zero when neither
// header parses.
func rateLimitRetryAt(header http.Header, now time.Time) time.Time {
	return laterTime(retryAfterAt(header, now), rateLimitResetAt(header))
}

// retryAfterAt is the time a Retry-After header states, in seconds after now
// or as an HTTP date, and zero when the header is absent or does not parse.
func retryAfterAt(header http.Header, now time.Time) time.Time {
	value := strings.TrimSpace(header.Get("Retry-After"))
	if value == "" {
		return time.Time{}
	}
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil && seconds >= 0 {
		return now.Add(time.Duration(seconds) * time.Second).UTC()
	}
	if date, err := http.ParseTime(value); err == nil {
		return date.UTC()
	}
	return time.Time{}
}

// rateLimitResetAt is the time an X-RateLimit-Reset header states in Unix
// seconds, and zero when the header is absent or does not parse.
func rateLimitResetAt(header http.Header) time.Time {
	value := strings.TrimSpace(header.Get("X-RateLimit-Reset"))
	if value == "" {
		return time.Time{}
	}
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil && seconds > 0 {
		return time.Unix(seconds, 0).UTC()
	}
	return time.Time{}
}

// laterTime returns the later of two times; a zero time is earlier than any
// other.
func laterTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b.UTC()
	}
	return a.UTC()
}

// ErrorCategory returns the stable category carried by a GitHub boundary
// failure. Empty means the error did not originate from a forge call.
func ErrorCategory(err error) ForgeErrorCategory {
	var categorized *Error
	if errors.As(err, &categorized) {
		return categorized.Category
	}
	return ""
}

// IsTransientReadError identifies transport, throttling, and server failures
// without retrying definitive permission or client-status refusals.
func IsTransientReadError(err error) bool {
	var forge *Error
	if !errors.As(CategorizeError(err), &forge) {
		return false
	}
	switch forge.Category {
	case ForgeRequest, ForgeRateLimited:
		return true
	case ForgeStatus:
		if forge.status != 0 {
			return forge.status >= 500 || forge.status == http.StatusTooManyRequests
		}
		detail := strings.ToLower(forge.Error())
		return strings.Contains(detail, "http 5") || strings.Contains(detail, "status 5")
	default:
		return false
	}
}

// CategorizeError applies the stable one-forge taxonomy to a new GitHub
// boundary such as the Phase 5.6 monitor.
func CategorizeError(err error) error { return forgeCallError(err) }

// PermissionError marks a credential-resolution failure at a governed forge
// write as the uniform permission category without exposing credential data.
func PermissionError(err error) error {
	if err == nil {
		return nil
	}
	return &Error{Category: ForgePermission, Err: err}
}

// StatusError returns a forge-status failure carrying a REST status, the
// shape forge stubs use to answer a definitive refusal or a 5xx.
func StatusError(status int, err error) error {
	return &Error{Category: ForgeStatus, status: status, Err: err}
}

// HTTPStatus returns the REST status of a forge failure, or zero when err
// carries none.
func HTTPStatus(err error) int {
	var failure *Error
	if errors.As(err, &failure) {
		return failure.status
	}
	return 0
}

func forgeCallError(err error) error {
	if err == nil || ErrorCategory(err) != "" {
		return err
	}
	detail := strings.ToLower(err.Error())
	category := ForgeRequest
	switch {
	case strings.Contains(detail, "rate limit"),
		strings.Contains(detail, "rate-limit"),
		strings.Contains(detail, "http 429"),
		strings.Contains(detail, "status 429"):
		category = ForgeRateLimited
	case strings.Contains(detail, "bad credentials"),
		strings.Contains(detail, "authentication"),
		strings.Contains(detail, "not authorized"),
		strings.Contains(detail, "unauthorized"),
		strings.Contains(detail, "permission"),
		strings.Contains(detail, "resource not accessible"),
		strings.Contains(detail, "http 401"),
		strings.Contains(detail, "status 401"),
		strings.Contains(detail, "http 403"),
		strings.Contains(detail, "status 403"):
		category = ForgePermission
	case strings.Contains(detail, "http 4"),
		strings.Contains(detail, "http 5"),
		strings.Contains(detail, "status 4"),
		strings.Contains(detail, "status 5"),
		strings.Contains(detail, "exit status"):
		category = ForgeStatus
	}
	return &Error{Category: category, Err: err}
}

func forgeResponseError(format string, args ...any) error {
	return &Error{Category: ForgeResponse, Err: fmt.Errorf(format, args...)}
}

type Issue struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	Body   string `json:"body"`
	URL    string `json:"url"`
}

type IssuePublication struct {
	Repo              string
	TaskID            string
	Title             string
	ApprovedSpec      string
	SpecVersion       int
	SourceIssueNumber int
	AllowCreate       bool
	BeforeCreate      func(context.Context) error
}

type IssuePublicationResult struct {
	Number int
	URL    string
	Reused bool
}

// PublishIssue creates or updates the one issue associated with an approved
// task. The remote task marker is checked exhaustively before creation. Once
// BeforeCreate durably records an ambiguous create window, callers must retry
// with AllowCreate false until the exact marker is visible.
func PublishIssue(ctx context.Context, publication IssuePublication) (IssuePublicationResult, error) {
	return publishIssue(ctx, publication, gh)
}

func publishIssue(ctx context.Context, publication IssuePublication, run ghRunner) (IssuePublicationResult, error) {
	marker := issueLifecycleMarkerPrefix + publication.TaskID + " -->"
	number := publication.SourceIssueNumber
	reused := number > 0
	if number == 0 {
		var err error
		number, err = findIssueByMarker(ctx, publication.Repo, marker, run)
		if err != nil {
			return IssuePublicationResult{}, err
		}
		reused = number > 0
	}
	section := issuePublicationBody(publication)
	if number == 0 {
		if !publication.AllowCreate {
			return IssuePublicationResult{}, fmt.Errorf("%w for task %s", ErrIssueReconciliationPending, publication.TaskID)
		}
		if publication.BeforeCreate == nil {
			return IssuePublicationResult{}, errors.New("GitHub issue creation requires a durable create-attempt recorder")
		}
		if err := publication.BeforeCreate(ctx); err != nil {
			return IssuePublicationResult{}, fmt.Errorf("record GitHub issue create attempt: %w", err)
		}
		out, err := run(ctx, "issue", "create", "--repo", publication.Repo, "--title", publication.Title, "--body", section)
		if err != nil {
			return IssuePublicationResult{}, fmt.Errorf("create task issue: %w", forgeCallError(err))
		}
		issueURL := strings.TrimSpace(string(out))
		parts := strings.Split(strings.TrimRight(issueURL, "/"), "/")
		if len(parts) == 0 {
			return IssuePublicationResult{}, forgeResponseError("parse created issue URL %q", issueURL)
		}
		parsed, err := strconv.Atoi(parts[len(parts)-1])
		if err != nil || parsed <= 0 {
			return IssuePublicationResult{}, forgeResponseError("parse created issue URL %q", issueURL)
		}
		return IssuePublicationResult{Number: parsed, URL: issueURL}, nil
	}
	view, err := run(ctx, "issue", "view", strconv.Itoa(number), "--repo", publication.Repo, "--json", "number,url,body")
	if err != nil {
		return IssuePublicationResult{}, fmt.Errorf("read associated issue: %w", forgeCallError(err))
	}
	var existing Issue
	if err = json.Unmarshal(view, &existing); err != nil || existing.Number != number || existing.URL == "" {
		return IssuePublicationResult{}, forgeResponseError("parse associated issue %s#%d", publication.Repo, number)
	}
	body := strings.TrimSpace(existing.Body)
	if index := strings.Index(body, issueLifecycleMarkerPrefix); index >= 0 {
		body = strings.TrimSpace(body[:index])
	}
	if body != "" {
		body += "\n\n"
	}
	body += section
	if _, err = run(ctx, "issue", "edit", strconv.Itoa(number), "--repo", publication.Repo, "--body", body); err != nil {
		return IssuePublicationResult{}, fmt.Errorf("update associated issue: %w", forgeCallError(err))
	}
	return IssuePublicationResult{Number: number, URL: existing.URL, Reused: reused}, nil
}

// findIssueByMarker walks every issue in stable creation order. Unlike GitHub
// search, this path is not index-dependent and is not capped at the first 100
// matches, so reconciliation cannot mistake a temporarily absent search hit
// for permission to create a second issue.
func findIssueByMarker(ctx context.Context, repo, marker string, run ghRunner) (int, error) {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return 0, fmt.Errorf("find task issue: invalid GitHub repository %q", repo)
	}
	endpoint := fmt.Sprintf("repos/%s/%s/issues?state=all&sort=created&direction=asc&per_page=100", owner, name)
	out, err := run(ctx, "api", "--paginate", "--slurp", endpoint)
	if err != nil {
		return 0, fmt.Errorf("find task issue: %w", forgeCallError(err))
	}
	var pages [][]Issue
	if err = json.Unmarshal(out, &pages); err != nil {
		return 0, forgeResponseError("parse exhaustive task issue listing: %v", err)
	}
	if pages == nil {
		return 0, forgeResponseError("parse exhaustive task issue listing: missing page array")
	}
	for _, page := range pages {
		for _, issue := range page {
			if issue.Number > 0 && strings.Contains(issue.Body, marker) {
				return issue.Number, nil
			}
		}
	}
	return 0, nil
}

func issuePublicationBody(publication IssuePublication) string {
	return fmt.Sprintf("%s%s -->\n## Conveyor approved specification\n\n- Task: `%s`\n- Approved spec version: `%d`\n\n%s", issueLifecycleMarkerPrefix, publication.TaskID, publication.TaskID, publication.SpecVersion, strings.TrimSpace(publication.ApprovedSpec))
}

type ReviewFeedback struct {
	ID     string
	Author string
	Body   string
	PR     int
}

type ReviewCursor struct {
	Since       time.Time
	ReviewAfter string
}

type ReviewFeedbackPage struct {
	PR       int
	State    string
	Feedback []ReviewFeedback
	Cursor   ReviewCursor
}

// PullRequest is the authoritative forge view used by the final merge gate.
// Mergeable mirrors GitHub's MERGEABLE, CONFLICTING, and UNKNOWN values.
// MergeableState is GitHub's own lower-case mergeable_state, such as clean,
// blocked, or behind, and is empty when GitHub states none. It is a separate
// answer: a pull request can be MERGEABLE and behind at once. BaseRef is the
// branch the pull request merges into now, which a person can change on GitHub
// after submission.
type PullRequest struct {
	MergedBy       string
	MergeCommitSHA string
	Number         int
	URL            string
	State          string
	Mergeable      string
	MergeableState string
	Merged         bool
	HeadSHA        string
	HeadRef        string
	BaseSHA        string
	BaseRef        string
}

// PullRequestFiles returns GitHub's authoritative repository-relative file
// list for a pull request. Dispatch uses this only after merge confirmation;
// paths are never inferred from task or design metadata.
func PullRequestFiles(ctx context.Context, repo string, number int) ([]string, error) {
	return pullRequestFiles(ctx, repo, number, gh)
}

func pullRequestFiles(ctx context.Context, repo string, number int, run ghRunner) ([]string, error) {
	if number <= 0 || strings.Count(repo, "/") != 1 {
		return nil, fmt.Errorf("list pull request files: invalid repository or pull request")
	}
	endpoint := fmt.Sprintf("repos/%s/pulls/%d/files?per_page=100", repo, number)
	out, err := run(ctx, "api", "--paginate", "--slurp", endpoint)
	if err != nil {
		return nil, fmt.Errorf("list pull request files for %s#%d: %w", repo, number, forgeCallError(err))
	}
	var pages [][]struct {
		Filename string `json:"filename"`
	}
	if err = json.Unmarshal(out, &pages); err != nil || pages == nil {
		return nil, forgeResponseError("parse pull request files for %s#%d", repo, number)
	}
	seen := map[string]bool{}
	paths := []string{}
	for _, page := range pages {
		for _, file := range page {
			name := strings.TrimPrefix(strings.TrimSpace(strings.ReplaceAll(file.Filename, "\\", "/")), "./")
			if name == "" || strings.HasPrefix(name, "/") || name == ".." || strings.HasPrefix(name, "../") || strings.Contains(name, "/../") {
				return nil, forgeResponseError("pull request files for %s#%d contain non-repository-relative path %q", repo, number, file.Filename)
			}
			if !seen[name] {
				seen[name] = true
				paths = append(paths, name)
			}
		}
	}
	sort.Strings(paths)
	return paths, nil
}

// PullRequestForBranch resolves the pull request attached to one assigned
// task branch. The merge gate always reads this before and after a merge
// request; a successful command alone is never treated as merged.
func PullRequestForBranch(ctx context.Context, repo, branch string) (PullRequest, error) {
	return pullRequestForBranch(ctx, repo, branch, gh)
}

func pullRequestForBranch(ctx context.Context, repo, branch string, run ghRunner) (PullRequest, error) {
	out, err := run(ctx, "pr", "view", branch, "--repo", repo, "--json", "number,url,state,mergedAt,mergeable,mergeableState,headRefOid,headRefName,baseRefOid,baseRefName,mergedBy,mergeCommit")
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "no pull requests found") || strings.Contains(strings.ToLower(err.Error()), "could not resolve to a pullrequest") {
			return PullRequest{}, &Error{Category: ForgeStatus, Err: fmt.Errorf("%w for branch %s: %v", ErrPullRequestNotFound, branch, err)}
		}
		return PullRequest{}, fmt.Errorf("view pull request for branch %s: %w", branch, forgeCallError(err))
	}
	pr, err := decodeViewedPullRequest(out)
	if err != nil {
		return PullRequest{}, forgeResponseError("parse pull request for branch %s", branch)
	}
	return pr, nil
}

// PullRequestForNumber resolves one pull request by its recorded GitHub number.
func PullRequestForNumber(ctx context.Context, repo string, number int) (PullRequest, error) {
	return pullRequestForNumber(ctx, repo, number, gh)
}

func pullRequestForNumber(ctx context.Context, repo string, number int, run ghRunner) (PullRequest, error) {
	if number <= 0 || strings.Count(repo, "/") != 1 {
		return PullRequest{}, &Error{Category: ForgeRequest, Err: fmt.Errorf("invalid GitHub repository or pull request")}
	}
	out, err := run(ctx, "api", fmt.Sprintf("repos/%s/pulls/%d", repo, number))
	if err != nil {
		if pullRequestMissing(err) {
			return PullRequest{}, &Error{Category: ForgeStatus, Err: fmt.Errorf("%w for pull request %d", ErrPullRequestNotFound, number)}
		}
		return PullRequest{}, fmt.Errorf("view pull request %d: %w", number, forgeCallError(err))
	}
	normalized, err := normalizePull(out)
	if err != nil {
		return PullRequest{}, err
	}
	pr, err := decodeViewedPullRequest(normalized)
	if err != nil {
		return PullRequest{}, forgeResponseError("parse pull request %d", number)
	}
	return pr, nil
}

func decodeViewedPullRequest(out []byte) (PullRequest, error) {
	var view struct {
		MergedBy       string     `json:"mergedBy"`
		MergeCommitSHA string     `json:"mergeCommit"`
		Number         int        `json:"number"`
		URL            string     `json:"url"`
		State          string     `json:"state"`
		MergedAt       *time.Time `json:"mergedAt"`
		Mergeable      string     `json:"mergeable"`
		MergeableState string     `json:"mergeableState"`
		HeadSHA        string     `json:"headRefOid"`
		HeadRef        string     `json:"headRefName"`
		BaseSHA        string     `json:"baseRefOid"`
		BaseRef        string     `json:"baseRefName"`
	}
	if err := json.Unmarshal(out, &view); err != nil || view.Number == 0 || view.URL == "" || view.State == "" || view.Mergeable == "" || view.HeadSHA == "" {
		return PullRequest{}, fmt.Errorf("incomplete pull request view")
	}
	return PullRequest{
		MergedBy: strings.TrimSpace(view.MergedBy), MergeCommitSHA: strings.TrimSpace(view.MergeCommitSHA),
		Number: view.Number, URL: view.URL, State: strings.ToLower(view.State),
		Mergeable: strings.ToUpper(view.Mergeable), MergeableState: strings.ToLower(strings.TrimSpace(view.MergeableState)),
		Merged:  view.MergedAt != nil,
		HeadSHA: strings.TrimSpace(view.HeadSHA), HeadRef: strings.TrimSpace(view.HeadRef),
		BaseSHA: strings.TrimSpace(view.BaseSHA), BaseRef: strings.TrimSpace(view.BaseRef),
	}, nil
}

func pullRequestMissing(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrPullRequestNotFound) {
		return true
	}
	detail := strings.ToLower(err.Error())
	return strings.Contains(detail, "status 404") || strings.Contains(detail, "http 404")
}

// MergePullRequest asks GitHub for a normal merge commit. Branch protections
// remain authoritative; Conveyor never forces or bypasses them.
func MergePullRequest(ctx context.Context, repo string, number int) error {
	return mergePullRequest(ctx, repo, number, gh)
}

// MergePullRequestWithCredential performs the workspace App write with an
// explicit per-call token.
func MergePullRequestWithCredential(ctx context.Context, repo string, number int, token string) error {
	return mergePullRequest(ctx, repo, number, ghWithTokenAndIdentity(token, "workspace GitHub App"))
}

// mergeMessageKey carries a typed per-call message without changing the credential boundary.
type mergeMessageKey struct{}

// WithMergeMessage binds operator attribution to one merge request (DEC-59).
func WithMergeMessage(ctx context.Context, message string) context.Context {
	return context.WithValue(ctx, mergeMessageKey{}, message)
}

// expectedHeadKey carries the reviewed head one merge request must land.
type expectedHeadKey struct{}

// WithExpectedHead binds the reviewed head the forge must merge, sent as the
// merge `sha` so a moved head is refused (DEC-64(5); component-submission-merge).
func WithExpectedHead(ctx context.Context, head string) context.Context {
	return context.WithValue(ctx, expectedHeadKey{}, strings.TrimSpace(head))
}

// ExpectedHead returns the head WithExpectedHead attached, or "".
func ExpectedHead(ctx context.Context) string {
	head, _ := ctx.Value(expectedHeadKey{}).(string)
	return head
}

// MergeRefused reports a definitive forge refusal of a merge request: GitHub
// answered 403, 405, 409 or 422. Transport failures, rate limits, and 5xx are
// not refusals; the merge may still have landed (DEC-64(6)).
func MergeRefused(err error) bool {
	var response *Error
	// R2 exception: a rate-limited 403 is categorised ForgeRateLimited and
	// stays unconfirmed, not refused; the merge may still land.
	if !errors.As(err, &response) || response.Category == ForgeRateLimited {
		return false
	}
	switch response.status {
	case http.StatusForbidden, http.StatusMethodNotAllowed, http.StatusConflict, http.StatusUnprocessableEntity:
		return true
	}
	return false
}

func mergePullRequest(ctx context.Context, repo string, number int, run ghRunner) error {
	args := []string{"pr", "merge", strconv.Itoa(number), "--repo", repo, "--merge"}
	if head, ok := ctx.Value(expectedHeadKey{}).(string); ok && head != "" {
		args = append(args, "--match-head-commit", head)
	}
	_, err := run(ctx, args...)
	if err != nil {
		return fmt.Errorf("merge pull request %s#%d: %w", repo, number, forgeCallError(err))
	}
	return nil
}

// ListReviewFeedback returns human-authored PR review bodies and inline
// comments for the task branch. The dispatcher deduplicates IDs in its event
// log before converting them to redirect interventions (DEC-8).
func ListReviewFeedback(ctx context.Context, repo, branch string, cursor ReviewCursor) (ReviewFeedbackPage, error) {
	return listReviewFeedback(ctx, repo, branch, cursor, gh)
}

func listReviewFeedback(ctx context.Context, repo, branch string, cursor ReviewCursor, run ghRunner) (ReviewFeedbackPage, error) {
	out, err := run(ctx, "pr", "view", branch, "--repo", repo, "--json", "number,state,mergedAt")
	if err != nil {
		return ReviewFeedbackPage{}, err
	}
	var view struct {
		Number   int        `json:"number"`
		State    string     `json:"state"`
		MergedAt *time.Time `json:"mergedAt"`
	}
	if err := json.Unmarshal(out, &view); err != nil {
		return ReviewFeedbackPage{}, fmt.Errorf("parse gh pr view: %w", err)
	}
	page := ReviewFeedbackPage{PR: view.Number, State: strings.ToLower(view.State), Cursor: cursor}
	if view.MergedAt != nil {
		page.State = "merged"
	}
	if page.State != "open" {
		return page, nil
	}
	owner, name, ok := strings.Cut(repo, "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return ReviewFeedbackPage{}, fmt.Errorf("invalid GitHub repository slug %q", repo)
	}
	const reviewsQuery = `query($owner:String!,$name:String!,$number:Int!,$after:String){repository(owner:$owner,name:$name){pullRequest(number:$number){reviews(first:100,after:$after){nodes{id body state submittedAt author{login}}pageInfo{hasNextPage endCursor}}}}}`
	reviewAfter := cursor.ReviewAfter
	feedback := []ReviewFeedback{}
	for {
		args := []string{"api", "graphql", "-f", "query=" + reviewsQuery, "-F", "owner=" + owner, "-F", "name=" + name, "-F", "number=" + strconv.Itoa(view.Number)}
		if reviewAfter != "" {
			args = append(args, "-f", "after="+reviewAfter)
		}
		reviewsOut, err := run(ctx, args...)
		if err != nil {
			return ReviewFeedbackPage{}, err
		}
		var reviews struct {
			Data struct {
				Repository struct {
					PullRequest struct {
						Reviews struct {
							Nodes []struct {
								ID          string     `json:"id"`
								Body        string     `json:"body"`
								State       string     `json:"state"`
								SubmittedAt *time.Time `json:"submittedAt"`
								Author      struct {
									Login string `json:"login"`
								} `json:"author"`
							} `json:"nodes"`
							PageInfo struct {
								HasNextPage bool   `json:"hasNextPage"`
								EndCursor   string `json:"endCursor"`
							} `json:"pageInfo"`
						} `json:"reviews"`
					} `json:"pullRequest"`
				} `json:"repository"`
			} `json:"data"`
		}
		if err := json.Unmarshal(reviewsOut, &reviews); err != nil {
			return ReviewFeedbackPage{}, fmt.Errorf("parse gh review page: %w", err)
		}
		connection := reviews.Data.Repository.PullRequest.Reviews
		for _, review := range connection.Nodes {
			if review.SubmittedAt != nil && review.State != "PENDING" && humanFeedback(review.Author.Login, review.Body) {
				feedback = append(feedback, ReviewFeedback{ID: "review:" + review.ID, Author: review.Author.Login, Body: review.Body, PR: view.Number})
			}
		}
		if connection.PageInfo.EndCursor != "" {
			reviewAfter = connection.PageInfo.EndCursor
			page.Cursor.ReviewAfter = reviewAfter
		}
		if !connection.PageInfo.HasNextPage {
			break
		}
	}
	endpoint := fmt.Sprintf("repos/%s/pulls/%d/comments?per_page=100", repo, view.Number)
	if !cursor.Since.IsZero() {
		endpoint += "&since=" + url.QueryEscape(cursor.Since.UTC().Format(time.RFC3339Nano))
	}
	inline, err := run(ctx, "api", endpoint, "--paginate", "--slurp")
	if err != nil {
		return ReviewFeedbackPage{}, err
	}
	type reviewComment struct {
		ID        int64     `json:"id"`
		Body      string    `json:"body"`
		CreatedAt time.Time `json:"created_at"`
		User      struct {
			Login string `json:"login"`
		} `json:"user"`
	}
	var commentPages [][]reviewComment
	if err := json.Unmarshal(inline, &commentPages); err != nil {
		return ReviewFeedbackPage{}, fmt.Errorf("parse gh review comments: %w", err)
	}
	for _, comments := range commentPages {
		for _, comment := range comments {
			if (cursor.Since.IsZero() || !comment.CreatedAt.Before(cursor.Since)) && humanFeedback(comment.User.Login, comment.Body) {
				feedback = append(feedback, ReviewFeedback{ID: fmt.Sprintf("comment:%d", comment.ID), Author: comment.User.Login, Body: comment.Body, PR: view.Number})
			}
		}
	}
	page.Feedback = feedback
	return page, nil
}

func humanFeedback(author, body string) bool {
	return strings.TrimSpace(body) != "" && !strings.HasSuffix(author, "[bot]") && !strings.Contains(body, reviewPublicationMarkerPrefix)
}

type ReviewPublication struct {
	Repo                   string
	Branch                 string
	TaskID                 string
	TaskLink               string
	ReviewWorkOrderID      string
	Verdict                string
	ReasonCode             string
	Summary                string
	Feedback               string
	ReviewedCommitSHA      string
	ReviewerModel          string
	ReviewerSession        string
	SameModelAsImplementer string
	ReviewRound            int
	ReviewSeat             int
	RequiredModel          string
	RequiredEffort         string
	ModelEnforcement       string
	History                []ReviewHistoryItem
	// StatusState is the aggregate state of the current review round: pending,
	// success, or failure. It is computed from the durable round-completed event
	// rather than from one panel seat's verdict.
	StatusState string
}

type ReviewHistoryItem struct {
	WorkOrderID     string
	Round           int
	Seat            int
	Verdict         string
	ReasonCode      string
	Summary         string
	Feedback        string
	ReviewerModel   string
	ResolutionState string
}

type ReviewPublicationResult struct {
	// CheckRunID is retained for wire/storage compatibility with historical
	// publications. Commit-status publications leave it zero.
	CheckRunID        int64
	CommentID         int64
	ReviewedCommitSHA string
}

func PublishReview(ctx context.Context, publication ReviewPublication) (ReviewPublicationResult, error) {
	return publishReview(ctx, publication, gh)
}

func publishReview(ctx context.Context, publication ReviewPublication, run ghRunner) (ReviewPublicationResult, error) {
	target, err := reviewTarget(ctx, publication.Repo, publication.Branch, run)
	if err != nil {
		return ReviewPublicationResult{}, err
	}
	if publication.ReviewedCommitSHA == "" {
		publication.ReviewedCommitSHA = target.HeadSHA
	}
	body := reviewPublicationBody(publication)
	if err = upsertReviewStatus(ctx, publication, target.URL, run); err != nil {
		return ReviewPublicationResult{}, err
	}
	commentID, err := upsertReviewComment(ctx, publication.Repo, target.Number, publication.TaskID, body, run)
	if err != nil {
		return ReviewPublicationResult{}, err
	}
	return ReviewPublicationResult{CommentID: commentID, ReviewedCommitSHA: publication.ReviewedCommitSHA}, nil
}

type reviewTargetResult struct {
	Number  int    `json:"number"`
	URL     string `json:"url"`
	HeadSHA string `json:"headRefOid"`
	BaseSHA string `json:"baseRefOid"`
}

type ReviewTarget struct {
	Number  int
	URL     string
	HeadSHA string
	BaseSHA string
}

func ReviewTargetForBranch(ctx context.Context, repo, branch string) (ReviewTarget, error) {
	target, err := reviewTarget(ctx, repo, branch, gh)
	return ReviewTarget{Number: target.Number, URL: target.URL, HeadSHA: target.HeadSHA, BaseSHA: target.BaseSHA}, err
}

func reviewTarget(ctx context.Context, repo, branch string, run ghRunner) (reviewTargetResult, error) {
	out, err := run(ctx, "pr", "view", branch, "--repo", repo, "--json", "number,url,headRefOid,baseRefOid")
	if err != nil {
		return reviewTargetResult{}, fmt.Errorf("resolve reviewed PR: %w", forgeCallError(err))
	}
	var target reviewTargetResult
	if err := json.Unmarshal(out, &target); err != nil || target.Number == 0 || target.URL == "" || target.HeadSHA == "" {
		return reviewTargetResult{}, forgeResponseError("parse reviewed PR target")
	}
	return target, nil
}

func upsertReviewStatus(ctx context.Context, publication ReviewPublication, targetURL string, run ghRunner) error {
	state := publication.StatusState
	if state == "" {
		state = "success"
		if publication.Verdict == "changes_requested" {
			state = "failure"
		}
	}
	if state != "pending" && state != "success" && state != "failure" {
		return fmt.Errorf("publish review status: invalid aggregate state %q", state)
	}
	description := map[string]string{
		"pending": "Waiting for the remaining independent review verdicts",
		"success": "Independent review approved this commit",
		"failure": "Independent review requested changes",
	}[state]
	endpoint := fmt.Sprintf("repos/%s/commits/%s/status", publication.Repo, publication.ReviewedCommitSHA)
	out, err := run(ctx, "api", endpoint)
	if err != nil {
		return fmt.Errorf("read review status: %w", forgeCallError(err))
	}
	var combined struct {
		Statuses []struct {
			State       string `json:"state"`
			Context     string `json:"context"`
			Description string `json:"description"`
			TargetURL   string `json:"target_url"`
		} `json:"statuses"`
	}
	if err := json.Unmarshal(out, &combined); err != nil {
		return forgeResponseError("parse review status: %v", err)
	}
	if combined.Statuses == nil {
		return forgeResponseError("parse review status: missing statuses")
	}
	for _, status := range combined.Statuses {
		if status.Context == ReviewStatusContext && status.State == state && status.Description == description && status.TargetURL == targetURL {
			return nil
		}
	}
	_, err = run(ctx, "api", "--method", "POST", "repos/"+publication.Repo+"/statuses/"+publication.ReviewedCommitSHA,
		"-f", "state="+state, "-f", "context="+ReviewStatusContext, "-f", "description="+description, "-f", "target_url="+targetURL)
	if err != nil {
		return fmt.Errorf("publish review status: %w", forgeCallError(err))
	}
	return nil
}

func upsertReviewComment(ctx context.Context, repo string, pr int, taskID, body string, run ghRunner) (int64, error) {
	out, err := run(ctx, "api", fmt.Sprintf("repos/%s/issues/%d/comments?per_page=100", repo, pr), "--paginate", "--slurp")
	if err != nil {
		return 0, fmt.Errorf("list review comments: %w", forgeCallError(err))
	}
	var pages [][]struct {
		ID   int64  `json:"id"`
		Body string `json:"body"`
	}
	if err := json.Unmarshal(out, &pages); err != nil {
		return 0, forgeResponseError("parse review comments: %v", err)
	}
	marker := reviewPublicationMarkerPrefix + "task=" + taskID + " -->"
	commentID := int64(0)
	for _, page := range pages {
		for _, comment := range page {
			if strings.Contains(comment.Body, marker) {
				commentID = comment.ID
				break
			}
		}
	}
	args := []string{"api", "--method", "POST", fmt.Sprintf("repos/%s/issues/%d/comments", repo, pr), "-f", "body=" + body}
	if commentID != 0 {
		args = []string{"api", "--method", "PATCH", fmt.Sprintf("repos/%s/issues/comments/%d", repo, commentID), "-f", "body=" + body}
	}
	out, err = run(ctx, args...)
	if err != nil {
		return 0, fmt.Errorf("publish review comment: %w", forgeCallError(err))
	}
	var result struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(out, &result); err != nil || result.ID == 0 {
		return 0, forgeResponseError("parse published review comment")
	}
	return result.ID, nil
}

// reviewPublicationBody renders the one review comment of a task for people
// who read the pull request. It shows the verdict, the summary, the reviewed
// commit, the reviewer model, and the task link. Requested changes appear only
// when the verdict asks for them, and earlier reviews fold away below. Queue
// and session details stay in Conveyor. The first line is the marker that
// finds the comment again, so a later review edits it in place.
func reviewPublicationBody(publication ReviewPublication) string {
	var body strings.Builder
	fmt.Fprintf(&body, "%stask=%s -->\n### Conveyor review: %s", reviewPublicationMarkerPrefix, publication.TaskID, reviewVerdictLabel(publication.Verdict))
	if place := reviewPlace(publication.ReviewRound, publication.ReviewSeat); place != "" {
		fmt.Fprintf(&body, " (%s)", place)
	}
	body.WriteString("\n\n")
	if summary := strings.TrimSpace(publication.Summary); summary != "" {
		body.WriteString(summary + "\n\n")
	}
	var facts []string
	if commit := shortCommit(publication.ReviewedCommitSHA); commit != "" {
		facts = append(facts, "Commit "+inlineCode(commit))
	}
	if model := strings.TrimSpace(publication.ReviewerModel); model != "" {
		facts = append(facts, "Reviewer "+inlineCode(model))
	}
	task := inlineCode(publication.TaskID)
	if publication.TaskLink != "" {
		task = "[" + task + "](" + publication.TaskLink + ")"
	}
	facts = append(facts, "Task "+task)
	body.WriteString(strings.Join(facts, " · "))
	if publication.Verdict != "approve" && strings.TrimSpace(publication.Feedback) != "" {
		fmt.Fprintf(&body, "\n\n### Changes requested\n\n%s", strings.TrimSpace(publication.Feedback))
	}
	var earlier []ReviewHistoryItem
	for _, item := range publication.History {
		if !isCurrentReview(item, publication) {
			earlier = append(earlier, item)
		}
	}
	if len(earlier) != 0 {
		fmt.Fprintf(&body, "\n\n<details><summary>Previous review rounds (%d)</summary>\n\n", len(earlier))
		for _, item := range earlier {
			place := reviewPlace(item.Round, item.Seat)
			if place == "" {
				place = "single review"
			}
			fmt.Fprintf(&body, "- **%s**, %s", reviewVerdictLabel(item.Verdict), place)
			if state := strings.TrimSpace(item.ResolutionState); state != "" {
				fmt.Fprintf(&body, " (%s)", state)
			}
			if summary := strings.TrimSpace(item.Summary); summary != "" {
				fmt.Fprintf(&body, ": %s", strings.Join(strings.Fields(summary), " "))
			}
			if feedback := strings.TrimSpace(item.Feedback); feedback != "" && item.Verdict != "approve" {
				fmt.Fprintf(&body, "\n\n  %s", strings.ReplaceAll(feedback, "\n", "\n  "))
			}
			body.WriteString("\n")
		}
		body.WriteString("\n</details>")
	}
	return body.String()
}

// isCurrentReview reports whether a history entry is the review that this
// comment already shows, so the comment never repeats its own feedback.
func isCurrentReview(item ReviewHistoryItem, publication ReviewPublication) bool {
	if item.WorkOrderID != "" && publication.ReviewWorkOrderID != "" {
		return item.WorkOrderID == publication.ReviewWorkOrderID
	}
	return item.Round == publication.ReviewRound && item.Seat == publication.ReviewSeat
}

// reviewVerdictLabel turns a stored verdict into the words a person reads.
func reviewVerdictLabel(verdict string) string {
	switch verdict {
	case "approve":
		return "Approved"
	case "changes_requested":
		return "Changes requested"
	}
	words := strings.TrimSpace(strings.ReplaceAll(verdict, "_", " "))
	if words == "" {
		return "Unknown"
	}
	return strings.ToUpper(words[:1]) + words[1:]
}

// reviewPlace names the round, and the seat when the round has more than one
// reviewer.
func reviewPlace(round, seat int) string {
	var parts []string
	if round > 0 {
		parts = append(parts, fmt.Sprintf("round %d", round))
	}
	if seat > 1 {
		parts = append(parts, fmt.Sprintf("seat %d", seat))
	}
	return strings.Join(parts, ", ")
}

// shortCommit keeps the first eight characters of a commit SHA, which is
// enough for a person to find the commit on GitHub.
func shortCommit(sha string) string {
	sha = strings.TrimSpace(sha)
	if len(sha) > 8 {
		return sha[:8]
	}
	return sha
}

// inlineCode puts text in a Markdown code span on one line. A backtick in the
// text would end the span early, so it becomes an apostrophe.
func inlineCode(text string) string {
	return "`" + strings.Join(strings.Fields(strings.ReplaceAll(text, "`", "'")), " ") + "`"
}

// ListReadyIssues polls a repo for issues carrying the ready label.
func ListReadyIssues(ctx context.Context, repo string) ([]Issue, error) {
	out, err := gh(ctx, "issue", "list",
		"--repo", repo,
		"--label", ReadyLabel,
		"--state", "open",
		"--json", "number,title,body,url")
	if err != nil {
		return nil, err
	}
	var issues []Issue
	if err := json.Unmarshal(out, &issues); err != nil {
		return nil, fmt.Errorf("parse gh issue list: %w", err)
	}
	return issues, nil
}

// MarkIssueDispatched durably claims an issue before it is enqueued. The
// label is maintained by Conveyor so scratch repositories need no manual
// label setup beyond conveyor:ready.
func MarkIssueDispatched(ctx context.Context, repo string, number int, taskID string) error {
	return markIssueDispatched(ctx, repo, number, taskID, gh)
}

type ghRunner func(context.Context, ...string) ([]byte, error)

func markIssueDispatched(ctx context.Context, repo string, number int, taskID string, run ghRunner) error {
	if _, err := run(ctx, "label", "create", DispatchedLabel,
		"--repo", repo,
		"--color", "1D76DB",
		"--description", "Claimed by Conveyor for dispatch",
		"--force"); err != nil {
		return fmt.Errorf("ensure %s label: %w", DispatchedLabel, err)
	}
	if _, err := run(ctx, "issue", "edit", strconv.Itoa(number),
		"--repo", repo,
		"--remove-label", ReadyLabel,
		"--add-label", DispatchedLabel); err != nil {
		return fmt.Errorf("move issue labels: %w", err)
	}
	_, _ = run(ctx, "issue", "comment", strconv.Itoa(number),
		"--repo", repo,
		"--body", fmt.Sprintf("<!-- conveyor:dispatched -->\nConveyor accepted this issue as task `%s`.", taskID))
	// The label transition is the deduplication boundary. The comment is
	// audit-friendly, but its failure must not suppress dispatch after the
	// ready label has already been removed.
	return nil
}

// OpenPR pushes the task branch and opens a PR against base. The PR
// body records provenance (task ID, source issue) for the audit chain.
func OpenPR(ctx context.Context, worktreeDir, repo, branch, base, title, body string) (string, error) {
	return openPR(ctx, worktreeDir, repo, branch, base, title, body, run, gh)
}

// OpenPRForBranch trusts the operator-owned agent to have pushed branch. It
// creates or reuses the PR without requiring Conveyor to own a worktree
// (component-git-delivery).
func OpenPRForBranch(ctx context.Context, repo, branch, base, title, body string) (string, error) {
	return openPRForBranch(ctx, repo, branch, base, title, body, gh)
}

// OpenPRForBranchWithCredential opens or reconciles a task PR under the
// executing user's explicit token.
func OpenPRForBranchWithCredential(ctx context.Context, repo, branch, base, title, body, token string) (string, error) {
	return openPRForBranch(ctx, repo, branch, base, title, body, ghWithTokenAndIdentity(token, "executing user forge token"))
}

func openPRForBranch(ctx context.Context, repo, branch, base, title, body string, runGH ghRunner) (string, error) {
	body = reconcilePullRequestBody("", body)
	existing, err := runGH(ctx, "pr", "list", "--repo", repo, "--head", branch, "--state", "open", "--json", "url", "--jq", ".[0].url")
	if err != nil {
		return "", fmt.Errorf("find existing PR: %w", forgeCallError(err))
	}
	if value := strings.TrimSpace(string(existing)); value != "" {
		current, viewErr := runGH(ctx, "pr", "view", branch, "--repo", repo, "--json", "body", "--jq", ".body")
		if viewErr != nil {
			return "", fmt.Errorf("read existing PR body: %w", forgeCallError(viewErr))
		}
		if _, err = runGH(ctx, "pr", "edit", branch, "--repo", repo, "--body", reconcilePullRequestBody(string(current), body)); err != nil {
			return "", fmt.Errorf("update existing PR body: %w", forgeCallError(err))
		}
		return value, nil
	}
	out, err := runGH(ctx, "pr", "create", "--repo", repo, "--head", branch, "--base", base, "--title", title, "--body", body)
	if err != nil {
		return "", forgeCallError(err)
	}
	return strings.TrimSpace(string(out)), nil
}

func DiffForBranch(ctx context.Context, repo, branch string) (string, error) {
	out, err := gh(ctx, "pr", "diff", branch, "--repo", repo)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// PullRequestDescriptionForBranch returns the body of the open pull request
// for branch without mutating the pull request.
func PullRequestDescriptionForBranch(ctx context.Context, repo, branch string) (string, error) {
	return pullRequestDescriptionForBranch(ctx, repo, branch, gh)
}

func pullRequestDescriptionForBranch(ctx context.Context, repo, branch string, run ghRunner) (string, error) {
	out, err := run(ctx, "pr", "view", branch, "--repo", repo, "--json", "body", "--jq", ".body")
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// CompareChangedPaths reads files only from the first comparison page. GitHub
// paginates commits, not files, and caps files at 300 without a total count.
// The conservative policy rejects that ambiguous boundary (req-delivery-and-forge
// REQ-5; component-git-delivery; approved task 260909-1c19b5 plan v4).
func CompareChangedPaths(ctx context.Context, repo, base, head string) ([]string, error) {
	return compareChangedPaths(ctx, repo, base, head, gh)
}

func compareChangedPaths(ctx context.Context, repo, base, head string, run ghRunner) ([]string, error) {
	if strings.TrimSpace(head) == "" || strings.TrimSpace(base) == "" {
		return nil, fmt.Errorf("compare head %q: base and head SHA are required", head)
	}
	raw, err := runCompare(ctx, run, compareEndpoint(repo, base, head))
	if err != nil {
		return nil, fmt.Errorf("compare head %s: %w", head, forgeCallError(err))
	}
	var comparison struct {
		Files json.RawMessage `json:"files"`
	}
	if json.Unmarshal(raw, &comparison) != nil || len(comparison.Files) == 0 || comparison.Files[0] != '[' {
		return nil, fmt.Errorf("compare head %s: %w", head, forgeResponseError("missing or malformed files array"))
	}
	var files []struct {
		Filename string `json:"filename"`
	}
	if json.Unmarshal(comparison.Files, &files) != nil {
		return nil, fmt.Errorf("compare head %s: %w", head, forgeResponseError("malformed files array"))
	}
	if len(files) >= 300 {
		return nil, fmt.Errorf("compare head %s: %w", head, forgeResponseError("files count %d reaches GitHub's 300-file limit; completeness cannot be established", len(files)))
	}
	paths := make([]string, 0, len(files))
	for _, file := range files {
		name := file.Filename
		if name == "" || name == "." || strings.HasPrefix(name, "/") || strings.ContainsAny(name, "\\\x00") || path.Clean(name) != name || name == ".." || strings.HasPrefix(name, "../") {
			return nil, fmt.Errorf("compare head %s: %w", head, forgeResponseError("invalid repository-relative filename"))
		}
		paths = append(paths, name)
	}
	return paths, nil
}

// compareEndpoint is the one comparison request that both the changed-path
// and the changed-file readers make, so one operation can share its answer.
func compareEndpoint(repo, base, head string) string {
	return "repos/" + repo + "/compare/" + url.PathEscape(base) + "..." + url.PathEscape(head) + "?per_page=100&page=1"
}

type compareCacheKey struct{}

// compareCache keeps the comparison answers of one operation, so reading a
// commit pair's paths and then its files costs one GitHub request. A commit
// pair's comparison never changes, and the cache lives only as long as the
// operation's context.
type compareCache struct {
	mu  sync.Mutex
	raw map[string][]byte
}

func (c *compareCache) get(endpoint string) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	raw, ok := c.raw[endpoint]
	return raw, ok
}

func (c *compareCache) put(endpoint string, raw []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.raw[endpoint] = raw
}

// WithCompareCache returns a context whose comparison reads share one answer
// per commit pair. A context that already has a cache keeps it.
func WithCompareCache(ctx context.Context) context.Context {
	if _, ok := ctx.Value(compareCacheKey{}).(*compareCache); ok {
		return ctx
	}
	return context.WithValue(ctx, compareCacheKey{}, &compareCache{raw: map[string][]byte{}})
}

// runCompare makes a comparison request, or answers it from the operation's
// cache. Only a successful answer is kept.
func runCompare(ctx context.Context, run ghRunner, endpoint string) ([]byte, error) {
	cache, _ := ctx.Value(compareCacheKey{}).(*compareCache)
	if cache != nil {
		if raw, ok := cache.get(endpoint); ok {
			return raw, nil
		}
	}
	raw, err := run(ctx, "api", endpoint)
	if err == nil && cache != nil {
		cache.put(endpoint, raw)
	}
	return raw, err
}

// CompareChangedFiles reads every changed file of base...head with its old
// name and line counts, through the endpoint CompareChangedPaths calls. A list
// that reaches GitHub's file limit, a file without its counts, or a rename
// without its old name is an error, so a caller never reads a missing count
// as zero. The counts come from GitHub's per-file totals, which it states
// even when it leaves a large patch out.
func CompareChangedFiles(ctx context.Context, repo, base, head string) ([]riskpolicy.FileLines, error) {
	return compareChangedFiles(ctx, repo, base, head, gh)
}

func compareChangedFiles(ctx context.Context, repo, base, head string, run ghRunner) ([]riskpolicy.FileLines, error) {
	if strings.TrimSpace(head) == "" || strings.TrimSpace(base) == "" {
		return nil, fmt.Errorf("compare head %q: base and head SHA are required", head)
	}
	raw, err := runCompare(ctx, run, compareEndpoint(repo, base, head))
	if err != nil {
		return nil, fmt.Errorf("compare head %s: %w", head, forgeCallError(err))
	}
	return parseChangedFiles(raw, head)
}

// CachedChangedFiles reads the changed files of base...head from a
// comparison that this operation already fetched, and makes no request.
// found is false when the operation has no such comparison.
func CachedChangedFiles(ctx context.Context, repo, base, head string) (files []riskpolicy.FileLines, found bool, err error) {
	cache, _ := ctx.Value(compareCacheKey{}).(*compareCache)
	if cache == nil || strings.TrimSpace(base) == "" || strings.TrimSpace(head) == "" {
		return nil, false, nil
	}
	raw, ok := cache.get(compareEndpoint(repo, base, head))
	if !ok {
		return nil, false, nil
	}
	files, err = parseChangedFiles(raw, head)
	return files, true, err
}

func parseChangedFiles(raw []byte, head string) ([]riskpolicy.FileLines, error) {
	var comparison struct {
		Files *[]comparedFile `json:"files"`
	}
	if json.Unmarshal(raw, &comparison) != nil || comparison.Files == nil {
		return nil, fmt.Errorf("compare head %s: %w", head, forgeResponseError("missing or malformed files array"))
	}
	if len(*comparison.Files) >= compareFileLimit {
		return nil, fmt.Errorf("compare head %s: %w", head, forgeResponseError("files count %d reaches GitHub's %d-file limit; completeness cannot be established", len(*comparison.Files), compareFileLimit))
	}
	// The names decide which path rules apply, so a bad name, a repeated
	// name, or a rename without its old name fails the whole list. A count
	// GitHub left out stays unknown on that file alone, and only a line
	// threshold needs it.
	seen := make(map[string]bool, len(*comparison.Files))
	files := make([]riskpolicy.FileLines, 0, len(*comparison.Files))
	for _, file := range *comparison.Files {
		if seen[file.Filename] || !repositoryPath(file.Filename) || (file.PreviousFilename != "" && !repositoryPath(file.PreviousFilename)) ||
			strings.Contains(file.Filename, "\\") || strings.Contains(file.PreviousFilename, "\\") {
			return nil, fmt.Errorf("compare head %s: %w", head, forgeResponseError("invalid or repeated repository-relative filename"))
		}
		if (file.Status == "renamed" || file.Status == "copied") && file.PreviousFilename == "" {
			return nil, fmt.Errorf("compare head %s: %w", head, forgeResponseError("a renamed file has no old name"))
		}
		seen[file.Filename] = true
		entry := riskpolicy.FileLines{Path: file.Filename}
		if file.Additions != nil {
			additions := *file.Additions
			entry.Additions = &additions
		}
		if file.Deletions != nil {
			deletions := *file.Deletions
			entry.Deletions = &deletions
		}
		if file.PreviousFilename != file.Filename {
			entry.PreviousPath = file.PreviousFilename
		}
		files = append(files, entry)
	}
	return files, nil
}

// CompareAncestryResult is the part of GitHub's comparison of base with head
// that states their ancestry: status is ahead, behind, identical, or
// diverged, and BehindBy counts the commits of base that head lacks.
type CompareAncestryResult struct {
	Status   string `json:"status"`
	AheadBy  int    `json:"ahead_by"`
	BehindBy int    `json:"behind_by"`
}

// CompareAncestry reads GitHub's comparison of base with head through the
// endpoint CompareChangedPaths calls and returns its status and counts. A
// submission reads it to learn whether the judged head is an ancestor of the
// submitted head (feature-delta-review-rounds DR-3; component-git-delivery).
func CompareAncestry(ctx context.Context, repo, base, head string) (CompareAncestryResult, error) {
	return compareAncestry(ctx, repo, base, head, gh)
}

func compareAncestry(ctx context.Context, repo, base, head string, run ghRunner) (CompareAncestryResult, error) {
	result, _, err := compareCommits(ctx, repo, base, head, 0, run)
	return result, err
}

// MaxArrivedCommits bounds the commits that one CompareArrived request lists.
const MaxArrivedCommits = 100

// CompareArrivedResult is GitHub's comparison of base with head with the
// commits that head holds and base lacks. Commits lists at most the bound
// that the caller asked for; Complete is true only when it lists every such
// commit, so a partial list proves each listed commit and nothing about the
// others (component-production-feedback invariant 14).
type CompareArrivedResult struct {
	CompareAncestryResult
	Commits  []string
	Complete bool
}

// CompareArrived reads GitHub's comparison of base with head through the
// endpoint CompareAncestry calls, in one request, and also lists up to limit
// of the commits that arrived in head (feature-production-feedback-live FB-3;
// component-git-delivery). Each listed commit is a full lower-case commit ID.
func CompareArrived(ctx context.Context, repo, base, head string, limit int) (CompareArrivedResult, error) {
	return compareArrived(ctx, repo, base, head, limit, gh)
}

func compareArrived(ctx context.Context, repo, base, head string, limit int, run ghRunner) (CompareArrivedResult, error) {
	limit = min(max(limit, 1), MaxArrivedCommits)
	result, commits, err := compareCommits(ctx, repo, base, head, limit, run)
	if err != nil {
		return CompareArrivedResult{}, err
	}
	arrived := CompareArrivedResult{CompareAncestryResult: result, Commits: commits}
	arrived.Complete = (result.Status == "ahead" || result.Status == "identical") && len(commits) == result.AheadBy
	return arrived, nil
}

// compareCommits reads one page of GitHub's comparison of base with head.
// With arrived 0 it asks for one commit and decodes none, which is the
// ancestry-only read that review submission uses. Otherwise it asks for that
// many commits on the first page and decodes each commit ID.
func compareCommits(ctx context.Context, repo, base, head string, arrived int, run ghRunner) (CompareAncestryResult, []string, error) {
	if strings.TrimSpace(head) == "" || strings.TrimSpace(base) == "" {
		return CompareAncestryResult{}, nil, fmt.Errorf("compare ancestry of %q: base and head SHA are required", head)
	}
	perPage := 1
	if arrived > 0 {
		perPage = arrived
	}
	raw, err := run(ctx, "api", "repos/"+repo+"/compare/"+url.PathEscape(base)+"..."+url.PathEscape(head)+"?per_page="+strconv.Itoa(perPage)+"&page=1")
	if err != nil {
		return CompareAncestryResult{}, nil, fmt.Errorf("compare ancestry of %s: %w", head, forgeCallError(err))
	}
	var comparison struct {
		Status   *string `json:"status"`
		AheadBy  *int    `json:"ahead_by"`
		BehindBy *int    `json:"behind_by"`
		Commits  []struct {
			SHA string `json:"sha"`
		} `json:"commits"`
	}
	if json.Unmarshal(raw, &comparison) != nil || comparison.Status == nil || comparison.AheadBy == nil || comparison.BehindBy == nil || *comparison.AheadBy < 0 || *comparison.BehindBy < 0 {
		return CompareAncestryResult{}, nil, fmt.Errorf("compare ancestry of %s: %w", head, forgeResponseError("missing or malformed status, ahead_by, or behind_by"))
	}
	switch *comparison.Status {
	case "ahead", "behind", "identical", "diverged":
	default:
		return CompareAncestryResult{}, nil, fmt.Errorf("compare ancestry of %s: %w", head, forgeResponseError("unknown comparison status"))
	}
	result := CompareAncestryResult{Status: *comparison.Status, AheadBy: *comparison.AheadBy, BehindBy: *comparison.BehindBy}
	if arrived == 0 {
		return result, nil, nil
	}
	if len(comparison.Commits) > arrived {
		return CompareAncestryResult{}, nil, fmt.Errorf("compare ancestry of %s: %w", head, forgeResponseError("more commits than the page holds"))
	}
	commits := make([]string, 0, len(comparison.Commits))
	for _, commit := range comparison.Commits {
		sha := strings.ToLower(commit.SHA)
		if !fullCommitID(sha) {
			return CompareAncestryResult{}, nil, fmt.Errorf("compare ancestry of %s: %w", head, forgeResponseError("malformed commit ID"))
		}
		commits = append(commits, sha)
	}
	return result, commits, nil
}

// ErrCommitNotFound marks a commit read that GitHub answers with no such
// commit, tag, or branch in the repository.
var ErrCommitNotFound = errors.New("commit not found")

// CommitNotFoundError is the failure ReadCommit returns for a ref that the
// repository does not hold. Forge stubs use it to answer the same way.
func CommitNotFoundError(ref string) error {
	return &Error{Category: ForgeStatus, status: http.StatusNotFound, Err: fmt.Errorf("%w: %s", ErrCommitNotFound, ref)}
}

// provesMissingRef reports whether a 422 from a commit read carries GitHub's
// message for a commit or ref the repository does not hold, such as "No
// commit found for SHA: ..." or "No commit found for the ref ...". An empty,
// unparsed, or other message proves nothing.
func provesMissingRef(err error) bool {
	_, message, found := strings.Cut(err.Error(), "GitHub REST status 422: ")
	return found && strings.HasPrefix(strings.ToLower(strings.TrimSpace(message)), "no commit found for")
}

func fullCommitID(sha string) bool {
	return len(sha) == 40 && strings.Trim(sha, "0123456789abcdef") == ""
}

// ReadCommit returns the full commit ID that ref names in the repository,
// through repos/{repository}/commits/{ref} (component-production-feedback
// invariant 9; DEC-149(4)). ref is a commit ID, heads/<branch>, or
// refs/tags/<tag>, and it is escaped as one path segment. GitHub answers
// refs/tags/<tag> with the commit that an annotated or a lightweight tag
// points to. A ref the repository does not hold answers ErrCommitNotFound.
// GitHub also answers 404 for a repository the token cannot read, so a 404
// proves absence only when a read of the repository itself succeeds.
// Otherwise the answer is a permission failure, which proves neither absence
// nor uniqueness.
func ReadCommit(ctx context.Context, repo, ref string) (string, error) {
	return readCommit(ctx, repo, ref, gh)
}

func readCommit(ctx context.Context, repo, ref string, run ghRunner) (string, error) {
	if strings.TrimSpace(repo) == "" || strings.TrimSpace(ref) == "" {
		return "", &Error{Category: ForgeRequest, Err: errors.New("a commit read needs a repository and a ref")}
	}
	raw, err := run(ctx, "api", "repos/"+repo+"/commits/"+url.PathEscape(ref))
	if err != nil {
		failure := forgeCallError(err)
		switch HTTPStatus(failure) {
		case http.StatusUnprocessableEntity:
			// GitHub also answers 422 for validation and abuse protection, so
			// only its no-commit message proves that a readable repository
			// holds no such commit or ref. Every other 422, a rate-limited
			// one included, stays a categorized failure with its retry time.
			if ErrorCategory(failure) == ForgeStatus && provesMissingRef(failure) {
				return "", CommitNotFoundError(ref)
			}
		case http.StatusNotFound:
			if _, repoErr := run(ctx, "api", "repos/"+repo); repoErr != nil {
				repoFailure := forgeCallError(repoErr)
				if HTTPStatus(repoFailure) == http.StatusNotFound {
					return "", &Error{Category: ForgePermission, status: http.StatusNotFound, Err: errors.New("read commit: the repository is missing or the token cannot read it")}
				}
				return "", fmt.Errorf("read commit: %w", repoFailure)
			}
			return "", CommitNotFoundError(ref)
		}
		return "", fmt.Errorf("read commit: %w", failure)
	}
	var commit struct {
		SHA string `json:"sha"`
	}
	sha := ""
	if json.Unmarshal(raw, &commit) == nil {
		sha = strings.ToLower(commit.SHA)
	}
	if !fullCommitID(sha) {
		return "", fmt.Errorf("read commit: %w", forgeResponseError("missing or malformed commit ID"))
	}
	return sha, nil
}

// LineChange is GitHub's answer to one line read (component-feedback-reports
// invariant 12; DEC-149(4)). FileFound is false when the commit holds no file
// at the path, and then Commit and PullRequests are empty. Otherwise Commit
// is the full ID of the commit that last changed the line, and PullRequests
// holds the numbers of the merged pull requests of the same repository that
// GitHub lists for that commit, in ascending order.
type LineChange struct {
	FileFound    bool
	Commit       string
	PullRequests []int
	// RetryAt is the time GitHub allows the next request when the response
	// that answered stated one (lineChangeRetryAt): a found file and a
	// missing file alike. The answer is complete and is kept; the caller
	// sends nothing more before that time. It is zero when the response
	// stated no time.
	RetryAt time.Time
}

// LineChangePullRequests is the most pull requests the line read asks GitHub
// to list for the changing commit. A commit that GitHub lists with more is a
// partial answer, and the read fails rather than answer from part of the list.
const LineChangePullRequests = 100

// lineChangeQuery asks, at one commit, whether the file exists and which
// commit last changed each range of its lines, with the pull requests GitHub
// lists for each such commit. It asks for no file content. The commit is
// selected twice under two aliases in the one request: Commit.blame is
// non-null, so a blame error, such as the one for a path the commit does not
// hold, nulls only the blamed alias, and the file member of the commit alias
// still states whether the file exists.
const lineChangeQuery = `query($owner:String!,$name:String!,$oid:GitObjectID!,$path:String!){repository(owner:$owner,name:$name){commit:object(oid:$oid){__typename ... on Commit{file(path:$path){path}}} blamed:object(oid:$oid){... on Commit{blame(path:$path){ranges{startingLine endingLine commit{oid associatedPullRequests(first:100){pageInfo{hasNextPage} nodes{number merged baseRepository{nameWithOwner}}}}}}}}}}`

// ReadLineChange asks GitHub, in one GraphQL request, which commit last
// changed one line of one file as of a full commit ID, and which merged pull
// requests of the repository GitHub lists for that commit
// (component-feedback-reports invariant 12; component-git-delivery;
// DEC-149(4); DEC-59(3)). conveyord runs no git command for it. A file the
// commit does not hold answers FileFound false. Every other outcome that is
// not a complete answer is a failure of the existing categories: a GraphQL
// errors member, an unreadable repository, a commit GitHub does not find
// (ErrCommitNotFound), no blame range that holds the line, a pull request
// list without its page information or with more than one page, and a
// malformed answer. A RATE_LIMITED error decides the outcome before any
// other check. Whatever the read returns carries the retry time its
// response stated: LineChange.RetryAt on an answer, StatedRetryAt on a
// failure.
func ReadLineChange(ctx context.Context, repo, commit, path string, line int) (LineChange, error) {
	return readLineChange(ctx, repo, commit, path, line, gh)
}

type lineChangeError struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Path    []any  `json:"path"`
}

// missingFileError reports whether a GraphQL error identifies a path that
// the commit does not hold: a NOT_FOUND error at the file member of the
// commit alias, or a NOT_FOUND error at the blame of the blamed alias. Any
// other error, such as RATE_LIMITED, FORBIDDEN, or SERVICE_UNAVAILABLE at
// either alias, proves nothing about the file and keeps its forge category
// (component-feedback-reports invariant 12).
func (e lineChangeError) missingFileError() bool {
	if !strings.EqualFold(e.Type, "NOT_FOUND") || len(e.Path) != 3 || e.Path[0] != "repository" {
		return false
	}
	return (e.Path[1] == "commit" && e.Path[2] == "file") || (e.Path[1] == "blamed" && e.Path[2] == "blame")
}

// lineChangeFailure maps GraphQL errors other than a rate limit to the
// existing categories; lineChangeRateLimited decides a rate limit first. No
// message text is kept, so no answer text reaches a caller or a log.
func lineChangeFailure(errs []lineChangeError) error {
	category := ForgeResponse
	for _, e := range errs {
		switch strings.ToUpper(e.Type) {
		case "FORBIDDEN", "NOT_FOUND":
			category = ForgePermission
		}
	}
	return &Error{Category: category, Err: fmt.Errorf("read line change: GitHub answered %d GraphQL errors", len(errs))}
}

// lineChangeRateLimited reports whether a GraphQL answer holds a
// RATE_LIMITED error. It reads only the errors member, each error on its
// own, so that no shape of the data member, and no malformed sibling error,
// hides a rate limit GitHub stated.
func lineChangeRateLimited(raw []byte) bool {
	var answer struct {
		Errors []json.RawMessage `json:"errors"`
	}
	if json.Unmarshal(raw, &answer) != nil {
		return false
	}
	for _, item := range answer.Errors {
		var e struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(item, &e) == nil && strings.EqualFold(strings.TrimSpace(e.Type), "RATE_LIMITED") {
			return true
		}
	}
	return false
}

// lineChangeRange is one blame range as GitHub answers it. Every member is a
// pointer so that a missing or null member differs from a zero value.
type lineChangeRange struct {
	StartingLine *int `json:"startingLine"`
	EndingLine   *int `json:"endingLine"`
	Commit       *struct {
		OID                    *string `json:"oid"`
		AssociatedPullRequests *struct {
			PageInfo *struct {
				HasNextPage *bool `json:"hasNextPage"`
			} `json:"pageInfo"`
			Nodes *[]*struct {
				Number         *int  `json:"number"`
				Merged         *bool `json:"merged"`
				BaseRepository *struct {
					NameWithOwner *string `json:"nameWithOwner"`
				} `json:"baseRepository"`
			} `json:"nodes"`
		} `json:"associatedPullRequests"`
	} `json:"commit"`
}

// lineChangeSlug reports whether text is exactly one owner/name slug of the
// characters GitHub allows, with no space, quote, or further slash.
func lineChangeSlug(text string) bool {
	owner, name, found := strings.Cut(text, "/")
	part := func(p string) bool {
		if p == "" {
			return false
		}
		for _, r := range p {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.') {
				return false
			}
		}
		return true
	}
	return found && part(owner) && part(name)
}

// rawPresent reports whether a JSON member was present, and whether it was
// JSON null.
func rawPresent(raw json.RawMessage) (present, null bool) {
	trimmed := strings.TrimSpace(string(raw))
	return trimmed != "", trimmed == "null"
}

// rawObject reports whether a JSON member is an object.
func rawObject(raw json.RawMessage) bool {
	return strings.HasPrefix(strings.TrimSpace(string(raw)), "{")
}

func readLineChange(ctx context.Context, repo, commit, path string, line int, run ghRunner) (LineChange, error) {
	change, signals, err := askLineChange(ctx, repo, commit, path, line, run)
	return withLineChangeRetry(change, err, signals)
}

// lineChangeRetryAt is the one retry time of a line-read response, worked
// out from its signals before the outcome is used: the latest time that
// Retry-After states, and that X-RateLimit-Reset states when the response
// is a rate limit (a rate-limited status, whether or not its body could be
// read, or a RATE_LIMITED error) or states that
// no request is left (X-RateLimit-Remaining 0). A reset beside requests left
// is not a wait. It is zero when the response stated no time, and then a
// rate-limited caller applies its own fallback.
func lineChangeRetryAt(signals graphqlEnvelope, rateLimited bool) time.Time {
	at := signals.RetryAfter
	if rateLimited || signals.RemainingZero {
		at = laterTime(at, signals.Reset)
	}
	return at
}

// withLineChangeRetry is the one place that attaches the retry time to what
// the line read returns: a found file, a missing file, and every failure.
// Every return of readLineChange goes through it.
func withLineChangeRetry(change LineChange, err error, signals graphqlEnvelope) (LineChange, error) {
	if err != nil {
		return LineChange{}, withStatedRetry(err, signals)
	}
	change.RetryAt = lineChangeRetryAt(signals, false)
	return change, nil
}

// withStatedRetry attaches to a failure of an enveloped read the category
// its response's status decided and the retry time that response stated.
// The line read and the commit proof share it.
func withStatedRetry(err error, signals graphqlEnvelope) error {
	err = forgeCallError(err)
	var failure *Error
	errors.As(err, &failure)
	// A refused status decides the category by itself, from the status
	// line and headers taken before the body was read. So a body that
	// cannot be read or is cut short does not turn a rate limit, a
	// permission refusal, or a status failure into a malformed answer,
	// and a rate limit keeps its reset or the caller's fallback.
	category, status := failure.Category, failure.status
	if signals.Category != "" {
		category, status = signals.Category, signals.Status
	}
	// When a response arrived, its retry time comes from the signals
	// alone, each read on its own and bounded, and never from the time
	// the shared transport worked out for other callers, which reads the
	// headers more loosely. Only a failure with no response, such as a
	// stub's, keeps the time it carries.
	retryAt := failure.RetryAt
	if signals.Received {
		retryAt = lineChangeRetryAt(signals, category == ForgeRateLimited)
	}
	if category == failure.Category && retryAt.Equal(failure.RetryAt) {
		return err
	}
	return &Error{Category: category, status: status, RetryAt: retryAt, Err: err}
}

// CommitProof is GitHub's answer to one exact commit read
// (ProveCommit). Commit is the full commit ID GitHub answered, in lower
// case. RetryAt is the time GitHub allows the next request when the
// response stated one (lineChangeRetryAt), and zero otherwise.
type CommitProof struct {
	Commit  string
	RetryAt time.Time
}

// ProveCommit reads one full commit ID in a repository with exactly one
// request to repos/{repository}/commits/{commit}, through the workspace App
// token bound in ctx (component-production-feedback invariants 8 and 9;
// DEC-149(4)). It is the proof mode of ReadCommit: it reads no repository
// to tell a missing commit from missing access, so a 404 or a 422 is a
// forge_status failure that proves nothing. It follows no redirect: a 3xx
// of any kind is a forge_status failure with its stated retry time, so no
// other repository can answer for the one asked. The request is never sent
// a second time (restFirstResponse). A malformed or missing commit
// ID in a successful answer is a forge_response failure. Whatever it
// returns carries the retry time its response stated: CommitProof.RetryAt
// on an answer, StatedRetryAt on a failure, including a refused status
// whose body could not be read. The caller compares Commit with the commit
// it asked for. ReadCommit is unchanged.
func ProveCommit(ctx context.Context, repo, commit string) (CommitProof, error) {
	return proveCommit(ctx, repo, commit, gh)
}

func proveCommit(ctx context.Context, repo, commit string, run ghRunner) (CommitProof, error) {
	if !lineChangeSlug(repo) || !fullCommitID(commit) {
		return CommitProof{}, &Error{Category: ForgeRequest, Err: errors.New("a commit proof needs a repository slug and a full commit ID")}
	}
	// One request, answered by the first response: a redirect to another
	// repository is a forge_status failure that proves nothing, never an
	// answer from that repository.
	enveloped, err := run(ctx, "api", "repos/"+repo+"/commits/"+commit, graphqlRetryEnvelope, restFirstResponse)
	var signals graphqlEnvelope
	if len(enveloped) > 0 && json.Unmarshal(enveloped, &signals) != nil {
		signals = graphqlEnvelope{}
		if err == nil {
			err = forgeResponseError("prove commit: malformed answer")
		}
	}
	if err != nil {
		return CommitProof{}, withStatedRetry(fmt.Errorf("prove commit: %w", forgeCallError(err)), signals)
	}
	retryAt := lineChangeRetryAt(signals, false)
	var answer struct {
		SHA string `json:"sha"`
	}
	sha := ""
	if json.Unmarshal(signals.Body, &answer) == nil {
		sha = strings.ToLower(answer.SHA)
	}
	if !fullCommitID(sha) {
		return CommitProof{}, &Error{Category: ForgeResponse, RetryAt: retryAt, Err: errors.New("prove commit: missing or malformed commit ID")}
	}
	return CommitProof{Commit: sha, RetryAt: retryAt}, nil
}

// askLineChange sends the one query and interprets its answer. It returns
// the retry signals of the response that answered, empty when there was
// none, and leaves the retry time to withLineChangeRetry.
func askLineChange(ctx context.Context, repo, commit, path string, line int, run ghRunner) (LineChange, graphqlEnvelope, error) {
	owner, name, ok := strings.Cut(strings.TrimSpace(repo), "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") || !fullCommitID(commit) || path == "" || line < 1 {
		return LineChange{}, graphqlEnvelope{}, &Error{Category: ForgeRequest, Err: errors.New("a line read needs a repository slug, a full commit ID, a path, and a line")}
	}
	// The one query asks for GitHub's retry signals beside the body: an HTTP
	// 200 answer can still be a rate limit or state that no request is left,
	// and only its headers state when GitHub allows the next request. The
	// envelope also comes back beside the error of a refused status.
	enveloped, err := run(ctx, "api", "graphql", graphqlRetryEnvelope, "-f", "query="+lineChangeQuery, "-f", "owner="+owner, "-f", "name="+name, "-f", "oid="+commit, "-f", "path="+path)
	var signals graphqlEnvelope
	if len(enveloped) > 0 && json.Unmarshal(enveloped, &signals) != nil {
		signals = graphqlEnvelope{}
		if err == nil {
			return LineChange{}, signals, forgeResponseError("read line change: malformed GraphQL answer")
		}
	}
	if err != nil {
		return LineChange{}, signals, fmt.Errorf("read line change: %w", forgeCallError(err))
	}
	change, err := decodeLineChange(signals.Body, commit, path, line, owner, name)
	return change, signals, err
}

// decodeLineChange decodes one line-read answer into its outcome. A
// RATE_LIMITED error decides the outcome before any other check, so data
// beside it, partial or malformed, is never read as an answer or as a
// malformed answer.
func decodeLineChange(raw []byte, commit, path string, line int, owner, name string) (LineChange, error) {
	if lineChangeRateLimited(raw) {
		return LineChange{}, &Error{Category: ForgeRateLimited, Err: errors.New("read line change: GitHub rate-limited the GraphQL request")}
	}
	// Every member the query selects is checked for presence, type, and
	// consistency with its siblings. A member that is missing, null where
	// the schema allows no null, of another type, empty, or inconsistent is
	// an incomplete answer in the forge_response category, and nothing is
	// stored for it. Only a null file with errors that each name the missing
	// path is the missing-file answer (component-feedback-reports invariant
	// 12).
	var answer struct {
		Data *struct {
			Repository *struct {
				Commit json.RawMessage `json:"commit"`
				Blamed json.RawMessage `json:"blamed"`
			} `json:"repository"`
		} `json:"data"`
		Errors []lineChangeError `json:"errors"`
	}
	if json.Unmarshal(raw, &answer) != nil {
		return LineChange{}, forgeResponseError("read line change: malformed GraphQL answer")
	}
	data := answer.Data
	if data == nil || data.Repository == nil {
		if len(answer.Errors) > 0 {
			return LineChange{}, lineChangeFailure(answer.Errors)
		}
		return LineChange{}, forgeResponseError("read line change: the answer holds no repository")
	}
	present, null := rawPresent(data.Repository.Commit)
	switch {
	case !present:
		return LineChange{}, forgeResponseError("read line change: the answer holds no commit member")
	case null && len(answer.Errors) > 0:
		return LineChange{}, lineChangeFailure(answer.Errors)
	case null:
		return LineChange{}, CommitNotFoundError(commit)
	case !rawObject(data.Repository.Commit):
		return LineChange{}, forgeResponseError("read line change: the commit member is not an object")
	}
	var object struct {
		Typename *string         `json:"__typename"`
		File     json.RawMessage `json:"file"`
	}
	if json.Unmarshal(data.Repository.Commit, &object) != nil {
		return LineChange{}, forgeResponseError("read line change: malformed commit member")
	}
	if object.Typename == nil || *object.Typename != "Commit" {
		return LineChange{}, forgeResponseError("read line change: the object is not a commit")
	}
	// The file member must be present: null states that the commit holds no
	// file at the path, and a missing member proves nothing.
	present, null = rawPresent(object.File)
	if !present {
		return LineChange{}, forgeResponseError("read line change: the answer holds no file member")
	}
	if null {
		// A missing file is stored for good, so it needs definitive
		// evidence: at least one error that identifies the missing path, and
		// no other error. Commit.blame is non-null, so GitHub cannot answer
		// the blame of a missing path without such an error.
		if len(answer.Errors) == 0 {
			return LineChange{}, forgeResponseError("read line change: a null file with no error that names the missing path")
		}
		for _, e := range answer.Errors {
			if !e.missingFileError() {
				return LineChange{}, lineChangeFailure(answer.Errors)
			}
		}
		return LineChange{FileFound: false}, nil
	}
	if len(answer.Errors) > 0 {
		return LineChange{}, lineChangeFailure(answer.Errors)
	}
	// A file object proves the file only with its path, and only with the
	// path the read asked for.
	var file struct {
		Path *string `json:"path"`
	}
	if !rawObject(object.File) || json.Unmarshal(object.File, &file) != nil || file.Path == nil || *file.Path != path {
		return LineChange{}, forgeResponseError("read line change: the file member holds no usable path")
	}
	present, null = rawPresent(data.Repository.Blamed)
	if !present || null || !rawObject(data.Repository.Blamed) {
		return LineChange{}, forgeResponseError("read line change: the answer holds no blame")
	}
	var blamed struct {
		Blame *struct {
			Ranges *[]*lineChangeRange `json:"ranges"`
		} `json:"blame"`
	}
	if json.Unmarshal(data.Repository.Blamed, &blamed) != nil || blamed.Blame == nil {
		return LineChange{}, forgeResponseError("read line change: the answer holds no blame")
	}
	if blamed.Blame.Ranges == nil {
		return LineChange{}, forgeResponseError("read line change: the blame holds no ranges member")
	}
	// Every range must be whole: its lines and its commit ID. Exactly one
	// range must hold the line.
	var selected *lineChangeRange
	for _, r := range *blamed.Blame.Ranges {
		if r == nil || r.StartingLine == nil || r.EndingLine == nil || *r.StartingLine < 1 || *r.EndingLine < *r.StartingLine {
			return LineChange{}, forgeResponseError("read line change: malformed blame range")
		}
		if r.Commit == nil || r.Commit.OID == nil || !fullCommitID(strings.ToLower(*r.Commit.OID)) {
			return LineChange{}, forgeResponseError("read line change: malformed commit ID")
		}
		if line < *r.StartingLine || line > *r.EndingLine {
			continue
		}
		if selected != nil {
			return LineChange{}, forgeResponseError("read line change: two blame ranges hold the line")
		}
		selected = r
	}
	if selected == nil {
		return LineChange{}, forgeResponseError("read line change: no blame range holds the line")
	}
	oid := strings.ToLower(*selected.Commit.OID)
	pulls := selected.Commit.AssociatedPullRequests
	if pulls == nil {
		return LineChange{}, forgeResponseError("read line change: the answer holds no pull request list")
	}
	// The list is complete only when GitHub states that it has no next page.
	// Missing page information proves nothing.
	if pulls.PageInfo == nil || pulls.PageInfo.HasNextPage == nil {
		return LineChange{}, forgeResponseError("read line change: the pull request list holds no page information")
	}
	// A connection without its nodes member, or with null nodes, is not an
	// empty list: it proves nothing about the pull requests.
	if pulls.Nodes == nil {
		return LineChange{}, forgeResponseError("read line change: the pull request list holds no nodes member")
	}
	if *pulls.PageInfo.HasNextPage || len(*pulls.Nodes) > LineChangePullRequests {
		return LineChange{}, forgeResponseError("read line change: GitHub lists more pull requests than one page holds")
	}
	numbers := []int{}
	seen := map[int]bool{}
	for _, node := range *pulls.Nodes {
		// Every pull request must be whole, merged or not: its number, its
		// merged state, and its base repository with an owner/name slug. An
		// empty or missing base repository is an incomplete answer, never a
		// different repository.
		if node == nil || node.Number == nil || *node.Number < 1 || node.Merged == nil || node.BaseRepository == nil ||
			node.BaseRepository.NameWithOwner == nil || !lineChangeSlug(*node.BaseRepository.NameWithOwner) {
			return LineChange{}, forgeResponseError("read line change: malformed pull request")
		}
		if !*node.Merged || !strings.EqualFold(*node.BaseRepository.NameWithOwner, owner+"/"+name) || seen[*node.Number] {
			continue
		}
		seen[*node.Number] = true
		numbers = append(numbers, *node.Number)
	}
	sort.Ints(numbers)
	return LineChange{FileFound: true, Commit: oid, PullRequests: numbers}, nil
}

// SubmissionPullRequest is the existing open PR observed for a submission.
type SubmissionPullRequest struct {
	Number int    `json:"number"`
	URL    string `json:"html_url"`
	Title  string `json:"title"`
	Body   string `json:"body"`
	// DesiredTitle is the title that the next update writes. Conveyor sets
	// it and GitHub never sends it. Empty keeps the observed title.
	DesiredTitle string `json:"-"`
	Head         struct {
		SHA string `json:"sha"`
		Ref string `json:"ref"`
	} `json:"head"`
	Base struct {
		SHA string `json:"sha"`
		Ref string `json:"ref"`
	} `json:"base"`
}

func SubmissionPRForBranch(ctx context.Context, repo, branch string) (SubmissionPullRequest, error) {
	return submissionPRForBranch(ctx, repo, branch, gh)
}

func submissionPRForBranch(ctx context.Context, repo, branch string, run ghRunner) (SubmissionPullRequest, error) {
	var result SubmissionPullRequest
	owner, _, ok := strings.Cut(repo, "/")
	if !ok || owner == "" {
		return result, fmt.Errorf("invalid repository %q", repo)
	}
	raw, err := run(ctx, "api", "repos/"+repo+"/pulls?head="+url.QueryEscape(owner+":"+branch)+"&state=open&per_page=100")
	if err != nil {
		return result, forgeCallError(err)
	}
	raw = bytes.TrimSpace(raw)
	var prs []SubmissionPullRequest
	if json.Unmarshal(raw, &prs) != nil || len(raw) == 0 || raw[0] != '[' {
		return result, forgeResponseError("parse open submission pull request")
	}
	if len(prs) == 0 {
		return result, nil
	}
	if len(prs) != 1 || prs[0].Number <= 0 || prs[0].URL == "" || prs[0].Head.SHA == "" || prs[0].Base.SHA == "" || prs[0].Head.Ref != branch || prs[0].Base.Ref == "" {
		return result, forgeResponseError("invalid or ambiguous open submission pull request")
	}
	return prs[0], nil
}

func ValidateSubmissionPR(pr SubmissionPullRequest, branch, base, head string) error {
	if pr.Number == 0 {
		return refuseSubmissionPR("pull_request_missing", "Open the pull request of the branch from the executing machine.", "pull_request_missing: branch %s expected head %s observed head <none>; open the pull request from the executing machine", branch, head)
	}
	if pr.Head.SHA != head || pr.Head.Ref != branch {
		return refuseSubmissionPR("pull_request_head_mismatch", "Push head "+head+" to branch "+branch+" of the pull request.", "pull_request_head_mismatch: branch %s expected head %s observed head %s", branch, head, pr.Head.SHA)
	}
	if pr.Base.Ref != base {
		return refuseSubmissionPR("pull_request_base_mismatch", "Set the base branch of the pull request to "+base+".", "pull_request_base_mismatch: branch %s expected head %s observed head %s; expected base %s observed base %s", branch, head, pr.Head.SHA, base, pr.Base.Ref)
	}
	return nil
}

// ReconcileSubmissionPR updates the managed task-link region of the body, and
// the title when pr names a different one, under the workspace credential
// after comparison and governance attachment succeed. It sends only a field
// that changes, so it does not overwrite an edit that a person makes to the
// other field in the meantime, and it sends nothing when both already match.
func ReconcileSubmissionPR(ctx context.Context, repo string, pr SubmissionPullRequest, body string) error {
	var changed []string
	if pr.DesiredTitle != "" && pr.DesiredTitle != pr.Title {
		changed = append(changed, "-f", "title="+pr.DesiredTitle)
	}
	if reconciled := reconcilePullRequestBody(pr.Body, body); reconciled != pr.Body {
		changed = append(changed, "-f", "body="+reconciled)
	}
	if len(changed) == 0 {
		return nil
	}
	_, err := gh(ctx, append([]string{"api", "repos/" + repo + "/pulls/" + strconv.Itoa(pr.Number), "--method", "PATCH"}, changed...)...)
	return err
}

// DiffBetween returns only the commits introduced after an approved review
// baseline. GitHub's compare endpoint is the authoritative delta source for
// refresh reviews (component-git-delivery).
func DiffBetween(ctx context.Context, repo, baseline, head string) (string, error) {
	if strings.TrimSpace(head) == "" || strings.TrimSpace(baseline) == "" {
		return "", fmt.Errorf("compare diff head %q: base and head SHA are required", head)
	}
	out, err := gh(ctx, "api", "repos/"+repo+"/compare/"+url.PathEscape(baseline)+"..."+url.PathEscape(head), "-H", "Accept: application/vnd.github.v3.diff")
	if err != nil {
		return "", fmt.Errorf("compare diff head %s: %w", head, err)
	}
	return string(out), nil
}

type gitRunner func(context.Context, string, string, ...string) error

func openPR(ctx context.Context, worktreeDir, repo, branch, base, title, body string, runGit gitRunner, runGH ghRunner) (string, error) {
	body = reconcilePullRequestBody("", body)
	if err := runGit(ctx, worktreeDir, "git", "push", "--set-upstream", "origin", branch); err != nil {
		return "", err
	}
	// Redirect/re-dispatch pushes new commits to the existing task branch.
	// Reuse its open PR rather than failing `gh pr create` on the second job.
	existing, err := runGH(ctx, "pr", "list",
		"--repo", repo,
		"--head", branch,
		"--state", "open",
		"--json", "url",
		"--jq", ".[0].url")
	if err != nil {
		return "", fmt.Errorf("find existing PR: %w", err)
	}
	if url := strings.TrimSpace(string(existing)); url != "" {
		current, viewErr := runGH(ctx, "pr", "view", branch, "--repo", repo, "--json", "body", "--jq", ".body")
		if viewErr != nil {
			return "", fmt.Errorf("read existing PR body: %w", viewErr)
		}
		if _, err = runGH(ctx, "pr", "edit", branch, "--repo", repo, "--body", reconcilePullRequestBody(string(current), body)); err != nil {
			return "", fmt.Errorf("update existing PR body: %w", err)
		}
		return url, nil
	}
	out, err := runGH(ctx, "pr", "create",
		"--repo", repo,
		"--head", branch,
		"--base", base,
		"--title", title,
		"--body", body)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil // gh prints the PR URL
}

func reconcilePullRequestBody(existing, lifecycle string) string {
	existing, verificationRegions := preserveVerificationRegions(existing)
	existing = strings.TrimSpace(existing)
	lifecycle = strings.TrimSpace(lifecycle)
	before, after := existing, ""
	if start := strings.Index(existing, pullRequestLifecycleMarker); start >= 0 {
		end := legacyPullRequestLifecycleEnd(existing[start:]) + start
		before = strings.TrimSpace(existing[:start])
		after = strings.TrimSpace(existing[end:])
	} else if strings.HasPrefix(existing, "Conveyor task `") && strings.Contains(existing, "\n\nSource: ") {
		before = ""
	}

	// The explicit end marker makes future resyncs unambiguous: only this
	// generated region is replaced, while agent-authored Markdown on either
	// side remains untouched (component-git-delivery).
	lifecycle = strings.TrimSpace(strings.ReplaceAll(lifecycle, pullRequestLifecycleEndMarker, "")) + "\n" + pullRequestLifecycleEndMarker
	parts := make([]string, 0, 3)
	for _, part := range []string{before, lifecycle, after} {
		if part = strings.TrimSpace(part); part != "" {
			parts = append(parts, part)
		}
	}
	return strings.Join(append(parts, verificationRegions...), "\n\n")
}

// HasManagedTaskLink reports whether the managed region of an existing pull
// request body already names the task exactly as lifecycle, the body that
// Conveyor would write, does. It reads only the first line of that region, so
// the same link in someone's own text proves nothing, and a missing end marker
// or another outdated field is no reason to write.
func HasManagedTaskLink(existing, lifecycle string) bool {
	line := managedTaskLine(lifecycle)
	return line != "" && managedTaskLine(existing) == line
}

func managedTaskLine(body string) string {
	body = strings.ReplaceAll(body, "\r\n", "\n")
	body, _ = preserveVerificationRegions(body)
	start := strings.Index(body, pullRequestLifecycleMarker)
	if start < 0 {
		return ""
	}
	region := body[start : start+legacyPullRequestLifecycleEnd(body[start:])]
	region = strings.TrimSpace(strings.TrimPrefix(region, pullRequestLifecycleMarker))
	line, _, _ := strings.Cut(region, "\n")
	return strings.TrimSpace(line)
}

func legacyPullRequestLifecycleEnd(body string) int {
	if end := strings.Index(body, pullRequestLifecycleEndMarker); end >= 0 {
		return end + len(pullRequestLifecycleEndMarker)
	}
	if evidence := strings.Index(body, verificationEvidenceMarker); evidence >= 0 {
		if footer := strings.Index(body[evidence:], verificationEvidenceFooter); footer >= 0 {
			return evidence + footer + len(verificationEvidenceFooter)
		}
		// Malformed legacy evidence has no safe boundary. Retain the old
		// replacement behavior rather than risk preserving stale generated data.
		return len(body)
	}
	if match := legacyPullRequestLifecyclePattern.FindStringIndex(body); match != nil {
		return match[1]
	}
	return len(body)
}

func gh(ctx context.Context, args ...string) ([]byte, error) {
	credential, ok := credentialFromContext(ctx)
	if !ok {
		return nil, PermissionError(errors.New("workspace forge token is required; add or replace it in workspace settings"))
	}
	return ghWithTokenAndIdentity(credential.Token, credential.Identity)(ctx, args...)
}

func ghWithToken(token string) ghRunner {
	return ghWithTokenAndIdentity(token, "forge token")
}

func run(ctx context.Context, dir, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, out)
	}
	return nil
}

// EnsureSubmissionPRWithCredential runs only on the executing machine. Reuse
// never rewrites an existing body; the workspace reconciles it at submission.
func EnsureSubmissionPRWithCredential(ctx context.Context, repo, branch, base, title, body, token string) (string, error) {
	run := ghWithTokenAndIdentity(token, "executing machine Git credential")
	pr, err := submissionPRForBranch(ctx, repo, branch, run)
	if err != nil {
		return "", err
	}
	if pr.Number != 0 {
		return pr.URL, nil
	}
	raw, err := run(ctx, "api", "repos/"+repo+"/pulls", "--method", "POST", "-f", "head="+branch, "-f", "base="+base, "-f", "title="+title, "-f", "body="+reconcilePullRequestBody("", body))
	if err != nil {
		// A concurrent create may win after our lookup. Reuse only an observed PR.
		if observed, lookupErr := submissionPRForBranch(ctx, repo, branch, run); lookupErr == nil && observed.Number != 0 {
			return observed.URL, nil
		}
		return "", err
	}
	var created struct {
		URL string `json:"html_url"`
	}
	if json.Unmarshal(raw, &created) != nil || created.URL == "" {
		return "", forgeResponseError("parse created pull request")
	}
	return created.URL, nil
}

// ClosePullRequestWithCredential uses only the caller's workspace App token.
// It reconciles the exact successor comment before retrying an uncertain write
// (component-git-delivery; req-task-lifecycle-and-queue AC-7.4; DEC-59).
func ClosePullRequestWithCredential(ctx context.Context, repo string, number int, comment, token string) error {
	return closePullRequest(ctx, repo, number, comment, ghWithTokenAndIdentity(token, "workspace GitHub App"))
}

func closePullRequest(ctx context.Context, repo string, number int, comment string, run ghRunner) error {
	endpoint := fmt.Sprintf("repos/%s/pulls/%d", repo, number)
	read := func() (string, bool, error) {
		out, err := run(ctx, "api", endpoint)
		if err != nil {
			return "", false, forgeCallError(err)
		}
		var pr struct {
			Number int    `json:"number"`
			State  string `json:"state"`
			Merged *bool  `json:"merged"`
		}
		if json.Unmarshal(out, &pr) != nil || pr.Number != number || (pr.State != "open" && pr.State != "closed") || pr.Merged == nil {
			return "", false, forgeResponseError("parse pull request close state")
		}
		return pr.State, *pr.Merged, nil
	}
	state, merged, err := read()
	if err != nil {
		return err
	}
	if state != "open" || merged {
		return nil
	}
	commentsEndpoint := fmt.Sprintf("repos/%s/issues/%d/comments", repo, number)
	out, err := run(ctx, "api", commentsEndpoint+"?per_page=100", "--paginate", "--slurp")
	if err != nil {
		return forgeCallError(err)
	}
	var pages [][]struct {
		ID   int64  `json:"id"`
		Body string `json:"body"`
	}
	if json.Unmarshal(out, &pages) != nil || pages == nil {
		return forgeResponseError("parse pull request close comments")
	}
	found := false
	for _, page := range pages {
		if page == nil {
			return forgeResponseError("parse pull request close comment page")
		}
		for _, c := range page {
			if c.ID <= 0 {
				return forgeResponseError("parse pull request close comment identity")
			}
			if c.Body == comment {
				found = true
			}
		}
	}
	if !found {
		out, err = run(ctx, "api", "--method", "POST", commentsEndpoint, "-f", "body="+comment)
		if err != nil {
			return forgeCallError(err)
		}
		var result struct {
			ID   int64  `json:"id"`
			Body string `json:"body"`
		}
		if json.Unmarshal(out, &result) != nil || result.ID <= 0 || result.Body != comment {
			return forgeResponseError("confirm pull request close comment")
		}
	}
	// An external merge between discovery and comment must not lead to a close.
	state, merged, err = read()
	if err != nil {
		return err
	}
	if state != "open" || merged {
		return nil
	}
	_, err = run(ctx, "api", "--method", "PATCH", endpoint, "-f", "state=closed")
	if err != nil {
		return closePatchError(err)
	}
	state, merged, err = read()
	if err != nil {
		return mutationUncertainError(err)
	}
	if merged || state == "closed" {
		return nil
	}
	return forgeResponseError("GitHub did not confirm pull request closure")
}

// DeleteBranchWithCredential deletes one branch ref with the caller's
// workspace App token. A branch that is already gone counts as deleted:
// GitHub answers DELETE of a missing ref with 404 or with 422 "Reference
// does not exist" (req-crates AC-8.1; DEC-155(8)). The caller decides which
// branches may be deleted; this call never checks base or crate branches.
func DeleteBranchWithCredential(ctx context.Context, repo, branch, token string) error {
	return deleteBranch(ctx, repo, branch, ghWithTokenAndIdentity(token, "workspace GitHub App"))
}

func deleteBranch(ctx context.Context, repo, branch string, run ghRunner) error {
	if strings.TrimSpace(repo) == "" || strings.TrimSpace(branch) == "" {
		return &Error{Category: ForgeRequest, Err: errors.New("delete branch needs a repository and a branch")}
	}
	segments := strings.Split(branch, "/")
	for i, segment := range segments {
		segments[i] = url.PathEscape(segment)
	}
	endpoint := fmt.Sprintf("repos/%s/git/refs/heads/%s", repo, strings.Join(segments, "/"))
	_, err := run(ctx, "api", "--method", http.MethodDelete, endpoint)
	if err == nil || branchAlreadyGone(err) {
		return nil
	}
	return forgeCallError(err)
}

// branchAlreadyGone reports a refusal that means the ref does not exist.
func branchAlreadyGone(err error) bool {
	var failure *Error
	if !errors.As(err, &failure) || failure.Category != ForgeStatus {
		return false
	}
	switch failure.status {
	case http.StatusNotFound:
		return true
	case http.StatusUnprocessableEntity:
		return strings.Contains(strings.ToLower(failure.Error()), "reference does not exist")
	}
	return false
}

// closeMutationUncertain is narrow PATCH-phase evidence, not a forge category.
// Pre-PATCH errors and validated-open results return their ordinary errors.
// AC-3.5 (component-git-delivery): only this evidence permits reconciliation.
type closeMutationUncertain struct{ cause error }

func (e *closeMutationUncertain) Error() string        { return e.cause.Error() }
func (e *closeMutationUncertain) Unwrap() error        { return e.cause }
func (e *closeMutationUncertain) Is(target error) bool { return target == ErrMutationUncertain }

func mutationUncertainError(err error) error {
	return &closeMutationUncertain{cause: forgeCallError(err)}
}

func closePatchError(err error) error {
	categorized := forgeCallError(err)
	var response *Error
	if errors.As(categorized, &response) && response.status >= 400 && response.status < 500 && response.status != 408 {
		return categorized
	}
	if ErrorCategory(categorized) == ForgePermission || ErrorCategory(categorized) == ForgeRateLimited {
		return categorized
	}
	return mutationUncertainError(categorized)
}

// VerificationRegionMarkers identifies only the managed PR-body region
// (component-verification-publication) owned by this task.
func VerificationRegionMarkers(workspace, task string) (string, string) {
	sum := sha256.Sum256([]byte(workspace + "\x00" + task))
	key := fmt.Sprintf("%x", sum)
	return "<!-- conveyor:verification:" + key + " -->", "<!-- /conveyor:verification:" + key + " -->"
}

// ComposeVerificationBody preserves bytes outside the task's explicit factory
// region, including legacy evidence. Unpaired delimiters lose only their marker
// token; unknown text is never treated as generated content.
func ComposeVerificationBody(existing, workspace, task, summary string) string {
	start, end := VerificationRegionMarkers(workspace, task)
	region := start + "\n" + summary + "\n" + end
	first := true
	var result strings.Builder
	for {
		i := strings.Index(existing, start)
		if i < 0 {
			break
		}
		result.WriteString(existing[:i])
		existing = existing[i+len(start):]
		j := strings.Index(existing, end)
		next := strings.Index(existing, start)
		if j < 0 || next >= 0 && next < j {
			continue
		}
		if first {
			result.WriteString(region)
			first = false
		}
		existing = existing[j+len(end):]
	}
	result.WriteString(strings.ReplaceAll(existing, end, ""))
	if first {
		if result.Len() > 0 {
			result.WriteString("\n\n")
		}
		result.WriteString(region)
	}
	return result.String()
}

func VerificationBodyDigest(body, workspace, task string) string {
	start, end := VerificationRegionMarkers(workspace, task)
	i := strings.Index(body, start+"\n")
	if i < 0 {
		return ""
	}
	rest := body[i+len(start)+1:]
	j := strings.Index(rest, "\n"+end)
	if j < 0 || strings.Contains(rest[:j], start) || strings.Contains(rest[j+len(end)+1:], start) {
		return ""
	}
	sum := sha256.Sum256([]byte(rest[:j]))
	return fmt.Sprintf("%x", sum)
}

type VerificationPullRequest struct {
	Number int    `json:"number"`
	Body   string `json:"body"`
	Head   struct {
		SHA string `json:"sha"`
	} `json:"head"`
}

func ReadVerificationPullRequest(ctx context.Context, repo string, number int) (VerificationPullRequest, error) {
	var pr VerificationPullRequest
	raw, err := gh(ctx, "api", "repos/"+repo+"/pulls/"+strconv.Itoa(number))
	if err != nil {
		return pr, err
	}
	if json.Unmarshal(raw, &pr) != nil || pr.Number != number || !ValidSnapshotSHA(pr.Head.SHA) {
		return pr, forgeResponseError("invalid verification pull request")
	}
	return pr, nil
}
func WriteVerificationPullRequest(ctx context.Context, repo string, number int, body string) error {
	_, err := gh(ctx, "api", "repos/"+repo+"/pulls/"+strconv.Itoa(number), "--method", "PATCH", "-f", "body="+body)
	return err
}

// preserveVerificationRegions keeps typed publication independent of the legacy
// task-link writer, including migration from bodies with no lifecycle end marker.
func preserveVerificationRegions(body string) (string, []string) {
	var regions []string
	const prefix = "<!-- conveyor:verification:"
	offset := 0
	for {
		i := strings.Index(body[offset:], prefix)
		if i < 0 {
			break
		}
		i += offset
		tail := body[i+len(prefix):]
		if len(tail) < 68 {
			break
		}
		key := tail[:64]
		if _, err := hex.DecodeString(key); err != nil {
			offset = i + len(prefix)
			continue
		}
		start := prefix + key + " -->"
		end := "<!-- /conveyor:verification:" + key + " -->"
		if !strings.HasPrefix(body[i:], start) {
			offset = i + len(prefix)
			continue
		}
		j := strings.Index(body[i+len(start):], end)
		if j < 0 {
			offset = i + len(start)
			continue
		}
		stop := i + len(start) + j + len(end)
		regions = append(regions, body[i:stop])
		body = body[:i] + body[stop:]
		offset = i
	}
	return body, regions
}

// refuseSubmissionPR is a refused change submission whose pull request does
// not match the task branch, head, or base. Its message is the text the error
// had before, which starts with the code (req-refusal-next-step AC-1.1,
// AC-1.3).
func refuseSubmissionPR(code, step, format string, args ...any) error {
	err := fmt.Errorf(format, args...)
	return core.RefuseInput(err, code, err.Error(), core.RefusalUnchangedChange, step)
}
