package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

// Test cases cite tests/cases/engine-kit-integration.cases.json (EKI-n).
//
// The reference kit under testdata/kit-engines runs against a real PostgreSQL
// or SingleStore service container only when CI names an engine
// (TestKitEngines, through make test-kit-engines-ci). Every other test here
// runs anywhere: it validates the manifest, checks the Make gate against
// stand-in docker and go executables, and drives the same scenarios against
// a stand-in docker that never contacts a daemon. The stand-in interprets
// only the few statements the kit sends, so it proves the protocol (dispatch,
// completion, evidence, reconciliation), not engine semantics.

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

// case: EKI-010
func TestKitEnginesConfigRefusesInsteadOfSkipping(t *testing.T) {
	good := strings.Repeat("ab", 32)
	cases := []struct {
		name string
		env  map[string]string
		skip bool
		want string
	}{
		{"not requested", map[string]string{}, true, ""},
		{"valid postgres", map[string]string{"CONVEYOR_KIT_ENGINE": "postgres", "CONVEYOR_KIT_ENGINES_CONTAINER": good}, false, ""},
		{"valid singlestore", map[string]string{"CONVEYOR_KIT_ENGINE": "singlestore", "CONVEYOR_KIT_ENGINES_CONTAINER": good, kitEnginesPassword: "x"}, false, ""},
		{"short id", map[string]string{"CONVEYOR_KIT_ENGINE": "postgres", "CONVEYOR_KIT_ENGINES_CONTAINER": good[:63]}, false, "64-character"},
		{"long id", map[string]string{"CONVEYOR_KIT_ENGINE": "postgres", "CONVEYOR_KIT_ENGINES_CONTAINER": good + "a"}, false, "64-character"},
		{"non-hex id", map[string]string{"CONVEYOR_KIT_ENGINE": "postgres", "CONVEYOR_KIT_ENGINES_CONTAINER": good[:63] + "g"}, false, "64-character"},
		{"empty id", map[string]string{"CONVEYOR_KIT_ENGINE": "postgres"}, false, "64-character"},
		{"missing credential", map[string]string{"CONVEYOR_KIT_ENGINE": "singlestore", "CONVEYOR_KIT_ENGINES_CONTAINER": good}, false, kitEnginesPassword},
		{"unsupported engine", map[string]string{"CONVEYOR_KIT_ENGINE": "mysql", "CONVEYOR_KIT_ENGINES_CONTAINER": good}, false, "postgres or singlestore"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := kitEnginesConfigFromEnv(func(k string) string { return tc.env[k] })
			switch {
			case tc.skip && (cfg != nil || err != nil):
				t.Fatalf("unrequested engine did not skip: %+v %v", cfg, err)
			case tc.want == "" && !tc.skip && (err != nil || cfg == nil):
				t.Fatalf("valid request refused: %+v %v", cfg, err)
			case tc.want != "" && (err == nil || cfg != nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("invalid request accepted or unexplained: %+v %v", cfg, err)
			}
		})
	}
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

// case: EKI-007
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

// --- stand-in docker (PostgreSQL protocol only) ---

const kitEnginesFakeDockerPy = `"""Stand-in docker for kit-engines tests. It never contacts a daemon.

State lives beside the unix socket named by DOCKER_HOST: config.json names
the one container and how the stand-in misbehaves, rows.json holds the
table, calls.jsonl logs each call. Only info, container inspect <id> and
container exec -i <id> psql are answered. psql input is interpreted by
pattern, enough for the kit's statements.

A script naming missing_column is the injected seed failure. It prints the
row its first insert returned and fails with the SQLSTATE that seed_mode
selects, and it changes nothing, as a rolled back transaction would.

config.json may arm one restart: arm = {after_exec, skip, change}. When the
psql script of a kit child contains after_exec, the stand-in logs an armed
event. If change is true, the first inspect after skip further inspects
reports the start time in restarted, as a restarted container would.
"""
import json
import os
import re
import sys

host = os.environ.get("DOCKER_HOST", "")
state = os.path.dirname(host[len("unix://"):]) if host.startswith("unix://") else ""
args = sys.argv[1:]
if not state:
    print("stand-in docker has no DOCKER_HOST socket", file=sys.stderr)
    sys.exit(125)
child = "CONVEYOR_KIT_ATTEMPT_DIR" in os.environ


def log(entry):
    with open(os.path.join(state, "calls.jsonl"), "a") as out:
        out.write(json.dumps(entry) + "\n")


log({"argv": args, "child": child})
cfg = json.load(open(os.path.join(state, "config.json")))
armed_path = os.path.join(state, "armed.json")
rows_path = os.path.join(state, "rows.json")
data = json.load(open(rows_path)) if os.path.exists(rows_path) else {"table": False, "rows": []}

if args == ["info"]:
    print("stand-in docker")
    sys.exit(0)

if len(args) == 3 and args[:2] == ["container", "inspect"]:
    if args[2] != cfg["id"]:
        print("[]")
        print("Error: No such container: " + args[2], file=sys.stderr)
        sys.exit(1)
    started = cfg["started"]
    if os.path.exists(armed_path):
        armed = json.load(open(armed_path))
        if armed["change"]:
            if armed["left"] > 0:
                armed["left"] -= 1
                with open(armed_path, "w") as out:
                    json.dump(armed, out)
            else:
                started = cfg["restarted"]
    print(json.dumps([{"Id": cfg["id"], "State": {"Running": cfg["running"], "StartedAt": started}, "NetworkSettings": {"Ports": cfg["ports"]}}]))
    sys.exit(0)

if len(args) >= 5 and args[:3] == ["container", "exec", "-i"] and args[4] == "psql":
    if args[3] != cfg["id"]:
        print("Error: No such container: " + args[3], file=sys.stderr)
        sys.exit(1)
    rest = args[5:]
    run = ""
    for i, a in enumerate(rest):
        if a == "-v" and i + 1 < len(rest) and rest[i + 1].startswith("run="):
            run = rest[i + 1][4:]
    script = sys.stdin.read()
    arm = cfg.get("arm")
    if arm and child and arm["after_exec"] in script and not os.path.exists(armed_path):
        with open(armed_path, "w") as out:
            json.dump({"left": arm["skip"], "change": arm["change"]}, out)
        log({"event": "armed", "after_exec": arm["after_exec"]})
    if "missing_column" in script:
        mode = cfg.get("seed_mode", "")
        if mode == "begin_fails":
            print("ERROR:  57P03", file=sys.stderr)
        elif mode == "first_fails":
            print("ERROR:  42703", file=sys.stderr)
        elif mode == "second_other":
            print("first")
            print("ERROR:  40001 while handling missing_column", file=sys.stderr)
        else:
            print("first")
            print("ERROR:  42703", file=sys.stderr)
        sys.exit(3)
    mine = sorted(n for r, n in data["rows"] if r == run)
    if "CREATE TABLE" in script:
        data["table"] = True
    for name in re.findall(r"VALUES \(:'run', '([^']*)'\)", script):
        if [run, name] in data["rows"]:
            print("ERROR:  duplicate key value violates unique constraint", file=sys.stderr)
            sys.exit(3)
        data["rows"].append([run, name])
    if "DELETE FROM" in script:
        data["rows"] = [r for r in data["rows"] if r[0] != run]
    with open(rows_path, "w") as out:
        json.dump(data, out)
    if "information_schema.tables" in script:
        print(1 if data["table"] else 0)
    elif "SELECT count(*)" in script:
        if "AND name = 'marker:seed'" in script:
            print(sum(1 for n in mine if n == "marker:seed"))
        else:
            print(len(mine))
    elif "SELECT name" in script:
        print("\n".join(mine))
    sys.exit(0)

print("stand-in docker refuses: " + " ".join(args), file=sys.stderr)
sys.exit(125)
`

func kitEnginesShellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// writeKitEnginesFakeDocker installs the stand-in docker in dir and returns
// its path. The executable is a shell wrapper that names the interpreter by
// its resolved path, so the stand-in never depends on the search path of
// whoever runs it: the kit child runs it with a replaced PATH.
func writeKitEnginesFakeDocker(t *testing.T, dir, python string) string {
	t.Helper()
	script := filepath.Join(dir, "docker.py")
	if err := os.WriteFile(script, []byte(kitEnginesFakeDockerPy), 0o600); err != nil {
		t.Fatal(err)
	}
	wrapper := filepath.Join(dir, "docker")
	body := "#!/bin/sh\nexec " + kitEnginesShellQuote(python) + " " + kitEnginesShellQuote(script) + " \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	return wrapper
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
	stateDir                    string // stand-in state; empty for a real engine
	baseConfig                  map[string]any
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

// grant gives the subject the server grant and local kit_permissions for the
// engine container and database target.
func (h kitEnginesHost) grant(f *kitExecutionFixture, subject store.VerificationSubjectContract, container, port string) {
	target := fmt.Sprintf("%s://127.0.0.1:%s", h.spec.scheme, port)
	actions := []verification.VerificationPermission{{Kind: "container_use", Binding: "engine", Target: "docker-id:" + container}, {Kind: "database", Binding: "engine", Target: target}}
	base := f.v.rpc.client.base
	local := []config.KitPermissionGrant{{Server: base, Workspace: "demo", Repository: "repo", Binding: "engine", Actions: actions}}
	granted := slices.Clone(actions)
	if h.engine == "singlestore" {
		credential := verification.VerificationPermission{Kind: "credential", Binding: "singlestore-root", Target: kitEnginesPassword}
		local = append(local, config.KitPermissionGrant{Server: base, Workspace: "demo", Repository: "repo", Binding: "singlestore-root", Actions: []verification.VerificationPermission{credential}})
		granted = append(granted, credential)
	}
	record := config.VerificationToolchain{Server: base, Workspace: "demo", Repository: "repo", SearchPaths: h.searchPaths()}
	if h.endpoint != "" {
		record.Settings = map[string]string{"DOCKER_HOST": h.endpoint}
	}
	f.snapshot.Attempts, f.v.snapshot.Attempts = nil, nil
	f.snapshot.PermissionGrants = []store.VerificationPermissionGrant{{ID: "grant", Subject: subject.Subject, Actions: granted}}
	f.v.snapshot.PermissionGrants = f.snapshot.PermissionGrants
	f.v.config = &config.Config{KitPermissions: local, VerificationToolchains: []config.VerificationToolchain{record}}
	f.v.configPath = "/operator/conveyor.yaml"
}

type kitEnginesRun struct {
	f       *kitExecutionFixture
	subject store.VerificationSubjectContract
	err     error
	runID   string
	root    string // the attempt storage root the runner was given
}

// run is one verification attempt of the engine's exercise through the real
// runner. failure sets the declared failure input.
func (h kitEnginesHost) run(t *testing.T, container, port string, failure bool) kitEnginesRun {
	t.Helper()
	f, subjects := newKitEnginesFixture(t)
	f.uniqueRuns = true
	subject := subjects[h.engine]
	h.grant(f, subject, container, port)
	if failure {
		f.v.inputs = map[string]map[string]json.RawMessage{core.VerificationOperationSubject(subject.Subject): {"failure": json.RawMessage(`"second_statement"`)}}
	}
	root := t.TempDir()
	err := f.v.run(t.Context(), subject, root)
	return kitEnginesRun{f: f, subject: subject, err: err, runID: "run-1", root: root}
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

// kitEnginesLaunchMarker is the file the kit child writes into its attempt
// directory as its first act.
const kitEnginesLaunchMarker = "child-started"

func (r kitEnginesRun) markerPath() string {
	return filepath.Join(r.root, r.runID, kitEnginesLaunchMarker)
}

// requireLaunched is the positive witness that the runner started the actual
// child, so an absent marker elsewhere means something.
func (r kitEnginesRun) requireLaunched(t *testing.T) {
	t.Helper()
	if _, err := os.Stat(r.markerPath()); err != nil {
		t.Fatalf("the child left no first-act marker: %v", err)
	}
}

// requireNotLaunched requires that no attempt storage and no child marker
// exist: a child the runner started would have created both.
func (r kitEnginesRun) requireNotLaunched(t *testing.T) {
	t.Helper()
	entries, err := os.ReadDir(r.root)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("a refused request created attempt storage: %v", entries)
	}
	if _, err := os.Stat(r.markerPath()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a refused request left a child marker: %v", err)
	}
}

func (r kitEnginesRun) hasEvidence(key string) bool {
	id := r.runID + "-" + key
	return slices.ContainsFunc(r.f.snapshot.Evidence, func(record store.VerificationEvidenceRecord) bool { return record.Envelope.ID == id })
}

func (r kitEnginesRun) requireSeedNotCompleted(t *testing.T) {
	t.Helper()
	for _, e := range r.events(t) {
		if e.step == "seed" && e.action == "completed" {
			t.Fatal("the failed seed signalled completion")
		}
	}
}

// requireSeedFailureEvidence requires the child's record that the first seed
// statement succeeded and the second one failed.
func requireSeedFailureEvidence(t *testing.T, r kitEnginesRun) {
	t.Helper()
	var failure struct {
		Value struct {
			First  string `json:"first_statement"`
			Failed string `json:"failed_statement"`
		} `json:"value"`
	}
	r.evidencePayload(t, "seed-failure", &failure)
	if failure.Value.First != "succeeded" || failure.Value.Failed != "second" {
		t.Fatalf("seed failure evidence %+v", failure.Value)
	}
}

// requireIntendedRollback is the whole rollback proof: the first insert
// succeeded, the second failed on the missing column, the seed never
// completed, and the guarded read found the first row absent.
func requireIntendedRollback(t *testing.T, r kitEnginesRun) {
	t.Helper()
	if r.err == nil || r.f.outcome != "blocked" {
		t.Fatalf("intended rollback: err=%v outcome=%q\n%s", r.err, r.f.outcome, r.f.output.String())
	}
	r.requireSeedNotCompleted(t)
	requireSeedFailureEvidence(t, r)
	var assertion struct {
		Outcome string `json:"outcome"`
	}
	r.evidencePayload(t, "assertion-first-row-absent", &assertion)
	var read struct {
		Value struct {
			Rows []string `json:"rows"`
		} `json:"value"`
	}
	r.evidencePayload(t, "first-row-read", &read)
	if assertion.Outcome != "pass" || len(read.Value.Rows) != 0 {
		t.Fatalf("first-row-absent = %q, rows read %v", assertion.Outcome, read.Value.Rows)
	}
}

// requireNoRollbackProof requires that a seed that failed some other way
// produced none of the rollback proof, whatever the table now holds.
func requireNoRollbackProof(t *testing.T, r kitEnginesRun) {
	t.Helper()
	if r.err == nil || r.f.outcome == "succeeded" {
		t.Fatalf("a wrong seed failure left the attempt successful: err=%v outcome=%q", r.err, r.f.outcome)
	}
	r.requireSeedNotCompleted(t)
	for _, key := range []string{"seed-failure", "first-row-read", "assertion-first-row-absent"} {
		if r.hasEvidence(key) {
			t.Fatalf("a wrong seed failure produced rollback evidence %q", key)
		}
	}
}

func assertNoStandInChildCalls(t *testing.T, h kitEnginesHost) {
	t.Helper()
	for _, call := range h.standInCalls(t) {
		if child, _ := call["child"].(bool); child {
			t.Fatalf("a refused request ran the kit: %v", call)
		}
		if kitEnginesIsExec(call) {
			t.Fatalf("a refused request reached the engine: %v", call)
		}
	}
}

// configure clears the stand-in's call log, rows and armed restart, then
// writes its configuration: the base configuration with edit applied.
func (h kitEnginesHost) configure(t *testing.T, edit func(cfg map[string]any)) {
	t.Helper()
	for _, name := range []string{"calls.jsonl", "armed.json", "rows.json"} {
		if err := os.Remove(filepath.Join(h.stateDir, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
	}
	cfg := map[string]any{}
	for k, v := range h.baseConfig {
		cfg[k] = v
	}
	if edit != nil {
		edit(cfg)
	}
	if err := os.WriteFile(filepath.Join(h.stateDir, "config.json"), core.JSONPayload(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (h kitEnginesHost) standInCalls(t *testing.T) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(h.stateDir, "calls.jsonl"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var calls []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		var call map[string]any
		if err := json.Unmarshal([]byte(line), &call); err != nil {
			t.Fatalf("stand-in call log line %q: %v", line, err)
		}
		calls = append(calls, call)
	}
	return calls
}

func kitEnginesIsExec(call map[string]any) bool {
	argv, _ := call["argv"].([]any)
	return len(argv) > 1 && argv[1] == "exec"
}

// execCount counts the database commands sent through the stand-in, by the
// kit child only when childOnly is set.
func (h kitEnginesHost) execCount(t *testing.T, childOnly bool) int {
	t.Helper()
	n := 0
	for _, call := range h.standInCalls(t) {
		if child, _ := call["child"].(bool); kitEnginesIsExec(call) && (child || !childOnly) {
			n++
		}
	}
	return n
}

// execsAfterArming reports whether the armed restart point was reached and
// how many database commands were sent after it.
func (h kitEnginesHost) execsAfterArming(t *testing.T) (armed bool, after int) {
	t.Helper()
	for _, call := range h.standInCalls(t) {
		if call["event"] == "armed" {
			armed = true
			continue
		}
		if armed && kitEnginesIsExec(call) {
			after++
		}
	}
	return armed, after
}

// kitEnginesScenarios runs every approved scenario that needs an engine,
// against the host's real or stand-in engine.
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
		r.requireLaunched(t)
		return r
	}

	// case: EKI-001
	// case: EKI-004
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
			// EKI-004: a record proves only its own operation of its own run.
			assertEngineProofIsPerOperation(t, r)
			assertNoCredentials(t, secrets, r.f.started, r.f.snapshot.Evidence, r.f.output.String())
		}
	})

	// case: EKI-002
	// case: EKI-003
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
		r.requireLaunched(t)
		requireSeedFailureEvidence(t, r)
		var read struct {
			Value struct {
				Rows []string `json:"rows"`
			} `json:"value"`
		}
		r.evidencePayload(t, "first-row-read", &read)
		if len(read.Value.Rows) != 0 {
			t.Fatalf("read-back saw rows: %v", read.Value.Rows)
		}
		// EKI-003: no run ID, or an unreachable endpoint, prints no outcome,
		// so the verifier records none and the seed stays unresolved.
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
		// EKI-002: the explicit reconciliation of the identified run.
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
// before anything starts: no attempt, no operation, and no child, which the
// first-act marker and the attempt storage show directly.
//
// case: EKI-005
// case: EKI-012
func kitEnginesRefusals(t *testing.T, h kitEnginesHost) {
	refused := map[string]struct{ container, port, want string }{
		"unknown container ID": {strings.Repeat("0", 63) + "1", h.spec.port, "no container has that ID"},
		"unpublished port":     {h.container, fmt.Sprint(mustAtoi(t, h.spec.port) + 1), "the port map does not publish the granted port"},
	}
	for name, tc := range refused {
		t.Run(name, func(t *testing.T) {
			if h.stateDir != "" {
				h.configure(t, nil)
			}
			r := h.run(t, tc.container, tc.port, false)
			if r.err == nil || !strings.Contains(r.err.Error(), "bound container check refused") || !strings.Contains(r.err.Error(), tc.want) || !strings.Contains(r.err.Error(), "no attempt was started") {
				t.Fatalf("refusal: %v", r.err)
			}
			r.requireNoDockerWork(t, h)
			r.requireNotLaunched(t)
			if h.stateDir != "" {
				assertNoStandInChildCalls(t, h)
			}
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

// assertEngineProofIsPerOperation is EKI-004 against a successful run's
// snapshot: removing or rebinding one operation's completion record makes
// the success rule refuse, even though every other record is intact.
func assertEngineProofIsPerOperation(t *testing.T, r kitEnginesRun) {
	t.Helper()
	zero := 0
	if err := store.ValidateVerificationSuccess(r.f.snapshot, r.runID, &zero); err != nil {
		t.Fatalf("the intact snapshot is refused: %v", err)
	}
	for i := range r.f.snapshot.Operations {
		for name, mutate := range map[string]func(op *store.VerificationOperation){
			"no completion record": func(op *store.VerificationOperation) { op.History = nil },
			"another run's record": func(op *store.VerificationOperation) { op.RunID, op.Successors = "other-run", nil },
			"another step's record": func(op *store.VerificationOperation) {
				op.StepID = "elsewhere"
			},
		} {
			snapshot := r.f.snapshot
			snapshot.Operations = slices.Clone(snapshot.Operations)
			mutate(&snapshot.Operations[i])
			if err := store.ValidateVerificationSuccess(snapshot, r.runID, &zero); err == nil {
				t.Fatalf("%s for %s still established success", name, r.f.snapshot.Operations[i].StepID)
			}
		}
	}
}

// --- stand-in engine host ---

const kitEnginesStandInSecret = "stand-in-secret"

// newKitEnginesStandIn is a host whose docker is the stand-in. published is
// the loopback port the stand-in container publishes. The PostgreSQL host
// answers psql through the stand-in; the SingleStore host has no engine
// behind it unless the test starts one on that port.
func newKitEnginesStandIn(t *testing.T, engine, published string) kitEnginesHost {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is required by the stand-in docker")
	}
	state, err := os.MkdirTemp("", "keng")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(state) })
	listener, err := net.Listen("unix", filepath.Join(state, "d.sock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	spec := kitEngineSpecs[engine]
	container := strings.Repeat("c3", 32)
	base := map[string]any{
		"id": container, "running": true, "started": "2026-12-03T09:00:00Z", "restarted": "2026-12-03T09:30:00Z",
		"ports": map[string]any{spec.port + "/tcp": []map[string]string{{"HostIp": "0.0.0.0", "HostPort": published}, {"HostIp": "::", "HostPort": published}}},
	}
	bin := t.TempDir()
	docker := writeKitEnginesFakeDocker(t, bin, python)
	h := kitEnginesHost{engine: engine, container: container, spec: spec, childDir: buildKitEnginesChild(t), dockerDir: bin, endpoint: "unix://" + filepath.Join(state, "d.sock"), stateDir: state, baseConfig: base}
	h.configure(t, nil)
	if engine == "postgres" {
		h.client = pgClient{docker: docker, container: container, endpoint: h.endpoint, path: strings.Join(h.searchPaths(), ":")}
	} else {
		h.password = kitEnginesStandInSecret
	}
	return h
}

// The same scenarios as TestKitEngines, against a stand-in docker that
// answers the PostgreSQL protocol, so every run exercises the kit, the
// runner and the reconciliation entrypoint without a daemon.
func TestKitEnginesStandIn(t *testing.T) {
	kitEnginesScenarios(t, newKitEnginesStandIn(t, "postgres", "5432"))
}

// The SingleStore refusals need no engine: the runner refuses before it
// starts the child. Its engine behavior runs only in CI.
//
// case: EKI-012
func TestKitEnginesStandInSingleStoreRefusals(t *testing.T) {
	t.Setenv(kitEnginesPassword, kitEnginesStandInSecret)
	kitEnginesRefusals(t, newKitEnginesStandIn(t, "singlestore", "3306"))
}

// The container observation changes after the preceding observation, and
// the operation's own final check stays valid, so only a fresh check before
// the readback can stop it. A control run arms the same point without the
// change and must reach the readback. Only the stand-in can change a
// container's start time; no real container is restarted.
//
// case: EKI-011
func TestKitEnginesStandInChecksTheContainerBeforeEveryReadback(t *testing.T) {
	h := newKitEnginesStandIn(t, "postgres", "5432")
	for _, route := range []struct {
		name, after         string
		skip                int
		failure             bool
		readback, assertion string
	}{
		{"after seed", "marker:seed", 1, false, "seed-rows", "assertion-seed-rows-read"},
		{"after cleanup", "DELETE FROM", 1, false, "cleanup-rows", "assertion-cleanup-removed-run-rows"},
		{"after failed seed", "missing_column", 0, true, "first-row-read", "assertion-first-row-absent"},
	} {
		t.Run(route.name, func(t *testing.T) {
			run := func(change bool) kitEnginesRun {
				h.configure(t, func(cfg map[string]any) {
					cfg["arm"] = map[string]any{"after_exec": route.after, "skip": route.skip, "change": change}
				})
				return h.run(t, h.container, h.spec.port, route.failure)
			}
			control := run(false)
			if armed, after := h.execsAfterArming(t); !armed || after == 0 {
				t.Fatalf("control: armed=%v and %d commands after the arming point; the readback was not reached", armed, after)
			}
			if !control.hasEvidence(route.readback) || !control.hasEvidence(route.assertion) || route.failure != (control.err != nil) {
				t.Fatalf("control: err=%v readback=%v assertion=%v\n%s", control.err, control.hasEvidence(route.readback), control.hasEvidence(route.assertion), control.f.output.String())
			}
			changed := run(true)
			armed, after := h.execsAfterArming(t)
			if !armed {
				t.Fatal("the restart point was not reached")
			}
			if after != 0 {
				t.Fatalf("the child sent %d commands after the container observation changed", after)
			}
			if changed.err == nil || changed.f.outcome == "succeeded" || changed.hasEvidence(route.readback) || changed.hasEvidence(route.assertion) {
				t.Fatalf("a changed container still produced the readback: err=%v outcome=%q readback=%v assertion=%v", changed.err, changed.f.outcome, changed.hasEvidence(route.readback), changed.hasEvidence(route.assertion))
			}
		})
	}
	// The reconciliation entrypoint reads once, after its own check of the
	// container. A container that stopped or stopped publishing the port
	// must stop that read.
	t.Run("reconciliation", func(t *testing.T) {
		h.configure(t, nil)
		r := h.run(t, h.container, h.spec.port, false)
		if r.err != nil || r.f.outcome != "succeeded" {
			t.Fatalf("full run: err=%v outcome=%q", r.err, r.f.outcome)
		}
		want := map[string]string{"schema-table": "applied", "seed": "not_applied", "cleanup": "applied"}
		for step, observation := range want {
			if got, ok := h.reconcile(t, step, []string{r.runID}, ""); !ok || got != observation {
				t.Fatalf("control: reconcile %s = %q %v, want %s", step, got, ok, observation)
			}
		}
		for name, edit := range map[string]func(cfg map[string]any){
			"container stopped":        func(cfg map[string]any) { cfg["running"] = false },
			"port no longer published": func(cfg map[string]any) { cfg["ports"] = map[string]any{} },
		} {
			h.configure(t, edit)
			for step := range want {
				if got, ok := h.reconcile(t, step, []string{r.runID}, ""); ok {
					t.Fatalf("%s: reconcile %s printed %q", name, step, got)
				}
			}
			if n := h.execCount(t, false); n != 0 {
				t.Fatalf("%s: reconciliation sent %d database commands", name, n)
			}
		}
	})
}

// A rollback is proven only by a first insert that succeeded and a second
// insert that failed on the missing column. A failed BEGIN, a failed first
// insert and a second failure with another cause each leave the first row
// absent and the attempt failed, and none of them is that proof. The
// PostgreSQL stand-in reports the way psql does: the rows a statement
// returned and the SQLSTATE of the error, and the test counts the commands
// that reached it.
//
// case: EKI-013
func TestKitEnginesStandInRollbackProofNeedsTheIntendedFailure(t *testing.T) {
	h := newKitEnginesStandIn(t, "postgres", "5432")
	for _, tc := range []struct {
		name, mode string
		commands   int
	}{
		{"BEGIN fails", "begin_fails", 2},
		{"first insert fails with the intended code", "first_fails", 2},
		{"second statement fails for another reason", "second_other", 2},
		{"intended second statement failure", "", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h.configure(t, func(cfg map[string]any) { cfg["seed_mode"] = tc.mode })
			r := h.run(t, h.container, h.spec.port, true)
			if n := h.execCount(t, true); n != tc.commands {
				t.Fatalf("the child sent %d database commands, want %d", n, tc.commands)
			}
			if tc.mode == "" {
				requireIntendedRollback(t, r)
				return
			}
			requireNoRollbackProof(t, r)
			// The wrong failure reconciles truthfully as not applied. That
			// is no rollback proof.
			if got, ok := h.reconcile(t, "seed", []string{r.runID}, ""); !ok || got != "not_applied" {
				t.Fatalf("seed reconciliation = %q %v", got, ok)
			}
		})
	}
}

// The same three histories on the MySQL protocol, against a stand-in server
// that speaks it, so the child's real driver reports real statement results.
// The server records which statements ran and how they ended. The kit's
// classification of the failure by error number runs against a real
// SingleStore only in CI; this server emulates the number it expects.
//
// case: EKI-013
func TestKitEnginesStandInSingleStoreRollbackProofNeedsTheIntendedFailure(t *testing.T) {
	t.Setenv(kitEnginesPassword, kitEnginesStandInSecret)
	server := newKitEnginesFakeMySQL(t)
	h := newKitEnginesStandIn(t, "singlestore", server.port)
	for _, tc := range []struct {
		name, mode string
		history    []string
	}{
		{"BEGIN fails", "begin_fails", []string{"begin"}},
		{"first insert fails with the intended code", "first_fails", []string{"begin", "insert-error-1054", "rollback"}},
		{"second statement fails for another reason", "second_other", []string{"begin", "insert-ok", "insert-error-1213", "rollback"}},
		{"intended second statement failure", "", []string{"begin", "insert-ok", "insert-error-1054", "rollback", "read"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server.reset(tc.mode)
			r := h.run(t, h.container, server.port, true)
			if got := server.history(); !slices.Equal(got, tc.history) {
				t.Fatalf("statements the server saw:\n got  %v\n want %v\n%s", got, tc.history, r.f.output.String())
			}
			if tc.mode == "" {
				requireIntendedRollback(t, r)
				return
			}
			requireNoRollbackProof(t, r)
		})
	}
}

// The stand-in docker runs through the interpreter the test discovered, not
// through whatever python3 the child's replaced search path finds. The shim
// below is that interpreter: it lives outside every directory on the
// child's search path, and records each use, so an installed system Python
// cannot make the flow pass without it.
//
// case: EKI-014
func TestKitEnginesStandInKeepsTheDiscoveredPython(t *testing.T) {
	system, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is required by the stand-in docker")
	}
	private := t.TempDir()
	witness := filepath.Join(private, "witness")
	shim := "#!/bin/sh\necho used >> " + kitEnginesShellQuote(witness) + "\nexec " + kitEnginesShellQuote(system) + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(private, "python3"), []byte(shim), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", private+string(os.PathListSeparator)+os.Getenv("PATH"))
	h := newKitEnginesStandIn(t, "postgres", "5432")
	if slices.Contains(h.searchPaths(), private) {
		t.Fatal("the child's search path carries the private interpreter")
	}
	r := h.run(t, h.container, h.spec.port, false)
	if r.err != nil || r.f.outcome != "succeeded" {
		t.Fatalf("full run: err=%v outcome=%q\n%s", r.err, r.f.outcome, r.f.output.String())
	}
	var seeded struct {
		Value struct {
			Rows []string `json:"rows"`
		} `json:"value"`
	}
	r.evidencePayload(t, "seed-rows", &seeded)
	if !slices.Equal(seeded.Value.Rows, []string{"a", "b", "marker:seed"}) {
		t.Fatalf("seed rows %v", seeded.Value.Rows)
	}
	used, err := os.ReadFile(witness)
	if err != nil {
		t.Fatalf("the private interpreter was never used: %v", err)
	}
	if got, want := strings.Count(string(used), "used"), len(h.standInCalls(t)); got == 0 || got != want {
		t.Fatalf("the private interpreter ran %d times for %d docker calls", got, want)
	}
}

// kitEnginesFakeMySQL speaks enough of the MySQL protocol for the kit's
// SingleStore child: the handshake, plain statements, prepared statements
// and an empty result set. It decides each statement's fate the way a
// server whose table has no missing_column would, and records the fate.
type kitEnginesFakeMySQL struct {
	port     string
	mu       sync.Mutex
	mode     string
	commands []string
}

func newKitEnginesFakeMySQL(t *testing.T) *kitEnginesFakeMySQL {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(listener.Addr().String())
	s := &kitEnginesFakeMySQL{port: port}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go s.serve(conn)
		}
	}()
	return s
}

// reset clears the record and selects the failing history: "begin_fails",
// "first_fails", "second_other", or "" for the intended second failure.
func (s *kitEnginesFakeMySQL) reset(mode string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mode, s.commands = mode, nil
}

func (s *kitEnginesFakeMySQL) history() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.commands)
}

