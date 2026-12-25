package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/kidus-tiliksew/conveyor/cmd/conveyor/localgit"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/gitx"
	"github.com/kidus-tiliksew/conveyor/internal/releaseinfo"
	"github.com/spf13/cobra"
)

const repoInitOwnerPrefix = "<!-- conveyor:repo-init owner=v1 version="
const repoInitClose = "<!-- /conveyor:repo-init -->"

func repoCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "repo", Short: "Prepare repositories for Conveyor work"}
	cmd.AddCommand(repoInitCmd())
	return cmd
}

func repoInitCmd() *cobra.Command {
	var guidanceOnly bool
	cmd := &cobra.Command{
		Use: "init", Short: "Install repository guidance and project-scoped agent skills",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			root, err := repoInitRoot(cmd.Context())
			if err != nil {
				report := repoInitReport{out: cmd.OutOrStdout(), status: repoInitUnresolved, detail: "no repository checkout"}
				report.failed(err)
				return err
			}
			c := newClient()
			connection := repoInitConnection(cmd.Context(), root, c, c.getWorkspaceConfig)
			return prepareRepositoryWithOptions(root, releaseinfo.Version, connection.Name, connection.Base, cmd.OutOrStdout(), repoInitOptions{guidanceOnly: guidanceOnly}, installEmbeddedSkillsForDestinationsWithForce, connection)
		},
	}
	cmd.Flags().BoolVar(&guidanceOnly, "guidance-only", false, "Refresh root guidance without inspecting or installing project skills")
	return cmd
}

func repoInitRoot(ctx context.Context) (string, error) {
	root, err := repositoryRoot(ctx)
	if err != nil {
		return "", fmt.Errorf("req-agent-guidance-install REQ-2/AC-2.6: conveyor repo init requires a repository checkout")
	}
	return filepath.EvalSymlinks(root)
}

// req-agent-guidance-install AC-2.7: all fields come from one authenticated
// registration, never from a singleton fallback or inferred network target.
type repoInitContext struct{ Server, Workspace, Name, Base string }

func unresolvedRepoInitContext() repoInitContext {
	return repoInitContext{Name: "<registered-repository>", Base: "<base-branch>"}
}

func repoInitConnection(ctx context.Context, root string, c *client, lookup func() (config.VersionedDocument, error)) repoInitContext {
	missing := unresolvedRepoInitContext()
	server, ok := repoInitServer(c.base)
	if c.configErr != nil || !ok || server != c.base || c.resolved.Server.Source == "default" || c.resolved.Server.Source == "" || c.token == "" || !repoInitLabel(c.workspace) {
		return missing
	}
	origin, err := localgit.RepositoryOriginIdentity(ctx, root)
	if err != nil {
		return missing
	}
	record, err := lookup()
	if err != nil || record.Document.Workspace != c.workspace {
		return missing
	}
	var matches []config.Repo
	for _, repo := range record.Document.Repos {
		identity, err := gitx.NormalizeRepositoryIdentity(repo.URL)
		if err == nil && identity == origin {
			matches = append(matches, repo)
		}
	}
	if len(matches) != 1 || !repoInitLabel(matches[0].Name) || !repoInitLabel(matches[0].Base) {
		return missing
	}
	result := repoInitContext{Server: server, Workspace: c.workspace, Name: matches[0].Name, Base: matches[0].Base}
	for _, field := range []string{result.Server, result.Workspace, result.Name, result.Base} {
		if strings.Contains(field, c.token) {
			return missing
		}
	}
	return result
}

func repoInitLabel(value string) bool {
	if value == "" {
		return false
	}
	for _, c := range value {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("._/-", c)) {
			return false
		}
	}
	return true
}

