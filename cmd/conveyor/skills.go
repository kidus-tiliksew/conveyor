package main

import (
	"bytes"
	"crypto/rand"
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/releaseinfo"
	"github.com/spf13/cobra"
)

const skillsOwnerPrefix = "<!-- conveyor:skills-install owner=v1 version="

// embeddedSkills is the release-carried snapshot of the repository's agent
// skill wrappers and the canonical playbooks those wrappers consume
// (req-agent-guidance-install REQ-1/AC-1.1; component-cli-onboarding,
// Embedded skills).
//
//go:embed skills_assets/*/*
var embeddedSkills embed.FS

type embeddedSkillFile struct {
	assetPath   string
	sourcePath  string
	relative    string
	rewriteFrom string
	rewriteTo   string
	skill       bool
}

var embeddedSkillManifest = []embeddedSkillFile{
	{
		assetPath:   "skills_assets/conveyor-kit/SKILL.md",
		sourcePath:  ".claude/skills/conveyor-kit/SKILL.md",
		relative:    "conveyor-kit/SKILL.md",
		rewriteFrom: "[docs/playbooks/conveyor-kit.md](../../../docs/playbooks/conveyor-kit.md)",
		rewriteTo:   "[conveyor-kit.md](conveyor-kit.md)",
		skill:       true,
	},
	{
		assetPath:  "skills_assets/conveyor-kit/conveyor-kit.md",
		sourcePath: "docs/playbooks/conveyor-kit.md",
		relative:   "conveyor-kit/conveyor-kit.md",
	},
	{
		assetPath:   "skills_assets/conveyor-kit-verify/SKILL.md",
		sourcePath:  ".claude/skills/conveyor-kit-verify/SKILL.md",
		relative:    "conveyor-kit-verify/SKILL.md",
		rewriteFrom: "[docs/playbooks/conveyor-kit-verify.md](../../../docs/playbooks/conveyor-kit-verify.md)",
		rewriteTo:   "[conveyor-kit-verify.md](conveyor-kit-verify.md)",
		skill:       true,
	},
	{
		assetPath:  "skills_assets/conveyor-kit-verify/conveyor-kit-verify.md",
		sourcePath: "docs/playbooks/conveyor-kit-verify.md",
		relative:   "conveyor-kit-verify/conveyor-kit-verify.md",
	},
	{
		assetPath:   "skills_assets/conveyor-testing-doc/SKILL.md",
		sourcePath:  ".claude/skills/conveyor-testing-doc/SKILL.md",
		relative:    "conveyor-testing-doc/SKILL.md",
		rewriteFrom: "[docs/playbooks/conveyor-testing-doc.md](../../../docs/playbooks/conveyor-testing-doc.md)",
		rewriteTo:   "[conveyor-testing-doc.md](conveyor-testing-doc.md)",
		skill:       true,
	},
	{
		assetPath:  "skills_assets/conveyor-testing-doc/conveyor-testing-doc.md",
		sourcePath: "docs/playbooks/conveyor-testing-doc.md",
		relative:   "conveyor-testing-doc/conveyor-testing-doc.md",
	},
	// The plain-English profile ships as its own skill so every factory reads
	// the same rules and glossary (component-cli-onboarding clause 41;
	// DEC-126(1), (5)).
	{
		assetPath:   "skills_assets/conveyor-plain-english/SKILL.md",
		sourcePath:  ".claude/skills/conveyor-plain-english/SKILL.md",
		relative:    "conveyor-plain-english/SKILL.md",
		rewriteFrom: "[docs/playbooks/conveyor-plain-english.md](../../../docs/playbooks/conveyor-plain-english.md)",
		rewriteTo:   "[conveyor-plain-english.md](conveyor-plain-english.md)",
		skill:       true,
	},
	{
		assetPath:   "skills_assets/conveyor-plain-english/conveyor-plain-english.md",
		sourcePath:  "docs/playbooks/conveyor-plain-english.md",
		relative:    "conveyor-plain-english/conveyor-plain-english.md",
		rewriteFrom: "[docs/writing-documents.md](../writing-documents.md)",
		rewriteTo:   "[writing-documents.md](../conveyor-plan/writing-documents.md)",
	},
	{
		assetPath:   "skills_assets/conveyor-coordinate/SKILL.md",
		sourcePath:  ".claude/skills/conveyor-coordinate/SKILL.md",
		relative:    "conveyor-coordinate/SKILL.md",
		rewriteFrom: "[docs/playbooks/conveyor-coordinate.md](../../../docs/playbooks/conveyor-coordinate.md)",
		rewriteTo:   "[conveyor-coordinate.md](conveyor-coordinate.md)",
		skill:       true,
	},
	{
		assetPath:  "skills_assets/conveyor-coordinate/conveyor-coordinate.md",
		sourcePath: "docs/playbooks/conveyor-coordinate.md",
		relative:   "conveyor-coordinate/conveyor-coordinate.md",
	},
	{
		assetPath:   "skills_assets/conveyor-work/SKILL.md",
		sourcePath:  ".claude/skills/conveyor-work/SKILL.md",
		relative:    "conveyor-work/SKILL.md",
		rewriteFrom: "[docs/playbooks/conveyor-work.md](../../../docs/playbooks/conveyor-work.md)",
		rewriteTo:   "[conveyor-work.md](conveyor-work.md)",
		skill:       true,
	},
	{
		assetPath:  "skills_assets/conveyor-work/conveyor-work.md",
		sourcePath: "docs/playbooks/conveyor-work.md",
		relative:   "conveyor-work/conveyor-work.md",
	},
	{
		assetPath:   "skills_assets/conveyor-plan/SKILL.md",
		sourcePath:  ".claude/skills/conveyor-plan/SKILL.md",
		relative:    "conveyor-plan/SKILL.md",
		rewriteFrom: "[docs/playbooks/conveyor-planning.md](../../../docs/playbooks/conveyor-planning.md)",
		rewriteTo:   "[conveyor-planning.md](conveyor-planning.md)",
		skill:       true,
	},
	{
		assetPath:   "skills_assets/conveyor-plan/conveyor-planning.md",
		sourcePath:  "docs/playbooks/conveyor-planning.md",
		relative:    "conveyor-plan/conveyor-planning.md",
		rewriteFrom: "[docs/writing-documents.md](../writing-documents.md)",
		rewriteTo:   "[writing-documents.md](writing-documents.md)",
	},
	// The writing guide ships beside the planning playbook, so a repository
	// that is not Conveyor's own can still open the rules the playbook links to.
	{
		assetPath:   "skills_assets/conveyor-plan/writing-documents.md",
		sourcePath:  "docs/writing-documents.md",
		relative:    "conveyor-plan/writing-documents.md",
		rewriteFrom: "[planning playbook](playbooks/conveyor-planning.md)",
		rewriteTo:   "[planning playbook](conveyor-planning.md)",
	},
	{
		assetPath:   "skills_assets/conveyor-file-tasks/SKILL.md",
		sourcePath:  ".claude/skills/conveyor-file-tasks/SKILL.md",
		relative:    "conveyor-file-tasks/SKILL.md",
		rewriteFrom: "[docs/playbooks/conveyor-task-filing.md](../../../docs/playbooks/conveyor-task-filing.md)",
		rewriteTo:   "[conveyor-task-filing.md](conveyor-task-filing.md)",
		skill:       true,
	},
	{
		assetPath:  "skills_assets/conveyor-file-tasks/conveyor-task-filing.md",
		sourcePath: "docs/playbooks/conveyor-task-filing.md",
		relative:   "conveyor-file-tasks/conveyor-task-filing.md",
	},
	// The setup playbook ships as a skill whose content matches the
	// published playbook of the same release (req-agent-guided-setup AC-1.3).
	{
		assetPath:   "skills_assets/conveyor-install/SKILL.md",
		sourcePath:  ".claude/skills/conveyor-install/SKILL.md",
		relative:    "conveyor-install/SKILL.md",
		rewriteFrom: "[docs/playbooks/conveyor-install.md](../../../docs/playbooks/conveyor-install.md)",
		rewriteTo:   "[conveyor-install.md](conveyor-install.md)",
		skill:       true,
	},
	{
		assetPath:  "skills_assets/conveyor-install/conveyor-install.md",
		sourcePath: "docs/playbooks/conveyor-install.md",
		relative:   "conveyor-install/conveyor-install.md",
	},
}

