package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
	"gopkg.in/yaml.v3"
)

// Test cases cite the source-blind test-intent file of task 261201-741eb9
// (BC-n). Every Docker and database call here goes to the stand-ins in
// testdata/verification-kit-bound-container; nothing contacts a daemon.

var (
	boundIDA = strings.Repeat("a1", 32)
	boundIDB = strings.Repeat("b2", 32)
)

const boundDatabase = "postgres://127.0.0.1:54322"

// boundHarness runs the full verifyKits path for one ordinary obligation with
// the stand-in kit on the toolchain search path and a real listening unix
// socket as the configured Docker endpoint.
type boundHarness struct {
	f        *kitExecutionFixture
	options  kitVerifyOptions
	state    string
	endpoint string
	kit      string
	python   string
}

type boundCall struct {
	Argv  []string          `json:"argv"`
	Env   map[string]string `json:"env"`
	Child bool              `json:"child"`
}

func boundExercise(argv []string, permissions []verification.Permission, operations []verification.Operation) verification.Exercise {
	return verification.Exercise{ID: "ordinary", Kind: "script", Argv: argv, Cwd: ".", TimeoutSeconds: 20, RequiredAssertions: []verification.Assertion{}, Permissions: permissions, Operations: operations}
}

func boundPermissions() []verification.Permission {
	return []verification.Permission{{Kind: "container_use", TargetBinding: "pg"}, {Kind: "database", TargetBinding: "pg"}}
}

func boundActions() []verification.VerificationPermission {
	return []verification.VerificationPermission{{Kind: "container_use", Binding: "pg", Target: "docker-id:" + boundIDA}, {Kind: "database", Binding: "pg", Target: boundDatabase}}
}

