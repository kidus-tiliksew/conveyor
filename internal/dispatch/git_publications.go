package dispatch

import (
	"context"
	"errors"
	"fmt"
	"mime"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// ErrTaskLinkIdentity means that the task record names no workspace or no
// task, so no public address can link it.
var ErrTaskLinkIdentity = errors.New("the task record has no workspace ID or no task ID")

// The reasons why the public address cannot carry a task link. Each is fixed
// text: the address can hold a password, so no error repeats any part of it.
var (
	errPublicURLUnset       = errors.New(config.PublicURLEnv + " is not set")
	errPublicURLTooLong     = errors.New(config.PublicURLEnv + " is longer than 512 bytes")
	errPublicURLNotHTTP     = errors.New(config.PublicURLEnv + " is not an HTTP or HTTPS address with a host")
	errPublicURLCredentials = errors.New(config.PublicURLEnv + " contains credentials")
	errPublicURLQuery       = errors.New(config.PublicURLEnv + " has a query or a fragment")
	errPublicURLMarkdown    = errors.New(config.PublicURLEnv + " is unsafe in a Markdown link")
)

// PRBodyContext carries the deployment and repository facts the pull-request
// body renders beyond the task itself.
type PRBodyContext struct {
	// PublicURL is the deployment's configured public dashboard origin
	// (config.PublicURLEnv). Callers inject it; the body never reads the
	// environment at render time.
	PublicURL string
	// Repository is the task repository's GitHub owner/repo slug.
	Repository string
}

// PullRequestCrateFacts is what one read of the task's crate says about its
// pull request. The zero value is a task in no crate.
type PullRequestCrateFacts struct {
	// Linked means that the crate names this task as its consolidation task.
	Linked bool
	// TargetsCrateBranch means that the pull request merges into the crate's
	// own branch, as the pull request of an ordinary member does.
	TargetsCrateBranch bool
	// LookupFailed means that the task is in a crate that could not be read.
	LookupFailed bool
}

// maxPullRequestTitleRunes is the longest title, in Unicode code points, that
// GitHub documents for an automated pull request update.
const maxPullRequestTitleRunes = 256

var (
	// A tag is one bracketed word group at the very start, followed by a
	// space. The space keeps a Markdown link from reading as a tag.
	pullRequestTitleTag = regexp.MustCompile(`^\[[^\[\]\n\v\f\r\x{85}\x{2028}\x{2029}]+\] `)
	// The colon is required, so a title that only opens with such a word
	// ("fix the build") states no kind. The second group is the scope.
	pullRequestTitleType = regexp.MustCompile(`^(fix|feat|chore|refactor|docs|test|perf|ci)(?:\(([^()]+)\))?!?:`)
	// Each class that triage can store, with its tag.
	pullRequestClassTags = map[string]string{"bug": "FIX", "feature": "FEAT", "chore": "CHORE"}
)

// TaskPullRequestTitle puts the kind of change at the start of a pull request
// title. A conventional type at the start of summary, such as "fix(web):",
// names the kind. Without one, the type in the task title names the kind, and
// then the task class. The crate and release tags come before all of them.
// Whichever tag wins, the title text drops every conventional type at its
// start, so the title never states a type twice. A summary that already has a
// tag keeps it, so a repeated submission changes nothing. The result is one
// line that fits GitHub's title limit.
func TaskPullRequestTitle(task core.Task, repoBase string, crate PullRequestCrateFacts, summary string) string {
	tag := pullRequestTitleKind(task, repoBase, crate, summary)
	if tag == "" {
		return boundPullRequestTitle("", summary)
	}
	return boundPullRequestTitle("["+tag+"] ", pullRequestTitleText(task, summary))
}

// pullRequestTitleKind returns the tag to add, or nothing. The first case that
// matches wins.
func pullRequestTitleKind(task core.Task, repoBase string, crate PullRequestCrateFacts, summary string) string {
	own := pullRequestTitleType.FindStringSubmatch(summary)
	stored := pullRequestTitleType.FindStringSubmatch(task.Title)
	switch {
	case strings.TrimSpace(summary) == "", pullRequestTitleTag.MatchString(summary):
		return ""
	case crate.Linked, crateBranchIntoBase(task, repoBase) && !crate.TargetsCrateBranch:
		return "CRATE"
	case crate.LookupFailed:
		// The task may be the crate's consolidation task. A tag is never
		// replaced, so a guess here would keep the wrong tag for good. The
		// next submission reads the crate again.
		return ""
	case task.Branch == "develop" && task.BaseBranch == "master":
		return "DEVELOP>MASTER"
	case own != nil:
		return strings.ToUpper(own[1])
	case stored != nil:
		return strings.ToUpper(stored[1])
	default:
		return pullRequestClassTags[task.Class]
	}
}

// pullRequestTitleText is the text that follows a new tag. It is summary
// without the conventional types at its start. When no words are left, the
// last scope names the change, and then the task title without its types.
// The last choice is the task ID, so the text never repeats a type and never
// leaves a bare tag that a later pass would tag again.
func pullRequestTitleText(task core.Task, summary string) string {
	if text, scope := stripConventionalTypes(summary); text != "" {
		return text
	} else if scope != "" {
		return scope
	}
	if text, scope := stripConventionalTypes(task.Title); text != "" {
		return text
	} else if scope != "" {
		return scope
	}
	return strings.TrimSpace("Conveyor task " + task.ID)
}

// stripConventionalTypes removes each conventional type at the start of text,
// such as both types of "fix: fix(web): remove flakes", with the spaces after
// each one. Text that does not open with a type stays as it is, because a
// type after a space names no kind either. It returns the words that follow,
// which are empty when only types and spaces were left, and the scope of the
// last type that had one.
func stripConventionalTypes(text string) (string, string) {
	scope := ""
	for {
		match := pullRequestTitleType.FindStringSubmatchIndex(text)
		if match == nil {
			break
		}
		if match[4] >= 0 {
			scope = strings.TrimFunc(text[match[4]:match[5]], isTitleSpace)
		}
		text = strings.TrimLeftFunc(text[match[1]:], isTitleSpace)
	}
	if strings.TrimFunc(text, isTitleSpace) == "" {
		return "", scope
	}
	return text, scope
}

// isTitleSpace is a space or a line break, which the title joins into one
// line anyway.
func isTitleSpace(r rune) bool {
	return unicode.IsSpace(r) || unicode.IsControl(r) || unicode.In(r, unicode.Zl, unicode.Zp)
}

// crateBranchIntoBase recognizes a crate branch by its name. A member's
// branch can have such a name too, so only a merge into the repository's
// configured base counts.
func crateBranchIntoBase(task core.Task, repoBase string) bool {
	suffix, named := strings.CutPrefix(task.Branch, "crate/")
	return named && suffix != "" && task.BaseBranch == repoBase
}

// boundPullRequestTitle joins prefix and summary into one line within the
// title limit. It cuts whole characters from the end of summary only.
func boundPullRequestTitle(prefix, summary string) string {
	var line strings.Builder
	inBreak := false
	for _, r := range summary {
		isBreak := unicode.IsControl(r) || unicode.In(r, unicode.Zl, unicode.Zp)
		if !isBreak {
			line.WriteRune(r)
		} else if !inBreak {
			line.WriteByte(' ')
		}
		inBreak = isBreak
	}
	runes := []rune(line.String())
	room := maxPullRequestTitleRunes - len([]rune(prefix))
	if len(runes) <= room {
		return prefix + string(runes)
	}
	return prefix + string(runes[:room-1]) + "…"
}

// PRBody renders the Conveyor-managed pull-request body region. The task ID
// links to the task's workspace-scoped dashboard page when the deployment has
// a valid public URL, and stays plain otherwise. A submission checks
// CheckedTaskDashboardURL first, so it never publishes the plain form. A task
// filed from an issue in its own repository closes that issue whether or not
// issue publication published an association, and one issue never gets two
// closing lines.
//
// The region stays short because people read it on GitHub: the task link,
// any closing lines, and the names of the evidence files. Evidence bytes,
// digests, and file links stay in Conveyor, where only people with access to
// the task can read them.
func PRBody(task core.Task, bodyContext PRBodyContext, evidence ...core.Artifact) string {
	ref := "`" + task.ID + "`"
	if link := TaskDashboardURL(bodyContext.PublicURL, task.Workspace, task.ID); link != "" {
		ref = "[" + ref + "](" + link + ")"
	}
	body := fmt.Sprintf("<!-- conveyor:task-link -->\nConveyor task %s\n", ref)
	var closes []int
	if task.GitHub != nil && task.GitHub.IssueNumber > 0 {
		closes = append(closes, task.GitHub.IssueNumber)
	}
	if number := sameRepositorySourceIssue(bodyContext.Repository, task.Source); number > 0 && !slices.Contains(closes, number) {
		closes = append(closes, number)
	}
	for _, number := range closes {
		body += fmt.Sprintf("\nCloses #%d\n", number)
	}
	var files []string
	for _, artifact := range evidence {
		if !artifact.EligibleVerificationEvidence() || artifact.TaskID != task.ID {
			continue
		}
		name := strings.NewReplacer("`", "'", "\r", " ", "\n", " ").Replace(strings.TrimSpace(artifact.Name))
		files = append(files, fmt.Sprintf("`%s` (%s)", name, evidenceMediaLabel(artifact.ContentType)))
	}
	if len(files) > 0 {
		body += "\n<!-- conveyor:verification-evidence -->\n**Evidence attached in Conveyor:** " + strings.Join(files, ", ") + "\n"
	}
	return body
}

// evidenceMediaLabels names each evidence media type the way a person reads
// it. Only these types are eligible evidence.
var evidenceMediaLabels = map[string]string{
	"image/png":  "PNG",
	"image/jpeg": "JPEG",
	"image/webp": "WebP",
	"video/mp4":  "MP4",
	"video/webm": "WebM",
}

// evidenceMediaLabel returns the short name of a media type, or the
// normalized media type when it has no short name.
func evidenceMediaLabel(contentType string) string {
	normalized, _, err := mime.ParseMediaType(strings.TrimSpace(contentType))
	if err != nil {
		return strings.TrimSpace(contentType)
	}
	normalized = strings.ToLower(normalized)
	if label, ok := evidenceMediaLabels[normalized]; ok {
		return label
	}
	return normalized
}

// TaskDashboardURL is CheckedTaskDashboardURL for a caller that renders plain
// text when there is no usable link. It returns "" then.
func TaskDashboardURL(publicURL, workspace, taskID string) string {
	link, err := CheckedTaskDashboardURL(publicURL, workspace, taskID)
	if err != nil {
		return ""
	}
	return link
}

// CheckedTaskDashboardURL returns the task's dashboard page under its
// workspace, <public URL>/w/<workspace>/tasks/<task-id>, or an error that says
// why there is no usable link. A usable public URL is http or https with a
// host and no user info, query, or fragment, as verification delivery
// requires. The check and the rendered link share this one function, so a
// submission that passes the check always writes a link.
func CheckedTaskDashboardURL(publicURL, workspace, taskID string) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(publicURL), "/")
	workspace, taskID = strings.TrimSpace(workspace), strings.TrimSpace(taskID)
	if base == "" {
		return "", errPublicURLUnset
	}
	if len(base) > 512 {
		return "", errPublicURLTooLong
	}
	if workspace == "" || taskID == "" {
		return "", ErrTaskLinkIdentity
	}
	// The parse error quotes the address, so it is dropped here.
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return "", errPublicURLNotHTTP
	}
	if u.User != nil {
		return "", errPublicURLCredentials
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", errPublicURLQuery
	}
	link := u.JoinPath("w", workspace, "tasks", taskID).String()
	// The link is a Markdown destination; refuse anything that could end it.
	if strings.ContainsAny(link, " \t\r\n()<>[]`") {
		return "", errPublicURLMarkdown
	}
	return link, nil
}

