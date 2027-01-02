package main

// The references layer of a local planning draft. A reference item publishes a
// workspace reference document, or a new version of one, at once. It raises no
// proposal, needs no approval, and is never confirmed, dismissed, or deleted by
// a draft command. It stays apart from the four ordered layers: no item cites
// it, and its prose is never read for prerequisites.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

const (
	PlanLayerReferences = "references"

	PlanKindReference PlanItemKind = "reference"

	planReferenceIDPrefix = "draft:ref/"
	// planReferenceMetadataLimit bounds the front matter of a reference item
	// apart from its body, so metadata never eats into the body limit.
	planReferenceMetadataLimit = 4 << 10

	// Phases of a reference push record.
	PlanReferenceIntent    = "intent"
	PlanReferencePublished = "published"
)

// PlanReferenceItem is one references/<name>.md file.
type PlanReferenceItem struct {
	ID   string
	Path string
	// Name is the file stem, a draft-local name.
	Name string
	Mode string
	// DocumentName is the name of a created document.
	DocumentName string
	// DocumentID and BaseVersion name the document and version that a
	// revision replaces.
	DocumentID  string
	BaseVersion int
	// Filename is the name that the upload carries.
	Filename string
	// Content is the body after the front matter, byte for byte as the file
	// holds it. The size limit counts these bytes, push sends them, and the
	// server trims them.
	Content []byte
	Invalid error
}

// PlanReferenceRecord is one reference item's push record in
// .plan/state.json. Server and Workspace name where the document lives, so a
// record never applies to another factory.
type PlanReferenceRecord struct {
	Digest     string     `json:"digest"`
	Phase      string     `json:"phase"`
	IntentAt   *time.Time `json:"intent_at,omitempty"`
	Server     string     `json:"server"`
	Workspace  string     `json:"workspace"`
	DocumentID string     `json:"document_id,omitempty"`
	Version    int        `json:"version,omitempty"`
	// An intent also records the target and the text that it sent, so a
	// rerun can find that publication even after the item changes. Name is
	// the created name. BaseVersion is the version a revision replaced.
	// ContentSHA256 covers the text that the server stores.
	Name          string `json:"name,omitempty"`
	BaseVersion   int    `json:"base_version,omitempty"`
	Filename      string `json:"filename,omitempty"`
	ContentSHA256 string `json:"content_sha256,omitempty"`
}

type planReferenceFrontMatter struct {
	Mode        string  `yaml:"mode"`
	Name        *string `yaml:"name"`
	DocumentID  *string `yaml:"document_id"`
	BaseVersion *int    `yaml:"base_version"`
}

// readPlanReferences reads the references layer. An item problem becomes a
// diagnostic and reading continues.
func readPlanReferences(root string) ([]PlanReferenceItem, []PlanDiagnostic, error) {
	dir := filepath.Join(root, PlanLayerReferences)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("read draft layer %s: %w", PlanLayerReferences, err)
	}
	var items []PlanReferenceItem
	var diagnostics []PlanDiagnostic
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".md") {
			continue
		}
		stem := strings.TrimSuffix(name, ".md")
		item := PlanReferenceItem{ID: planReferenceIDPrefix + stem, Path: PlanLayerReferences + "/" + name, Name: stem, Filename: name}
		// The body limit and the metadata limit together bound the read, with
		// room for the two delimiter lines.
		data, readErr := readReferenceFile(filepath.Join(dir, name), core.MaxReferenceDocumentBytes+planReferenceMetadataLimit+16)
		if readErr != nil {
			item.Invalid = readErr
		} else {
			item.Invalid = parsePlanReferenceItem(&item, data)
		}
		if item.Invalid == nil && !planLocalNamePattern.MatchString(stem) {
			item.Invalid = fmt.Errorf("draft-local name %q must match [a-z0-9][a-z0-9-]*", stem)
		}
		if item.Invalid != nil {
			diagnostics = append(diagnostics, PlanDiagnostic{ItemID: item.ID, Rule: planRuleLayout, Reason: fmt.Sprintf("%s: %v", item.Path, item.Invalid)})
		}
		items = append(items, item)
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].ID < items[j].ID })
	return items, diagnostics, nil
}