func repoInitServer(value string) (string, bool) {
	// Restrict both raw and decoded URL text before it reaches Markdown or a
	// single-quoted shell argument. normalizeServerURL supplies CLI parity.
	safe := func(s string) bool {
		for _, c := range s {
			if c <= ' ' || c >= 127 || strings.ContainsRune("'\"`<>$\\", c) {
				return false
			}
		}
		return true
	}
	if !safe(value) {
		return "", false
	}
	canonical, err := normalizeServerURL(value)
	if err != nil {
		return "", false
	}
	u, err := url.Parse(canonical)
	if err != nil || !safe(u.Path) || u.ForceQuery || strings.ContainsAny(value, "?#") {
		return "", false
	}
	host := strings.TrimSuffix(u.Hostname(), ".")
	ip := net.ParseIP(host)
	if strings.Contains(host, "%") || host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") || ip != nil && (ip.IsLoopback() || ip.IsUnspecified()) {
		return "", false
	}
	return canonical, true
}

func renderRepoInit(version, name, base string, connection ...repoInitContext) ([]byte, error) {
	if err := validMarkerValue(version); err != nil {
		return nil, err
	}
	asset, err := embeddedSkills.ReadFile("skills_assets/conveyor-repo-init/AGENTS.md")
	if err != nil {
		return nil, err
	}
	contextText := "Connection context is unresolved. Obtain an explicit server URL and immutable workspace ID, then rerun `conveyor --server '<server>' --workspace '<workspace-id>' repo init`. Do not use a guessed endpoint."
	if len(connection) > 0 && connection[0].Server != "" {
		c := connection[0]
		contextText = fmt.Sprintf("Server: `%s`. Workspace: `%s`.\nSelect a native MCP connection whose endpoint matches this server and pass workspace `%s` on every call. MCP registration names vary by machine; registering MCP does not set CLI defaults.\nCLI example: `conveyor --server '%s' --workspace '%s' task list`.\nRefresh this owned section and the project-scoped skills through ordinary task delivery with `conveyor --server '%s' --workspace '%s' repo init`. To preserve maintained source skill wrappers, refresh only guidance with `conveyor --server '%s' --workspace '%s' repo init --guidance-only`.", c.Server, c.Workspace, c.Workspace, c.Server, c.Workspace, c.Server, c.Workspace, c.Server, c.Workspace)
	}
	return []byte(strings.NewReplacer("{{version}}", version, "{{repository}}", name, "{{base}}", base, "{{connection}}", contextText).Replace(string(asset))), nil
}

// Replace only the owned span, including neither the prefix nor the suffix.
// Ambiguous, unsupported, or incomplete markers refuse before any file is staged.
func replaceRepoInit(prior, section []byte) ([]byte, error) {
	text := string(prior)
	opening, closing := strings.Count(text, "<!-- conveyor:repo-init"), strings.Count(text, "<!-- /conveyor:repo-init")
	if opening == 0 && closing == 0 {
		separator := ""
		if len(prior) > 0 && prior[len(prior)-1] != '\n' {
			separator = "\n"
		}
		return append(append(append([]byte{}, prior...), separator...), section...), nil
	}
	if opening != 1 || closing != 1 {
		return nil, fmt.Errorf("malformed or multiple Conveyor repo-init markers")
	}
	start, end := strings.Index(text, repoInitOwnerPrefix), strings.Index(text, repoInitClose)
	if start < 0 || end < start {
		return nil, fmt.Errorf("malformed Conveyor repo-init markers")
	}
	headerEnd := strings.Index(text[start:], " -->")
	if headerEnd < len(repoInitOwnerPrefix) || start+headerEnd >= end {
		return nil, fmt.Errorf("malformed Conveyor repo-init opening marker")
	}
	if err := validMarkerValue(text[start+len(repoInitOwnerPrefix) : start+headerEnd]); err != nil {
		return nil, fmt.Errorf("malformed Conveyor repo-init version: %w", err)
	}
	end += len(repoInitClose)
	return []byte(text[:start] + strings.TrimSuffix(string(section), "\n") + text[end:]), nil
}