// sameRepositorySourceIssue returns the source issue number when the task was
// filed from an issue in the task repository, compared case-insensitively as
// GitHub compares slugs, and 0 for any other source.
func sameRepositorySourceIssue(repository, source string) int {
	repository = strings.ToLower(strings.TrimSpace(repository))
	if repository == "" {
		return 0
	}
	number, err := sourceIssueNumber(repository, strings.ToLower(source))
	if err != nil {
		return 0
	}
	return number
}

// queueApprovedIssue queues the approved plan's issue publication only while
// workspace issue publication is on and only for a plan approved at or after
// the last turn-on, so an approval with the setting off creates and edits no
// issue, including the task's source issue, even when the setting turns on
// between the approval commit and this read (req-delivery-and-forge AC-8.2,
// AC-8.3; DEC-91). Callers pass the pre-approval plan value, so the approval
// time is read from the persisted version.
func (d *Dispatcher) queueApprovedIssue(ctx context.Context, task core.Task, spec core.SpecVersion) error {
	cfg, err := d.currentConfig(ctx)
	if err != nil {
		return err
	}
	since, on := cfg.IssuePublication.ApprovedSince()
	if !on {
		return nil
	}
	approved, exists, err := d.Store.GetLatestSpecVersion(ctx, task.ID)
	if err != nil {
		return err
	}
	if !exists || !approved.Approved || approved.Version != spec.Version || approved.ApprovedAt.Before(since) {
		return nil
	}
	repo, ok := cfg.Repo(task.Repo)
	if !ok || strings.TrimSpace(repo.GitHub) == "" {
		return nil
	}
	sourceNumber, err := sourceIssueNumber(repo.GitHub, task.Source)
	if err != nil {
		return err
	}
	return d.Store.QueueGitHubLifecycle(ctx, core.GitHubLifecycle{
		TaskID: task.ID, Repository: repo.GitHub, SpecVersion: spec.Version,
		Source: task.Source, SourceIssueNumber: sourceNumber,
	})
}

