package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/backend"
	"github.com/kidus-tiliksew/conveyor/internal/testsupport/dispatchfailurefixture"
)

// DEC-39; component-runtime. Both durable selections execute real migrations,
// identity/workspace bootstrap, startup reconciliation and ordered shutdown.
// A SingleStore subtest that finds a database another subtest's daemon already
// migrated reuses it with every table but the migration ledger emptied, since
// creating and migrating a distributed database takes most of a minute.
func TestConveyordDurableStartupIntegration(t *testing.T) {
	if path := os.Getenv("CONVEYOR_DURABLE_STARTUP_CONFIG"); path != "" {
		flag.CommandLine = flag.NewFlagSet("conveyord", flag.ExitOnError)
		os.Args = []string{"conveyord", "-config", path, "-addr", os.Getenv("CONVEYOR_DURABLE_STARTUP_ADDR"), "-poll-github", "0s"}
		main()
		return
	}
	parent := t
	for _, name := range []string{"postgres", "singlestore"} {
		// migrated names the SingleStore database a daemon has migrated.
		var migrated string
		database := func(t *testing.T) string {
			t.Helper()
			if name != "singlestore" {
				return durableStartupDatabase(t, name)
			}
			if migrated != "" {
				emptyDurableStartupDatabase(t, migrated)
				return migrated
			}
			return durableStartupDatabaseFor(t, parent, name)
		}
		start := func(t *testing.T, raw, cfgPath string, timeout time.Duration) *durableDaemon {
			t.Helper()
			started := time.Now()
			defer func() {
				t.Logf("%s daemon start to healthy elapsed=%s deadline=%s", name, time.Since(started).Round(time.Millisecond), timeout)
			}()
			daemon := startDurableDaemon(t, raw, cfgPath, timeout)
			if name == "singlestore" {
				migrated = strings.TrimSpace(raw)
			}
			return daemon
		}
		t.Run(name, func(t *testing.T) {
			raw := database(t)
			dir := t.TempDir()
			cfgPath := filepath.Join(dir, "conveyor.yaml")
			requireStartupWrite(t, cfgPath, []byte(durableStartupConfig(name, "startup")))
			// The file names only the backend, as conveyor init writes it, and the
			// environment value is padded: the checks below open raw itself and
			// find what this daemon wrote (req-deployment-and-releases AC-2.3).
			// This first start runs every migration. SingleStore migrations take
			// close to 45 seconds on CI runners, so its first start gets 120.
			firstStart := 45 * time.Second
			if name == "singlestore" {
				firstStart = 120 * time.Second
			}
			daemon := start(t, "  "+raw+" \n", cfgPath, firstStart)
			if code, body := daemon.post(t, "/v1/workspaces", durableStartupToken, `{"id":"created","name":"Created","document":{"repos":[]}}`); code != http.StatusCreated {
				t.Fatalf("create workspace status=%d body=%s", code, body)
			}
			b := daemon.stop(t)
			label := "PostgreSQL"
			if name == "singlestore" {
				label = "SingleStore"
			}
			if !strings.Contains(string(b), "using durable "+label+" store with the event log") {
				t.Fatalf("startup log missing backend: %s", b)
			}
			requireReadStatsLogged(t, string(b))
			requireCompressionSummary(t, name, string(b))
			deprecationWarning := config.DeprecatedGitHubAppKeyEncryptionKeyEnv + " is deprecated; rename it to " + config.GitHubAppKeyEncryptionKeyEnv
			// The routing-only fixture carries executor models; the deployment
			// loader ignores and names them (component-runtime).
			if !strings.Contains(string(b), "ignoring retired execution detail in deployment configuration (DEC-56): routing.stages.implement.execution, routing.stages.implement.model") {
				t.Fatalf("startup did not load the deployment file through the deployment loader: %s", b)
			}
			if strings.Count(string(b), deprecationWarning) != 1 || strings.Contains(string(b), "GitHub App key encryption unavailable") {
				t.Fatalf("startup log must warn once about the deprecated App key variable and install the key: %s", b)
			}
			st, err := backend.Open(store.WithActor(t.Context(), store.SystemActor()), config.Database{Backend: name, URL: raw})
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			if _, err = st.VerifyPersonalAccessToken(store.WithActor(t.Context(), store.SystemActor()), durableStartupToken); err != nil {
				t.Fatal(err)
			}
			if _, err = st.GetWorkspace(store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "startup"), "startup"); err != nil {
				t.Fatal(err)
			}
			if st.Log() == nil {
				t.Fatal("missing durable event log")
			}
			if _, err = st.GetWorkspace(store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "created"), "created"); err != nil {
				t.Fatal(err)
			}
		})
		// DEC-75(3), DEC-75(4): a deployment without a configured workspace
		// serves its owner, who creates the first workspace through the API.
		t.Run(name+"/NoConfiguredWorkspaceFirstCreation", func(t *testing.T) {
			raw := database(t)
			cfgPath := filepath.Join(t.TempDir(), "conveyor.yaml")
			requireStartupWrite(t, cfgPath, []byte(durableStartupConfig(name, "")))
			daemon := start(t, raw, cfgPath, 90*time.Second)
			if code, body := daemon.get(t, "/v1/workspaces", durableStartupToken); code != http.StatusOK || strings.Contains(body, `"id"`) {
				t.Fatalf("owner workspaces before creation status=%d body=%s", code, body)
			}
			if code, body := daemon.post(t, "/v1/workspaces", durableStartupToken, `{"id":"first","name":"First","document":{"repos":[]}}`); code != http.StatusCreated {
				t.Fatalf("first workspace status=%d body=%s", code, body)
			}
			if code, body := daemon.get(t, "/v1/workspaces", durableStartupToken); code != http.StatusOK || !strings.Contains(body, `"id":"first"`) {
				t.Fatalf("owner workspaces after creation status=%d body=%s", code, body)
			}
			logs := daemon.stop(t)
			if !strings.Contains(string(logs), "no bootstrap workspace configured; first-run workspace creation is available") {
				t.Fatalf("startup did not report first-run creation: %s", logs)
			}
			st, err := backend.Open(store.WithActor(t.Context(), store.SystemActor()), config.Database{Backend: name, URL: raw})
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			owner, err := st.VerifyPersonalAccessToken(t.Context(), durableStartupToken)
			if err != nil {
				t.Fatal(err)
			}
			if caller, err := st.GetCallerIdentity(t.Context(), owner.ID, "first"); err != nil || caller.Role != core.WorkspaceRoleOperator {
				t.Fatalf("creator binding=%+v err=%v", caller, err)
			}
			if org := durableScalar(t, name, raw, "SELECT org_id FROM workspaces WHERE id='first'"); org != "deployment" {
				t.Fatalf("first workspace organization=%q", org)
			}
			if orgs := durableScalar(t, name, raw, "SELECT COUNT(*) FROM orgs"); orgs != "1" {
				t.Fatalf("organizations=%s", orgs)
			}
		})
		// DEC-75(4): a demotion and an exclusion survive a real restart.
		t.Run(name+"/MembershipDecisionsSurviveRestart", func(t *testing.T) {
			raw := database(t)
			cfgPath := filepath.Join(t.TempDir(), "conveyor.yaml")
			requireStartupWrite(t, cfgPath, []byte(durableStartupConfig(name, "startup")))
			daemon := start(t, raw, cfgPath, 90*time.Second)
			st, err := backend.Open(store.WithActor(t.Context(), store.SystemActor()), config.Database{Backend: name, URL: raw})
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			owner, err := st.VerifyPersonalAccessToken(t.Context(), durableStartupToken)
			if err != nil {
				t.Fatal(err)
			}
			systemCtx := store.WithActor(t.Context(), store.Actor{ID: "system", Role: core.ActorSystem})
			if code, body := daemon.post(t, "/v1/users", durableStartupToken, `{"email":"second@example.test","display_name":"Second"}`); code != http.StatusOK || body != "{\"accepted\":true}\n" {
				t.Fatalf("provision second status=%d body=%q", code, body)
			}
			if code, body := daemon.post(t, "/v1/workspaces", durableStartupToken, `{"id":"excluded","name":"Excluded","document":{"repos":[]}}`); code != http.StatusCreated {
				t.Fatalf("excluded workspace status=%d body=%s", code, body)
			}
			for _, workspace := range []string{"startup", "excluded"} {
				if code, body := daemon.post(t, "/v1/workspaces/"+workspace+"/members", durableStartupToken, `{"email":"second@example.test","role":"operator"}`); code != http.StatusCreated {
					t.Fatalf("grant second in %s status=%d body=%s", workspace, code, body)
				}
			}
			second, err := st.ProvisionIdentityUser(systemCtx, "second@example.test", "Second")
			if err != nil {
				t.Fatal(err)
			}
			secondPAT, err := st.IssueOwnPersonalAccessToken(systemCtx, second.ID, "second")
			if err != nil {
				t.Fatal(err)
			}
			if code, body := daemon.post(t, "/v1/workspaces/startup/members", secondPAT.Value, `{"email":"`+owner.Email+`","role":"viewer"}`); code != http.StatusCreated {
				t.Fatalf("demote owner status=%d body=%s", code, body)
			}
			if code, body := daemon.do(t, http.MethodDelete, "/v1/workspaces/excluded/members/"+owner.ID, secondPAT.Value, ""); code != http.StatusNoContent {
				t.Fatalf("exclude owner status=%d body=%s", code, body)
			}
			daemon.stop(t)
			restarted := start(t, raw, cfgPath, 90*time.Second)
			code, body := restarted.get(t, "/v1/workspaces", durableStartupToken)
			if code != http.StatusOK || !strings.Contains(body, `"id":"startup"`) || strings.Contains(body, `"id":"excluded"`) {
				t.Fatalf("owner workspaces after restart status=%d body=%s", code, body)
			}
			if code, body := restarted.get(t, "/v1/workspaces/excluded", durableStartupToken); code != http.StatusNotFound {
				t.Fatalf("excluded workspace after restart status=%d body=%s", code, body)
			}
			if code, body := restarted.get(t, "/v1/me?workspace_id=startup", durableStartupToken); code != http.StatusOK || !strings.Contains(body, `"role":"viewer"`) {
				t.Fatalf("owner role after restart status=%d body=%s", code, body)
			}
			restarted.stop(t)
			for workspace, want := range map[string]core.WorkspaceRole{"startup": core.WorkspaceRoleViewer, "excluded": ""} {
				caller, err := st.GetCallerIdentity(t.Context(), owner.ID, workspace)
				if want == "" {
					if !errors.Is(err, store.ErrNotFound) {
						t.Fatalf("owner restored in %s: %+v err=%v", workspace, caller, err)
					}
					continue
				}
				if err != nil || caller.Role != want {
					t.Fatalf("owner in %s=%+v err=%v want %s", workspace, caller, err, want)
				}
			}
			if caller, err := st.GetCallerIdentity(t.Context(), second.ID, "startup"); err != nil || caller.Role != core.WorkspaceRoleOperator {
				t.Fatalf("second operator binding=%+v err=%v", caller, err)
			}
		})
		// A damaged history gets its corrections at start-up. On PostgreSQL a
		// trigger first refuses the first workspace's correction: the daemon
		// logs the failure, checks the next workspace, serves, and the next
		// start repeats the check.
		t.Run(name+"/HistoryCorrections", func(t *testing.T) {
			raw := database(t)
			cfgPath := filepath.Join(t.TempDir(), "conveyor.yaml")
			requireStartupWrite(t, cfgPath, []byte(durableStartupConfig(name, "startup")))
			system := store.WithActor(t.Context(), store.SystemActor())
			st, err := backend.Open(system, config.Database{Backend: name, URL: raw})
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			if name == "singlestore" {
				migrated = strings.TrimSpace(raw)
			}
			workspaces := []string{"startup", "zz-later"}
			for _, workspace := range workspaces {
				ctx := store.WithWorkspace(system, workspace)
				if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: workspace, Repos: []config.Repo{{Name: "repo", URL: "https://example.test/repo", Base: "main"}}}); err != nil {
					t.Fatal(err)
				}
				id := workspace + "-task"
				if err := st.CreateTask(ctx, core.Task{ID: id, Workspace: workspace, Repo: "repo", BaseBranch: "main", Branch: "conveyor/task-" + id, State: core.TaskClosed, CreatedAt: time.Now().UTC()}); err != nil {
					t.Fatal(err)
				}
				if err := st.AppendEvent(ctx, core.Event{TaskID: id, Kind: "task.state_changed", Payload: core.JSONPayload(map[string]any{"from": core.TaskClosed, "to": core.TaskClaiming})}); err != nil {
					t.Fatal(err)
				}
			}
			corrections := func(workspace string) int {
				t.Helper()
				events, err := st.ListEvents(store.WithWorkspace(system, workspace), workspace+"-task")
				if err != nil {
					t.Fatal(err)
				}
				count := 0
				for _, event := range events {
					if event.Kind == store.TaskHistoryCorrected {
						count++
					}
				}
				return count
			}
			requireHealthy := func(daemon *durableDaemon) {
				t.Helper()
				if code, body := daemon.get(t, "/healthz", durableStartupToken); code != http.StatusOK {
					t.Fatalf("health after the history check: status=%d body=%s", code, body)
				}
			}
			const failure = "record task history corrections workspace=startup:"
			secret := "ghp_" + strings.Repeat("aB3", 12)
			if name == "postgres" {
				exec := func(sql string) {
					t.Helper()
					pool, err := pgxpool.New(t.Context(), raw)
					if err != nil {
						t.Fatal(err)
					}
					defer pool.Close()
					if _, err := pool.Exec(t.Context(), sql); err != nil {
						t.Fatal(err)
					}
				}
				exec(`CREATE FUNCTION refuse_startup_correction() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	RAISE EXCEPTION '` + secret + ` refused by the fixture';
END $$`)
				exec(`CREATE TRIGGER refuse_startup_correction BEFORE INSERT ON events FOR EACH ROW
	WHEN (NEW.kind = '` + store.TaskHistoryCorrected + `' AND NEW.workspace_id = 'startup') EXECUTE FUNCTION refuse_startup_correction()`)
				daemon := start(t, raw, cfgPath, 90*time.Second)
				requireHealthy(daemon)
				if got := []int{corrections("startup"), corrections("zz-later")}; got[0] != 0 || got[1] != 1 {
					t.Fatalf("corrections=%v, want none in the failed workspace and one in the next", got)
				}
				logs := string(daemon.stop(t))
				if strings.Contains(logs, secret) || strings.Contains(logs, "refused by the fixture") {
					t.Fatal("the start-up log carries the database's text")
				}
				if strings.Count(logs, "sqlstate=P0001") != 1 {
					t.Fatalf("the start-up log holds %d driver lines for the refused insert, want 1", strings.Count(logs, "sqlstate=P0001"))
				}
				failed, later := strings.Index(logs, failure), strings.Index(logs, "recorded 1 task history correction(s) workspace=zz-later")
				if failed < 0 || later < failed {
					t.Fatalf("log order failure=%d later=%d, want the logged failure and then the next workspace: %s", failed, later, logs)
				}
				exec(`DROP TRIGGER refuse_startup_correction ON events`)
			}
			daemon := start(t, raw, cfgPath, 90*time.Second)
			requireHealthy(daemon)
			for _, workspace := range workspaces {
				if got := corrections(workspace); got != 1 {
					t.Fatalf("%s has %d corrections after start-up, want 1", workspace, got)
				}
			}
			if logs := string(daemon.stop(t)); strings.Contains(logs, failure) || !strings.Contains(logs, "recorded 1 task history correction(s) workspace=startup") {
				t.Fatalf("start-up log lacks the recorded correction: %s", logs)
			}
		})
		if name != "singlestore" {
			// PostgreSQL runs the same table in the dispatch package, as
			// TestDispatchFinalFailureIntegration.
			continue
		}
		// component-durable-queue rule 9: the real dispatch handler records a
		// job's last failure first and once.
		t.Run(name+"/DispatchFinalFailure", func(t *testing.T) {
			st, err := backend.Open(store.WithActor(t.Context(), store.SystemActor()), config.Database{Backend: name, URL: database(t)})
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			dispatchfailurefixture.Run(t, st, func(st store.Store, cfg func(context.Context) (*config.Config, error)) []queue.Registration {
				dispatcher := dispatch.New(st, &config.Config{}, nil)
				dispatcher.ConfigProvider = cfg
				return dispatcher.Registrations(&dispatch.ShutdownMarker{})
			})
		})
	}
}

