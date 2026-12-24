package github

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/docsconfig"
)

type DocumentationPolicyDiscovery struct {
	Revision string
	State    string // present | absent | malformed | unavailable (known declaration) | unknown
	Bytes    []byte
	Policy   *docsconfig.Config
	// Reason names the read or check that failed, for every state but present
	// and absent. A refusal shows it, so it never holds file contents, GitHub
	// text, or a credential.
	Reason string
	// Limit is set when a used-up GitHub request limit stopped the read.
	Limit *RequestLimit `json:"-"`
}

// RequestLimit is a used-up GitHub request limit without the response that
// reported it. RetryAt is zero when GitHub gave no time.
type RequestLimit struct{ RetryAt time.Time }

// requestLimit keeps only the limit and its time from err, so no error text
// can reach a reader through it. It is nil for every other failure.
func requestLimit(err error) *RequestLimit {
	retryAt, limited := RateLimitRetryAt(err)
	if !limited {
		return nil
	}
	return &RequestLimit{RetryAt: retryAt}
}

// DiscoverDocumentationPolicy checks only the root and declaration directory at the PR base SHA.
// Only absent proves that the repository has no declaration. Every other state
// but present carries the reason, so a caller never takes a failed read for a
// repository without documentation rules.
func (c *AppClient) DiscoverDocumentationPolicy(ctx context.Context, st AppStore, workspace, slug, revision string) DocumentationPolicyDiscovery {
	d := DocumentationPolicyDiscovery{Revision: revision, State: "unknown"}
	found := c.readConveyorFile(ctx, st, workspace, slug, revision, "docs.yaml", docsconfig.MaxFileBytes)
	d.State, d.Reason, d.Limit = found.state, found.reason, found.limit
	if found.state != "present" {
		return d
	}
	d.Bytes = found.data
	policy, err := docsconfig.Parse(found.data)
	if err != nil {
		// The parser's error can quote the file, so the reason is fixed text.
		d.State, d.Reason = "malformed", "the documentation declaration could not be parsed"
		return d
	}
	d.Policy = policy
	return d
}

// conveyorFile is what readConveyorFile found: state is present, absent,
// malformed, unavailable (a located file that could not be read), or unknown
// (the revision or the repository could not be read). reason describes every
// state but present and absent without naming the file's contents. limit is
// set when a used-up GitHub request limit failed the read.
type conveyorFile struct {
	state  string
	data   []byte
	reason string
	limit  *RequestLimit
}

// readConveyorFile reads .conveyor/<name> at revision with the workspace App
// token. It reads only the commit, the root tree, the .conveyor tree, and the
// file's blob, so a declaration is always read at the named commit and never
// at a branch head (DEC-71; component-risk-review invariant 6).
func (c *AppClient) readConveyorFile(ctx context.Context, st AppStore, workspace, slug, revision, name string, maxBytes int) conveyorFile {
	unknown := func(reason string, err error) conveyorFile {
		return conveyorFile{state: "unknown", reason: reason, limit: requestLimit(err)}
	}
	sha, err := hex.DecodeString(revision)
	if err != nil || len(sha) != 20 || strings.ToLower(revision) != revision {
		return unknown("the base revision is not a full commit SHA", nil)
	}
	parts := strings.Split(slug, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" || strings.ContainsAny(slug, "?#%\\") {
		return unknown("the repository slug is not owner/name", nil)
	}
	token, err := c.WorkspaceToken(ctx, st, workspace)
	if err != nil {
		return unknown("the workspace GitHub App token is unavailable", err)
	}
	if err = c.RequireRepository(ctx, workspace, token, slug); err != nil {
		return unknown("the workspace GitHub App cannot read the repository", err)
	}
	client, base := c.HTTP, c.BaseURL
	if client == nil {
		client = http.DefaultClient
	}
	if base == "" {
		base = "https://api.github.com"
	}
	r := &restClient{http: client, baseURL: strings.TrimRight(base, "/"), token: token, identity: AppIdentity(workspace)}
	get := func(endpoint string, target any) error {
		for attempt := 0; ; attempt++ {
			raw, _, status, err := r.request(ctx, http.MethodGet, endpoint, "application/vnd.github+json", nil)
			if err == nil {
				return json.Unmarshal(raw, target)
			}
			if attempt == 2 || status != 0 && status != http.StatusTooManyRequests && status < 500 {
				return err
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(attempt+1) * 100 * time.Millisecond):
			}
		}
	}
	var commit struct {
		SHA  string `json:"sha"`
		Tree struct {
			SHA string `json:"sha"`
		} `json:"tree"`
	}
	if err = get("/repos/"+slug+"/git/commits/"+revision, &commit); err != nil || commit.SHA != revision || commit.Tree.SHA == "" {
		return unknown("the base commit could not be read", err)
	}
	type treeEntry struct{ Path, Mode, Type, SHA string }
	type gitTree struct {
		Truncated bool        `json:"truncated"`
		SHA       string      `json:"sha"`
		Entries   []treeEntry `json:"tree"`
	}
	var tree gitTree
	if err = get("/repos/"+slug+"/git/trees/"+commit.Tree.SHA, &tree); err != nil || tree.SHA != commit.Tree.SHA || tree.Entries == nil {
		return unknown("the base commit's tree could not be read", err)
	}
	directorySHA := ""
	for _, entry := range tree.Entries {
		if entry.Path == ".conveyor" && entry.Type == "tree" {
			directorySHA = entry.SHA
			break
		}
	}
	if directorySHA == "" {
		if !tree.Truncated {
			return conveyorFile{state: "absent"}
		}
		return unknown("the base commit's tree listing is truncated", nil)
	}
	var directory gitTree
	if err = get("/repos/"+slug+"/git/trees/"+directorySHA, &directory); err != nil || directory.SHA != directorySHA || directory.Entries == nil {
		return unknown("the .conveyor directory could not be read", err)
	}
	blobOID, mode, kind := "", "", ""
	for _, entry := range directory.Entries {
		if entry.Path == name {
			blobOID, mode, kind = entry.SHA, entry.Mode, entry.Type
			break
		}
	}
	if blobOID == "" {
		if !directory.Truncated {
			return conveyorFile{state: "absent"}
		}
		return unknown("the .conveyor directory listing is truncated", nil)
	}
	if kind != "blob" || mode != "100644" && mode != "100755" {
		return conveyorFile{state: "malformed", reason: "the declaration is not a regular file"}
	}
	var blob struct {
		Encoding, Content string
		Size              int
	}
	if err = get("/repos/"+slug+"/git/blobs/"+blobOID, &blob); err != nil {
		return conveyorFile{state: "unavailable", reason: "the declaration blob could not be read", limit: requestLimit(err)}
	}
	data, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(blob.Content, "\n", ""))
	if err != nil || blob.Encoding != "base64" || len(data) != blob.Size {
		return conveyorFile{state: "malformed", reason: "the declaration blob is not readable base64 content"}
	}
	if len(data) > maxBytes {
		return conveyorFile{state: "malformed", reason: fmt.Sprintf("the declaration exceeds %d bytes", maxBytes)}
	}
	return conveyorFile{state: "present", data: data}
}

// AgentAuthoredPullRequestBody excludes generated lifecycle and verification regions.
func AgentAuthoredPullRequestBody(body string) string {
	body = strings.ReplaceAll(body, "\r\n", "\n")
	body, _ = preserveVerificationRegions(body)
	if start := strings.Index(body, pullRequestLifecycleMarker); start >= 0 {
		end := legacyPullRequestLifecycleEnd(body[start:]) + start
		body = body[:start] + body[end:]
	}
	return strings.TrimSpace(body)
}