// parsePlanReferenceItem reads the strict front matter and checks the body
// with the server's own Markdown rules, so check finds what push would be
// refused for.
func parsePlanReferenceItem(item *PlanReferenceItem, data []byte) error {
	frontMatter, body, present, err := splitPlanReferenceFrontMatter(data)
	if err != nil {
		return err
	}
	if !present {
		return errors.New("front matter with mode: create and name, or mode: revise with document_id and base_version, is required")
	}
	if len(frontMatter) > planReferenceMetadataLimit {
		return fmt.Errorf("front matter holds %d bytes; the limit is %d", len(frontMatter), planReferenceMetadataLimit)
	}
	var fields planReferenceFrontMatter
	if err := decodePlanYAML(frontMatter, &fields); err != nil {
		return fmt.Errorf("front matter: %w", err)
	}
	item.Mode = strings.TrimSpace(fields.Mode)
	switch item.Mode {
	case PlanModeCreate:
		if fields.DocumentID != nil || fields.BaseVersion != nil {
			return errors.New("document_id and base_version apply only to mode: revise")
		}
		if fields.Name == nil {
			return errors.New("mode: create needs name")
		}
		item.DocumentName = strings.TrimSpace(*fields.Name)
		if err := core.ValidateReferenceDocumentName(item.DocumentName); err != nil {
			return err
		}
	case PlanModeRevise:
		if fields.Name != nil {
			return errors.New("name applies only to mode: create; a revision keeps the document's name")
		}
		if fields.DocumentID == nil || strings.TrimSpace(*fields.DocumentID) == "" {
			return errors.New("mode: revise needs document_id")
		}
		if fields.BaseVersion == nil || *fields.BaseVersion < 1 {
			return errors.New("mode: revise needs a positive base_version, the version this text replaces")
		}
		item.DocumentID, item.BaseVersion = strings.TrimSpace(*fields.DocumentID), *fields.BaseVersion
	default:
		return fmt.Errorf("front matter mode must be create or revise, not %q", fields.Mode)
	}
	item.Content = body
	if err := core.CheckReferenceDocumentSize(item.Content); err != nil {
		return fmt.Errorf("the body after the front matter holds %d bytes: %w", len(item.Content), err)
	}
	if _, err := core.NormalizeReferenceMarkdown(item.Filename, referenceContentType, item.Content); err != nil {
		return err
	}
	return nil
}

// splitPlanReferenceFrontMatter separates the `---` front matter from the
// body. Only the front matter has its line endings normalized for YAML. The
// body keeps its exact bytes, so a CRLF file is counted and sent as written.
func splitPlanReferenceFrontMatter(data []byte) (string, []byte, bool, error) {
	line, rest, ok := planReferenceLine(data)
	if !ok || line != "---" {
		return "", data, false, nil
	}
	var header []string
	for len(rest) > 0 {
		line, next, _ := planReferenceLine(rest)
		if line == "---" {
			return strings.Join(header, "\n"), next, true, nil
		}
		header = append(header, line)
		rest = next
	}
	return "", nil, true, errors.New("front matter opened with --- is not closed by a --- line")
}

// planReferenceLine returns the first line of data without its LF or CRLF
// ending, the bytes after that ending, and whether the line ended with one.
func planReferenceLine(data []byte) (string, []byte, bool) {
	index := bytes.IndexByte(data, '\n')
	if index < 0 {
		return strings.TrimSuffix(string(data), "\r"), nil, false
	}
	return strings.TrimSuffix(string(data[:index]), "\r"), data[index+1:], true
}