// newBoundHarness binds actions in local configuration only, since no server
// grant exists (DEC-175(2));
// settings replace the toolchain settings, and searchKit=false leaves the
// stand-in docker off the search path.
func newBoundHarness(t *testing.T, e func(h *boundHarness) verification.Exercise, actions []verification.VerificationPermission, settings map[string]string, searchKit bool) *boundHarness {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is required by the stand-in kit")
	}
	kit, err := filepath.Abs("testdata/verification-kit-bound-container")
	if err != nil {
		t.Fatal(err)
	}
	// A short directory keeps the socket path under the unix limit.
	state, err := os.MkdirTemp("", "kbc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(state) })
	listener, err := net.Listen("unix", filepath.Join(state, "d.sock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	h := &boundHarness{state: state, endpoint: "unix://" + filepath.Join(state, "d.sock"), kit: kit, python: python}
	h.f = newKitExecutionFixture(t, e(h))
	var local []config.KitPermissionGrant
	for _, a := range actions {
		i := slices.IndexFunc(local, func(g config.KitPermissionGrant) bool { return g.Binding == a.Binding })
		if i < 0 {
			local = append(local, config.KitPermissionGrant{Binding: a.Binding})
			i = len(local) - 1
		}
		local[i].Actions = append(local[i].Actions, a)
	}
	h.options = ordinaryKitVerifyOptions(t, h.f, "no_manifest", local...)
	raw, err := os.ReadFile(h.options.configPath)
	if err != nil {
		t.Fatal(err)
	}
	var cfg config.Config
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	if settings == nil {
		settings = map[string]string{"DOCKER_HOST": h.endpoint}
	}
	// A private directory holding only python3 keeps a host docker off the
	// search path, so only the stand-in can answer.
	pythonDir := t.TempDir()
	if err := os.Symlink(python, filepath.Join(pythonDir, "python3")); err != nil {
		t.Fatal(err)
	}
	paths := []string{pythonDir}
	if searchKit {
		paths = append([]string{filepath.Join(kit, "bin")}, paths...)
	}
	cfg.VerificationToolchains = []config.VerificationToolchain{{Server: h.f.v.rpc.client.base, Workspace: "demo", Repository: "repo", SearchPaths: paths, Settings: settings}}
	if raw, err = yaml.Marshal(cfg); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h.options.configPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	h.scenario(t, map[string]any{"records": map[string]any{boundIDA: boundRecord(boundIDA, true, "127.0.0.1", "54322")}})
	return h
}

func (h *boundHarness) child() []string {
	return []string{"python3", filepath.Join(h.kit, "child.py")}
}

func boundRecord(id string, running bool, hostIP, hostPort string) map[string]any {
	ports := map[string]any{}
	if hostIP != "" {
		ports["5432/tcp"] = []map[string]string{{"HostIp": hostIP, "HostPort": hostPort}}
	}
	return map[string]any{"Id": id, "Name": "/SENTINEL-NAME-7f3a", "Config": map[string]any{"Env": []string{"POSTGRES_PASSWORD=SENTINEL-ENV-7f3a"}}, "State": map[string]any{"Running": running, "StartedAt": "2026-12-02T09:00:00Z"}, "NetworkSettings": map[string]any{"Ports": ports}}
}

// boundRecordPorts is boundRecord with an explicit Docker port map, keyed
// "<container port>/<protocol>" as Docker reports it.
func boundRecordPorts(id string, ports map[string]any) map[string]any {
	record := boundRecord(id, true, "", "")
	record["NetworkSettings"] = map[string]any{"Ports": ports}
	return record
}

func boundPublish(hostIP, hostPort string) []map[string]string {
	return []map[string]string{{"HostIp": hostIP, "HostPort": hostPort}}
}

func (h *boundHarness) scenario(t *testing.T, s map[string]any) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(h.state, "scenario.json"), core.JSONPayload(s), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (h *boundHarness) verify(t *testing.T) error {
	t.Helper()
	return verifyKits(t.Context(), h.f.v.rpc, h.f.v.root, "task", h.options, &h.f.output)
}

// calls returns the stand-in docker's calls, runner (child=false) or child.
func (h *boundHarness) calls(t *testing.T, child bool) []boundCall {
	t.Helper()
	file, err := os.Open(filepath.Join(h.state, "calls.jsonl"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	var out []boundCall
	scanner := bufio.NewScanner(file)
	scanner.Buffer(nil, 1<<20)
	for scanner.Scan() {
		var c boundCall
		if err := json.Unmarshal(scanner.Bytes(), &c); err != nil {
			t.Fatal(err)
		}
		if c.Child == child {
			out = append(out, c)
		}
	}
	return out
}

// boundReply is one answer the stand-in docker gave a child.
type boundReply struct {
	Attempt string   `json:"attempt"`
	Argv    []string `json:"argv"`
	Status  int      `json:"status"`
	Stdout  string   `json:"stdout"`
}

// replies returns the stand-in docker's inspect and exec answers to the child
// of one attempt directory, in order.
func (h *boundHarness) replies(t *testing.T, attempt string) []boundReply {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(h.state, "docker-replies.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var out []boundReply
	for line := range strings.Lines(string(raw)) {
		var r boundReply
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatal(err)
		}
		if r.Attempt == attempt {
			out = append(out, r)
		}
	}
	return out
}

// requireBracketedExec requires exactly a successful reading, a successful
// exec whose arguments start with psql and flag, and a second successful
// reading. It returns the exec's output and whether the readings differ.
func requireBracketedExec(t *testing.T, replies []boundReply, flag string) (string, bool) {
	t.Helper()
	inspect := []string{"container", "inspect", boundIDA}
	if len(replies) != 3 {
		t.Fatalf("want a reading, an exec and a reading, got %+v", replies)
	}
	if !slices.Equal(replies[0].Argv, inspect) || replies[0].Status != 0 {
		t.Fatalf("first reading: %+v", replies[0])
	}
	if argv := replies[1].Argv; len(argv) != 6 || !slices.Equal(argv[:5], []string{"container", "exec", boundIDA, "psql", flag}) || replies[1].Status != 0 {
		t.Fatalf("exec: %+v", replies[1])
	}
	if !slices.Equal(replies[2].Argv, inspect) || replies[2].Status != 0 {
		t.Fatalf("second reading: %+v", replies[2])
	}
	return strings.TrimSpace(replies[1].Stdout), replies[0].Stdout != replies[2].Stdout
}

func (h *boundHarness) childEnv(t *testing.T) map[string]string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(h.state, "child-env.json"))
	if err != nil {
		t.Fatal(err)
	}
	var env map[string]string
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	return env
}

func (h *boundHarness) rows(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(h.state, "rows.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var rows []string
	if err := json.Unmarshal(raw, &rows); err != nil {
		t.Fatal(err)
	}
	return rows
}

// case: BC-1, BC-7, BC-9, BC-10, BC-12, BC-13, BC-14, BC-17, BC-23, BC-24, BC-33, BC-34, BC-39
func TestKitBoundContainerFullRun(t *testing.T) {
	t.Setenv("DOCKER_HOST", "tcp://evil:2375")
	t.Setenv("DOCKER_CONTEXT", "remote")
	t.Setenv("DOCKER_CONFIG", "/x")
	t.Setenv("FOO", "bar")
	network := verification.VerificationPermission{Kind: "network", Binding: "api", Target: "https://api.test:443"}
	h := newBoundHarness(t, func(h *boundHarness) verification.Exercise {
		return boundExercise(h.child(), append(boundPermissions(), verification.Permission{Kind: "network", TargetBinding: "api"}), []verification.Operation{{ID: "seed", TargetBinding: "pg"}, {ID: "notify", TargetBinding: "api"}})
	}, append(boundActions(), network), nil, true)
	h.f.uniqueRuns = true
	if err := h.verify(t); err != nil {
		t.Fatalf("bound-container run refused: %v\n%s", err, h.f.output.String())
	}
	if h.f.starts != 1 || h.f.outcome != "succeeded" {
		t.Fatalf("starts=%d outcome=%q\n%s", h.f.starts, h.f.outcome, h.f.output.String())
	}
	start := h.f.started[0]
	for _, want := range boundActions() {
		if !slices.Contains(start.LocalActions, want) {
			t.Fatalf("local_actions lack %+v: %+v", want, start.LocalActions)
		}
	}
	// BC-14: docker provenance and the endpoint join the tool attributes; the
	// digest is the content hash of the docker executable that was resolved.
	attrs := start.Environment.Attributes
	dockerBytes, err := os.ReadFile(filepath.Join(h.kit, "bin", "docker"))
	if err != nil {
		t.Fatal(err)
	}
	if attrs["docker_path"] != filepath.Join(h.kit, "bin", "docker") || attrs["docker_sha256"] != fmt.Sprintf("%x", sha256.Sum256(dockerBytes)) || attrs["docker_endpoint"] != h.endpoint {
		t.Fatalf("docker provenance: path=%q sha=%q endpoint=%q", attrs["docker_path"], attrs["docker_sha256"], attrs["docker_endpoint"])
	}
	// BC-12, BC-13: the runner's only call is one inspect by full ID, with the
	// profile plus the configured endpoint and no parent Docker variable.
	runner := h.calls(t, false)
	if len(runner) != 1 || !slices.Equal(runner[0].Argv, []string{"container", "inspect", boundIDA}) {
		t.Fatalf("runner docker calls: %+v", runner)
	}
	for _, key := range []string{"DOCKER_CONTEXT", "DOCKER_CONFIG", "FOO"} {
		if _, ok := runner[0].Env[key]; ok {
			t.Fatalf("runner read inherited %s", key)
		}
	}
	if runner[0].Env["DOCKER_HOST"] != h.endpoint {
		t.Fatalf("runner read endpoint %q", runner[0].Env["DOCKER_HOST"])
	}
	// BC-7, BC-17, BC-23: the child keys.
	env := h.childEnv(t)
	if env["CONVEYOR_KIT_BOUND_CONTAINER_PG"] != boundIDA || env["CONVEYOR_KIT_BINDING_PG"] != boundDatabase || env["DOCKER_HOST"] != h.endpoint {
		t.Fatalf("child keys: container=%q database=%q docker=%q", env["CONVEYOR_KIT_BOUND_CONTAINER_PG"], env["CONVEYOR_KIT_BINDING_PG"], env["DOCKER_HOST"])
	}
	for key := range env {
		if strings.HasPrefix(key, "CONVEYOR_KIT_FIXTURE_") || key == "DOCKER_CONTEXT" || key == "DOCKER_CONFIG" || key == "FOO" {
			t.Fatalf("child received %s", key)
		}
	}
	// BC-24: every child docker call used the runner's endpoint.
	child := h.calls(t, true)
	if len(child) < 3 {
		t.Fatalf("child docker calls: %+v", child)
	}
	for _, c := range child {
		if c.Env["DOCKER_HOST"] != runner[0].Env["DOCKER_HOST"] || c.Env["DOCKER_CONTEXT"] != "" {
			t.Fatalf("child call %v endpoint %q context %q", c.Argv, c.Env["DOCKER_HOST"], c.Env["DOCKER_CONTEXT"])
		}
	}
	// BC-39: neither the runner nor the child ran a lifecycle command.
	for _, c := range append(slices.Clone(runner), child...) {
		sub := strings.Join(c.Argv[:min(2, len(c.Argv))], " ")
		if sub != "info" && !strings.HasPrefix(sub, "info ") && sub != "container inspect" && sub != "container exec" {
			t.Fatalf("docker call outside info, inspect and exec: %v", c.Argv)
		}
	}
	// Plan case 1, BC-33: the child's info and inspect reads get no
	// dispatch; each declared operation is one dispatch, and the seed is one
	// exec running one committed transaction, completed naming the container.
	var reads, execs int
	for _, c := range child {
		switch strings.Join(c.Argv[:min(2, len(c.Argv))], " ") {
		case "info", "container inspect":
			reads++
		case "container exec":
			execs++
		}
	}
	h.f.mu.Lock()
	dispatches := 0
	for _, s := range h.f.signals {
		if s.Action == "dispatching" {
			dispatches++
		}
	}
	h.f.mu.Unlock()
	if reads < 2 || execs != 1 || dispatches != 2 {
		t.Fatalf("reads=%d execs=%d dispatches=%d, want reads>=2, one exec, one dispatch per operation", reads, execs, dispatches)
	}
	if rows := h.rows(t); len(rows) != 1 {
		t.Fatalf("committed transactions: %v", rows)
	}
	h.f.mu.Lock()
	var references []string
	for _, s := range h.f.signals {
		if s.Action == "completed" && s.ProviderReference != "" {
			references = append(references, s.ProviderReference)
		}
	}
	h.f.mu.Unlock()
	if !slices.Equal(references, []string{boundIDA}) {
		t.Fatalf("completion provider references: %v", references)
	}

	// BC-9, BC-10: a second attempt registers a new key for the bound
	// container and the same key as the current release for the network one.
	h.options.retryKey = "second"
	if err := h.verify(t); err != nil {
		t.Fatalf("second attempt: %v\n%s", err, h.f.output.String())
	}
	if h.f.starts != 2 || len(h.f.keys) != 4 || h.f.outcome != "succeeded" {
		t.Fatalf("second attempt: starts=%d keys=%d outcome=%q", h.f.starts, len(h.f.keys), h.f.outcome)
	}
	if h.f.keys[0] == h.f.keys[2] {
		t.Fatal("bound-container operation key repeated across attempts")
	}
	subject := h.f.snapshot.Obligations[0]
	vc := h.f.snapshot.Contexts[0]
	release := fmt.Sprintf("%x", sha256.Sum256(core.JSONPayload([]any{"task", core.VerificationOperationSubject(core.VerificationSubject{Kind: "ordinary", ObligationID: subject.ID, ContractDigest: subject.Digest}), "notify", "api", vc.Revisions})))
	if h.f.keys[1] != h.f.keys[3] || h.f.keys[1] != release {
		t.Fatalf("network operation key changed: %s %s want %s", h.f.keys[1], h.f.keys[3], release)
	}
	if rows := h.rows(t); len(rows) != 2 {
		t.Fatalf("second attempt did not dispatch its own seed: %v", rows)
	}
	// BC-12: still one inspect per attempt and nothing else from the runner.
	if runner := h.calls(t, false); len(runner) != 2 || !slices.Equal(runner[1].Argv, []string{"container", "inspect", boundIDA}) {
		t.Fatalf("runner docker calls after two attempts: %+v", runner)
	}
}

// Plan case 2, BC-15, BC-35, BC-36: a rolled-back or unacknowledged
// transaction leaves the operation outcome_unknown, and the observation-only
// reconciliation entrypoint reads the marker row; relayed, the observation is
// recorded, and the runner reads nothing around it. A port map that changes
// between the entrypoint's two readings yields no observation, so the
// operation stays unresolved (component-verification-runner rule 8).
// case: BC-15, BC-35, BC-36
func TestKitBoundContainerRollbackAndLostAcknowledgement(t *testing.T) {
	for _, tc := range []struct {
		name, mode, query, observation string
		changed                        bool
	}{
		{"rollback", "rollback", "0", "not_applied", false},
		{"lost", "lost", "1", "applied", false},
		{"lost, port map changes after the query", "lost", "1", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newBoundHarness(t, func(h *boundHarness) verification.Exercise {
				return boundExercise(h.child(), boundPermissions(), []verification.Operation{{ID: "seed", TargetBinding: "pg"}})
			}, boundActions(), nil, true)
			h.scenario(t, map[string]any{"psql": tc.mode, "records": map[string]any{boundIDA: boundRecord(boundIDA, true, "127.0.0.1", "54322")}})
			if err := h.verify(t); err == nil || h.f.outcome == "succeeded" {
				t.Fatalf("unresolved seed succeeded: outcome=%q err=%v", h.f.outcome, err)
			}
			h.f.mu.Lock()
			for _, s := range h.f.signals {
				if s.Action == "completed" {
					t.Errorf("%s transaction signalled completion", tc.mode)
				}
			}
			h.f.mu.Unlock()
			runnerBefore := len(h.calls(t, false))
			env := h.childEnv(t)
			marker := env["CONVEYOR_KIT_ATTEMPT_DIR"]
			attempt := t.TempDir()
			env["CONVEYOR_KIT_ATTEMPT_DIR"] = attempt
			if tc.changed {
				h.scenario(t, map[string]any{
					"records":           map[string]any{boundIDA: boundRecord(boundIDA, true, "127.0.0.1", "54322")},
					"record_after_exec": map[string]any{boundIDA: boundRecordPorts(boundIDA, map[string]any{"5432/tcp": boundPublish("127.0.0.1", "54322"), "8080/tcp": boundPublish("127.0.0.1", "18080")})},
				})
			}
			command := exec.Command(h.python, filepath.Join(h.kit, "reconcile.py"), marker)
			for key, value := range env {
				command.Env = append(command.Env, key+"="+value)
			}
			out, err := command.Output()
			if tc.changed {
				var exit *exec.ExitError
				if !errors.As(err, &exit) {
					t.Errorf("reconciliation of a changed container exited zero: %v", err)
				}
				if len(out) != 0 {
					t.Errorf("reconciliation of a changed container printed %q", out)
				}
				if len(h.f.unknown) != 1 || len(h.f.reconciled) != 0 {
					t.Errorf("unknown=%v reconciled=%v, want one unresolved operation", h.f.unknown, h.f.reconciled)
				}
				if runner := h.calls(t, false); len(runner) != 1 {
					t.Errorf("runner docker calls: %+v", runner)
				}
			}
			if query, changed := requireBracketedExec(t, h.replies(t, attempt), "--query"); query != tc.query || changed != tc.changed {
				t.Fatalf("query=%q changed=%t, want %q %t", query, changed, tc.query, tc.changed)
			}
			if tc.changed {
				return
			}
			if err != nil {
				t.Fatalf("reconciliation entrypoint: %v", err)
			}
			var observed struct {
				Observation string `json:"observation"`
			}
			if err := json.Unmarshal(out, &observed); err != nil || observed.Observation != tc.observation {
				t.Fatalf("observation %s want %s (%v)", out, tc.observation, err)
			}
			if len(h.f.unknown) != 1 {
				t.Fatalf("operations left outcome_unknown: %v", h.f.unknown)
			}
			var receipt struct{}
			if err := h.f.v.rpc.call(t.Context(), "reconcile_verification_operation", workorder.VerificationReconcileRequest{ContextID: "context", OperationID: h.f.unknown[0], Outcome: observed.Observation, Source: "reconcile.py marker row", CapturedAt: time.Now().UTC()}, &receipt); err != nil {
				t.Fatal(err)
			}
			if h.f.reconciled[h.f.unknown[0]] != tc.observation {
				t.Fatalf("reconciliation recorded %v", h.f.reconciled)
			}
			if runner := h.calls(t, false); len(runner) != runnerBefore || runnerBefore != 1 {
				t.Fatalf("runner docker calls around reconciliation: %d then %d", runnerBefore, len(runner))
			}
		})
	}
}

// Plan case 5, BC-37: a container that restarts between the readings around
// an operation gets no completion, the exercise fails, and the operation
// stays unresolved.
// case: BC-37
func TestKitBoundContainerRestartDetection(t *testing.T) {
	h := newBoundHarness(t, func(h *boundHarness) verification.Exercise {
		return boundExercise(h.child(), boundPermissions(), []verification.Operation{{ID: "seed", TargetBinding: "pg"}})
	}, boundActions(), nil, true)
	h.scenario(t, map[string]any{"restart_after_exec": true, "records": map[string]any{boundIDA: boundRecord(boundIDA, true, "127.0.0.1", "54322")}})
	if err := h.verify(t); err == nil || h.f.outcome == "succeeded" {
		t.Fatalf("restarted container succeeded: outcome=%q err=%v", h.f.outcome, err)
	}
	h.f.mu.Lock()
	defer h.f.mu.Unlock()
	for _, s := range h.f.signals {
		if s.Action == "completed" {
			t.Fatal("restart still signalled completion")
		}
	}
	if len(h.f.unknown) != 1 {
		t.Fatalf("restarted operation not left unresolved: %v", h.f.unknown)
	}
}

// The exercise compares the port map and the loopback publication, not only
// the running state and start time (component-verification-runner rule 8).
func TestKitBoundContainerExerciseReadings(t *testing.T) {
	granted := boundRecord(boundIDA, true, "127.0.0.1", "54322")
	wildcard := boundRecord(boundIDA, true, "0.0.0.0", "54322")
	offLoopback := boundRecord(boundIDA, true, "192.168.1.5", "54322")
	added := boundRecordPorts(boundIDA, map[string]any{"5432/tcp": boundPublish("127.0.0.1", "54322"), "8080/tcp": boundPublish("127.0.0.1", "18080")})
	one := func(record map[string]any) map[string]any { return map[string]any{boundIDA: record} }
	for _, tc := range []struct {
		name       string
		scenario   map[string]any
		dispatched bool
		completed  bool
	}{
		{"stable wildcard publication", map[string]any{"records": one(wildcard)}, true, true},
		{"mapping added after the exec", map[string]any{"records": one(granted), "record_after_exec": one(added)}, true, false},
		{"publication leaves loopback after the exec", map[string]any{"records": one(granted), "record_after_exec": one(offLoopback)}, true, false},
		{"publication off loopback at both readings", map[string]any{"records": one(granted), "child_records": one(offLoopback)}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newBoundHarness(t, func(h *boundHarness) verification.Exercise {
				return boundExercise(h.child(), boundPermissions(), []verification.Operation{{ID: "seed", TargetBinding: "pg"}})
			}, boundActions(), nil, true)
			h.f.uniqueRuns = true
			h.scenario(t, tc.scenario)
			err := h.verify(t)
			if h.f.starts != 1 || (err == nil) != tc.completed || (h.f.outcome == "succeeded") != tc.completed {
				t.Errorf("starts=%d outcome=%q err=%v, want success=%t", h.f.starts, h.f.outcome, err, tc.completed)
			}
			var actions []string
			h.f.mu.Lock()
			for _, s := range h.f.signals {
				actions = append(actions, s.Action)
			}
			h.f.mu.Unlock()
			var want []string
			if tc.dispatched {
				want = append(want, "dispatching")
			}
			if tc.completed {
				want = append(want, "completed")
			}
			if !slices.Equal(actions, want) {
				t.Errorf("signals %v, want %v", actions, want)
			}
			if !tc.dispatched {
				if rows := h.rows(t); len(rows) != 0 {
					t.Errorf("rows were written without a dispatch: %v", rows)
				}
				return
			}
			if !tc.completed && len(h.f.unknown) != 1 {
				t.Errorf("operations left unresolved: %v", h.f.unknown)
			}
			_, changed := requireBracketedExec(t, h.replies(t, h.childEnv(t)["CONVEYOR_KIT_ATTEMPT_DIR"]), "--marker")
			if changed == tc.completed {
				t.Errorf("readings differ=%t, want %t", changed, !tc.completed)
			}
		})
	}
}

// case: BC-38 (a reading before dispatch that does not match yields no
// dispatch, though the runner check passed and the attempt started)
func TestKitBoundContainerChildSeesStopped(t *testing.T) {
	h := newBoundHarness(t, func(h *boundHarness) verification.Exercise {
		return boundExercise(h.child(), boundPermissions(), []verification.Operation{{ID: "seed", TargetBinding: "pg"}})
	}, boundActions(), nil, true)
	h.scenario(t, map[string]any{"child_sees_stopped": true, "records": map[string]any{boundIDA: boundRecord(boundIDA, true, "127.0.0.1", "54322")}})
	if err := h.verify(t); err == nil || h.f.starts != 1 || h.f.outcome == "succeeded" {
		t.Fatalf("starts=%d outcome=%q err=%v", h.f.starts, h.f.outcome, err)
	}
	h.f.mu.Lock()
	defer h.f.mu.Unlock()
	if len(h.f.signals) != 0 || len(h.rows(t)) != 0 {
		t.Fatalf("stopped container still dispatched: %+v", h.f.signals)
	}
}

// case: BC-39 (control: a lifecycle command from the child is refused and
// fails the exercise)
func TestKitBoundContainerLifecycleRefused(t *testing.T) {
	h := newBoundHarness(t, func(h *boundHarness) verification.Exercise {
		return boundExercise(append(h.child(), "--remove"), boundPermissions(), []verification.Operation{{ID: "seed", TargetBinding: "pg"}})
	}, boundActions(), nil, true)
	if err := h.verify(t); err == nil || h.f.outcome == "succeeded" {
		t.Fatalf("docker rm did not fail the exercise: outcome=%q err=%v", h.f.outcome, err)
	}
	child := h.calls(t, true)
	if len(child) < 2 || !slices.Equal(child[1].Argv, []string{"rm", boundIDA}) || len(h.f.signals) != 0 {
		t.Fatalf("child calls %+v signals %+v", child, h.f.signals)
	}
}

// Negative control for the stand-in (CodeRabbit r4768379888): a child that
// runs its transaction against an ID other than the granted container is
// refused by the stand-in docker, so the seed never completes and the
// exercise fails. FullRun is the positive control on the granted ID.
// case: BC-39
func TestKitBoundContainerWrongExecTarget(t *testing.T) {
	h := newBoundHarness(t, func(h *boundHarness) verification.Exercise {
		return boundExercise(append(h.child(), "--exec-target", boundIDB), boundPermissions(), []verification.Operation{{ID: "seed", TargetBinding: "pg"}})
	}, boundActions(), nil, true)
	if err := h.verify(t); err == nil || h.f.outcome == "succeeded" {
		t.Fatalf("exec against another container succeeded: outcome=%q err=%v", h.f.outcome, err)
	}
	h.f.mu.Lock()
	for _, s := range h.f.signals {
		if s.Action == "completed" {
			t.Error("exec against another container signalled completion")
		}
	}
	h.f.mu.Unlock()
	calls := h.calls(t, true)
	i := slices.IndexFunc(calls, func(c boundCall) bool { return len(c.Argv) >= 3 && c.Argv[1] == "exec" })
	if i < 0 || calls[i].Argv[2] != boundIDB {
		t.Fatalf("child exec calls: %+v", calls)
	}
}

// case: BC-12 (two bound containers: one inspect each, by full ID, and no
// other runner call)
func TestKitBoundContainerTwoContainers(t *testing.T) {
	cache := verification.VerificationPermission{Kind: "container_use", Binding: "cache", Target: "docker-id:" + boundIDB}
	h := newBoundHarness(t, func(h *boundHarness) verification.Exercise {
		return boundExercise([]string{"python3", "-c", "pass"}, append(boundPermissions(), verification.Permission{Kind: "container_use", TargetBinding: "cache"}), nil)
	}, append(boundActions(), cache), nil, true)
	h.scenario(t, map[string]any{"records": map[string]any{boundIDA: boundRecord(boundIDA, true, "127.0.0.1", "54322"), boundIDB: boundRecord(boundIDB, true, "", "")}})
	if err := h.verify(t); err != nil || h.f.starts != 1 {
		t.Fatalf("two containers refused: %v\n%s", err, h.f.output.String())
	}
	var argv [][]string
	for _, c := range h.calls(t, false) {
		argv = append(argv, c.Argv)
	}
	slices.SortFunc(argv, func(a, b []string) int { return strings.Compare(strings.Join(a, " "), strings.Join(b, " ")) })
	if want := [][]string{{"container", "inspect", boundIDA}, {"container", "inspect", boundIDB}}; !slices.EqualFunc(argv, want, slices.Equal) {
		t.Fatalf("runner docker calls %v", argv)
	}
}

// assertBoundRefusedBeforeStart checks a pre-start refusal: no attempt, no
// operation registration, no child, and the named texts.
func assertBoundRefusedBeforeStart(t *testing.T, h *boundHarness, err error, want ...string) {
	t.Helper()
	text := h.f.output.String()
	if err != nil {
		text += err.Error()
	}
	if err == nil {
		t.Fatalf("not refused:\n%s", text)
	}
	for _, w := range want {
		if !strings.Contains(text, w) {
			t.Fatalf("refusal lacks %q: %s", w, text)
		}
	}
	// BC-40: no refusal presents the check as confinement.
	lower := strings.ToLower(strings.ReplaceAll(text, "10 second limit", ""))
	for _, word := range []string{"sandbox", "confine", "isolat", "restrict", "limit"} {
		if strings.Contains(lower, word) {
			t.Fatalf("refusal text uses %q: %s", word, text)
		}
	}
	if h.f.starts != 0 || len(h.f.keys) != 0 || h.f.outcome != "" {
		t.Fatalf("refusal started work: starts=%d keys=%d outcome=%q", h.f.starts, len(h.f.keys), h.f.outcome)
	}
	if _, err := os.Stat(filepath.Join(h.state, "child-env.json")); err == nil {
		t.Fatal("a child ran after a pre-start refusal")
	}
	if len(h.calls(t, true)) != 0 {
		t.Fatal("a child docker call ran after a pre-start refusal")
	}
}

// case: BC-11, BC-12, BC-40
func TestKitBoundContainerInspectCheck(t *testing.T) {
	if kitBoundContainerInspectLimit != 10*time.Second {
		t.Fatalf("production inspect limit %s", kitBoundContainerInspectLimit)
	}
	limit := kitBoundContainerInspectLimit
	t.Cleanup(func() { kitBoundContainerInspectLimit = limit })
	for _, tc := range []struct {
		name     string
		scenario map[string]any
		noDocker bool
		want     string
	}{
		{"ok", nil, false, ""},
		{"ok unspecified", map[string]any{"records": map[string]any{boundIDA: boundRecord(boundIDA, true, "0.0.0.0", "54322")}}, false, ""},
		{"no such id", map[string]any{"inspect": "missing"}, false, "no container has that ID"},
		{"empty answer", map[string]any{"records": map[string]any{}}, false, "no container has that ID"},
		{"other id", map[string]any{"records": map[string]any{boundIDA: boundRecord(boundIDB, true, "127.0.0.1", "54322")}}, false, "the record carries another ID"},
		{"stopped", map[string]any{"records": map[string]any{boundIDA: boundRecord(boundIDA, false, "127.0.0.1", "54322")}}, false, "the container is not running"},
		{"port missing", map[string]any{"records": map[string]any{boundIDA: boundRecord(boundIDA, true, "", "")}}, false, "does not publish the granted port"},
		{"other port", map[string]any{"records": map[string]any{boundIDA: boundRecord(boundIDA, true, "127.0.0.1", "54323")}}, false, "does not publish the granted port"},
		{"non-loopback", map[string]any{"records": map[string]any{boundIDA: boundRecord(boundIDA, true, "192.168.1.5", "54322")}}, false, "does not publish the granted port"},
		{"wrong family", map[string]any{"records": map[string]any{boundIDA: boundRecord(boundIDA, true, "::", "54322")}}, false, "does not publish the granted port"},
		{"udp only", map[string]any{"records": map[string]any{boundIDA: boundRecordPorts(boundIDA, map[string]any{"5432/udp": boundPublish("127.0.0.1", "54322")})}}, false, "does not publish the granted port"},
		{"tcp and udp", map[string]any{"records": map[string]any{boundIDA: boundRecordPorts(boundIDA, map[string]any{"5432/udp": boundPublish("127.0.0.1", "54322"), "5432/tcp": boundPublish("127.0.0.1", "54322")})}}, false, ""},
		{"udp match, tcp other port", map[string]any{"records": map[string]any{boundIDA: boundRecordPorts(boundIDA, map[string]any{"5432/udp": boundPublish("127.0.0.1", "54322"), "5432/tcp": boundPublish("127.0.0.1", "54323")})}}, false, "does not publish the granted port"},
		{"udp match, tcp other family", map[string]any{"records": map[string]any{boundIDA: boundRecordPorts(boundIDA, map[string]any{"5432/udp": boundPublish("127.0.0.1", "54322"), "5432/tcp": boundPublish("::", "54322")})}}, false, "does not publish the granted port"},
		{"docker missing", nil, true, "docker is missing"},
		{"command failed", map[string]any{"inspect": "fail"}, false, "the command failed"},
		{"timeout", map[string]any{"inspect": "sleep"}, false, "10 second limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kitBoundContainerInspectLimit = 500 * time.Millisecond
			h := newBoundHarness(t, func(h *boundHarness) verification.Exercise {
				return boundExercise([]string{"python3", "-c", "pass"}, boundPermissions(), nil)
			}, boundActions(), nil, !tc.noDocker)
			if tc.scenario != nil {
				h.scenario(t, tc.scenario)
			}
			started := time.Now()
			err := h.verify(t)
			if tc.want == "" {
				if err != nil || h.f.starts != 1 || h.f.outcome != "succeeded" {
					t.Fatalf("admitted container refused: starts=%d outcome=%q %v\n%s", h.f.starts, h.f.outcome, err, h.f.output.String())
				}
				return
			}
			assertBoundRefusedBeforeStart(t, h, err, tc.want, "pg", boundIDA, "remedy", `outcome "operator_action_required"`)
			if strings.Contains(h.f.output.String()+err.Error(), "SENTINEL") {
				t.Fatal("refusal echoed a container record field")
			}
			if time.Since(started) > 5*time.Second {
				t.Fatalf("refusal took %s", time.Since(started))
			}
			if tc.noDocker {
				return
			}
			runner := h.calls(t, false)
			if len(runner) != 1 || !slices.Equal(runner[0].Argv, []string{"container", "inspect", boundIDA}) {
				t.Fatalf("runner docker calls: %+v", runner)
			}
		})
	}
}

