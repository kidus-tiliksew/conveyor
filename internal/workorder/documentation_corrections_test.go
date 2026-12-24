package workorder

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/docsconfig"
	"github.com/kidus-tiliksew/conveyor/internal/pipeline"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres"
	"github.com/kidus-tiliksew/conveyor/internal/store/singlestore"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	githubtrigger "github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

type documentationRefreshNoneStore struct{ store.Store }

func (s documentationRefreshNoneStore) CreateTask(ctx context.Context, task core.Task) error {
	task.SetupContract.RefreshReview = config.RefreshReviewNone
	return s.Store.CreateTask(ctx, task)
}

// documentationSingleStore is the one SingleStore database that this test
// binary creates and migrates. That takes most of a minute on SingleStore, so
// the cases, which run one after another, share it. Every table but the
// migration ledger is emptied before each case.
var documentationSingleStore struct {
	once   sync.Once
	err    error
	admin  *sql.DB
	name   string
	tables []string
	store  *singlestore.Store
}

// TestMain drops the shared SingleStore database after the last test.
func TestMain(m *testing.M) {
	code := m.Run()
	if err := dropDocumentationSingleStore(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		if code == 0 {
			code = 1
		}
	}
	os.Exit(code)
}

func openDocumentationSingleStore(raw string) error {
	db := &documentationSingleStore
	cfg, err := mysql.ParseDSN(raw)
	if err != nil {
		return err
	}
	if !strings.HasSuffix(cfg.DBName, "_test") {
		return errors.New("SingleStore test database must end in _test")
	}
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	db.admin = sql.OpenDB(connector)
	db.admin.SetMaxOpenConns(documentationResetWorkers)
	db.admin.SetMaxIdleConns(documentationResetWorkers)
	name := fmt.Sprintf("docgate_%d_test", time.Now().UnixNano())
	if _, err = db.admin.ExecContext(ctx, "CREATE DATABASE `"+name+"` PARTITIONS 2"); err != nil {
		return err
	}
	db.name = name
	cfg.DBName = name
	preparationConnector, err := mysql.NewConnector(cfg)
	if err != nil {
		return err
	}
	preparation := sql.OpenDB(preparationConnector)
	defer preparation.Close()
	createEvents, err := os.ReadFile("../../docs/sql/events-columnstore/01-create.sql")
	if err != nil {
		return err
	}
	if _, err = preparation.ExecContext(ctx, string(createEvents)); err != nil {
		return err
	}
	if db.store, err = singlestore.Open(ctx, cfg.FormatDSN()); err != nil {
		return err
	}
	rows, err := db.admin.QueryContext(ctx, "SELECT table_name FROM information_schema.tables WHERE table_schema=? AND table_name<>'conveyor_singlestore_migrations' ORDER BY table_name", name)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var table string
		if err = rows.Scan(&table); err != nil {
			return err
		}
		db.tables = append(db.tables, table)
	}
	if err = rows.Err(); err == nil && len(db.tables) == 0 {
		err = errors.New("the shared SingleStore database has no table to empty")
	}
	return err
}

// documentationResetWorkers bounds the tables that one reset empties at the
// same time.
const documentationResetWorkers = 8

// resetDocumentationSingleStore empties every table but the migration ledger.
// It waits for every started statement, so none can empty a table under the
// case that follows, and returns every failure.
func resetDocumentationSingleStore(ctx context.Context) error {
	db := &documentationSingleStore
	errs := make([]error, len(db.tables))
	next := make(chan int)
	var workers sync.WaitGroup
	for range documentationResetWorkers {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for i := range next {
				if _, err := db.admin.ExecContext(ctx, "DELETE FROM `"+db.name+"`.`"+db.tables[i]+"`"); err != nil {
					errs[i] = fmt.Errorf("empty %s: %w", db.tables[i], err)
				}
			}
		}()
	}
	for i := range db.tables {
		next <- i
	}
	close(next)
	workers.Wait()
	return errors.Join(errs...)
}

func dropDocumentationSingleStore() error {
	db := &documentationSingleStore
	if db.admin == nil {
		return nil
	}
	defer db.admin.Close()
	if db.store != nil {
		db.store.Close()
	}
	if db.name == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := db.admin.ExecContext(ctx, "DROP DATABASE `"+db.name+"`"); err != nil {
		return fmt.Errorf("drop shared SingleStore test database %s: %w", db.name, err)
	}
	return nil
}

// Each SQL case starts on empty tables: a PostgreSQL case in its own schema,
// and a SingleStore case in the emptied shared database.
func documentationCorrectionStore(t *testing.T, backend string) store.Store {
	t.Helper()
	if backend == "memory" {
		return store.NewMemory()
	}
	var st store.Backend
	if backend == "postgres" {
		raw := os.Getenv("CONVEYOR_TEST_DATABASE_URL")
		if raw == "" {
			t.Skip("CONVEYOR_TEST_DATABASE_URL is not set")
		}
		admin, err := pgxpool.New(t.Context(), raw)
		if err != nil {
			t.Fatal(err)
		}
		name := "docgate_" + strings.ReplaceAll(core.NewTaskID(), "-", "_")
		if _, err = admin.Exec(t.Context(), "CREATE SCHEMA "+pgx.Identifier{name}.Sanitize()); err != nil {
			admin.Close()
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if _, err := admin.Exec(ctx, "DROP SCHEMA "+pgx.Identifier{name}.Sanitize()+" CASCADE"); err != nil {
				t.Error(err)
			}
			admin.Close()
		})
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		q := u.Query()
		q.Set("search_path", name)
		u.RawQuery = q.Encode()
		opened, err := postgres.Open(t.Context(), u.String())
		if err != nil {
			t.Fatal(err)
		}
		st = opened
		t.Cleanup(opened.Close)
	} else {
		raw := os.Getenv("CONVEYOR_TEST_SINGLESTORE_URL")
		if raw == "" {
			t.Skip("CONVEYOR_TEST_SINGLESTORE_URL is not set")
		}
		documentationSingleStore.once.Do(func() { documentationSingleStore.err = openDocumentationSingleStore(raw) })
		if documentationSingleStore.err != nil {
			t.Fatal(documentationSingleStore.err)
		}
		if err := resetDocumentationSingleStore(t.Context()); err != nil {
			t.Fatal(err)
		}
		st = documentationSingleStore.store
	}
	for _, workspace := range []string{"demo", "test"} {
		ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), workspace)
		if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: workspace, Repos: []config.Repo{{Name: "app", Base: "main", GitHub: "acme/app"}}}); err != nil {
			t.Fatal(err)
		}
	}
	return st
}

