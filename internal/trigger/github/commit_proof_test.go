package github

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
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

// TestProveCommitFollowsNoRedirect covers review round 1 finding 1: the
// configured repository answers the proof with a redirect of each kind to
// another repository that holds the exact commit. The proof sends exactly
// one request, never reads the other repository, answers a forge_status
// failure that proves nothing, and keeps the retry time the redirect
// stated. The ordinary commit read still follows the redirect, as before.
func TestProveCommitFollowsNoRedirect(t *testing.T) {
	for _, status := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var asked, moved atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.EscapedPath() {
				case "/repos/acme/app/commits/" + feedbackSHA:
					asked.Add(1)
					w.Header().Set("Location", "/repos/other/moved/commits/"+feedbackSHA)
					w.Header().Set("Retry-After", "120")
					w.WriteHeader(status)
				case "/repos/other/moved/commits/" + feedbackSHA:
					moved.Add(1)
					fmt.Fprint(w, `{"sha":"`+feedbackSHA+`"}`)
				default:
					t.Errorf("request %s", r.URL.EscapedPath())
				}
			}))
			defer server.Close()
			before := time.Now()
			proof, err := proveCommit(t.Context(), "acme/app", feedbackSHA, newRESTRunner(server.Client(), server.URL, "workspace-token", "workspace demo GitHub App"))
			if asked.Load() != 1 || moved.Load() != 0 {
				t.Fatalf("requests asked=%d moved=%d, want one request and no read of the other repository", asked.Load(), moved.Load())
			}
			if ErrorCategory(err) != ForgeStatus || HTTPStatus(err) != status || proof != (CommitProof{}) {
				t.Fatalf("proof=%+v err=%v category %q status %d, want a forge_status failure with status %d", proof, err, ErrorCategory(err), HTTPStatus(err), status)
			}
			if retryAt := StatedRetryAt(err); retryAt.Before(before.Add(119*time.Second)) || retryAt.After(time.Now().Add(121*time.Second)) {
				t.Fatalf("retry time %v, want the redirect's stated 120 seconds", retryAt)
			}
			// The ordinary commit read keeps the client's redirect behavior.
			if status == http.StatusMovedPermanently {
				commit, err := readCommit(t.Context(), "acme/app", feedbackSHA, newRESTRunner(server.Client(), server.URL, "workspace-token", "workspace demo GitHub App"))
				if err != nil || commit != feedbackSHA || moved.Load() != 1 {
					t.Fatalf("ordinary read commit=%q err=%v moved=%d, want it to follow the redirect", commit, err, moved.Load())
				}
			}
		})
	}
}

// TestProveCommitIsNeverResent covers the rest of the proof's request
// path: GitHub reads the proof on a connection the client used before and
// closes it without an answer. Go's transport sends a replayable request
// again on a new connection in that case, as the ordinary commit read
// shows. The proof goes out on a connection of its own, so it is sent
// exactly once and answers forge_request.
func TestProveCommitIsNeverResent(t *testing.T) {
	var proofs, warm atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.EscapedPath() {
		case "/repos/acme/app/commits/warm":
			warm.Add(1)
			fmt.Fprint(w, `{"sha":"`+feedbackSHA+`"}`)
		case "/repos/acme/app/commits/" + feedbackSHA:
			proofs.Add(1)
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			conn.Close()
		default:
			t.Errorf("request %s", r.URL.EscapedPath())
		}
	}))
	defer server.Close()
	run := newRESTRunner(server.Client(), server.URL, "workspace-token", "workspace demo GitHub App")
	// The control: an ordinary read on a reused connection is sent twice.
	if _, err := readCommit(t.Context(), "acme/app", "warm", run); err != nil {
		t.Fatal(err)
	}
	if _, err := readCommit(t.Context(), "acme/app", feedbackSHA, run); err == nil {
		t.Fatal("the ordinary read of a closed connection answered")
	}
	if proofs.Load() != 2 {
		t.Fatalf("ordinary read requests=%d, want the transport to resend it once", proofs.Load())
	}
	proofs.Store(0)
	if _, err := readCommit(t.Context(), "acme/app", "warm", run); err != nil {
		t.Fatal(err)
	}
	proof, err := proveCommit(t.Context(), "acme/app", feedbackSHA, run)
	if proofs.Load() != 1 {
		t.Fatalf("proof requests=%d, want exactly one", proofs.Load())
	}
	if ErrorCategory(err) != ForgeRequest || proof != (CommitProof{}) {
		t.Fatalf("proof=%+v err=%v category %q, want forge_request", proof, err, ErrorCategory(err))
	}
}

// TestProveCommitKeepsARedirectWithAnInvalidLocation covers a redirect
// whose Location does not parse: the proof still answers from that first
// response, a forge_status failure with its status and stated retry time,
// after one request.
func TestProveCommitKeepsARedirectWithAnInvalidLocation(t *testing.T) {
	var asked atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		w.Header().Set("Location", "%")
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusFound)
	}))
	defer server.Close()
	before := time.Now()
	proof, err := proveCommit(t.Context(), "acme/app", feedbackSHA, newRESTRunner(server.Client(), server.URL, "workspace-token", "workspace demo GitHub App"))
	if asked.Load() != 1 || ErrorCategory(err) != ForgeStatus || HTTPStatus(err) != http.StatusFound || proof != (CommitProof{}) {
		t.Fatalf("requests=%d proof=%+v err=%v category %q status %d, want one request and a forge_status 302", asked.Load(), proof, err, ErrorCategory(err), HTTPStatus(err))
	}
	if retryAt := StatedRetryAt(err); retryAt.Before(before.Add(119*time.Second)) || retryAt.After(time.Now().Add(121*time.Second)) {
		t.Fatalf("retry time %v, want the redirect's stated 120 seconds", retryAt)
	}
}

// TestProveCommitSpeaksHTTP1 covers the HTTP/2 resend: Go's HTTP/2
// transport sends a request again when the server refuses its stream. The
// proof never speaks HTTP/2, so that resend cannot happen, while an
// ordinary read on the same client still uses HTTP/2.
func TestProveCommitSpeaksHTTP1(t *testing.T) {
	protocols := map[string]int{}
	var mu sync.Mutex
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		protocols[r.URL.EscapedPath()] = r.ProtoMajor
		mu.Unlock()
		fmt.Fprint(w, `{"sha":"`+feedbackSHA+`"}`)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	run := newRESTRunner(server.Client(), server.URL, "workspace-token", "workspace demo GitHub App")
	if _, err := readCommit(t.Context(), "acme/app", "main", run); err != nil {
		t.Fatal(err)
	}
	proof, err := proveCommit(t.Context(), "acme/app", feedbackSHA, run)
	if err != nil || proof.Commit != feedbackSHA {
		t.Fatalf("proof=%+v err=%v", proof, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if protocols["/repos/acme/app/commits/main"] != 2 || protocols["/repos/acme/app/commits/"+feedbackSHA] != 1 {
		t.Fatalf("protocols=%v, want HTTP/2 for the ordinary read and HTTP/1.1 for the proof", protocols)
	}
}