type repoGuidanceFile struct {
	target, link, status, staged string
	prior, content               []byte
	mode                         os.FileMode
	exists                       bool
	// skip marks an absent file that this run leaves absent. It is neither
	// written nor reported (req-agent-guidance-install AC-2.1, AC-2.4).
	skip bool
}

func planRepoGuidance(root string, section []byte) (plan []repoGuidanceFile, err error) {
	var target string
	defer func() {
		if err != nil {
			err = &os.PathError{Op: "prepare guidance", Path: target, Err: err}
		}
	}()
	// req-agent-guidance-install AC-2.1 / component-runtime: preflight the logical pair before reading
	// sections. Only a direct link to the other regular root file is supported.
	names := []string{"AGENTS.md", "CLAUDE.md"}
	plan = make([]repoGuidanceFile, 2)
	for i, name := range names {
		item := &plan[i]
		*item = repoGuidanceFile{target: filepath.Join(root, name), mode: 0o644, status: "written"}
		target = item.target
		info, statErr := os.Lstat(item.target)
		if os.IsNotExist(statErr) {
			continue
		}
		if statErr != nil {
			return nil, statErr
		}
		item.exists, item.mode = true, info.Mode()
		if info.Mode()&os.ModeSymlink != 0 {
			item.link, err = os.Readlink(item.target)
			if err != nil {
				return nil, err
			}
			other := filepath.Join(root, names[1-i])
			// Do not clean away traversal or resolve intermediate symlinks.
			if item.link != names[1-i] && item.link != "./"+names[1-i] && item.link != other {
				return nil, fmt.Errorf("refusing %s: unsafe guidance symlink", item.target)
			}
			peer, peerErr := os.Lstat(other)
			if peerErr != nil || !peer.Mode().IsRegular() {
				return nil, fmt.Errorf("refusing %s: guidance symlink target must be regular", item.target)
			}
		} else if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("refusing %s: guidance must be a regular file", item.target)
		}
	}
	// req-agent-guidance-install AC-2.1 v2: AGENTS.md is the default form. A
	// lone regular CLAUDE.md gains AGENTS.md -> CLAUDE.md; otherwise an absent
	// CLAUDE.md stays absent. A symlinked peer was refused above when absent.
	switch {
	case !plan[0].exists && plan[1].exists:
		plan[0].link = "CLAUDE.md"
	case !plan[1].exists:
		plan[1].skip = true
	}
	for i := range plan {
		item := &plan[i]
		target = item.target
		if item.link != "" || item.skip {
			continue
		}
		if item.exists {
			item.prior, err = os.ReadFile(item.target)
			if err != nil {
				return nil, err
			}
			item.status = "updated"
		}
		item.content, err = replaceRepoInit(item.prior, section)
		if err != nil {
			return nil, err
		}
		if item.exists && bytes.Equal(item.content, item.prior) {
			item.status = "unchanged"
		}
	}
	mirrorRepoGuidanceStatus(plan)
	return plan, nil
}

func mirrorRepoGuidanceStatus(plan []repoGuidanceFile) {
	for i := range plan {
		if plan[i].exists && plan[i].link != "" {
			plan[i].status = plan[1-i].status
		}
	}
}

var repoInitContextLine = regexp.MustCompile("(?m)^Server: `([^`]+)`\\. Workspace: `([^`]+)`\\.$")

