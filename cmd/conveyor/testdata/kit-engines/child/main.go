// Command kit-engines-child is the exercise and reconciliation entrypoint of
// the engines reference kit. It works only in the one existing container the
// runner hands it, by full ID, and it keeps these obligations itself: the
// runner's container check and the grants are not a sandbox, and nothing in
// this program is confined by them.
//
//	kit-engines-child run
//	kit-engines-child reconcile <step> <run ID>
//
// run is the exercise. It reads the runner's child keys, takes the baseline
// reading of the container, and for each declared operation reads again, asks
// for dispatch, runs the operation as one statement or one transaction, reads
// again, and signals completion only when both readings match the baseline
// and the engine acknowledged the work. reconcile only reads: it prints one
// JSON observation, or exits nonzero with nothing printed when it cannot read.
package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
)

const (
	tableName      = "kit_engines_rows"
	singleStoreDB  = "conveyor_kit_engines"
	passwordHandle = "CONVEYOR_KIT_SECRET_SINGLESTORE_ROOT"
	markerRow      = "marker:seed"
	firstRow       = "first"
	// badColumn is the column only the injected second statement names. A
	// failure counts as that statement's only by its structured code: the
	// PostgreSQL SQLSTATE 42703 (undefined_column) or the MySQL protocol
	// error number 1054 (ER_BAD_FIELD_ERROR), never by a name in a message.
	badColumn           = "missing_column"
	undefinedColumnCode = "42703"
	badFieldErrorNumber = 1054
	// launchMarker is the file the exercise writes into its attempt directory
	// before anything else, so a test can tell that the runner started it.
	launchMarker = "child-started"
)

var runIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

func main() {
	if err := dispatch(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "kit-engines-child:", scrub(err.Error()))
		os.Exit(1)
	}
}

func dispatch(args []string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Second)
	defer cancel()
	switch {
	case len(args) == 1 && args[0] == "run":
		return exercise(ctx)
	case len(args) == 3 && args[0] == "reconcile":
		return reconcile(ctx, args[1], args[2])
	}
	return errors.New("usage: kit-engines-child run | reconcile <step> <run ID>")
}

// scrub keeps the SingleStore password out of every message.
func scrub(text string) string {
	if password := os.Getenv(passwordHandle); password != "" {
		text = strings.ReplaceAll(text, password, "[redacted]")
	}
	return text
}

// target is the granted loopback database target of the engine binding.
type target struct {
	scheme, addr string
}

func grantedTarget() (target, error) {
	raw := os.Getenv("CONVEYOR_KIT_BINDING_ENGINE")
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "postgres" && u.Scheme != "mysql") {
		return target{}, errors.New("CONVEYOR_KIT_BINDING_ENGINE is not a granted postgres:// or mysql:// target")
	}
	return target{scheme: u.Scheme, addr: u.Host}, nil
}

func (t target) port() string {
	_, port, _ := net.SplitHostPort(t.addr)
	return port
}

func grantedContainer() (string, error) {
	id := os.Getenv("CONVEYOR_KIT_BOUND_CONTAINER_ENGINE")
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(id) {
		return "", errors.New("CONVEYOR_KIT_BOUND_CONTAINER_ENGINE is not a full container ID")
	}
	return id, nil
}

// backend is one wire protocol. Every method is one statement, one
// transaction, or one read that changes nothing.
type backend interface {
	steps() []string
	execute(ctx context.Context, step, run string, failure bool) error
	rows(ctx context.Context, run string) ([]string, error)
	applied(ctx context.Context, step, run string) (bool, error)
}

// seedFailure is how the injected seed transaction failed: whether its first
// statement ran, and whether the statement that failed is the second one,
// the statement that names badColumn. Only that pair is the exercised
// rollback; any other failure proves nothing about it.
type seedFailure struct {
	first, injected bool
	err             error
}

func (f *seedFailure) Error() string { return f.err.Error() }
func (f *seedFailure) Unwrap() error { return f.err }

