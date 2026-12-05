package workorder

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

const (
	reviewMaterialDiffPart        = "diff"
	reviewMaterialDescriptionPart = "pull_request_description"
	// reviewMaterialDefaultMaxBytes is the encoded-result budget when the
	// caller names none.
	reviewMaterialDefaultMaxBytes = 64 << 10
)

// ReviewMaterialRequest asks for one page of a review order's change text or
// pull request description. Part is diff or pull_request_description,
// DescriptionSHA256 binds a description read to the description the order
// delivered, and MaxBytes is the tools/call body budget.
type ReviewMaterialRequest struct {
	Part              string
	Path              string
	ByteOffset        int
	DescriptionSHA256 string
	MaxBytes          int
	// ClientID is the JSON-RPC id of the tools/call that carries this page.
	// The page budget is measured on the same envelope handleMCP writes, so a
	// long id shrinks the page instead of pushing the body over the bound
	// (component-mcp-protocol invariant 19).
	ClientID json.RawMessage
}

// ReviewMaterialPage is one page of review material under the caller's live
// claim. It names the two compared commits, so a page read is bound to the
// same comparison the order delivered (component-work-orders invariant 68;
// req-review-gates-evidence AC-13.3, AC-13.4).
type ReviewMaterialPage struct {
	Part              string `json:"part"`
	Path              string `json:"path,omitempty"`
	BaselineSHA       string `json:"baseline_sha"`
	HeadSHA           string `json:"head_sha"`
	Scope             string `json:"scope"`
	ByteOffset        int    `json:"byte_offset"`
	NextByteOffset    *int   `json:"next_byte_offset,omitempty"`
	TotalBytes        int    `json:"total_bytes"`
	Text              string `json:"text"`
	DescriptionSHA256 string `json:"pull_request_description_sha256,omitempty"`
}