func approveDocumentationSeats(t *testing.T, f evidenceSubmissionFixture, assessment *core.DocumentationAssessment) {
	t.Helper()
	if err := f.service.Dispatcher.DispatchNow(f.ctx, f.task.ID); err != nil {
		t.Fatal(err)
	}
	orders, err := f.st.ListTaskWorkOrders(f.ctx, f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	no := false
	seats := 0
	for _, order := range orders {
		if order.Stage != core.StageReview || order.State != core.WorkOrderQueued {
			continue
		}
		seats++
		session := "review-" + order.ID
		if _, err := f.service.Claim(f.ctx, order.ID, core.WorkOrderClaim{SessionID: session, ClientToken: session, ClaimantID: "reviewer", OwnerUserID: "usr-reviewer", Lease: time.Minute}); err != nil {
			t.Fatal(err)
		}
		result := pipeline.Review{Verdict: "approve", ReasonCode: "verified", Summary: "Review complete", RequirementCitations: &core.RequirementCitationAssessment{Applicable: false}, DoneCriteriaCoverage: &core.DoneCriteriaAssessment{Applicable: false, Summary: "no plan"}, GovernanceAssessment: &core.GovernanceAssessment{DesignApplicable: &no, DecisionCitable: &no}, DocumentationAssessment: assessment}
		if _, err := f.service.SubmitVerdict(f.ctx, order.ID, session, result); err != nil {
			t.Fatal(err)
		}
	}
	if seats != 2 {
		t.Fatalf("review seats=%d", seats)
	}
}

// Operator-requested B1–B4 regression cases, REQ-9/AC-9.3, AC-9.5, AC-9.6.
func TestDocumentationCorrectionRegressions(t *testing.T) {
	for _, backend := range []string{"memory", "postgres", "singlestore"} {
		t.Run(backend, func(t *testing.T) {
			docsReadGuardCorrections(t, backend)
			t.Run("failed-submission-does-not-leave-evidence", func(t *testing.T) {
				st := documentationCorrectionStore(t, backend)
				f := documentationSubmission(t, "present", "docs: none unchanged API", []string{"internal/server.go"}, func(store.Store) store.Store { return st })
				fail := true
				f.service.ReconcileSubmissionPR = func(context.Context, string, githubtrigger.SubmissionPullRequest, string) error {
					if fail {
						return errors.New("injected reconcile failure")
					}
					return nil
				}
				head := strings.Repeat("a", 40)
				if _, err := f.service.SubmitForReview(f.ctx, f.job.ID, "implementer", head); err == nil {
					t.Fatal("expected reconciliation failure")
				}
				if _, err := st.GetDocumentationGateEvidence(f.ctx, f.task.ID, head); !errors.Is(err, store.ErrNotFound) {
					t.Errorf("failed submission left evidence: %v", err)
				}
				fail = false
				f.service.DiscoverDocumentationPolicy = func(_ context.Context, _, revision string) githubtrigger.DocumentationPolicyDiscovery {
					return githubtrigger.DocumentationPolicyDiscovery{Revision: revision, State: "absent"}
				}
				if _, err := f.service.SubmitForReview(f.ctx, f.job.ID, "implementer", head); err != nil {
					t.Fatal(err)
				}
				if _, err := st.GetDocumentationGateEvidence(f.ctx, f.task.ID, head); !errors.Is(err, store.ErrNotFound) {
					t.Errorf("absent retry retained stale evidence: %v", err)
				}
				approveDocumentationSeats(t, f, nil)
			})
			t.Run("dispatched-conflict-fix-still-runs-gate", func(t *testing.T) {
				st := documentationCorrectionStore(t, backend)
				f := newConflictSubmission(t, config.PolicyContract{}, func(store.Store) store.Store { return st })
				head, base := strings.Repeat("a", 40), strings.Repeat("b", 40)
				f.prHead = func(int) string { return head }
				f.service.SubmissionPR = func(_ context.Context, _, branch string) (githubtrigger.SubmissionPullRequest, error) {
					p := githubtrigger.SubmissionPullRequest{Number: 1098, URL: "https://github.com/acme/app/pull/1098"}
					p.Head.Ref, p.Head.SHA, p.Base.Ref, p.Base.SHA = branch, head, "main", base
					return p, nil
				}
				f.service.ReviewTarget = func(context.Context, string, string) (githubtrigger.ReviewTarget, error) {
					return githubtrigger.ReviewTarget{Number: 1098, BaseSHA: base, HeadSHA: head}, nil
				}
				f.service.SubmissionChangedPaths = func(context.Context, *config.Config, core.Task) ([]string, error) {
					return []string{"internal/server.go"}, nil
				}
				policy, err := docsconfig.Parse([]byte("schema_version: 1\ndocs:\n  - path: docs/api.md\n    governs: ['internal/**']\n"))
				if err != nil {
					t.Fatal(err)
				}
				f.service.DiscoverDocumentationPolicy = func(_ context.Context, _, revision string) githubtrigger.DocumentationPolicyDiscovery {
					return githubtrigger.DocumentationPolicyDiscovery{Revision: revision, State: "present", Policy: policy}
				}
				f.dispatchExistingRefresh(t, head, config.RefreshReviewDelta)
				before := f.eventCount(t)
				if result, err := f.submit("fixer", head); err == nil || !strings.Contains(err.Error(), "docs/api.md") {
					t.Fatalf("conflict fix bypassed admission: result=%v err=%v", result, err)
				}
				if f.eventCount(t) != before || f.jobState(t, f.order.JobID) != core.JobRunning {
					t.Fatal("refused conflict fix had submission side effects")
				}
			})
			t.Run("dispatched-conflict-fix-legacy-off-removes-same-head-evidence", func(t *testing.T) {
				for _, failure := range []string{"pr", "forge"} {
					t.Run("absent/"+failure, func(t *testing.T) {
						st := documentationCorrectionStore(t, backend)
						f := newConflictSubmission(t, config.PolicyContract{}, func(store.Store) store.Store { return st })
						head, base := strings.Repeat("a", 40), strings.Repeat("b", 40)
						f.prHead = func(int) string { return head }
						f.dispatchExistingRefresh(t, head, config.RefreshReviewDelta)
						prior := core.DocumentationGateEvidence{TaskID: f.task.ID, HeadSHA: head, BaseSHA: base,
							PolicyJSON:   []byte(`{"schema_version":1,"docs":[{"path":"docs/api.md","governs":["internal/**"]}],"rule":{"none_statement":"docs: none","reason_required":true}}`),
							ChangedPaths: []string{"internal/server.go"}, AgentAuthoredBody: "docs: none STORED-REASON"}
						if err := st.RecordDocumentationGateEvidence(f.ctx, prior); err != nil {
							t.Fatal(err)
						}
						f.service.DiscoverDocumentationPolicy = func(_ context.Context, _, revision string) githubtrigger.DocumentationPolicyDiscovery {
							return githubtrigger.DocumentationPolicyDiscovery{Revision: revision, State: "absent"}
						}
						if failure == "pr" {
							f.service.SubmissionPR = func(context.Context, string, string) (githubtrigger.SubmissionPullRequest, error) {
								t.Fatal("legacy-off submission read the PR before establishing opt-in")
								return githubtrigger.SubmissionPullRequest{}, errors.New("transient read failed")
							}
						} else {
							f.service.SubmissionPR = nil
						}
						if _, err := f.submit("fixer", head); err != nil {
							t.Fatal(err)
						}
						order, err := st.GetWorkOrder(f.ctx, f.order.ID)
						if err != nil {
							t.Fatal(err)
						}
						if order.State != core.WorkOrderSubmitted || f.jobState(t, f.order.JobID) != core.JobDone {
							t.Fatalf("legacy-off conflict fix did not complete: %+v", order)
						}
						if got, err := st.GetDocumentationGateEvidence(f.ctx, f.task.ID, head); !errors.Is(err, store.ErrNotFound) {
							t.Fatalf("legacy-off submission retained same-head evidence: %+v %v", got, err)
						}
					})
				}
			})
			t.Run("known-policy-retries-transient-conflict-pr-read", func(t *testing.T) {
				st := documentationCorrectionStore(t, backend)
				f := newConflictSubmission(t, config.PolicyContract{}, func(store.Store) store.Store { return st })
				head, base := strings.Repeat("a", 40), strings.Repeat("b", 40)
				f.prHead = func(int) string { return head }
				f.dispatchExistingRefresh(t, head, config.RefreshReviewDelta)
				policy, err := docsconfig.Parse([]byte("schema_version: 1\ndocs:\n  - path: docs/api.md\n    governs: ['internal/**']\n"))
				if err != nil {
					t.Fatal(err)
				}
				known, calls := false, 0
				f.service.DiscoverDocumentationPolicy = func(_ context.Context, _, revision string) githubtrigger.DocumentationPolicyDiscovery {
					known = true
					return githubtrigger.DocumentationPolicyDiscovery{Revision: revision, State: "present", Policy: policy}
				}
				f.service.SubmissionPR = func(_ context.Context, _, branch string) (githubtrigger.SubmissionPullRequest, error) {
					if !known {
						t.Fatal("PR read preceded documentation discovery")
					}
					calls++
					if calls < 3 {
						return githubtrigger.SubmissionPullRequest{}, githubtrigger.StatusError(503, errors.New("server unavailable"))
					}
					p := githubtrigger.SubmissionPullRequest{Number: 1098, Body: "docs: none conflict-only correction"}
					p.Head.Ref, p.Head.SHA, p.Base.Ref, p.Base.SHA = branch, head, "main", base
					return p, nil
				}
				f.service.SubmissionChangedPaths = func(context.Context, *config.Config, core.Task) ([]string, error) {
					return []string{"internal/server.go"}, nil
				}
				if _, err := f.submit("fixer", head); err != nil {
					t.Fatal(err)
				}
				if calls != 3 {
					t.Fatalf("transient PR reads=%d", calls)
				}
				gate, err := st.GetDocumentationGateEvidence(f.ctx, f.task.ID, head)
				if err != nil || gate.Status != "" || gate.NoneReason != "conflict-only correction" {
					t.Fatalf("retried admission=%+v %v", gate, err)
				}
			})
			t.Run("failed-refresh-reviews-and-does-not-block-later-merge", func(t *testing.T) {
				for _, failure := range []string{"operator-only-none", "known-policy-unavailable"} {
					t.Run(failure, func(t *testing.T) {
						st := documentationCorrectionStore(t, backend)
						f := documentationSubmission(t, "present", "docs: none ORIGINAL-REASON", []string{"internal/server.go"}, func(store.Store) store.Store { return documentationRefreshNoneStore{st} })
						oldHead, newHead, base := strings.Repeat("a", 40), strings.Repeat("c", 40), strings.Repeat("b", 40)
						if _, err := f.service.SubmitForReview(f.ctx, f.job.ID, "implementer", oldHead); err != nil {
							t.Fatal(err)
						}
						assessment := &core.DocumentationAssessment{Applicable: true, Summary: "Original behavior documented", UpdatedPaths: []string{}, Unresolved: []string{}, Conflicts: []string{}}
						approveDocumentationSeats(t, f, assessment)
						if _, err := taskops.New(st).Perform(f.ctx, f.task.ID, taskops.Command{Kind: core.TaskInterventionApproveReview}); err != nil {
							t.Fatal(err)
						}
						current, err := st.GetTask(f.ctx, f.task.ID)
						if err != nil {
							t.Fatal(err)
						}
						clean := core.Task{ID: "zz-clean-later", Workspace: current.Workspace, Repo: current.Repo, Title: "Clean later task", Branch: "conveyor/zz-clean-later", BaseBranch: "main", State: core.TaskApproved, ApprovedHeadSHA: oldHead, ReviewedHeadSHA: oldHead, CreatedAt: time.Now()}
						if err := st.CreateTask(f.ctx, clean); err != nil {
							t.Fatal(err)
						}
						d := f.service.Dispatcher
						d.DiscoverDocumentationPolicy = f.service.DiscoverDocumentationPolicy
						if failure == "known-policy-unavailable" {
							d.DiscoverDocumentationPolicy = func(_ context.Context, _, revision string) githubtrigger.DocumentationPolicyDiscovery {
								return githubtrigger.DocumentationPolicyDiscovery{State: "unavailable", Revision: revision}
							}
						}
						d.SubmissionPR = func(context.Context, string, string) (githubtrigger.SubmissionPullRequest, error) {
							p := githubtrigger.SubmissionPullRequest{Number: 54, Body: "<!-- conveyor:task-link -->\ndocs: none OPERATOR-ONLY-REASON\n<!-- conveyor:lifecycle-end -->"}
							p.Head.Ref, p.Head.SHA, p.Base.Ref, p.Base.SHA = current.Branch, newHead, "main", base
							return p, nil
						}
						d.ReviewChangedPaths = func(context.Context, *config.Config, core.Task) ([]string, error) {
							return []string{"internal/human-push.go"}, nil
						}
						merged := false
						d.RequestMerge = func(_ context.Context, _ string, number int) error {
							if number != 55 {
								t.Fatalf("merge requested for failed documentation task: %d", number)
							}
							merged = true
							return nil
						}
						d.ReadCommitChecks = dispatch.NoChecksReportedForTest
						d.ViewPullRequest = func(_ context.Context, _, branch string) (githubtrigger.PullRequest, error) {
							if branch == clean.Branch {
								return githubtrigger.PullRequest{Number: 55, State: "open", HeadSHA: oldHead, BaseSHA: base, Mergeable: "MERGEABLE", Merged: merged}, nil
							}
							return githubtrigger.PullRequest{Number: 54, State: "open", HeadSHA: newHead, BaseSHA: base, Mergeable: "MERGEABLE"}, nil
						}
						if _, err := d.ReconcileMergeReadiness(f.ctx); err != nil {
							t.Fatal(err)
						}
						failed, err := st.GetTask(f.ctx, current.ID)
						if err != nil {
							t.Fatal(err)
						}
						later, err := st.GetTask(f.ctx, clean.ID)
						if err != nil {
							t.Fatal(err)
						}
						if current.SetupContract.RefreshReview != config.RefreshReviewNone || !failed.ApprovalStale || failed.RefreshReviewScope != config.RefreshReviewDelta || failed.ReviewedHeadSHA != newHead || !merged || later.State != core.TaskMerged {
							t.Fatalf("frozen none policy did not escalate failed refresh to delta: first=%+v later=%+v merged=%t", failed, later, merged)
						}
						events, err := st.ListEvents(f.ctx, current.ID)
						if err != nil {
							t.Fatal(err)
						}
						for _, event := range events {
							if event.Kind == "review.refresh_skipped" {
								t.Fatalf("failed gate took clean-update skip: %s", event.Payload)
							}
						}
						gate, err := st.GetDocumentationGateEvidence(f.ctx, current.ID, newHead)
						if err != nil || gate.Status == "" || gate.RefusalReason == "" || strings.Contains(gate.AgentAuthoredBody, "OPERATOR-ONLY-REASON") {
							t.Fatalf("failed current-head gate=%+v %v", gate, err)
						}
						orders, err := st.ListTaskWorkOrders(f.ctx, current.ID)
						if err != nil {
							t.Fatal(err)
						}
						found := false
						for _, order := range orders {
							if order.Stage != core.StageReview || order.HeadSHA != newHead || order.State != core.WorkOrderQueued {
								continue
							}
							found = true
							if order.ReviewKind != "refresh" || order.ReviewScope != config.RefreshReviewDelta || order.BaselineSHA != oldHead {
								t.Fatalf("failed gate did not mint a delta refresh seat: %+v", order)
							}
							reviewCtx, err := f.service.contextForOrder(f.ctx, order)
							if err != nil {
								t.Fatal(err)
							}
							if reviewCtx.DocumentationGateEvidence == nil || reviewCtx.DocumentationGateEvidence.Status != gate.Status || !strings.Contains(reviewCtx.RolePrompt, "approve is forbidden") || !strings.Contains(reviewCtx.RolePrompt, newHead) {
								t.Fatalf("failed gate not surfaced in actual review context: %+v", reviewCtx.DocumentationGateEvidence)
							}
							session := "failed-review-" + order.ID
							if _, err := f.service.Claim(f.ctx, order.ID, core.WorkOrderClaim{SessionID: session, ClientToken: session, ClaimantID: "reviewer", OwnerUserID: "usr-reviewer", Lease: time.Minute}); err != nil {
								t.Fatal(err)
							}
							no := false
							result := pipeline.Review{Verdict: "approve", ReasonCode: "verified", Summary: "Known-policy gate failed", RequirementCitations: &core.RequirementCitationAssessment{Applicable: false}, DoneCriteriaCoverage: &core.DoneCriteriaAssessment{Applicable: false, Summary: "no plan"}, GovernanceAssessment: &core.GovernanceAssessment{DesignApplicable: &no, DecisionCitable: &no}}
							if _, err := f.service.SubmitVerdict(f.ctx, order.ID, session, result); !errors.Is(err, store.ErrDocumentationUnresolved) {
								t.Fatalf("failed gate accepted approve: %v", err)
							}
							result.Verdict = "changes_requested"
							result.Feedback = "Resolve the known repository documentation gate before approval"
							result.Findings = []core.ReviewFinding{{Severity: core.FindingSeverityP2, Problem: "documentation gate unresolved", RequestedFix: "Resolve the known repository documentation gate before approval"}}
							if order.ReviewSeat == 2 {
								result.DocumentationAssessment = &core.DocumentationAssessment{Applicable: true, Summary: "Policy unavailable; documentation coverage cannot be determined", UpdatedPaths: []string{"unobserved/document.md"}, Unresolved: []string{}, Conflicts: []string{}}
							}
							if _, err := f.service.SubmitVerdict(f.ctx, order.ID, session, result); err != nil {
								t.Fatalf("failed gate rejected changes_requested without unavailable paths: %v", err)
							}
						}
						if !found {
							t.Fatal("failed known-policy refresh did not dispatch actual-head review")
						}
					})
				}
			})
			t.Run("refresh-evidence-and-decision-share-head", func(t *testing.T) {
				st := documentationCorrectionStore(t, backend)
				f := documentationSubmission(t, "present", "docs: none OLD-HEAD-REASON", []string{"internal/server.go"}, func(store.Store) store.Store { return st })
				oldHead, newHead := strings.Repeat("a", 40), strings.Repeat("c", 40)
				if _, err := f.service.SubmitForReview(f.ctx, f.job.ID, "implementer", oldHead); err != nil {
					t.Fatal(err)
				}
				assessment := &core.DocumentationAssessment{Applicable: true, Summary: "Documentation remains accurate", UpdatedPaths: []string{}, Unresolved: []string{}, Conflicts: []string{}}
				approveDocumentationSeats(t, f, assessment)
				if _, err := taskops.New(st).Perform(f.ctx, f.task.ID, taskops.Command{Kind: core.TaskInterventionApproveReview}); err != nil {
					t.Fatal(err)
				}
				f.service.Dispatcher.DiscoverDocumentationPolicy = f.service.DiscoverDocumentationPolicy
				refreshReads := 0
				f.service.Dispatcher.SubmissionPR = func(context.Context, string, string) (githubtrigger.SubmissionPullRequest, error) {
					refreshReads++
					if refreshReads < 3 {
						return githubtrigger.SubmissionPullRequest{}, githubtrigger.StatusError(503, errors.New("transient refreshed PR read"))
					}
					p := githubtrigger.SubmissionPullRequest{Number: 54, URL: "https://github.com/acme/app/pull/54", Body: "docs: none NEW-HEAD-REASON"}
					p.Head.Ref, p.Head.SHA, p.Base.Ref, p.Base.SHA = f.task.Branch, newHead, "main", strings.Repeat("b", 40)
					return p, nil
				}
				f.service.Dispatcher.ReviewChangedPaths = func(context.Context, *config.Config, core.Task) ([]string, error) {
					return []string{"internal/refresh-only.go"}, nil
				}
				f.service.Dispatcher.ReadCommitChecks = dispatch.NoChecksReportedForTest
				f.service.Dispatcher.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
					return githubtrigger.PullRequest{Number: 54, HeadSHA: newHead, BaseSHA: strings.Repeat("b", 40), Mergeable: "MERGEABLE"}, nil
				}
				task, err := st.GetTask(f.ctx, f.task.ID)
				if err != nil {
					t.Fatal(err)
				}
				_, err = f.service.Dispatcher.ReadMergeReadiness(f.ctx, task)
				if err != nil {
					t.Fatal(err)
				}
				if refreshReads != 3 {
					t.Fatalf("transient refresh reads=%d", refreshReads)
				}
				orders, err := st.ListTaskWorkOrders(f.ctx, f.task.ID)
				if err != nil {
					t.Fatal(err)
				}
				found := false
				for _, order := range orders {
					if order.Stage != core.StageReview || order.HeadSHA != newHead {
						continue
					}
					found = true
					ctx, err := f.service.contextForOrder(f.ctx, order)
					if err != nil {
						t.Fatal(err)
					}
					if ctx.DocumentationGateEvidence == nil || ctx.DocumentationGateEvidence.HeadSHA != order.HeadSHA || strings.Join(ctx.DocumentationGateEvidence.ChangedPaths, ",") != "internal/refresh-only.go" || !strings.Contains(ctx.RolePrompt, "NEW-HEAD-REASON") || strings.Contains(ctx.RolePrompt, "OLD-HEAD-REASON") {
						t.Fatalf("refresh used wrong evidence: order_head=%s evidence=%+v", order.HeadSHA, ctx.DocumentationGateEvidence)
					}
				}
				if !found {
					t.Fatal("refresh review not created")
				}
				approveDocumentationSeats(t, f, assessment)
				events, err := st.ListEvents(f.ctx, f.task.ID)
				if err != nil {
					t.Fatal(err)
				}
				for _, event := range events {
					if event.Kind == "review.completed" && strings.Contains(string(event.Payload), newHead) && !strings.Contains(string(event.Payload), `"documentation_assessment"`) {
						t.Fatalf("new-head decision lost assessment: %s", event.Payload)
					}
				}
			})
		})
	}
}

