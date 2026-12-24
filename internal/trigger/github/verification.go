package github

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/verification"
)

// VerificationDiscovery contains only exact-revision repository observations.
// Repository content grants no execution authority (DEC-43; component-verification-runner).
type VerificationDiscovery struct {
	Revision       string                              `json:"revision"`
	State          string                              `json:"state"`
	ManifestBytes  []byte                              `json:"manifest_bytes,omitempty"`
	ManifestHash   string                              `json:"manifest_hash,omitempty"`
	Manifest       *verification.Manifest              `json:"manifest,omitempty"`
	Trees          map[string][]verification.TreeEntry `json:"trees,omitempty"`
	MetadataHashes map[string]string                   `json:"metadata_hashes,omitempty"`
}

func (c *AppClient) DiscoverVerification(ctx context.Context, st AppStore, workspace, slug, revision string) VerificationDiscovery {
	d := VerificationDiscovery{Revision: revision, State: "unavailable"}
	sha, err := hex.DecodeString(revision)
	if err != nil || (len(sha) != 20 && len(sha) != 32) || strings.ToLower(revision) != revision {
		d.State = "unknown_revision"
		return d
	}
	parts := strings.Split(slug, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" || strings.ContainsAny(slug, "?#%\\") {
		return d
	}
	token, err := c.WorkspaceToken(ctx, st, workspace)
	if err != nil {
		d.State = readFailureState(err, 0)
		return d
	}
	if err = c.RequireRepository(ctx, workspace, token, slug); err != nil {
		d.State = readFailureState(err, 0)
		return d
	}
	client, base := c.HTTP, c.BaseURL
	if client == nil {
		client = http.DefaultClient
	}
	if base == "" {
		base = "https://api.github.com"
	}
	r := &restClient{http: client, baseURL: strings.TrimRight(base, "/"), token: token, identity: AppIdentity(workspace)}
	get := func(endpoint string, target any) bool {
		raw, _, status, err := r.request(ctx, http.MethodGet, endpoint, "application/vnd.github+json", nil)
		if err != nil {
			d.State = readFailureState(err, status)
			return false
		}
		if json.Unmarshal(raw, target) != nil {
			d.State = "malformed"
			return false
		}
		return true
	}
	var commit struct {
		SHA  string `json:"sha"`
		Tree struct {
			SHA string `json:"sha"`
		} `json:"tree"`
	}
	if !get("/repos/"+slug+"/git/commits/"+revision, &commit) {
		return d
	}
	if commit.SHA != revision || commit.Tree.SHA == "" {
		d.State = "unknown_revision"
		return d
	}
	var tree struct {
		Truncated bool                                     `json:"truncated"`
		SHA       string                                   `json:"sha"`
		Entries   []struct{ Path, Mode, Type, SHA string } `json:"tree"`
	}
	if !get("/repos/"+slug+"/git/trees/"+commit.Tree.SHA+"?recursive=1", &tree) {
		return d
	}
	if tree.Truncated {
		d.State = "truncated"
		return d
	}
	if tree.SHA != commit.Tree.SHA || tree.Entries == nil {
		d.State = "malformed"
		return d
	}
	entries := map[string]verification.TreeEntry{}
	for _, e := range tree.Entries {
		oid, oidErr := hex.DecodeString(e.SHA)
		validMode := e.Type == "blob" && (e.Mode == "100644" || e.Mode == "100755" || e.Mode == "120000") || e.Type == "tree" && e.Mode == "040000" || e.Type == "commit" && e.Mode == "160000"
		if _, found := entries[e.Path]; found || e.Path == "" || path.IsAbs(e.Path) || path.Clean(e.Path) != e.Path || e.Path == ".." || strings.HasPrefix(e.Path, "../") || oidErr != nil || (len(oid) != 20 && len(oid) != 32) || !validMode {
			d.State = "malformed"
			return d
		}
		entries[e.Path] = verification.TreeEntry{Path: e.Path, Mode: e.Mode, BlobOID: e.SHA}
	}
	m, exists := entries[".conveyor/kits/manifest.yaml"]
	if !exists {
		d.State = "no_manifest"
		return d
	}
	if m.Mode != "100644" && m.Mode != "100755" {
		d.State = "malformed"
		return d
	}
	var blob struct {
		Encoding, Content string
		Size              int
	}
	if !get("/repos/"+slug+"/git/blobs/"+m.BlobOID, &blob) {
		if d.State == "unknown_revision" {
			d.State = "unavailable"
		}
		return d
	}
	data, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(blob.Content, "\n", ""))
	if err != nil || blob.Encoding != "base64" || len(data) != blob.Size || len(data) > verification.MaxManifestBytes {
		d.State = "truncated"
		return d
	}
	d.ManifestBytes = data
	d.ManifestHash = fmt.Sprintf("%x", sha256.Sum256(data))
	d.MetadataHashes = map[string]string{".conveyor/kits/manifest.yaml": d.ManifestHash}
	symlinks := map[string]string{}
	var check func(string, string) error
	check = func(boundary, relative string) error {
		for depth := 0; depth < 40; depth++ {
			if path.IsAbs(relative) || relative == ".." || strings.HasPrefix(relative, "../") || (boundary != "." && relative != boundary && !strings.HasPrefix(relative, boundary+"/")) {
				return fmt.Errorf("path escapes kit")
			}
			if relative == "." {
				return nil
			}
			resolved := false
			for p := relative; p != "."; p = path.Dir(p) {
				e, ok := entries[p]
				if !ok {
					continue
				}
				if e.Mode == "160000" {
					return fmt.Errorf("gitlink cannot expand verification scope")
				}
				if e.Mode != "120000" {
					continue
				}
				target, ok := symlinks[p]
				if !ok {
					var link struct {
						Encoding, Content string
						Size              int
					}
					if !get("/repos/"+slug+"/git/blobs/"+e.BlobOID, &link) {
						return fmt.Errorf("symlink metadata unavailable")
					}
					raw, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(link.Content, "\n", ""))
					if err != nil || link.Encoding != "base64" || len(raw) != link.Size || len(raw) > 4096 {
						return fmt.Errorf("invalid symlink metadata")
					}
					target = string(raw)
					symlinks[p] = target
					d.MetadataHashes[p] = fmt.Sprintf("%x", sha256.Sum256(raw))
				}
				if path.IsAbs(target) {
					return fmt.Errorf("symlink escapes repository")
				}
				suffix := strings.TrimPrefix(relative, p)
				relative = path.Clean(path.Join(path.Dir(p), target) + suffix)
				resolved = true
				break
			}
			if resolved {
				continue
			}
			if _, ok := entries[relative]; !ok {
				return os.ErrNotExist
			}
			return nil
		}
		return fmt.Errorf("symlink cycle")
	}
	d.State = "present"
	d.Manifest, err = verification.Parse(bytes.NewReader(data), check)
	if d.Manifest != nil {
		// The exact tree proves the fallback's cwd is a directory and its
		// entrypoint a regular file (component-verification-kit-contract
		// invariant 28); a refusal makes discovery malformed.
		err = errors.Join(err, verification.CheckFallbackTree(d.Manifest.Fallback, func(p string) (string, bool) {
			e, ok := entries[p]
			return e.Mode, ok
		}))
	}
	if err != nil && d.State == "present" {
		d.State = "malformed"
	}
	if d.State == "rate_limited" {
		// A rate-limited symlink read ends discovery: every later read fails
		// until GitHub's reset, and the registry reports the cause
		// (req-verification-kit-inventory AC-1.4).
		return d
	}
	d.Trees = map[string][]verification.TreeEntry{}
	if d.Manifest != nil {
		for _, kit := range d.Manifest.Kits {
			var kitTree []verification.TreeEntry
			for p, e := range entries {
				if !strings.HasPrefix(p, kit.Path+"/") || e.Mode == "040000" {
					continue
				}
				if e.Mode == "160000" || (e.Mode == "120000" && check(kit.Path, p) != nil) {
					if d.State == "rate_limited" {
						// The symlink read was rate limited, not refused;
						// keep the cause and stop reading.
						return d
					}
					d.State = "unavailable"
					continue
				}
				e.Path = strings.TrimPrefix(p, kit.Path+"/")
				kitTree = append(kitTree, e)
			}
			d.Trees[kit.ID] = kitTree
		}
	}
	return d
}

