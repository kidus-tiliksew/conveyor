package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/releaseinfo"
)

// req-agent-guidance-install AC-2.1 v2, AC-2.4: each supported file form
// yields its required files and links, per-file report lines, and an
// unchanged rerun. An absent file that is not created has no report line.
func TestRepoInitGuidanceStatesAndRepeatability(t *testing.T) {
	type form struct {
		state string
		// disk maps each guidance name to "regular", "link:<target>", or
		// "absent" after the first run.
		disk map[string]string
		// report maps each reported guidance name to its first-run status.
		report map[string]string
	}
	forms := []form{
		{"neither", map[string]string{"AGENTS.md": "regular", "CLAUDE.md": "absent"}, map[string]string{"AGENTS.md": "written"}},
		{"agents only", map[string]string{"AGENTS.md": "regular", "CLAUDE.md": "absent"}, map[string]string{"AGENTS.md": "updated"}},
		{"claude only", map[string]string{"AGENTS.md": "link:CLAUDE.md", "CLAUDE.md": "regular"}, map[string]string{"AGENTS.md": "written", "CLAUDE.md": "updated"}},
		{"claude symlink", map[string]string{"AGENTS.md": "regular", "CLAUDE.md": "link:AGENTS.md"}, map[string]string{"AGENTS.md": "updated", "CLAUDE.md": "updated"}},
		{"agents symlink", map[string]string{"AGENTS.md": "link:CLAUDE.md", "CLAUDE.md": "regular"}, map[string]string{"AGENTS.md": "updated", "CLAUDE.md": "updated"}},
		{"two regular files", map[string]string{"AGENTS.md": "regular", "CLAUDE.md": "regular"}, map[string]string{"AGENTS.md": "updated", "CLAUDE.md": "updated"}},
	}
	for _, f := range forms {
		state := f.state
		t.Run(state, func(t *testing.T) {
			root := t.TempDir()
			old, err := renderRepoInit("v1.0.0", "old", "old-base")
			if err != nil {
				t.Fatal(err)
			}
			prefix, suffix := "Operator rules.\r\n\n", "\nKeep this trailing text without a newline"
			prior := prefix + strings.TrimSuffix(string(old), "\n") + suffix
			if state == "agents only" || state == "claude symlink" || state == "two regular files" {
				writeRepoFixture(t, root, "AGENTS.md", prior)
			}
			if state == "claude only" || state == "agents symlink" || state == "two regular files" {
				writeRepoFixture(t, root, "CLAUDE.md", prior)
			}
			if state == "claude symlink" {
				if err := os.Symlink("AGENTS.md", filepath.Join(root, "CLAUDE.md")); err != nil {
					t.Fatal(err)
				}
			}
			if state == "agents symlink" {
				if err := os.Symlink("CLAUDE.md", filepath.Join(root, "AGENTS.md")); err != nil {
					t.Fatal(err)
				}
			}
			var output bytes.Buffer
			if err := prepareRepository(root, "v2.0.0", "example", "trunk", &output); err != nil {
				t.Fatal(err)
			}
			section, _ := renderRepoInit("v2.0.0", "example", "trunk")
			for _, name := range []string{"AGENTS.md", "CLAUDE.md"} {
				path := filepath.Join(root, name)
				info, err := os.Lstat(path)
				switch want := f.disk[name]; {
				case want == "absent":
					if !os.IsNotExist(err) {
						t.Fatalf("%s exists: %v, %v", name, info, err)
					}
					continue
				case want == "regular":
					if err != nil || !info.Mode().IsRegular() {
						t.Fatalf("%s is not a regular file: %v, %v", name, info, err)
					}
				default:
					if target, err := os.Readlink(path); err != nil || "link:"+target != want {
						t.Fatalf("%s link = %q, %v; want %s", name, target, err, want)
					}
				}
				content, err := os.ReadFile(path)
				if err != nil || !bytes.Contains(content, bytes.TrimSuffix(section, []byte("\n"))) {
					t.Fatalf("%s does not carry section: %s, %v", name, content, err)
				}
				want := prefix + strings.TrimSuffix(string(section), "\n") + suffix
				if state == "neither" {
					want = string(section)
				}
				if string(content) != want {
					t.Fatalf("operator text changed in %s: %q", name, content)
				}
			}
			if got := repoInitGuidanceReport(t, root, output.String()); !reflect.DeepEqual(got, f.report) {
				t.Fatalf("guidance report = %v, want %v\n%s", got, f.report, output.String())
			}
			before := repoFixtureSnapshot(t, root)
			output.Reset()
			if err := prepareRepository(root, "v2.0.0", "example", "trunk", &output); err != nil {
				t.Fatal(err)
			}
			if after := repoFixtureSnapshot(t, root); !reflect.DeepEqual(before, after) {
				t.Fatal("repeat changed file bytes or symlinks")
			}
			lines := repoInitFileLines(t, output.String(), "repo\tcontext unresolved\tno verified server and workspace")
			if len(lines) != len(f.report)+len(supportedSkillTools)*len(embeddedSkillManifest) {
				t.Fatalf("missing reports: %s", output.String())
			}
			for _, line := range lines {
				fields := strings.Split(line, "\t")
				if len(fields) != 3 || fields[1] != "unchanged" || !filepath.IsAbs(fields[2]) {
					t.Errorf("repeat report = %q", line)
				}
			}
			rerun := repoInitGuidanceReport(t, root, output.String())
			for name := range f.report {
				if rerun[name] != "unchanged" {
					t.Errorf("rerun %s report = %q", name, rerun[name])
				}
			}
			if len(rerun) != len(f.report) {
				t.Errorf("rerun guidance report = %v", rerun)
			}
			for _, destination := range skillDestinations(root, supportedSkillTools, true) {
				for _, asset := range embeddedSkillManifest {
					want, _ := renderEmbeddedSkill(asset, "v2.0.0")
					got, err := os.ReadFile(filepath.Join(destination.root, asset.relative))
					if err != nil || !bytes.Equal(want, got) {
						t.Fatalf("%s/%s differs from embedded skill", destination.tool.name, asset.relative)
					}
				}
			}
		})
	}
}

// repoInitFileLines checks that a successful run prints the wanted context line
// once, before every file line, and returns the file lines.
func repoInitFileLines(t *testing.T, output, context string) []string {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(output), "\n")
	if lines[0] != context || strings.Count(output, "repo\tcontext ") != 1 {
		t.Fatalf("context lines differ, want only %q first:\n%s", context, output)
	}
	return lines[1:]
}

// repoInitGuidanceReport maps each root guidance file named by a "repo" file
// report line to its status, and fails on a file line naming another path.
// The connection-context status line names no file and is skipped.
func repoInitGuidanceReport(t *testing.T, root, output string) map[string]string {
	t.Helper()
	report := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
		fields := strings.Split(line, "\t")
		if len(fields) != 3 || fields[0] != "repo" || !filepath.IsAbs(fields[2]) {
			continue
		}
		name, err := filepath.Rel(root, fields[2])
		if err != nil || name != "AGENTS.md" && name != "CLAUDE.md" {
			t.Fatalf("unexpected guidance report line %q", line)
		}
		if _, seen := report[name]; seen {
			t.Fatalf("duplicate guidance report for %s:\n%s", name, output)
		}
		report[name] = fields[1]
	}
	return report
}

// `conveyor repo init` installs the coordination skill into every supported
// tool's project root with the other embedded skills (req-agent-coordination
// AC-1.1; req-agent-guidance-install AC-2.3).
func TestRepoInitInstallsCoordinationSkillForEveryTool(t *testing.T) {
	root := t.TempDir()
	var output bytes.Buffer
	if err := prepareRepository(root, "v2.0.0", "example", "trunk", &output); err != nil {
		t.Fatal(err)
	}
	destinations := skillDestinations(root, supportedSkillTools, true)
	checkEverySkillDestination(t, root, destinations, true)
	for _, destination := range destinations {
		for _, asset := range embeddedSkillManifest {
			if !strings.HasPrefix(asset.relative, "conveyor-coordinate/") {
				continue
			}
			installed := filepath.Join(destination.root, filepath.FromSlash(asset.relative))
			if !strings.Contains(output.String(), destination.tool.name+"\twritten\t"+installed) {
				t.Errorf("repo init did not report %s for %s:\n%s", installed, destination.tool.name, output.String())
			}
			want, err := renderEmbeddedSkill(asset, "v2.0.0")
			if err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(installed)
			if err != nil || !bytes.Equal(want, got) {
				t.Fatalf("%s %s differs from the embedded skill: %v", destination.tool.name, asset.relative, err)
			}
		}
		for _, name := range []string{"SKILL.md", "conveyor-coordinate.md"} {
			if _, err := os.Stat(filepath.Join(destination.root, "conveyor-coordinate", name)); err != nil {
				t.Errorf("%s missing conveyor-coordinate/%s: %v", destination.tool.name, name, err)
			}
		}
	}
}

// `conveyor repo init` installs the plain-English profile skill into every
// supported tool's project root, and a rerun leaves those files unchanged
// (req-agent-guidance-install AC-2.3, AC-2.4; component-cli-onboarding
// clause 41).
func TestRepoInitInstallsPlainEnglishSkillForEveryTool(t *testing.T) {
	root := t.TempDir()
	var output bytes.Buffer
	if err := prepareRepository(root, "v2.0.0", "example", "trunk", &output); err != nil {
		t.Fatal(err)
	}
	destinations := skillDestinations(root, supportedSkillTools, true)
	checkEverySkillDestination(t, root, destinations, true)
	var assets []embeddedSkillFile
	for _, asset := range embeddedSkillManifest {
		if strings.HasPrefix(asset.relative, "conveyor-plain-english/") {
			assets = append(assets, asset)
		}
	}
	if len(assets) != 2 {
		t.Fatalf("plain-English manifest entries = %d, want 2", len(assets))
	}
	for _, destination := range destinations {
		for _, asset := range assets {
			installed := filepath.Join(destination.root, filepath.FromSlash(asset.relative))
			if !strings.Contains(output.String(), destination.tool.name+"\twritten\t"+installed) {
				t.Errorf("repo init did not report %s for %s:\n%s", installed, destination.tool.name, output.String())
			}
			want, err := renderEmbeddedSkill(asset, "v2.0.0")
			if err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(installed)
			if err != nil || !bytes.Equal(want, got) {
				t.Fatalf("%s %s differs from the embedded skill: %v", destination.tool.name, asset.relative, err)
			}
		}
	}

	before := repoFixtureSnapshot(t, root)
	output.Reset()
	if err := prepareRepository(root, "v2.0.0", "example", "trunk", &output); err != nil {
		t.Fatal(err)
	}
	if after := repoFixtureSnapshot(t, root); !reflect.DeepEqual(before, after) {
		t.Fatal("repeat changed file bytes or symlinks")
	}
	for _, destination := range destinations {
		for _, asset := range assets {
			installed := filepath.Join(destination.root, filepath.FromSlash(asset.relative))
			if !strings.Contains(output.String(), destination.tool.name+"\tunchanged\t"+installed) {
				t.Errorf("repo init rerun did not report %s unchanged for %s:\n%s", installed, destination.tool.name, output.String())
			}
		}
	}
}

func TestRepoInitSectionContract(t *testing.T) {
	section, err := renderRepoInit("v1.2.3", "example", "trunk")
	if err != nil {
		t.Fatal(err)
	}
	const want = "<!-- conveyor:repo-init owner=v1 version=v1.2.3 -->\n" +
		"## Conveyor factory work\n\n" +
		"Repository: `example`. Base branch: `trunk`.\n" +
		"Connection context is unresolved. Obtain an explicit server URL and immutable workspace ID, then rerun `conveyor --server '<server>' --workspace '<workspace-id>' repo init`. Do not use a guessed endpoint.\n" +
		"On connection failure, report the failed endpoint and missing context. Do not infer a replacement host from localhost defaults, SSH configuration, or release instructions.\n\n" +
		"The confirmed document corpus is the design authority: Requirements, System Design documents, and DEC-n decisions.\n" +
		"Changes are filed as tasks through Conveyor.\n" +
		"An agent edits only under a live claim in a task worktree resolved by `conveyor checkout <task-id>` inside the machine's configured worktree location, never on the base branch, and never in a separate clone made to get around uncommitted changes in the primary checkout.\n" +
		"Follow the `conveyor-plan` skill for planning, `conveyor-file-tasks` for filing tasks, and `conveyor-work` for task work.\n" +
		"This section and the project-scoped skills are versioned with the CLI. Re-run `conveyor repo init` after an upgrade to refresh both, or use `conveyor repo init --guidance-only` to preserve maintained source skill wrappers.\n" +
		"<!-- /conveyor:repo-init -->\n"
	if string(section) != want || strings.Count(string(section), "\n") >= 20 {
		t.Fatalf("section contract changed: %s", section)
	}
}

func TestRepoInitAppendsAndRefusesSkillDowngrade(t *testing.T) {
	root := t.TempDir()
	writeRepoFixture(t, root, "AGENTS.md", "Operator rules without final newline")
	if err := prepareRepository(root, "v2.0.0", "example", "main", io.Discard); err != nil {
		t.Fatal(err)
	}
	content, _ := os.ReadFile(filepath.Join(root, "AGENTS.md"))
	if !strings.HasPrefix(string(content), "Operator rules without final newline\n"+repoInitOwnerPrefix) {
		t.Fatalf("operator text was not preserved: %s", content)
	}
	before := repoFixtureSnapshot(t, root)
	if err := prepareRepository(root, "v1.0.0", "example", "main", io.Discard); err == nil || !strings.Contains(err.Error(), "refusing to downgrade") {
		t.Fatalf("downgrade error = %v", err)
	}
	if !reflect.DeepEqual(before, repoFixtureSnapshot(t, root)) {
		t.Fatal("downgrade refusal changed guidance or skills")
	}
}