// ReconcileGitHubLifecycles repairs the narrow approval-to-outbox gap after a
// process restart. Remote side effects remain owned by the durable queue job.
//
// The repair covers only a plan approved at or after the time issue
// publication was last turned on, and none while it is off, so turning the
// setting on never publishes for a task approved earlier
// (req-delivery-and-forge AC-8.3; component-git-delivery).
//
// The store selects only the tasks the loop can act on. Its rule reads
// terminal tasks where it needs them: a start-over retires its task, so every
// superseded task stays a candidate for the pull-request close it queues, and
// an approved plan without a lifecycle row is repaired whatever the task's
// state. Every other task skipped the loop body before the store read
// narrowed (component-persistence, Reconcile sweep reads).
//
// The daemon's start-up checks run it once at start as the
// github_lifecycle_intents pass. Each intent it creates is reported to the
// context's drift recorder after its write commits (component-runtime,
// Start-up checks and background loops; req-quiet-idle-runtime AC-4.1).
func (d *Dispatcher) ReconcileGitHubLifecycles(ctx context.Context) (int, error) {
	cfg, err := d.currentConfig(ctx)
	if err != nil {
		return 0, err
	}
	var approvedSince *time.Time
	if since, on := cfg.IssuePublication.ApprovedSince(); on {
		approvedSince = &since
	}
	taskIDs, err := d.Store.ListGitHubLifecycleReconcileTaskIDs(ctx, approvedSince)
	if err != nil {
		return 0, err
	}
	repaired := 0
	for _, taskID := range taskIDs {
		task, err := d.Store.GetTask(ctx, taskID)
		if err != nil {
			return repaired, err
		}
		if task.SupersededBy != "" {
			_, closeQueued, getErr := d.Store.GetPullRequestClose(ctx, task.ID)
			if getErr != nil {
				return repaired, getErr
			}
			if err = d.queueStartedOverPR(ctx, task); err != nil {
				return repaired, err
			}
			if !closeQueued {
				if _, closeQueued, getErr = d.Store.GetPullRequestClose(ctx, task.ID); getErr != nil {
					return repaired, getErr
				} else if closeQueued {
					store.ReportDriftRepair(ctx, store.DriftStartedOverWithoutPullRequestClose.For(task.ID))
				}
			}
		}
		spec, ok, getErr := d.Store.GetLatestSpecVersion(ctx, task.ID)
		if getErr != nil {
			return repaired, getErr
		}
		if !ok || !spec.Approved || approvedSince == nil || spec.ApprovedAt.Before(*approvedSince) {
			continue
		}
		if _, exists, getErr := d.Store.GetGitHubLifecycle(ctx, task.ID); getErr != nil {
			return repaired, getErr
		} else if exists {
			continue
		}
		if err = d.queueApprovedIssue(ctx, task, spec); err != nil {
			return repaired, err
		}
		if _, exists, getErr := d.Store.GetGitHubLifecycle(ctx, task.ID); getErr != nil {
			return repaired, getErr
		} else if exists {
			repaired++
			store.ReportDriftRepair(ctx, store.DriftApprovedPlanWithoutIssuePublication.For(task.ID))
		}
	}
	return repaired, nil
}

// sourceIssueNumber returns the issue number of a source in the given
// repository, compared as written, and 0 for a source with no issue reference.
func sourceIssueNumber(repository, source string) (int, error) {
	issue := core.ParseTaskIssueSource(source)
	if issue.Slug == "" || issue.RawNumber == "" {
		return 0, nil
	}
	if issue.Slug != repository {
		return 0, fmt.Errorf("GitHub source repository %q does not match configured repository %q", issue.Slug, repository)
	}
	if issue.Number == 0 {
		return 0, fmt.Errorf("invalid GitHub source issue %q", source)
	}
	return issue.Number, nil
}
