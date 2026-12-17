package vk10fixture

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

// TwoRepoFile describes one committed file in a disposable VK-10 repository.
type TwoRepoFile struct {
	Path    string
	Content []byte
	Mode    os.FileMode
}

// TwoRepoFixture drives prepare_verification across two disposable git
// repositories served through vk10fixture's fake forge.
type TwoRepoFixture struct {
	f         *fixture
	TaskBase  string
	TaskHead  string
	OtherRepo string
	OtherHead string
}

func initTwoRepoGit(t *testing.T, slug, branch string, files []TwoRepoFile) (string, string, string) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "repository")
	must(t, os.Mkdir(root, 0700))
	git(t, root, "init", "-b", "main")
	write(t, filepath.Join(root, "fixture.txt"), []byte(core.NewTaskID()))
	git(t, root, "add", ".")
	git(t, root, "commit", "-m", "fixture: unique base")
	base := strings.TrimSpace(string(git(t, root, "rev-parse", "HEAD")))
	git(t, root, "checkout", "-b", branch)
	git(t, root, "remote", "add", "origin", "https://github.com/"+slug)
	for _, file := range files {
		mode := file.Mode
		if mode == 0 {
			mode = 0600
		}
		target := filepath.Join(root, filepath.FromSlash(file.Path))
		must(t, os.MkdirAll(filepath.Dir(target), 0700))
		must(t, os.WriteFile(target, file.Content, mode))
		must(t, os.Chmod(target, mode))
	}
	git(t, root, "add", ".")
	git(t, root, "commit", "-m", "fixture: verification manifest")
	head := strings.TrimSpace(string(git(t, root, "rev-parse", "HEAD")))
	return root, base, head
}

// NewTwoRepoFixture initializes two git repositories ("conveyor" as the task
// repository and "other" as an additional repository), advances the task
// through implement submission, and claims the verify work order.
func NewTwoRepoFixture(t *testing.T, b store.Backend, taskFiles, otherFiles []TwoRepoFile) *TwoRepoFixture {
	t.Helper()
	taskRoot, taskBase, taskHead := initTwoRepoGit(t, "fixture/conveyor", "conveyor/fixture", taskFiles)
	otherRoot, _, otherHead := initTwoRepoGit(t, "fixture/other", "conveyor/other", otherFiles)
	cfg := &config.Config{
		Repos: []config.Repo{
			{Name: "conveyor", URL: "https://github.com/fixture/conveyor", GitHub: "fixture/conveyor", Base: "main"},
			{Name: "other", URL: "https://github.com/fixture/other", GitHub: "fixture/other", Base: "main"},
		},
	}
	repoRoots := map[string]string{
		"fixture/conveyor": taskRoot,
		"fixture/other":    otherRoot,
	}
	f := initFixture(t, b, cfg, repoRoots, taskRoot, taskBase, taskHead, true)
	f.claim(core.StageImplement)
	must(t, f.rpc("submit_for_review", map[string]string{"head_sha": taskHead}, nil))
	f.claim(core.StageVerify)
	return &TwoRepoFixture{
		f:         f,
		TaskBase:  taskBase,
		TaskHead:  taskHead,
		OtherRepo: "other",
		OtherHead: otherHead,
	}
}

// PrepareVerification invokes prepare_verification over MCP including the
// additional repository revision.
func (tf *TwoRepoFixture) PrepareVerification(requestKey string) store.VerificationSnapshot {
	tf.f.t.Helper()
	var snapshot store.VerificationSnapshot
	must(tf.f.t, tf.f.rpc("prepare_verification", workorder.VerificationPrepareRequest{
		RequestKey: requestKey,
		AdditionalRevisions: []workorder.VerificationScopeRevision{
			{Repository: tf.OtherRepo, SHA: tf.OtherHead},
		},
	}, &snapshot))
	tf.f.snapshot = snapshot
	return snapshot
}

// Context reads back the persisted verification context over MCP.
func (tf *TwoRepoFixture) Context(contextID string) store.VerificationSnapshot {
	tf.f.t.Helper()
	var snapshot store.VerificationSnapshot
	must(tf.f.t, tf.f.rpc("get_verification_context", workorder.VerificationContextRequest{
		ContextID: contextID,
	}, &snapshot))
	return snapshot
}

// WorkOrder returns the claimed verify work order.
func (tf *TwoRepoFixture) WorkOrder() core.WorkOrder {
	return tf.f.order
}
