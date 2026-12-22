package queue

import "testing"

// The check compares the two names exactly and never accepts a job with no
// partition workspace (component-durable-queue, How it works, step 1).
func TestArgsWorkspaceMatches(t *testing.T) {
	for _, tc := range []struct {
		name, envelope, args string
		want                 bool
	}{
		{"same workspace", "alpha", "alpha", true},
		{"another workspace", "alpha", "beta", false},
		{"different case", "alpha", "Alpha", false},
		{"trailing space", "alpha", "alpha ", false},
		{"arguments name none", "alpha", "", false},
		{"envelope names none", "", "alpha", false},
		{"neither names one", "", "", false},
	} {
		if got := ArgsWorkspaceMatches(Job{WorkspaceID: tc.envelope}, tc.args); got != tc.want {
			t.Errorf("%s: envelope=%q arguments=%q match=%t, want %t", tc.name, tc.envelope, tc.args, got, tc.want)
		}
	}
}