// req-agent-guidance-install AC-2.9 / component-runtime: validate both prior contexts before staging any
// file. An unavailable refresh retains the owned bytes, not a reconstructed copy.
func preserveRepoInitContext(plan []repoGuidanceFile, verified bool) (bool, error) {
	var priorContext repoInitContext
	var retainedSection []byte
	sections := make(map[int][]byte)
	for i, item := range plan {
		if item.link != "" {
			continue
		}
		text := string(item.prior)
		start, end := strings.Index(text, repoInitOwnerPrefix), strings.Index(text, repoInitClose)
		if start < 0 || end < start {
			continue
		}
		section := text[start : end+len(repoInitClose)]
		fields := repoInitContextLine.FindAllStringSubmatch(section, -1)
		if len(fields) == 0 && !strings.Contains(section, "Server:") && !strings.Contains(section, "Workspace:") {
			continue
		}
		if len(fields) != 1 || strings.Count(section, "Server:") != 1 || strings.Count(section, "Workspace:") != 1 {
			return false, fmt.Errorf("malformed prior Conveyor connection context")
		}
		server, ok := repoInitServer(fields[0][1])
		if !ok || server != fields[0][1] || !repoInitLabel(fields[0][2]) {
			return false, fmt.Errorf("unsafe prior Conveyor connection context")
		}
		current := repoInitContext{Server: server, Workspace: fields[0][2]}
		if retainedSection != nil && current != priorContext {
			return false, fmt.Errorf("conflicting prior Conveyor connection contexts")
		}
		priorContext, retainedSection = current, []byte(section)
		sections[i] = retainedSection
	}
	if verified || retainedSection == nil {
		return false, nil
	}
	for i := range plan {
		item := &plan[i]
		if item.link != "" || item.skip {
			continue
		}
		section := retainedSection
		if own, ok := sections[i]; ok {
			section = own
		}
		content, err := replaceRepoInit(item.prior, append(append([]byte{}, section...), '\n'))
		if err != nil {
			return false, err
		}
		item.content = content
		if item.exists {
			item.status = "updated"
			if bytes.Equal(item.prior, content) {
				item.status = "unchanged"
			}
		}
	}
	mirrorRepoGuidanceStatus(plan)
	return true, nil
}

// prepareRepository keeps req-agent-guidance-install REQ-2/AC-2.1 through
// AC-2.5 in one preflight and rollback boundary (component-runtime, DEC-40).
// The shared skill installer retains ownership and refresh semantics unchanged.
type repoSkillInstaller func(string, []skillDestination, string, bool) ([]skillInstallFile, []skillInstallReport, error)

func prepareRepository(root, version, name, base string, out io.Writer) error {
	return prepareRepositoryWithInstaller(root, version, name, base, out, installEmbeddedSkillsForDestinationsWithForce)
}

func prepareRepositoryWithInstaller(root, version, name, base string, out io.Writer, install repoSkillInstaller, connection ...repoInitContext) error {
	return prepareRepositoryWithOptions(root, version, name, base, out, repoInitOptions{}, install, connection...)
}

// repoInitOptions holds the mode of one run and its file steps. A test replaces
// a step to make it fail in that run only.
type repoInitOptions struct {
	guidanceOnly bool
	createTemp   func(dir, pattern string) (*os.File, error)
	check        func(repoGuidanceFile) error
	symlink      func(string, string) error
	rename       func(string, string) error
}

func (options repoInitOptions) withDefaults() repoInitOptions {
	if options.createTemp == nil {
		options.createTemp = os.CreateTemp
	}
	if options.check == nil {
		options.check = checkRepoInitPrior
	}
	if options.symlink == nil {
		options.symlink = os.Symlink
	}
	if options.rename == nil {
		options.rename = os.Rename
	}
	return options
}

const (
	repoInitVerified   = "context verified"
	repoInitUnresolved = "context unresolved"
	repoInitRetained   = "context retained without reverification"
)

// repoInitReport prints the outcome of one run. A person or agent reads from it
// which connection context the guidance holds, so every run prints exactly one
// context line. The line holds only fixed text and the server and workspace that
// the guidance records, never an error or a value that failed verification.
type repoInitReport struct {
	out            io.Writer
	status, detail string
	// tool and target name what the run refused. They stay empty when the run
	// found no checkout, because there is no file to name.
	tool, target string
	sent         bool
}

