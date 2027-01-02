package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// Document identities use explicit maps to exclude unrelated machinery fields.
// req-document-archive AC-1.2/1.4/1.8.
func documentReadIdentity(kind, id, title string, current int, archived bool, superseded []string) map[string]any {
	return map[string]any{"kind": kind, "id": id, "title": title, "current_version": current, "archived": archived, "superseded_by": superseded, "active_authority": kind != "reference" && !archived && current > 0, "informative": kind == "reference"}
}
func (s *Server) mcpDocumentList(ctx context.Context, a map[string]any) ([]any, error) {
	result := []any{}
	kind := readString(a, "kind")
	archived := readBool(a, "include_archived")
	switch kind {
	case "requirement":
		values, e := s.Store.ListRequirements(ctx, archived)
		if e != nil {
			return nil, e
		}
		for _, v := range values {
			if (v.CurrentVersion > 0 || (archived && v.Archived)) && readMatches(a, v.ID+" "+v.Title) {
				identity := documentReadIdentity(kind, v.ID, v.Title, v.CurrentVersion, v.Archived, v.SupersededBy)
				addDocumentArchiveReason(identity, v.ArchiveReason)
				result = append(result, identity)
			}
		}
	case "system_design":
		values, e := s.Store.ListSystemDesigns(ctx, archived)
		if e != nil {
			return nil, e
		}
		for _, v := range values {
			if (v.CurrentVersion > 0 || (archived && v.Archived)) && readMatches(a, v.ID+" "+v.Title) {
				identity := documentReadIdentity(kind, v.ID, v.Title, v.CurrentVersion, v.Archived, v.SupersededBy)
				addDocumentArchiveReason(identity, v.ArchiveReason)
				result = append(result, identity)
			}
		}
	case "reference":
		values, e := s.Store.ListReferenceDocuments(ctx, archived)
		if e != nil {
			return nil, e
		}
		for _, v := range values {
			if readMatches(a, v.ID+" "+v.Name) {
				result = append(result, documentReadIdentity(kind, v.ID, v.Name, v.CurrentVersion, !v.DeletedAt.IsZero(), nil))
			}
		}
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].(map[string]any)["id"].(string) < result[j].(map[string]any)["id"].(string)
	})
	return result, nil
}

// mcpReadFailure is the error a read tool answers for a failed store read.
// Only a record that is really missing reads as not found, so an agent never
// takes an outage for a fact about the record. The missing answer drops the
// store's detail. A canceled or timed-out read is marked as a backend failure,
// so its answer names the request ID as every other failed read does.
func mcpReadFailure(err error) error {
	switch {
	case err == nil || errors.Is(err, store.ErrBackendOperation):
		return err
	case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("%w: %w", store.ErrBackendOperation, err)
	case errors.Is(err, store.ErrNotFound):
		return store.ErrNotFound
	}
	return err
}

func (s *Server) mcpDocumentIdentity(ctx context.Context, a map[string]any) (map[string]any, error) {
	kind, id := readString(a, "kind"), readString(a, "document_id")
	var p map[string]any
	switch kind {
	case "requirement":
		v, e := s.Store.GetRequirement(ctx, id)
		if e != nil {
			return nil, mcpReadFailure(e)
		}
		p = documentReadIdentity(kind, v.ID, v.Title, v.CurrentVersion, v.Archived, v.SupersededBy)
		addDocumentArchiveReason(p, v.ArchiveReason)
	case "system_design":
		v, e := s.Store.GetSystemDesign(ctx, id)
		if e != nil {
			return nil, mcpReadFailure(e)
		}
		p = documentReadIdentity(kind, v.ID, v.Title, v.CurrentVersion, v.Archived, v.SupersededBy)
		addDocumentArchiveReason(p, v.ArchiveReason)
	case "reference":
		v, e := s.Store.GetReferenceDocument(ctx, id)
		if e != nil {
			return nil, mcpReadFailure(e)
		}
		p = documentReadIdentity(kind, v.ID, v.Name, v.CurrentVersion, !v.DeletedAt.IsZero(), nil)
	default:
		return nil, fmt.Errorf("invalid document kind")
	}
	if p["archived"] == true && !readBool(a, "include_archived") {
		return nil, fmt.Errorf("archived document: explicit include_archived required")
	}
	return p, nil
}