type documentationAppStore struct {
	store.WorkspaceGitHubAppStore
	credential core.WorkspaceGitHubAppCredential
}

func (s documentationAppStore) GetWorkspaceGitHubAppForUse(context.Context, string) (core.WorkspaceGitHubAppCredential, error) {
	return s.credential, nil
}

// Exercise conveyord's nil-discoverer prelude, not the injected policy shortcut.
func TestProductionConflictFixDocumentationDiscovery(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	private := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	for _, backend := range []string{"memory", "postgres", "singlestore"} {
		t.Run(backend, func(t *testing.T) {
			docsReadGuardProduction(t, backend)
			for _, persistent := range []bool{false, true} {
				t.Run(fmt.Sprintf("persistent-5xx=%t", persistent), func(t *testing.T) {
					st := documentationCorrectionStore(t, backend)
					f := newConflictSubmission(t, config.PolicyContract{}, func(store.Store) store.Store { return st })
					head, base := strings.Repeat("a", 40), strings.Repeat("b", 40)
					tree, directory, blob := strings.Repeat("c", 40), strings.Repeat("d", 40), strings.Repeat("e", 40)
					f.prHead = func(int) string { return head }
					f.dispatchExistingRefresh(t, head, config.RefreshReviewDelta)
					f.service.DiscoverDocumentationPolicy = nil
					f.service.WorkspaceGitHubApps = documentationAppStore{credential: core.WorkspaceGitHubAppCredential{
						WorkspaceGitHubAppStatus: core.WorkspaceGitHubAppStatus{WorkspaceID: "test", AppID: 41, InstallationID: 12, Connected: true},
						PrivateKey:               private,
					}}
					refReads, policyReads, prReads := 0, 0, 0
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						switch r.URL.Path {
						case "/app/installations/12":
							fmt.Fprint(w, `{"id":12,"app_id":41,"account":{"login":"acme"},"suspended_at":null}`)
						case "/app/installations/12/access_tokens":
							_ = json.NewEncoder(w).Encode(map[string]any{"token": "fixture-secret", "expires_at": time.Now().Add(time.Hour)})
						case "/installation/repositories":
							fmt.Fprint(w, `{"repositories":[{"full_name":"acme/app"}]}`)
						case "/repos/acme/app/git/ref/heads/main":
							refReads++
							if persistent || refReads == 1 {
								w.WriteHeader(http.StatusBadGateway)
								return
							}
							_ = json.NewEncoder(w).Encode(map[string]any{"object": map[string]string{"sha": base, "type": "commit"}})
						case "/repos/acme/app/git/commits/" + base:
							policyReads++
							_ = json.NewEncoder(w).Encode(map[string]any{"sha": base, "tree": map[string]string{"sha": tree}})
						case "/repos/acme/app/git/trees/" + tree:
							_ = json.NewEncoder(w).Encode(map[string]any{"sha": tree, "tree": []map[string]string{{"path": ".conveyor", "mode": "040000", "type": "tree", "sha": directory}}})
						case "/repos/acme/app/git/trees/" + directory:
							_ = json.NewEncoder(w).Encode(map[string]any{"sha": directory, "tree": []map[string]string{{"path": "docs.yaml", "mode": "100644", "type": "blob", "sha": blob}}})
						case "/repos/acme/app/git/blobs/" + blob:
							content := "schema_version: 1\ndocs:\n  - path: docs/api.md\n    governs: ['internal/**']\n"
							_ = json.NewEncoder(w).Encode(map[string]any{"encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(content)), "size": len(content)})
						default:
							t.Errorf("unexpected GitHub endpoint: %s", r.URL.Path)
							w.WriteHeader(http.StatusNotFound)
						}
					}))
					defer server.Close()
					f.service.GitHubApps = githubtrigger.NewAppClient(server.Client(), server.URL)
					f.service.SubmissionPR = func(_ context.Context, _, branch string) (githubtrigger.SubmissionPullRequest, error) {
						prReads++
						p := githubtrigger.SubmissionPullRequest{Number: 1098, URL: "https://github.com/acme/app/pull/1098"}
						p.Head.Ref, p.Head.SHA, p.Base.Ref, p.Base.SHA = branch, head, "main", base
						return p, nil
					}
					f.service.SubmissionChangedPaths = func(context.Context, *config.Config, core.Task) ([]string, error) {
						return []string{"internal/server.go"}, nil
					}
					before := f.eventCount(t)
					result, err := f.submit("fixer", head)
					if persistent {
						if result != nil || refReads != 3 || policyReads != 0 || prReads != 0 {
							t.Fatalf("exhausted branch read did not refuse first: result=%v err=%v refs=%d policy=%d PR=%d", result, err, refReads, policyReads, prReads)
						}
						checkLimitRefusal(t, err, docsReadGuardRefusal("unknown", "base branch main", "the branch head could not be read (transport)", "Check that GitHub can read base branch main."))
						f.assertUntouched(t, before, core.TaskQueued)
						if evidence, err := st.GetDocumentationGateEvidence(f.ctx, f.task.ID, head); !errors.Is(err, store.ErrNotFound) {
							t.Fatalf("refused conflict fix recorded evidence: %+v %v", evidence, err)
						}
						// The same claim reads the branch again once GitHub answers.
						persistent = false
						if _, err := f.submit("fixer", head); err == nil || !strings.Contains(err.Error(), "docs/api.md") || refReads != 4 || policyReads != 1 || prReads != 1 {
							t.Fatalf("later submission did not read again: err=%v refs=%d policy=%d PR=%d", err, refReads, policyReads, prReads)
						}
					} else {
						if err == nil || !strings.Contains(err.Error(), "docs/api.md") || refReads != 2 || policyReads != 1 || prReads != 1 {
							t.Fatalf("transient base discovery bypassed gate: result=%v err=%v refs=%d policy=%d PR=%d", result, err, refReads, policyReads, prReads)
						}
						if f.eventCount(t) != before || f.jobState(t, f.order.JobID) != core.JobRunning {
							t.Fatal("refused production conflict-fix wrote submission side effects")
						}
					}
				})
			}
		})
	}
}