const durableStartupToken = "startup-fixture-token"

func durableStartupConfig(name, workspace string) string {
	head := ""
	if workspace != "" {
		head = "workspace: " + workspace + "\n"
	}
	body := fmt.Sprintf(`database: {backend: %s}
routing:
  stages:
    triage: {model: fixture, timeout: 20m, execution: in_process}
    spec: {model: fixture, timeout: 30m, execution: mcp}
    implement: {model: fixture, timeout: 4h, execution: mcp}
    review: {model: fixture, timeout: 1h, execution: mcp}
`, name)
	if workspace != "" {
		body += `repos:
  - {name: repo, url: https://example.test/repo, base: main}
`
	}
	return head + body
}

type durableDaemon struct {
	addr    string
	logPath string
	ctx     context.Context
	cancel  context.CancelFunc
	cmd     *exec.Cmd
	done    chan error
	client  http.Client
}

// startDurableDaemon runs the real daemon in a child process against raw and
// waits for /healthz. Readiness polling observes process health only; no
// membership ordering depends on it.
func startDurableDaemon(t *testing.T, raw, cfgPath string, timeout time.Duration) *durableDaemon {
	t.Helper()
	dir := filepath.Dir(cfgPath)
	envPath := filepath.Join(dir, "empty.env")
	requireStartupWrite(t, envPath, nil)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	listener.Close()
	ctx, cancel := context.WithTimeout(store.WithActor(t.Context(), store.SystemActor()), timeout)
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestConveyordDurableStartupIntegration$")
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "CONVEYOR_") {
			cmd.Env = append(cmd.Env, e)
		}
	}
	cmd.Env = append(cmd.Env, "CONVEYOR_DURABLE_STARTUP_CONFIG="+cfgPath, "CONVEYOR_DURABLE_STARTUP_ADDR="+addr, "CONVEYOR_ENV_FILE="+envPath, "CONVEYOR_DATABASE_URL="+raw, "CONVEYOR_API_TOKEN="+durableStartupToken, "CONVEYOR_LLM_API_KEY=unused-fixture-key",
		// The deprecated alias alone supplies the App key encryption key and
		// warns once (DEC-59 clause 2; req-delivery-and-forge AC-1.11).
		config.DeprecatedGitHubAppKeyEncryptionKeyEnv+"="+base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{8}, 32)))
	logPath := filepath.Join(dir, fmt.Sprintf("daemon-%d.log", time.Now().UnixNano()))
	output, err := os.Create(logPath)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() { output.Close() })
	cmd.Stdout = output
	cmd.Stderr = output
	if err = cmd.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	d := &durableDaemon{addr: addr, logPath: logPath, ctx: ctx, cancel: cancel, cmd: cmd, done: make(chan error, 1), client: http.Client{Timeout: time.Second}}
	go func() { d.done <- cmd.Wait() }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-d.done:
		case <-time.After(5 * time.Second):
		}
	})
	ready := false
	for !ready && ctx.Err() == nil {
		select {
		case err := <-d.done:
			b, _ := os.ReadFile(logPath)
			t.Fatalf("startup exited: %v\n%s", err, b)
		default:
		}
		response, err := d.client.Get("http://" + addr + "/healthz")
		if err == nil {
			response.Body.Close()
			ready = response.StatusCode == http.StatusOK
		}
		if !ready {
			time.Sleep(50 * time.Millisecond)
		}
	}
	if !ready {
		t.Fatal("daemon did not become healthy")
	}
	d.client.Timeout = 10 * time.Second
	return d
}