func (s *kitEnginesFakeMySQL) record(command string) (mode string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.commands = append(s.commands, command)
	return s.mode
}

func kitEnginesFakeError(code int, state, message string) []byte {
	return append([]byte{0xff, byte(code), byte(code >> 8), '#'}, state+message...)
}

func kitEnginesFakeColumn(name string) []byte {
	var out []byte
	for _, field := range []string{"def", "", "", "", name, ""} {
		out = append(out, byte(len(field)))
		out = append(out, field...)
	}
	return append(out, 0x0c, 0x2d, 0x00, 0xff, 0, 0, 0, 0xfd, 0, 0, 0, 0, 0)
}

func (s *kitEnginesFakeMySQL) serve(conn net.Conn) {
	defer conn.Close()
	packet := func(seq byte, payload ...byte) {
		n := len(payload)
		_, _ = conn.Write(append([]byte{byte(n), byte(n >> 8), byte(n >> 16), seq}, payload...))
	}
	read := func() ([]byte, bool) {
		var header [4]byte
		if _, err := io.ReadFull(conn, header[:]); err != nil {
			return nil, false
		}
		body := make([]byte, int(header[0])|int(header[1])<<8|int(header[2])<<16)
		if _, err := io.ReadFull(conn, body); err != nil {
			return nil, false
		}
		return body, true
	}
	accepted := []byte{0x00, 0, 0, 0x02, 0, 0, 0}
	endOfData := []byte{0xfe, 0, 0, 0x02, 0}
	greeting := []byte{10}
	greeting = append(greeting, "5.7.0-stand-in\x00"...)
	greeting = append(greeting, 1, 0, 0, 0)
	greeting = append(greeting, "abcdefgh\x00"...)
	greeting = append(greeting, 0x01, 0xa2, 0x2d, 0x02, 0x00, 0x08, 0x00, 21)
	greeting = append(greeting, make([]byte, 10)...)
	greeting = append(greeting, "ijklmnopqrst\x00"...)
	greeting = append(greeting, "mysql_native_password\x00"...)
	packet(0, greeting...)
	if _, ok := read(); !ok {
		return
	}
	packet(2, accepted...)
	statements := map[uint32]string{}
	var next uint32
	inserts := 0
	for {
		body, ok := read()
		if !ok || len(body) == 0 || body[0] == 0x01 {
			return
		}
		switch body[0] {
		case 0x03: // plain statement
			switch strings.TrimSpace(string(body[1:])) {
			case "START TRANSACTION":
				inserts = 0
				if s.record("begin") == "begin_fails" {
					packet(1, kitEnginesFakeError(1205, "HY000", "Lock wait timeout exceeded")...)
					continue
				}
			case "COMMIT":
				s.record("commit")
			case "ROLLBACK":
				s.record("rollback")
			}
			packet(1, accepted...)
		case 0x16: // prepare
			next++
			text := string(body[1:])
			statements[next] = text
			params, columns := strings.Count(text, "?"), 0
			if strings.HasPrefix(text, "SELECT") {
				columns = 1
			}
			seq := byte(1)
			packet(seq, 0x00, byte(next), byte(next>>8), byte(next>>16), byte(next>>24), byte(columns), 0, byte(params), 0, 0, 0, 0)
			seq++
			for range params {
				packet(seq, kitEnginesFakeColumn("?")...)
				seq++
			}
			if params > 0 {
				packet(seq, endOfData...)
				seq++
			}
			if columns > 0 {
				packet(seq, kitEnginesFakeColumn("name")...)
				packet(seq+1, endOfData...)
			}
		case 0x17: // execute
			if len(body) < 5 {
				return
			}
			text := statements[uint32(body[1])|uint32(body[2])<<8|uint32(body[3])<<16|uint32(body[4])<<24]
			if strings.HasPrefix(text, "SELECT") {
				s.record("read")
				packet(1, 0x01)
				packet(2, kitEnginesFakeColumn("name")...)
				packet(3, endOfData...)
				packet(4, endOfData...)
				continue
			}
			inserts++
			s.mu.Lock()
			mode := s.mode
			s.mu.Unlock()
			switch {
			case mode == "first_fails" && inserts == 1:
				s.record("insert-error-1054")
				packet(1, kitEnginesFakeError(1054, "42S22", "Unknown column 'missing_column' in 'field list'")...)
			case mode == "second_other" && strings.Contains(text, "missing_column"):
				s.record("insert-error-1213")
				packet(1, kitEnginesFakeError(1213, "40001", "Deadlock found while handling missing_column")...)
			case strings.Contains(text, "missing_column"):
				s.record("insert-error-1054")
				packet(1, kitEnginesFakeError(1054, "42S22", "Unknown column 'missing_column' in 'field list'")...)
			default:
				s.record("insert-ok")
				packet(1, 0x00, 0x01, 0x00, 0x02, 0x00, 0x00, 0x00)
			}
		case 0x19: // close statement: no answer
		default:
			packet(1, accepted...)
		}
	}
}

