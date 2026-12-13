package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// Bounds of Forum input (component-forum v2 invariant 9). A character is one
// Unicode code point and a byte is one UTF-8 byte.
const (
	ForumSlugMaxBytes             = 40
	ForumSubforumNameMaxRunes     = 120
	ForumSubforumDescMaxRunes     = 2000
	ForumMaxAgentRoundsLimit      = 100
	ForumDefaultMaxAgentRounds    = 3
	ForumTitleMaxRunes            = 200
	ForumThreadBodyMaxBytes       = 32 * 1024
	ForumCommentBodyMaxBytes      = 16 * 1024
	ForumIDMaxBytes               = 128
	ForumSessionIDMaxBytes        = 256
	ForumUserIDMaxBytes           = 255
	ForumMaxCommentDepth          = 32
	ForumMaxMentions              = 50
	ForumMaxInitialLinks          = 20
	ForumMaxThreadLinks           = 100
	ForumTargetRefMaxBytes        = 1024
	ForumIdempotencyKeyMaxBytes   = 200
	ForumQueryMaxRunes            = 200
	ForumClaimPostLimit           = 3
	ForumDefaultThreadPageLimit   = 50
	ForumDefaultCommentPageLimit  = 100
	ForumSeedObservationsMaxRound = 1
)

// ForumSlugPattern is the sub-forum slug rule (component-forum invariant 9).
var ForumSlugPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)

// ForumDefaultSubforumIDs are the reserved workspace-local IDs of the four
// seeded sub-forums (component-forum invariant 2; req-forum AC-2.1). New
// sub-forums take random IDs of another form, so no created ID can collide
// with a seeded one.
var ForumDefaultSubforumIDs = map[string]string{
	"product":      "default-product",
	"architecture": "default-architecture",
	"observations": "default-observations",
	"general":      "default-general",
}

// ForumDefaultSlugs lists the seeded slugs in seed order.
var ForumDefaultSlugs = []string{"product", "architecture", "observations", "general"}

// ForumDefaultSubforums returns the four seeded sub-forums of workspaceID at
// now: names Product, Architecture, Observations, and General, empty
// descriptions, humans_only false, and max_agent_rounds 3, 3, 1, and 3
// (req-forum AC-2.1). Every backend seeds exactly these rows, and a seed
// inserts only a slug the workspace does not hold yet.
func ForumDefaultSubforums(workspaceID string, now time.Time) []ForumSubforum {
	now = ForumTime(now)
	names := map[string]string{"product": "Product", "architecture": "Architecture", "observations": "Observations", "general": "General"}
	out := make([]ForumSubforum, 0, len(ForumDefaultSlugs))
	for _, slug := range ForumDefaultSlugs {
		rounds := ForumDefaultMaxAgentRounds
		if slug == "observations" {
			rounds = ForumSeedObservationsMaxRound
		}
		out = append(out, ForumSubforum{ID: ForumDefaultSubforumIDs[slug], WorkspaceID: workspaceID, Slug: slug, Name: names[slug], MaxAgentRounds: rounds, CreatedAt: now, UpdatedAt: now})
	}
	return out
}

// ForumTime truncates to the microsecond that every backend stores.
func ForumTime(at time.Time) time.Time { return at.UTC().Truncate(time.Microsecond) }

// ForumNextActivity is the time of a new comment: now, or one microsecond
// after the thread's previous activity when now is not later, so activity
// only moves forward (component-forum invariant 14).
func ForumNextActivity(previous, now time.Time) time.Time {
	now, previous = ForumTime(now), ForumTime(previous)
	if !now.After(previous) {
		return previous.Add(time.Microsecond)
	}
	return now
}

func forumInvalid(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrForumValidation}, args...)...)
}

// Prefixes of minted Forum IDs. A minted ID is the prefix and 24 hex
// characters, well inside the 128-byte ID bound.
const (
	ForumSubforumIDPrefix = "fsf_"
	ForumThreadIDPrefix   = "fth_"
	ForumCommentIDPrefix  = "fcm_"
	ForumLinkIDPrefix     = "flk_"
)