type skillInstallFile struct {
	embeddedSkillFile
	tool       string
	target     string
	content    []byte
	prior      []byte
	mode       fs.FileMode
	exists     bool
	status     string
	safetyRoot string
	// writes holds what this run left on disk for the file: the folders it made,
	// outermost first, and then the file. A later failure undoes only these.
	writes []installWrite
}

type skillTool struct {
	name        string
	binary      string
	root        string
	projectRoot string
	legacyPath  string
}

type skillDestination struct {
	tool       skillTool
	root       string
	legacyPath string
}

type skillInstallReport struct {
	tool   string
	status string
	target string
}

// supportedSkillTools maps each detected agent binary to its native skill
// destination (req-agent-guidance-install AC-1.5, AC-1.6). The user and
// project roots are the ones component-cli-onboarding "Public surfaces"
// lists.
var supportedSkillTools = []skillTool{
	{name: "claude", binary: "claude", root: ".claude/skills"},
	{name: "codex", binary: "codex", root: ".codex/skills", legacyPath: ".codex/plugins/cache/personal/conveyor/0.1.0"},
	{name: "cursor", binary: "cursor-agent", root: ".cursor/skills"},
	{name: "opencode", binary: "opencode", root: ".config/opencode/skills", projectRoot: ".opencode/skills"},
	{name: "antigravity", binary: "agy", root: ".gemini/config/skills", projectRoot: ".agents/skills"},
}

func skillsCmd() *cobra.Command {
	command := &cobra.Command{Use: "skills", Short: "Manage Conveyor's embedded agent skills"}
	command.AddCommand(skillsInstallCmd())
	return command
}

func skillsInstallCmd() *cobra.Command {
	return skillsInstallCmdWithLookPath(exec.LookPath)
}

func skillsInstallCmdWithLookPath(lookPath func(string) (string, error)) *cobra.Command {
	var project, list, force bool
	var selectedTool string
	command := &cobra.Command{
		Use:   "install",
		Short: "Install Conveyor's embedded agent skills",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			base, err := skillsInstallBase(project)
			if err != nil {
				return err
			}
			tools, err := selectSkillTools(selectedTool, lookPath)
			if err != nil {
				return err
			}
			destinations := skillDestinations(base, tools, project)
			if list {
				return listEmbeddedSkillsForDestinations(cmd, base, destinations, releaseinfo.Version)
			}
			results, reports, err := installEmbeddedSkillsForDestinationsWithForce(base, destinations, releaseinfo.Version, force)
			if err != nil {
				return err
			}
			for _, result := range results {
				fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\t%s\n", result.tool, result.status, result.target)
			}
			for _, report := range reports {
				fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\t%s\n", report.tool, report.status, report.target)
			}
			return nil
		},
	}
	command.Flags().BoolVar(&project, "project", false, "install under each tool's project skills directory instead of the user-global directory")
	command.Flags().BoolVar(&list, "list", false, "list embedded files and their installed state without writing")
	command.Flags().StringVar(&selectedTool, "tool", "", "install only for one detected tool (claude, codex, cursor, opencode, or antigravity)")
	command.Flags().BoolVar(&force, "force", false, "allow replacing managed skills installed by a newer Conveyor release")
	return command
}