// TestKitEngines runs the reference kit against the real service container
// CI named. Without CONVEYOR_KIT_ENGINE it skips; with it, an invalid
// request fails.
//
// The SingleStore credential path (grant, injection into the child and
// absence from evidence and output) runs only here, against a real
// SingleStore container; the PostgreSQL stand-in has no credential.
//
// case: EKI-009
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

// --- the Make gate (EKI-006, EKI-008) ---

const kitEnginesFakeMakeDocker = `#!/bin/sh
echo "docker $*" >> "$FAKE_LOG"
if [ "$1 $2" != "container inspect" ]; then echo "unexpected docker $*" >&2; exit 99; fi
n=$(cat "$FAKE_COUNT" 2>/dev/null || echo 0); n=$((n+1)); echo $n > "$FAKE_COUNT"
if [ $n -eq 1 ]; then echo "$FAKE_BEFORE"; else echo "$FAKE_AFTER"; fi
`

const kitEnginesFakeMakeGo = `#!/bin/sh
echo "go $*" >> "$FAKE_LOG"
exit "${FAKE_GO_STATUS:-0}"
`

type makeGateResult struct {
	output string
	err    error
	log    []string
}

func runKitEnginesMake(t *testing.T, env map[string]string) makeGateResult {
	t.Helper()
	makeBin, err := exec.LookPath("make")
	if err != nil {
		t.Skip("make is required")
	}
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	bin, state := t.TempDir(), t.TempDir()
	for name, body := range map[string]string{"docker": kitEnginesFakeMakeDocker, "go": kitEnginesFakeMakeGo} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	logPath := filepath.Join(state, "calls.log")
	cmd := exec.Command(makeBin, "-C", root, "test-kit-engines-ci")
	cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "HOME=" + state, "FAKE_LOG=" + logPath, "FAKE_COUNT=" + filepath.Join(state, "count")}
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	out, err := cmd.CombinedOutput()
	data, _ := os.ReadFile(logPath)
	var calls []string
	if text := strings.TrimSpace(string(data)); text != "" {
		calls = strings.Split(text, "\n")
	}
	return makeGateResult{output: string(out), err: err, log: calls}
}