// docsReadGuardKey is the private key of the fake GitHub App. Every fixture
// shares it, because making one takes longer than a case.
var docsReadGuardKey = sync.OnceValue(func() string {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
})

const (
	docsReadGuardPolicy = "schema_version: 1\ndocs:\n  - path: docs/api.md\n    governs: ['internal/**']\n"
	docsReadGuardMarker = "seeded_declaration_marker"
	docsReadGuardNoRead = "Conveyor could not determine whether the documentation declaration exists"
)

// docsReadGuardFixture is a claimed submission that records its GitHub reads
// and writes in order. A conflict fix has its refresh already dispatched.
type docsReadGuardFixture struct {
	ctx             context.Context
	st              store.Store
	service         *Service
	cfg             *config.Config
	conflictFix     bool
	task, order     string
	session         string
	head, base      string
	prHead          string
	again, designID string
	calls           []string
	declare         func(revision string) githubtrigger.DocumentationPolicyDiscovery
	onCall          func(call string) error
	policy          *docsconfig.Config
	bodyWrites      int
}

func newDocsReadGuard(t *testing.T, backend string, conflictFix bool) *docsReadGuardFixture {
	t.Helper()
	st := documentationCorrectionStore(t, backend)
	open := func(store.Store) store.Store { return st }
	f := &docsReadGuardFixture{conflictFix: conflictFix, head: strings.Repeat("a", 40), base: strings.Repeat("b", 40), onCall: func(string) error { return nil }}
	f.prHead = f.head
	if conflictFix {
		c := newConflictSubmission(t, config.PolicyContract{}, open)
		c.dispatchExistingRefresh(t, f.head, config.RefreshReviewDelta)
		f.ctx, f.st, f.service, f.cfg, f.task, f.order, f.session, f.again = c.ctx, c.st, c.service, c.cfg, c.task.ID, c.order.ID, "fixer", "Submit the same conflict-fix head again."
	} else {
		d := documentationSubmission(t, "absent", "", nil, open, withRiskPolicy(riskpolicy.ModeRecord))
		f.ctx, f.st, f.service, f.task, f.order, f.session, f.again = d.ctx, d.st, d.service, d.task.ID, d.job.ID, "implementer", "Submit the same head again."
		// A successful submission attaches this design, so the state below
		// can show a refusal that attached it too early.
		design, version, err := f.st.CreateSystemDesign(f.ctx, core.SystemDesign{ID: "DESIGN-gov", Title: "Gov", Category: "Architecture"}, core.SystemDesignVersion{
			Content: "# Gov\n\n```conveyor:governs\n- repo: app\n  paths:\n    - internal/**\n```", Origin: core.SystemDesignOriginOperator,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err = f.st.ConfirmSystemDesignVersion(f.ctx, design.ID, version.Version); err != nil {
			t.Fatal(err)
		}
		f.designID = design.ID
	}
	policy, err := docsconfig.Parse([]byte(docsReadGuardPolicy))
	if err != nil {
		t.Fatal(err)
	}
	f.policy = policy
	call := func(name string) error {
		f.calls = append(f.calls, name)
		return f.onCall(name)
	}
	f.service.DiscoverDocumentationPolicy = func(_ context.Context, _, revision string) githubtrigger.DocumentationPolicyDiscovery {
		name := "policy:" + revision
		if revision == f.base {
			name = "policy:base"
		}
		_ = call(name)
		return f.declare(revision)
	}
	f.service.DiscoverRiskDeclaration = func(context.Context, string, string) riskpolicy.DeclarationInput {
		return riskpolicy.DeclarationInput{State: riskpolicy.DeclarationAbsent}
	}
	f.service.SubmissionPR = func(_ context.Context, _, branch string) (githubtrigger.SubmissionPullRequest, error) {
		if err := call("pr"); err != nil {
			return githubtrigger.SubmissionPullRequest{}, err
		}
		pr := githubtrigger.SubmissionPullRequest{Number: 54, URL: "https://github.com/acme/app/pull/54", Body: "docs: none unchanged API"}
		pr.Head.Ref, pr.Head.SHA, pr.Base.Ref, pr.Base.SHA = branch, f.prHead, "main", f.base
		return pr, nil
	}
	f.service.SubmissionChangedPaths = func(context.Context, *config.Config, core.Task) ([]string, error) {
		return []string{"internal/server.go"}, call("paths")
	}
	f.service.ReconcileSubmissionPR = func(context.Context, string, githubtrigger.SubmissionPullRequest, string) error {
		f.bodyWrites++
		return nil
	}
	return f
}

func (f *docsReadGuardFixture) submit(ctx context.Context) (map[string]any, error) {
	f.calls = nil
	return f.service.SubmitForReview(ctx, f.order, f.session, f.head)
}

// answers makes every declaration read end in state. A present one has valid rules.
func (f *docsReadGuardFixture) answers(state, reason string) {
	f.declare = func(revision string) githubtrigger.DocumentationPolicyDiscovery {
		d := githubtrigger.DocumentationPolicyDiscovery{Revision: revision, State: state, Reason: reason}
		if state == "present" {
			d.Policy = f.policy
		}
		return d
	}
}

// docsReadGuardState is every record that a refused submission must leave as it was.
type docsReadGuardState struct {
	Task     core.Task
	Jobs     []core.Job
	Orders   []core.WorkOrder
	Events   []core.Event
	Context  core.TaskContext
	Designs  []core.Event
	Ratings  []core.RiskRating
	Evidence *core.DocumentationGateEvidence
}

func (f *docsReadGuardFixture) state(t *testing.T) docsReadGuardState {
	t.Helper()
	var s docsReadGuardState
	var errs [7]error
	s.Task, errs[0] = f.st.GetTask(f.ctx, f.task)
	s.Jobs, errs[1] = f.st.ListJobs(f.ctx, f.task)
	s.Orders, errs[2] = f.st.ListTaskWorkOrders(f.ctx, f.task)
	s.Events, errs[3] = f.st.ListEvents(f.ctx, f.task)
	s.Context, errs[4] = store.TaskContextForTask(f.ctx, f.st, f.task)
	s.Designs, errs[5] = f.st.ListTaskDesignContextEvents(f.ctx, f.task)
	s.Ratings, errs[6] = f.st.ListTaskRiskRatings(f.ctx, f.task)
	if err := errors.Join(errs[:]...); err != nil {
		t.Fatal(err)
	}
	evidence, err := f.st.GetDocumentationGateEvidence(f.ctx, f.task, f.head)
	if err == nil {
		s.Evidence = &evidence
	} else if !errors.Is(err, store.ErrNotFound) {
		t.Fatal(err)
	}
	return s
}

func (f *docsReadGuardFixture) finished(s docsReadGuardState) (order core.WorkOrderState, job core.JobState) {
	for _, o := range s.Orders {
		if o.ID == f.order {
			order = o.State
		}
	}
	for _, j := range s.Jobs {
		if j.ID == f.order {
			job = j.State
		}
	}
	return order, job
}

// unchanged compares every stored record with before. A conflict fix is
// judged by its own job first, because a completed job is what erases
// evidence.
func (f *docsReadGuardFixture) unchanged(t *testing.T, before docsReadGuardState) {
	t.Helper()
	after := f.state(t)
	order, job := f.finished(after)
	if f.conflictFix && (order != core.WorkOrderClaimed || job != core.JobRunning) {
		t.Fatalf("the refusal completed the conflict fix: order=%s job=%s", order, job)
	}
	if !reflect.DeepEqual(after.Evidence, before.Evidence) {
		t.Fatalf("the refusal changed the evidence:\nbefore %+v\n after %+v", before.Evidence, after.Evidence)
	}
	if !reflect.DeepEqual(after.Events, before.Events) {
		t.Fatalf("the refusal wrote %d events", len(after.Events)-len(before.Events))
	}
	if order != core.WorkOrderClaimed || job != core.JobRunning || !reflect.DeepEqual(after, before) || f.bodyWrites != 0 {
		t.Fatalf("the refusal changed stored records (pull request writes %d):\nbefore %+v\n after %+v", f.bodyWrites, before, after)
	}
}

// refused submits, and requires exactly want after exactly the reads calls.
// It returns the message that the caller saw.
func (f *docsReadGuardFixture) refused(t *testing.T, want core.RefusalBody, calls ...string) string {
	t.Helper()
	before := f.state(t)
	result, err := f.submit(f.ctx)
	if !slices.Equal(f.calls, calls) {
		t.Fatalf("reads=%q want %q", f.calls, calls)
	}
	if result != nil || err == nil {
		t.Fatalf("the submission passed: %v", result)
	}
	checkLimitRefusal(t, err, want)
	f.unchanged(t, before)
	return err.Error()
}

// passed submits the same claim and head, and shows that every record a
// refusal must leave does change on success.
func (f *docsReadGuardFixture) passed(t *testing.T, admitted bool, calls ...string) {
	t.Helper()
	before := f.state(t)
	result, err := f.submit(f.ctx)
	if err != nil || !slices.Equal(f.calls, calls) {
		t.Fatalf("result=%v err=%v reads=%q want %q", result, err, f.calls, calls)
	}
	after := f.state(t)
	if order, job := f.finished(after); order != core.WorkOrderSubmitted || job != core.JobDone || len(after.Events) <= len(before.Events) {
		t.Fatalf("order=%s job=%s events %d->%d", order, job, len(before.Events), len(after.Events))
	}
	if !admitted && after.Evidence != nil {
		t.Fatalf("a submission without a declaration has evidence: %+v", after.Evidence)
	}
	if e := after.Evidence; admitted && (e == nil || e.BaseSHA != f.base || e.HeadSHA != f.head || e.Status != "" || e.NoneReason != "unchanged API" ||
		!slices.Equal(e.ChangedPaths, []string{"internal/server.go"}) || !slices.Equal(e.AffectedDocuments, []string{"docs/api.md"}) || !strings.Contains(string(e.PolicyJSON), "docs/api.md")) {
		t.Fatalf("admitted evidence=%+v", e)
	}
	if f.conflictFix {
		if result["refresh_already_dispatched"] != true || f.bodyWrites != 0 {
			t.Fatalf("result=%v pull request writes=%d", result, f.bodyWrites)
		}
		return
	}
	opened := slices.ContainsFunc(after.Events, func(e core.Event) bool { return e.Kind == "pull_request.opened" })
	if !opened || f.bodyWrites != 1 || after.Task.NextStage != core.StageReview || len(before.Context.Designs) != 0 || len(after.Context.Designs) != 1 ||
		after.Context.Designs[0].ID != f.designID || len(after.Designs) <= len(before.Designs) || len(before.Ratings) != 0 || len(after.Ratings) != 1 {
		t.Fatalf("opened=%t writes=%d next=%s designs=%+v design events %d->%d ratings=%+v", opened, f.bodyWrites, after.Task.NextStage, after.Context.Designs, len(before.Designs), len(after.Designs), after.Ratings)
	}
}

func docsReadGuardRefusal(state, where, reason, check string) core.RefusalBody {
	return core.RefusalBody{Error: "docs_declaration", Message: "submission refused before side effects: documentation declaration " + state + " at " + where + ": " + reason,
		Unchanged: core.RefusalUnchangedChange, NextStep: &core.RefusalStep{Actor: core.RefusalOperator, Text: check}}
}

func docsReadGuardAtBase(state, base, reason string) core.RefusalBody {
	return docsReadGuardRefusal(state, "base "+base, reason, "Check the documentation declaration at base "+base+".")
}

// docsReadGuardLimited is want after a used-up request limit: the calling
// agent acts, not before after. An empty after means that GitHub gave no time.
func docsReadGuardLimited(t *testing.T, want core.RefusalBody, again, after string) core.RefusalBody {
	t.Helper()
	want.Message += "; the workspace's GitHub App has used up its GitHub request limit"
	want.NextStep = limitBody(t, want.Unchanged, again, after).NextStep
	return want
}

// docsReadGuardGitHub is a GitHub App server with valid documentation rules.
// fail answers a named read instead when it returns true.
type docsReadGuardGitHub struct {
	hits    map[string]int
	content string
	fail    func(read string, w http.ResponseWriter) bool
}

// github makes the service read the declaration from a fake GitHub through
// the client that conveyord uses.
func (f *docsReadGuardFixture) github(t *testing.T) *docsReadGuardGitHub {
	t.Helper()
	g := &docsReadGuardGitHub{hits: map[string]int{}, content: docsReadGuardPolicy, fail: func(string, http.ResponseWriter) bool { return false }}
	tree, directory, blob := strings.Repeat("c", 40), strings.Repeat("d", 40), strings.Repeat("e", 40)
	reads := map[string]struct {
		name   string
		answer func() any
	}{
		"/app/installations/12": {"installation", func() any {
			return map[string]any{"id": 12, "app_id": 41, "account": map[string]string{"login": "acme"}}
		}},
		"/app/installations/12/access_tokens": {"token", func() any {
			return map[string]any{"token": limitToken, "expires_at": time.Now().Add(30 * time.Minute)}
		}},
		"/installation/repositories": {"repositories", func() any {
			return map[string]any{"repositories": []map[string]string{{"full_name": "acme/app"}}}
		}},
		"/repos/acme/app/git/ref/heads/main": {"ref", func() any {
			return map[string]any{"object": map[string]string{"sha": f.base, "type": "commit"}}
		}},
		"/repos/acme/app/git/commits/" + f.base: {"commit", func() any {
			return map[string]any{"sha": f.base, "tree": map[string]string{"sha": tree}}
		}},
		"/repos/acme/app/git/trees/" + tree: {"root", func() any {
			return map[string]any{"sha": tree, "tree": []map[string]string{{"path": ".conveyor", "mode": "040000", "type": "tree", "sha": directory}}}
		}},
		"/repos/acme/app/git/trees/" + directory: {"directory", func() any {
			return map[string]any{"sha": directory, "tree": []map[string]string{{"path": "docs.yaml", "mode": "100644", "type": "blob", "sha": blob}}}
		}},
		"/repos/acme/app/git/blobs/" + blob: {"blob", func() any {
			return map[string]any{"encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(g.content)), "size": len(g.content)}
		}},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		read, ok := reads[r.URL.Path]
		if !ok {
			t.Errorf("unexpected GitHub endpoint: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		g.hits[read.name]++
		if !g.fail(read.name, w) {
			_ = json.NewEncoder(w).Encode(read.answer())
		}
	}))
	t.Cleanup(server.Close)
	workspace, _ := store.WorkspaceFromContext(f.ctx)
	f.service.DiscoverDocumentationPolicy = nil
	f.service.GitHubApps = githubtrigger.NewAppClient(server.Client(), server.URL)
	f.service.WorkspaceGitHubApps = documentationAppStore{credential: core.WorkspaceGitHubAppCredential{
		WorkspaceGitHubAppStatus: core.WorkspaceGitHubAppStatus{WorkspaceID: workspace, AppID: 41, InstallationID: 12, Connected: true},
		PrivateKey:               docsReadGuardKey(),
	}}
	return g
}

// failing answers read with status and a body that no refusal may show. A
// limited answer states that no request is left, and reset when it is set.
func (g *docsReadGuardGitHub) failing(read string, status int, limited bool, reset time.Time) {
	g.fail = func(name string, w http.ResponseWriter) bool {
		if name != read {
			return false
		}
		if limited {
			w.Header().Set("X-RateLimit-Remaining", "0")
		}
		if !reset.IsZero() {
			w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(reset.Unix(), 10))
		}
		w.WriteHeader(status)
		fmt.Fprintf(w, `{"message":%q}`, limitResponse)
		return true
	}
}

func (g *docsReadGuardGitHub) healthy() {
	g.fail = func(string, http.ResponseWriter) bool { return false }
}

// docsReadGuardCorrections proves that only a proven absence passes without
// evidence, for an ordinary submission and for a conflict fix whose refresh is
// already dispatched.
func docsReadGuardCorrections(t *testing.T, backend string) {
	ordinary := []string{"pr", "paths", "policy:base"}

	// Only a proven absence may erase earlier evidence of the same head.
	t.Run("docsReadGuardPrior", func(t *testing.T) {
		for _, tc := range []struct {
			name, state, reason string
		}{
			{"unknown/pr", "unknown", "the base commit could not be read"},
			{"unknown/forge", "unknown", "the base commit could not be read"},
			{"empty", "", ""},
			{"unavailable", "unavailable", "the declaration blob could not be read"},
			{"malformed", "malformed", "the documentation declaration could not be parsed"},
			{"missing-repository", "", ""},
			{"moved-base", "unknown", "the base commit's tree could not be read"},
			{"cancelled", "unknown", "the base commit could not be read"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newDocsReadGuard(t, backend, true)
				seeded := core.DocumentationGateEvidence{TaskID: f.task, HeadSHA: f.head, BaseSHA: f.base,
					PolicyJSON:   []byte(`{"schema_version":1,"docs":[{"path":"docs/api.md","governs":["internal/**"]}],"rule":{"none_statement":"docs: none","reason_required":true}}`),
					ChangedPaths: []string{"internal/server.go"}, AgentAuthoredBody: "docs: none STORED-REASON"}
				if err := f.st.RecordDocumentationGateEvidence(f.ctx, seeded); err != nil {
					t.Fatal(err)
				}
				before := f.state(t)
				if before.Evidence == nil || before.Evidence.NoneReason != "STORED-REASON" {
					t.Fatalf("seeded evidence=%+v", before.Evidence)
				}
				if tc.name == "unknown/forge" {
					f.service.SubmissionPR = nil
				}
				f.answers(tc.state, tc.reason)
				state, reason := tc.state, tc.reason
				if state == "" {
					state, reason = "unknown", docsReadGuardNoRead
				}
				switch tc.name {
				case "missing-repository":
					repos := f.cfg.Repos
					f.cfg.Repos = nil
					f.refused(t, docsReadGuardMissingRepository())
					f.cfg.Repos = repos
				case "moved-base":
					failed := f.declare
					f.answers("present", "")
					present := f.declare
					f.declare = func(revision string) githubtrigger.DocumentationPolicyDiscovery {
						if revision == f.base {
							return failed(revision)
						}
						return present(revision)
					}
					f.refused(t, docsReadGuardAtBase(state, f.base, reason), "policy:main", "pr", "policy:base")
				case "cancelled":
					f.cancelled(t, "policy:main", "policy:main")
				default:
					f.refused(t, docsReadGuardAtBase(state, "main", reason), "policy:main")
				}
				if after := f.state(t); !reflect.DeepEqual(after, before) {
					t.Fatalf("stored records changed:\nbefore %+v\n after %+v", before, after)
				}
				// The proven absence of the declaration does erase it.
				f.answers("absent", "")
				f.passed(t, false, "policy:main")
			})
		}
	})
	t.Run("docsReadGuardUnknown", func(t *testing.T) {
		f := newDocsReadGuard(t, backend, false)
		f.answers("unknown", "the base commit could not be read")
		f.refused(t, docsReadGuardAtBase("unknown", f.base, "the base commit could not be read"), ordinary...)
		f.answers("absent", "")
		f.passed(t, false, ordinary...)
	})
	t.Run("docsReadGuardEmpty", func(t *testing.T) {
		for name, state := range map[string]string{"empty": "", "unexpected": "surprise"} {
			t.Run(name, func(t *testing.T) {
				f := newDocsReadGuard(t, backend, false)
				f.answers(state, "")
				f.refused(t, docsReadGuardAtBase("unknown", f.base, docsReadGuardNoRead), ordinary...)
				f.answers("absent", "")
				f.passed(t, false, ordinary...)
			})
		}
	})
	t.Run("docsReadGuardSatisfied", func(t *testing.T) {
		f := newDocsReadGuard(t, backend, false)
		f.answers("unknown", "the base commit could not be read")
		f.refused(t, docsReadGuardAtBase("unknown", f.base, "the base commit could not be read"), ordinary...)
		f.answers("present", "")
		f.passed(t, true, ordinary...)
	})
	t.Run("docsReadGuardReads", func(t *testing.T) {
		messages := map[string]string{}
		for _, tc := range []struct{ read, other, state, reason string }{
			{"root", "blob", "unknown", "the base commit's tree could not be read"},
			{"blob", "", "unavailable", "the declaration blob could not be read"},
		} {
			t.Run(tc.read, func(t *testing.T) {
				f := newDocsReadGuard(t, backend, false)
				g := f.github(t)
				g.failing(tc.read, http.StatusServiceUnavailable, false, time.Time{})
				message := f.refused(t, docsReadGuardAtBase(tc.state, f.base, tc.reason), "pr", "paths")
				if g.hits[tc.read] != 3 || tc.other != "" && g.hits[tc.other] != 0 {
					t.Fatalf("GitHub reads=%v", g.hits)
				}
				messages[message] = tc.read
				g.healthy()
				f.passed(t, true, "pr", "paths")
				if g.hits[tc.read] != 4 || g.hits["blob"] == 0 {
					t.Fatalf("the later submission did not read again: %v", g.hits)
				}
			})
		}
		// The map is empty when the backend is not configured and both cases skip.
		if len(messages) == 1 {
			t.Fatalf("different failed reads gave the messages %q", messages)
		}
	})
	t.Run("docsReadGuardInvalid", func(t *testing.T) {
		for _, tc := range []struct{ name, state, reason string }{
			{"malformed", "malformed", "the documentation declaration could not be parsed"},
			{"unavailable", "unavailable", "the declaration blob could not be read"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newDocsReadGuard(t, backend, false)
				g := f.github(t)
				if tc.name == "malformed" {
					g.content += docsReadGuardMarker + ": true\n"
				} else {
					g.failing("blob", http.StatusNotFound, false, time.Time{})
				}
				before := f.state(t)
				_, err := f.submit(f.ctx)
				checkLimitRefusal(t, err, docsReadGuardAtBase(tc.state, f.base, tc.reason))
				f.unchanged(t, before)
				if tc.name == "malformed" {
					// The parser's own error quotes the file, and the refusal does not.
					if _, parseErr := docsconfig.Parse([]byte(g.content)); parseErr == nil || !strings.Contains(parseErr.Error(), docsReadGuardMarker) {
						t.Fatalf("the invalid file has no marker to leak: %v", parseErr)
					}
				}
				if strings.Contains(refusalCauseText(err), docsReadGuardMarker) || g.hits["blob"] != 1 {
					t.Fatalf("cause=%q GitHub reads=%v", refusalCauseText(err), g.hits)
				}
				g.content = docsReadGuardPolicy
				g.healthy()
				f.passed(t, true, "pr", "paths")
			})
		}
	})
	t.Run("docsReadGuardRefresh", func(t *testing.T) {
		t.Run("missing", func(t *testing.T) {
			f := newDocsReadGuard(t, backend, true)
			repos := f.cfg.Repos
			f.cfg.Repos = []config.Repo{{Name: "other", Base: "main", GitHub: "acme/other"}}
			f.answers("absent", "")
			f.refused(t, docsReadGuardMissingRepository())
			f.cfg.Repos = repos
			f.passed(t, false, "policy:main")
		})
		t.Run("local", func(t *testing.T) {
			for slug, calls := range map[string][]string{"": nil, "acme/app": {"policy:main"}} {
				f := newDocsReadGuard(t, backend, true)
				f.cfg.Repos[0].GitHub = slug
				f.answers("absent", "")
				f.passed(t, false, calls...)
			}
		})
		for _, tc := range []struct{ name, state, shown, reason, text string }{
			{"unknown", "unknown", "unknown", "the base commit could not be read", "the base commit could not be read"},
			{"empty", "", "unknown", "", docsReadGuardNoRead},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newDocsReadGuard(t, backend, true)
				f.answers(tc.state, tc.reason)
				f.refused(t, docsReadGuardAtBase(tc.shown, "main", tc.text), "policy:main")
				// Valid rules read the pull request, so the list above would show it.
				f.answers("present", "")
				f.passed(t, true, "policy:main", "pr", "policy:base", "paths")
			})
		}
		t.Run("absent", func(t *testing.T) {
			f := newDocsReadGuard(t, backend, true)
			f.answers("absent", "")
			f.passed(t, false, "policy:main")
		})
		t.Run("moved", func(t *testing.T) {
			f := newDocsReadGuard(t, backend, true)
			f.answers("present", "")
			present := f.declare
			f.declare = func(revision string) githubtrigger.DocumentationPolicyDiscovery {
				if revision == f.base {
					return githubtrigger.DocumentationPolicyDiscovery{Revision: revision, State: "unknown", Reason: "the base commit's tree could not be read"}
				}
				return present(revision)
			}
			// The pull request is at another head too. The failed read of its
			// base commit is refused before that is compared.
			f.prHead = strings.Repeat("c", 40)
			f.refused(t, docsReadGuardAtBase("unknown", f.base, "the base commit's tree could not be read"), "policy:main", "pr", "policy:base")
			f.declare, f.prHead = present, f.head
			f.passed(t, true, "policy:main", "pr", "policy:base", "paths")
		})
	})
	t.Run("docsReadGuardCancel", func(t *testing.T) {
		t.Run("submission", func(t *testing.T) {
			f := newDocsReadGuard(t, backend, false)
			f.answers("unknown", "the base commit could not be read")
			f.cancelled(t, "policy:base", ordinary...)
			f.answers("absent", "")
			f.passed(t, false, ordinary...)
		})
		for _, tc := range []struct {
			at    string
			calls []string
		}{
			{"pr", []string{"policy:main", "pr"}},
			{"paths", []string{"policy:main", "pr", "policy:base", "paths"}},
			{"forge", []string{"policy:main", "forge"}},
		} {
			t.Run("conflict fix/"+tc.at, func(t *testing.T) {
				f := newDocsReadGuard(t, backend, true)
				f.answers("present", "")
				lookup := f.service.SubmissionPR
				if tc.at == "forge" {
					f.github(t)
					f.service.DiscoverDocumentationPolicy = func(_ context.Context, _, revision string) githubtrigger.DocumentationPolicyDiscovery {
						f.calls = append(f.calls, "policy:"+revision)
						return f.declare(revision)
					}
					f.service.SubmissionPR = nil
					f.service.GitHubApps = &githubtrigger.AppClient{Runner: func(string, string) githubtrigger.AppRunner {
						return func(context.Context, ...string) ([]byte, error) {
							f.calls = append(f.calls, "forge")
							return nil, f.onCall("forge")
						}
					}}
				}
				f.cancelled(t, tc.at, tc.calls...)
				f.service.SubmissionPR = lookup
				f.answers("absent", "")
				f.passed(t, false, "policy:main")
			})
		}
	})
	t.Run("docsReadGuardLimit", func(t *testing.T) {
		reset := time.Date(2126, 12, 24, 10, 7, 36, 0, time.UTC)
		for _, tc := range []struct {
			name, read    string
			status, hits  int
			limited       bool
			reset         time.Time
			after         string
			state, reason string
		}{
			{"timed", "blob", http.StatusForbidden, 1, true, reset, "2126-12-24T10:07:36Z", "unavailable", "the declaration blob could not be read"},
			{"untimed", "root", http.StatusTooManyRequests, 3, true, time.Time{}, "", "unknown", "the base commit's tree could not be read"},
			{"permission", "blob", http.StatusForbidden, 1, false, time.Time{}, "", "unavailable", "the declaration blob could not be read"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newDocsReadGuard(t, backend, false)
				g := f.github(t)
				g.failing(tc.read, tc.status, tc.limited, tc.reset)
				want := docsReadGuardAtBase(tc.state, f.base, tc.reason)
				if tc.limited {
					want = docsReadGuardLimited(t, want, f.again, tc.after)
				}
				f.refused(t, want, "pr", "paths")
				if g.hits[tc.read] != tc.hits {
					t.Fatalf("GitHub reads=%v", g.hits)
				}
				g.healthy()
				f.passed(t, true, "pr", "paths")
			})
		}
	})
}