// mcpRequirementResolution serves the local_id mode of get_document. It returns
// the statement or criterion that the ID names and no other document text.
func (s *Server) mcpRequirementResolution(ctx context.Context, a, p map[string]any) (map[string]any, error) {
	if readString(a, "kind") != "requirement" {
		return nil, fmt.Errorf("local_id needs kind requirement")
	}
	// An absent version reads the current one, and the resolver then refuses a
	// requirement without a confirmed version.
	version, explicit := selectDocumentVersion(a, p)
	read := 0
	if explicit {
		read = version
	}
	resolution, err := store.ResolveRequirementLocalID(ctx, s.Store, readString(a, "document_id"), readString(a, "local_id"), read)
	if err != nil {
		return nil, mcpReadFailure(err)
	}
	// An active-only read never follows a replacement to text that is not
	// active authority, so it cannot reveal a retired or proposed criterion.
	// It answers first, because that read refuses the archive opt-in that the
	// next answer asks for.
	if activeCorpusScope(ctx, a) && !resolution.ActiveAuthority {
		return nil, store.ErrNotFound
	}
	if resolution.Archived && !readBool(a, "include_archived") {
		return nil, fmt.Errorf("archived replacement requirement %s: explicit include_archived required", resolution.TargetRequirementID)
	}
	labelDocumentVersion(p, resolution.SourceVersion, explicit)
	// The labels of the target are in the resolution. This read shows no text of
	// the requirement that was asked, so it claims no authority for it.
	delete(p, "active_authority")
	p["resolution"] = resolution
	return p, nil
}

func (s *Server) mcpDocumentRead(ctx context.Context, a map[string]any) (map[string]any, error) {
	p, err := s.mcpDocumentIdentity(ctx, a)
	if err != nil {
		return nil, err
	}
	if _, ok := a["local_id"]; ok {
		return s.mcpRequirementResolution(ctx, a, p)
	}
	version, explicit := selectDocumentVersion(a, p)
	if version == 0 {
		p["authority_absent"] = true
		p["version_status"] = "no_confirmed_version"
		return p, nil
	}
	labelDocumentVersion(p, version, explicit)
	var confirmed, retired bool
	switch readString(a, "kind") {
	case "requirement":
		v, e := s.Store.GetRequirementVersion(ctx, readString(a, "document_id"), version)
		if e != nil {
			return nil, mcpReadFailure(e)
		}
		p["content"] = v.Content
		p["statements"] = v.Statements
		p["format"] = v.Format
		p["related_requirement_ids"] = append([]string{}, v.RelatedRequirementIDs...)
		p["origin"] = v.Origin
		p["origin_task_id"] = v.OriginTaskID
		p["confirmed_by"] = v.ConfirmedBy
		p["created_at"] = v.CreatedAt
		p["retired"] = v.Retired
		confirmed, retired = v.Confirmed, v.Retired
	case "system_design":
		v, e := s.Store.GetSystemDesignVersion(ctx, readString(a, "document_id"), version)
		if e != nil {
			return nil, mcpReadFailure(e)
		}
		p["content"] = v.Content
		p["governs"] = v.Governs
		p["origin"] = v.Origin
		p["origin_task_id"] = v.OriginTaskID
		p["confirmed_by"] = v.ConfirmedBy
		p["confirmed_at"] = v.ConfirmedAt
		p["created_at"] = v.CreatedAt
		p["dismissed"] = v.Dismissed
		confirmed, retired = v.Confirmed, v.Dismissed
	case "reference":
		v, e := s.Store.GetReferenceDocumentVersion(ctx, readString(a, "document_id"), version)
		if e != nil {
			return nil, mcpReadFailure(e)
		}
		p["content"] = v.Content
		p["created_by"] = v.CreatedBy
		p["created_at"] = v.CreatedAt
		p["content_type"] = v.ContentType
	}
	applyDocumentVersionStatus(p, readString(a, "kind"), confirmed, retired)
	return p, nil
}

// selectDocumentVersion returns the version a read names, or the document's
// current version when it names none.
func selectDocumentVersion(a, p map[string]any) (int, bool) {
	version := p["current_version"].(int)
	v, explicit := a["version"]
	if explicit {
		b, _ := json.Marshal(v)
		_ = json.Unmarshal(b, &version)
	}
	return version, explicit
}

func labelDocumentVersion(p map[string]any, version int, explicit bool) {
	p["version"] = version
	p["selection"] = "current"
	if explicit {
		p["selection"] = "explicit_version"
	}
	p["historical"] = version != p["current_version"].(int)
}

// applyDocumentVersionStatus labels a selected version's authority. Every read
// mode shares it, so an outline, section, or search result can never claim more
// authority than the whole-document read of that version.
func applyDocumentVersionStatus(p map[string]any, kind string, confirmed, retired bool) {
	p["confirmed"] = confirmed
	p["version_status"] = "proposed"
	if retired {
		p["version_status"] = "retired"
	}
	if confirmed {
		p["version_status"] = "confirmed"
	}
	if kind == "reference" {
		p["version_status"] = "informative"
	}
	p["active_authority"] = p["active_authority"] == true && confirmed && !retired && p["historical"] == false
}

// addDocumentArchiveReason says why a document was archived. The stored archive
// note stays out: after a dismissal it is the note the person wrote for other
// people, and no agent may read it.
func addDocumentArchiveReason(p map[string]any, reason string) {
	if reason != "" {
		p["archive_reason"] = reason
	}
}
