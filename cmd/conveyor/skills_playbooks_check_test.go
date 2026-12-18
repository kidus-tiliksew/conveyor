package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/playbookcheck"
)

func playbookRepoRoot(t *testing.T) string {
	t.Helper()
	_, currentFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve test source path")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(currentFile), "..", ".."))
}

func checkPlaybookConveyorCommands(source string, content []byte) (int, []error) {
	var errs []error
	checked := 0
	for _, invocation := range playbookcheck.Extract(content) {
		if invocation.Program != "conveyor" {
			continue
		}
		checked++
		if err := playbookcheck.CheckCobra(newRootCmd(), invocation.Args); err != nil {
			errs = append(errs, fmt.Errorf("%s %s: %w", source, invocation, err))
		}
	}
	return checked, errs
}

// Every conveyor command and flag across all bundled skill playbooks,
// wrappers, and docs/playbooks/checkpoint-recovery.md must resolve against the
// live conveyor Cobra command tree.
func TestAllBundledPlaybooksConveyorCommandsExist(t *testing.T) {
	root := playbookRepoRoot(t)
	var sources []string
	for _, asset := range embeddedSkillManifest {
		sources = append(sources, asset.sourcePath)
	}
	sources = append(sources, "docs/playbooks/checkpoint-recovery.md")

	totalChecked := 0
	for _, source := range sources {
		t.Run(source, func(t *testing.T) {
			content, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(source)))
			if err != nil {
				t.Fatal(err)
			}
			checked, errs := checkPlaybookConveyorCommands(source, content)
			totalChecked += checked
			if source == "docs/playbooks/conveyor-work.md" && checked == 0 {
				t.Errorf("checked 0 conveyor invocations in %s, want > 0", source)
			}
			for _, err := range errs {
				t.Error(err)
			}
			t.Logf("checked %d conveyor invocations in %s", checked, source)
		})
	}
	if totalChecked == 0 {
		t.Fatalf("checked 0 conveyor invocations across %d bundled sources, want > 0", len(sources))
	}
}

// Mutating any playbook with an unknown subcommand or unknown flag must fail
// the same check function used by TestAllBundledPlaybooksConveyorCommandsExist.
func TestAllBundledPlaybooksCheckRefusesUnknownSubcommandOrFlag(t *testing.T) {
	root := playbookRepoRoot(t)
	base, err := os.ReadFile(filepath.Join(root, "docs", "playbooks", "conveyor-work.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		append string
		want   string
	}{
		{
			name:   "unknown subcommand",
			append: "\n```sh\nconveyor task bogus-subcommand\n```\n",
			want:   `unknown command "bogus-subcommand" for "conveyor task"`,
		},
		{
			name:   "unknown flag",
			append: "\n```sh\nconveyor task list --bogus-flag\n```\n",
			want:   `unknown flag "--bogus-flag" for "conveyor task list"`,
		},
		{
			name:   "unknown bracketed optional flag",
			append: "\n```sh\nconveyor task add-review-seats <task-id> --reason <text> [--bogus-flag N]\n```\n",
			want:   `unknown flag "--bogus-flag" for "conveyor task add-review-seats"`,
		},
		{
			name:   "unknown flag after pipe placeholder",
			append: "\nRun `conveyor task risk raise <task-id> <low|medium|high> --bogus <text>`.\n",
			want:   `unknown flag "--bogus" for "conveyor task risk raise"`,
		},
		{
			name:   "unknown flag after path-or-stdin placeholder",
			append: "\nRun `conveyor task review-summary <task-id> --round <n> --file <path|-> [--bogus <id>]`.\n",
			want:   `unknown flag "--bogus" for "conveyor task review-summary"`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mutated := append(append([]byte(nil), base...), tc.append...)
			_, errs := checkPlaybookConveyorCommands("mutated.md", mutated)
			found := false
			for _, err := range errs {
				if strings.Contains(err.Error(), tc.want) {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("expected error containing %q, got %v", tc.want, errs)
			}
		})
	}
}
