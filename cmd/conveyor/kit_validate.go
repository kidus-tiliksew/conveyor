package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/verification"
	"github.com/spf13/cobra"
)

func kitCmd() *cobra.Command {
	command := &cobra.Command{Use: "kit", Short: "Inspect repository verification kits"}
	command.AddCommand(kitValidateCmd(), kitVerifyCmd())
	return command
}

// kitValidateCmd uses only local files and Git objects. No client, credentials,
// network discovery or exercise process participates (component-verification-kit-contract; req-verification-kits AC-2.4).
func kitValidateCmd() *cobra.Command {
	var stage string
	var rawPins []string
	command := &cobra.Command{
		Use: "validate <path>", Short: "Validate a kit manifest and print its selection receipt offline", Args: cobra.ExactArgs(1),
		Long: "Validate a manifest file (or a repository directory's .conveyor/kits/manifest.yaml) against explicit authoritative pins. Digests use committed HEAD kit trees; changed or untracked kit files are invalid until committed. Pin authority is supplied by the caller and is not verified with a server.",
		RunE: func(cmd *cobra.Command, args []string) error {
			pins, err := parseKitPins(rawPins)
			if err != nil {
				return err
			}
			receipt, validationErr := validateLocalKits(cmd.Context(), args[0], stage, pins)
			encoder := json.NewEncoder(cmd.OutOrStdout())
			encoder.SetIndent("", "  ")
			if err := encoder.Encode(receipt); err != nil {
				return err
			}
			return validationErr
		},
	}
	command.Flags().StringVar(&stage, "stage", "verify", "stage to evaluate")
	command.Flags().StringArrayVar(&rawPins, "pin", nil, "authoritative kind:document_id:version (repeat; kind is requirement or system_design), or acceptance_criterion:document_id:version:AC-n.m")
	return command
}
func parseKitPins(raw []string) ([]verification.Pin, error) {
	pins := []verification.Pin{}
	seen := map[verification.Pin]bool{}
	for _, s := range raw {
		parts := strings.Split(s, ":")
		criterion := parts[0] == verification.PinAcceptanceCriterion
		if criterion && len(parts) != 4 {
			return nil, fmt.Errorf("--pin %q: expected acceptance_criterion:document_id:version:AC-n.m", s)
		}
		if !criterion && len(parts) != 3 {
			return nil, fmt.Errorf("--pin %q: expected kind:document_id:version", s)
		}
		version, err := strconv.Atoi(parts[2])
		if err != nil || version <= 0 || strings.TrimSpace(parts[1]) == "" || (!criterion && parts[0] != verification.PinRequirement && parts[0] != verification.PinSystemDesign) {
			return nil, fmt.Errorf("--pin %q: require requirement/system_design/acceptance_criterion, document ID and positive version", s)
		}
		pin := verification.Pin{Kind: parts[0], DocumentID: parts[1], Version: version}
		if criterion {
			pin.AcceptanceCriterionID = parts[3]
			if !verification.ValidCriterionID(pin.AcceptanceCriterionID) {
				return nil, fmt.Errorf("--pin %q: %q is not an acceptance criterion ID of the form AC-n.m", s, parts[3])
			}
		}
		key := pin
		key.Version = 0
		if seen[key] {
			return nil, fmt.Errorf("--pin %q: duplicate document or criterion identity", s)
		}
		seen[key] = true
		pins = append(pins, pin)
	}
	return pins, nil
}
func localKitGit(ctx context.Context, root string, args ...string) ([]byte, error) {
	// --no-optional-locks keeps the monitor's status reads from taking
	// index.lock, which a parallel attempt's own Git command may need.
	argv := append([]string{"--literal-pathspecs", "--no-optional-locks", "-c", "core.fsmonitor=false", "-C", root}, args...)
	cmd := exec.CommandContext(ctx, "git", argv...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	data, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("local git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return data, nil
}

// errKitInvalidEntries is the one validation error that a runner may tolerate
// for another kit. Every other error means that the check itself failed, so
// its receipt is incomplete.
var errKitInvalidEntries = errors.New("kit manifest contains invalid entries")

// validateLocalKits takes document pins and acceptance criterion pins in one
// list, as the command line gives them.
func validateLocalKits(ctx context.Context, input, stage string, pins []verification.Pin) (verification.SelectionReceipt, error) {
	documents, criteria := verification.SplitPins(pins)
	failed := func(err error) (verification.SelectionReceipt, error) {
		return verification.SelectionReceipt{SchemaVersion: 1, ContextPins: documents, Stage: stage, Kits: []verification.KitReceipt{}, Diagnostics: []verification.Diagnostic{{Path: input, Message: err.Error()}}}, err
	}
	manifestPath, err := filepath.Abs(input)
	if err != nil {
		return failed(err)
	}
	if st, err := os.Stat(manifestPath); err == nil && st.IsDir() {
		manifestPath = filepath.Join(manifestPath, ".conveyor/kits/manifest.yaml")
	}
	rootBytes, err := localKitGit(ctx, filepath.Dir(manifestPath), "rev-parse", "--show-toplevel")
	if err != nil {
		return failed(err)
	}
	root := strings.TrimSpace(string(rootBytes))
	checker, err := verification.FilesystemPathCheck(root)
	if err != nil {
		return failed(err)
	}
	relative, err := filepath.Rel(root, manifestPath)
	if err != nil {
		return failed(err)
	}
	if err = checker(".", filepath.ToSlash(relative)); err != nil {
		return failed(fmt.Errorf("manifest path: %w", err))
	}
	file, err := os.Open(manifestPath)
	if err != nil {
		return failed(err)
	}
	defer file.Close()
	manifestHash := sha256.New()
	m, parseErr := verification.Parse(io.TeeReader(file, manifestHash), checker)
	if m == nil {
		return failed(parseErr)
	}
	head, err := localKitGit(ctx, root, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return failed(err)
	}
	sha := strings.TrimSpace(string(head))
	entries, err := localKitEntries(ctx, root, sha)
	if err != nil {
		return failed(err)
	}
	// The committed bytes of a link count, not what the checkout made of it.
	// The receipt lists the faults, and a failed read makes no kit invalid.
	// This runs before any Git command that names a kit folder, because Git
	// itself fails on a path below a symlink.
	if _, err := verification.CheckIsolatedKitTree(m, verification.NewIsolatedTree(entries, func(e verification.TreeEntry) ([]byte, error) {
		return localKitGit(ctx, root, "cat-file", "blob", e.BlobOID)
	})); err != nil {
		return failed(err)
	}
	trees := map[string][]verification.TreeEntry{}
	for i := range m.Kits {
		k := &m.Kits[i]
		if len(k.Diagnostics) > 0 {
			continue
		}
		tree, defect, err := localKitTree(ctx, root, k.Path, entries)
		if err != nil {
			return failed(err)
		}
		if defect != nil {
			k.Diagnostics = append(k.Diagnostics, verification.Diagnostic{Path: fmt.Sprintf("manifest.kits[%d].path", i), Message: defect.Error()})
			continue
		}
		trees[k.ID] = tree
	}
	if err := localFallbackTree(ctx, root, sha, m.Fallback); err != nil {
		m.Fallback.Diagnostics = append(m.Fallback.Diagnostics, verification.Diagnostic{Path: "manifest.fallback", Message: err.Error()})
	}
	receipt := verification.Evaluate(m, verification.SelectionContext{Pins: documents, Criteria: criteria, Stage: stage, ManifestRevision: "working-tree:sha256:" + hex.EncodeToString(manifestHash.Sum(nil)), SourceRevision: sha}, trees)
	if receipt.Invalid() {
		return receipt, errKitInvalidEntries
	}
	return receipt, nil
}

// localFallbackTree checks a valid fallback against committed HEAD, as forge
// discovery checks it against the exact tree: the entrypoint must be committed
// and unmodified, cwd a committed directory, and the entrypoint a committed
// regular file (component-verification-kit-contract invariant 28). A refusal
// that CheckFallbackTree records stays in f.Diagnostics; a Git failure returns.
// Only the entrypoint must be clean: cwd may be the repository root, whose
// ignored build output does not change what the fallback runs.
func localFallbackTree(ctx context.Context, root, sha string, f *verification.Fallback) error {
	if f == nil || len(f.Diagnostics) > 0 {
		return nil
	}
	// A PATH executable still depends on the committed working directory.
	// Ignore unrelated build outputs; check the script itself separately.
	if cwd := path.Clean(f.Cwd); cwd != "." {
		status, err := localKitGit(ctx, root, "status", "--porcelain=v1", "--untracked-files=no", "--", cwd)
		if err != nil {
			return err
		}
		if len(status) != 0 {
			return fmt.Errorf("fallback working directory %s has uncommitted changes; commit them first", cwd)
		}
	}
	if strings.Contains(f.Argv[0], "/") {
		entrypoint := path.Join(f.Cwd, f.Argv[0])
		status, err := localKitGit(ctx, root, "status", "--porcelain=v1", "--untracked-files=all", "--ignored=matching", "--", entrypoint)
		if err != nil {
			return err
		}
		if len(status) != 0 {
			return fmt.Errorf("fallback entrypoint %s is uncommitted, modified, or ignored; commit it first", entrypoint)
		}
	}
	var lookupErr error
	_ = verification.CheckFallbackTree(f, func(p string) (string, bool) {
		data, err := localKitGit(ctx, root, "ls-tree", "-z", "--full-tree", sha, "--", p)
		if err != nil {
			lookupErr = err
			return "", false
		}
		record := strings.TrimSuffix(string(data), "\x00")
		meta, name, ok := strings.Cut(record, "\t")
		fields := strings.Fields(meta)
		if !ok || name != p || len(fields) != 3 {
			return "", false
		}
		return fields[0], true
	})
	return lookupErr
}

// localKitEntries lists every entry of a commit by repository path, folders and
// gitlinks included, as forge discovery reads the same tree.
func localKitEntries(ctx context.Context, root, sha string) (map[string]verification.TreeEntry, error) {
	data, err := localKitGit(ctx, root, "ls-tree", "-r", "-t", "-z", "--full-tree", sha)
	if err != nil {
		return nil, err
	}
	entries := map[string]verification.TreeEntry{}
	for _, record := range strings.Split(strings.TrimSuffix(string(data), "\x00"), "\x00") {
		if record == "" {
			continue
		}
		meta, name, ok := strings.Cut(record, "\t")
		fields := strings.Fields(meta)
		if !ok || name == "" || len(fields) != 3 {
			return nil, fmt.Errorf("invalid git tree record")
		}
		entries[name] = verification.TreeEntry{Mode: fields[0], Path: name, BlobOID: fields[2]}
	}
	return entries, nil
}

// localKitTree returns the digest entries of one kit folder. The first error is
// a defect of that kit; the second is a failed Git command.
func localKitTree(ctx context.Context, root, kitPath string, entries map[string]verification.TreeEntry) ([]verification.TreeEntry, error, error) {
	// A current manifest may be a draft, but its kit digest must not mislabel
	// modified checkout bytes as the committed source tree's content.
	status, err := localKitGit(ctx, root, "status", "--porcelain=v1", "--untracked-files=all", "--ignored=matching", "--", kitPath)
	if err != nil {
		return nil, nil, err
	}
	if len(status) != 0 {
		return nil, fmt.Errorf("kit %s has uncommitted files; commit before computing its source-tree digest", kitPath), nil
	}
	prefix := path.Clean(kitPath) + "/"
	if kitPath == "." {
		prefix = ""
	}
	tree := []verification.TreeEntry{}
	for name, e := range entries {
		if strings.HasPrefix(name, prefix) && e.Mode != "040000" {
			e.Path = strings.TrimPrefix(name, prefix)
			tree = append(tree, e)
		}
	}
	if len(tree) == 0 {
		return nil, fmt.Errorf("kit %s has no committed tree entries", kitPath), nil
	}
	return tree, nil, nil
}