func skillsInstallBase(project bool) (string, error) {
	var base string
	var err error
	if project {
		base, err = os.Getwd()
	} else {
		base, err = os.UserHomeDir()
	}
	if err != nil {
		return "", fmt.Errorf("resolve skills destination: %w", err)
	}
	base, err = filepath.Abs(base)
	if err != nil {
		return "", fmt.Errorf("resolve skills destination: %w", err)
	}
	base, err = filepath.EvalSymlinks(base)
	if err != nil {
		return "", fmt.Errorf("resolve skills destination %s: %w", base, err)
	}
	return base, nil
}

func skillsDestination(project bool) (string, string, error) {
	base, err := skillsInstallBase(project)
	if err != nil {
		return "", "", err
	}
	return base, filepath.Join(base, ".claude", "skills"), nil
}

func selectSkillTools(selected string, lookPath func(string) (string, error)) ([]skillTool, error) {
	selected = strings.TrimSpace(strings.ToLower(selected))
	var tools []skillTool
	known := false
	for _, tool := range supportedSkillTools {
		if selected != "" && selected != tool.name {
			continue
		}
		known = true
		if _, err := lookPath(tool.binary); err == nil {
			tools = append(tools, tool)
		} else if selected != "" {
			return nil, fmt.Errorf("selected tool %q is not available on PATH", selected)
		}
	}
	if selected != "" && !known {
		return nil, fmt.Errorf("unsupported tool %q; supported tools: claude, codex, cursor, opencode, antigravity", selected)
	}
	if len(tools) == 0 {
		return nil, fmt.Errorf("no supported agent tooling detected on PATH (looked for claude, codex, cursor, opencode, and agy)")
	}
	return tools, nil
}

func skillDestinations(base string, tools []skillTool, project bool) []skillDestination {
	destinations := make([]skillDestination, 0, len(tools))
	for _, tool := range tools {
		root := tool.root
		if project && tool.projectRoot != "" {
			root = tool.projectRoot
		}
		destination := skillDestination{tool: tool, root: filepath.Join(base, filepath.FromSlash(root))}
		if tool.legacyPath != "" {
			destination.legacyPath = filepath.Join(base, filepath.FromSlash(tool.legacyPath))
		}
		destinations = append(destinations, destination)
	}
	return destinations
}

func listEmbeddedSkills(cmd *cobra.Command, base, root, version string) error {
	destination := skillDestination{tool: supportedSkillTools[0], root: root}
	return listEmbeddedSkillsForDestinations(cmd, base, []skillDestination{destination}, version)
}

