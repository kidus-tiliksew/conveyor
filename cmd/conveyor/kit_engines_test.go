package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

// The reference kit under testdata/kit-engines runs against a real PostgreSQL
// or SingleStore service container only when CI names an engine
// (TestKitEngines, through make test-kit-engines-ci).
// TestKitEnginesManifestValidates and the TestKitChild tests run without an
// engine.

const (
	kitEnginesKitID    = "kit-engines"
	kitEnginesUnrelate = "unrelated"
	kitEnginesPassword = "CONVEYOR_KIT_SECRET_SINGLESTORE_ROOT"
)

type kitEngineSpec struct {
	scheme, port string
	steps        []string
}

var kitEngineSpecs = map[string]kitEngineSpec{
	"postgres":    {scheme: "postgres", port: "5432", steps: []string{"schema-table", "seed", "cleanup"}},
	"singlestore": {scheme: "mysql", port: "3306", steps: []string{"schema-database", "schema-table", "seed", "cleanup"}},
}

var kitEnginesContainerID = regexp.MustCompile(`^[0-9a-f]{64}$`)

// kitEnginesConfig is what an explicit engine request needs.
type kitEnginesConfig struct{ engine, container, password string }

// kitEnginesConfigFromEnv returns nil without an error when no engine is
// requested. A requested engine with a malformed container ID, an
// unsupported name or a missing credential is an error, never a skip.
func kitEnginesConfigFromEnv(get func(string) string) (*kitEnginesConfig, error) {
	engine := get("CONVEYOR_KIT_ENGINE")
	if engine == "" {
		return nil, nil
	}
	if _, ok := kitEngineSpecs[engine]; !ok {
		return nil, fmt.Errorf("CONVEYOR_KIT_ENGINE %q must be postgres or singlestore", engine)
	}
	id := get("CONVEYOR_KIT_ENGINES_CONTAINER")
	if !kitEnginesContainerID.MatchString(id) {
		return nil, fmt.Errorf("CONVEYOR_KIT_ENGINES_CONTAINER must be a 64-character lowercase hexadecimal container ID")
	}
	cfg := &kitEnginesConfig{engine: engine, container: id}
	if engine == "singlestore" {
		if cfg.password = get(kitEnginesPassword); cfg.password == "" {
			return nil, fmt.Errorf("%s is required for singlestore", kitEnginesPassword)
		}
	}
	return cfg, nil
}

func copyKitTree(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, path)
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o600)
	})
	if err != nil {
		t.Fatal(err)
	}
}

var kitEnginesPins = []verification.Pin{
	{Kind: "system_design", DocumentID: "component-testing-strategy", Version: 9},
	{Kind: "system_design", DocumentID: "component-verification-runner", Version: 19},
}