// normalized is the text the server stores for this item.
func (item PlanReferenceItem) normalized() (string, error) {
	return core.NormalizeReferenceMarkdown(item.Filename, referenceContentType, item.Content)
}

// request is the publication that push sends for the item.
func (item PlanReferenceItem) request(claim referenceClaim) referencePublishRequest {
	return referencePublishRequest{Name: item.DocumentName, DocumentID: item.DocumentID, BaseVersion: item.BaseVersion, Filename: item.Filename, Content: item.Content, Claim: claim}
}

// PlanReferenceDigest covers the item's kind, ID, target, base version,
// filename, and body, so any change that push would send changes the digest.
func PlanReferenceDigest(item PlanReferenceItem) (string, error) {
	if item.Invalid != nil {
		return "", item.Invalid
	}
	sum := sha256.Sum256(item.Content)
	canonical, err := planCanonicalJSON(map[string]any{
		"kind":           string(PlanKindReference),
		"item_id":        item.ID,
		"mode":           item.Mode,
		"name":           item.DocumentName,
		"document_id":    item.DocumentID,
		"base_version":   item.BaseVersion,
		"filename":       item.Filename,
		"content_sha256": hex.EncodeToString(sum[:]),
	})
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(canonical)
	return "sha256:" + hex.EncodeToString(digest[:]), nil
}

// checkPlanReferences reports reference items that target the same document
// or the same new name. Push would otherwise publish one target twice.
func checkPlanReferences(draft *PlanDraft) []PlanDiagnostic {
	targets := map[string][]string{}
	for _, item := range draft.References {
		if item.Invalid != nil {
			continue
		}
		key := "document " + item.DocumentID
		if item.Mode == PlanModeCreate {
			key = "name " + strings.ToLower(item.DocumentName)
		}
		targets[key] = append(targets[key], item.ID)
	}
	var diagnostics []PlanDiagnostic
	for key, ids := range targets {
		if len(ids) < 2 {
			continue
		}
		for _, id := range ids {
			diagnostics = append(diagnostics, PlanDiagnostic{ItemID: id, Rule: planRuleContent, Reason: fmt.Sprintf("%d reference items target the same %s; keep one", len(ids), key)})
		}
	}
	sort.SliceStable(diagnostics, func(i, j int) bool { return diagnostics[i].ItemID < diagnostics[j].ItemID })
	return diagnostics
}

// planReferenceStatus adds one status row per reference item. A reference
// item needs no approval, so its state says so.
func planReferenceStatus(draft *PlanDraft) []PlanItemStatus {
	rows := make([]PlanItemStatus, 0, len(draft.References))
	for _, item := range draft.References {
		row := PlanItemStatus{ItemID: item.ID, Layer: PlanLayerReferences, State: planReferenceNoApproval}
		row.Digest, row.Err = PlanReferenceDigest(item)
		if record, ok := draft.State.References[item.ID]; ok {
			pushed := PlanPushRecord{Digest: record.Digest, Phase: record.Phase, ServerID: record.DocumentID}
			if record.Phase == PlanReferencePublished {
				pushed.Version = record.Version
			} else {
				pushed.ServerID = ""
			}
			row.Push = &pushed
		}
		rows = append(rows, row)
	}
	return rows
}

// planReferenceNoApproval is the status state of every reference item.
const planReferenceNoApproval = "no approval needed"

type planReferenceAction int

const (
	planReferencePost planReferenceAction = iota
	planReferenceUnchanged
	planReferenceAdopt
)

// planReferenceEntry is one reference item after the pre-check.
type planReferenceEntry struct {
	Item    PlanReferenceItem
	Digest  string
	Action  planReferenceAction
	Adopted referencePublishResult
}