func (d *durableDaemon) do(t *testing.T, method, path, token, body string) (int, string) {
	t.Helper()
	request, err := http.NewRequestWithContext(d.ctx, method, "http://"+d.addr+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json")
	response, err := d.client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	payload, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, string(payload)
}

func (d *durableDaemon) get(t *testing.T, path, token string) (int, string) {
	t.Helper()
	return d.do(t, http.MethodGet, path, token, "")
}

func (d *durableDaemon) post(t *testing.T, path, token, body string) (int, string) {
	t.Helper()
	return d.do(t, http.MethodPost, path, token, body)
}

// stop interrupts the daemon, requires an orderly exit, and returns its log.
func (d *durableDaemon) stop(t *testing.T) []byte {
	t.Helper()
	if err := d.cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-d.done:
		if err != nil {
			t.Fatal(err)
		}
		d.done <- nil
	case <-d.ctx.Done():
		t.Fatal("shutdown timed out")
	}
	b, _ := os.ReadFile(d.logPath)
	return b
}

// durableScalar reads one value through the backend's native driver.
func durableScalar(t *testing.T, name, raw, query string) string {
	t.Helper()
	var value any
	if name == "postgres" {
		pool, err := pgxpool.New(t.Context(), raw)
		if err != nil {
			t.Fatal(err)
		}
		defer pool.Close()
		if err := pool.QueryRow(t.Context(), query).Scan(&value); err != nil {
			t.Fatal(err)
		}
	} else {
		cfg, err := mysql.ParseDSN(raw)
		if err != nil {
			t.Fatal(err)
		}
		connector, err := mysql.NewConnector(cfg)
		if err != nil {
			t.Fatal(err)
		}
		db := sql.OpenDB(connector)
		defer db.Close()
		if err := db.QueryRowContext(t.Context(), query).Scan(&value); err != nil {
			t.Fatal(err)
		}
	}
	if b, ok := value.([]byte); ok {
		return string(b)
	}
	return fmt.Sprint(value)
}