// readFailureState maps a failed App token, coverage, or REST read onto a
// discovery state. A rate-limited answer, including a rate-limited 403, is
// rate_limited rather than permission or transport, so the kit view shows
// the cause (req-verification-kit-inventory AC-1.4;
// component-verification-kit-contract).
func readFailureState(err error, status int) string {
	switch category := ErrorCategory(err); {
	case category == ForgeRateLimited:
		return "rate_limited"
	case category == ForgePermission || status == http.StatusUnauthorized || status == http.StatusForbidden:
		return "permission"
	case status == http.StatusNotFound || status == http.StatusUnprocessableEntity:
		return "unknown_revision"
	}
	return "transport"
}

// ResolveBranchHead reads the commit a branch currently names through the
// workspace GitHub App, a control-plane forge read act under DEC-59 (DEC-43).
// The workspace kit registry reads manifests at that commit
// (component-verification-kit-contract); no local checkout participates. States are present, permission,
// unknown_revision, rate_limited or transport.
func (c *AppClient) ResolveBranchHead(ctx context.Context, st AppStore, workspace, slug, branch string) (string, string) {
	sha, state, _ := c.resolveBranchHead(ctx, st, workspace, slug, branch, 1)
	return sha, state
}

// ResolveBranchHeadWithRetries uses the documentation-discovery retry budget,
// because a submission is refused when its base revision stays unproven. The
// limit is set when a used-up GitHub request limit failed the read, so that
// refusal can say when to try again.
func (c *AppClient) ResolveBranchHeadWithRetries(ctx context.Context, st AppStore, workspace, slug, branch string) (string, string, *RequestLimit) {
	return c.resolveBranchHead(ctx, st, workspace, slug, branch, 3)
}

