package main

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/spf13/cobra"

	"github.com/kidus-tiliksew/conveyor/internal/config"
)

func TestWriteWorktreeLocationReplacesLegacyRootAndKeepsAuthoredContent(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	path := worktreeLocationTestConfig(t, "")
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, append(original, []byte("\nworktree_root: /srv/old-trees\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = writeWorktreeLocation(path, config.WorktreeLocation{Mode: config.WorktreeLocationRepository}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "worktree_root") || !strings.Contains(string(data), "worktree_location:\n    mode: repository\n    dir: _worktrees") {
		t.Fatalf("written document:\n%s", data)
	}
	if !strings.Contains(string(data), "# Conveyor deployment/bootstrap config") {
		t.Fatal("authored comments were not preserved")
	}
	loaded, err := loadLocalConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if location, ok := loaded.ConfiguredWorktreeLocation(); !ok || location.Mode != config.WorktreeLocationRepository || location.Dir != "_worktrees" {
		t.Fatalf("location = %+v, %v", location, ok)
	}
}

func TestWriteWorktreeLocationCreatesAMissingDocument(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	path := filepath.Join(t.TempDir(), "conveyor", "conveyor.yaml")
	if err := writeWorktreeLocation(path, config.WorktreeLocation{Mode: config.WorktreeLocationMachine}); err != nil {
		t.Fatal(err)
	}
	loaded, err := loadLocalConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if location, ok := loaded.ConfiguredWorktreeLocation(); !ok || location.Root != filepath.Join(home, ".conveyor", "worktrees") {
		t.Fatalf("location = %+v, %v", location, ok)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := "worktree_location:\n    mode: machine\n    root: ~/.conveyor/worktrees\n"; string(data) != want {
		t.Fatalf("created document = %q, want only the location %q", data, want)
	}
}

func TestConfigSetWorktreeLocationRecordsTheChoice(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	path := worktreeLocationTestConfig(t, "")
	command := configCmd()
	command.SetOut(io.Discard)
	command.SetArgs([]string{"set", "worktree_location", "machine:~/trees", "--config", path})
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	loaded, err := loadLocalConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if location, ok := loaded.ConfiguredWorktreeLocation(); !ok || location != (config.WorktreeLocation{Mode: config.WorktreeLocationMachine, Root: filepath.Join(home, "trees")}) {
		t.Fatalf("location = %+v, %v", location, ok)
	}
	command = configCmd()
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	command.SetArgs([]string{"set", "worktree_location", "home", "--config", path})
	if err := command.Execute(); err == nil || !strings.Contains(err.Error(), "repository, repository:<dir>, machine, or machine:<root>") {
		t.Fatalf("invalid value error = %v", err)
	}
}

// A location write keeps every other authored key, including execution keys
// the client loader ignores, and the comments beside them
// (component-git-delivery).
func TestWriteWorktreeLocationKeepsIgnoredExecutionKeys(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "conveyor.yaml")
	original := "# local settings\nharnesses: [] # retired\nkit_permissions: []\nworktree_root: /srv/trees\n"
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeWorktreeLocation(path, config.WorktreeLocation{Mode: config.WorktreeLocationMachine, Root: "/srv/new-trees"}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"# local settings", "harnesses: [] # retired", "kit_permissions: []", "worktree_location:\n    mode: machine\n    root: /srv/new-trees"} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("written document lacks %q:\n%s", want, data)
		}
	}
	if strings.Contains(string(data), "worktree_root") {
		t.Fatalf("legacy worktree_root survived:\n%s", data)
	}
}

// A refused location changes no existing file and creates no missing one.
func TestInvalidWorktreeLocationLeavesFilesUntouched(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, value := range []string{"machine:relative", "repository:a/b", "repository:#trees", "repository:!trees", "repository:[trees]", "repository:tr*es", "home"} {
		existing := worktreeLocationTestConfig(t, "  mode: machine\n")
		before, err := os.ReadFile(existing)
		if err != nil {
			t.Fatal(err)
		}
		missing := filepath.Join(t.TempDir(), "conveyor.yaml")
		for _, path := range []string{existing, missing} {
			command := configCmd()
			command.SetOut(io.Discard)
			command.SetErr(io.Discard)
			command.SetArgs([]string{"set", "worktree_location", value, "--config", path})
			if err := command.Execute(); err == nil {
				t.Fatalf("config set accepted %q for %s", value, path)
			}
		}
		after, err := os.ReadFile(existing)
		if err != nil {
			t.Fatal(err)
		}
		if string(after) != string(before) {
			t.Fatalf("%q changed the existing file", value)
		}
		if _, statErr := os.Stat(missing); !os.IsNotExist(statErr) {
			t.Fatalf("%q created %s: %v", value, missing, statErr)
		}
		entries, err := os.ReadDir(filepath.Dir(existing))
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 {
			t.Fatalf("%q left temporary files beside the config: %v", value, entries)
		}
	}
}

