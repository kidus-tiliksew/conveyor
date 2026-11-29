package github

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestProveCommit covers the proof mode of the commit read
// (component-production-feedback invariant 8; component-git-delivery
// invariants 23 and 24): exactly one request to the commit endpoint with
// the bound token and no repository read, the full commit ID GitHub
// answered, every failure in its category, and the retry time the response
// stated kept on whatever the read returns, including a refused status
// whose body is cut short.
func TestProveCommit(t *testing.T) {
	other := strings.Repeat("f", 40)
	limited := map[string]string{"X-RateLimit-Remaining": "0"}
	for _, tc := range []struct {
		name     string
		status   int
		headers  map[string]string
		resetIn  time.Duration
		body     string
		mode     string
		want     string
		category ForgeErrorCategory
		// retry is the stated wait the outcome must keep; 0 means none.
		retry time.Duration
	}{
		{name: "the exact commit", status: 200, body: `{"sha":"` + strings.ToUpper(feedbackSHA) + `"}`, mode: "whole", want: feedbackSHA},
		{name: "another commit", status: 200, body: `{"sha":"` + other + `"}`, mode: "whole", want: other},
		{name: "an answer that states no request is left keeps the reset", status: 200, headers: limited, resetIn: 10 * time.Minute, body: `{"sha":"` + feedbackSHA + `"}`, mode: "whole", want: feedbackSHA, retry: 10 * time.Minute},
		{name: "a malformed commit ID", status: 200, body: `{"sha":"abc"}`, mode: "whole", category: ForgeResponse},
		{name: "no commit ID", status: 200, body: `{}`, mode: "whole", category: ForgeResponse},
		{name: "a body that is not JSON", status: 200, body: `not json`, mode: "whole", category: ForgeResponse},
		{name: "a successful body cut short", status: 200, body: `{"sha":"`, mode: "truncated", category: ForgeResponse},
		{name: "a malformed answer keeps a stated retry time", status: 200, headers: map[string]string{"Retry-After": "300"}, body: `{"sha":"abc"}`, mode: "whole", category: ForgeResponse, retry: 5 * time.Minute},
		{name: "404 proves nothing and reads no repository", status: 404, body: `{"message":"Not Found"}`, mode: "whole", category: ForgeStatus},
		{name: "422 no commit proves nothing", status: 422, body: `{"message":"No commit found for SHA: x"}`, mode: "whole", category: ForgeStatus},
		{name: "server failure", status: 502, body: `{"message":"bad gateway"}`, mode: "whole", category: ForgeStatus},
		{name: "server failure keeps a stated retry time", status: 503, headers: map[string]string{"Retry-After": "120"}, body: `{"message":"unavailable"}`, mode: "whole", category: ForgeStatus, retry: 2 * time.Minute},
		{name: "permission", status: 403, body: `{"message":"Resource not accessible"}`, mode: "whole", category: ForgePermission},
		{name: "unauthorized", status: 401, body: `{"message":"Bad credentials"}`, mode: "whole", category: ForgePermission},
		{name: "rate limited with Retry-After", status: 429, headers: map[string]string{"Retry-After": "90"}, body: `{"message":"rate limit"}`, mode: "whole", category: ForgeRateLimited, retry: 90 * time.Second},
		{name: "rate limited with no time", status: 429, body: `{"message":"rate limit"}`, mode: "whole", category: ForgeRateLimited},
		{name: "403 with no request left keeps the reset", status: 403, headers: limited, resetIn: 10 * time.Minute, body: `{"message":"API rate limit exceeded"}`, mode: "whole", category: ForgeRateLimited, retry: 10 * time.Minute},
		{name: "422 with no request left is a rate limit", status: 422, headers: limited, resetIn: 5 * time.Minute, body: `{"message":"No commit found for SHA: x"}`, mode: "whole", category: ForgeRateLimited, retry: 5 * time.Minute},
		{name: "429 with a reset and a body cut short", status: 429, resetIn: 10 * time.Minute, body: `{"message":"rate`, mode: "truncated", category: ForgeRateLimited, retry: 10 * time.Minute},
		{name: "403 with no request left and a broken body", status: 403, headers: limited, resetIn: 10 * time.Minute, body: ``, mode: "broken", category: ForgeRateLimited, retry: 10 * time.Minute},
		{name: "a connection closed before any header", status: 200, mode: "hangup", category: ForgeRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			server := lineTransportServer(t, tc.status, tc.headers, tc.resetIn, tc.body, tc.mode, &requests)
			var paths []string
			client := server.Client()
			transport := client.Transport
			client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				paths = append(paths, r.URL.EscapedPath())
				if r.Header.Get("Authorization") != "Bearer workspace-token" {
					t.Errorf("authorization %q", r.Header.Get("Authorization"))
				}
				return transport.RoundTrip(r)
			})
			before := time.Now()
			proof, err := proveCommit(t.Context(), "acme/app", feedbackSHA, newRESTRunner(client, server.URL, "workspace-token", "workspace demo GitHub App"))
			after := time.Now()
			if requests.Load() > 1 || len(paths) != 1 || paths[0] != "/repos/acme/app/commits/"+feedbackSHA {
				t.Fatalf("requests=%d paths=%v, want exactly one commit read", requests.Load(), paths)
			}
			retryAt := proof.RetryAt
			if tc.want != "" {
				if err != nil || proof.Commit != tc.want {
					t.Fatalf("proof=%+v err=%v, want %s", proof, err, tc.want)
				}
			} else {
				if ErrorCategory(err) != tc.category || proof != (CommitProof{}) {
					t.Fatalf("proof=%+v err=%v category %q, want %q", proof, err, ErrorCategory(err), tc.category)
				}
				retryAt = StatedRetryAt(err)
			}
			switch {
			case tc.retry == 0 && !retryAt.IsZero():
				t.Fatalf("retry time %v, want none", retryAt)
			case tc.retry > 0 && (retryAt.Before(before.Add(tc.retry-time.Second)) || retryAt.After(after.Add(tc.retry+time.Second))):
				t.Fatalf("retry time %v, want about %v from now", retryAt, tc.retry)
			}
		})
	}
}

// TestProveCommitRefusesInputBeforeAnyRequest proves that a repository
// that is not one owner/name slug and a commit that is not a full commit ID
// send nothing.
func TestProveCommitRefusesInputBeforeAnyRequest(t *testing.T) {
	sent := 0
	runner := func(context.Context, ...string) ([]byte, error) { sent++; return nil, nil }
	for _, tc := range []struct{ repo, commit string }{
		{"acme", feedbackSHA}, {"acme/app/x", feedbackSHA}, {"acme/ap p", feedbackSHA}, {"", feedbackSHA},
		{"acme/app", "abc1234"}, {"acme/app", strings.ToUpper(feedbackSHA)}, {"acme/app", ""},
	} {
		_, err := proveCommit(t.Context(), tc.repo, tc.commit, ghRunner(runner))
		if ErrorCategory(err) != ForgeRequest {
			t.Fatalf("%q %q: err %v, want forge_request", tc.repo, tc.commit, err)
		}
	}
	if sent != 0 {
		t.Fatalf("%d requests sent for refused input", sent)
	}
}