func gateRefused(t *testing.T, r makeGateResult, want string) {
	t.Helper()
	var exit *exec.ExitError
	if !errors.As(r.err, &exit) || !strings.Contains(r.output, want) || !strings.Contains(r.output, "Error 1") {
		t.Fatalf("expected a refusal containing %q with recipe status 1: %v\n%s", want, r.err, r.output)
	}
	if len(r.log) != 0 {
		t.Fatalf("a refused gate invoked docker or go: %v", r.log)
	}
}

// case: EKI-008
func TestKitEnginesMakeGateRefusesBeforeDocker(t *testing.T) {
	good := strings.Repeat("ab", 32)
	valid := func(over map[string]string) map[string]string {
		env := map[string]string{"GITHUB_ACTIONS": "true", "CONVEYOR_KIT_ENGINE": "postgres", "CONVEYOR_KIT_ENGINES_CONTAINER": good, "FAKE_BEFORE": "x", "FAKE_AFTER": "x"}
		for k, v := range over {
			env[k] = v
		}
		return env
	}
	for _, tc := range []struct {
		name string
		env  map[string]string
		want string
	}{
		{"outside GitHub Actions", valid(map[string]string{"GITHUB_ACTIONS": ""}), "runs only on GitHub Actions"},
		{"GITHUB_ACTIONS false", valid(map[string]string{"GITHUB_ACTIONS": "false"}), "runs only on GitHub Actions"},
		{"unsupported engine", valid(map[string]string{"CONVEYOR_KIT_ENGINE": "mysql"}), "CONVEYOR_KIT_ENGINE must be postgres or singlestore"},
		{"no engine", valid(map[string]string{"CONVEYOR_KIT_ENGINE": ""}), "CONVEYOR_KIT_ENGINE must be postgres or singlestore"},
		{"short ID", valid(map[string]string{"CONVEYOR_KIT_ENGINES_CONTAINER": good[:63]}), "64-character hexadecimal"},
		{"long ID", valid(map[string]string{"CONVEYOR_KIT_ENGINES_CONTAINER": good + "a"}), "64-character hexadecimal"},
		{"non-hex ID", valid(map[string]string{"CONVEYOR_KIT_ENGINES_CONTAINER": good[:63] + "g"}), "64-character hexadecimal"},
		{"empty ID", valid(map[string]string{"CONVEYOR_KIT_ENGINES_CONTAINER": ""}), "64-character hexadecimal"},
	} {
		t.Run(tc.name, func(t *testing.T) { gateRefused(t, runKitEnginesMake(t, tc.env), tc.want) })
	}
}