func newRepoInitReport(out io.Writer, connection ...repoInitContext) *repoInitReport {
	if len(connection) > 0 && connection[0].Server != "" {
		return &repoInitReport{out: out, status: repoInitVerified, detail: connection[0].Server + " workspace " + connection[0].Workspace}
	}
	return &repoInitReport{out: out, status: repoInitUnresolved, detail: "no verified server and workspace"}
}

func (report *repoInitReport) context(suffix string) {
	if report.sent {
		return
	}
	report.sent = true
	fmt.Fprintf(report.out, "repo\t%s%s\t%s\n", report.status, suffix, report.detail)
}

// failed runs after the undo, because only its result shows whether anything
// the run wrote is still there.
func (report *repoInitReport) failed(err error) {
	suffix := ", nothing written"
	var left *undoFailure
	if errors.As(err, &left) {
		suffix = ", rollback incomplete"
	}
	report.context(suffix)
	if report.target != "" {
		fmt.Fprintf(report.out, "%s\trefused\t%s\n", report.tool, report.target)
	}
}

func (report *repoInitReport) succeeded(guidance []repoGuidanceFile, results []skillInstallFile, reports []skillInstallReport) {
	report.context("")
	for _, item := range guidance {
		if item.skip {
			continue
		}
		fmt.Fprintf(report.out, "repo\t%s\t%s\n", item.status, item.target)
	}
	for _, item := range results {
		status := "updated"
		if item.status == "created" {
			status = "written"
		} else if item.status == "unchanged" {
			status = "unchanged"
		}
		fmt.Fprintf(report.out, "%s\t%s\t%s\n", item.tool, status, item.target)
	}
	for _, item := range reports {
		fmt.Fprintf(report.out, "%s\t%s\t%s\n", item.tool, item.status, item.target)
	}
}

// installRepoSkills runs the shared installer and also returns what it wrote,
// so that a later guidance failure can undo the skills. A failed installer has
// already undone its own writes.
func installRepoSkills(install repoSkillInstaller, root string, destinations []skillDestination, version string) (results []skillInstallFile, reports []skillInstallReport, writes []installWrite, err error) {
	results, reports, err = install(root, destinations, version, false)
	if err != nil {
		return nil, nil, nil, err
	}
	for _, item := range results {
		for _, directory := range item.directories {
			writes = append(writes, installWrite{base: root, target: directory, kind: os.ModeDir})
		}
		if item.status != "unchanged" {
			writes = append(writes, item.published(root))
		}
	}
	return results, reports, writes, nil
}