// NewForumID mints prefix and 24 hex characters from 12 random bytes.
func NewForumID(prefix string) (string, error) {
	random := make([]byte, 12)
	if _, err := rand.Read(random); err != nil {
		return "", fmt.Errorf("generate forum identifier: %w", err)
	}
	return prefix + hex.EncodeToString(random), nil
}

// ForumWorkspace returns the context workspace or ErrWorkspaceRequired.
func ForumWorkspace(ctx context.Context) (string, error) {
	workspace, ok := WorkspaceFromContext(ctx)
	if !ok {
		return "", ErrWorkspaceRequired
	}
	return workspace, nil
}

// ForumPathID checks an ID that names a row by path: 1 to 128 bytes of valid
// UTF-8. Any other value names no row and is ErrNotFound (component-forum
// invariant 9).
func ForumPathID(what, id string) (string, error) {
	if id == "" || len(id) > ForumIDMaxBytes || !utf8.ValidString(id) || strings.ContainsRune(id, 0) {
		return "", fmt.Errorf("%w: forum %s", ErrNotFound, what)
	}
	return id, nil
}

func forumBodyID(field, id string) error {
	if id == "" || len(id) > ForumIDMaxBytes || !utf8.ValidString(id) || strings.ContainsRune(id, 0) {
		return forumInvalid("%s must hold 1 to %d bytes", field, ForumIDMaxBytes)
	}
	return nil
}

func forumText(value string) bool {
	return utf8.ValidString(value) && !strings.ContainsRune(value, 0)
}

// ForumAuthorOf maps the typed actor of a post: a person to actor_type user
// and a Companion connection to actor_type companion. The owner never
// becomes the author of a Companion post (component-forum invariant 4). No
// other actor posts.
func ForumAuthorOf(actor core.Actor) (ForumAuthor, error) {
	switch actor.Role {
	case core.ActorHuman:
		userID, ok := strings.CutPrefix(actor.ID, "user:")
		if !ok || strings.TrimSpace(userID) == "" {
			return ForumAuthor{}, forumInvalid("the author must be a person or a Companion connection")
		}
		return ForumAuthor{ActorType: ForumActorUser, ActorID: actor.ID, ActorRole: actor.Role, UserID: userID}, nil
	case core.ActorCompanion:
		if !actor.Complete() {
			return ForumAuthor{}, forumInvalid("the Companion actor is incomplete")
		}
		return ForumAuthor{ActorType: ForumActorCompanion, ActorID: actor.ID, ActorRole: actor.Role, CompanionID: actor.CompanionID, OwnerUserID: actor.OwnerUserID, AgentHandle: actor.AgentHandle}, nil
	}
	return ForumAuthor{}, forumInvalid("the author must be a person or a Companion connection")
}

// ForumPerson returns the user ID of a person actor. A Companion or system
// actor has no private Forum state.
func ForumPerson(actor core.Actor) (string, bool) {
	if actor.Role != core.ActorHuman {
		return "", false
	}
	userID, ok := strings.CutPrefix(actor.ID, "user:")
	return userID, ok && strings.TrimSpace(userID) != ""
}

// NormalizeForumSubforumInput validates a create request and returns the
// sub-forum to store with a minted ID.
func NormalizeForumSubforumInput(workspaceID string, input ForumSubforumInput, now time.Time) (ForumSubforum, error) {
	if !ForumSlugPattern.MatchString(input.Slug) {
		return ForumSubforum{}, forumInvalid("slug must match %s", ForumSlugPattern.String())
	}
	name, err := normalizeForumSubforumName(input.Name)
	if err != nil {
		return ForumSubforum{}, err
	}
	if err := checkForumDescription(input.Description); err != nil {
		return ForumSubforum{}, err
	}
	rounds := ForumDefaultMaxAgentRounds
	if input.MaxAgentRounds != nil {
		rounds = *input.MaxAgentRounds
	}
	if rounds < 0 || rounds > ForumMaxAgentRoundsLimit {
		return ForumSubforum{}, forumInvalid("max_agent_rounds must be 0 to %d", ForumMaxAgentRoundsLimit)
	}
	id, err := NewForumID(ForumSubforumIDPrefix)
	if err != nil {
		return ForumSubforum{}, err
	}
	now = ForumTime(now)
	return ForumSubforum{ID: id, WorkspaceID: workspaceID, Slug: input.Slug, Name: name, Description: input.Description,
		HumansOnly: input.HumansOnly != nil && *input.HumansOnly, MaxAgentRounds: rounds, CreatedAt: now, UpdatedAt: now}, nil
}