// case: EKI-006
func TestKitEnginesMakeGatePreservesContainer(t *testing.T) {
	id := strings.Repeat("ab", 32)
	observed := id + " 2026-12-03T09:00:00.123456789Z true"
	run := func(after string, goStatus string) makeGateResult {
		return runKitEnginesMake(t, map[string]string{"GITHUB_ACTIONS": "true", "CONVEYOR_KIT_ENGINE": "singlestore", "CONVEYOR_KIT_ENGINES_CONTAINER": id, "FAKE_BEFORE": observed, "FAKE_AFTER": after, "FAKE_GO_STATUS": goStatus})
	}
	// A passing suite over an unchanged container passes, and the only docker
	// commands are the two inspects around the test.
	r := run(observed, "0")
	if r.err != nil || len(r.log) != 3 {
		t.Fatalf("passing run: %v\n%s\n%v", r.err, r.output, r.log)
	}
	if !strings.HasPrefix(r.log[0], "docker container inspect ") || !strings.HasSuffix(r.log[0], " "+id) || !strings.HasPrefix(r.log[1], "go test ./cmd/conveyor -run ^TestKitEngines$ -count=1 -v") || r.log[2] != r.log[0] {
		t.Fatalf("calls: %v", r.log)
	}
	for _, call := range r.log {
		if strings.HasPrefix(call, "docker ") && !strings.HasPrefix(call, "docker container inspect ") {
			t.Fatalf("docker lifecycle command: %s", call)
		}
	}
	// A failing suite fails the target even though the container is intact.
	r = run(observed, "1")
	if r.err == nil || len(r.log) != 3 || strings.Contains(r.output, "service container changed") {
		t.Fatalf("failing suite: %v\n%s\n%v", r.err, r.output, r.log)
	}
	// Each observed difference fails the target on its own.
	for name, after := range map[string]string{
		"container ID":      strings.Repeat("cd", 32) + " 2026-12-03T09:00:00.123456789Z true",
		"start time":        id + " 2026-12-03T09:05:00.000000000Z true",
		"running state":     id + " 2026-12-03T09:00:00.123456789Z false",
		"container missing": "",
	} {
		r := run(after, "0")
		if r.err == nil || !strings.Contains(r.output, "service container changed during the run") {
			t.Fatalf("%s mismatch passed: %v\n%s", name, r.err, r.output)
		}
	}
}