// case: BC-11, BC-40 (a missing docker named by the entrypoint or by an
// executable prerequisite still gets the bound-container refusal)
func TestKitBoundContainerMissingDockerTool(t *testing.T) {
	prerequisite := []verification.Prerequisite{{ID: "docker-client", Kind: "executable", EnvironmentBinding: "docker"}}
	for _, tc := range []struct {
		name string
		argv []string
		pre  []verification.Prerequisite
	}{
		{"entrypoint", []string{"docker", "info"}, nil},
		{"prerequisite", []string{"python3", "-c", "pass"}, prerequisite},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newBoundHarness(t, func(h *boundHarness) verification.Exercise {
				e := boundExercise(tc.argv, boundPermissions(), nil)
				e.Prerequisites = tc.pre
				return e
			}, boundActions(), nil, false)
			assertBoundRefusedBeforeStart(t, h, h.verify(t), "docker is missing", "pg", boundIDA, "remedy", `outcome "operator_action_required"`)
		})
	}
	// Control: without a bound container a missing docker prerequisite keeps
	// the ordinary toolchain refusal and starts nothing.
	h := newBoundHarness(t, func(h *boundHarness) verification.Exercise {
		e := boundExercise([]string{"python3", "-c", "pass"}, nil, nil)
		e.Prerequisites = prerequisite
		return e
	}, nil, nil, false)
	err := h.verify(t)
	if err == nil || !strings.Contains(err.Error(), "executable prerequisite docker-client docker is unavailable") || strings.Contains(err.Error(), boundIDA) || h.f.starts != 0 {
		t.Fatalf("unbound missing docker: starts=%d %v", h.f.starts, err)
	}
}

