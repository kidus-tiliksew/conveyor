package httpapi

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// mcpPutReferenceDocument publishes a reference document or a new version of
// one from an agent connection outside a work order.
const mcpPutReferenceDocument = "put_reference_document"

// mcpReferenceContentType is the media type of every MCP publication. The
// tool carries no media type argument, so the filename extension and the
// content decide whether the text is Markdown.
const mcpReferenceContentType = "text/markdown"

// mcpReferenceEncodedLimit is the longest base64 text that can decode to an
// accepted body. Checking it first bounds the decode buffer.
var mcpReferenceEncodedLimit = base64.StdEncoding.EncodedLen(core.MaxReferenceDocumentBytes)

var mcpPutReferenceDocumentFields = map[string]bool{
	"workspace_id": true, "name": true, "document_id": true, "filename": true,
	"content_base64": true, "work_order_id": true, "session_id": true,
}

func mcpPutReferenceDocumentTool() map[string]any {
	text := func(description string) map[string]any {
		return map[string]any{"type": "string", "minLength": 1, "maxLength": 256, "description": description}
	}
	return map[string]any{
		"name":        mcpPutReferenceDocument,
		"description": "Publish a workspace reference document, or a new version of one, with your personal credential outside a work order. Send name to create a document or document_id to add a version, never both. The Markdown file can hold at most 2 MiB after base64 decoding. Conveyor stores it at once, with no inbox proposal. A reference document is background only and sets no rule for tasks. Conveyor refuses a call that names a live work order claim and every Companion connection. Returns document_id, version, and supersedes_version.",
		"inputSchema": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"workspace_id", "filename", "content_base64"}, "properties": map[string]any{
			"workspace_id":   map[string]any{"type": "string", "minLength": 1, "maxLength": 256},
			"name":           text("The name of a new reference document. Send it only to create a document."),
			"document_id":    text("The reference document that gets a new version. Send it only to add a version."),
			"filename":       text("The file name, ending in .md or .markdown."),
			"content_base64": map[string]any{"type": "string", "minLength": 1, "maxLength": mcpReferenceEncodedLimit, "description": "The Markdown text, base64 encoded with padding. At most 2 MiB after decoding."},
			"work_order_id":  text("Optional. Send it with session_id when this session holds a work order. Conveyor then refuses the call if that claim is live."),
			"session_id":     text("Optional. Send it with work_order_id or not at all."),
		}},
	}
}

// callMCPPutReferenceDocument runs after the ordinary workspace and capability
// admission. It admits only a person's own credential, checks the named claim,
// and publishes through the shared REST write path.
func (s *Server) callMCPPutReferenceDocument(ctx context.Context, args map[string]any) (any, error) {
	if _, isCompanion := mcpCompanionFromContext(ctx); isCompanion {
		return nil, errMCPCompanionToolRefused
	}
	credential, ok := store.CredentialFromContext(ctx)
	if !ok || credential.Kind != core.CredentialUser || credential.OwnerUserID == "" {
		return nil, errWorkspaceNotVisible
	}
	publication, claim, err := mcpReferencePublication(args)
	if err != nil {
		return nil, invalidToolArgument(err)
	}
	published, err := s.publishReferenceDocumentOutsideClaim(ctx, claim, publication)
	if err != nil {
		return nil, mcpReferencePublishError(err)
	}
	return struct {
		DocumentID        string `json:"document_id"`
		Version           int    `json:"version"`
		SupersedesVersion int    `json:"supersedes_version"`
	}{published.Version.DocumentID, published.Version.Version, published.Version.SupersedesVersion}, nil
}

// mcpReferencePublication reads the tool arguments. The encoded length is
// checked before the strict decode, and the decoded length after it.
func mcpReferencePublication(args map[string]any) (referencePublication, namedClaim, error) {
	for field := range args {
		if !mcpPutReferenceDocumentFields[field] {
			return referencePublication{}, namedClaim{}, fmt.Errorf("%s is not an argument of %s", field, mcpPutReferenceDocument)
		}
	}
	claim, err := mcpNamedClaim(args)
	if err != nil {
		return referencePublication{}, namedClaim{}, err
	}
	str := func(field string) (string, bool, error) {
		raw, present := args[field]
		if !present {
			return "", false, nil
		}
		value, ok := raw.(string)
		if !ok {
			return "", false, errors.New(field + " must be a string")
		}
		return value, true, nil
	}
	name, nameSet, err := str("name")
	if err != nil {
		return referencePublication{}, namedClaim{}, err
	}
	documentID, documentSet, err := str("document_id")
	if err != nil {
		return referencePublication{}, namedClaim{}, err
	}
	if nameSet == documentSet {
		return referencePublication{}, namedClaim{}, errors.New("send exactly one of name and document_id")
	}
	if documentSet && documentID == "" {
		return referencePublication{}, namedClaim{}, errors.New("document_id must not be empty")
	}
	filename, _, err := str("filename")
	if err != nil {
		return referencePublication{}, namedClaim{}, err
	}
	encoded, encodedSet, err := str("content_base64")
	if err != nil {
		return referencePublication{}, namedClaim{}, err
	}
	if !encodedSet {
		return referencePublication{}, namedClaim{}, errors.New("content_base64 is required")
	}
	if len(encoded) > mcpReferenceEncodedLimit {
		return referencePublication{}, namedClaim{}, core.ErrReferenceDocumentTooLarge
	}
	content, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil {
		return referencePublication{}, namedClaim{}, errors.New("content_base64 must be standard base64 with padding")
	}
	if err = core.CheckReferenceDocumentSize(content); err != nil {
		return referencePublication{}, namedClaim{}, err
	}
	return referencePublication{Name: name, DocumentID: documentID, Filename: filename, ContentType: mcpReferenceContentType, Content: content}, claim, nil
}

// mcpReferencePublishError keeps refusals and the caller's own input errors
// and replaces a store failure with generic text.
func mcpReferencePublishError(err error) error {
	var input referenceInputError
	switch {
	case func() bool { _, ok := refusalFromError(err); return ok }():
		return err
	case errors.Is(err, core.ErrReferenceDocumentTooLarge), errors.As(err, &input):
		return invalidToolArgument(err)
	case isReferenceDocumentNameConflict(err):
		return errors.New("a reference document with that name already exists")
	case errors.Is(err, store.ErrReferenceDocumentVersionConflict):
		return errors.New(referenceVersionConflictText)
	case errors.Is(err, store.ErrNotFound):
		return errors.New("reference document not found")
	}
	return err
}