func TestRepoInitRefusalsLeaveNoPartialFiles(t *testing.T) {
	section, _ := renderRepoInit("v1.0.0", "example", "main")
	for _, state := range []string{"unowned skill", "unowned antigravity skill", "broken symlink", "external symlink", "tool symlink", "skill symlink", "guidance directory", "missing close", "missing open", "multiple spans", "wrong order", "bad version", "unsupported owner"} {
		t.Run(state, func(t *testing.T) {
			root, external := t.TempDir(), t.TempDir()
			writeRepoFixture(t, root, "AGENTS.md", "Keep my rules")
			badPath := filepath.Join(root, "CLAUDE.md")
			symlink := func(target, path string) {
				t.Helper()
				if err := os.Symlink(target, path); err != nil {
					t.Fatal(err)
				}
			}
			switch state {
			case "unowned skill":
				badPath = filepath.Join(root, ".cursor/skills/conveyor-work/SKILL.md")
				writeRepoFixture(t, root, ".cursor/skills/conveyor-work/SKILL.md", "Operator skill")
			case "unowned antigravity skill":
				// Full mode refuses an unowned file under the Antigravity
				// project root without adoption or force (AC-2.3).
				badPath = filepath.Join(root, ".agents/skills/conveyor-work/SKILL.md")
				writeRepoFixture(t, root, ".agents/skills/conveyor-work/SKILL.md", "Operator skill")
			case "broken symlink":
				symlink("missing", badPath)
			case "external symlink":
				writeRepoFixture(t, external, "rules", "External rules")
				symlink(filepath.Join(external, "rules"), badPath)
			case "tool symlink":
				badPath = filepath.Join(root, ".claude")
				symlink(external, badPath)
			case "skill symlink":
				badPath = filepath.Join(root, ".claude/skills/conveyor-work/SKILL.md")
				if err := os.MkdirAll(filepath.Dir(badPath), 0o755); err != nil {
					t.Fatal(err)
				}
				writeRepoFixture(t, external, "skill", "External skill")
				symlink(filepath.Join(external, "skill"), badPath)
			case "guidance directory":
				if err := os.Mkdir(badPath, 0o755); err != nil {
					t.Fatal(err)
				}
			case "missing close":
				writeRepoFixture(t, root, "CLAUDE.md", repoInitOwnerPrefix+"v1 -->\n")
			case "missing open":
				writeRepoFixture(t, root, "CLAUDE.md", repoInitClose)
			case "multiple spans":
				writeRepoFixture(t, root, "CLAUDE.md", string(section)+string(section))
			case "wrong order":
				writeRepoFixture(t, root, "CLAUDE.md", repoInitClose+repoInitOwnerPrefix+"v1 -->")
			case "bad version":
				writeRepoFixture(t, root, "CLAUDE.md", repoInitOwnerPrefix+"v1\n -->\n"+repoInitClose)
			case "unsupported owner":
				writeRepoFixture(t, root, "CLAUDE.md", strings.ReplaceAll(string(section), "owner=v1", "owner=v2"))
			}
			before, outside := repoFixtureSnapshot(t, root), repoFixtureSnapshot(t, external)
			var output bytes.Buffer
			err := prepareRepository(root, "v2.0.0", "example", "main", &output)
			if err == nil || !strings.Contains(err.Error(), badPath) || !strings.Contains(output.String(), "\trefused\t") {
				t.Fatalf("missing named refusal: %v, %s", err, output.String())
			}
			if !reflect.DeepEqual(before, repoFixtureSnapshot(t, root)) || !reflect.DeepEqual(outside, repoFixtureSnapshot(t, external)) {
				t.Fatal("refusal changed files")
			}
		})
	}
}

func TestRepoInitMetadata(t *testing.T) {
	root := t.TempDir()
	mustGit(t, root, "init", "-b", "main")
	mustGit(t, root, "remote", "add", "origin", "git@github.com:Example/Repo.git")
	for _, test := range []struct {
		name               string
		repos              []config.Repo
		err                error
		wantName, wantBase string
	}{
		{"registered", []config.Repo{{Name: "registered", Base: "trunk", URL: "https://credential@github.com/example/repo"}}, nil, "registered", "trunk"},
		{"unregistered", []config.Repo{{Name: "other", Base: "main", URL: "https://github.com/example/other"}}, nil, "<registered-repository>", "<base-branch>"},
		{"unauthorized", nil, errors.New("secret server error"), "<registered-repository>", "<base-branch>"},
		{"ambiguous", []config.Repo{{Name: "one", Base: "main", URL: "https://github.com/example/repo"}, {Name: "two", Base: "main", URL: "https://github.com/example/repo"}}, nil, "<registered-repository>", "<base-branch>"},
		{"unsafe label", []config.Repo{{Name: "injected\nline", Base: "main", URL: "https://github.com/example/repo"}}, nil, "<registered-repository>", "<base-branch>"},
	} {
		t.Run(test.name, func(t *testing.T) {
			connection := repoInitConnection(context.Background(), root, &client{base: "https://conveyor.example.com", token: "test-secret", workspace: "demo", resolved: resolvedClientConfig{Server: resolvedValue{Source: "flag"}}}, func() (config.VersionedDocument, error) {
				return config.VersionedDocument{Document: config.WorkspaceDocument{Workspace: "demo", Repos: test.repos}}, test.err
			})
			name, base := connection.Name, connection.Base
			if name != test.wantName || base != test.wantBase {
				t.Fatalf("metadata = %q, %q", name, base)
			}
		})
	}
	mustGit(t, root, "remote", "remove", "origin")
	connection := repoInitConnection(context.Background(), root, &client{base: "https://conveyor.example.com", token: "test-secret", workspace: "demo", resolved: resolvedClientConfig{Server: resolvedValue{Source: "flag"}}}, func() (config.VersionedDocument, error) {
		t.Fatal("lookup without origin")
		return config.VersionedDocument{}, nil
	})
	name, base := connection.Name, connection.Base
	if name != "<registered-repository>" || base != "<base-branch>" {
		t.Fatalf("missing-origin metadata = %q %q", name, base)
	}
}