// case: BC-2, BC-3, BC-4, BC-5, BC-6
func TestKitBoundContainerResolution(t *testing.T) {
	containerA := verification.VerificationPermission{Kind: "container_use", Binding: "pg", Target: "docker-id:" + boundIDA}
	containerB := verification.VerificationPermission{Kind: "container_use", Binding: "pg", Target: "docker-id:" + boundIDB}
	database := verification.VerificationPermission{Kind: "database", Binding: "pg", Target: boundDatabase}
	other := verification.VerificationPermission{Kind: "database", Binding: "pg", Target: "postgres://127.0.0.1:54323"}
	dump := func(h *boundHarness) []string {
		return []string{"python3", "-c", "import json, os; json.dump(dict(os.environ), open(" + fmt.Sprintf("%q", filepath.Join(h.state, "child-env.json")) + ", 'w'))"}
	}
	for _, tc := range []struct {
		name        string
		permissions []verification.Permission
		local       []verification.VerificationPermission
		want        string
	}{
		{"missing container_use", boundPermissions(), []verification.VerificationPermission{database}, "missing local kit_permissions binding for container_use binding pg"},
		{"ambiguous container_use", boundPermissions(), []verification.VerificationPermission{containerA, containerB, database}, "container_use binding pg has ambiguous local targets"},
		{"missing database", boundPermissions(), []verification.VerificationPermission{containerA}, "missing local kit_permissions binding for database binding pg"},
		{"ambiguous database", boundPermissions(), []verification.VerificationPermission{containerA, database, other}, "database binding pg has ambiguous local targets"},
		{"container only", []verification.Permission{{Kind: "container_use", TargetBinding: "pg"}}, []verification.VerificationPermission{containerA}, ""},
		{"service by database", boundPermissions(), []verification.VerificationPermission{containerA, database}, ""},
		{"service without binding", []verification.Permission{{Kind: "container_use", TargetBinding: "pg"}}, []verification.VerificationPermission{containerA}, "service"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newBoundHarness(t, func(h *boundHarness) verification.Exercise {
				e := boundExercise(dump(h), tc.permissions, nil)
				if strings.HasPrefix(tc.name, "service") {
					e.Prerequisites = []verification.Prerequisite{{ID: "db", Kind: "service", EnvironmentBinding: "pg"}}
				}
				return e
			}, tc.local, nil, true)
			// container only: no published port is needed without database.
			h.scenario(t, map[string]any{"records": map[string]any{boundIDA: boundRecord(boundIDA, true, "", "")}})
			if tc.name == "service by database" {
				h.scenario(t, map[string]any{"records": map[string]any{boundIDA: boundRecord(boundIDA, true, "127.0.0.1", "54322")}})
			}
			err := h.verify(t)
			if tc.want != "" {
				assertBoundRefusedBeforeStart(t, h, err, tc.want)
				if tc.name != "service without binding" && len(h.calls(t, false)) != 0 {
					t.Fatal("docker was called for an unresolved binding")
				}
				return
			}
			if err != nil || h.f.starts != 1 {
				t.Fatalf("resolution refused: %v\n%s", err, h.f.output.String())
			}
			env := h.childEnv(t)
			if env["CONVEYOR_KIT_BOUND_CONTAINER_PG"] != boundIDA {
				t.Fatalf("bound container key %q", env["CONVEYOR_KIT_BOUND_CONTAINER_PG"])
			}
			if _, ok := env["CONVEYOR_KIT_BINDING_PG"]; ok != (tc.name == "service by database") {
				t.Fatalf("database key present=%t", ok)
			}
		})
	}
}