func requireStartupWrite(t *testing.T, path string, b []byte) {
	t.Helper()
	if err := os.WriteFile(path, b, 0600); err != nil {
		t.Fatal(err)
	}
}
func durableStartupDatabase(t *testing.T, name string) string {
	t.Helper()
	return durableStartupDatabaseFor(t, t, name)
}

// durableStartupDatabaseFor creates an isolated database for t and registers
// a SingleStore database's removal with owner, which may be a parent test
// that outlives t.
func durableStartupDatabaseFor(t, owner *testing.T, name string) string {
	t.Helper()
	variable := "CONVEYOR_TEST_DATABASE_URL"
	if name == "singlestore" {
		variable = "CONVEYOR_TEST_SINGLESTORE_URL"
	}
	raw := os.Getenv(variable)
	if raw == "" {
		t.Skip(variable + " is unset")
	}
	if name == "postgres" {
		u, err := url.Parse(raw)
		if err != nil || !strings.HasSuffix(u.Path, "_test") {
			t.Fatal("startup fixture requires a PostgreSQL _test database")
		}
		admin, err := pgxpool.New(t.Context(), raw)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(admin.Close)
		schema := "startup_" + strings.ReplaceAll(core.NewTaskID(), "-", "_")
		if _, err = admin.Exec(t.Context(), "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, err := admin.Exec(context.Background(), "DROP SCHEMA "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
			if err != nil {
				t.Error(err)
			}
		})
		q := u.Query()
		q.Set("search_path", schema)
		u.RawQuery = q.Encode()
		return u.String()
	}
	cfg, err := mysql.ParseDSN(raw)
	if err != nil || !strings.HasSuffix(cfg.DBName, "_test") {
		t.Fatal("startup fixture requires a SingleStore _test DSN")
	}
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		t.Fatal(err)
	}
	admin := sql.OpenDB(connector)
	owner.Cleanup(func() { admin.Close() })
	database := fmt.Sprintf("startup_%d_test", time.Now().UnixNano())
	if _, err = admin.ExecContext(t.Context(), "CREATE DATABASE `"+database+"` PARTITIONS 2"); err != nil {
		t.Fatal(err)
	}
	owner.Cleanup(func() {
		ctx, cancel := context.WithTimeout(store.WithActor(context.Background(), store.SystemActor()), 30*time.Second)
		defer cancel()
		if _, err := admin.ExecContext(ctx, "DROP DATABASE `"+database+"`"); err != nil {
			owner.Error(err)
		}
	})
	cfg.DBName = database
	preparationConnector, err := mysql.NewConnector(cfg)
	if err != nil {
		t.Fatal(err)
	}
	preparation := sql.OpenDB(preparationConnector)
	createEvents, err := os.ReadFile("../../docs/sql/events-columnstore/01-create.sql")
	if err == nil {
		_, err = preparation.ExecContext(t.Context(), string(createEvents))
	}
	preparation.Close()
	if err != nil {
		t.Fatal(err)
	}
	return cfg.FormatDSN()
}