func listEmbeddedSkillsForDestinations(cmd *cobra.Command, base string, destinations []skillDestination, version string) error {
	fmt.Fprintf(cmd.OutOrStdout(), "embedded release %s\n", version)
	for _, destination := range destinations {
		plan, err := buildSkillInstallPlanForTool(base, destination, version, false)
		if err != nil {
			return err
		}
		for _, item := range plan {
			status := item.status
			if status == "created" {
				status = "not installed (would create)"
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\t%s\t%s\t%s\n", item.tool, item.relative, item.sourcePath, item.target, status)
		}
		if exists, err := legacySkillArtifactExists(base, destination); err != nil {
			return err
		} else if exists {
			fmt.Fprintf(cmd.OutOrStdout(), "%s\tlegacy plugin\t%s\tunmanaged (left untouched)\n", destination.tool.name, destination.legacyPath)
		}
	}
	return nil
}

// installEmbeddedSkills preflights the complete set before writing and only
// refreshes files carrying Conveyor's marker (req-agent-guidance-install
// AC-1.2, AC-1.3, AC-1.4; component-cli-onboarding, conveyor skills install).
func installEmbeddedSkills(base, root, version string) ([]skillInstallFile, error) {
	destination := skillDestination{tool: supportedSkillTools[0], root: root}
	plan, _, err := installEmbeddedSkillsForDestinations(base, []skillDestination{destination}, version)
	return plan, err
}

func installEmbeddedSkillsForDestinations(base string, destinations []skillDestination, version string) ([]skillInstallFile, []skillInstallReport, error) {
	return installEmbeddedSkillsForDestinationsWithForce(base, destinations, version, false)
}

func installEmbeddedSkillsForDestinationsWithForce(base string, destinations []skillDestination, version string, force bool) ([]skillInstallFile, []skillInstallReport, error) {
	return installEmbeddedSkillsWithRename(base, destinations, version, force, os.Rename)
}

// installEmbeddedSkillsWithRename takes the rename step as an argument, so a
// caller can make one publication fail without a switch shared by all runs.
func installEmbeddedSkillsWithRename(base string, destinations []skillDestination, version string, force bool, rename func(string, string) error) (results []skillInstallFile, reports []skillInstallReport, err error) {
	// Every write is recorded as it happens. A failed run undoes the record from
	// the newest entry back, so each folder is empty when its turn comes.
	var writes []installWrite
	defer func() {
		if err == nil {
			return
		}
		results, reports = nil, nil
		if undoErr := undoInstallWrites(writes); undoErr != nil {
			err = errors.Join(err, undoErr)
		}
	}()
	active, reports, err := activeSkillDestinations(base, destinations)
	if err != nil {
		return nil, nil, err
	}
	plan := make([]skillInstallFile, 0, len(active)*len(embeddedSkillManifest))
	for _, destination := range active {
		items, buildErr := buildSkillInstallPlanForToolWithForce(base, destination, version, true, force)
		if buildErr != nil {
			return nil, nil, buildErr
		}
		plan = append(plan, items...)
	}
	for _, item := range plan {
		if item.status == "collision" {
			return nil, nil, unownedSkillError(item.target)
		}
	}

	type stagedFile struct {
		index int
		path  string
	}
	staged := make([]stagedFile, 0, len(plan))

	for index := range plan {
		if plan[index].status == "unchanged" {
			continue
		}
		if err = ensureSafeInstallPath(plan[index].safetyRoot, plan[index].target); err != nil {
			return nil, nil, err
		}
		directory := filepath.Dir(plan[index].target)
		undoBase := plan[index].undoBase(base)
		created, mkdirErr := makeInstallDirectories(undoBase, directory)
		plan[index].writes = created
		writes = append(writes, created...)
		if mkdirErr != nil {
			return nil, nil, fmt.Errorf("create skills directory %s: %w", directory, mkdirErr)
		}
		if err = ensureSafeInstallPath(plan[index].safetyRoot, plan[index].target); err != nil {
			return nil, nil, err
		}
		temporary, createErr := os.CreateTemp(directory, ".conveyor-skills-*")
		if createErr != nil {
			return nil, nil, fmt.Errorf("stage %s: %w", plan[index].target, createErr)
		}
		temporaryPath := temporary.Name()
		// Recorded before the first write, so a failed write leaves no file.
		writes = append(writes, stagedWrite(undoBase, temporary))
		if chmodErr := temporary.Chmod(0o644); chmodErr != nil {
			_ = temporary.Close()
			return nil, nil, fmt.Errorf("set permissions on staged %s: %w", plan[index].target, chmodErr)
		}
		if _, writeErr := temporary.Write(plan[index].content); writeErr != nil {
			_ = temporary.Close()
			return nil, nil, fmt.Errorf("stage %s: %w", plan[index].target, writeErr)
		}
		if syncErr := temporary.Sync(); syncErr != nil {
			_ = temporary.Close()
			return nil, nil, fmt.Errorf("sync staged %s: %w", plan[index].target, syncErr)
		}
		if closeErr := temporary.Close(); closeErr != nil {
			return nil, nil, fmt.Errorf("close staged %s: %w", plan[index].target, closeErr)
		}
		writes[len(writes)-1].content = plan[index].content
		staged = append(staged, stagedFile{index: index, path: temporaryPath})
	}

	// Re-run the full preflight after staging so a collision or symlink that
	// appeared while files were prepared cannot be overwritten.
	for _, destination := range active {
		rechecked, recheckErr := buildSkillInstallPlanForToolWithForce(base, destination, version, true, force)
		if recheckErr != nil {
			return nil, nil, recheckErr
		}
		for _, item := range rechecked {
			if item.status == "collision" {
				return nil, nil, unownedSkillError(item.target)
			}
		}
	}

	for _, item := range staged {
		if err = ensureSafeInstallPath(plan[item.index].safetyRoot, plan[item.index].target); err == nil {
			err = rename(item.path, plan[item.index].target)
		}
		if err != nil {
			return nil, nil, fmt.Errorf("install %s: %w", plan[item.index].target, err)
		}
		published := &plan[item.index]
		writes = publishWrite(writes, item.path, installWrite{base: published.undoBase(base), target: published.target, prior: published.prior, mode: published.mode, existed: published.exists})
		published.writes = append(published.writes, writes[len(writes)-1])
	}
	return plan, reports, nil
}

// undoBase is the outermost folder that an undo checks for links. A tool root
// can reach outside the chosen base through a link that a person set up. The
// installer resolved that link, so the check starts at the resolved folder.
func (item skillInstallFile) undoBase(base string) string {
	if pathWithin(base, item.target) {
		return base
	}
	return item.safetyRoot
}

// makeInstallDirectories makes each missing folder by itself and returns only
// the ones it made. Another program can make one of them first, and an undo
// must leave that folder alone.
func makeInstallDirectories(base, directory string) (created []installWrite, err error) {
	var missing []string
	for path := directory; ; path = filepath.Dir(path) {
		_, err := os.Lstat(path)
		if err == nil {
			break
		}
		if !os.IsNotExist(err) {
			return nil, err
		}
		missing = append(missing, path)
	}
	for index := len(missing) - 1; index >= 0; index-- {
		err := os.Mkdir(missing[index], 0o755)
		if err == nil {
			created = append(created, installWrite{base: base, target: missing[index], kind: fs.ModeDir}.identified())
		} else if !os.IsExist(err) {
			return created, err
		}
	}
	return created, nil
}

// installWrite is one path that a run made or replaced, with what the path held
// before. The skill installer and repo init undo a failed run through it.
type installWrite struct {
	// base is the outermost folder whose contents belong to the run. No folder
	// between it and the target can be a link when the undo runs.
	base   string
	target string
	// kind is the type of file the run left: zero for a regular file,
	// fs.ModeDir or fs.ModeSymlink.
	kind fs.FileMode
	link string
	// file identifies what the run left, and content holds the bytes it wrote
	// there. Content is nil while a staged file is not complete.
	file    fs.FileInfo
	content []byte
	prior   []byte
	mode    fs.FileMode
	existed bool
}

// stagedWrite records a new staged file by its open handle, so the record names
// that file even if another program takes over the path.
func stagedWrite(base string, file *os.File) installWrite {
	write := installWrite{base: base, target: file.Name()}
	if info, err := file.Stat(); err == nil {
		write.file = info
	}
	return write
}

// identified reads the identity of a folder or link that the run has just made.
// Without an identity the undo leaves the path alone and names it.
func (write installWrite) identified() installWrite {
	if info, err := os.Lstat(write.target); err == nil {
		write.file = info
	}
	return write
}

// publishWrite replaces the record of a staged file with the record of the path
// it moved to. The staged name is free again, so another program can use it, and
// the undo has no claim on it.
func publishWrite(writes []installWrite, staged string, published installWrite) []installWrite {
	index := slices.IndexFunc(writes, func(write installWrite) bool { return write.target == staged })
	published.file, published.content = writes[index].file, writes[index].content
	return append(slices.Delete(writes, index, index+1), published)
}

// undoFailure names one path that a failed run could not put back. Its type
// tells a caller that something the run wrote is still there.
type undoFailure struct {
	path string
	err  error
}

func (failure *undoFailure) Error() string {
	return fmt.Sprintf("could not undo the change to %s: %v", failure.path, failure.err)
}

func (failure *undoFailure) Unwrap() error { return failure.err }

// undoInstallWrites undoes every write, newest first. One failure does not stop
// the others, and the returned error names each path that stays.
func undoInstallWrites(writes []installWrite) error {
	var failed error
	for index := len(writes) - 1; index >= 0; index-- {
		if err := writes[index].undo(); err != nil {
			failed = errors.Join(failed, &undoFailure{path: writes[index].target, err: err})
		}
	}
	return failed
}

func (write installWrite) undo() error {
	present, err := write.inspect()
	if err != nil {
		return err
	}
	if write.existed {
		return write.restore()
	}
	if !present {
		return nil
	}
	// Another program can still act between this last look and the removal, or
	// the rename in a restore. The file system has no single step for both.
	if err := os.Remove(write.target); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// inspect looks at the target and its folders without following links. Another
// program can replace or edit a path after this run wrote it. That file is not
// this run's to change, so anything but the file and content that the run left
// is an error.
func (write installWrite) inspect() (present bool, err error) {
	base := filepath.Clean(write.base)
	for folder := filepath.Dir(write.target); ; folder = filepath.Dir(folder) {
		info, err := os.Lstat(folder)
		if err != nil && !os.IsNotExist(err) {
			return false, err
		}
		if err == nil && !info.IsDir() {
			return false, fmt.Errorf("%s is no longer a folder", folder)
		}
		if folder == base || folder == filepath.Dir(folder) {
			break
		}
	}
	info, err := os.Lstat(write.target)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if info.Mode().Type() != write.kind || !os.SameFile(info, write.file) {
		return true, errInstallPathReplaced
	}
	switch {
	case write.kind == fs.ModeSymlink:
		link, err := os.Readlink(write.target)
		if err != nil {
			return true, err
		}
		if link != write.link {
			return true, errInstallPathReplaced
		}
	case write.kind == 0 && write.content != nil:
		content, err := os.ReadFile(write.target)
		if err != nil {
			return true, err
		}
		if !bytes.Equal(content, write.content) {
			return true, errInstallPathReplaced
		}
	}
	return true, nil
}

var errInstallPathReplaced = errors.New("another program replaced or changed it")

// restore puts the old bytes back through a new file that only its owner can
// read, and moves it into place once it has the old mode. The published file
// can be more open than the old one, so the old bytes never go into it.
func (write installWrite) restore() error {
	restored, err := write.stageRestore()
	if err != nil {
		return err
	}
	defer restored.folder.Close()
	return restored.finish()
}

// stagedRestore is a restored file that is not in place yet. It keeps its
// folder open, so its cleanup stays in that folder when another program puts a
// link at the folder's path.
type stagedRestore struct {
	write  installWrite
	folder *os.Root
	name   string
	file   fs.FileInfo
	// complete is false until the file holds all the old bytes. Before that,
	// there are no bytes to compare.
	complete bool
}

func (write installWrite) stageRestore() (*stagedRestore, error) {
	folder, err := os.OpenRoot(filepath.Dir(write.target))
	if err != nil {
		return nil, err
	}
	restored := &stagedRestore{write: write, folder: folder, name: ".conveyor-restore-" + rand.Text()}
	file, err := folder.OpenFile(restored.name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, errors.Join(err, folder.Close())
	}
	info, statErr := file.Stat()
	restored.file = info
	_, writeErr := file.Write(write.prior)
	mode := write.mode & (fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky)
	if err := errors.Join(statErr, writeErr, file.Chmod(mode), file.Sync(), file.Close()); err != nil {
		return nil, errors.Join(err, restored.discard(), folder.Close())
	}
	restored.complete = true
	return restored, nil
}

// path is where the restored file is while its folder is still in place.
func (restored *stagedRestore) path() string {
	return filepath.Join(filepath.Dir(restored.write.target), restored.name)
}

// finish moves the restored file into place. Both paths can change while the
// bytes are written, so it looks at the file it moves and at the target first.
func (restored *stagedRestore) finish() error {
	present, stagedErr := restored.inspect()
	_, err := restored.write.inspect()
	if stagedErr != nil {
		return errors.Join(err, stagedErr)
	}
	if err == nil && !present {
		err = fmt.Errorf("another program removed %s", restored.path())
	}
	if err == nil {
		err = restored.sameFolder()
	}
	if err == nil {
		err = os.Rename(restored.path(), restored.write.target)
	}
	if err != nil {
		return errors.Join(err, restored.discard())
	}
	return nil
}

// sameFolder checks that the path of the folder still leads to the open folder.
// The rename goes through the path, so in another folder it would move a file
// that nobody checked.
func (restored *stagedRestore) sameFolder() error {
	folder := filepath.Dir(restored.write.target)
	opened, err := restored.folder.Stat(".")
	if err != nil {
		return err
	}
	current, err := os.Lstat(folder)
	if err != nil {
		return err
	}
	if !os.SameFile(opened, current) {
		return fmt.Errorf("%s: %w", folder, errInstallPathReplaced)
	}
	return nil
}

// inspect looks at the restored file through the open folder. Only the file
// that the run made, with the bytes that it wrote, is this run's to move or to
// remove.
func (restored *stagedRestore) inspect() (present bool, err error) {
	info, err := restored.folder.Lstat(restored.name)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err == nil && (!info.Mode().IsRegular() || !os.SameFile(info, restored.file)) {
		err = errInstallPathReplaced
	}
	if err == nil && restored.complete {
		err = restored.compare()
	}
	if err != nil {
		return true, fmt.Errorf("%s: %w", restored.path(), err)
	}
	return true, nil
}

func (restored *stagedRestore) compare() error {
	file, err := restored.folder.Open(restored.name)
	if err != nil {
		return err
	}
	defer file.Close()
	content, err := io.ReadAll(file)
	if err == nil && !bytes.Equal(content, restored.write.prior) {
		err = errInstallPathReplaced
	}
	return err
}

// discard removes the restored file from the folder where it was made.
func (restored *stagedRestore) discard() error {
	present, err := restored.inspect()
	if err != nil || !present {
		return err
	}
	if err := restored.folder.Remove(restored.name); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove %s: %w", restored.path(), err)
	}
	return nil
}

// unownedSkillError refuses a skill file that Conveyor did not write. The file
// can hold a person's own work, so no option replaces it. The check before
// staging and the check before publication share this one message.
func unownedSkillError(target string) error {
	return fmt.Errorf("Conveyor did not write %s and will not replace it. Move the file aside. Then run the command again.", target)
}

func buildSkillInstallPlan(base, root, version string, rejectUnsafe bool) ([]skillInstallFile, error) {
	destination := skillDestination{tool: supportedSkillTools[0], root: root}
	return buildSkillInstallPlanForTool(base, destination, version, rejectUnsafe)
}

func buildSkillInstallPlanForTool(base string, destination skillDestination, version string, rejectUnsafe bool) ([]skillInstallFile, error) {
	return buildSkillInstallPlanForToolWithForce(base, destination, version, rejectUnsafe, false)
}

func buildSkillInstallPlanForToolWithForce(base string, destination skillDestination, version string, rejectUnsafe, force bool) ([]skillInstallFile, error) {
	if err := validMarkerValue(version); err != nil {
		return nil, err
	}
	absoluteBase, err := filepath.Abs(base)
	if err != nil {
		return nil, fmt.Errorf("resolve install base: %w", err)
	}
	absoluteRoot, err := filepath.Abs(destination.root)
	if err != nil {
		return nil, fmt.Errorf("resolve install root: %w", err)
	}
	if !pathWithin(absoluteBase, absoluteRoot) {
		return nil, fmt.Errorf("skills root %s is outside selected destination %s", absoluteRoot, absoluteBase)
	}
	resolvedRoot, err := resolveInstallDestination(absoluteRoot)
	if err != nil {
		return nil, err
	}
	safetyRoot, err := existingInstallAncestor(resolvedRoot)
	if err != nil {
		return nil, err
	}
	plan := make([]skillInstallFile, 0, len(embeddedSkillManifest))
	for _, asset := range embeddedSkillManifest {
		target := filepath.Join(resolvedRoot, filepath.FromSlash(asset.relative))
		if !pathWithin(resolvedRoot, target) {
			return nil, fmt.Errorf("embedded skills path %q escapes %s", asset.relative, resolvedRoot)
		}
		if safetyErr := ensureSafeInstallPath(safetyRoot, target); safetyErr != nil {
			if rejectUnsafe {
				return nil, safetyErr
			}
			plan = append(plan, skillInstallFile{embeddedSkillFile: asset, tool: destination.tool.name, target: target, mode: 0o644, status: "unsafe: " + safetyErr.Error(), safetyRoot: safetyRoot})
			continue
		}
		content, renderErr := renderEmbeddedSkill(asset, version)
		if renderErr != nil {
			return nil, renderErr
		}
		item := skillInstallFile{embeddedSkillFile: asset, tool: destination.tool.name, target: target, content: content, mode: 0o644, status: "missing", safetyRoot: safetyRoot}
		info, statErr := os.Lstat(target)
		switch {
		case statErr == nil:
			if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
				if rejectUnsafe {
					return nil, fmt.Errorf("refusing unsafe skills destination %s", target)
				}
				item.status = "unsafe"
				break
			}
			item.prior, err = os.ReadFile(target)
			if err != nil {
				return nil, fmt.Errorf("read installed skill %s: %w", target, err)
			}
			item.exists, item.mode = true, info.Mode()
			installedVersion, owned := managedSkillVersion(item.prior, asset.sourcePath)
			switch {
			case !owned:
				item.status = "collision"
			case bytes.Equal(item.prior, item.content):
				item.status = "unchanged"
			case compareReleaseVersions(installedVersion, version) > 0 && !force:
				if rejectUnsafe {
					return nil, fmt.Errorf("refusing to downgrade managed skill %s from %s to %s; rerun with --force to override", target, installedVersion, version)
				}
				item.status = "downgrade refused " + installedVersion + " -> " + version + " (use --force)"
			case compareReleaseVersions(installedVersion, version) > 0:
				item.status = "downgrade " + installedVersion + " -> " + version + " (forced)"
			default:
				item.status = "refresh " + installedVersion + " -> " + version
			}
		case os.IsNotExist(statErr):
			item.status = "created"
		default:
			return nil, fmt.Errorf("inspect skills destination %s: %w", target, statErr)
		}
		plan = append(plan, item)
	}
	sort.Slice(plan, func(i, j int) bool { return plan[i].relative < plan[j].relative })
	return plan, nil
}