func docsReadGuardMissingRepository() core.RefusalBody {
	return core.RefusalBody{Error: "submission_repo_missing", Message: "repo app not found", Unchanged: core.RefusalUnchangedChange,
		NextStep: &core.RefusalStep{Actor: core.RefusalOperator, Text: "Restore the configuration of task repository app."}}
}

// cancelled submits with a context that ends during the read at. The error
// is the cancellation and no refusal, because nothing is known about the
// declaration, and every record stays.
func (f *docsReadGuardFixture) cancelled(t *testing.T, at string, calls ...string) {
	t.Helper()
	before := f.state(t)
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	f.onCall = func(call string) error {
		if call != at {
			return nil
		}
		cancel()
		// A failure that is not read again, so no retry wait sees the
		// cancellation before the failure is judged.
		return githubtrigger.StatusError(http.StatusNotFound, errors.New("the read was cut off"))
	}
	result, err := f.submit(ctx)
	f.onCall = func(string) error { return nil }
	if result != nil || !errors.Is(err, context.Canceled) || refusalCode(err) != "" || !slices.Equal(f.calls, calls) {
		t.Fatalf("result=%v err=%v code=%q reads=%q want %q", result, err, refusalCode(err), f.calls, calls)
	}
	f.unchanged(t, before)
}