func TestLocalConfigPathPrecedence(t *testing.T) {
	cwd := t.TempDir()
	configRoot := t.TempDir()
	t.Chdir(cwd)
	t.Setenv("CONVEYOR_CONFIG", "")
	previousUserConfigDir := userConfigDir
	userConfigDir = func() (string, error) { return configRoot, nil }
	t.Cleanup(func() { userConfigDir = previousUserConfigDir })

	userDefault := filepath.Join(configRoot, "conveyor", localConfigName)
	assertResolvedLocalConfig(t, nil, "", userDefault, "user default")
	if err := os.MkdirAll(filepath.Dir(userDefault), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(userDefault, []byte("user"), 0o600); err != nil {
		t.Fatal(err)
	}
	assertResolvedLocalConfig(t, nil, "", userDefault, "user default")

	cwdPath := filepath.Join(cwd, localConfigName)
	if err := os.WriteFile(cwdPath, []byte("cwd"), 0o600); err != nil {
		t.Fatal(err)
	}
	assertResolvedLocalConfig(t, nil, "", cwdPath, "working-directory file")

	t.Setenv("CONVEYOR_CONFIG", "env.yaml")
	assertResolvedLocalConfig(t, nil, "", filepath.Join(cwd, "env.yaml"), "environment CONVEYOR_CONFIG")

	command := &cobra.Command{Use: "test"}
	var flagValue string
	command.Flags().StringVar(&flagValue, "config", "", "")
	if err := command.Flags().Set("config", "flag.yaml"); err != nil {
		t.Fatal(err)
	}
	assertResolvedLocalConfig(t, command, flagValue, filepath.Join(cwd, "flag.yaml"), "flag")
}

func TestLocalConfigPathReportsUserConfigError(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("CONVEYOR_CONFIG", "")
	previousUserConfigDir := userConfigDir
	userConfigDir = func() (string, error) { return "", errors.New("unavailable") }
	t.Cleanup(func() { userConfigDir = previousUserConfigDir })
	if _, err := resolveLocalConfigPath(nil, ""); err == nil || !strings.Contains(err.Error(), "unavailable") {
		t.Fatalf("error = %v", err)
	}
}

func assertResolvedLocalConfig(t *testing.T, command *cobra.Command, flagValue, wantPath, wantSource string) {
	t.Helper()
	resolved, err := resolveLocalConfigPath(command, flagValue)
	if err != nil {
		t.Fatal(err)
	}
	wantPath, err = filepath.Abs(wantPath)
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Path != wantPath || resolved.Source != wantSource {
		t.Fatalf("resolved=%+v want path=%q source=%q", resolved, wantPath, wantSource)
	}
}

// A location write puts a new file with mode 0600 in place of the old one. The
// write runs in a process of its own with umask 000, which hides no broad mode
// and changes no other test (component-git-delivery).
func TestB96LocationFile(t *testing.T) {
	const helper = "B96_GIT_LOCATION_FILE"
	for _, name := range []string{"create", "replace"} {
		t.Run(name, func(t *testing.T) {
			if os.Getenv(helper) == name {
				b96GitWriteLocationFile(t, name == "replace")
				return
			}
			executable, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), b96GitWait)
			defer cancel()
			child := exec.CommandContext(ctx, executable, "-test.v", "-test.count=1", "-test.run=^TestB96LocationFile$/^"+name+"$")
			child.Env = append(os.Environ(), helper+"="+name)
			output, err := child.CombinedOutput()
			if err != nil || !strings.Contains(string(output), "--- PASS: TestB96LocationFile/"+name+" ") {
				t.Fatalf("location write in its own process: %v\n%s", err, output)
			}
		})
	}
}

func b96GitWriteLocationFile(t *testing.T, replace bool) {
	t.Helper()
	syscall.Umask(0)
	directory := t.TempDir()
	t.Setenv("HOME", directory)
	stat := func(path string) os.FileInfo {
		t.Helper()
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		return info
	}
	control := filepath.Join(directory, "control")
	if err := os.WriteFile(control, nil, 0o666); err != nil {
		t.Fatal(err)
	}
	if mode := stat(control).Mode(); mode != 0o666 {
		t.Fatalf("umask hides modes: control = %v", mode)
	}

	path, link := filepath.Join(directory, "conveyor.yaml"), filepath.Join(directory, "old")
	const original = "worktree_location:\n    mode: machine\n    root: /srv/b96-old\n"
	if replace {
		if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatal(err)
		}
		if mode := stat(path).Mode(); mode != 0o644 {
			t.Fatalf("existing mode = %v", mode)
		}
		// The second name keeps the old file, so a write in place changes it.
		if err := os.Link(path, link); err != nil {
			t.Fatal(err)
		}
	} else if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("location file exists before the write: %v", err)
	}

	want := config.WorktreeLocation{Mode: config.WorktreeLocationMachine, Root: "/srv/b96-new"}
	if err := writeWorktreeLocation(path, want); err != nil {
		t.Fatal(err)
	}
	loaded, err := loadLocalConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if location, ok := loaded.ConfiguredWorktreeLocation(); !ok || location != want {
		t.Errorf("location = %+v, %v; want %+v", location, ok, want)
	}
	written := stat(path)
	if !replace {
		if written.Mode() != 0o600 {
			t.Errorf("created mode not 0600: %v", written.Mode())
		}
		return
	}
	if written.Mode() != 0o600 {
		t.Errorf("replacement mode not 0600: %v", written.Mode())
	}
	old, err := os.ReadFile(link)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(written, stat(link)) || string(old) != original {
		t.Errorf("old inode reused: old file = %q", old)
	}
}