// newKitEnginesFixture commits the reference kit into the fixture checkout
// and registers one kit subject per exercise.
func newKitEnginesFixture(t *testing.T) (*kitExecutionFixture, map[string]store.VerificationSubjectContract) {
	t.Helper()
	src, err := filepath.Abs("testdata/kit-engines")
	if err != nil {
		t.Fatal(err)
	}
	f := newKitExecutionFixture(t, verification.Exercise{ID: "unused"})
	root := f.v.root
	copyKitTree(t, src, root)
	for _, args := range [][]string{{"add", "."}, {"commit", "-qm", "engines kit"}} {
		if _, err := localKitGit(t.Context(), root, args...); err != nil {
			t.Fatal(err)
		}
	}
	head, err := localKitGit(t.Context(), root, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	f.order.HeadSHA = strings.TrimSpace(string(head))
	f.v.order.HeadSHA = f.order.HeadSHA
	var pins []core.VerificationPin
	for _, p := range kitEnginesPins {
		pins = append(pins, core.VerificationPin{Kind: p.Kind, DocumentID: p.DocumentID, Version: p.Version})
	}
	for _, snapshot := range []*store.VerificationSnapshot{&f.snapshot, &f.v.snapshot} {
		snapshot.Contexts[0].Revisions[0].SHA = f.order.HeadSHA
		snapshot.Contexts[0].GoverningPins = pins
	}
	receipt, err := validateLocalKits(t.Context(), root, "verify", kitEnginesPins)
	if err != nil || len(receipt.Kits) != 1 || receipt.Kits[0].Eligibility != "eligible" {
		t.Fatalf("kit receipt: %+v %v", receipt, err)
	}
	check, err := verification.FilesystemPathCheck(root)
	if err != nil {
		t.Fatal(err)
	}
	manifestBytes, err := os.ReadFile(filepath.Join(root, ".conveyor/kits/manifest.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := verification.Parse(strings.NewReader(string(manifestBytes)), check)
	if err != nil {
		t.Fatal(err)
	}
	subjects := map[string]store.VerificationSubjectContract{}
	var contracts []store.VerificationSubjectContract
	for _, e := range manifest.Kits[0].Exercises {
		s := store.VerificationSubjectContract{Subject: core.VerificationSubject{Kind: "kit", KitID: kitEnginesKitID, KitVersion: "1", ExerciseID: e.ID, ContentDigest: receipt.Kits[0].Digest}, Contract: e}
		subjects[e.ID] = s
		contracts = append(contracts, s)
	}
	f.snapshot.Selections = []store.VerificationSelection{{Receipt: receipt, Subjects: contracts}}
	f.v.snapshot.Selections = f.snapshot.Selections
	return f, subjects
}

func TestKitEnginesManifestValidates(t *testing.T) {
	f, subjects := newKitEnginesFixture(t)
	_ = f
	for engine, spec := range kitEngineSpecs {
		s, ok := subjects[engine]
		if !ok {
			t.Fatalf("exercise %s is missing", engine)
		}
		e := s.Contract
		var steps []string
		for _, op := range e.Operations {
			steps = append(steps, op.ID)
			if op.TargetBinding != "engine" || op.Reconciliation == nil || len(op.Reconciliation.Argv) != 3 || op.Reconciliation.Argv[1] != "reconcile" || op.Reconciliation.Argv[2] != op.ID {
				t.Fatalf("%s operation %s: %+v", engine, op.ID, op)
			}
		}
		if !slices.Equal(steps, spec.steps) {
			t.Fatalf("%s operations %v, want %v", engine, steps, spec.steps)
		}
		if e.RetryPolicy != "reconciliation_required" || !e.BoundContainer("engine") {
			t.Fatalf("%s retry policy %q, bound container %v", engine, e.RetryPolicy, e.BoundContainer("engine"))
		}
		if got := e.AssertionIDs(); !slices.Equal(got, []string{"seed-rows-read", "first-row-absent", "cleanup-removed-run-rows"}) {
			t.Fatalf("%s assertions %v", engine, got)
		}
		hasCredential := slices.ContainsFunc(e.Prerequisites, func(p verification.Prerequisite) bool { return p.Kind == "credential" })
		if hasCredential != (engine == "singlestore") {
			t.Fatalf("%s credential prerequisite = %v", engine, hasCredential)
		}
	}
}

// --- the child binary against a stand-in docker, without an engine ---

const kitChildID = "c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3"

// kitChildDocker is the stand-in docker of the TestKitChild tests. It answers
// one container's inspect, by call count, and the seed marker query, refuses
// every other call, and logs every answer in order.
const kitChildDocker = `#!%s -I
import json, sys
directory, container = %q, %q
args = sys.argv[1:]
stdin = ""
def reply(status, stdout=""):
    with open(directory + "/replies.jsonl", "a") as log:
        log.write(json.dumps({"argv": args, "stdin": stdin, "status": status, "stdout": stdout}) + "\n")
    sys.stdout.write(stdout)
    sys.exit(status)
with open(directory + "/answers.json") as f:
    answers = json.load(f)
if args == ["container", "inspect", container]:
    try:
        with open(directory + "/inspects") as f:
            count = int(f.read())
    except FileNotFoundError:
        count = 0
    with open(directory + "/inspects", "w") as f:
        f.write(str(count + 1))
    if count < len(answers["inspects"]):
        reply(0, json.dumps([answers["inspects"][count]]))
elif args[:5] == ["container", "exec", "-i", container, "psql"] and args[-2:] == ["-v", "run=run1"]:
    stdin = sys.stdin.read()
    if stdin.startswith("SELECT count(*) FROM kit_engines_rows ") and "marker:seed" in stdin:
        reply(answers["query"], "1\n" if answers["query"] == 0 else "")
reply(125)
`

type kitChildReply struct {
	Argv   []string `json:"argv"`
	Stdin  string   `json:"stdin"`
	Status int      `json:"status"`
	Stdout string   `json:"stdout"`
}

// kitChild is one run of the built child with only the stand-in docker on its
// search path.
type kitChild struct{ binary, dir string }

func newKitChild(t *testing.T, childDir string, query int, inspects ...map[string]any) kitChild {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatalf("python3 is required by the stand-in docker: %v", err)
	}
	c := kitChild{binary: filepath.Join(childDir, "kit-engines-child"), dir: t.TempDir()}
	for name, file := range map[string]struct {
		content []byte
		mode    os.FileMode
	}{
		"docker":       {fmt.Appendf(nil, kitChildDocker, python, c.dir, kitChildID), 0o700},
		"answers.json": {core.JSONPayload(map[string]any{"query": query, "inspects": inspects}), 0o600},
	} {
		if err := os.WriteFile(filepath.Join(c.dir, name), file.content, file.mode); err != nil {
			t.Fatal(err)
		}
	}
	return c
}

func kitChildRecord(startedAt, port string) map[string]any {
	return map[string]any{"Id": kitChildID, "State": map[string]any{"Running": true, "StartedAt": startedAt}, "NetworkSettings": map[string]any{"Ports": map[string]any{"5432/tcp": boundPublish("127.0.0.1", port)}}}
}

// reconcile runs the child's seed reconciliation for run1 and returns its
// standard output and error. The error is nil or a nonzero exit.
func (c kitChild) reconcile(t *testing.T, target string, extra ...string) (string, string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.binary, "reconcile", "seed", "run1")
	cmd.WaitDelay = time.Second
	cmd.Env = append([]string{
		"PATH=" + c.dir, "HOME=" + c.dir, "DOCKER_HOST=unix://" + filepath.Join(c.dir, "d.sock"),
		"CONVEYOR_KIT_BOUND_CONTAINER_ENGINE=" + kitChildID,
		"CONVEYOR_KIT_BINDING_ENGINE=" + target,
	}, extra...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	var exit *exec.ExitError
	if ctx.Err() != nil || (err != nil && !errors.As(err, &exit)) {
		t.Fatalf("the child did not run to its own exit: %v %v\n%s", err, ctx.Err(), stderr.String())
	}
	return stdout.String(), stderr.String(), err
}

func (c kitChild) replies(t *testing.T) []kitChildReply {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(c.dir, "replies.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var out []kitChildReply
	for line := range strings.Lines(string(raw)) {
		var r kitChildReply
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

// TestKitChildReconcile runs the reference kit's own reconciliation. The
// child reads the container again after its query, also when the query failed,
// and a changed reading prints no observation (component-verification-runner
// rule 8).
func TestKitChildReconcile(t *testing.T) {
	childDir := buildKitEnginesChild(t)
	first := kitChildRecord("2026-12-02T09:00:00Z", "54322")
	restarted := kitChildRecord("2026-12-02T10:00:00Z", "54322")
	for _, tc := range []struct {
		name   string
		query  int
		second map[string]any
		want   string
	}{
		{"stable", 0, first, "applied"},
		{"restarted after the query", 0, restarted, ""},
		{"query failed", 3, first, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newKitChild(t, childDir, tc.query, first, tc.second)
			stdout, stderr, err := c.reconcile(t, "postgres://127.0.0.1:54322")
			replies := c.replies(t)
			inspect := []string{"container", "inspect", kitChildID}
			if len(replies) < 1 || !slices.Equal(replies[0].Argv, inspect) || replies[0].Status != 0 {
				t.Errorf("the first reading did not succeed: %+v", replies)
			}
			if len(replies) < 2 || replies[1].Stdin == "" || replies[1].Status != tc.query {
				t.Errorf("the marker query did not run after the first reading: %+v", replies)
			}
			if len(replies) != 3 || !slices.Equal(replies[2].Argv, inspect) || replies[2].Status != 0 {
				t.Errorf("no second reading followed the query: %+v", replies)
			} else if changed := replies[2].Stdout != replies[0].Stdout; changed != (tc.second["State"].(map[string]any)["StartedAt"] != first["State"].(map[string]any)["StartedAt"]) {
				t.Errorf("readings differ=%t", changed)
			}
			if tc.want == "" {
				if err == nil {
					t.Error("the reconciliation exited zero")
				}
				if len(stdout) != 0 {
					t.Errorf("the reconciliation printed %q", stdout)
				}
				return
			}
			var observed struct {
				Observation string `json:"observation"`
				Reference   string `json:"provider_reference"`
			}
			if err != nil {
				t.Fatalf("stable reconciliation: %v\n%s", err, stderr)
			}
			if err := json.Unmarshal([]byte(stdout), &observed); err != nil || observed.Observation != tc.want || observed.Reference != kitChildID {
				t.Fatalf("observation %q (%v), want %s", stdout, err, tc.want)
			}
		})
	}
}

// kitChildListener accepts and at once closes every loopback connection until
// its deadline or its close.
type kitChildListener struct {
	*net.TCPListener
	remotes chan string
}

func newKitChildListener(t *testing.T) kitChildListener {
	t.Helper()
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	l := kitChildListener{TCPListener: listener, remotes: make(chan string, 64)}
	if err := l.SetDeadline(time.Now().Add(15 * time.Second)); err != nil {
		t.Fatal(err)
	}
	go func() {
		defer close(l.remotes)
		for {
			connection, err := l.Accept()
			if err != nil {
				return
			}
			l.remotes <- connection.RemoteAddr().String()
			_ = connection.Close()
		}
	}()
	t.Cleanup(func() { _ = l.Close() })
	return l
}

func (l kitChildListener) port() string { return fmt.Sprint(l.Addr().(*net.TCPAddr).Port) }

// arrivals counts the connections that came before this call. The test's own
// last connection marks the end of the listener's queue, so an earlier
// connection cannot be missed. It then closes the listener and joins its loop.
func (l kitChildListener) arrivals(t *testing.T) int {
	t.Helper()
	last, err := net.DialTimeout("tcp4", l.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer last.Close()
	count := 0
	for remote := range l.remotes {
		if remote != last.LocalAddr().String() {
			count++
			continue
		}
		_ = l.Close()
		for range l.remotes {
			t.Error("a connection arrived after the child exited")
		}
		return count
	}
	t.Fatal("the listener reached its deadline before the last connection")
	return 0
}

// TestKitChildBoundAddress proves that the SingleStore path connects only to
// the bound loopback address. The listener ends each connection before the
// MySQL greeting, so the query fails and no observation is printed.
func TestKitChildBoundAddress(t *testing.T) {
	childDir := buildKitEnginesChild(t)
	bound, decoy := newKitChildListener(t), newKitChildListener(t)
	record := kitChildRecord("2026-12-02T09:00:00Z", bound.port())
	c := newKitChild(t, childDir, 0, record, record)
	stdout, stderr, err := c.reconcile(t, "mysql://127.0.0.1:"+bound.port(), kitEnginesPassword+"=stand-in-password")
	if err == nil || len(stdout) != 0 {
		t.Errorf("a reconciliation without a database answer: err=%v stdout=%q", err, stdout)
	}
	if got := bound.arrivals(t); got == 0 {
		t.Errorf("no connection arrived at the bound address\n%s", stderr)
	}
	if got := decoy.arrivals(t); got != 0 {
		t.Errorf("%d connections arrived at an address that is not bound", got)
	}
}

// --- engine clients used by the test itself, for unrelated rows and reads ---

type kitEngineClient interface {
	insert(t *testing.T, run, name string)
	rows(t *testing.T, run string) []string
	remove(t *testing.T, run string)
}

// pgClient talks to the container through the docker CLI, as the kit does.
type pgClient struct {
	docker, container, endpoint string
	path                        string
}

func (c pgClient) psql(t *testing.T, run, script string) string {
	t.Helper()
	cmd := exec.Command(c.docker, "container", "exec", "-i", c.container, "psql", "-X", "-q", "-t", "-A", "-v", "ON_ERROR_STOP=1", "-U", "conveyor", "-d", "conveyor_test", "-v", "run="+run)
	cmd.Env = []string{"PATH=" + c.path, "HOME=" + t.TempDir()}
	if c.endpoint != "" {
		cmd.Env = append(cmd.Env, "DOCKER_HOST="+c.endpoint)
	} else if v := os.Getenv("DOCKER_HOST"); v != "" {
		cmd.Env = append(cmd.Env, "DOCKER_HOST="+v)
	}
	cmd.Stdin = strings.NewReader(script)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("psql: %v: %s", err, out)
	}
	return strings.TrimSpace(string(out))
}

func (c pgClient) insert(t *testing.T, run, name string) {
	t.Helper()
	c.psql(t, run, "INSERT INTO kit_engines_rows (run_id, name) VALUES (:'run', '"+name+"');\n")
}

func (c pgClient) rows(t *testing.T, run string) []string {
	t.Helper()
	out := c.psql(t, run, "SELECT name FROM kit_engines_rows WHERE run_id = :'run' ORDER BY name;\n")
	if out == "" {
		return nil
	}
	return strings.Split(out, "\n")
}

func (c pgClient) remove(t *testing.T, run string) {
	t.Helper()
	c.psql(t, run, "DELETE FROM kit_engines_rows WHERE run_id = :'run';\n")
}

type ssClient struct{ db *sql.DB }

func newSSClient(t *testing.T, password string) ssClient {
	t.Helper()
	cfg := mysql.NewConfig()
	cfg.User, cfg.Passwd, cfg.Net, cfg.Addr = "root", password, "tcp", "127.0.0.1:3306"
	cfg.Timeout, cfg.ReadTimeout, cfg.WriteTimeout = 10*time.Second, 30*time.Second, 30*time.Second
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		t.Fatal(err)
	}
	db := sql.OpenDB(connector)
	t.Cleanup(func() { _ = db.Close() })
	return ssClient{db: db}
}

func (c ssClient) insert(t *testing.T, run, name string) {
	t.Helper()
	if _, err := c.db.ExecContext(t.Context(), "INSERT INTO conveyor_kit_engines.kit_engines_rows (run_id, name) VALUES (?, ?)", run, name); err != nil {
		t.Fatal(err)
	}
}

func (c ssClient) rows(t *testing.T, run string) []string {
	t.Helper()
	result, err := c.db.QueryContext(t.Context(), "SELECT name FROM conveyor_kit_engines.kit_engines_rows WHERE run_id = ? ORDER BY name", run)
	if err != nil {
		t.Fatal(err)
	}
	defer result.Close()
	var names []string
	for result.Next() {
		var name string
		if err := result.Scan(&name); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	if err := result.Err(); err != nil {
		t.Fatal(err)
	}
	return names
}

func (c ssClient) remove(t *testing.T, run string) {
	t.Helper()
	// Teardown runs as a Cleanup, after Go cancels the test context, so it
	// takes its own bounded context.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := c.db.ExecContext(ctx, "DELETE FROM conveyor_kit_engines.kit_engines_rows WHERE run_id = ?", run); err != nil {
		t.Fatal(err)
	}
}

// --- the host: child binary, docker location, grants ---

type kitEnginesHost struct {
	engine, container, password string
	spec                        kitEngineSpec
	childDir, dockerDir         string
	endpoint                    string // DOCKER_HOST setting; empty means the default socket
	client                      kitEngineClient
}

func (h kitEnginesHost) searchPaths() []string {
	var paths []string
	for _, p := range []string{h.childDir, h.dockerDir, "/usr/bin", "/bin"} {
		if !slices.Contains(paths, p) {
			paths = append(paths, p)
		}
	}
	return paths
}

func buildKitEnginesChild(t *testing.T) string {
	t.Helper()
	goBin, err := exec.LookPath("go")
	if err != nil {
		goBin = filepath.Join(runtime.GOROOT(), "bin", "go")
	}
	dir := t.TempDir()
	cmd := exec.Command(goBin, "build", "-o", filepath.Join(dir, "kit-engines-child"), "./testdata/kit-engines/child")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build kit-engines-child: %v\n%s", err, out)
	}
	return dir
}

// bind gives the subject local kit_permissions for the engine container and
// database target. The live verify claim is the server authority, so no
// server grant exists (DEC-175(2), (3)).
func (h kitEnginesHost) bind(f *kitExecutionFixture, container, port string) {
	target := fmt.Sprintf("%s://127.0.0.1:%s", h.spec.scheme, port)
	actions := []verification.VerificationPermission{{Kind: "container_use", Binding: "engine", Target: "docker-id:" + container}, {Kind: "database", Binding: "engine", Target: target}}
	base := f.v.rpc.client.base
	local := []config.KitPermissionGrant{{Server: base, Workspace: "demo", Repository: "repo", Binding: "engine", Actions: actions}}
	if h.engine == "singlestore" {
		credential := verification.VerificationPermission{Kind: "credential", Binding: "singlestore-root", Target: kitEnginesPassword}
		local = append(local, config.KitPermissionGrant{Server: base, Workspace: "demo", Repository: "repo", Binding: "singlestore-root", Actions: []verification.VerificationPermission{credential}})
	}
	record := config.VerificationToolchain{Server: base, Workspace: "demo", Repository: "repo", SearchPaths: h.searchPaths()}
	if h.endpoint != "" {
		record.Settings = map[string]string{"DOCKER_HOST": h.endpoint}
	}
	f.snapshot.Attempts, f.v.snapshot.Attempts = nil, nil
	f.v.config = &config.Config{KitPermissions: local, VerificationToolchains: []config.VerificationToolchain{record}}
	f.v.configPath = "/operator/conveyor.yaml"
}

type kitEnginesRun struct {
	f       *kitExecutionFixture
	subject store.VerificationSubjectContract
	err     error
	runID   string
}

// run is one verification attempt of the engine's exercise through the real
// runner. failure sets the declared failure input.
func (h kitEnginesHost) run(t *testing.T, container, port string, failure bool) kitEnginesRun {
	t.Helper()
	f, subjects := newKitEnginesFixture(t)
	f.uniqueRuns = true
	subject := subjects[h.engine]
	h.bind(f, container, port)
	if failure {
		f.v.inputs = map[string]map[string]json.RawMessage{core.VerificationOperationSubject(subject.Subject): {"failure": json.RawMessage(`"second_statement"`)}}
	}
	root := t.TempDir()
	err := f.v.run(t.Context(), subject, root)
	return kitEnginesRun{f: f, subject: subject, err: err, runID: "run-1"}
}

type kitEnginesEvent struct{ action, step, reference string }

// kitEnginesCorrelate names each signal by the step its registration
// declared. A signal must match a registration on both its run ID and its
// operation ID.
func kitEnginesCorrelate(prepared []store.VerificationOperation, signals []workorder.VerificationOperationRequest) ([]kitEnginesEvent, error) {
	var out []kitEnginesEvent
	for _, s := range signals {
		i := slices.IndexFunc(prepared, func(op store.VerificationOperation) bool { return op.ID == s.OperationID && op.RunID == s.RunID })
		if i < 0 {
			return nil, fmt.Errorf("signal %+v matches no registration of that run and operation", s)
		}
		out = append(out, kitEnginesEvent{action: s.Action, step: prepared[i].StepID, reference: s.ProviderReference})
	}
	return out, nil
}

// kitEnginesRegistration finds the operation registered for a step of a run.
func kitEnginesRegistration(prepared []store.VerificationOperation, runID, step string) (string, bool) {
	i := slices.IndexFunc(prepared, func(op store.VerificationOperation) bool { return op.RunID == runID && op.StepID == step })
	if i < 0 {
		return "", false
	}
	return prepared[i].ID, true
}

// events lists the dispatch and completion signals in arrival order, each
// named by the step its operation registered.
func (r kitEnginesRun) events(t *testing.T) []kitEnginesEvent {
	t.Helper()
	r.f.mu.Lock()
	defer r.f.mu.Unlock()
	out, err := kitEnginesCorrelate(r.f.prepared, r.f.signals)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func (r kitEnginesRun) operationID(t *testing.T, step string) string {
	t.Helper()
	r.f.mu.Lock()
	defer r.f.mu.Unlock()
	id, ok := kitEnginesRegistration(r.f.prepared, r.runID, step)
	if !ok {
		t.Fatalf("no operation registered for step %s of run %s", step, r.runID)
	}
	return id
}

func (r kitEnginesRun) evidencePayload(t *testing.T, key string, into any) {
	t.Helper()
	id := r.runID + "-" + key
	for _, record := range r.f.snapshot.Evidence {
		if record.Envelope.ID == id {
			if err := json.Unmarshal(record.Envelope.Payload, into); err != nil {
				t.Fatalf("evidence %s: %v", id, err)
			}
			return
		}
	}
	t.Fatalf("evidence %s was not submitted", id)
}

// reconcile runs the kit's reconciliation entrypoint for one step and run,
// as the independent verifier does: the declared argv with the run ID
// appended. ok is false when it printed no observation.
func (h kitEnginesHost) reconcile(t *testing.T, step string, args []string, dockerHost string) (string, bool) {
	t.Helper()
	cmd := exec.Command(filepath.Join(h.childDir, "kit-engines-child"), append([]string{"reconcile", step}, args...)...)
	cmd.Env = []string{
		"PATH=" + strings.Join(h.searchPaths(), ":"), "HOME=" + t.TempDir(),
		"CONVEYOR_KIT_BOUND_CONTAINER_ENGINE=" + h.container,
		"CONVEYOR_KIT_BINDING_ENGINE=" + fmt.Sprintf("%s://127.0.0.1:%s", h.spec.scheme, h.spec.port),
	}
	if dockerHost == "" {
		dockerHost = h.endpoint
	}
	if dockerHost == "" {
		dockerHost = os.Getenv("DOCKER_HOST")
	}
	if dockerHost != "" {
		cmd.Env = append(cmd.Env, "DOCKER_HOST="+dockerHost)
	}
	if h.password != "" {
		cmd.Env = append(cmd.Env, kitEnginesPassword+"="+h.password)
	}
	out, err := cmd.Output()
	if err != nil || strings.TrimSpace(string(out)) == "" {
		return "", false
	}
	var observed struct {
		Observation string `json:"observation"`
	}
	if err := json.Unmarshal(out, &observed); err != nil || observed.Observation == "" {
		t.Fatalf("reconciliation printed %q", out)
	}
	return observed.Observation, true
}

// record relays an observation the way the verifier does, and only when
// the entrypoint printed one.
func recordEngineReconciliation(t *testing.T, r kitEnginesRun, step, observation string, ok bool) {
	t.Helper()
	if !ok {
		return
	}
	var receipt struct{}
	req := workorder.VerificationReconcileRequest{ContextID: "context", OperationID: r.operationID(t, step), Outcome: observation, Source: "kit-engines-child reconcile", CapturedAt: time.Now().UTC()}
	if err := r.f.v.rpc.call(t.Context(), "reconcile_verification_operation", req, &receipt); err != nil {
		t.Fatal(err)
	}
}

func (r kitEnginesRun) requireNoDockerWork(t *testing.T, h kitEnginesHost) {
	t.Helper()
	r.f.mu.Lock()
	defer r.f.mu.Unlock()
	if r.f.starts != 0 || len(r.f.operations) != 0 || r.f.uploads != 0 || r.f.outcome != "" {
		t.Fatalf("refusal consumed work: starts=%d operations=%v uploads=%d outcome=%q", r.f.starts, r.f.operations, r.f.uploads, r.f.outcome)
	}
}

// kitEnginesScenarios runs every approved scenario that needs an engine.
func kitEnginesScenarios(t *testing.T, h kitEnginesHost) {
	secrets := []string{}
	if h.password != "" {
		secrets = append(secrets, h.password)
	}
	t.Cleanup(func() { h.client.remove(t, kitEnginesUnrelate) })

	fullRun := func(t *testing.T) kitEnginesRun {
		r := h.run(t, h.container, h.spec.port, false)
		if r.err != nil || r.f.starts != 1 || r.f.outcome != "succeeded" {
			t.Fatalf("full run: err=%v starts=%d outcome=%q\n%s", r.err, r.f.starts, r.f.outcome, r.f.output.String())
		}
		return r
	}

	t.Run("full-run", func(t *testing.T) {
		for round := range 2 {
			if round == 1 {
				h.client.insert(t, kitEnginesUnrelate, "keep")
			}
			r := fullRun(t)
			var want []kitEnginesEvent
			for _, step := range h.spec.steps {
				want = append(want, kitEnginesEvent{"dispatching", step, ""}, kitEnginesEvent{"completed", step, h.container})
			}
			if got := r.events(t); !slices.Equal(got, want) {
				t.Fatalf("round %d events\n got  %+v\n want %+v", round, got, want)
			}
			var seeded, cleaned struct {
				Value struct {
					RunID string   `json:"run_id"`
					Rows  []string `json:"rows"`
				} `json:"value"`
			}
			r.evidencePayload(t, "seed-rows", &seeded)
			r.evidencePayload(t, "cleanup-rows", &cleaned)
			if !slices.Equal(seeded.Value.Rows, []string{"a", "b", "marker:seed"}) || seeded.Value.RunID != r.runID || len(cleaned.Value.Rows) != 0 {
				t.Fatalf("round %d read-backs: seed %+v cleanup %+v", round, seeded, cleaned)
			}
			if rows := h.client.rows(t, r.runID); len(rows) != 0 {
				t.Fatalf("round %d left rows of the run: %v", round, rows)
			}
			if round == 1 {
				if rows := h.client.rows(t, kitEnginesUnrelate); !slices.Equal(rows, []string{"keep"}) {
					t.Fatalf("unrelated rows changed: %v", rows)
				}
			}
			// Independent reconciliation reads schema and cleanup as applied.
			for _, step := range h.spec.steps {
				if step == "seed" {
					continue
				}
				if observation, ok := h.reconcile(t, step, []string{r.runID}, ""); !ok || observation != "applied" {
					t.Fatalf("round %d reconcile %s = %q %v, want applied", round, step, observation, ok)
				}
			}
			if rows := h.client.rows(t, kitEnginesUnrelate); round == 1 && !slices.Equal(rows, []string{"keep"}) {
				t.Fatalf("reconciliation changed unrelated rows: %v", rows)
			}
			assertNoCredentials(t, secrets, r.f.started, r.f.snapshot.Evidence, r.f.output.String())
		}
	})

	t.Run("failed-seed-rolls-back", func(t *testing.T) {
		// The schema exists after any full run; keep an unrelated row beside it.
		fullRun(t)
		h.client.remove(t, kitEnginesUnrelate)
		h.client.insert(t, kitEnginesUnrelate, "keep")
		r := h.run(t, h.container, h.spec.port, true)
		// The runner blocks an attempt whose declared operation has no
		// acknowledged completion (seed here, and cleanup never dispatched),
		// so the attempt is not a success and the seed awaits reconciliation.
		if r.err == nil || r.f.outcome != "blocked" || !strings.Contains(r.err.Error(), "reconcile before retry") {
			t.Fatalf("failed seed: err=%v outcome=%q\n%s", r.err, r.f.outcome, r.f.output.String())
		}
		for _, e := range r.events(t) {
			if e.step == "seed" && e.action == "completed" {
				t.Fatal("the failed seed signalled completion")
			}
		}
		seedID := r.operationID(t, "seed")
		if !slices.Contains(r.f.unknown, seedID) || len(r.f.reconciled) != 0 {
			t.Fatalf("seed must stay unresolved before reconciliation: unknown=%v reconciled=%v", r.f.unknown, r.f.reconciled)
		}
		if rows := h.client.rows(t, r.runID); len(rows) != 0 {
			t.Fatalf("the first statement survived the rollback: %v", rows)
		}
		var assertion struct {
			Outcome string `json:"outcome"`
		}
		r.evidencePayload(t, "assertion-first-row-absent", &assertion)
		if assertion.Outcome != "pass" {
			t.Fatalf("first-row-absent assertion = %q, want pass", assertion.Outcome)
		}
		var read struct {
			Value struct {
				Rows []string `json:"rows"`
			} `json:"value"`
		}
		r.evidencePayload(t, "first-row-read", &read)
		if len(read.Value.Rows) != 0 {
			t.Fatalf("read-back saw rows: %v", read.Value.Rows)
		}
		// No run ID, or an unreachable endpoint, prints no outcome, so the
		// verifier records none and the seed stays unresolved.
		for name, call := range map[string]func() (string, bool){
			"missing run ID": func() (string, bool) { return h.reconcile(t, "seed", nil, "") },
			"unreachable endpoint": func() (string, bool) {
				return h.reconcile(t, "seed", []string{r.runID}, "unix:///nonexistent-kit-engines/d.sock")
			},
		} {
			observation, ok := call()
			if ok {
				t.Fatalf("%s: reconciliation printed %q", name, observation)
			}
			recordEngineReconciliation(t, r, "seed", observation, ok)
			if len(r.f.reconciled) != 0 || !slices.Contains(r.f.unknown, seedID) {
				t.Fatalf("%s: an outcome was recorded: %v", name, r.f.reconciled)
			}
		}
		observation, ok := h.reconcile(t, "seed", []string{r.runID}, "")
		if !ok || observation != "not_applied" {
			t.Fatalf("seed reconciliation = %q %v, want not_applied", observation, ok)
		}
		recordEngineReconciliation(t, r, "seed", observation, ok)
		if r.f.reconciled[seedID] != "not_applied" || r.f.outcome != "blocked" {
			t.Fatalf("reconciled=%v outcome=%q", r.f.reconciled, r.f.outcome)
		}
		if rows := h.client.rows(t, kitEnginesUnrelate); !slices.Equal(rows, []string{"keep"}) {
			t.Fatalf("unrelated rows changed: %v", rows)
		}
		assertNoCredentials(t, secrets, r.f.started, r.f.snapshot.Evidence, r.f.output.String())
	})

	kitEnginesRefusals(t, h)
}

// kitEnginesRefusals requests a verification with an unknown container ID
// and with a port the container does not publish. Each refusal must happen
// before anything starts: no attempt and no operation.
func kitEnginesRefusals(t *testing.T, h kitEnginesHost) {
	refused := map[string]struct{ container, port, want string }{
		"unknown container ID": {strings.Repeat("0", 63) + "1", h.spec.port, "no container has that ID"},
		"unpublished port":     {h.container, fmt.Sprint(mustAtoi(t, h.spec.port) + 1), "the port map does not publish the granted port"},
	}
	for name, tc := range refused {
		t.Run(name, func(t *testing.T) {
			r := h.run(t, tc.container, tc.port, false)
			if r.err == nil || !strings.Contains(r.err.Error(), "bound container check refused") || !strings.Contains(r.err.Error(), tc.want) || !strings.Contains(r.err.Error(), "no attempt was started") {
				t.Fatalf("refusal: %v", r.err)
			}
			r.requireNoDockerWork(t, h)
		})
	}
}

func mustAtoi(t *testing.T, s string) int {
	t.Helper()
	var n int
	if _, err := fmt.Sscanf(s, "%d", &n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestKitEngines runs the reference kit against the real service container
// CI named. Without CONVEYOR_KIT_ENGINE it skips. With it, an invalid
// request fails.
//
// The SingleStore credential path (grant, injection into the child and
// absence from evidence and output) runs only here, against a real
// SingleStore container.
func TestKitEngines(t *testing.T) {
	cfg, err := kitEnginesConfigFromEnv(os.Getenv)
	if err != nil {
		t.Fatalf("engine request is invalid: %v", err)
	}
	if cfg == nil {
		t.Skip("set CONVEYOR_KIT_ENGINE=postgres|singlestore (CI runs make test-kit-engines-ci)")
	}
	docker, err := exec.LookPath("docker")
	if err != nil {
		t.Fatalf("docker is required for an explicit engine request: %v", err)
	}
	h := kitEnginesHost{engine: cfg.engine, container: cfg.container, password: cfg.password, spec: kitEngineSpecs[cfg.engine], childDir: buildKitEnginesChild(t), dockerDir: filepath.Dir(docker)}
	if cfg.engine == "postgres" {
		h.client = pgClient{docker: docker, container: cfg.container, path: strings.Join(h.searchPaths(), ":")}
	} else {
		h.client = newSSClient(t, cfg.password)
	}
	kitEnginesScenarios(t, h)
}