// resolveInstallDestination evaluates every existing path component and then
// appends any missing suffix. This permits dotfile-manager symlinks such as
// ~/.claude while ensuring all subsequent safety checks operate on the real
// destination rather than the logical symlink path.
func resolveInstallDestination(path string) (string, error) {
	path = filepath.Clean(path)
	cursor := path
	var suffix []string
	for {
		_, err := os.Lstat(cursor)
		if err == nil {
			resolved, resolveErr := filepath.EvalSymlinks(cursor)
			if resolveErr != nil {
				return "", fmt.Errorf("resolve skills destination %s: %w", path, resolveErr)
			}
			for index := len(suffix) - 1; index >= 0; index-- {
				resolved = filepath.Join(resolved, suffix[index])
			}
			return filepath.Clean(resolved), nil
		}
		if !os.IsNotExist(err) {
			return "", fmt.Errorf("inspect skills destination %s: %w", cursor, err)
		}
		parent := filepath.Dir(cursor)
		if parent == cursor {
			return "", fmt.Errorf("resolve skills destination %s: no existing ancestor", path)
		}
		suffix = append(suffix, filepath.Base(cursor))
		cursor = parent
	}
}

func existingInstallAncestor(path string) (string, error) {
	cursor := filepath.Clean(path)
	for {
		info, err := os.Lstat(cursor)
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				return "", fmt.Errorf("refusing unsafe skills destination %s", cursor)
			}
			return cursor, nil
		}
		if !os.IsNotExist(err) {
			return "", fmt.Errorf("inspect skills destination %s: %w", cursor, err)
		}
		parent := filepath.Dir(cursor)
		if parent == cursor {
			return "", fmt.Errorf("resolve skills destination %s: no existing ancestor", path)
		}
		cursor = parent
	}
}