func prepareRepositoryWithOptions(root, version, name, base string, out io.Writer, options repoInitOptions, install repoSkillInstaller, connection ...repoInitContext) (err error) {
	options = options.withDefaults()
	report := newRepoInitReport(out, connection...)
	// Every write is recorded as it happens, and a failed run undoes them all
	// before it reports. Each return below goes through this one place.
	var writes []installWrite
	defer func() {
		if err == nil {
			return
		}
		if undoErr := undoInstallWrites(writes); undoErr != nil {
			err = errors.Join(err, undoErr)
		}
		report.failed(err)
	}()
	refuse := func(tool, target string, err error) error {
		report.tool, report.target = tool, target
		return err
	}
	section, err := renderRepoInit(version, name, base, connection...)
	if err != nil {
		return refuse("repo", root, err)
	}
	guidance, err := planRepoGuidance(root, section)
	if err != nil {
		var pathErr *os.PathError
		if errors.As(err, &pathErr) {
			return refuse("repo", pathErr.Path, err)
		}
		return refuse("repo", root, err)
	}
	verified := len(connection) > 0 && connection[0].Server != ""
	retained, err := preserveRepoInitContext(guidance, verified)
	if err != nil {
		return refuse("repo", root, err)
	}
	if retained {
		report.status, report.detail = repoInitRetained, "prior verified guidance"
	}
	// req-agent-guidance-install AC-2.3: explicit guidance-only mode never inspects skill destinations.
	var destinations []skillDestination
	if !options.guidanceOnly {
		destinations = skillDestinations(root, supportedSkillTools, true)
	}
	for _, destination := range destinations {
		// Unlike user-global skills install, repo init never follows tool roots
		// through dotfile-manager symlinks, which could write outside the checkout.
		if err := ensureSafeInstallPath(root, destination.root); err != nil {
			return refuse(destination.tool.name, destination.root, err)
		}
		items, err := buildSkillInstallPlanForToolWithForce(root, destination, version, true, false)
		if err != nil {
			return refuse(destination.tool.name, destination.root, err)
		}
		for _, item := range items {
			if item.status == "collision" {
				return refuse(item.tool, item.target, fmt.Errorf("refusing %s: file is not owned by Conveyor", item.target))
			}
		}
	}
	for index := range guidance {
		item := &guidance[index]
		if item.link != "" || item.skip || item.status == "unchanged" {
			continue
		}
		file, err := options.createTemp(root, ".conveyor-repo-init-*")
		if err != nil {
			return refuse("repo", item.target, err)
		}
		item.staged = file.Name()
		// After publication the staged name is gone and there is nothing to undo.
		writes = append(writes, installWrite{base: root, target: item.staged})
		_, writeErr := file.Write(item.content)
		err = errors.Join(writeErr, file.Chmod(item.mode.Perm()), file.Sync(), file.Close())
		if err != nil {
			return refuse("repo", item.target, err)
		}
	}
	var results []skillInstallFile
	var reports []skillInstallReport
	if !options.guidanceOnly {
		var skillWrites []installWrite
		results, reports, skillWrites, err = installRepoSkills(install, root, destinations, version)
		if err != nil {
			return refuse("repo", root, err)
		}
		writes = append(writes, skillWrites...)
	}
	publish := func() error {
		// Recheck preserved links as well as all regular preimages before publishing.
		for _, item := range guidance {
			if err := options.check(item); err != nil {
				return refuse("repo", item.target, err)
			}
		}
		for _, item := range guidance {
			if item.skip || item.status == "unchanged" {
				continue
			}
			// An existing supported link shares its regular target write. A planned
			// link must reach the symlink step below when AGENTS.md is absent beside
			// a regular CLAUDE.md. Publication runs in plan order, so a later failed
			// CLAUDE.md write removes the new link.
			if item.link != "" && item.exists {
				continue
			}
			if err := options.check(item); err != nil {
				return refuse("repo", item.target, err)
			}
			write := installWrite{base: root, target: item.target, prior: item.prior, mode: item.mode, existed: item.exists}
			var publishErr error
			if item.link != "" {
				write.kind, write.link = os.ModeSymlink, item.link
				publishErr = options.symlink(item.link, item.target)
			} else {
				publishErr = options.rename(item.staged, item.target)
			}
			if publishErr != nil {
				return refuse("repo", item.target, publishErr)
			}
			writes = append(writes, write)
		}
		return nil
	}
	if err := publish(); err != nil {
		return err
	}
	report.succeeded(guidance, results, reports)
	return nil
}

func checkRepoInitPrior(item repoGuidanceFile) error {
	info, err := os.Lstat(item.target)
	if !item.exists && os.IsNotExist(err) {
		return nil
	}
	if err == nil && item.exists && item.link != "" && info.Mode()&os.ModeSymlink != 0 {
		link, linkErr := os.Readlink(item.target)
		if linkErr == nil && link == item.link {
			return nil
		}
	}
	if err != nil || !item.exists || !info.Mode().IsRegular() || item.link != "" || info.Mode() != item.mode {
		return fmt.Errorf("refusing %s: guidance changed during preparation", item.target)
	}
	prior, err := os.ReadFile(item.target)
	if err != nil || !bytes.Equal(prior, item.prior) {
		return fmt.Errorf("refusing %s: guidance changed during preparation", item.target)
	}
	return nil
}