// case: BC-8 (a bound-container key that collides with a supplied key refuses)
func TestKitBoundContainerKeyCollision(t *testing.T) {
	e := verification.Exercise{Argv: []string{"true"}, Permissions: []verification.Permission{{Kind: "container_use", TargetBinding: "pg-a"}, {Kind: "container_use", TargetBinding: "pg_a"}}}
	local := []verification.VerificationPermission{{Kind: "container_use", Binding: "pg-a", Target: "docker-id:" + boundIDA}, {Kind: "container_use", Binding: "pg_a", Target: "docker-id:" + boundIDB}}
	_, env, _, err := kitExerciseActions(e, t.TempDir(), "repo", local)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := kitMergeEnvironment(nil, env, nil); err == nil {
		t.Fatalf("colliding bound-container keys merged: %v", env)
	}
}

// case: BC-16, BC-19, BC-40 (the endpoint must be a unix socket before start)
func TestKitBoundContainerEndpoint(t *testing.T) {
	if (kitToolchain{}).dockerEndpoint() != "unix:///var/run/docker.sock" {
		t.Fatal("default endpoint changed")
	}
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{"regular file": file, "directory": dir, "missing": filepath.Join(dir, "none"), "symlink to file": link} {
		t.Run(name, func(t *testing.T) {
			endpoint := "unix://" + path
			h := newBoundHarness(t, func(h *boundHarness) verification.Exercise {
				return boundExercise([]string{"python3", "-c", "pass"}, boundPermissions(), nil)
			}, boundActions(), map[string]string{"DOCKER_HOST": endpoint}, true)
			assertBoundRefusedBeforeStart(t, h, h.verify(t), endpoint, "not a unix socket", "remedy")
			if len(h.calls(t, false)) != 0 {
				t.Fatal("docker ran before the endpoint check passed")
			}
		})
	}
	t.Run("symlink to socket", func(t *testing.T) {
		h := newBoundHarness(t, func(h *boundHarness) verification.Exercise {
			return boundExercise([]string{"python3", "-c", "pass"}, boundPermissions(), nil)
		}, boundActions(), nil, true)
		link := filepath.Join(h.state, "l.sock")
		if err := os.Symlink(filepath.Join(h.state, "d.sock"), link); err != nil {
			t.Fatal(err)
		}
		raw, _ := os.ReadFile(h.options.configPath)
		raw = []byte(strings.ReplaceAll(string(raw), h.endpoint, "unix://"+link))
		if err := os.WriteFile(h.options.configPath, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := h.verify(t); err != nil || h.f.starts != 1 {
			t.Fatalf("socket symlink refused: %v\n%s", err, h.f.output.String())
		}
	})
}

// case: BC-18 (a tcp:// setting refuses at load), BC-20, BC-21, BC-22
func TestKitBoundContainerReservedDockerKeys(t *testing.T) {
	t.Run("tcp setting", func(t *testing.T) {
		h := newBoundHarness(t, func(h *boundHarness) verification.Exercise {
			return boundExercise([]string{"python3", "-c", "pass"}, boundPermissions(), nil)
		}, boundActions(), map[string]string{"DOCKER_HOST": "tcp://127.0.0.1:2375"}, true)
		assertBoundRefusedBeforeStart(t, h, h.verify(t), "DOCKER_HOST")
		if len(h.calls(t, false)) != 0 {
			t.Fatal("docker ran under a refused setting")
		}
	})
	type inputCase struct {
		name  string
		bound bool
		input string
	}
	var cases []inputCase
	// BC-20, BC-21: all six names, for bound and plain exercises.
	for _, key := range []string{"DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_CONFIG", "DOCKER_TLS", "DOCKER_TLS_VERIFY", "DOCKER_CERT_PATH"} {
		cases = append(cases, inputCase{"bound " + key + " input", true, key}, inputCase{"plain " + key + " input", false, key})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newBoundHarness(t, func(h *boundHarness) verification.Exercise {
				var permissions []verification.Permission
				if tc.bound {
					permissions = boundPermissions()
				}
				e := boundExercise([]string{"python3", "-c", "pass"}, permissions, nil)
				e.Inputs = []verification.Input{{Name: tc.input, Type: "string"}}
				return e
			}, map[bool][]verification.VerificationPermission{true: boundActions(), false: {}}[tc.bound], nil, true)
			assertBoundRefusedBeforeStart(t, h, h.verify(t), tc.input, "reserved")
		})
	}
	// DEC-248, component-verification-runner rule 9: a credential never
	// changes the endpoint. Its value here is another endpoint, where nothing
	// listens.
	credential := func(t *testing.T, handle string) (*boundHarness, string) {
		t.Helper()
		boundGuardPrivateHost(t)
		other := t.TempDir()
		t.Setenv(handle, "unix://"+filepath.Join(other, "other.sock"))
		h := newBoundHarness(t, func(h *boundHarness) verification.Exercise {
			e := boundExercise(h.child(), boundPermissions(), []verification.Operation{{ID: "seed", TargetBinding: "pg"}})
			e.Prerequisites = []verification.Prerequisite{{ID: "auth", Kind: "credential", EnvironmentBinding: "auth"}}
			return e
		}, append(boundActions(), verification.VerificationPermission{Kind: "credential", Binding: "auth", Target: handle}), nil, true)
		h.f.uniqueRuns = true
		return h, other
	}
	t.Run("credential-prefix", func(t *testing.T) {
		h, other := credential(t, "DOCKER_HOST")
		if err := boundGuardDocker(t, h, nil, "info"); err != nil {
			t.Fatalf("runner probe: %v", err)
		}
		err := h.verify(t)
		// These come before the refusal text, so work that started is named
		// even when nothing was refused.
		if h.f.starts != 0 || len(h.f.keys) != 0 || h.f.outcome != "" {
			t.Errorf("refusal started work: starts=%d keys=%d outcome=%q", h.f.starts, len(h.f.keys), h.f.outcome)
		}
		for _, dir := range []string{h.state, other} {
			if _, err := os.Stat(filepath.Join(dir, "child-env.json")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("a child ran after a pre-start refusal: %v", err)
			}
		}
		if calls := boundGuardCalls(t, h); len(calls) != 1 || calls[0].Child || !slices.Equal(calls[0].Argv, []string{"info"}) {
			t.Errorf("docker calls after a pre-start refusal: want only the probe, got %s", boundGuardArgv(calls))
		}
		assertBoundRefusedBeforeStart(t, h, err, "missing approved credential handle for auth (use CONVEYOR_KIT_SECRET_*)")
		// Control: a child's call does reach this log.
		if err := boundGuardDocker(t, h, []string{"CONVEYOR_KIT_ATTEMPT_DIR=" + t.TempDir()}, "info"); err != nil {
			t.Fatalf("child probe: %v", err)
		}
		if calls := boundGuardCalls(t, h); len(calls) != 2 || !calls[1].Child {
			t.Fatalf("the log misses a child call: %s", boundGuardArgv(calls))
		}
	})
	t.Run("credential-endpoint", func(t *testing.T) {
		const handle = "CONVEYOR_KIT_SECRET_DOCKER_HOST"
		h, other := credential(t, handle)
		mark := boundGuardStart(t, h)
		boundGuardCheck(t, mark, "credential", h.verify(t))
		// A child with the wrong endpoint writes its environment there.
		state := h.state
		if _, err := os.Stat(filepath.Join(state, "child-env.json")); errors.Is(err, os.ErrNotExist) {
			state = other
		}
		env := (&boundHarness{state: state}).childEnv(t)
		if env[handle] != os.Getenv(handle) {
			t.Error("credential key/value mismatch: the child did not get the value under its handle")
		}
		if env["DOCKER_HOST"] != h.endpoint {
			t.Errorf("child Docker endpoint mismatch: got %q, want the configured %q", env["DOCKER_HOST"], h.endpoint)
		}
	})
	t.Run("plain exercise gets no Docker key", func(t *testing.T) {
		t.Setenv("DOCKER_HOST", "tcp://x:1")
		t.Setenv("DOCKER_CONTEXT", "remote")
		h := newBoundHarness(t, func(h *boundHarness) verification.Exercise {
			return boundExercise([]string{"python3", "-c", "import json, os; json.dump(dict(os.environ), open(" + fmt.Sprintf("%q", filepath.Join(h.state, "child-env.json")) + ", 'w'))"}, nil, nil)
		}, nil, nil, true)
		if err := h.verify(t); err != nil || h.f.starts != 1 {
			t.Fatalf("plain exercise refused: %v\n%s", err, h.f.output.String())
		}
		for key := range h.childEnv(t) {
			if strings.HasPrefix(key, "DOCKER_") {
				t.Fatalf("plain exercise child received %s", key)
			}
		}
		if len(h.calls(t, false)) != 0 || h.f.started[0].Environment.Attributes["docker_endpoint"] != "" {
			t.Fatal("runner read Docker for an exercise without a bound container")
		}
	})
}