func compareReleaseVersions(left, right string) int {
	type releaseVersion struct {
		numbers    []int
		prerelease []string
	}
	parse := func(value string) (releaseVersion, bool) {
		value = strings.TrimPrefix(strings.TrimSpace(value), "v")
		value = strings.SplitN(value, "+", 2)[0]
		mainAndPrerelease := strings.SplitN(value, "-", 2)
		parts := strings.Split(mainAndPrerelease[0], ".")
		if len(parts) == 0 || len(parts) > 3 {
			return releaseVersion{}, false
		}
		result := make([]int, 3)
		for index, part := range parts {
			parsed, err := strconv.Atoi(part)
			if err != nil || parsed < 0 {
				return releaseVersion{}, false
			}
			result[index] = parsed
		}
		parsed := releaseVersion{numbers: result}
		if len(mainAndPrerelease) == 2 {
			if mainAndPrerelease[1] == "" {
				return releaseVersion{}, false
			}
			parsed.prerelease = strings.Split(mainAndPrerelease[1], ".")
		}
		return parsed, true
	}
	l, lok := parse(left)
	r, rok := parse(right)
	if !lok || !rok {
		return 0
	}
	for index := range l.numbers {
		if l.numbers[index] < r.numbers[index] {
			return -1
		}
		if l.numbers[index] > r.numbers[index] {
			return 1
		}
	}
	if len(l.prerelease) == 0 && len(r.prerelease) > 0 {
		return 1
	}
	if len(l.prerelease) > 0 && len(r.prerelease) == 0 {
		return -1
	}
	for index := 0; index < min(len(l.prerelease), len(r.prerelease)); index++ {
		leftPart, leftErr := strconv.Atoi(l.prerelease[index])
		rightPart, rightErr := strconv.Atoi(r.prerelease[index])
		switch {
		case leftErr == nil && rightErr == nil && leftPart != rightPart:
			if leftPart < rightPart {
				return -1
			}
			return 1
		case leftErr == nil && rightErr != nil:
			return -1
		case leftErr != nil && rightErr == nil:
			return 1
		case l.prerelease[index] < r.prerelease[index]:
			return -1
		case l.prerelease[index] > r.prerelease[index]:
			return 1
		}
	}
	if len(l.prerelease) < len(r.prerelease) {
		return -1
	}
	if len(l.prerelease) > len(r.prerelease) {
		return 1
	}
	return 0
}