func normalizeForumSubforumName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if !forumText(name) {
		return "", forumInvalid("name must be valid UTF-8 without NUL")
	}
	if count := utf8.RuneCountInString(name); count < 1 || count > ForumSubforumNameMaxRunes {
		return "", forumInvalid("name must hold 1 to %d characters", ForumSubforumNameMaxRunes)
	}
	return name, nil
}

func checkForumDescription(description string) error {
	if !forumText(description) || utf8.RuneCountInString(description) > ForumSubforumDescMaxRunes {
		return forumInvalid("description must hold at most %d characters of valid UTF-8", ForumSubforumDescMaxRunes)
	}
	return nil
}

// ApplyForumSubforumPatch validates patch against current and returns the
// next row and the fields that changed. A patch naming no field is
// ErrForumValidation.
func ApplyForumSubforumPatch(current ForumSubforum, patch ForumSubforumPatch, now time.Time) (ForumSubforum, []string, error) {
	if patch.Name == nil && patch.Description == nil && patch.HumansOnly == nil && patch.MaxAgentRounds == nil {
		return ForumSubforum{}, nil, forumInvalid("a patch must name name, description, humans_only, or max_agent_rounds")
	}
	next := CloneForumSubforum(current)
	var changed []string
	if patch.Name != nil {
		name, err := normalizeForumSubforumName(*patch.Name)
		if err != nil {
			return ForumSubforum{}, nil, err
		}
		if name != next.Name {
			next.Name, changed = name, append(changed, "name")
		}
	}
	if patch.Description != nil {
		if err := checkForumDescription(*patch.Description); err != nil {
			return ForumSubforum{}, nil, err
		}
		if *patch.Description != next.Description {
			next.Description, changed = *patch.Description, append(changed, "description")
		}
	}
	if patch.HumansOnly != nil && *patch.HumansOnly != next.HumansOnly {
		next.HumansOnly, changed = *patch.HumansOnly, append(changed, "humans_only")
	}
	if patch.MaxAgentRounds != nil {
		rounds := *patch.MaxAgentRounds
		if rounds < 0 || rounds > ForumMaxAgentRoundsLimit {
			return ForumSubforum{}, nil, forumInvalid("max_agent_rounds must be 0 to %d", ForumMaxAgentRoundsLimit)
		}
		if rounds != next.MaxAgentRounds {
			next.MaxAgentRounds, changed = rounds, append(changed, "max_agent_rounds")
		}
	}
	if len(changed) > 0 {
		next.UpdatedAt = ForumTime(now)
	}
	return next, changed, nil
}

// CheckForumSubmittedText applies the size caps to text as submitted, before
// secret redaction (component-forum invariants 6 and 9): a trimmed title of 1
// to 200 characters and a nonblank body of at most 32 KiB for a thread or
// 16 KiB for a comment. The Forum service calls it before redaction; the
// store accepts redacted text without a second cap, so redaction never
// creates another limit.
func CheckForumSubmittedText(kind, title, body string) error {
	if kind == ForumPostThread {
		trimmed := strings.TrimSpace(title)
		if !forumText(trimmed) {
			return forumInvalid("title must be valid UTF-8 without NUL")
		}
		if count := utf8.RuneCountInString(trimmed); count < 1 || count > ForumTitleMaxRunes {
			return forumInvalid("title must hold 1 to %d characters", ForumTitleMaxRunes)
		}
	}
	limit := ForumCommentBodyMaxBytes
	if kind == ForumPostThread {
		limit = ForumThreadBodyMaxBytes
	}
	if !forumText(body) || strings.TrimSpace(body) == "" {
		return forumInvalid("body must be nonblank valid UTF-8 without NUL")
	}
	if len(body) > limit {
		return forumInvalid("body must hold at most %d bytes", limit)
	}
	return nil
}