func TestRepoInitCommandCheckoutBoundary(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	command := repoCmd()
	command.SetArgs([]string{"init"})
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	if err := command.Execute(); err == nil || !strings.Contains(err.Error(), "req-agent-guidance-install REQ-2/AC-2.6") {
		t.Fatalf("outside-checkout error = %v", err)
	}
	if len(repoFixtureSnapshot(t, root)) != 0 {
		t.Fatal("outside-checkout invocation wrote files")
	}
	mustGit(t, root, "init", "-b", "main")
	configureGitUser(t, root)
	// Git 2.55 may detach commit's auto-maintenance after creating
	// objects/maintenance.lock. Disable that fixture-owned background writer;
	// retain the complete .git comparison rather than ignoring its lock.
	mustGit(t, root, "config", "maintenance.auto", "false")
	writeRepoFixture(t, root, "tracked.txt", "tracked fixture\n")
	mustGit(t, root, "add", "tracked.txt")
	mustGit(t, root, "commit", "-m", "fixture")
	remote := t.TempDir()
	mustGit(t, remote, "init", "--bare")
	mustGit(t, root, "remote", "add", "origin", remote)
	remoteBefore := repoFixtureSnapshot(t, remote)
	semanticBefore := repoInitGitState(t, root)
	before := repoFixtureSnapshot(t, filepath.Join(root, ".git"))
	if err := os.Mkdir(filepath.Join(root, "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(filepath.Join(root, "nested"))
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	toolDir := t.TempDir()
	if err := os.Symlink(git, filepath.Join(toolDir, "git")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", toolDir)
	command = repoCmd()
	command.SetArgs([]string{"init"})
	var output bytes.Buffer
	command.SetOut(&output)
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	assertRepoInitSnapshot(t, before, repoFixtureSnapshot(t, filepath.Join(root, ".git")))
	if !reflect.DeepEqual(semanticBefore, repoInitGitState(t, root)) {
		t.Fatal("repo init changed HEAD, branch, worktree, refs, remotes, config, index, or staged state")
	}
	assertRepoInitSnapshot(t, remoteBefore, repoFixtureSnapshot(t, remote))
	for _, destination := range skillDestinations(root, supportedSkillTools, true) {
		assertFile(t, filepath.Join(destination.root, "conveyor-work/SKILL.md"))
	}
	content, _ := os.ReadFile(filepath.Join(root, "AGENTS.md"))
	if !strings.Contains(string(content), "<registered-repository>") || !strings.Contains(string(content), "<base-branch>") {
		t.Fatalf("missing fallback guidance: %s", content)
	}
	// req-agent-guidance-install AC-2.1 v2: a fresh checkout gets regular
	// AGENTS.md only, and the absent CLAUDE.md is not reported as written.
	agentsPath, claudePath := filepath.Join(root, "AGENTS.md"), filepath.Join(root, "CLAUDE.md")
	if info, err := os.Lstat(agentsPath); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("fresh-checkout AGENTS.md = %v, %v", info, err)
	}
	if _, err := os.Lstat(claudePath); !os.IsNotExist(err) {
		t.Fatalf("fresh checkout created CLAUDE.md: %v", err)
	}
	if !strings.Contains(output.String(), "repo\twritten\t"+agentsPath+"\n") || strings.Contains(output.String(), claudePath) {
		t.Fatalf("fresh-checkout guidance report: %s", output.String())
	}
	prepared := repoFixtureSnapshot(t, root)
	output.Reset()
	command = repoCmd()
	command.SetArgs([]string{"init"})
	command.SetOut(&output)
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(prepared, repoFixtureSnapshot(t, root)) {
		t.Fatal("repeat command changed guidance, skills, symlinks, or Git state")
	}
	if !reflect.DeepEqual(semanticBefore, repoInitGitState(t, root)) {
		t.Fatal("repeat changed semantic Git state")
	}
	assertRepoInitSnapshot(t, remoteBefore, repoFixtureSnapshot(t, remote))
	lines := repoInitFileLines(t, output.String(), "repo\tcontext unresolved\tno verified server and workspace")
	if len(lines) != 1+len(supportedSkillTools)*len(embeddedSkillManifest) {
		t.Fatalf("missing repeat command reports: %s", output.String())
	}
	for _, line := range lines {
		fields := strings.Split(line, "\t")
		if len(fields) != 3 || fields[1] != "unchanged" {
			t.Errorf("repeat command report = %q", line)
		}
	}
}

func TestRepoInitRollsBackAfterSkillInstallation(t *testing.T) {
	for _, existing := range []bool{false, true} {
		root := t.TempDir()
		if existing {
			if err := prepareRepository(root, "v1.0.0", "old", "main", io.Discard); err != nil {
				t.Fatal(err)
			}
		}
		before := repoFixtureSnapshot(t, root)
		installer := func(base string, destinations []skillDestination, version string, force bool) ([]skillInstallFile, []skillInstallReport, error) {
			files, reports, err := installEmbeddedSkillsForDestinationsWithForce(base, destinations, version, force)
			if err != nil {
				return files, reports, err
			}
			// Simulate a late filesystem failure after the shared installer commits.
			staged, err := filepath.Glob(filepath.Join(base, ".conveyor-repo-init-*"))
			if err != nil || len(staged) == 0 {
				t.Fatal("no staged guidance")
			}
			for _, path := range staged {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
			return files, reports, nil
		}
		if err := prepareRepositoryWithInstaller(root, "v2.0.0", "new", "trunk", io.Discard, installer); err == nil {
			t.Fatal("expected late write failure")
		}
		if after := repoFixtureSnapshot(t, root); !reflect.DeepEqual(before, after) {
			t.Fatalf("failed write did not restore original checkout: before=%v after=%v", before, after)
		}
	}
}

func TestRepoInitRollsBackFirstGuidanceWriteWhenSecondChanges(t *testing.T) {
	root := t.TempDir()
	writeRepoFixture(t, root, "AGENTS.md", "Original rules")
	if err := os.Chmod(filepath.Join(root, "AGENTS.md"), 0o600); err != nil {
		t.Fatal(err)
	}
	before := repoFixtureSnapshot(t, root)
	before["CLAUDE.md"] = "Concurrent operator rules"
	installer := func(base string, destinations []skillDestination, version string, force bool) ([]skillInstallFile, []skillInstallReport, error) {
		files, reports, err := installEmbeddedSkillsForDestinationsWithForce(base, destinations, version, force)
		if err == nil {
			writeRepoFixture(t, root, "CLAUDE.md", "Concurrent operator rules")
		}
		return files, reports, err
	}
	err := prepareRepositoryWithInstaller(root, "v1.0.0", "example", "main", io.Discard, installer)
	if err == nil || !strings.Contains(err.Error(), "CLAUDE.md") {
		t.Fatalf("concurrent file error = %v", err)
	}
	if !reflect.DeepEqual(before, repoFixtureSnapshot(t, root)) {
		t.Fatal("failed guidance commit changed operator files or left installed skills")
	}
	info, err := os.Stat(filepath.Join(root, "AGENTS.md"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("original guidance mode was not restored: %v, %v", info, err)
	}
}

func writeRepoFixture(t *testing.T, root, relative, content string) {
	t.Helper()
	path := filepath.Join(root, relative)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func repoFixtureSnapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	result := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || path == root {
			return err
		}
		relative, _ := filepath.Rel(root, path)
		if entry.Type()&os.ModeSymlink != 0 {
			target, err := os.Readlink(path)
			result[relative] = "link:" + target
			return err
		}
		if entry.IsDir() {
			result[relative] = "directory"
			return nil
		}
		content, err := os.ReadFile(path)
		result[relative] = string(content)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

// req-agent-guidance-install AC-2.7/2.10: unresolved input never leaks into owned guidance or reports.
func TestRepoInitConnectionVerification(t *testing.T) {
	root := t.TempDir()
	mustGit(t, root, "init", "-b", "main")
	mustGit(t, root, "remote", "add", "origin", "git@github.com:Example/Repo.git")
	for _, name := range []string{"verified", "default", "no source", "no workspace", "no token", "config error", "unavailable", "mismatch", "ambiguous", "unregistered", "unsafe name", "unsafe base", "unsafe workspace", "token in label", "noncanonical endpoint"} {
		t.Run(name, func(t *testing.T) {
			c := &client{base: "https://conveyor.example.com", workspace: "demo", token: "secret-value", resolved: resolvedClientConfig{Server: resolvedValue{Source: "environment"}}}
			record := config.VersionedDocument{Document: config.WorkspaceDocument{Workspace: "demo", Repos: []config.Repo{{Name: "example", Base: "main", URL: "https://credential@github.com/example/repo"}}}}
			var lookupErr error
			switch name {
			case "default":
				c.resolved.Server.Source = "default"
			case "no source":
				c.resolved.Server.Source = ""
			case "no workspace":
				c.workspace = ""
			case "no token":
				c.token = ""
			case "config error":
				c.configErr = errors.New("secret-value raw config error")
			case "unavailable":
				lookupErr = errors.New("secret-value raw lookup error")
			case "mismatch":
				record.Document.Workspace = "other"
			case "ambiguous":
				record.Document.Repos = append(record.Document.Repos, record.Document.Repos[0])
			case "unregistered":
				record.Document.Repos = nil
			case "unsafe name":
				record.Document.Repos[0].Name = "bad`label"
			case "unsafe base":
				record.Document.Repos[0].Base = "bad\nbranch"
			case "unsafe workspace":
				c.workspace = "demo'; echo injected"
			case "noncanonical endpoint":
				c.base = "https://conveyor.example.com/mcp"
			case "token in label":
				record.Document.Repos[0].Name = c.token
			}
			got := repoInitConnection(t.Context(), root, c, func() (config.VersionedDocument, error) { return record, lookupErr })
			if name == "verified" {
				if got != (repoInitContext{Server: "https://conveyor.example.com", Workspace: "demo", Name: "example", Base: "main"}) {
					t.Fatalf("context = %+v", got)
				}
			} else if got != unresolvedRepoInitContext() {
				t.Fatalf("unverified context = %+v", got)
			}
			rendered, err := renderRepoInit("v1", got.Name, got.Base, got)
			if err != nil {
				t.Fatal(err)
			}
			for _, secret := range []string{"secret-value", "credential@", "raw lookup error", "raw config error", "injected"} {
				if strings.Contains(string(rendered), secret) {
					t.Fatalf("guidance leaked %q", secret)
				}
			}
		})
	}
}

func TestRepoInitPortableServer(t *testing.T) {
	for _, value := range []string{"http://localhost:8080", "http://LOCALHOST./", "http://foo.localhost", "http://127.0.0.2", "http://[::1]", "http://[::1%25lo]", "http://0.0.0.0", "https://user:secret@example.com", "https://example.com?token=secret", "https://example.com?", "https://example.com#", "https://example.com/#secret", "https://example.com/%0a", "https://example.com/%27", "https://example.com/`injected`", "https://example.com/$(cmd)", "https://example.com/\n", "file:///tmp/local", "not-a-url", ""} {
		if got, ok := repoInitServer(value); ok {
			t.Errorf("accepted %q as %q", value, got)
		}
	}
	for _, value := range []string{"https://conveyor.example.com", "https://other.example.com:8443/factory"} {
		if got, ok := repoInitServer(value + "/mcp/"); !ok || got != value {
			t.Errorf("canonical %q = %q, %v", value, got, ok)
		}
	}
}

func TestRepoInitVerifiedRefresh(t *testing.T) {
	first := repoInitContext{Server: "https://conveyor.example.com", Workspace: "demo", Name: "example", Base: "main"}
	second := repoInitContext{Server: "https://factory.example.org:8443/team", Workspace: "other", Name: "another", Base: "trunk"}
	for _, form := range []string{"agents only", "symlink", "regular", "reverse", "agents only guidance-only", "symlink guidance-only", "reverse guidance-only"} {
		t.Run(form, func(t *testing.T) {
			root := t.TempDir()
			old := "<!-- conveyor:repo-init owner=v1 version=v0 -->\nOld guidance without context.\n<!-- /conveyor:repo-init -->"
			writeRepoFixture(t, root, "AGENTS.md", "Before\n"+old+"\nAfter")
			if form == "regular" {
				writeRepoFixture(t, root, "CLAUDE.md", "Claude before\n"+old+"\nClaude after")
			}
			if strings.HasPrefix(form, "symlink") {
				if err := os.Symlink("AGENTS.md", filepath.Join(root, "CLAUDE.md")); err != nil {
					t.Fatal(err)
				}
			}
			files := []string{"AGENTS.md", "CLAUDE.md"}
			if strings.HasPrefix(form, "agents only") {
				// req-agent-guidance-install AC-2.1 v2: an AGENTS.md-only checkout stays that way.
				files = files[:1]
				defer func() {
					if _, err := os.Lstat(filepath.Join(root, "CLAUDE.md")); !os.IsNotExist(err) {
						t.Errorf("agents-only refresh created CLAUDE.md: %v", err)
					}
				}()
			}
			if strings.HasPrefix(form, "reverse") {
				if err := os.Rename(filepath.Join(root, "AGENTS.md"), filepath.Join(root, "CLAUDE.md")); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("./CLAUDE.md", filepath.Join(root, "AGENTS.md")); err != nil {
					t.Fatal(err)
				}
			}
			run := func(version string, c repoInitContext) string {
				t.Helper()
				var out bytes.Buffer
				if err := prepareRepositoryWithOptions(root, version, c.Name, c.Base, &out, repoInitOptions{guidanceOnly: strings.Contains(form, "guidance-only")}, installEmbeddedSkillsForDestinationsWithForce, c); err != nil {
					t.Fatal(err)
				}
				return out.String()
			}
			repoInitFileLines(t, run("v1", first), "repo\tcontext verified\thttps://conveyor.example.com workspace demo")
			snapshot := repoFixtureSnapshot(t, root)
			run("v1", first)
			if !reflect.DeepEqual(snapshot, repoFixtureSnapshot(t, root)) {
				t.Fatal("verified rerun changed files")
			}
			report := run("v2", unresolvedRepoInitContext())
			for _, file := range files {
				if repoFixtureSnapshot(t, root)[file] != snapshot[file] {
					t.Fatalf("unavailable refresh changed %s", file)
				}
			}
			repoInitFileLines(t, report, "repo\tcontext retained without reverification\tprior verified guidance")
			repoInitFileLines(t, run("v2", second), "repo\tcontext verified\thttps://factory.example.org:8443/team workspace other")
			for _, file := range files {
				data, err := os.ReadFile(filepath.Join(root, file))
				if err != nil {
					t.Fatal(err)
				}
				text := string(data)
				for _, want := range []string{second.Server, "Workspace: `other`", "--server '" + second.Server + "' --workspace 'other'", "native MCP", "failed endpoint", "SSH configuration"} {
					if !strings.Contains(text, want) {
						t.Errorf("%s missing %q", file, want)
					}
				}
				if strings.Contains(text, first.Server) {
					t.Error("stale endpoint")
				}
			}
			content, _ := os.ReadFile(filepath.Join(root, "AGENTS.md"))
			if !strings.HasPrefix(string(content), "Before\n") || !strings.HasSuffix(string(content), "\nAfter") {
				t.Fatal("outside text changed")
			}
		})
	}
}

func TestRepoInitPriorContextRefusalBeforeWrites(t *testing.T) {
	c := repoInitContext{Server: "https://conveyor.example.com", Workspace: "demo", Name: "example", Base: "main"}
	section, err := renderRepoInit("v1", c.Name, c.Base, c)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"conflict", "malformed", "unsafe", "duplicate"} {
		for _, fresh := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/fresh=%v", name, fresh), func(t *testing.T) {
				root := t.TempDir()
				writeRepoFixture(t, root, "AGENTS.md", string(section))
				other := string(section)
				switch name {
				case "conflict":
					other = strings.ReplaceAll(other, "Workspace: `demo`", "Workspace: `other`")
				case "malformed":
					other = strings.ReplaceAll(other, "Workspace: `demo`", "Workspace: demo")
				case "unsafe":
					other = strings.ReplaceAll(other, c.Server, "http://localhost:8080")
				case "duplicate":
					other = strings.ReplaceAll(other, "## Conveyor factory work", "Server: `https://elsewhere.example.com`. Workspace: `demo`.\n## Conveyor factory work")
				}
				writeRepoFixture(t, root, "CLAUDE.md", other)
				before := repoFixtureSnapshot(t, root)
				input := unresolvedRepoInitContext()
				if fresh {
					input = c
				}
				err := prepareRepositoryWithInstaller(root, "v2", input.Name, input.Base, io.Discard, installEmbeddedSkillsForDestinationsWithForce, input)
				if err == nil {
					t.Fatal("accepted invalid prior context")
				}
				if !reflect.DeepEqual(before, repoFixtureSnapshot(t, root)) {
					t.Fatal("refusal wrote files")
				}
			})
		}
	}
}

type repoInitTransport func(*http.Request) (*http.Response, error)

func (f repoInitTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRepoInitCommandManualAndDispatchedParity(t *testing.T) {
	oldHTTP := http.DefaultClient
	http.DefaultClient = &http.Client{Transport: repoInitTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != "GET" || r.URL.Path != "/v1/workspace/config" || r.Header.Get("Authorization") != "Bearer fixture-secret" {
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		workspace := r.Header.Get("X-Workspace-ID")
		if (r.URL.Host == "one.example.com" && workspace != "one") || (r.URL.Host == "two.example.com" && workspace != "two") {
			t.Fatal("server/workspace mismatch")
		}
		data, _ := json.Marshal(config.VersionedDocument{Document: config.WorkspaceDocument{Workspace: workspace, Repos: []config.Repo{{Name: "example", Base: "main", URL: "https://github.com/example/repo"}}}})
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(data)), Header: make(http.Header)}, nil
	})}
	t.Cleanup(func() { http.DefaultClient = oldHTTP })
	oldServer, oldWorkspace, oldSE, oldWE := serverFlag, workspaceFlag, serverFlagExplicit, workspaceFlagExplicit
	t.Cleanup(func() {
		serverFlag, workspaceFlag, serverFlagExplicit, workspaceFlagExplicit = oldServer, oldWorkspace, oldSE, oldWE
	})
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("CONVEYOR_API_TOKEN", "fixture-secret")
	for _, workspace := range []string{"one", "two"} {
		var outputs []string
		for _, manual := range []bool{true, false} {
			root := t.TempDir()
			mustGit(t, root, "init", "-b", "main")
			mustGit(t, root, "remote", "add", "origin", "git@github.com:example/repo.git")
			t.Chdir(root)
			endpoint := "https://" + workspace + ".example.com"
			// Worker environment transport carries /mcp; CLI canonicalizes to the same base.
			t.Setenv("CONVEYOR_ADDR", endpoint+"/mcp")
			t.Setenv("CONVEYOR_WORKSPACE", workspace)
			serverFlag, workspaceFlag, serverFlagExplicit, workspaceFlagExplicit = "", "", false, false
			if manual {
				serverFlag, workspaceFlag, serverFlagExplicit, workspaceFlagExplicit = endpoint, workspace, true, true
			}
			command := repoCmd()
			command.SetArgs([]string{"init"})
			var out bytes.Buffer
			command.SetOut(&out)
			if err := command.Execute(); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(filepath.Join(root, "AGENTS.md"))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(data), "Server: `"+endpoint+"`. Workspace: `"+workspace+"`.") {
				t.Fatalf("unverified guidance: %s", data)
			}
			if strings.Contains(string(data)+out.String(), "fixture-secret") {
				t.Fatal("credential leaked")
			}
			outputs = append(outputs, string(data))
		}
		if outputs[0] != outputs[1] {
			t.Fatal("manual and dispatched guidance differ")
		}
	}
}

// Explicit semantic checks supplement, never replace, the complete byte snapshot.
func repoInitGitState(t *testing.T, root string) map[string]string {
	t.Helper()
	commands := map[string][]string{
		"HEAD":                         {"rev-parse", "HEAD"},
		"branch":                       {"symbolic-ref", "HEAD"},
		"worktrees":                    {"worktree", "list", "--porcelain"},
		"refs including push tracking": {"show-ref"},
		"remotes":                      {"remote", "-v"},
		"config":                       {"config", "--local", "--null", "--list"},
		"index":                        {"ls-files", "--stage", "--debug"},
		"staged":                       {"diff", "--cached", "--raw"},
	}
	state := map[string]string{}
	for name, args := range commands {
		state[name] = mustGitOutput(t, root, args...)
	}
	return state
}

func assertRepoInitSnapshot(t *testing.T, before, after map[string]string) {
	t.Helper()
	for path, old := range before {
		if value, exists := after[path]; !exists || value != old {
			t.Errorf("Git snapshot changed or removed %s", path)
		}
	}
	for path := range after {
		if _, exists := before[path]; !exists {
			t.Errorf("Git snapshot added %s", path)
		}
	}
}

func TestRepoInitRetainedContextMissingPeer(t *testing.T) {
	c := repoInitContext{Server: "https://conveyor.example.com", Workspace: "demo", Name: "example", Base: "main"}
	section, err := renderRepoInit("v1", c.Name, c.Base, c)
	if err != nil {
		t.Fatal(err)
	}
	for _, existing := range []string{"AGENTS.md", "CLAUDE.md"} {
		t.Run(existing, func(t *testing.T) {
			root := t.TempDir()
			writeRepoFixture(t, root, existing, string(section))
			var out bytes.Buffer
			missing := unresolvedRepoInitContext()
			if err := prepareRepositoryWithInstaller(root, "v1", missing.Name, missing.Base, &out, installEmbeddedSkillsForDestinationsWithForce, missing); err != nil {
				t.Fatal(err)
			}
			// req-agent-guidance-install AC-2.1 v2: a lone AGENTS.md gains no
			// CLAUDE.md; a lone CLAUDE.md gains AGENTS.md -> CLAUDE.md.
			want := map[string]string{existing: "unchanged"}
			if existing == "CLAUDE.md" {
				want["AGENTS.md"] = "written"
				if target, err := os.Readlink(filepath.Join(root, "AGENTS.md")); err != nil || target != "CLAUDE.md" {
					t.Fatalf("AGENTS.md link = %q, %v", target, err)
				}
			} else if _, err := os.Lstat(filepath.Join(root, "CLAUDE.md")); !os.IsNotExist(err) {
				t.Fatalf("created CLAUDE.md: %v", err)
			}
			repoInitFileLines(t, out.String(), "repo\tcontext retained without reverification\tprior verified guidance")
			for name := range want {
				content, err := os.ReadFile(filepath.Join(root, name))
				if err != nil || !bytes.Equal(content, section) {
					t.Fatalf("retained %s: %v", name, err)
				}
			}
			if got := repoInitGuidanceReport(t, root, out.String()); !reflect.DeepEqual(got, want) {
				t.Fatalf("guidance report = %v, want %v\n%s", got, want, out.String())
			}
		})
	}
}