func activeSkillDestinations(base string, destinations []skillDestination) ([]skillDestination, []skillInstallReport, error) {
	active := make([]skillDestination, 0, len(destinations))
	var reports []skillInstallReport
	for _, destination := range destinations {
		legacy, err := legacySkillArtifactExists(base, destination)
		if err != nil {
			return nil, nil, err
		}
		if !legacy {
			active = append(active, destination)
			continue
		}
		active = append(active, destination)
		reports = append(reports, skillInstallReport{tool: destination.tool.name, status: "skipped unmanaged legacy plugin", target: destination.legacyPath})
	}
	return active, reports, nil
}

func legacySkillArtifactExists(base string, destination skillDestination) (bool, error) {
	if destination.legacyPath == "" {
		return false, nil
	}
	if !pathWithin(base, destination.legacyPath) {
		return false, fmt.Errorf("legacy skill artifact %s is outside selected destination %s", destination.legacyPath, base)
	}
	if info, err := os.Lstat(destination.legacyPath); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return false, fmt.Errorf("refusing symlink legacy skill artifact: %s", destination.legacyPath)
	} else if err != nil && !os.IsNotExist(err) {
		return false, fmt.Errorf("inspect legacy skill artifact %s: %w", destination.legacyPath, err)
	}
	resolvedPath, err := resolveInstallDestination(destination.legacyPath)
	if err != nil {
		return false, err
	}
	info, err := os.Lstat(resolvedPath)
	switch {
	case err == nil:
		if info.Mode()&os.ModeSymlink != 0 {
			return false, fmt.Errorf("refusing symlink legacy skill artifact: %s", resolvedPath)
		}
		return true, nil
	case os.IsNotExist(err):
		return false, nil
	default:
		return false, fmt.Errorf("inspect legacy skill artifact %s: %w", resolvedPath, err)
	}
}