func normalizeForumStoredTitle(title string) (string, error) {
	title = strings.TrimSpace(title)
	if title == "" || !forumText(title) {
		return "", forumInvalid("title must be nonblank valid UTF-8 without NUL")
	}
	return title, nil
}

func checkForumStoredBody(body string) error {
	if strings.TrimSpace(body) == "" || !forumText(body) {
		return forumInvalid("body must be nonblank valid UTF-8 without NUL")
	}
	return nil
}

// NormalizeForumMentions validates resolved mentions: user IDs of 1 to 255
// bytes and handles that match the Companion handle rule. Repeats are
// dropped and first-occurrence order kept. The combined count bound is
// CheckForumMentionCount, judged after the locked post checks.
func NormalizeForumMentions(userIDs, handles []string) ([]string, []string, error) {
	users := []string{}
	for _, id := range userIDs {
		if id == "" || len(id) > ForumUserIDMaxBytes || !forumText(id) {
			return nil, nil, forumInvalid("mentioned user IDs must hold 1 to %d bytes", ForumUserIDMaxBytes)
		}
		if !slices.Contains(users, id) {
			users = append(users, id)
		}
	}
	outHandles := []string{}
	for _, handle := range handles {
		if !CompanionHandlePattern.MatchString(handle) {
			return nil, nil, forumInvalid("mentioned handles must match %s", CompanionHandlePattern.String())
		}
		if !slices.Contains(outHandles, handle) {
			outHandles = append(outHandles, handle)
		}
	}
	return users, outHandles, nil
}

// CheckForumMentionCount refuses more than 50 distinct resolved people and
// agents combined in one post (component-forum invariant 10).
func CheckForumMentionCount(users, handles []string) error {
	if len(users)+len(handles) > ForumMaxMentions {
		return forumInvalid("a post resolves at most %d mentions", ForumMaxMentions)
	}
	return nil
}

// NormalizeForumLinkInput checks one link target: a closed kind and a
// reference of 1 to 1,024 bytes. A repo_path reference is <repo>:<path>
// with both parts nonblank (component-forum invariant 12).
func NormalizeForumLinkInput(input ForumLinkInput) (ForumLinkInput, error) {
	switch input.TargetKind {
	case ForumLinkTask, ForumLinkRequirement, ForumLinkSystemDesign, ForumLinkDecision, ForumLinkFeedbackReport, ForumLinkRepoPath:
	default:
		return ForumLinkInput{}, forumInvalid("target_kind must be task, requirement, system_design, decision, feedback_report, or repo_path")
	}
	if input.TargetRef == "" || len(input.TargetRef) > ForumTargetRefMaxBytes || !forumText(input.TargetRef) {
		return ForumLinkInput{}, forumInvalid("target_ref must hold 1 to %d bytes", ForumTargetRefMaxBytes)
	}
	if input.TargetKind == ForumLinkRepoPath {
		repo, path, ok := strings.Cut(input.TargetRef, ":")
		if !ok || strings.TrimSpace(repo) == "" || strings.TrimSpace(path) == "" {
			return ForumLinkInput{}, forumInvalid("a repo_path target_ref must be <repo>:<path>")
		}
	}
	return input, nil
}

// ForumRepoPathRepo returns the repository part of a repo_path reference.
func ForumRepoPathRepo(ref string) string {
	repo, _, _ := strings.Cut(ref, ":")
	return repo
}

func normalizeForumClaim(claim *ForumClaim) (*ForumClaim, error) {
	if claim == nil {
		return nil, nil
	}
	if claim.WorkOrderID == "" && claim.SessionID == "" {
		return nil, nil
	}
	if claim.WorkOrderID == "" || claim.SessionID == "" {
		return nil, forumInvalid("work_order_id and session_id come together")
	}
	if err := forumBodyID("work_order_id", claim.WorkOrderID); err != nil {
		return nil, err
	}
	if len(claim.SessionID) > ForumSessionIDMaxBytes || !forumText(claim.SessionID) {
		return nil, forumInvalid("session_id must hold 1 to %d bytes", ForumSessionIDMaxBytes)
	}
	out := *claim
	return &out, nil
}