// ReadReviewMaterial returns one page of a review order's change text or pull
// request description under the caller's own live claim. It serves a review
// order, or a risk order that rates a head, and refuses every other stage and
// a plan subject. A read records no context observation and changes no claim,
// lease, or order (component-work-orders invariant 68;
// req-review-gates-evidence AC-13.3, AC-13.4, AC-13.5).
func (s *Service) ReadReviewMaterial(ctx context.Context, id, session string, req ReviewMaterialRequest) (ReviewMaterialPage, error) {
	order, err := s.authorizedSession(ctx, id, session, false)
	if err != nil {
		return ReviewMaterialPage{}, err
	}
	if !order.ExecutionDeadline.IsZero() && !order.ExecutionDeadline.After(time.Now()) {
		return ReviewMaterialPage{}, store.ErrWorkOrderClaimUnauthorized
	}
	task, err := s.Store.GetTask(ctx, order.TaskID)
	if err != nil {
		return ReviewMaterialPage{}, err
	}
	var comparison dispatch.ReviewComparison
	switch order.Stage {
	case core.StageReview:
		events, eventsErr := s.Store.ListCompactEvents(ctx, task.ID)
		if eventsErr != nil {
			return ReviewMaterialPage{}, eventsErr
		}
		comparison, err = comparisonForOrder(order, task, events)
		if err != nil {
			return ReviewMaterialPage{}, err
		}
	case core.StageRisk:
		contract, riskComparison, riskErr := s.riskSubject(ctx, task, order)
		if riskErr != nil {
			return ReviewMaterialPage{}, riskErr
		}
		if contract.Subject.Kind() != riskpolicy.RiskSubjectHead {
			return ReviewMaterialPage{}, store.Refusef("risk order %s rates a plan; read_review_material serves a head subject", id)
		}
		comparison = riskComparison
	default:
		return ReviewMaterialPage{}, store.Refusef("work order %s is a %s order; read_review_material serves a review or head-risk order", id, order.Stage)
	}
	cfg, err := s.config(ctx)
	if err != nil {
		return ReviewMaterialPage{}, err
	}
	repo, ok := cfg.Repo(task.Repo)
	if !ok || repo.GitHub == "" {
		return ReviewMaterialPage{}, fmt.Errorf("repository %s has no GitHub repository to read", task.Repo)
	}
	if req.ByteOffset < 0 {
		return ReviewMaterialPage{}, store.Refusef("byte_offset must not be negative")
	}
	if req.Part != reviewMaterialDiffPart && req.Part != reviewMaterialDescriptionPart {
		return ReviewMaterialPage{}, store.Refusef("part must be diff or pull_request_description")
	}
	var text, selectedPath, digest string
	switch req.Part {
	case reviewMaterialDiffPart:
		diff, readErr := s.cachedReviewDiff(ctx, repo.GitHub, comparison.BaselineSHA, comparison.HeadSHA)
		if readErr != nil {
			return ReviewMaterialPage{}, readErr
		}
		if len(diff) > 25<<20 {
			return ReviewMaterialPage{}, fmt.Errorf("review diff exceeds the 25 MiB input limit")
		}
		if req.Path == "" {
			text = diff
			break
		}
		entry, selectErr := selectDiffEntry(parseDiffEntries(diff), req.Path)
		if selectErr != nil {
			return ReviewMaterialPage{}, selectErr
		}
		text, selectedPath = entry.text, entry.summary.Path
	case reviewMaterialDescriptionPart:
		if req.Path != "" {
			return ReviewMaterialPage{}, store.Refusef("path is not accepted for a pull request description read")
		}
		description, readErr := s.reviewPRDescription(ctx, repo.GitHub, task.Branch)
		if readErr != nil {
			return ReviewMaterialPage{}, readErr
		}
		sum := sha256.Sum256([]byte(description))
		digest = hex.EncodeToString(sum[:])
		if req.DescriptionSHA256 == "" || req.DescriptionSHA256 != digest {
			return ReviewMaterialPage{}, fmt.Errorf("pull request description changed: restart read")
		}
		text = description
	}
	// The forge read above can take time. Reload the claim and refuse unless
	// the same attempt still holds a live claim with a future execution
	// deadline. A release, expiry, cancellation, replacement claim, or submit
	// during the read returns no text (component-work-orders invariant 68;
	// req-review-gates-evidence AC-13.5).
	latest, authErr := s.authorizedSession(ctx, id, session, false)
	if authErr != nil || latest.AttemptID != order.AttemptID || (!latest.ExecutionDeadline.IsZero() && !latest.ExecutionDeadline.After(time.Now())) {
		return ReviewMaterialPage{}, store.ErrWorkOrderClaimUnauthorized
	}
	return reviewMaterialPage(req, comparison, selectedPath, text, digest)
}

// reviewDiffCacheLimit bounds the process-local comparison cache. Four covers
// a seat paging one head while another seat pages a different pair.
const reviewDiffCacheLimit = 4

type cachedReviewDiff struct {
	repo, baseline, head, diff string
}

// cachedReviewDiff returns one comparison, fetching it at most once per
// repository and SHA pair. Access is checked before a hit and before a miss,
// so a later denial, a disconnected App, or a replaced installation returns
// no text. The checked forge context is reused for the fetch. An error or a
// diff over the 25 MiB limit is not stored.
func (s *Service) cachedReviewDiff(ctx context.Context, repo, baseline, head string) (string, error) {
	checked, err := s.reviewDiffAccess(ctx, repo)
	if err != nil {
		return "", err
	}
	if diff, ok := s.lookupCachedReviewDiff(repo, baseline, head); ok {
		return diff, nil
	}
	diff, err := s.fetchReviewDiff(checked, repo, baseline, head)
	if err != nil || len(diff) > 25<<20 {
		return diff, err
	}
	s.storeCachedReviewDiff(repo, baseline, head, diff)
	return diff, nil
}