// kitEnginesFakeSQL is a database/sql boundary that records each statement
// with the state of the context it arrived under. It models no SQL.
type kitEnginesFakeSQL struct {
	mu    sync.Mutex
	execs []kitEnginesFakeExec
}

type kitEnginesFakeExec struct {
	query       string
	args        []driver.NamedValue
	ctxErr      error
	hasDeadline bool
}

func (f *kitEnginesFakeSQL) Connect(context.Context) (driver.Conn, error) {
	return &kitEnginesFakeConn{f: f}, nil
}
func (f *kitEnginesFakeSQL) Driver() driver.Driver { return kitEnginesFakeDriver{} }

type kitEnginesFakeDriver struct{}

func (kitEnginesFakeDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("the fake database opens through its connector only")
}

type kitEnginesFakeConn struct{ f *kitEnginesFakeSQL }

func (*kitEnginesFakeConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("statements run through ExecContext only")
}
func (*kitEnginesFakeConn) Close() error              { return nil }
func (*kitEnginesFakeConn) Begin() (driver.Tx, error) { return nil, errors.New("no transactions") }
func (c *kitEnginesFakeConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	_, deadline := ctx.Deadline()
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	c.f.execs = append(c.f.execs, kitEnginesFakeExec{query: query, args: args, ctxErr: ctx.Err(), hasDeadline: deadline})
	return driver.RowsAffected(0), nil
}