// NormalizeForumThreadInput checks every row-independent bound of a thread
// create before any lock: the sub-forum ID, the redacted text, at most 20
// initial links, the mentions, and the claim pair.
func NormalizeForumThreadInput(input ForumThreadInput) (ForumThreadInput, error) {
	if err := forumBodyID("subforum_id", input.SubforumID); err != nil {
		return ForumThreadInput{}, err
	}
	title, err := normalizeForumStoredTitle(input.Title)
	if err != nil {
		return ForumThreadInput{}, err
	}
	if err := checkForumStoredBody(input.Body); err != nil {
		return ForumThreadInput{}, err
	}
	if len(input.Links) > ForumMaxInitialLinks {
		return ForumThreadInput{}, forumInvalid("a thread starts with at most %d links", ForumMaxInitialLinks)
	}
	links := make([]ForumLinkInput, 0, len(input.Links))
	for _, link := range input.Links {
		normalized, err := NormalizeForumLinkInput(link)
		if err != nil {
			return ForumThreadInput{}, err
		}
		links = append(links, normalized)
	}
	users, handles, err := NormalizeForumMentions(input.MentionedUserIDs, input.MentionedHandles)
	if err != nil {
		return ForumThreadInput{}, err
	}
	claim, err := normalizeForumClaim(input.Claim)
	if err != nil {
		return ForumThreadInput{}, err
	}
	out := input
	out.Title, out.Links, out.MentionedUserIDs, out.MentionedHandles, out.Claim = title, links, users, handles, claim
	if input.HumansOnly != nil {
		value := *input.HumansOnly
		out.HumansOnly = &value
	}
	return out, nil
}

// NormalizeForumCommentInput checks every row-independent bound of a
// comment create before any lock.
func NormalizeForumCommentInput(input ForumCommentInput) (ForumCommentInput, error) {
	if input.ParentCommentID != "" {
		if err := forumBodyID("parent_comment_id", input.ParentCommentID); err != nil {
			return ForumCommentInput{}, err
		}
	}
	if err := checkForumStoredBody(input.Body); err != nil {
		return ForumCommentInput{}, err
	}
	users, handles, err := NormalizeForumMentions(input.MentionedUserIDs, input.MentionedHandles)
	if err != nil {
		return ForumCommentInput{}, err
	}
	claim, err := normalizeForumClaim(input.Claim)
	if err != nil {
		return ForumCommentInput{}, err
	}
	out := input
	out.MentionedUserIDs, out.MentionedHandles, out.Claim = users, handles, claim
	return out, nil
}

// CheckForumPage validates an optional page.
func CheckForumPage(page *PageQuery) error {
	if page == nil {
		return nil
	}
	if err := page.Validate(); err != nil {
		return forumInvalid("%s", err.Error())
	}
	return nil
}

// NormalizeForumThreadQuery checks a thread list query for actor. A
// Companion's UnreadOnly is ErrForumValidation (component-forum, Public
// surfaces). A sub-forum filter holds 1 to 128 bytes; one that names no
// sub-forum selects nothing.
func NormalizeForumThreadQuery(actor core.Actor, query ForumThreadQuery) (ForumThreadQuery, error) {
	if query.SubforumID != "" {
		if err := forumBodyID("subforum_id", query.SubforumID); err != nil {
			return ForumThreadQuery{}, err
		}
	}
	if query.State != "" && !query.State.Valid() {
		return ForumThreadQuery{}, forumInvalid("state must be open, resolved, or archived")
	}
	if query.Q != "" {
		if !forumText(query.Q) || utf8.RuneCountInString(query.Q) > ForumQueryMaxRunes {
			return ForumThreadQuery{}, forumInvalid("q must hold 1 to %d characters", ForumQueryMaxRunes)
		}
	}
	if query.UnreadOnly {
		if _, person := ForumPerson(actor); !person {
			return ForumThreadQuery{}, forumInvalid("unread_only is only for a person")
		}
	}
	if err := CheckForumPage(query.Page); err != nil {
		return ForumThreadQuery{}, err
	}
	return query, nil
}