func TestRepoInitGuidanceOnlySourceWrappers(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	mustGit(t, root, "init", "-b", "main")
	writeRepoFixture(t, root, "CLAUDE.md", "Maintained instructions\n")
	if err := os.Chmod(filepath.Join(root, "CLAUDE.md"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("CLAUDE.md", filepath.Join(root, "AGENTS.md")); err != nil {
		t.Fatal(err)
	}
	writeRepoFixture(t, root, ".claude/skills/conveyor-work/SKILL.md", "Maintained source wrapper\n")
	if err := os.Chmod(filepath.Join(root, ".claude/skills/conveyor-work/SKILL.md"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeRepoFixture(t, root, ".agents/skills/conveyor-work/SKILL.md", "Maintained Antigravity skill\n")
	before := repoFixtureSnapshot(t, root)
	if err := prepareRepository(root, "v1", "example", "main", io.Discard); err == nil {
		t.Fatal("full installation accepted unowned source")
	}
	assertRepoInitSnapshot(t, before, repoFixtureSnapshot(t, root))
	for run := 0; run < 2; run++ {
		command := repoCmd()
		command.SetArgs([]string{"init", "--guidance-only"})
		var out bytes.Buffer
		command.SetOut(&out)
		if err := command.Execute(); err != nil {
			t.Fatal(err)
		}
		if len(repoInitFileLines(t, out.String(), "repo\tcontext unresolved\tno verified server and workspace")) != 2 || strings.Contains(out.String(), "skills") {
			t.Fatalf("unexpected reports: %s", out.String())
		}
		after := repoFixtureSnapshot(t, root)
		if run == 1 {
			assertRepoInitSnapshot(t, before, after)
		}
		delete(after, "CLAUDE.md")
		for path, value := range before {
			if path != "CLAUDE.md" && after[path] != value {
				t.Fatalf("changed %s", path)
			}
		}
		if len(after) != len(before)-1 {
			t.Fatal("created unexpected files")
		}
		info, err := os.Stat(filepath.Join(root, "CLAUDE.md"))
		if err != nil || info.Mode().Perm() != 0o640 {
			t.Fatal("target permissions changed")
		}
		// Guidance-only mode leaves the existing Antigravity skill file as it
		// was and creates no missing one (AC-2.3).
		if content, err := os.ReadFile(filepath.Join(root, ".agents/skills/conveyor-work/SKILL.md")); err != nil || string(content) != "Maintained Antigravity skill\n" {
			t.Fatalf("guidance-only changed the Antigravity skill: %q %v", content, err)
		}
		if entries, err := os.ReadDir(filepath.Join(root, ".agents/skills")); err != nil || len(entries) != 1 || entries[0].Name() != "conveyor-work" {
			t.Fatalf("guidance-only created Antigravity skills: %v %v", entries, err)
		}
		before = repoFixtureSnapshot(t, root)
	}
}

func TestRepoInitUnsafeGuidancePairs(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		for _, only := range []bool{false, true} {
			for _, kind := range []string{"dangling", "cycle", "indirect", "escaping", "unrelated", "directory", "traversal"} {
				t.Run(fmt.Sprintf("reverse=%v/only=%v/%s", reverse, only, kind), func(t *testing.T) {
					root := t.TempDir()
					link, target := "CLAUDE.md", "AGENTS.md"
					if reverse {
						link, target = target, link
					}
					writeRepoFixture(t, root, target, "Keep rules")
					destination := target
					switch kind {
					case "dangling":
						if err := os.Remove(filepath.Join(root, target)); err != nil {
							t.Fatal(err)
						}
					case "cycle":
						if err := os.Remove(filepath.Join(root, target)); err != nil {
							t.Fatal(err)
						}
						if err := os.Symlink(link, filepath.Join(root, target)); err != nil {
							t.Fatal(err)
						}
					case "indirect":
						if err := os.Symlink(target, filepath.Join(root, "indirect")); err != nil {
							t.Fatal(err)
						}
						destination = "indirect"
					case "escaping":
						external := t.TempDir()
						writeRepoFixture(t, external, "rules", "External")
						destination = filepath.Join(external, "rules")
					case "unrelated":
						writeRepoFixture(t, root, "other", "Other")
						destination = "other"
					case "directory":
						if err := os.Remove(filepath.Join(root, target)); err != nil {
							t.Fatal(err)
						}
						if err := os.Mkdir(filepath.Join(root, target), 0o755); err != nil {
							t.Fatal(err)
						}
					case "traversal":
						destination = "nested/../" + target
					}
					if err := os.Symlink(destination, filepath.Join(root, link)); err != nil {
						t.Fatal(err)
					}
					before := repoFixtureSnapshot(t, root)
					if err := prepareRepositoryWithOptions(root, "v1", "example", "main", io.Discard, repoInitOptions{guidanceOnly: only}, installEmbeddedSkillsForDestinationsWithForce); err == nil {
						t.Fatal("accepted unsafe link")
					}
					assertRepoInitSnapshot(t, before, repoFixtureSnapshot(t, root))
				})
			}
		}
	}
}

func TestRepoInitGuidancePublicationFailure(t *testing.T) {
	for _, form := range []string{"regular", "forward", "reverse", "agents only", "claude only"} {
		for _, only := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/only=%v", form, only), func(t *testing.T) {
				root := t.TempDir()
				writeRepoFixture(t, root, "AGENTS.md", "Operator text")
				if form == "claude only" {
					if err := os.Rename(filepath.Join(root, "AGENTS.md"), filepath.Join(root, "CLAUDE.md")); err != nil {
						t.Fatal(err)
					}
				} else if form == "regular" {
					writeRepoFixture(t, root, "CLAUDE.md", "Other text")
				} else if form == "forward" {
					if err := os.Symlink("AGENTS.md", filepath.Join(root, "CLAUDE.md")); err != nil {
						t.Fatal(err)
					}
				} else if form == "reverse" {
					if err := os.Rename(filepath.Join(root, "AGENTS.md"), filepath.Join(root, "CLAUDE.md")); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink("CLAUDE.md", filepath.Join(root, "AGENTS.md")); err != nil {
						t.Fatal(err)
					}
				}
				before := repoFixtureSnapshot(t, root)
				calls := 0
				options := repoInitOptions{guidanceOnly: only, rename: func(from, to string) error {
					calls++
					if form != "regular" || calls == 2 {
						return errors.New("injected publication failure")
					}
					return os.Rename(from, to)
				}}
				err := prepareRepositoryWithOptions(root, "v1", "example", "main", io.Discard, options, installEmbeddedSkillsForDestinationsWithForce)
				if err == nil || !strings.Contains(err.Error(), "injected") {
					t.Fatalf("error = %v", err)
				}
				assertRepoInitSnapshot(t, before, repoFixtureSnapshot(t, root))
			})
		}
	}
}

// req-agent-guidance-install AC-2.1 v2, AC-2.11: when a lone regular CLAUDE.md
// fails to publish after this run created AGENTS.md -> CLAUDE.md, rollback
// removes the new link and leaves CLAUDE.md and its mode as they were.
func TestRepoInitRollbackRemovesCreatedAgentsLink(t *testing.T) {
	for _, only := range []bool{false, true} {
		t.Run(fmt.Sprintf("only=%v", only), func(t *testing.T) {
			root := t.TempDir()
			writeRepoFixture(t, root, "CLAUDE.md", "Operator text")
			if err := os.Chmod(filepath.Join(root, "CLAUDE.md"), 0o640); err != nil {
				t.Fatal(err)
			}
			before := repoFixtureSnapshot(t, root)
			linked := false
			options := repoInitOptions{guidanceOnly: only, rename: func(from, to string) error {
				if to != filepath.Join(root, "CLAUDE.md") {
					t.Fatalf("published %s", to)
				}
				target, err := os.Readlink(filepath.Join(root, "AGENTS.md"))
				linked = err == nil && target == "CLAUDE.md"
				return errors.New("injected publication failure")
			}}
			var out bytes.Buffer
			err := prepareRepositoryWithOptions(root, "v1", "example", "main", &out, options, installEmbeddedSkillsForDestinationsWithForce)
			if err == nil || !strings.Contains(err.Error(), "injected") {
				t.Fatalf("error = %v", err)
			}
			if !linked {
				t.Fatal("AGENTS.md -> CLAUDE.md was not created before the failed CLAUDE.md write")
			}
			if _, err := os.Lstat(filepath.Join(root, "AGENTS.md")); !os.IsNotExist(err) {
				t.Fatalf("rollback left AGENTS.md: %v", err)
			}
			assertRepoInitSnapshot(t, before, repoFixtureSnapshot(t, root))
			if info, err := os.Stat(filepath.Join(root, "CLAUDE.md")); err != nil || info.Mode().Perm() != 0o640 {
				t.Fatalf("CLAUDE.md mode = %v, %v", info, err)
			}
			if !strings.Contains(out.String(), "repo\trefused\t"+filepath.Join(root, "CLAUDE.md")) {
				t.Fatalf("missing refusal report: %s", out.String())
			}
		})
	}
}

func TestRepoInitGuidanceOnlySkipsInstallerAndWritesTargetOnce(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		for _, spelling := range []string{"relative", "dot", "absolute"} {
			t.Run(fmt.Sprintf("reverse=%v/%s", reverse, spelling), func(t *testing.T) {
				root := t.TempDir()
				link, target := "CLAUDE.md", "AGENTS.md"
				if reverse {
					link, target = target, link
				}
				writeRepoFixture(t, root, target, "Operator rules")
				destination := target
				if spelling == "dot" {
					destination = "./" + target
				}
				if spelling == "absolute" {
					destination = filepath.Join(root, target)
				}
				if err := os.Symlink(destination, filepath.Join(root, link)); err != nil {
					t.Fatal(err)
				}
				// Even unsafe skill roots must be uninspected in explicit guidance-only mode.
				if err := os.Symlink("missing", filepath.Join(root, ".claude")); err != nil {
					t.Fatal(err)
				}
				writes := 0
				options := repoInitOptions{guidanceOnly: true, rename: func(from, to string) error {
					writes++
					if to != filepath.Join(root, target) {
						t.Fatalf("wrote %s", to)
					}
					return os.Rename(from, to)
				}}
				installer := func(string, []skillDestination, string, bool) ([]skillInstallFile, []skillInstallReport, error) {
					t.Fatal("called skill installer")
					return nil, nil, nil
				}
				var out bytes.Buffer
				if err := prepareRepositoryWithOptions(root, "v1", "example", "main", &out, options, installer); err != nil {
					t.Fatal(err)
				}
				if writes != 1 {
					t.Fatalf("writes = %d", writes)
				}
				if got, err := os.Readlink(filepath.Join(root, link)); err != nil || got != destination {
					t.Fatalf("link changed: %q %v", got, err)
				}
				for _, name := range []string{link, target} {
					if !strings.Contains(out.String(), "repo\tupdated\t"+filepath.Join(root, name)) {
						t.Fatalf("wrong logical report: %s", out.String())
					}
				}
			})
		}
	}
}

func TestRepoInitPreservedLinkPreimage(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		root := t.TempDir()
		link, target := "CLAUDE.md", "AGENTS.md"
		if reverse {
			link, target = target, link
		}
		writeRepoFixture(t, root, target, "Operator rules")
		if err := os.Symlink(target, filepath.Join(root, link)); err != nil {
			t.Fatal(err)
		}
		installer := func(string, []skillDestination, string, bool) ([]skillInstallFile, []skillInstallReport, error) {
			if err := os.Remove(filepath.Join(root, link)); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("./"+target, filepath.Join(root, link)); err != nil {
				t.Fatal(err)
			}
			return nil, nil, nil
		}
		err := prepareRepositoryWithInstaller(root, "v1", "example", "main", io.Discard, installer)
		if err == nil || !strings.Contains(err.Error(), "changed during preparation") {
			t.Fatalf("error = %v", err)
		}
		content, err := os.ReadFile(filepath.Join(root, target))
		if err != nil || string(content) != "Operator rules" {
			t.Fatal("published after link changed")
		}
	}
}

// component-cli-onboarding invariant 43: the plan tier line leaves the planning and
// filing playbooks that full installation copies, and guidance-only
// installation writes only root guidance, which carries no tier text, so its
// output is unchanged by the removal.
func TestRepoInitGuidanceOnlyAndPlaybooksCarryNoPlanTierRule(t *testing.T) {
	for _, asset := range []string{"skills_assets/conveyor-plan/conveyor-planning.md", "skills_assets/conveyor-file-tasks/conveyor-task-filing.md"} {
		content, err := embeddedSkills.ReadFile(asset)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(content), "Risk tier: <low|medium|high>") || !strings.Contains(string(content), "risk tier") {
			t.Fatalf("%s still states the plan tier line, or no longer says a plan states none", asset)
		}
	}
	root := t.TempDir()
	t.Chdir(root)
	mustGit(t, root, "init", "-b", "main")
	command := repoCmd()
	command.SetArgs([]string{"init", "--guidance-only"})
	var out bytes.Buffer
	command.SetOut(&out)
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	written := []string{}
	for path, content := range repoFixtureSnapshot(t, root) {
		if path == ".git" || strings.HasPrefix(path, ".git/") {
			continue
		}
		written = append(written, path)
		if strings.Contains(content, "Risk tier") {
			t.Fatalf("%s carries plan tier text", path)
		}
	}
	if len(written) != 1 || written[0] != "AGENTS.md" {
		t.Fatalf("guidance-only wrote %v, want root guidance only", written)
	}
}