func renderEmbeddedSkill(asset embeddedSkillFile, version string) ([]byte, error) {
	raw, err := embeddedSkills.ReadFile(asset.assetPath)
	if err != nil {
		return nil, fmt.Errorf("read embedded skill %s: %w", asset.sourcePath, err)
	}
	content := string(raw)
	if asset.rewriteFrom != "" {
		if strings.Count(content, asset.rewriteFrom) != 1 {
			return nil, fmt.Errorf("embedded skill %s does not contain its canonical playbook reference exactly once", asset.sourcePath)
		}
		content = strings.Replace(content, asset.rewriteFrom, asset.rewriteTo, 1)
	}
	marker := skillsOwnerPrefix + version + " source=" + asset.sourcePath + " -->\n"
	if asset.skill {
		if !strings.HasPrefix(content, "---\n") {
			return nil, fmt.Errorf("embedded skill %s has no YAML frontmatter", asset.sourcePath)
		}
		frontmatterEnd := strings.Index(content[4:], "\n---\n")
		if frontmatterEnd < 0 {
			return nil, fmt.Errorf("embedded skill %s has unterminated YAML frontmatter", asset.sourcePath)
		}
		insertAt := 4 + frontmatterEnd + len("\n---\n")
		return []byte(content[:insertAt] + marker + content[insertAt:]), nil
	}
	return []byte(marker + content), nil
}

func managedSkillVersion(content []byte, source string) (string, bool) {
	limit := len(content)
	if limit > 4096 {
		limit = 4096
	}
	lines := strings.Split(string(content[:limit]), "\n")
	suffix := " source=" + source + " -->"
	for _, line := range lines {
		if strings.HasPrefix(line, skillsOwnerPrefix) && strings.HasSuffix(line, suffix) {
			version := strings.TrimSuffix(strings.TrimPrefix(line, skillsOwnerPrefix), suffix)
			if validMarkerValue(version) == nil {
				return version, true
			}
		}
	}
	return "", false
}

func validMarkerValue(version string) error {
	if strings.TrimSpace(version) == "" || strings.ContainsAny(version, "\r\n") || strings.Contains(version, "-->") {
		return fmt.Errorf("invalid release version for skills ownership marker")
	}
	return nil
}

func pathWithin(root, target string) bool {
	relative, err := filepath.Rel(root, target)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func ensureSafeInstallPath(base, target string) error {
	if !pathWithin(base, target) {
		return fmt.Errorf("skills destination %s is outside selected destination %s", target, base)
	}
	baseInfo, err := os.Lstat(base)
	if err != nil {
		return fmt.Errorf("inspect skills destination %s: %w", base, err)
	}
	if baseInfo.Mode()&os.ModeSymlink != 0 || !baseInfo.IsDir() {
		return fmt.Errorf("refusing unsafe skills destination %s", base)
	}
	relative, err := filepath.Rel(base, target)
	if err != nil {
		return fmt.Errorf("resolve skills destination %s: %w", target, err)
	}
	cursor := base
	for _, component := range strings.Split(relative, string(filepath.Separator)) {
		if component == "" || component == "." {
			continue
		}
		cursor = filepath.Join(cursor, component)
		info, statErr := os.Lstat(cursor)
		if os.IsNotExist(statErr) {
			continue
		}
		if statErr != nil {
			return fmt.Errorf("inspect skills destination %s: %w", cursor, statErr)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing symlink in skills destination: %s", cursor)
		}
		if cursor != target && !info.IsDir() {
			return fmt.Errorf("refusing non-directory in skills destination: %s", cursor)
		}
	}
	return nil
}