// ApplyForumThreadPatch validates patch and returns the next thread and the
// fields that changed. A patch naming neither field is ErrForumValidation.
func ApplyForumThreadPatch(current ForumThread, patch ForumThreadPatch, now time.Time) (ForumThread, []string, error) {
	if patch.State == nil && patch.HumansOnly == nil {
		return ForumThread{}, nil, forumInvalid("a patch must name state, humans_only, or both")
	}
	if patch.State != nil && !patch.State.Valid() {
		return ForumThread{}, nil, forumInvalid("state must be open, resolved, or archived")
	}
	next := CloneForumThread(current)
	var changed []string
	if patch.State != nil && *patch.State != next.State {
		next.State, changed = *patch.State, append(changed, "state")
	}
	if patch.HumansOnly != nil && *patch.HumansOnly != next.HumansOnly {
		next.HumansOnly, changed = *patch.HumansOnly, append(changed, "humans_only")
	}
	if len(changed) > 0 {
		next.UpdatedAt = ForumTime(now)
	}
	return next, changed, nil
}

// NormalizeForumGraduation checks a graduation record: a key of 1 to 200
// bytes and a task ID of 1 to 128 bytes (component-forum invariant 13).
func NormalizeForumGraduation(input ForumGraduationInput) (ForumGraduationInput, error) {
	if input.IdempotencyKey == "" || len(input.IdempotencyKey) > ForumIdempotencyKeyMaxBytes || !forumText(input.IdempotencyKey) {
		return ForumGraduationInput{}, forumInvalid("idempotency_key must hold 1 to %d bytes", ForumIdempotencyKeyMaxBytes)
	}
	if err := forumBodyID("task_id", input.TaskID); err != nil {
		return ForumGraduationInput{}, err
	}
	return input, nil
}

// ForumClaimRow is the locked work-order row a claim-originated post names.
type ForumClaimRow struct {
	WorkOrderID       string
	TaskID            string
	State             core.WorkOrderState
	SessionID         string
	ClaimantID        string
	CompanionID       string
	LeaseExpiresAt    time.Time
	ExecutionDeadline time.Time
}

// JudgeForumClaim checks that the actor holds the live claim it names
// (component-forum invariant 5; component-mcp-protocol invariant 8): the
// order exists in the workspace, is claimed under the session, its lease
// and execution deadline lie ahead, its claimant is run:<owner> for the
// person or the connection's owner, and a Companion claim belongs to the
// posting connection. A person cannot use a Companion's claim. Any miss is
// ErrForumForbidden.
func JudgeForumClaim(actor core.Actor, claim ForumClaim, row *ForumClaimRow, now time.Time) error {
	if row == nil {
		return fmt.Errorf("%w: the claim is not live", ErrForumForbidden)
	}
	owner := ""
	switch actor.Role {
	case core.ActorHuman:
		owner, _ = ForumPerson(actor)
		if row.CompanionID != "" {
			return fmt.Errorf("%w: a person cannot post under a Companion claim", ErrForumForbidden)
		}
	case core.ActorCompanion:
		owner = actor.OwnerUserID
		if row.CompanionID == "" || row.CompanionID != actor.CompanionID {
			return fmt.Errorf("%w: the claim belongs to another caller", ErrForumForbidden)
		}
	default:
		return fmt.Errorf("%w: the claim belongs to another caller", ErrForumForbidden)
	}
	if row.State != core.WorkOrderClaimed || row.SessionID != claim.SessionID || owner == "" || row.ClaimantID != core.TaskRunClaimantID(owner) {
		return fmt.Errorf("%w: the claim is not live", ErrForumForbidden)
	}
	if !now.Before(row.LeaseExpiresAt) || (!row.ExecutionDeadline.IsZero() && !now.Before(row.ExecutionDeadline)) {
		return fmt.Errorf("%w: the claim is not live", ErrForumForbidden)
	}
	return nil
}