// emptyDurableStartupDatabase deletes every row of a migrated SingleStore
// database except its migration ledger, so the next daemon starts on an empty
// store without repeating the migrations. DELETE, not TRUNCATE: truncation is
// distributed DDL on SingleStore.
func emptyDurableStartupDatabase(t *testing.T, raw string) {
	t.Helper()
	cfg, err := mysql.ParseDSN(raw)
	if err != nil {
		t.Fatal(err)
	}
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		t.Fatal(err)
	}
	db := sql.OpenDB(connector)
	defer db.Close()
	rows, err := db.QueryContext(t.Context(), "SELECT table_name FROM information_schema.tables WHERE table_schema=? AND table_name<>'conveyor_singlestore_migrations' ORDER BY table_name", cfg.DBName)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var table string
		if err = rows.Scan(&table); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		tables = append(tables, table)
	}
	rows.Close()
	if err = rows.Err(); err != nil || len(tables) == 0 {
		t.Fatalf("migrated startup database tables=%v err=%v", tables, err)
	}
	for _, table := range tables {
		if _, err = db.ExecContext(t.Context(), "DELETE FROM `"+table+"`"); err != nil {
			t.Fatalf("empty %s: %v", table, err)
		}
	}
}

var durableReadStatsLine = regexp.MustCompile(`database read stats \((periodic|final)\): bytes=(\d+) rows=\d+ queries=(\d+) labels=(\d+) top=(.*)`)