// docsReadGuardProduction reads the base branch head of a conflict fix through
// the client that conveyord uses.
func docsReadGuardProduction(t *testing.T, backend string) {
	t.Run("docsReadGuardCancel", func(t *testing.T) {
		f := newDocsReadGuard(t, backend, true)
		g := f.github(t)
		ctx, cancel := context.WithCancel(f.ctx)
		defer cancel()
		g.fail = func(read string, w http.ResponseWriter) bool {
			if read != "ref" {
				return false
			}
			cancel()
			w.WriteHeader(http.StatusBadGateway)
			return true
		}
		before := f.state(t)
		result, err := f.submit(ctx)
		if result != nil || !errors.Is(err, context.Canceled) || refusalCode(err) != "" || g.hits["ref"] != 1 || g.hits["commit"] != 0 || len(f.calls) != 0 {
			t.Fatalf("result=%v err=%v GitHub reads=%v calls=%q", result, err, g.hits, f.calls)
		}
		f.unchanged(t, before)
		g.healthy()
		f.passed(t, true, "pr", "paths")
		if g.hits["ref"] != 2 || g.hits["commit"] != 1 {
			t.Fatalf("the later submission did not read again: %v", g.hits)
		}
	})
	t.Run("docsReadGuardLimit", func(t *testing.T) {
		reset := time.Date(2126, 12, 24, 10, 7, 36, 0, time.UTC)
		for _, tc := range []struct {
			name, read   string
			status, hits int
			limited      bool
			reset        time.Time
			after, state string
		}{
			{"timed", "ref", http.StatusForbidden, 1, true, reset, "2126-12-24T10:07:36Z", "rate_limited"},
			{"untimed", "ref", http.StatusTooManyRequests, 3, true, time.Time{}, "", "rate_limited"},
			{"permission", "ref", http.StatusForbidden, 1, false, time.Time{}, "", "permission"},
			{"declaration", "commit", http.StatusForbidden, 1, true, reset, "2126-12-24T10:07:36Z", ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newDocsReadGuard(t, backend, true)
				g := f.github(t)
				g.failing(tc.read, tc.status, tc.limited, tc.reset)
				want := docsReadGuardRefusal("unknown", "base branch main", "the branch head could not be read ("+tc.state+")", "Check that GitHub can read base branch main.")
				if tc.read == "commit" {
					want = docsReadGuardAtBase("unknown", f.base, "the base commit could not be read")
				}
				if tc.limited {
					want = docsReadGuardLimited(t, want, f.again, tc.after)
				}
				f.refused(t, want)
				if g.hits[tc.read] != tc.hits || tc.read == "ref" && g.hits["commit"] != 0 {
					t.Fatalf("GitHub reads=%v", g.hits)
				}
				g.healthy()
				f.passed(t, true, "pr", "paths")
			})
		}
	})
}
