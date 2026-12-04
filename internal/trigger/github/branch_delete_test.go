package github

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Branch deletion after merge sends one DELETE of the escaped ref with the
// workspace token, treats an already-missing ref as deleted, and returns a
// categorized failure otherwise (req-crates AC-8.1, AC-8.3; DEC-155(8)).
func TestDeleteBranchRequestAndAnswers(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		body     string
		category ForgeErrorCategory // empty means success
	}{
		{"deleted", http.StatusNoContent, "", ""},
		{"not_found", http.StatusNotFound, `{"message":"Not Found"}`, ""},
		{"missing_ref", http.StatusUnprocessableEntity, `{"message":"Reference does not exist"}`, ""},
		{"other_unprocessable", http.StatusUnprocessableEntity, `{"message":"Validation Failed"}`, ForgeStatus},
		{"forbidden", http.StatusForbidden, `{"message":"Resource not accessible by integration"}`, ForgePermission},
		{"server_error", http.StatusInternalServerError, `{"message":"secret-installation"}`, ForgeStatus},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls = append(calls, fmt.Sprintf("%s %s %s", r.Method, r.URL.EscapedPath(), r.Header.Get("Authorization")))
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			defer server.Close()
			err := deleteBranch(t.Context(), "acme/app", "conveyor/task-1 a%b", newRESTRunner(server.Client(), server.URL, "secret-installation", "workspace GitHub App"))
			want := "DELETE /repos/acme/app/git/refs/heads/conveyor/task-1%20a%25b Bearer secret-installation"
			if len(calls) != 1 || calls[0] != want {
				t.Fatalf("calls=%q, want one %q", calls, want)
			}
			if tc.category == "" {
				if err != nil {
					t.Fatalf("err=%v, want nil", err)
				}
				return
			}
			if err == nil || ErrorCategory(err) != tc.category || strings.Contains(err.Error(), "secret-installation") {
				t.Fatalf("err=%v category=%q, want %q without the token", err, ErrorCategory(err), tc.category)
			}
		})
	}
}

func TestDeleteBranchRefusesEmptyNames(t *testing.T) {
	for _, tc := range []struct{ repo, branch string }{{"", "feature"}, {"acme/app", ""}, {"acme/app", "  "}} {
		called := false
		err := deleteBranch(t.Context(), tc.repo, tc.branch, func(context.Context, ...string) ([]byte, error) {
			called = true
			return nil, nil
		})
		if err == nil || ErrorCategory(err) != ForgeRequest || called {
			t.Fatalf("repo=%q branch=%q err=%v called=%v", tc.repo, tc.branch, err, called)
		}
	}
}