// requireReadStatsLogged checks that a running daemon logged its database
// read attribution: a final read line, and a line with positive bytes,
// queries, and labels that names at least one store-method label
// (component-runtime, Start-up checks and background loops).
func requireReadStatsLogged(t *testing.T, daemonLog string) {
	t.Helper()
	final, attributed := false, false
	for _, match := range durableReadStatsLine.FindAllStringSubmatch(daemonLog, -1) {
		if match[1] == "final" {
			final = true
			t.Logf("%s", match[0])
		}
		if match[2] == "0" || match[3] == "0" || match[4] == "0" {
			continue
		}
		for _, group := range regexp.MustCompile(`\[(\S+) bytes=\d+ rows=\d+ queries=\d+\]`).FindAllStringSubmatch(match[5], -1) {
			if group[1] != "unlabeled" {
				attributed = true
			}
		}
	}
	if !final || !attributed {
		t.Fatalf("daemon log lacks database read attribution (final %t, labeled %t): %s", final, attributed, daemonLog)
	}
}

// requireCompressionSummary checks that one daemon start logs exactly one
// SingleStore compression summary, with a negotiation state read from the
// handshake of the store's own connections, and that PostgreSQL logs none
// (component-runtime invariant 43).
func requireCompressionSummary(t *testing.T, backendName, logs string) {
	t.Helper()
	const prefix = "SingleStore protocol compression requested="
	want := 0
	if backendName == "singlestore" {
		want = 1
	}
	if got := strings.Count(logs, prefix); got != want {
		t.Fatalf("%s startup logged %d compression summaries, want %d: %s", backendName, got, want, logs)
	}
	if strings.Contains(logs, "SingleStore connection compression") {
		t.Fatalf("startup logged the retired per-open compression line: %s", logs)
	}
	if want == 0 {
		return
	}
	line := logs[strings.Index(logs, prefix):]
	if end := strings.IndexByte(line, '\n'); end >= 0 {
		line = line[:end]
	}
	if !strings.Contains(line, "requested=true") {
		t.Fatalf("compression summary does not report the default request: %s", line)
	}
	if !strings.HasSuffix(line, "negotiation=negotiated") && !strings.HasSuffix(line, "negotiation=not_negotiated") {
		t.Fatalf("compression summary did not report a handshake-derived state: %s", line)
	}
}