// JudgeForumHandle checks the agent handle of the context actor: none, or a
// Companion connection that currently registers it in the workspace
// (component-forum invariant 4). registered reports the locked roster read.
func JudgeForumHandle(actor core.Actor, registered bool) error {
	if actor.AgentHandle == "" {
		return nil
	}
	if actor.Role != core.ActorCompanion || !registered {
		return fmt.Errorf("%w: the agent handle is not registered by this caller", ErrForumForbidden)
	}
	return nil
}

// JudgeForumPost applies the locked judgments of a post in the shared order
// (component-forum, State and failure): the claim and handle (403), the
// archived sub-forum of a new thread or the archived thread of a comment
// (409), the service check (409 thread_humans_only), and then the claim post
// bound (429), with count read after the claim lock. claimErr is the result
// of JudgeForumClaim when the post names a claim.
func JudgeForumPost(state ForumPostState, claimErr, handleErr error, check ForumPostCheck, count func() (int, error)) error {
	if claimErr != nil {
		return claimErr
	}
	if handleErr != nil {
		return handleErr
	}
	switch state.Kind {
	case ForumPostThread:
		if state.Subforum.Archived() {
			return ErrForumSubforumArchived
		}
	case ForumPostComment:
		if state.Thread == nil || state.Thread.State == ForumThreadArchived {
			return ErrForumThreadArchived
		}
	}
	if check != nil {
		if err := check(cloneForumPostState(state)); err != nil {
			return err
		}
	}
	if state.ClaimOriginated {
		posts, err := count()
		if err != nil {
			return err
		}
		if posts >= ForumClaimPostLimit {
			return ErrForumClaimPostLimit
		}
	}
	return nil
}

func cloneForumPostState(state ForumPostState) ForumPostState {
	state.Subforum = CloneForumSubforum(state.Subforum)
	if state.Thread != nil {
		thread := CloneForumThread(*state.Thread)
		state.Thread = &thread
	}
	return state
}

// ForumLinkTuple is the full logical identity of a link, compared byte for
// byte (component-forum invariant 12).
type ForumLinkTuple struct {
	TargetKind string
	TargetRef  string
	Relation   string
}

// Tuple returns the logical identity of l.
func (l ForumThreadLink) Tuple() ForumLinkTuple {
	return ForumLinkTuple{l.TargetKind, l.TargetRef, l.Relation}
}

// PlanForumLinks decides which wanted links a thread gains: a tuple the
// thread or an earlier wanted entry already holds is skipped, and the new
// total must stay at most 100 distinct links, judged before any write
// (component-forum invariant 12). It returns the new links with minted IDs.
func PlanForumLinks(workspaceID, threadID, createdBy string, existing []ForumThreadLink, wanted []ForumLinkTuple, now time.Time) ([]ForumThreadLink, error) {
	held := map[ForumLinkTuple]bool{}
	for _, link := range existing {
		held[link.Tuple()] = true
	}
	now = ForumTime(now)
	var out []ForumThreadLink
	for _, tuple := range wanted {
		if held[tuple] {
			continue
		}
		held[tuple] = true
		id, err := NewForumID(ForumLinkIDPrefix)
		if err != nil {
			return nil, err
		}
		out = append(out, ForumThreadLink{ID: id, WorkspaceID: workspaceID, ThreadID: threadID, TargetKind: tuple.TargetKind, TargetRef: tuple.TargetRef, Relation: tuple.Relation, CreatedBy: createdBy, CreatedAt: now})
	}
	if len(existing)+len(out) > ForumMaxThreadLinks {
		return nil, forumInvalid("a thread holds at most %d links", ForumMaxThreadLinks)
	}
	return out, nil
}

// ForumPostLinkTuples returns the wanted links of a post: its initial links
// as related links and, for a claim-originated post, the origin task link.
func ForumPostLinkTuples(links []ForumLinkInput, claimTaskID string) []ForumLinkTuple {
	out := make([]ForumLinkTuple, 0, len(links)+1)
	for _, link := range links {
		out = append(out, ForumLinkTuple{link.TargetKind, link.TargetRef, ForumRelationRelated})
	}
	if claimTaskID != "" {
		out = append(out, ForumLinkTuple{ForumLinkTask, claimTaskID, ForumRelationOrigin})
	}
	return out
}