// boundGuardPrivateHost keeps the host's Git, Docker and home settings out of
// one test.
func boundGuardPrivateHost(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	for key, value := range map[string]string{
		"HOME": home, "XDG_CONFIG_HOME": filepath.Join(home, "config"), "XDG_CACHE_HOME": filepath.Join(home, "cache"), "XDG_STATE_HOME": filepath.Join(home, "state"),
		"DOCKER_HOST": "", "DOCKER_CONTEXT": "", "DOCKER_CONFIG": filepath.Join(home, "docker"),
		"GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": os.DevNull, "GIT_CONFIG_PARAMETERS": "",
		"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "credential.helper", "GIT_CONFIG_VALUE_0": "",
		"GIT_TERMINAL_PROMPT": "0", "GIT_ASKPASS": "", "SSH_ASKPASS": "",
	} {
		t.Setenv(key, value)
	}
}

// boundGuardDocker calls the stand-in docker outside a run, at the harness
// endpoint and with a private search path. Without extra the stand-in logs a
// runner call.
func boundGuardDocker(t *testing.T, h *boundHarness, extra []string, args ...string) error {
	t.Helper()
	bin := t.TempDir()
	if err := os.Symlink(h.python, filepath.Join(bin, "python3")); err != nil {
		t.Fatal(err)
	}
	command := exec.Command(filepath.Join(h.kit, "bin", "docker"), args...)
	command.Env = append([]string{"PATH=" + bin, "HOME=" + bin, "DOCKER_HOST=" + h.endpoint}, extra...)
	return command.Run()
}