func newBackend(t target, container string) (backend, error) {
	switch t.scheme {
	case "postgres":
		return &postgresBackend{container: container}, nil
	default:
		password := os.Getenv(passwordHandle)
		if password == "" {
			return nil, errors.New("the SingleStore password handle is empty")
		}
		config := mysql.NewConfig()
		config.User, config.Passwd, config.Net, config.Addr = "root", password, "tcp", t.addr
		config.Timeout, config.ReadTimeout, config.WriteTimeout = 10*time.Second, 30*time.Second, 30*time.Second
		connector, err := mysql.NewConnector(config)
		if err != nil {
			return nil, err
		}
		return &singleStoreBackend{db: sql.OpenDB(connector)}, nil
	}
}

// --- PostgreSQL: every operation is one docker container exec of psql ---

type postgresBackend struct{ container string }

func (b *postgresBackend) steps() []string { return []string{"schema-table", "seed", "cleanup"} }

// psql runs one script on standard input inside the granted container with
// the delivered Docker environment. It passes no --host, --context or
// --config option.
func (b *postgresBackend) psql(ctx context.Context, script, run string) (string, error) {
	args := []string{"container", "exec", "-i", b.container, "psql", "-X", "-q", "-t", "-A", "-v", "ON_ERROR_STOP=1", "-U", "conveyor", "-d", "conveyor_test"}
	if run != "" {
		args = append(args, "-v", "run="+run)
	}
	command := exec.CommandContext(ctx, "docker", args...)
	command.Stdin = strings.NewReader(script)
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	if err := command.Run(); err != nil {
		// Standard output is kept: it shows which statements ran before the
		// error that stopped the script.
		return strings.TrimSpace(stdout.String()), fmt.Errorf("psql: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}

func (b *postgresBackend) execute(ctx context.Context, step, run string, failure bool) error {
	var script string
	switch step {
	case "schema-table":
		script = "CREATE TABLE IF NOT EXISTS " + tableName + " (run_id text NOT NULL, name text NOT NULL, PRIMARY KEY (run_id, name));\n"
	case "seed":
		if failure {
			// The first insert reports its row; the second insert names a
			// column that does not exist. psql stops at that error before
			// COMMIT and the server discards the open transaction when the
			// session ends. The sqlstate verbosity makes psql print the error
			// code instead of its wording.
			script = "\\set VERBOSITY sqlstate\nBEGIN;\nINSERT INTO " + tableName + " (run_id, name) VALUES (:'run', '" + firstRow + "') RETURNING name;\nINSERT INTO " + tableName + " (run_id, " + badColumn + ") VALUES (:'run', 'second');\nCOMMIT;\n"
		} else {
			script = "BEGIN;\nINSERT INTO " + tableName + " (run_id, name) VALUES (:'run', 'a');\nINSERT INTO " + tableName + " (run_id, name) VALUES (:'run', 'b');\nINSERT INTO " + tableName + " (run_id, name) VALUES (:'run', '" + markerRow + "');\nCOMMIT;\n"
		}
	case "cleanup":
		script = "BEGIN;\nDELETE FROM " + tableName + " WHERE run_id = :'run';\nCOMMIT;\n"
	default:
		return fmt.Errorf("undeclared step %s", step)
	}
	out, err := b.psql(ctx, script, run)
	if failure && step == "seed" && err != nil {
		return &seedFailure{first: slices.Contains(splitRows(out), firstRow), injected: strings.Contains(err.Error(), "ERROR:  "+undefinedColumnCode), err: err}
	}
	return err
}

func (b *postgresBackend) rows(ctx context.Context, run string) ([]string, error) {
	out, err := b.psql(ctx, "SELECT name FROM "+tableName+" WHERE run_id = :'run' ORDER BY name;\n", run)
	if err != nil {
		return nil, err
	}
	return splitRows(out), nil
}

func (b *postgresBackend) applied(ctx context.Context, step, run string) (bool, error) {
	var query string
	var want func(int) bool
	switch step {
	case "schema-table":
		query, want = "SELECT count(*) FROM information_schema.tables WHERE table_schema = current_schema() AND table_name = '"+tableName+"';\n", func(n int) bool { return n == 1 }
	case "seed":
		query, want = "SELECT count(*) FROM "+tableName+" WHERE run_id = :'run' AND name = '"+markerRow+"';\n", func(n int) bool { return n == 1 }
	case "cleanup":
		query, want = "SELECT count(*) FROM "+tableName+" WHERE run_id = :'run';\n", func(n int) bool { return n == 0 }
	default:
		return false, fmt.Errorf("undeclared step %s", step)
	}
	out, err := b.psql(ctx, query, run)
	if err != nil {
		return false, err
	}
	var n int
	if _, err := fmt.Sscanf(out, "%d", &n); err != nil {
		return false, fmt.Errorf("unreadable count %q", out)
	}
	return want(n), nil
}

// --- SingleStore: every operation is one loopback connection ---

type singleStoreBackend struct{ db *sql.DB }

func (b *singleStoreBackend) steps() []string {
	return []string{"schema-database", "schema-table", "seed", "cleanup"}
}

func (b *singleStoreBackend) Close() error { return b.db.Close() }

const singleStoreTable = singleStoreDB + "." + tableName

func (b *singleStoreBackend) execute(ctx context.Context, step, run string, failure bool) error {
	switch step {
	case "schema-database":
		_, err := b.db.ExecContext(ctx, "CREATE DATABASE IF NOT EXISTS "+singleStoreDB)
		return err
	case "schema-table":
		_, err := b.db.ExecContext(ctx, "CREATE ROWSTORE TABLE IF NOT EXISTS "+singleStoreTable+" (run_id VARCHAR(128) NOT NULL, name VARCHAR(128) NOT NULL, PRIMARY KEY (run_id, name))")
		return err
	case "seed":
		tx, err := b.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		statements := [][]any{{"INSERT INTO " + singleStoreTable + " (run_id, name) VALUES (?, ?)", run, "a"}, {"INSERT INTO " + singleStoreTable + " (run_id, name) VALUES (?, ?)", run, "b"}, {"INSERT INTO " + singleStoreTable + " (run_id, name) VALUES (?, ?)", run, markerRow}}
		if failure {
			statements = [][]any{{"INSERT INTO " + singleStoreTable + " (run_id, name) VALUES (?, ?)", run, firstRow}, {"INSERT INTO " + singleStoreTable + " (run_id, " + badColumn + ") VALUES (?, ?)", run, "second"}}
		}
		for i, statement := range statements {
			if _, err := tx.ExecContext(ctx, statement[0].(string), statement[1:]...); err != nil {
				var driverErr *mysql.MySQLError
				injected := failure && i == 1 && errors.As(err, &driverErr) && driverErr.Number == badFieldErrorNumber
				// A failed statement does not end a MySQL-protocol
				// transaction: roll back, and never commit after an error.
				err = errors.Join(err, tx.Rollback())
				if failure {
					return &seedFailure{first: i > 0, injected: injected, err: err}
				}
				return err
			}
		}
		return tx.Commit()
	case "cleanup":
		tx, err := b.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+singleStoreTable+" WHERE run_id = ?", run); err != nil {
			return errors.Join(err, tx.Rollback())
		}
		return tx.Commit()
	}
	return fmt.Errorf("undeclared step %s", step)
}

func (b *singleStoreBackend) rows(ctx context.Context, run string) ([]string, error) {
	result, err := b.db.QueryContext(ctx, "SELECT name FROM "+singleStoreTable+" WHERE run_id = ? ORDER BY name", run)
	if err != nil {
		return nil, err
	}
	defer result.Close()
	var names []string
	for result.Next() {
		var name string
		if err := result.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, result.Err()
}

func (b *singleStoreBackend) applied(ctx context.Context, step, run string) (bool, error) {
	var query string
	var args []any
	var want func(int) bool
	switch step {
	case "schema-database":
		query, args, want = "SELECT COUNT(*) FROM information_schema.SCHEMATA WHERE SCHEMA_NAME = ?", []any{singleStoreDB}, func(n int) bool { return n == 1 }
	case "schema-table":
		query, args, want = "SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?", []any{singleStoreDB, tableName}, func(n int) bool { return n == 1 }
	case "seed":
		query, args, want = "SELECT COUNT(*) FROM "+singleStoreTable+" WHERE run_id = ? AND name = ?", []any{run, markerRow}, func(n int) bool { return n == 1 }
	case "cleanup":
		query, args, want = "SELECT COUNT(*) FROM "+singleStoreTable+" WHERE run_id = ?", []any{run}, func(n int) bool { return n == 0 }
	default:
		return false, fmt.Errorf("undeclared step %s", step)
	}
	var n int
	if err := b.db.QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
		return false, err
	}
	return want(n), nil
}

func splitRows(out string) []string {
	if out == "" {
		return nil
	}
	return strings.Split(out, "\n")
}

// --- container readings (component-verification-runner invariant 40) ---

type reading struct {
	ID      string `json:"Id"`
	Running bool
	Started string
	Ports   map[string][]struct{ HostIp, HostPort string }
}

func readContainer(ctx context.Context, container string, t target) (reading, error) {
	command := exec.CommandContext(ctx, "docker", "container", "inspect", container)
	var stdout bytes.Buffer
	command.Stdout = &stdout
	if err := command.Run(); err != nil {
		return reading{}, fmt.Errorf("container inspect: %w", err)
	}
	var records []struct {
		ID    string `json:"Id"`
		State struct {
			Running   bool
			StartedAt string
		}
		NetworkSettings struct {
			Ports map[string][]struct{ HostIp, HostPort string }
		}
	}
	if err := json.Unmarshal(stdout.Bytes(), &records); err != nil || len(records) != 1 {
		return reading{}, errors.New("container inspect returned no single record")
	}
	r := records[0]
	got := reading{ID: r.ID, Running: r.State.Running, Started: r.State.StartedAt, Ports: r.NetworkSettings.Ports}
	if got.ID != container || !got.Running {
		return reading{}, errors.New("the granted container record is not the running granted container")
	}
	if !publishes(got, t) {
		return reading{}, errors.New("the granted container does not publish the granted loopback port")
	}
	return got, nil
}

func publishes(r reading, t target) bool {
	host, port, _ := net.SplitHostPort(t.addr)
	for key, bindings := range r.Ports {
		if !strings.HasSuffix(key, "/tcp") {
			continue
		}
		for _, b := range bindings {
			if b.HostPort == port && (b.HostIp == host || b.HostIp == "" || b.HostIp == "0.0.0.0" || b.HostIp == "::") {
				return true
			}
		}
	}
	return false
}

// --- the exercise ---

type channel struct {
	URL        string            `json:"url"`
	Nonce      string            `json:"nonce"`
	Operations map[string]string `json:"operations"`
}

func (c channel) signal(body map[string]any) (map[string]any, error) {
	body["captured_at"] = time.Now().UTC().Format(time.RFC3339Nano)
	data, _ := json.Marshal(body)
	request, err := http.NewRequest(http.MethodPost, c.URL, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Conveyor-Kit-Nonce", c.Nonce)
	response, err := (&http.Client{Timeout: 30 * time.Second}).Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	raw, _ := io.ReadAll(response.Body)
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("runner refused %v: %s", body["type"], strings.TrimSpace(string(raw)))
	}
	out := map[string]any{}
	_ = json.Unmarshal(raw, &out)
	return out, nil
}

type exerciseRun struct {
	ctx       context.Context
	channel   channel
	container string
	target    target
	backend   backend
	run       string
	baseline  reading
	failure   bool
}

func exercise(ctx context.Context) error {
	// The first act: the launch marker. Nothing else may precede it.
	if attempt := os.Getenv("CONVEYOR_KIT_ATTEMPT_DIR"); attempt != "" {
		if err := os.WriteFile(filepath.Join(attempt, launchMarker), nil, 0o600); err != nil {
			return err
		}
	}
	container, err := grantedContainer()
	if err != nil {
		return err
	}
	t, err := grantedTarget()
	if err != nil {
		return err
	}
	var c channel
	if err := json.Unmarshal([]byte(os.Getenv("CONVEYOR_KIT_OPERATIONS")), &c); err != nil || c.URL == "" {
		return errors.New("CONVEYOR_KIT_OPERATIONS is missing")
	}
	// The run ID is the name of the attempt directory the runner created.
	run := filepath.Base(os.Getenv("CONVEYOR_KIT_ATTEMPT_DIR"))
	if !runIDPattern.MatchString(run) {
		return errors.New("CONVEYOR_KIT_ATTEMPT_DIR does not name a run")
	}
	var inputs struct {
		Failure string `json:"failure"`
	}
	if raw := os.Getenv("CONVEYOR_KIT_INPUTS"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &inputs); err != nil {
			return errors.New("CONVEYOR_KIT_INPUTS is not a JSON object")
		}
	}
	if inputs.Failure != "" && inputs.Failure != "second_statement" {
		return fmt.Errorf("unknown failure input %q", inputs.Failure)
	}
	be, err := newBackend(t, container)
	if err != nil {
		return err
	}
	if closer, ok := be.(interface{ Close() error }); ok {
		defer closer.Close()
	}
	// The reads that need no dispatch: info and inspect.
	if err := exec.CommandContext(ctx, "docker", "info").Run(); err != nil {
		return fmt.Errorf("docker info: %w", err)
	}
	x := &exerciseRun{ctx: ctx, channel: c, container: container, target: t, backend: be, run: run, failure: inputs.Failure != ""}
	if x.baseline, err = readContainer(ctx, container, t); err != nil {
		return err
	}
	for _, step := range be.steps() {
		if _, declared := c.Operations[step]; !declared {
			return fmt.Errorf("operation %s is not registered", step)
		}
		if step == "cleanup" && x.failure {
			// The failed seed leaves no row to remove; cleanup runs only when
			// the rollback read below found a row of this run.
			continue
		}
		if err := x.operate(step); err != nil {
			if step == "seed" && x.failure {
				return x.afterFailedSeed(err)
			}
			return err
		}
		if step == "seed" {
			if err := x.afterSeed(); err != nil {
				return err
			}
		}
		if step == "cleanup" {
			if err := x.afterCleanup(); err != nil {
				return err
			}
		}
	}
	return nil
}

// operate is one declared operation: a reading, the dispatch request, the one
// statement or transaction, a second reading, and the completion signal.
func (x *exerciseRun) operate(step string) error {
	if err := x.same(); err != nil {
		return err
	}
	receipt, err := x.channel.signal(map[string]any{"type": "operation.dispatching", "step_id": step})
	if err != nil {
		return err
	}
	if authorized, _ := receipt["DispatchAuthorized"].(bool); !authorized {
		return fmt.Errorf("dispatch of %s was not durably authorized", step)
	}
	if err := x.backend.execute(x.ctx, step, x.run, x.failure && step == "seed"); err != nil {
		return fmt.Errorf("%s: %w", step, err)
	}
	if err := x.same(); err != nil {
		return err
	}
	_, err = x.channel.signal(map[string]any{"type": "operation.completed", "step_id": step, "provider_reference": x.container})
	return err
}

// same reads the container again and requires the baseline reading.
func (x *exerciseRun) same() error {
	now, err := readContainer(x.ctx, x.container, x.target)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(now, x.baseline) {
		return errors.New("the granted container changed during the exercise")
	}
	return nil
}

func (x *exerciseRun) observe(key string, rows []string) (string, error) {
	return x.observeValue(key, "read-only select of the rows of this run", map[string]any{"run_id": x.run, "rows": rows})
}

// observeValue records one state observation of this run's table.
func (x *exerciseRun) observeValue(key, method string, fields map[string]any) (string, error) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	value, _ := json.Marshal(fields)
	_, err := x.channel.signal(map[string]any{"type": "evidence", "key": key, "evidence_type": "state_observation", "payload": map[string]any{"target": tableName, "method": method, "captured_at": now, "value": json.RawMessage(value)}})
	return x.run + "-" + key, err
}