// Full `conveyor repo init` installs the conveyor-plan skill with its
// direct-push guidance, and guidance-only init installs no skill
// (req-local-planning AC-4.3, AC-4.4; DEC-162(4); component-cli-onboarding
// invariant 31).
func TestRepoInitInstallsConveyorPlanDirectPush(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	mustGit(t, root, "init", "-b", "main")
	guidance := repoCmd()
	guidance.SetArgs([]string{"init", "--guidance-only"})
	guidance.SetOut(&bytes.Buffer{})
	if err := guidance.Execute(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, ".claude", "skills", "conveyor-plan")); !os.IsNotExist(err) {
		t.Fatalf("guidance-only init installed the conveyor-plan skill: %v", err)
	}
	full := repoCmd()
	full.SetArgs([]string{"init"})
	var out bytes.Buffer
	full.SetOut(&out)
	if err := full.Execute(); err != nil {
		t.Fatalf("repo init: %v\n%s", err, out.String())
	}
	for _, name := range []string{"SKILL.md", "conveyor-planning.md"} {
		content, err := os.ReadFile(filepath.Join(root, ".claude", "skills", "conveyor-plan", name))
		if err != nil {
			t.Fatal(err)
		}
		assertConveyorPlanDirectPush(t, "repo init", name, content)
	}
}

// Full `conveyor repo init` writes every embedded skill under the Antigravity
// project root .agents/skills even when no `agy` binary is on PATH, and a
// rerun reports every one unchanged (req-agent-guidance-install AC-2.3,
// AC-2.4; component-cli-onboarding "Public surfaces").
func TestRepoInitWritesAntigravityProjectRootWithoutAgy(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	mustGit(t, root, "init", "-b", "main")
	// repo init still runs git, so PATH holds a link to git and no agent
	// binary.
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skipf("git is not installed: %v", err)
	}
	bin := t.TempDir()
	if err := os.Symlink(gitPath, filepath.Join(bin, "git")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	if _, err := exec.LookPath("agy"); err == nil {
		t.Fatal("agy is still on PATH")
	}
	antigravityRoot := filepath.Join(root, ".agents", "skills")
	for run, status := range []string{"written", "unchanged"} {
		command := repoCmd()
		command.SetArgs([]string{"init"})
		var out bytes.Buffer
		command.SetOut(&out)
		command.SetErr(&out)
		if err := command.Execute(); err != nil {
			t.Fatalf("repo init run %d: %v\n%s", run+1, err, out.String())
		}
		for _, asset := range embeddedSkillManifest {
			installed := filepath.Join(antigravityRoot, filepath.FromSlash(asset.relative))
			if strings.Count(out.String(), "antigravity\t"+status+"\t"+installed+"\n") != 1 {
				t.Errorf("repo init run %d did not report %s %s:\n%s", run+1, installed, status, out.String())
			}
			want, err := renderEmbeddedSkill(asset, releaseinfo.Version)
			if err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(installed)
			if err != nil || !bytes.Equal(want, got) {
				t.Fatalf("antigravity %s differs from the embedded skill: %v", asset.relative, err)
			}
		}
	}
	if entries, err := os.ReadDir(filepath.Join(root, ".agents")); err != nil || len(entries) != 1 || entries[0].Name() != "skills" {
		t.Fatalf("repo init wrote %v under .agents, want only skills: %v", entries, err)
	}
}

// `conveyor repo init` run in an empty repository writes work and
// coordination playbooks that hold the risk agent rules for every supported
// tool (req-agent-skills AC-3.16; req-agent-coordination AC-1.2;
// component-cli-onboarding invariant 43).
func TestRepoInitIntoEmptyDirectoryWritesRiskAgentRules(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	// repo init reports paths under the resolved root, so resolve a
	// symlinked temporary directory, such as /var on macOS, first.
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
		t.Fatalf("root is not empty: %v %v", entries, err)
	}
	t.Chdir(root)
	mustGit(t, root, "init", "-b", "main")
	command := repoCmd()
	command.SetArgs([]string{"init"})
	var out bytes.Buffer
	command.SetOut(&out)
	command.SetErr(&out)
	if err := command.Execute(); err != nil {
		t.Fatalf("repo init: %v\n%s", err, out.String())
	}
	destinations := skillDestinations(root, supportedSkillTools, true)
	checkEverySkillDestination(t, root, destinations, true)
	for _, destination := range destinations {
		for file := range riskAgentRules {
			installed := filepath.Join(destination.root, filepath.FromSlash(file))
			if !strings.Contains(out.String(), destination.tool.name+"\twritten\t"+installed) {
				t.Errorf("repo init did not report %s for %s:\n%s", installed, destination.tool.name, out.String())
			}
		}
		checkRiskAgentRules(t, "repo init "+destination.tool.name, destination.root)
	}
}

const (
	repoInitTestToken  = "tok-5d1f-private"
	repoInitTestServer = "https://conveyor.example.com/team"
	repoInitTestRaw    = "raw lookup text 7731"
)

// repoInitLeaks returns each private text that an output holds.
func repoInitLeaks(text string) []string {
	var found []string
	for _, private := range []string{repoInitTestToken, "/credentials.json", "auth token", repoInitTestRaw, "userinfo-name"} {
		if strings.Contains(text, private) {
			found = append(found, private)
		}
	}
	return found
}

// repoInitDisk maps every path below root to its type, permissions and bytes or
// link target. It covers .git, so a changed ref, index or config also shows.
func repoInitDisk(t *testing.T, root string) map[string]string {
	t.Helper()
	disk := map[string]string{}
	for path, content := range repoFixtureSnapshot(t, root) {
		info, err := os.Lstat(filepath.Join(root, path))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			disk[path] = content
			continue
		}
		disk[path] = info.Mode().String() + " " + content
	}
	return disk
}

func requireRepoInitDisk(t *testing.T, when string, want, got map[string]string) {
	t.Helper()
	short := func(value string) string {
		if len(value) > 90 {
			return value[:90] + "..."
		}
		return value
	}
	for path, content := range want {
		if value, exists := got[path]; !exists {
			t.Errorf("%s: %s is gone", when, path)
		} else if value != content {
			t.Errorf("%s: %s = %q, want %q", when, path, short(value), short(content))
		}
	}
	for path, content := range got {
		if _, exists := want[path]; !exists {
			t.Errorf("%s: %s is left behind: %q", when, path, short(content))
		}
	}
}

// repoInitProbe keeps the output and the disk as it was when the first line was
// printed, which shows what had finished by then.
type repoInitProbe struct {
	bytes.Buffer
	t    *testing.T
	root string
	disk map[string]string
}

func (probe *repoInitProbe) Write(data []byte) (int, error) {
	if probe.disk == nil && probe.root != "" {
		probe.disk = repoInitDisk(probe.t, probe.root)
	}
	return probe.Buffer.Write(data)
}

type repoInitFixture struct {
	root, outside  string
	state, version string
	connection     repoInitContext
	options        repoInitOptions
	install        repoSkillInstaller
	installs       int
	skillRenamed   func(staged string)

	// What a refused run must show. An empty target means the root.
	tool, target string
	incomplete   bool
	wantInstalls int
	messages     []string
	// changed edits the disk from before the run into the disk it must leave.
	changed func(disk map[string]string)
	verify  func()
}

func (f *repoInitFixture) path(relative string) string {
	return filepath.Join(f.root, filepath.FromSlash(relative))
}

func repoInitTestSection(t *testing.T, workspace string) string {
	t.Helper()
	c := repoInitContext{Server: "https://prior.example.com", Workspace: workspace, Name: "example", Base: "main"}
	section, err := renderRepoInit("v1.0.0", c.Name, c.Base, c)
	if err != nil {
		t.Fatal(err)
	}
	return string(section)
}

func repoInitChmod(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

// newRepoInitFixture makes a checkout with a real origin and reads its context
// through repoInitConnection. A lone fixture holds CLAUDE.md only.
func newRepoInitFixture(t *testing.T, git, state string, lone bool) *repoInitFixture {
	t.Helper()
	f := &repoInitFixture{root: t.TempDir(), outside: t.TempDir(), state: state, version: "v2.0.0", tool: "repo"}
	if err := os.CopyFS(f.root, os.DirFS(git)); err != nil {
		t.Fatal(err)
	}
	first := "Operator rules\n"
	if state == "retained" {
		first = "Before\n" + repoInitTestSection(t, "prior") + "After\n"
	}
	if lone {
		writeRepoFixture(t, f.root, "CLAUDE.md", first)
	} else {
		writeRepoFixture(t, f.root, "AGENTS.md", first)
		repoInitChmod(t, f.path("AGENTS.md"), 0o600)
		writeRepoFixture(t, f.root, "CLAUDE.md", "Claude rules\n")
	}
	repoInitChmod(t, f.path("CLAUDE.md"), 0o640)
	lookups := 0
	c := &client{base: repoInitTestServer, workspace: "demo", token: repoInitTestToken, resolved: resolvedClientConfig{Server: resolvedValue{Source: "flag"}}}
	f.connection = repoInitConnection(t.Context(), f.root, c, func() (config.VersionedDocument, error) {
		lookups++
		if state != "verified" {
			return config.VersionedDocument{}, errors.New(repoInitTestRaw + " " + repoInitTestToken + " /home/me/credentials.json conveyor auth token")
		}
		return config.VersionedDocument{Document: config.WorkspaceDocument{Workspace: "demo", Repos: []config.Repo{{Name: "example", Base: "trunk", URL: "https://github.com/example/repo"}}}}, nil
	})
	if lookups != 1 {
		t.Fatalf("lookups = %d, want 1", lookups)
	}
	f.install = installEmbeddedSkillsForDestinationsWithForce
	return f
}

func (f *repoInitFixture) run(t *testing.T, only bool) (*repoInitProbe, error) {
	t.Helper()
	probe := &repoInitProbe{t: t, root: f.root}
	f.options.guidanceOnly = only
	install := func(root string, destinations []skillDestination, version string, force bool) ([]skillInstallFile, []skillInstallReport, error) {
		f.installs++
		return f.install(root, destinations, version, force)
	}
	err := prepareRepositoryWithOptions(f.root, f.version, f.connection.Name, f.connection.Base, probe, f.options, install, f.connection)
	return probe, err
}

var repoInitTestLines = map[string][2]string{
	"verified":   {"repo\tcontext verified", "\thttps://conveyor.example.com/team workspace demo"},
	"unresolved": {"repo\tcontext unresolved", "\tno verified server and workspace"},
	"retained":   {"repo\tcontext retained without reverification", "\tprior verified guidance"},
}

// requireSuccess runs the fixture and checks its whole report and its guidance.
func (f *repoInitFixture) requireSuccess(t *testing.T, only bool) {
	t.Helper()
	probe, err := f.run(t, only)
	if err != nil {
		t.Fatalf("run failed: %v\n%s", err, probe)
	}
	if found := repoInitLeaks(probe.String()); found != nil {
		t.Errorf("the report holds %q:\n%s", found, probe)
	}
	line := repoInitTestLines[f.state]
	files := repoInitFileLines(t, probe.String(), line[0]+line[1])
	requireRepoInitDisk(t, "disk when the context line was printed", repoInitDisk(t, f.root), probe.disk)
	text := map[string]string{
		"verified":   "Server: `https://conveyor.example.com/team`. Workspace: `demo`.",
		"unresolved": "Connection context is unresolved.",
		"retained":   "Server: `https://prior.example.com`. Workspace: `prior`.",
	}[f.state]
	for index, name := range []string{"AGENTS.md", "CLAUDE.md"} {
		if index >= len(files) || !strings.HasPrefix(files[index], "repo\t") || !strings.HasSuffix(files[index], "\t"+f.path(name)) {
			t.Fatalf("file line %d does not report %s:\n%s", index, name, probe)
		}
		content, err := os.ReadFile(f.path(name))
		if err != nil || !strings.Contains(string(content), text) {
			t.Fatalf("%s does not hold %q: %v", name, text, err)
		}
	}
	skills, installs := len(supportedSkillTools)*len(embeddedSkillManifest), 1
	if only {
		skills, installs = 0, 0
	}
	if len(files) != 2+skills || f.installs != installs {
		t.Fatalf("file lines = %d and installer calls = %d, want %d and %d:\n%s", len(files), f.installs, 2+skills, installs, probe)
	}
}

// oldClaudeSkills installs an earlier release for one tool. Its files hold a
// private note and have two different modes, neither of them the default.
func (f *repoInitFixture) oldClaudeSkills(t *testing.T) {
	t.Helper()
	files, _, err := installEmbeddedSkillsForDestinations(f.root, skillDestinations(f.root, supportedSkillTools[:1], true), "v1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	for index, file := range files {
		content, err := os.ReadFile(file.target)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file.target, append(content, "private operator note\n"...), 0o600); err != nil {
			t.Fatal(err)
		}
		repoInitChmod(t, file.target, []os.FileMode{0o600, 0o640}[index%2])
	}
}

// failSkillRename makes the numbered skill publication fail, after act has seen
// the paths published so far.
func (f *repoInitFixture) failSkillRename(number int, act func(published []string)) {
	f.install = func(base string, destinations []skillDestination, version string, force bool) ([]skillInstallFile, []skillInstallReport, error) {
		var published []string
		return installEmbeddedSkillsWithRename(base, destinations, version, force, func(from, to string) error {
			if len(published) == number-1 {
				act(published)
				return errors.New("injected skill rename failure")
			}
			published = append(published, to)
			if f.skillRenamed != nil {
				f.skillRenamed(from)
			}
			return os.Rename(from, to)
		})
	}
	f.wantInstalls, f.messages = 1, append(f.messages, "injected skill rename failure")
}

// failGuidanceRename makes the last guidance publication fail, after act has run.
func (f *repoInitFixture) failGuidanceRename(act func()) {
	calls, last := 0, 2
	if f.state == "retained" {
		last = 1
	}
	f.options.rename = func(from, to string) error {
		calls++
		if calls == last {
			act()
			return errors.New("injected guidance rename failure")
		}
		return os.Rename(from, to)
	}
	f.target, f.wantInstalls, f.messages = "CLAUDE.md", 1, append(f.messages, "injected guidance rename failure")
}