// boundGuardLog reads a whole stand-in log. A missing, empty, malformed or cut
// log is an error, never an empty answer.
func boundGuardLog[T any](t *testing.T, h *boundHarness, name string) []T {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(h.state, name))
	if err != nil {
		t.Errorf("%s is missing: %v", name, err)
		return nil
	}
	if len(raw) == 0 || raw[len(raw)-1] != '\n' {
		t.Errorf("%s is empty or cut", name)
		return nil
	}
	var out []T
	for line := range strings.Lines(string(raw)) {
		var entry T
		decoder := json.NewDecoder(strings.NewReader(line))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&entry); err != nil || decoder.More() {
			t.Errorf("%s holds a malformed line: %v", name, err)
			return nil
		}
		out = append(out, entry)
	}
	return out
}

func boundGuardCalls(t *testing.T, h *boundHarness) []boundCall {
	t.Helper()
	calls := boundGuardLog[boundCall](t, h, "calls.jsonl")
	for _, c := range calls {
		if len(c.Argv) == 0 || len(c.Env) == 0 {
			t.Error("calls.jsonl holds a call without arguments or environment")
		}
	}
	return calls
}

// boundGuardArgv renders calls without their environments.
func boundGuardArgv(calls []boundCall) string {
	var out []string
	for _, c := range calls {
		out = append(out, strings.Join(c.Argv, " "))
	}
	return fmt.Sprintf("%q", out)
}

// boundGuardMark is how much the stand-ins and the fixture server had recorded
// before one run, so a check reads only that run's entries.
type boundGuardMark struct {
	h                                                  *boundHarness
	calls, starts, operations, keys, prepared, signals int
}

func boundGuardStart(t *testing.T, h *boundHarness) boundGuardMark {
	t.Helper()
	calls := len(h.calls(t, false)) + len(h.calls(t, true))
	h.f.mu.Lock()
	defer h.f.mu.Unlock()
	return boundGuardMark{h, calls, h.f.starts, len(h.f.operations), len(h.f.keys), len(h.f.prepared), len(h.f.signals)}
}

