package workorder

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

// A process-local comparison cache must not serve text after repository
// access is lost. An allowed workspace can warm the cache; a denied
// workspace, a disconnected App, and a replaced installation each get no
// text, and the denied reads do not fetch the comparison again.
func TestCachedReviewDiffRefusesLostRepositoryAccess(t *testing.T) {
	const secret = "SECRET-DIFF-NOT-FOR-A-DENIED-READ"
	const slug = "org/repo"
	baseline, head := strings.Repeat("a", 40), strings.Repeat("b", 40)

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	private := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	backend := store.NewVolatileBackend()
	st := backend.(store.Store)
	backend.ConfigureGitHubAppKeyEncryptionKey([]byte(strings.Repeat("k", 32)))

	installations := map[string]int64{"alpha": 12, "beta": 13}
	covered := map[int64]bool{12: true}
	client := github.NewAppClient(nil, "http://app.test")
	client.Runner = func(_, identity string) github.AppRunner {
		workspace := strings.TrimSuffix(strings.TrimPrefix(identity, "workspace "), " GitHub App")
		return func(_ context.Context, args ...string) ([]byte, error) {
			path := ""
			for _, arg := range args {
				if strings.HasPrefix(arg, "/") {
					path = arg
				}
			}
			id := installations[workspace]
			switch {
			case strings.Contains(path, "/access_tokens"):
				return json.Marshal(map[string]any{"token": "installation-token-" + workspace, "expires_at": time.Now().Add(30 * time.Minute).UTC().Format(time.RFC3339)})
			case strings.Contains(path, "/installation/repositories"):
				repos := []any{}
				if covered[id] {
					repos = append(repos, map[string]string{"full_name": slug})
				}
				return json.Marshal([]any{map[string]any{"repositories": repos}})
			case strings.Contains(path, "/app/installations/"):
				return json.Marshal(map[string]any{"id": id, "app_id": 41, "account": map[string]string{"login": "org"}})
			default:
				t.Errorf("unexpected forge call %q", path)
				return nil, context.Canceled
			}
		}
	}

	var fetches int
	svc := &Service{
		Store:               st,
		WorkspaceGitHubApps: backend,
		GitHubApps:          client,
		ConfigProvider: func(context.Context) (*config.Config, error) {
			return &config.Config{Repos: []config.Repo{{Name: "app", GitHub: slug}}}, nil
		},
		ReviewDiffBetween: func(context.Context, string, string, string) (string, error) {
			fetches++
			return secret, nil
		},
	}

	read := func(workspace, orderID, session string) (ReviewMaterialPage, error) {
		t.Helper()
		ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), workspace)
		return svc.ReadReviewMaterial(ctx, orderID, session, ReviewMaterialRequest{Part: reviewMaterialDiffPart, MaxBytes: 65536})
	}
	refuse := func(workspace, orderID, session string) {
		t.Helper()
		page, err := read(workspace, orderID, session)
		if err == nil || page.Text != "" || strings.Contains(err.Error(), secret) || strings.Contains(page.Text, secret) {
			t.Fatalf("%s read page=%q err=%v, want a refusal with no comparison text", workspace, page.Text, err)
		}
		// The refusal names whose App lacks access to what, and where to fix it.
		for _, want := range []string{"workspace " + workspace + " GitHub App", "repository " + slug, "connect the GitHub App in workspace settings"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("%s read err=%v, want %q", workspace, err, want)
			}
		}
	}

	alphaCtx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "alpha")
	betaCtx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "beta")
	for _, workspace := range []string{"alpha", "beta"} {
		ctx := alphaCtx
		if workspace == "beta" {
			ctx = betaCtx
		}
		if _, err := backend.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: workspace, Repos: []config.Repo{{Name: "app", Base: "main", GitHub: slug}}}); err != nil {
			t.Fatal(err)
		}
		app := core.WorkspaceGitHubAppCredential{WorkspaceGitHubAppStatus: core.WorkspaceGitHubAppStatus{AppID: 41, AppSlug: "conveyor-test", ClientID: "client"}, PrivateKey: private}
		if _, err := backend.StoreWorkspaceGitHubApp(ctx, workspace, app); err != nil {
			t.Fatal(err)
		}
		if _, err := backend.RecordWorkspaceGitHubAppInstallation(ctx, workspace, 41, installations[workspace], "org"); err != nil {
			t.Fatal(err)
		}
		task := core.Task{ID: workspace + "-task", Workspace: workspace, Repo: "app", State: core.TaskRunning, CreatedAt: time.Now()}
		if err := st.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
		job := core.Job{ID: workspace + "-review-1", TaskID: task.ID, Stage: core.StageReview, State: core.JobPending}
		if err := st.CreateJob(ctx, job); err != nil {
			t.Fatal(err)
		}
		order := core.WorkOrder{
			ID: workspace + "-review-1", TaskID: task.ID, JobID: workspace + "-review-1", Stage: core.StageReview,
			ReviewRound: 1, ReviewSeat: 1, BaselineSHA: baseline, HeadSHA: head,
			ServedRequirementSnapshot: []core.ServedRequirementContext{},
			GovernanceSnapshot:        &core.GovernanceSnapshot{Designs: []core.GovernanceDesignContext{}, Decisions: []core.Decision{}},
		}
		if err := storetest.For(st).CreateWorkOrder(ctx, order); err != nil {
			t.Fatal(err)
		}
		if _, err := storetest.For(st).ClaimWorkOrder(ctx, order.ID, core.WorkOrderClaim{SessionID: workspace + "-session", ClientToken: "token", Lease: time.Hour}); err != nil {
			t.Fatal(err)
		}
	}

	page, err := read("alpha", "alpha-review-1", "alpha-session")
	if err != nil || page.Text != secret {
		t.Fatalf("allowed read text=%q err=%v", page.Text, err)
	}
	if fetches != 1 {
		t.Fatalf("allowed read fetched %d times, want 1", fetches)
	}
	refuse("beta", "beta-review-1", "beta-session")
	if fetches != 1 {
		t.Fatalf("denied workspace fetched the comparison, fetches=%d", fetches)
	}

	if err := backend.DeleteWorkspaceGitHubApp(alphaCtx, "alpha"); err != nil {
		t.Fatal(err)
	}
	refuse("alpha", "alpha-review-1", "alpha-session")

	app := core.WorkspaceGitHubAppCredential{WorkspaceGitHubAppStatus: core.WorkspaceGitHubAppStatus{AppID: 41, AppSlug: "conveyor-test", ClientID: "client"}, PrivateKey: private}
	if _, err := backend.StoreWorkspaceGitHubApp(alphaCtx, "alpha", app); err != nil {
		t.Fatal(err)
	}
	installations["alpha"] = 99
	covered[99] = false
	if _, err := backend.RecordWorkspaceGitHubAppInstallation(alphaCtx, "alpha", 41, 99, "org"); err != nil {
		t.Fatal(err)
	}
	refuse("alpha", "alpha-review-1", "alpha-session")
	if fetches != 1 {
		t.Fatalf("refused reads fetched the comparison, fetches=%d", fetches)
	}
}