// guidanceStaged notes the staged file of each guidance rename before it runs.
func (f *repoInitFixture) guidanceStaged(staged *string) {
	rename := f.options.rename
	f.options.rename = func(from, to string) error {
		*staged = from
		return rename(from, to)
	}
}

// Every run of repo init prints one context line. A refused run prints it before
// its refused line and states whether anything the run wrote is still there.
func TestRepoInitContextReport(t *testing.T) {
	git := t.TempDir()
	mustGit(t, git, "init", "-b", "main")
	mustGit(t, git, "remote", "add", "origin", "git@github.com:Example/Repo.git")
	must := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	// blocked replaces a path with a folder that holds someone else's file.
	blocked := func(t *testing.T, path string) {
		t.Helper()
		must(t, os.RemoveAll(path))
		must(t, os.Mkdir(path, 0o755))
		must(t, os.WriteFile(filepath.Join(path, "keep"), []byte("keep\n"), 0o644))
		repoInitChmod(t, path, 0o755)
	}
	blockedDisk := func(disk map[string]string, path string) {
		disk[path] = "drwxr-xr-x directory"
		disk[path+"/keep"] = "-rw-r--r-- keep\n"
	}
	published := func(t *testing.T, path string) {
		t.Helper()
		if content, err := os.ReadFile(path); err != nil || !strings.Contains(string(content), "version=v2.0.0") {
			t.Fatalf("%s was not published before the failure: %v", path, err)
		}
	}
	// moveIn replaces a file the way an editor does: a new file takes its path.
	moveIn := func(t *testing.T, path, content string) {
		t.Helper()
		must(t, os.WriteFile(path+".new", []byte(content), 0o644))
		must(t, os.Rename(path+".new", path))
	}
	// Permission bits do not stop a privileged user, so such a run cannot make
	// these steps fail.
	needsPermissions := func(t *testing.T) {
		t.Helper()
		folder := t.TempDir()
		repoInitChmod(t, folder, 0o555)
		defer repoInitChmod(t, folder, 0o755)
		if file, err := os.CreateTemp(folder, "probe"); err == nil {
			file.Close()
			t.Skip("this user can write to a read-only folder")
		}
	}
	changeBeforeCheck := func(t *testing.T, f *repoInitFixture, second bool) {
		calls := 0
		f.options.check = func(item repoGuidanceFile) error {
			calls++
			if item.target == f.path("CLAUDE.md") && calls > 2 == second {
				if second && f.state != "retained" {
					published(t, f.path("AGENTS.md"))
				}
				must(t, os.WriteFile(item.target, []byte("Concurrent rules\n"), 0o640))
			}
			return checkRepoInitPrior(item)
		}
		f.target, f.wantInstalls, f.messages = "CLAUDE.md", 1, []string{"guidance changed during preparation"}
		f.changed = func(disk map[string]string) { disk["CLAUDE.md"] = "-rw-r----- Concurrent rules\n" }
	}
	const skill = ".claude/skills/conveyor-coordinate/SKILL.md"

	// Each refused run below starts from one of these checkouts and adds one
	// obstacle. Without the obstacle, the same checkout succeeds.
	for _, only := range []bool{false, true} {
		for _, state := range []string{"verified", "unresolved", "retained"} {
			for _, lone := range []bool{false, true} {
				t.Run(fmt.Sprintf("twin/only=%v/%s/lone=%v", only, state, lone), func(t *testing.T) {
					t.Parallel()
					newRepoInitFixture(t, git, state, lone).requireSuccess(t, only)
				})
			}
		}
	}

	for _, test := range []struct {
		name string
		// full marks an exit that only full mode reaches. input marks a refusal
		// before the prior context is checked. fresh marks a case that needs two
		// guidance writes, which a run that keeps its context never makes.
		full, input, fresh, lone bool
		arrange                  func(t *testing.T, f *repoInitFixture)
	}{
		{name: "badVersion", input: true, arrange: func(t *testing.T, f *repoInitFixture) {
			f.version, f.messages = "v2\n", []string{"invalid release version"}
		}},
		{name: "unsafePair", input: true, arrange: func(t *testing.T, f *repoInitFixture) {
			must(t, os.Remove(f.path("CLAUDE.md")))
			must(t, os.Symlink(filepath.Join(f.outside, "rules"), f.path("CLAUDE.md")))
			f.target, f.messages = "CLAUDE.md", []string{"unsafe guidance symlink"}
		}},
		{name: "conflict", input: true, arrange: func(t *testing.T, f *repoInitFixture) {
			writeRepoFixture(t, f.root, "AGENTS.md", repoInitTestSection(t, "prior"))
			writeRepoFixture(t, f.root, "CLAUDE.md", repoInitTestSection(t, "other"))
			f.messages = []string{"conflicting prior Conveyor connection contexts"}
		}},
		{name: "malformed", input: true, arrange: func(t *testing.T, f *repoInitFixture) {
			writeRepoFixture(t, f.root, "CLAUDE.md", strings.ReplaceAll(repoInitTestSection(t, "prior"), "Workspace: `prior`", "Workspace: prior"))
			f.messages = []string{"malformed prior Conveyor connection context"}
		}},
		{name: "unsafePrior", input: true, arrange: func(t *testing.T, f *repoInitFixture) {
			writeRepoFixture(t, f.root, "CLAUDE.md", strings.ReplaceAll(repoInitTestSection(t, "prior"), "https://prior.example.com", "http://localhost:8080"))
			f.messages = []string{"unsafe prior Conveyor connection context"}
		}},
		{name: "unsafeTool", full: true, arrange: func(t *testing.T, f *repoInitFixture) {
			must(t, os.Symlink(f.outside, f.path(".claude")))
			f.tool, f.target, f.messages = "claude", ".claude/skills", []string{"refusing symlink"}
		}},
		{name: "downgrade", full: true, arrange: func(t *testing.T, f *repoInitFixture) {
			_, _, err := installEmbeddedSkillsForDestinations(f.root, skillDestinations(f.root, supportedSkillTools[:1], true), "v3.0.0")
			must(t, err)
			f.tool, f.target, f.messages = "claude", ".claude/skills", []string{"refusing to downgrade"}
		}},
		{name: "retainedCollision", full: true, arrange: func(t *testing.T, f *repoInitFixture) {
			writeRepoFixture(t, f.root, ".cursor/skills/conveyor-work/SKILL.md", "Operator skill\n")
			f.tool, f.target, f.messages = "cursor", ".cursor/skills/conveyor-work/SKILL.md", []string{"not owned by Conveyor"}
			f.verify = func() {
				// The same file does not matter to a run that installs no skill.
				f.requireSuccess(t, true)
			}
		}},
		{name: "readOnly", arrange: func(t *testing.T, f *repoInitFixture) {
			needsPermissions(t)
			repoInitChmod(t, f.root, 0o555)
			t.Cleanup(func() { repoInitChmod(t, f.root, 0o755) })
			f.target, f.messages = "AGENTS.md", []string{"permission denied"}
			if f.state == "retained" {
				f.target = "CLAUDE.md"
			}
		}},
		{name: "createFails", arrange: func(t *testing.T, f *repoInitFixture) {
			f.options.createTemp = func(dir, pattern string) (*os.File, error) {
				if staged, err := filepath.Glob(filepath.Join(dir, ".conveyor-repo-init-*")); err != nil || len(staged) == 0 && f.state != "retained" {
					return os.CreateTemp(dir, pattern)
				}
				return nil, errors.New("injected create failure")
			}
			f.target, f.messages = "CLAUDE.md", []string{"injected create failure"}
		}},
		{name: "stageWrite", arrange: func(t *testing.T, f *repoInitFixture) {
			f.options.createTemp = func(dir, pattern string) (*os.File, error) {
				file, err := os.CreateTemp(dir, pattern)
				must(t, err)
				must(t, file.Close())
				return os.Open(file.Name())
			}
			f.target, f.messages = "AGENTS.md", []string{"bad file descriptor"}
			if f.state == "retained" {
				f.target = "CLAUDE.md"
			}
		}},
		{name: "tempLeft", arrange: func(t *testing.T, f *repoInitFixture) {
			needsPermissions(t)
			staged := ""
			f.options.createTemp = func(dir, pattern string) (*os.File, error) {
				file, err := os.CreateTemp(dir, pattern)
				must(t, err)
				must(t, file.Close())
				staged = file.Name()
				repoInitChmod(t, f.root, 0o555)
				return os.Open(staged)
			}
			t.Cleanup(func() { repoInitChmod(t, f.root, 0o755) })
			f.target, f.incomplete, f.messages = "AGENTS.md", true, []string{"bad file descriptor", "permission denied", "could not undo the change to " + f.root + "/.conveyor-repo-init-"}
			mode := "-rw------- "
			if f.state == "retained" {
				f.target, mode = "CLAUDE.md", "-rw-r----- "
			}
			f.changed = func(disk map[string]string) { disk[filepath.Base(staged)] = mode }
		}},
		{name: "installClean", full: true, arrange: func(t *testing.T, f *repoInitFixture) {
			f.oldClaudeSkills(t)
			// The third publication fails, so a 0600 file and a 0640 file go back.
			f.failSkillRename(3, func(paths []string) {
				for _, path := range paths {
					published(t, path)
				}
			})
		}},
		{name: "installBroken", full: true, arrange: func(t *testing.T, f *repoInitFixture) {
			f.oldClaudeSkills(t)
			f.failSkillRename(3, func(paths []string) {
				published(t, paths[0])
				if paths[0] != f.path(skill) {
					t.Fatalf("first published skill = %s", paths[0])
				}
				blocked(t, paths[0])
			})
			f.incomplete, f.messages = true, append(f.messages, "could not undo the change to "+f.path(skill))
			f.changed = func(disk map[string]string) { blockedDisk(disk, skill) }
		}},
		{name: "dirLeft", full: true, arrange: func(t *testing.T, f *repoInitFixture) {
			f.failSkillRename(1, func([]string) { writeRepoFixture(t, f.root, ".cursor/skills/note", "keep\n") })
			f.incomplete, f.messages = true, append(f.messages, "could not undo the change to "+f.path(".cursor")+":", "could not undo the change to "+f.path(".cursor/skills")+":")
			f.changed = func(disk map[string]string) {
				disk[".cursor"], disk[".cursor/skills"] = "drwxr-xr-x directory", "drwxr-xr-x directory"
				disk[".cursor/skills/note"] = "-rw-r--r-- keep\n"
			}
		}},
		{name: "dirLeftLate", full: true, arrange: func(t *testing.T, f *repoInitFixture) {
			f.failGuidanceRename(func() { writeRepoFixture(t, f.root, ".cursor/skills/note", "keep\n") })
			f.incomplete, f.messages = true, append(f.messages, "could not undo the change to "+f.path(".cursor")+":", "could not undo the change to "+f.path(".cursor/skills")+":")
			f.changed = func(disk map[string]string) {
				disk[".cursor"], disk[".cursor/skills"] = "drwxr-xr-x directory", "drwxr-xr-x directory"
				disk[".cursor/skills/note"] = "-rw-r--r-- keep\n"
			}
		}},
		{name: "firstCheck", arrange: func(t *testing.T, f *repoInitFixture) { changeBeforeCheck(t, f, false) }},
		{name: "secondCheck", arrange: func(t *testing.T, f *repoInitFixture) { changeBeforeCheck(t, f, true) }},
		{name: "linkFail", lone: true, arrange: func(t *testing.T, f *repoInitFixture) {
			checks := 0
			f.options.check = func(item repoGuidanceFile) error {
				checks++
				return checkRepoInitPrior(item)
			}
			f.options.symlink = func(string, string) error {
				if checks != 3 {
					t.Errorf("the link step ran after %d checks, want 3", checks)
				}
				return errors.New("injected link failure")
			}
			f.target, f.wantInstalls, f.messages = "AGENTS.md", 1, []string{"injected link failure"}
		}},
		{name: "renameClean", arrange: func(t *testing.T, f *repoInitFixture) {
			f.failGuidanceRename(func() {
				if f.state != "retained" {
					published(t, f.path("AGENTS.md"))
				}
			})
		}},
		{name: "linkUndo", lone: true, fresh: true, arrange: func(t *testing.T, f *repoInitFixture) {
			f.options.rename = func(string, string) error {
				if link, err := os.Readlink(f.path("AGENTS.md")); err != nil || link != "CLAUDE.md" {
					t.Errorf("AGENTS.md link before the failure = %q, %v", link, err)
				}
				return errors.New("injected guidance rename failure")
			}
			f.target, f.wantInstalls, f.messages = "CLAUDE.md", 1, []string{"injected guidance rename failure"}
		}},
		{name: "renameBroken", fresh: true, arrange: func(t *testing.T, f *repoInitFixture) {
			f.oldClaudeSkills(t)
			f.failGuidanceRename(func() {
				published(t, f.path("AGENTS.md"))
				blocked(t, f.path("AGENTS.md"))
				if !f.options.guidanceOnly {
					published(t, f.path(skill))
					blocked(t, f.path(skill))
				}
			})
			f.incomplete, f.messages = true, append(f.messages, "could not undo the change to "+f.path("AGENTS.md"))
			f.changed = func(disk map[string]string) {
				blockedDisk(disk, "AGENTS.md")
				if !f.options.guidanceOnly {
					blockedDisk(disk, skill)
					f.messages = append(f.messages, "could not undo the change to "+f.path(skill))
				}
			}
		}},
		{name: "replacedGuidance", fresh: true, arrange: func(t *testing.T, f *repoInitFixture) {
			f.failGuidanceRename(func() {
				published(t, f.path("AGENTS.md"))
				must(t, os.Remove(f.path("AGENTS.md")))
				must(t, os.Symlink(filepath.Join(f.outside, "rules"), f.path("AGENTS.md")))
			})
			f.incomplete, f.messages = true, append(f.messages, "could not undo the change to "+f.path("AGENTS.md"))
			f.changed = func(disk map[string]string) { disk["AGENTS.md"] = "link:" + filepath.Join(f.outside, "rules") }
		}},
		{name: "replacedSkill", full: true, arrange: func(t *testing.T, f *repoInitFixture) {
			f.oldClaudeSkills(t)
			f.failSkillRename(3, func(paths []string) {
				published(t, f.path(skill))
				must(t, os.Remove(f.path(skill)))
				must(t, os.Symlink(filepath.Join(f.outside, "rules"), f.path(skill)))
			})
			f.incomplete, f.messages = true, append(f.messages, "could not undo the change to "+f.path(skill))
			f.changed = func(disk map[string]string) { disk[skill] = "link:" + filepath.Join(f.outside, "rules") }
		}},
		{name: "replacedFolder", full: true, arrange: func(t *testing.T, f *repoInitFixture) {
			f.oldClaudeSkills(t)
			folder := filepath.Dir(skill)
			f.failSkillRename(3, func(paths []string) {
				published(t, f.path(skill))
				must(t, os.RemoveAll(f.path(folder)))
				must(t, os.Symlink(f.outside, f.path(folder)))
			})
			f.incomplete, f.messages = true, append(f.messages, "could not undo the change to "+f.path(skill), f.path(folder)+" is no longer a folder")
			f.changed = func(disk map[string]string) {
				for path := range disk {
					if strings.HasPrefix(path, folder+"/") {
						delete(disk, path)
					}
				}
				disk[folder] = "link:" + f.outside
			}
		}},
		{name: "replacedFile", fresh: true, arrange: func(t *testing.T, f *repoInitFixture) {
			f.failGuidanceRename(func() {
				published(t, f.path("AGENTS.md"))
				moveIn(t, f.path("AGENTS.md"), "Editor rules\n")
			})
			f.incomplete, f.messages = true, append(f.messages, "could not undo the change to "+f.path("AGENTS.md")+": another program replaced or changed it")
			f.changed = func(disk map[string]string) { disk["AGENTS.md"] = "-rw-r--r-- Editor rules\n" }
		}},
		{name: "copiedFile", fresh: true, arrange: func(t *testing.T, f *repoInitFixture) {
			// The bytes are the same, but the file is another program's.
			copied := ""
			f.failGuidanceRename(func() {
				published(t, f.path("AGENTS.md"))
				content, err := os.ReadFile(f.path("AGENTS.md"))
				must(t, err)
				copied = string(content)
				moveIn(t, f.path("AGENTS.md"), copied)
			})
			f.incomplete, f.messages = true, append(f.messages, "could not undo the change to "+f.path("AGENTS.md"))
			f.changed = func(disk map[string]string) { disk["AGENTS.md"] = "-rw-r--r-- " + copied }
		}},
		{name: "editedFile", fresh: true, arrange: func(t *testing.T, f *repoInitFixture) {
			// The file is the same, but another program wrote new text into it.
			f.failGuidanceRename(func() {
				published(t, f.path("AGENTS.md"))
				must(t, os.WriteFile(f.path("AGENTS.md"), []byte("Editor rules\n"), 0o600))
			})
			f.incomplete, f.messages = true, append(f.messages, "could not undo the change to "+f.path("AGENTS.md"))
			f.changed = func(disk map[string]string) { disk["AGENTS.md"] = "-rw------- Editor rules\n" }
		}},
		{name: "replacedSkillFile", full: true, arrange: func(t *testing.T, f *repoInitFixture) {
			f.oldClaudeSkills(t)
			const second = ".claude/skills/conveyor-coordinate/conveyor-coordinate.md"
			f.failSkillRename(4, func(paths []string) {
				published(t, f.path(skill))
				moveIn(t, f.path(skill), "Editor skill\n")
				if paths[1] != f.path(second) {
					t.Fatalf("second published skill = %s", paths[1])
				}
				published(t, f.path(second))
				must(t, os.WriteFile(f.path(second), []byte("Editor playbook\n"), 0o644))
			})
			f.incomplete, f.messages = true, append(f.messages, "could not undo the change to "+f.path(skill)+":", "could not undo the change to "+f.path(second)+":")
			f.changed = func(disk map[string]string) {
				disk[skill], disk[second] = "-rw-r--r-- Editor skill\n", "-rw-r--r-- Editor playbook\n"
			}
		}},
		{name: "replacedSkillFileLate", full: true, fresh: true, arrange: func(t *testing.T, f *repoInitFixture) {
			// One skill existed before the run and one is new, so the undo would
			// overwrite the first and remove the second.
			f.oldClaudeSkills(t)
			folder := ".cursor/skills/conveyor-coordinate"
			f.failGuidanceRename(func() {
				for _, path := range []string{skill, folder + "/SKILL.md"} {
					published(t, f.path(path))
					moveIn(t, f.path(path), "Editor skill\n")
				}
			})
			f.incomplete, f.messages = true, append(f.messages, "could not undo the change to "+f.path(skill)+":", "could not undo the change to "+f.path(folder)+"/SKILL.md:")
			f.changed = func(disk map[string]string) {
				disk[skill], disk[folder+"/SKILL.md"] = "-rw-r--r-- Editor skill\n", "-rw-r--r-- Editor skill\n"
				for ; folder != "."; folder = filepath.Dir(folder) {
					disk[folder] = "drwxr-xr-x directory"
				}
			}
		}},
		{name: "replacedEmptyFolder", full: true, arrange: func(t *testing.T, f *repoInitFixture) {
			folder := ".cursor/skills/conveyor-coordinate"
			f.failSkillRename(1, func([]string) {
				// The new folder exists before the old one goes, so it is a different one.
				must(t, os.Mkdir(f.path("other"), 0o755))
				must(t, os.RemoveAll(f.path(folder)))
				must(t, os.Rename(f.path("other"), f.path(folder)))
			})
			f.incomplete, f.messages = true, append(f.messages, "could not undo the change to "+f.path(folder)+": another program replaced or changed it")
			f.changed = func(disk map[string]string) {
				for ; folder != "."; folder = filepath.Dir(folder) {
					disk[folder] = "drwxr-xr-x directory"
				}
			}
		}},
		{name: "reusedStagedName", fresh: true, arrange: func(t *testing.T, f *repoInitFixture) {
			// Once a staged file is published, its old name is free for others.
			staged := ""
			f.failGuidanceRename(func() {
				published(t, f.path("AGENTS.md"))
				must(t, os.WriteFile(staged, []byte("Other program\n"), 0o644))
			})
			rename := f.options.rename
			f.options.rename = func(from, to string) error {
				if to == f.path("AGENTS.md") {
					staged = from
				}
				return rename(from, to)
			}
			f.changed = func(disk map[string]string) { disk[filepath.Base(staged)] = "-rw-r--r-- Other program\n" }
		}},
		{name: "reusedStagedSkillName", full: true, arrange: func(t *testing.T, f *repoInitFixture) {
			f.oldClaudeSkills(t)
			staged := ""
			f.failSkillRename(2, func([]string) {
				published(t, f.path(skill))
				must(t, os.WriteFile(staged, []byte("Other program\n"), 0o644))
			})
			f.skillRenamed = func(from string) { staged = from }
			f.changed = func(disk map[string]string) {
				disk[filepath.Dir(skill)+"/"+filepath.Base(staged)] = "-rw-r--r-- Other program\n"
			}
		}},
		{name: "editedStaged", arrange: func(t *testing.T, f *repoInitFixture) {
			// The file that never got published is complete, and another program
			// wrote new text into it.
			staged := ""
			f.failGuidanceRename(func() {
				if content, err := os.ReadFile(staged); err != nil || !strings.Contains(string(content), repoInitClose) {
					t.Fatalf("the staged file is not complete: %v", err)
				}
				must(t, os.WriteFile(staged, []byte("Other program\n"), 0o640))
			})
			f.guidanceStaged(&staged)
			f.incomplete = true
			f.changed = func(disk map[string]string) {
				disk[filepath.Base(staged)] = "-rw-r----- Other program\n"
				f.messages = append(f.messages, "could not undo the change to "+staged+":")
			}
		}},
		{name: "copiedStaged", arrange: func(t *testing.T, f *repoInitFixture) {
			staged, copied := "", ""
			f.failGuidanceRename(func() {
				content, err := os.ReadFile(staged)
				must(t, err)
				if copied = string(content); !strings.Contains(copied, repoInitClose) {
					t.Fatal("the staged file is not complete")
				}
				moveIn(t, staged, copied)
			})
			f.guidanceStaged(&staged)
			f.incomplete = true
			f.changed = func(disk map[string]string) {
				disk[filepath.Base(staged)] = "-rw-r--r-- " + copied
				f.messages = append(f.messages, "could not undo the change to "+staged+":")
			}
		}},
		{name: "editedStagedSkill", full: true, arrange: func(t *testing.T, f *repoInitFixture) {
			f.oldClaudeSkills(t)
			staged := ""
			f.failSkillRename(1, func([]string) {
				found, err := filepath.Glob(f.path(".claude/skills/conveyor-work/.conveyor-skills-*"))
				must(t, err)
				if len(found) == 0 {
					t.Fatal("no staged skill")
				}
				staged = found[0]
				published(t, staged)
				must(t, os.WriteFile(staged, []byte("Other program\n"), 0o644))
			})
			f.incomplete = true
			f.changed = func(disk map[string]string) {
				disk[".claude/skills/conveyor-work/"+filepath.Base(staged)] = "-rw-r--r-- Other program\n"
				f.messages = append(f.messages, "could not undo the change to "+staged+":")
			}
		}},
		{name: "copiedLink", lone: true, fresh: true, arrange: func(t *testing.T, f *repoInitFixture) {
			// The new link reads the same, but it is another program's.
			f.options.rename = func(string, string) error {
				must(t, os.Symlink("CLAUDE.md", f.path("other")))
				must(t, os.Rename(f.path("other"), f.path("AGENTS.md")))
				return errors.New("injected guidance rename failure")
			}
			f.target, f.wantInstalls, f.incomplete = "CLAUDE.md", 1, true
			f.messages = []string{"injected guidance rename failure", "could not undo the change to " + f.path("AGENTS.md") + ":"}
			f.changed = func(disk map[string]string) { disk["AGENTS.md"] = "link:CLAUDE.md" }
		}},
		{name: "privateFiles", fresh: true, arrange: func(t *testing.T, f *repoInitFixture) {
			f.oldClaudeSkills(t)
			// A program that opened the published file keeps reading that file. It
			// must never see the old text, which only the owner could read.
			var open *os.File
			f.failGuidanceRename(func() {
				path := f.path("AGENTS.md")
				if !f.options.guidanceOnly {
					path = f.path(skill)
					info, err := os.Stat(path)
					must(t, err)
					if info.Mode() != 0o644 {
						t.Errorf("published skill mode = %v, want -rw-r--r--", info.Mode())
					}
				}
				published(t, path)
				var err error
				open, err = os.Open(path)
				must(t, err)
				t.Cleanup(func() { open.Close() })
			})
			f.verify = func() {
				content, err := io.ReadAll(open)
				if err != nil || !strings.Contains(string(content), "version=v2.0.0") || strings.Contains(string(content), "private operator note") {
					t.Errorf("the file opened before the undo changed: %v", err)
				}
				for _, path := range []string{"AGENTS.md", skill} {
					info, err := os.Lstat(f.path(path))
					must(t, err)
					if info.Mode() != 0o600 {
						t.Errorf("%s mode = %v, want -rw-------", path, info.Mode())
					}
				}
			}
		}},
	} {
		for _, only := range []bool{false, true} {
			if only && test.full {
				continue
			}
			for _, state := range []string{"verified", "unresolved", "retained"} {
				if test.fresh && state == "retained" {
					continue
				}
				t.Run(fmt.Sprintf("%s/only=%v/%s", test.name, only, state), func(t *testing.T) {
					t.Parallel()
					f := newRepoInitFixture(t, git, state, test.lone)
					must(t, os.WriteFile(filepath.Join(f.outside, "rules"), []byte("Outside rules\n"), 0o644))
					must(t, os.WriteFile(filepath.Join(f.outside, "SKILL.md"), []byte("Outside skill\n"), 0o604))
					f.options.guidanceOnly = only
					test.arrange(t, f)
					want, outside := repoInitDisk(t, f.root), repoInitDisk(t, f.outside)
					probe, err := f.run(t, only)
					if err == nil {
						t.Fatalf("run succeeded:\n%s", probe)
					}
					if f.changed != nil {
						f.changed(want)
					}
					after := repoInitDisk(t, f.root)
					requireRepoInitDisk(t, "disk after the run", want, after)
					requireRepoInitDisk(t, "disk when the context line was printed", after, probe.disk)
					requireRepoInitDisk(t, "files outside the checkout", outside, repoInitDisk(t, f.outside))
					reported := state
					if test.input && state == "retained" {
						reported = "unresolved"
					}
					ending := ", nothing written"
					if f.incomplete {
						ending = ", rollback incomplete"
					}
					line := repoInitTestLines[reported]
					report := line[0] + ending + line[1] + "\n" + f.tool + "\trefused\t" + f.path(f.target) + "\n"
					if probe.String() != report {
						t.Errorf("report = %q, want %q", probe, report)
					}
					for _, message := range f.messages {
						if !strings.Contains(err.Error(), message) {
							t.Errorf("error does not hold %q: %v", message, err)
						}
					}
					if found := repoInitLeaks(probe.String() + err.Error()); found != nil {
						t.Errorf("the output holds %q", found)
					}
					installs := f.wantInstalls
					if only {
						installs = 0
					}
					if f.installs != installs {
						t.Errorf("installer calls = %d, want %d", f.installs, installs)
					}
					if f.verify != nil {
						f.verify()
					}
				})
			}
		}
	}

	for _, only := range []bool{false, true} {
		t.Run(fmt.Sprintf("verified/only=%v", only), func(t *testing.T) {
			t.Parallel()
			newRepoInitFixture(t, git, "verified", false).requireSuccess(t, only)
		})
		t.Run(fmt.Sprintf("retained/only=%v", only), func(t *testing.T) {
			t.Parallel()
			f := newRepoInitFixture(t, git, "retained", false)
			before := repoInitDisk(t, f.root)["AGENTS.md"]
			f.requireSuccess(t, only)
			if after := repoInitDisk(t, f.root)["AGENTS.md"]; after != before {
				t.Errorf("a retained run changed AGENTS.md: %q", after)
			}
			// A later verified run replaces the kept context.
			f.connection, f.state, f.installs = newRepoInitFixture(t, git, "verified", false).connection, "verified", 0
			f.requireSuccess(t, only)
			if after := repoInitDisk(t, f.root)["AGENTS.md"]; strings.Contains(after, "prior.example.com") {
				t.Errorf("a verified run kept the earlier context: %q", after)
			}
		})
		t.Run(fmt.Sprintf("unresolved/only=%v", only), func(t *testing.T) {
			t.Parallel()
			if found := repoInitLeaks("x " + repoInitTestToken + " " + repoInitTestRaw + " /credentials.json auth token userinfo-name"); len(found) != 5 {
				t.Fatalf("the leak check finds only %q", found)
			}
			private := repoInitTestRaw + " " + repoInitTestToken + " /home/me/credentials.json conveyor auth token"
			for name, spoil := range map[string]func(c *client, repo *config.Repo) error{
				"lookup error":       func(*client, *config.Repo) error { return errors.New(private) },
				"config error":       func(c *client, _ *config.Repo) error { c.configErr = errors.New(private); return nil },
				"token in server":    func(c *client, _ *config.Repo) error { c.base += "/" + repoInitTestToken; return nil },
				"token in workspace": func(c *client, _ *config.Repo) error { c.workspace = repoInitTestToken; return nil },
				"token in name":      func(_ *client, repo *config.Repo) error { repo.Name = repoInitTestToken; return nil },
				"token in base":      func(_ *client, repo *config.Repo) error { repo.Base = repoInitTestToken; return nil },
				"user in server": func(c *client, _ *config.Repo) error {
					c.base = "https://userinfo-name:" + repoInitTestToken + "@conveyor.example.com"
					return nil
				},
			} {
				f := newRepoInitFixture(t, git, "unresolved", false)
				c := &client{base: repoInitTestServer, workspace: "demo", token: repoInitTestToken, resolved: resolvedClientConfig{Server: resolvedValue{Source: "flag"}}}
				repo := config.Repo{Name: "example", Base: "trunk", URL: "https://github.com/example/repo"}
				lookupErr := spoil(c, &repo)
				f.connection = repoInitConnection(t.Context(), f.root, c, func() (config.VersionedDocument, error) {
					return config.VersionedDocument{Document: config.WorkspaceDocument{Workspace: c.workspace, Repos: []config.Repo{repo}}}, lookupErr
				})
				if t.Run(strings.ReplaceAll(name, " ", "_"), func(t *testing.T) {
					f.requireSuccess(t, only)
					for _, file := range []string{"AGENTS.md", "CLAUDE.md"} {
						content, err := os.ReadFile(f.path(file))
						if found := repoInitLeaks(string(content)); err != nil || found != nil {
							t.Errorf("%s holds %q, %v", file, found, err)
						}
					}
				}); t.Failed() {
					return
				}
			}
		})
	}

	// Another program acts between the two steps of a restore. The restore moves
	// or removes only its own complete file, and names every path that changed.
	const oldSkill, newSkill, otherText = "Old skill\n", "New skill\n", "Other program\n"
	for _, test := range []struct {
		name string
		act  func(t *testing.T, root, outside string, restored *stagedRestore)
		// want is the disk after the restore. STAGED stands for the name of the
		// restored file, and {} stands for the root in a message.
		want     map[string]string
		messages []string
		// cleanup runs only the cleanup, as after a rename that failed.
		cleanup bool
	}{
		{name: "restoreClean", want: map[string]string{"skill/SKILL.md": "-rw------- " + oldSkill}},
		{name: "restoreSource", act: func(t *testing.T, root, _ string, restored *stagedRestore) {
			moveIn(t, restored.path(), otherText)
		}, want: map[string]string{"skill/SKILL.md": "-rw-r--r-- " + newSkill, "skill/STAGED": "-rw-r--r-- " + otherText},
			messages: []string{"{}/skill/STAGED: another program replaced or changed it"}},
		{name: "restoreSourceLink", act: func(t *testing.T, root, outside string, restored *stagedRestore) {
			must(t, os.Symlink(filepath.Join(outside, "rules"), filepath.Join(root, "link")))
			must(t, os.Rename(filepath.Join(root, "link"), restored.path()))
		}, want: map[string]string{"skill/SKILL.md": "-rw-r--r-- " + newSkill, "skill/STAGED": "link:{outside}/rules"},
			messages: []string{"{}/skill/STAGED: another program replaced or changed it"}},
		{name: "restoreSourceCopy", act: func(t *testing.T, root, _ string, restored *stagedRestore) {
			moveIn(t, restored.path(), oldSkill)
		}, want: map[string]string{"skill/SKILL.md": "-rw-r--r-- " + newSkill, "skill/STAGED": "-rw-r--r-- " + oldSkill},
			messages: []string{"{}/skill/STAGED: another program replaced or changed it"}},
		{name: "restoreSourceEdit", act: func(t *testing.T, root, _ string, restored *stagedRestore) {
			must(t, os.WriteFile(restored.path(), []byte(otherText), 0o600))
		}, want: map[string]string{"skill/SKILL.md": "-rw-r--r-- " + newSkill, "skill/STAGED": "-rw------- " + otherText},
			messages: []string{"{}/skill/STAGED: another program replaced or changed it"}},
		{name: "restoreSourceGone", act: func(t *testing.T, root, _ string, restored *stagedRestore) {
			must(t, os.Remove(restored.path()))
		}, want: map[string]string{"skill/SKILL.md": "-rw-r--r-- " + newSkill},
			messages: []string{"another program removed {}/skill/STAGED"}},
		{name: "restoreTarget", act: func(t *testing.T, root, _ string, restored *stagedRestore) {
			moveIn(t, restored.write.target, otherText)
		}, want: map[string]string{"skill/SKILL.md": "-rw-r--r-- " + otherText},
			messages: []string{"another program replaced or changed it"}},
		{name: "restoreName", act: func(t *testing.T, root, _ string, restored *stagedRestore) {
			moveIn(t, restored.write.target, "Editor skill\n")
			moveIn(t, restored.path(), otherText)
		}, want: map[string]string{"skill/SKILL.md": "-rw-r--r-- Editor skill\n", "skill/STAGED": "-rw-r--r-- " + otherText},
			messages: []string{"could not undo the change to {}/skill/SKILL.md: another program replaced or changed it", "{}/skill/STAGED: another program replaced or changed it"}},
		{name: "restoreNameEdit", act: func(t *testing.T, root, _ string, restored *stagedRestore) {
			moveIn(t, restored.write.target, "Editor skill\n")
			must(t, os.WriteFile(restored.path(), []byte(otherText), 0o600))
		}, want: map[string]string{"skill/SKILL.md": "-rw-r--r-- Editor skill\n", "skill/STAGED": "-rw------- " + otherText},
			messages: []string{"could not undo the change to {}/skill/SKILL.md: another program replaced or changed it", "{}/skill/STAGED: another program replaced or changed it"}},
		{name: "restoreFolder", act: func(t *testing.T, root, outside string, restored *stagedRestore) {
			must(t, os.WriteFile(filepath.Join(outside, restored.name), []byte("Outside file\n"), 0o644))
			must(t, os.Rename(filepath.Join(root, "skill"), filepath.Join(root, "moved")))
			must(t, os.Symlink(outside, filepath.Join(root, "skill")))
		}, want: map[string]string{"skill": "link:{outside}", "moved": "drwxr-xr-x directory", "moved/SKILL.md": "-rw-r--r-- " + newSkill},
			messages: []string{"{}/skill is no longer a folder"}},
		{name: "restoreOtherFolder", act: func(t *testing.T, root, _ string, restored *stagedRestore) {
			must(t, os.Rename(filepath.Join(root, "skill"), filepath.Join(root, "moved")))
			writeRepoFixture(t, root, "skill/"+restored.name, otherText)
		}, want: map[string]string{"skill/STAGED": "-rw-r--r-- " + otherText, "moved": "drwxr-xr-x directory", "moved/SKILL.md": "-rw-r--r-- " + newSkill},
			messages: []string{"{}/skill: another program replaced or changed it"}},
		{name: "cleanupClean", cleanup: true, want: map[string]string{"skill/SKILL.md": "-rw-r--r-- " + newSkill}},
		{name: "cleanupCopy", cleanup: true, act: func(t *testing.T, root, _ string, restored *stagedRestore) {
			moveIn(t, restored.path(), oldSkill)
		}, want: map[string]string{"skill/SKILL.md": "-rw-r--r-- " + newSkill, "skill/STAGED": "-rw-r--r-- " + oldSkill},
			messages: []string{"{}/skill/STAGED: another program replaced or changed it"}},
		{name: "cleanupEdit", cleanup: true, act: func(t *testing.T, root, _ string, restored *stagedRestore) {
			must(t, os.WriteFile(restored.path(), []byte(otherText), 0o600))
		}, want: map[string]string{"skill/SKILL.md": "-rw-r--r-- " + newSkill, "skill/STAGED": "-rw------- " + otherText},
			messages: []string{"{}/skill/STAGED: another program replaced or changed it"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			root, outside := t.TempDir(), t.TempDir()
			writeRepoFixture(t, root, "skill/SKILL.md", newSkill)
			writeRepoFixture(t, outside, "rules", "Outside rules\n")
			write := installWrite{base: root, target: filepath.Join(root, "skill", "SKILL.md"), content: []byte(newSkill), prior: []byte(oldSkill), mode: 0o600, existed: true}.identified()
			restored, err := write.stageRestore()
			must(t, err)
			defer restored.folder.Close()
			if disk := repoInitDisk(t, root); disk["skill/"+restored.name] != "-rw------- "+oldSkill {
				t.Fatalf("disk before the change = %q", disk)
			}
			if test.act != nil {
				test.act(t, root, outside, restored)
			}
			before := repoInitDisk(t, outside)
			if test.cleanup {
				err = restored.discard()
			} else {
				err = restored.finish()
			}
			fill := strings.NewReplacer("STAGED", restored.name, "{outside}", outside, "{}", root)
			if len(test.messages) == 0 {
				must(t, err)
			} else if err == nil {
				t.Error("the restore reports no error")
			} else {
				text := (&undoFailure{path: write.target, err: err}).Error()
				for _, message := range test.messages {
					if !strings.Contains(text, fill.Replace(message)) {
						t.Errorf("error does not hold %q: %v", fill.Replace(message), text)
					}
				}
			}
			want := map[string]string{"skill": "drwxr-xr-x directory"}
			for path, content := range test.want {
				want[fill.Replace(path)] = fill.Replace(content)
			}
			requireRepoInitDisk(t, "disk after the restore", want, repoInitDisk(t, root))
			requireRepoInitDisk(t, "files outside the checkout", before, repoInitDisk(t, outside))
		})
	}
	t.Run("restoreUnfinished", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		writeRepoFixture(t, root, "SKILL.md", newSkill)
		restored, err := installWrite{base: root, target: filepath.Join(root, "SKILL.md"), prior: []byte(oldSkill), mode: 0o600, existed: true}.stageRestore()
		must(t, err)
		defer restored.folder.Close()
		// A write that stopped early leaves only a part of the old bytes.
		must(t, os.Truncate(restored.path(), 3))
		restored.complete = false
		must(t, restored.discard())
		requireRepoInitDisk(t, "disk after the cleanup", map[string]string{"SKILL.md": "-rw-r--r-- " + newSkill}, repoInitDisk(t, root))
	})

	command := func(t *testing.T, only bool) (string, error) {
		t.Helper()
		command := repoCmd()
		command.SetArgs([]string{"init"})
		if only {
			command.SetArgs([]string{"init", "--guidance-only"})
		}
		command.SilenceErrors, command.SilenceUsage = true, true
		var out bytes.Buffer
		command.SetOut(&out)
		command.SetErr(&out)
		err := command.Execute()
		if found := repoInitLeaks(out.String()); found != nil {
			t.Errorf("the output holds %q", found)
		}
		return out.String(), err
	}
	isolate := func(t *testing.T) {
		t.Helper()
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	}
	const noCheckout = "repo\tcontext unresolved, nothing written\tno repository checkout\n"
	for _, only := range []bool{false, true} {
		t.Run(fmt.Sprintf("outside/only=%v", only), func(t *testing.T) {
			isolate(t)
			root := t.TempDir()
			t.Chdir(root)
			out, err := command(t, only)
			if err == nil || !strings.Contains(err.Error(), "requires a repository checkout") || out != noCheckout {
				t.Fatalf("output = %q, error = %v", out, err)
			}
			if left := repoInitDisk(t, root); len(left) != 0 {
				t.Fatalf("the run wrote %v", left)
			}
			mustGit(t, root, "init", "-b", "main")
			out, err = command(t, only)
			must(t, err)
			repoInitFileLines(t, out, "repo\tcontext unresolved\tno verified server and workspace")
		})
		t.Run(fmt.Sprintf("missingRoot/only=%v", only), func(t *testing.T) {
			isolate(t)
			tools, root := t.TempDir(), filepath.Join(t.TempDir(), "gone")
			must(t, os.WriteFile(filepath.Join(tools, "git"), []byte("#!/bin/sh\necho '"+root+"'\n"), 0o755))
			t.Setenv("PATH", tools)
			out, err := command(t, only)
			if !errors.Is(err, fs.ErrNotExist) || out != noCheckout {
				t.Fatalf("output = %q, error = %v", out, err)
			}
			must(t, os.Mkdir(root, 0o755))
			out, err = command(t, only)
			must(t, err)
			repoInitFileLines(t, out, "repo\tcontext unresolved\tno verified server and workspace")
			assertFile(t, filepath.Join(root, "AGENTS.md"))
		})
	}
}