// runPlanReferencePush publishes the references layer. It runs the whole
// offline check and every read-only pre-check before the first publication,
// stops at the first refused publication, and records intent before each
// publication so a rerun reconciles an unknown outcome from server state.
func runPlanReferencePush(ctx context.Context, dir string, opts planPushOptions, api *planAPI, out io.Writer) error {
	if opts.Confirm {
		return errors.New("plan push: --confirm does not apply to the references layer; a reference document publishes without confirmation; nothing published")
	}
	claim, err := referenceClaimFromEnv()
	if err != nil {
		return fmt.Errorf("plan push: %w; nothing published", err)
	}
	draft, diagnostics, err := ReadPlanDraft(ctx, dir)
	if err != nil {
		return err
	}
	checked, err := CheckPlanDraft(ctx, draft)
	if err != nil {
		return err
	}
	failures, _, err := printPlanDiagnostics(out, append(diagnostics, checked...))
	if err != nil {
		return err
	}
	if failures > 0 {
		return fmt.Errorf("plan push: plan check found %d failure(s); nothing published", failures)
	}
	if len(draft.References) == 0 {
		_, err := fmt.Fprintf(out, "plan push: the %s layer has no items\n", PlanLayerReferences)
		return err
	}
	if api == nil {
		return errors.New("plan push: no factory client; nothing published")
	}
	if api.configErr != nil {
		return fmt.Errorf("plan push: %w; nothing published", api.configErr)
	}
	entries, refusals, err := preparePlanReferences(ctx, api, draft)
	if err != nil {
		return fmt.Errorf("plan push: %w; nothing published", err)
	}
	if len(refusals) > 0 {
		for _, refusal := range refusals {
			if _, err := fmt.Fprintln(out, refusal.String()); err != nil {
				return err
			}
		}
		return fmt.Errorf("plan push: the %s layer is refused with %d problem(s); nothing published", PlanLayerReferences, len(refusals))
	}
	if opts.DryRun {
		for _, entry := range entries {
			if err := printPlanReferenceDryRun(out, entry, claim); err != nil {
				return err
			}
		}
		return nil
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	for _, entry := range entries {
		if err := publishPlanReference(ctx, api, draft, entry, claim, now, out); err != nil {
			return err
		}
	}
	return nil
}

// preparePlanReferences decides each item's action from its record and
// server state. It only reads.
func preparePlanReferences(ctx context.Context, api *planAPI, draft *PlanDraft) ([]planReferenceEntry, []PlanDiagnostic, error) {
	live, err := api.liveReferenceDocuments(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("read reference documents: %w", err)
	}
	byName, byID := map[string][]core.ReferenceDocument{}, map[string]core.ReferenceDocument{}
	for _, document := range live {
		byName[strings.ToLower(document.Name)] = append(byName[strings.ToLower(document.Name)], document)
		byID[document.ID] = document
	}
	var entries []planReferenceEntry
	var refusals []PlanDiagnostic
	refuse := func(item PlanReferenceItem, format string, args ...any) {
		refusals = append(refusals, PlanDiagnostic{ItemID: item.ID, Rule: "AC-5.1", Reason: fmt.Sprintf(format, args...)})
	}
	for _, item := range draft.References {
		digest, err := PlanReferenceDigest(item)
		if err != nil {
			return nil, nil, err
		}
		entry := planReferenceEntry{Item: item, Digest: digest, Action: planReferencePost}
		record, hasRecord := draft.State.References[item.ID]
		if hasRecord && (record.Server != api.base || record.Workspace != api.workspace) {
			refuse(item, "the draft published this item to workspace %q on %s; push it from that factory and workspace", record.Workspace, record.Server)
			continue
		}
		if hasRecord && record.Phase == PlanReferenceIntent {
			// An earlier publication has an unknown outcome. Push finds it by
			// the target and text that the intent recorded, even when the item
			// has changed since, and never publishes past it.
			adopted, found, reason, err := reconcilePlanReference(ctx, api, record, byName)
			if err != nil {
				return nil, nil, err
			}
			if reason != "" {
				refuse(item, "an earlier push has an unknown outcome and %s; check the document before you push again", reason)
				continue
			}
			switch {
			case found && record.Digest == digest:
				entry.Action, entry.Adopted = planReferenceAdopt, adopted
				entries = append(entries, entry)
				continue
			case found:
				// The earlier text landed. Judge the changed item as a change
				// to that publication.
				record = PlanReferenceRecord{Digest: record.Digest, Phase: PlanReferencePublished, Server: record.Server, Workspace: record.Workspace, DocumentID: adopted.DocumentID, Version: adopted.Version}
			default:
				hasRecord = false
			}
		}
		if hasRecord && record.Phase == PlanReferencePublished {
			if record.Digest == digest {
				entry.Action, entry.Adopted = planReferenceUnchanged, referencePublishResult{DocumentID: record.DocumentID, Version: record.Version}
				entries = append(entries, entry)
				continue
			}
			if item.Mode == PlanModeCreate || item.DocumentID != record.DocumentID || item.BaseVersion < record.Version {
				refuse(item, "the item changed after push published %s version %d; set mode: revise, document_id: %s, and base_version: %d", record.DocumentID, record.Version, record.DocumentID, record.Version)
				continue
			}
		}
		if item.Mode == PlanModeCreate {
			if existing := byName[strings.ToLower(item.DocumentName)]; len(existing) > 0 {
				refuse(item, "a live reference document named %q exists as %s; revise it with mode: revise instead", existing[0].Name, existing[0].ID)
				continue
			}
		} else {
			document, ok := byID[item.DocumentID]
			if !ok {
				refuse(item, "no live reference document %s exists in this workspace", item.DocumentID)
				continue
			}
			if document.CurrentVersion != item.BaseVersion {
				refuse(item, "reference document %s is at version %d, not base_version %d; revise from the current version", item.DocumentID, document.CurrentVersion, item.BaseVersion)
				continue
			}
		}
		entries = append(entries, entry)
	}
	return entries, refusals, nil
}

// reconcilePlanReference looks for the version that the intent's
// publication would have made. found reports a version with the recorded
// filename and text. A nonempty reason reports a version that differs, or an
// intent that names no target, and push never adopts either. Neither means the
// publication did not land.
func reconcilePlanReference(ctx context.Context, api *planAPI, record PlanReferenceRecord, byName map[string][]core.ReferenceDocument) (referencePublishResult, bool, string, error) {
	if record.Filename == "" || record.ContentSHA256 == "" || (record.Name == "") == (record.DocumentID == "") {
		return referencePublishResult{}, false, "its record names no target", nil
	}
	documentID, version := record.DocumentID, record.BaseVersion+1
	if record.Name != "" {
		matches := byName[strings.ToLower(record.Name)]
		if len(matches) == 0 {
			return referencePublishResult{}, false, "", nil
		}
		if len(matches) > 1 {
			return referencePublishResult{}, false, fmt.Sprintf("%d live documents share the name %q", len(matches), record.Name), nil
		}
		documentID, version = matches[0].ID, 1
	}
	stored, found, err := api.referenceVersion(ctx, documentID, version)
	if err != nil || !found {
		return referencePublishResult{}, false, "", err
	}
	if stored.Filename != record.Filename || planReferenceTextSHA256(stored.Content) != record.ContentSHA256 {
		return referencePublishResult{}, false, fmt.Sprintf("%s version %d holds other text", documentID, version), nil
	}
	return referencePublishResult{DocumentID: documentID, Version: version, SupersedesVersion: stored.SupersedesVersion}, true, "", nil
}

// planReferenceTextSHA256 is the digest of stored text that an intent records.
func planReferenceTextSHA256(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

func printPlanReferenceDryRun(out io.Writer, entry planReferenceEntry, claim referenceClaim) error {
	item := entry.Item
	switch entry.Action {
	case planReferenceUnchanged:
		_, err := fmt.Fprintf(out, "unchanged %s: published as %s version %d\n", item.ID, entry.Adopted.DocumentID, entry.Adopted.Version)
		return err
	case planReferenceAdopt:
		_, err := fmt.Fprintf(out, "would record %s: found %s version %d from an earlier push\n", item.ID, entry.Adopted.DocumentID, entry.Adopted.Version)
		return err
	}
	request := item.request(claim)
	target := fmt.Sprintf("name %q", item.DocumentName)
	if item.Mode == PlanModeRevise {
		target = fmt.Sprintf("document %s base_version %d", item.DocumentID, item.BaseVersion)
	}
	claimNote := ""
	if claim.named() {
		claimNote = ", with the claim from CONVEYOR_WORK_ORDER_ID and CONVEYOR_SESSION_ID"
	}
	_, err := fmt.Fprintf(out, "would publish %s: POST %s (multipart form, %s, file %s, %d bytes%s)\n", item.ID, request.path(), target, item.Filename, len(item.Content), claimNote)
	return err
}

// publishPlanReference records intent, publishes, and records the result.
// After any failure the intent stays, so a rerun reads the server to learn
// whether the publication landed instead of posting blind.
func publishPlanReference(ctx context.Context, api *planAPI, draft *PlanDraft, entry planReferenceEntry, claim referenceClaim, now func() time.Time, out io.Writer) error {
	item := entry.Item
	if draft.State.References == nil {
		draft.State.References = map[string]PlanReferenceRecord{}
	}
	record := func(phase string, result referencePublishResult) PlanReferenceRecord {
		return PlanReferenceRecord{Digest: entry.Digest, Phase: phase, Server: api.base, Workspace: api.workspace, DocumentID: result.DocumentID, Version: result.Version}
	}
	switch entry.Action {
	case planReferenceUnchanged:
		_, err := fmt.Fprintf(out, "unchanged %s: published as %s version %d\n", item.ID, entry.Adopted.DocumentID, entry.Adopted.Version)
		return err
	case planReferenceAdopt:
		draft.State.References[item.ID] = record(PlanReferencePublished, entry.Adopted)
		if err := SavePlanState(draft.Root, draft.State); err != nil {
			return fmt.Errorf("plan push: %s: found %s version %d but did not save it: %w", item.ID, entry.Adopted.DocumentID, entry.Adopted.Version, err)
		}
		_, err := fmt.Fprintf(out, "recorded %s: %s version %d from an earlier push\n", item.ID, entry.Adopted.DocumentID, entry.Adopted.Version)
		return err
	}
	text, err := item.normalized()
	if err != nil {
		return fmt.Errorf("plan push: %s: %w; nothing published", item.ID, err)
	}
	intent := record(PlanReferenceIntent, referencePublishResult{DocumentID: item.DocumentID})
	intent.Name, intent.BaseVersion, intent.Filename, intent.ContentSHA256 = item.DocumentName, item.BaseVersion, item.Filename, planReferenceTextSHA256(text)
	at := now().UTC()
	intent.IntentAt = &at
	draft.State.References[item.ID] = intent
	if err := SavePlanState(draft.Root, draft.State); err != nil {
		return fmt.Errorf("plan push: %s: nothing published because the intent was not saved: %w", item.ID, err)
	}
	result, err := api.publishReference(ctx, item.request(claim))
	if err != nil {
		return fmt.Errorf("plan push: %s: %w; later reference items were not published, and a rerun checks whether this one landed", item.ID, err)
	}
	draft.State.References[item.ID] = record(PlanReferencePublished, result)
	if err := SavePlanState(draft.Root, draft.State); err != nil {
		return fmt.Errorf("plan push: %s: published %s version %d but did not save the record: %w", item.ID, result.DocumentID, result.Version, err)
	}
	_, err = fmt.Fprintf(out, "published %s as %s version %d\n", item.ID, result.DocumentID, result.Version)
	return err
}