// reviewDiffAccess resolves the workspace GitHub App before comparison text
// leaves this process. A test that injects ReviewDiffBetween and installs no
// App has no forge identity to check.
func (s *Service) reviewDiffAccess(ctx context.Context, repo string) (context.Context, error) {
	if s.ReviewDiffBetween != nil && s.GitHubApps == nil && s.WorkspaceGitHubApps == nil {
		return ctx, nil
	}
	return s.workspaceForgeContext(ctx, repo)
}

func (s *Service) fetchReviewDiff(ctx context.Context, repo, baseline, head string) (string, error) {
	if s.ReviewDiffBetween != nil {
		return s.ReviewDiffBetween(ctx, repo, baseline, head)
	}
	return github.DiffBetween(ctx, repo, baseline, head)
}

func (s *Service) lookupCachedReviewDiff(repo, baseline, head string) (string, bool) {
	s.reviewDiffMu.Lock()
	defer s.reviewDiffMu.Unlock()
	for _, entry := range s.reviewDiffCache {
		if entry.repo == repo && entry.baseline == baseline && entry.head == head {
			return entry.diff, true
		}
	}
	return "", false
}

func (s *Service) storeCachedReviewDiff(repo, baseline, head, diff string) {
	s.reviewDiffMu.Lock()
	defer s.reviewDiffMu.Unlock()
	for _, entry := range s.reviewDiffCache {
		if entry.repo == repo && entry.baseline == baseline && entry.head == head {
			return
		}
	}
	s.reviewDiffCache = append(s.reviewDiffCache, cachedReviewDiff{repo: repo, baseline: baseline, head: head, diff: diff})
	if len(s.reviewDiffCache) <= reviewDiffCacheLimit {
		return
	}
	excess := len(s.reviewDiffCache) - reviewDiffCacheLimit
	for i := range s.reviewDiffCache[:excess] {
		s.reviewDiffCache[i] = cachedReviewDiff{}
	}
	kept := make([]cachedReviewDiff, reviewDiffCacheLimit)
	copy(kept, s.reviewDiffCache[excess:])
	s.reviewDiffCache = kept
}

// ForgetCachedReviewDiff drops the process-local comparison cache. A test that
// swaps the forge stub under the same recorded SHAs calls it so the next read
// fetches the new text.
func (s *Service) ForgetCachedReviewDiff() {
	s.reviewDiffMu.Lock()
	s.reviewDiffCache = nil
	s.reviewDiffMu.Unlock()
}

// selectDiffEntry picks the change_summary entry a path names. It matches the
// new path first, then the single entry whose previous path matches. A
// previous path shared by several entries is refused and names their paths
// (component-work-orders invariant 68).
func selectDiffEntry(entries []diffEntry, path string) (diffEntry, error) {
	for _, entry := range entries {
		if entry.summary.Path == path {
			return entry, nil
		}
	}
	var shared []diffEntry
	for _, entry := range entries {
		if entry.summary.PreviousPath == path {
			shared = append(shared, entry)
		}
	}
	switch len(shared) {
	case 0:
		return diffEntry{}, store.Refusef("path %q is not in change_summary", path)
	case 1:
		return shared[0], nil
	default:
		paths := make([]string, 0, len(shared))
		for _, entry := range shared {
			paths = append(paths, entry.summary.Path)
		}
		return diffEntry{}, store.Refusef("path %q is a previous path of several changed paths: %s", path, strings.Join(paths, ", "))
	}
}