func (x *exerciseRun) assert(id, text, expected, actual string, pass bool, supporting string) error {
	outcome := "pass"
	if !pass {
		outcome = "fail"
	}
	_, err := x.channel.signal(map[string]any{"type": "evidence", "key": "assertion-" + id, "evidence_type": "assertion_result", "payload": map[string]any{"assertion_id": id, "text": text, "expected": expected, "actual": actual, "outcome": outcome, "supporting": []map[string]string{{"evidence_id": supporting}}}})
	return err
}

// afterSeed reads the seeded rows before cleanup.
func (x *exerciseRun) afterSeed() error {
	// A fresh reading comes before every query, including a read.
	if err := x.same(); err != nil {
		return err
	}
	rows, err := x.backend.rows(x.ctx, x.run)
	if err != nil {
		return err
	}
	id, err := x.observe("seed-rows", rows)
	if err != nil {
		return err
	}
	seeded := slices.Equal(rows, []string{"a", "b", markerRow})
	if err := x.assert("seed-rows-read", "The seed rows of this run are read back before cleanup.", "a, b and "+markerRow, strings.Join(rows, ", "), seeded, id); err != nil {
		return err
	}
	if err := x.assert("first-row-absent", "No partial seed row of this run exists after the seed.", "no row named "+firstRow, strings.Join(rows, ", "), !slices.Contains(rows, firstRow), id); err != nil {
		return err
	}
	if !seeded {
		return fmt.Errorf("seeded rows differ: %v", rows)
	}
	return nil
}