// boundGuardCheck requires one successful run of child.py whose only operation
// is seed on pg. It reads every record and log also when the run failed, and
// it returns the child's attempt directory.
func boundGuardCheck(t *testing.T, mark boundGuardMark, name string, err error) string {
	t.Helper()
	h := mark.h
	h.f.mu.Lock()
	if h.f.starts != mark.starts+1 || h.f.outcome != "succeeded" || err != nil {
		t.Errorf("%s run did not succeed: starts=%d outcome=%q err=%v", name, h.f.starts-mark.starts, h.f.outcome, err)
	}
	run := fmt.Sprintf("run-%d", mark.starts+1)
	operations, keys := h.f.operations[mark.operations:], h.f.keys[mark.keys:]
	prepared, signals := h.f.prepared[mark.prepared:], h.f.signals[mark.signals:]
	var steps, actions []string
	for _, op := range prepared {
		steps = append(steps, op.StepID)
	}
	if !slices.Equal(steps, []string{"seed"}) || len(keys) != 1 {
		t.Errorf("prepared steps: want only seed, got %v with %d keys", steps, len(keys))
	}
	for _, s := range signals {
		actions = append(actions, s.Action)
		// A signal names its operation by ID only.
		i := slices.IndexFunc(prepared, func(op store.VerificationOperation) bool { return op.ID == s.OperationID })
		if i < 0 || prepared[i].RunID != run || s.RunID != run || prepared[i].StepID != "seed" || prepared[i].Target != "pg" {
			t.Errorf("%s not mapped to seed/pg of %s: operation %q", map[string]string{"dispatching": "dispatch", "completed": "completion"}[s.Action], run, s.OperationID)
		}
		if s.Action == "completed" && s.ProviderReference != boundIDA {
			t.Errorf("seed completion: want A, got %q", s.ProviderReference)
		}
	}
	if !slices.Equal(actions, []string{"dispatching", "completed"}) {
		t.Errorf("unexpected operation signals: %v", actions)
	}
	if !slices.Equal(operations, []string{"prepare", "dispatching", "completed"}) {
		t.Errorf("unexpected operation requests: %v", operations)
	}
	h.f.mu.Unlock()

	inspectA := []string{"container", "inspect", boundIDA}
	calls := boundGuardCalls(t, h)
	calls = calls[min(mark.calls, len(calls)):]
	inspected := false
	var child []boundCall
	for _, c := range calls {
		switch {
		case c.Child:
			child = append(child, c)
		case slices.Equal(c.Argv, inspectA) && c.Env["DOCKER_HOST"] == h.endpoint && !inspected:
			inspected = true
		case len(c.Argv) > 1 && slices.Equal(c.Argv[:2], inspectA[:2]) && !slices.Equal(c.Argv, inspectA):
			t.Errorf("runner inspect: want A, got %q", c.Argv)
		default:
			t.Errorf("unexpected runner call: %s", strings.Join(c.Argv, " "))
		}
	}
	if !inspected {
		t.Error("missing runner inspect at configured endpoint")
	}

	attempt := ""
	if len(child) > 0 {
		attempt = child[0].Env["CONVEYOR_KIT_ATTEMPT_DIR"]
	}
	want := [][]string{{"info"}, inspectA, {"container", "exec", boundIDA, "psql", "--marker", attempt}, inspectA}
	at := slices.IndexFunc(child, func(c boundCall) bool { return len(c.Argv) > 2 && c.Argv[1] == "exec" })
	before := child[:max(at, 0)]
	if !slices.ContainsFunc(child, func(c boundCall) bool { return slices.Equal(c.Argv, want[0]) }) {
		t.Error("missing child info")
	}
	if !slices.ContainsFunc(before, func(c boundCall) bool { return slices.Equal(c.Argv, inspectA) }) {
		t.Error("missing pre-exec inspect A")
	}
	if at < 0 || child[at].Argv[2] != boundIDA {
		t.Errorf("child exec: want A, got %s", boundGuardArgv(child[max(at, 0):]))
	}
	if !slices.EqualFunc(child, want, func(c boundCall, argv []string) bool {
		return slices.Equal(c.Argv, argv) && c.Env["CONVEYOR_KIT_ATTEMPT_DIR"] == attempt
	}) {
		t.Errorf("child docker calls of one attempt: want info, inspect A, exec A, inspect A, got %s", boundGuardArgv(child))
	}
	if attempt == "" {
		t.Error("no child call names an attempt directory")
		return ""
	}
	if _, changed := requireBracketedExec(t, h.replies(t, attempt), "--marker"); changed {
		t.Error("the readings around the exec differ")
	}
	return attempt
}

// DEC-248, component-verification-runner rules 6 and 7: beside a leftover
// container of the same task, each attempt reaches only the bound ID, and the
// runner sends no label, list, adoption or removal. The exact call list is the
// proof; the unchanged records also catch a direct edit.
func TestKitBoundContainerLeftover(t *testing.T) {
	boundGuardPrivateHost(t)
	h := newBoundHarness(t, func(h *boundHarness) verification.Exercise {
		return boundExercise(h.child(), boundPermissions(), []verification.Operation{{ID: "seed", TargetBinding: "pg"}})
	}, boundActions(), nil, true)
	h.f.uniqueRuns = true
	leftover := boundRecord(boundIDB, true, "", "")
	leftover["Name"] = "/conveyor-task-pg-old"
	leftover["Config"] = map[string]any{"Labels": map[string]string{"conveyor.task": "task", "conveyor.attempt": "old", "conveyor.owner": "task/old"}}
	h.scenario(t, map[string]any{"records": map[string]any{boundIDA: boundRecord(boundIDA, true, "127.0.0.1", "54322"), boundIDB: leftover}})
	scenario := filepath.Join(h.state, "scenario.json")
	snapshot, err := os.ReadFile(scenario)
	if err != nil {
		t.Fatal(err)
	}
	var stored struct {
		Records map[string]struct {
			ID     string `json:"Id"`
			Name   string
			Config struct{ Labels map[string]string }
		} `json:"records"`
	}
	if err := json.Unmarshal(snapshot, &stored); err != nil || len(stored.Records) != 2 || stored.Records[boundIDA].ID != boundIDA || stored.Records[boundIDB].ID != boundIDB ||
		stored.Records[boundIDB].Name != "/conveyor-task-pg-old" || stored.Records[boundIDB].Config.Labels["conveyor.owner"] != "task/old" {
		t.Fatalf("the leftover fixture is incomplete: %v", err)
	}

	// Control: the log does show commands that the stand-in refuses.
	probes := [][]string{{"label", boundIDB, "conveyor.owner=task"}, {"ps", "-a"}}
	for _, argv := range probes {
		var exit *exec.ExitError
		if err := boundGuardDocker(t, h, nil, argv...); !errors.As(err, &exit) {
			t.Fatalf("stand-in docker did not refuse %v: %v", argv, err)
		}
	}
	if calls := boundGuardCalls(t, h); !slices.EqualFunc(calls, probes, func(c boundCall, argv []string) bool { return !c.Child && slices.Equal(c.Argv, argv) }) {
		t.Fatalf("the log misses a refused runner call: %s", boundGuardArgv(calls))
	}

	previous := ""
	for _, name := range []string{"first", "second"} {
		if name == "second" {
			h.options.retryKey = name
		}
		mark := boundGuardStart(t, h)
		err := h.verify(t)
		if now, readErr := os.ReadFile(scenario); readErr != nil || !slices.Equal(now, snapshot) {
			t.Errorf("scenario changed in the %s run: the container records must stay as they were (%v)", name, readErr)
		}
		attempt := boundGuardCheck(t, mark, name, err)
		if attempt == previous {
			t.Errorf("%s run has no fresh attempt directory", name)
		}
		if t.Failed() {
			t.FailNow()
		}
		previous = attempt
	}
}

// DEC-248: reading the daemon, the bound container by ID, or a stack status
// needs no operation. The kit runs each read itself, and the runner registers
// and refuses nothing for them.
func TestKitBoundContainerDiscovery(t *testing.T) {
	boundGuardPrivateHost(t)
	h := newBoundHarness(t, func(h *boundHarness) verification.Exercise {
		return boundExercise(append(h.child(), "--status"), boundPermissions(), []verification.Operation{{ID: "seed", TargetBinding: "pg"}})
	}, boundActions(), nil, true)
	h.f.uniqueRuns = true
	mark := boundGuardStart(t, h)
	err := h.verify(t)
	type statusCall struct {
		Argv    []string `json:"argv"`
		Attempt string   `json:"attempt"`
	}
	child := ""
	for _, c := range boundGuardLog[statusCall](t, h, "status.jsonl") {
		switch {
		case c.Attempt == "":
			t.Errorf("unexpected runner status: %q", c.Argv)
		case child != "" || !slices.Equal(c.Argv, []string{"status"}):
			t.Errorf("unexpected child status: %q", c.Argv)
		default:
			child = c.Attempt
		}
	}
	if child == "" {
		t.Error("missing child status")
	}
	if attempt := boundGuardCheck(t, mark, "discovery", err); attempt != child {
		t.Errorf("status ran in attempt %q, docker in %q", child, attempt)
	}
}