// reviewMaterialPage cuts one page so its encoded tools/call body fits the
// budget. The page ends at the last line break that fits, or, when one line
// does not fit, at the last whole UTF-8 character that fits, so every page but
// the last advances (component-work-orders invariant 68;
// component-mcp-protocol invariant 19).
func reviewMaterialPage(req ReviewMaterialRequest, comparison dispatch.ReviewComparison, path, text, digest string) (ReviewMaterialPage, error) {
	budget := req.MaxBytes
	if budget <= 0 {
		budget = reviewMaterialDefaultMaxBytes
	}
	offset := req.ByteOffset
	if offset > len(text) {
		return ReviewMaterialPage{}, store.Refusef("byte_offset %d exceeds the %d bytes of change text", offset, len(text))
	}
	if offset < len(text) && !utf8.RuneStart(text[offset]) {
		return ReviewMaterialPage{}, store.Refusef("byte_offset %d is inside a UTF-8 character: pass the next_byte_offset the previous page returned", offset)
	}
	page := ReviewMaterialPage{
		Part:              req.Part,
		Path:              path,
		BaselineSHA:       comparison.BaselineSHA,
		HeadSHA:           comparison.HeadSHA,
		Scope:             comparison.Scope,
		ByteOffset:        offset,
		TotalBytes:        len(text),
		DescriptionSHA256: digest,
	}
	if offset == len(text) {
		page.Text = ""
		if reviewMaterialBodyBytes(page, req.ClientID) > budget {
			return ReviewMaterialPage{}, fmt.Errorf("review material page exceeds the %d-byte output budget", budget)
		}
		return page, nil
	}
	end := reviewMaterialPageEnd(page, req.ClientID, text, offset, budget)
	if end == offset {
		return ReviewMaterialPage{}, fmt.Errorf("review material page exceeds the %d-byte output budget", budget)
	}
	if end < len(text) {
		// Prefer a page boundary at a line break so the next page starts a
		// whole line. A single line longer than the budget keeps the rune
		// boundary the search chose.
		if breakAt := strings.LastIndexByte(text[offset:end], '\n'); breakAt >= 0 {
			end = offset + breakAt + 1
		}
	}
	page.Text = text[offset:end]
	if end < len(text) {
		next := end
		page.NextByteOffset = &next
	}
	if reviewMaterialBodyBytes(page, req.ClientID) > budget {
		return ReviewMaterialPage{}, fmt.Errorf("review material page exceeds the %d-byte output budget", budget)
	}
	return page, nil
}

// reviewMaterialPageEnd finds the largest rune-aligned end whose page fits
// the budget. Escaping only grows a longer prefix, so a binary search over
// the real encoder holds for quotes, backslashes, control characters, and
// multi-byte runes.
func reviewMaterialPageEnd(page ReviewMaterialPage, id json.RawMessage, text string, offset, budget int) int {
	fits := func(end int) bool {
		candidate := page
		candidate.Text = text[offset:end]
		next := len(text)
		candidate.NextByteOffset = &next
		return reviewMaterialBodyBytes(candidate, id) <= budget
	}
	low, high := offset, len(text)
	for low < high {
		middle := low + (high-low+1)/2
		for middle > low && middle < len(text) && !utf8.RuneStart(text[middle]) {
			middle--
		}
		if middle == low {
			_, width := utf8.DecodeRuneInString(text[low:])
			if low+width > high || !fits(low+width) {
				break
			}
			low += width
			continue
		}
		if fits(middle) {
			low = middle
		} else {
			high = middle - 1
		}
	}
	return low
}

// reviewMaterialBodyBytes measures the tools/call body that carries one page.
// handleMCP marshals the page, embeds that JSON as content[0].text, and then
// encodes the envelope, so the text is escaped twice. The envelope includes the
// caller's actual JSON-RPC id, so a long id shrinks the page instead of
// overflowing the bound (component-mcp-protocol invariant 19).
func reviewMaterialBodyBytes(page ReviewMaterialPage, id json.RawMessage) int {
	data, err := json.Marshal(page)
	if err != nil {
		return 1 << 30
	}
	envelope := struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id,omitempty"`
		Result  struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}{JSONRPC: "2.0", ID: id}
	envelope.Result.Content = []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}{{Type: "text", Text: string(data)}}
	body, err := json.Marshal(envelope)
	if err != nil {
		return 1 << 30
	}
	return len(body) + 1 // writeRPC's encoder adds a trailing newline.
}