// afterCleanup confirms that no row of the run remains.
func (x *exerciseRun) afterCleanup() error {
	if err := x.same(); err != nil {
		return err
	}
	rows, err := x.backend.rows(x.ctx, x.run)
	if err != nil {
		return err
	}
	id, err := x.observe("cleanup-rows", rows)
	if err != nil {
		return err
	}
	if err := x.assert("cleanup-removed-run-rows", "Cleanup removed every row of this run.", "no row of this run", fmt.Sprintf("%d rows", len(rows)), len(rows) == 0, id); err != nil {
		return err
	}
	if len(rows) != 0 {
		return fmt.Errorf("cleanup left rows: %v", rows)
	}
	return nil
}

// afterFailedSeed runs after the seed transaction failed. seed is never
// signalled completed. Only the exercised failure counts as a rollback
// proof: the first statement ran and the second one failed on badColumn.
// Any other failure ends the exercise without a read and without an
// assertion. A read that changes nothing then shows whether the first row
// survived, after a fresh reading of the container, because the failed
// operation has had no reading of its own.
func (x *exerciseRun) afterFailedSeed(seedErr error) error {
	var failure *seedFailure
	if !errors.As(seedErr, &failure) || !failure.first || !failure.injected {
		return fmt.Errorf("the seed failed, but not as the second statement of the exercised transaction after its first statement ran: %w", seedErr)
	}
	if _, err := x.observeValue("seed-failure", "the failed seed transaction: which statement ran and which failed", map[string]any{"run_id": x.run, "first_statement": "succeeded", "failed_statement": "second", "names": badColumn}); err != nil {
		return errors.Join(seedErr, err)
	}
	if err := x.same(); err != nil {
		return errors.Join(seedErr, err)
	}
	rows, err := x.backend.rows(x.ctx, x.run)
	if err != nil {
		return errors.Join(seedErr, err)
	}
	id, err := x.observe("first-row-read", rows)
	if err != nil {
		return errors.Join(seedErr, err)
	}
	absent := !slices.Contains(rows, firstRow)
	actual := "no rows of this run"
	if len(rows) > 0 {
		actual = strings.Join(rows, ", ")
	}
	if err := x.assert("first-row-absent", "No partial seed row of this run exists after the failed seed.", "no row named "+firstRow, actual, absent, id); err != nil {
		return errors.Join(seedErr, err)
	}
	if !absent {
		// The rollback failed on this engine: remove only this run's rows.
		if err := x.operate("cleanup"); err != nil {
			return errors.Join(seedErr, err)
		}
	}
	return fmt.Errorf("the seed transaction failed as exercised and was rolled back: %w", seedErr)
}

// --- reconciliation: reads only ---

// reconcile prints whether one step's work is applied for one run. The
// verifier appends the run ID after the declared argv; nothing here infers it.
func reconcile(ctx context.Context, step, run string) error {
	if !runIDPattern.MatchString(run) {
		return errors.New("a run ID argument is required")
	}
	container, err := grantedContainer()
	if err != nil {
		return err
	}
	t, err := grantedTarget()
	if err != nil {
		return err
	}
	be, err := newBackend(t, container)
	if err != nil {
		return err
	}
	if !slices.Contains(be.steps(), step) {
		return fmt.Errorf("step %s is not declared for this engine", step)
	}
	if _, err := readContainer(ctx, container, t); err != nil {
		return err
	}
	applied, err := be.applied(ctx, step, run)
	if err != nil {
		return err
	}
	observation := "not_applied"
	if applied {
		observation = "applied"
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]string{"observation": observation, "provider_reference": container})
}