// SortForumLinks orders links by creation time, then ID.
func SortForumLinks(links []ForumThreadLink) {
	slices.SortFunc(links, func(a, b ForumThreadLink) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
}

// ForumHasUnread is the unread rule: no read row, or a read mark before the
// thread's last activity (component-forum invariant 14).
func ForumHasUnread(lastRead *time.Time, lastActivity time.Time) bool {
	return lastRead == nil || lastRead.Before(lastActivity)
}

// ForumThreadMatches is the in-memory form of the thread filters: exact
// sub-forum and state, and q as a literal, case-sensitive substring of the
// title or the body with no folding and no wildcard.
func ForumThreadMatches(thread ForumThread, query ForumThreadQuery) bool {
	if query.SubforumID != "" && thread.SubforumID != query.SubforumID {
		return false
	}
	if query.State != "" && thread.State != query.State {
		return false
	}
	if query.Q != "" && !strings.Contains(thread.Title, query.Q) && !strings.Contains(thread.Body, query.Q) {
		return false
	}
	return true
}

// ForumPageBounds returns the slice bounds of page over total rows. A nil
// page selects every row; a page past the end selects none.
func ForumPageBounds(total int, page *PageQuery) (int, int) {
	if page == nil {
		return 0, total
	}
	start := min(page.Offset, total)
	return start, min(start+page.Limit, total)
}

// EncodeForumList stores a list as JSON text, never null.
func EncodeForumList(values []string) []byte {
	if values == nil {
		values = []string{}
	}
	encoded, _ := json.Marshal(values)
	return encoded
}

// DecodeForumList reads a stored JSON list.
func DecodeForumList(raw []byte) ([]string, error) {
	values := []string{}
	if len(raw) == 0 {
		return values, nil
	}
	if err := json.Unmarshal(raw, &values); err != nil {
		return nil, err
	}
	if values == nil {
		values = []string{}
	}
	return values, nil
}

// ForumMentionsOf builds resolved person mentions in stored order with the
// display names read now. A user without a name keeps an empty one, so an
// old post never loses a mention when membership changes.
func ForumMentionsOf(userIDs []string, names map[string]string) []ForumMention {
	out := make([]ForumMention, 0, len(userIDs))
	for _, id := range userIDs {
		out = append(out, ForumMention{UserID: id, DisplayName: names[id]})
	}
	return out
}

// CloneForumSubforum, CloneForumThread, CloneForumComment, and
// CloneForumLinks deep-copy records, so no caller shares a slice or pointer
// with stored state.
func CloneForumSubforum(s ForumSubforum) ForumSubforum {
	if s.ArchivedAt != nil {
		at := *s.ArchivedAt
		s.ArchivedAt = &at
	}
	return s
}

func CloneForumThread(t ForumThread) ForumThread {
	t.MentionedUsers = append([]ForumMention{}, t.MentionedUsers...)
	t.MentionedHandles = append([]string{}, t.MentionedHandles...)
	if t.HasUnread != nil {
		value := *t.HasUnread
		t.HasUnread = &value
	}
	return t
}

func CloneForumComment(c ForumComment) ForumComment {
	c.MentionedUsers = append([]ForumMention{}, c.MentionedUsers...)
	c.MentionedHandles = append([]string{}, c.MentionedHandles...)
	return c
}

func CloneForumLinks(links []ForumThreadLink) []ForumThreadLink {
	return append([]ForumThreadLink{}, links...)
}

// SortForumMembers orders members by display name, then user ID, by exact
// byte comparison on every backend.
func SortForumMembers(members []ForumMember) {
	slices.SortFunc(members, func(a, b ForumMember) int {
		if c := strings.Compare(a.DisplayName, b.DisplayName); c != 0 {
			return c
		}
		return strings.Compare(a.UserID, b.UserID)
	})
}