func (c *AppClient) resolveBranchHead(ctx context.Context, st AppStore, workspace, slug, branch string, attempts int) (string, string, *RequestLimit) {
	parts := strings.Split(slug, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" || strings.ContainsAny(slug, "?#%\\") {
		return "", "transport", nil
	}
	segments := strings.Split(branch, "/")
	for i, s := range segments {
		if s == "" || s == "." || s == ".." || strings.ContainsAny(s, "?#%\\ ") {
			return "", "unknown_revision", nil
		}
		segments[i] = url.PathEscape(s)
	}
	token, err := c.WorkspaceToken(ctx, st, workspace)
	if err != nil {
		return "", readFailureState(err, 0), requestLimit(err)
	}
	if err = c.RequireRepository(ctx, workspace, token, slug); err != nil {
		return "", readFailureState(err, 0), requestLimit(err)
	}
	client, base := c.HTTP, c.BaseURL
	if client == nil {
		client = http.DefaultClient
	}
	if base == "" {
		base = "https://api.github.com"
	}
	r := &restClient{http: client, baseURL: strings.TrimRight(base, "/"), token: token, identity: AppIdentity(workspace)}
	var raw []byte
	var status int
	for attempt := range attempts {
		raw, _, status, err = r.request(ctx, http.MethodGet, "/repos/"+slug+"/git/ref/heads/"+strings.Join(segments, "/"), "application/vnd.github+json", nil)
		if err == nil || attempt == attempts-1 || status != 0 && status != http.StatusTooManyRequests && status < 500 {
			break
		}
		select {
		case <-ctx.Done():
			return "", "transport", nil
		case <-time.After(time.Duration(attempt+1) * 100 * time.Millisecond):
		}
	}
	if err != nil {
		return "", readFailureState(err, status), requestLimit(err)
	}
	var ref struct {
		Object struct {
			SHA  string `json:"sha"`
			Type string `json:"type"`
		} `json:"object"`
	}
	if json.Unmarshal(raw, &ref) != nil || ref.Object.Type != "commit" {
		return "", "transport", nil
	}
	sha, err := hex.DecodeString(ref.Object.SHA)
	if err != nil || (len(sha) != 20 && len(sha) != 32) || strings.ToLower(ref.Object.SHA) != ref.Object.SHA {
		return "", "transport", nil
	}
	return ref.Object.SHA, "present", nil
}