// The SingleStore teardown runs as a Cleanup, after Go cancels the test
// context. It must still reach the database, under its own bounded context.
func TestKitEnginesSingleStoreCleanupOutlivesTestContext(t *testing.T) {
	fake := &kitEnginesFakeSQL{}
	client := ssClient{db: sql.OpenDB(fake)}
	t.Cleanup(func() { _ = client.db.Close() })
	t.Run("scenario", func(t *testing.T) {
		t.Cleanup(func() { client.remove(t, kitEnginesUnrelate) })
	})
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.execs) != 1 {
		t.Fatalf("teardown reached the database %d times, want once: %+v", len(fake.execs), fake.execs)
	}
	got := fake.execs[0]
	if !strings.HasPrefix(got.query, "DELETE FROM") || len(got.args) != 1 || got.args[0].Value != kitEnginesUnrelate {
		t.Fatalf("teardown statement %q args %v", got.query, got.args)
	}
	if got.ctxErr != nil || !got.hasDeadline {
		t.Fatalf("teardown context: err=%v bounded=%v, want live and bounded", got.ctxErr, got.hasDeadline)
	}
}

// A signal is evidence for an operation only when both its run and its
// operation match one registration, and each registration is found by run
// and step, so a signal from another run cannot stand in for this one.
// case: EKI-004
func TestKitEnginesCorrelatesSignalsByRunAndOperation(t *testing.T) {
	registered := []store.VerificationOperation{
		{ID: "operation-1", RunID: "run-1", StepID: "seed"},
		{ID: "operation-2", RunID: "run-1", StepID: "cleanup"},
		{ID: "operation-3", RunID: "run-2", StepID: "seed"},
	}
	signal := func(run, op, action string) workorder.VerificationOperationRequest {
		return workorder.VerificationOperationRequest{RunID: run, OperationID: op, Action: action, ProviderReference: "ref"}
	}
	events, err := kitEnginesCorrelate(registered, []workorder.VerificationOperationRequest{signal("run-1", "operation-1", "dispatching"), signal("run-1", "operation-1", "completed")})
	want := []kitEnginesEvent{{"dispatching", "seed", "ref"}, {"completed", "seed", "ref"}}
	if err != nil || !slices.Equal(events, want) {
		t.Fatalf("matching pair: %+v %v", events, err)
	}
	for name, s := range map[string]workorder.VerificationOperationRequest{
		"right operation, another run":    signal("run-9", "operation-1", "completed"),
		"right operation, other run's ID": signal("run-2", "operation-1", "completed"),
		"right run, another run's op":     signal("run-1", "operation-3", "completed"),
		"unregistered operation":          signal("run-1", "operation-9", "completed"),
	} {
		if got, err := kitEnginesCorrelate(registered, []workorder.VerificationOperationRequest{s}); err == nil {
			t.Fatalf("%s accepted: %+v", name, got)
		}
	}
	if id, ok := kitEnginesRegistration(registered, "run-1", "seed"); !ok || id != "operation-1" {
		t.Fatalf("run-1 seed registration = %q %v", id, ok)
	}
	if id, ok := kitEnginesRegistration(registered, "run-2", "seed"); !ok || id != "operation-3" {
		t.Fatalf("run-2 seed registration = %q %v", id, ok)
	}
	if _, ok := kitEnginesRegistration(registered, "run-3", "seed"); ok {
		t.Fatal("a run without registrations resolved an operation")
	}
}
