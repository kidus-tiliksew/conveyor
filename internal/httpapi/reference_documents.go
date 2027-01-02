package httpapi

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

const (
	maxReferenceDocumentBytes     = core.MaxReferenceDocumentBytes
	maxReferenceMultipartOverhead = 64 << 10
	maxReferenceUploadBytes       = maxReferenceDocumentBytes + maxReferenceMultipartOverhead
)

// referencePublication is one reference document write, whichever client sent
// it. Name selects a create and DocumentID selects a new version of that
// document. BaseVersion, when positive, is the version the writer read, and
// the store appends only onto that exact version.
type referencePublication struct {
	Name        string
	DocumentID  string
	BaseVersion int
	Filename    string
	ContentType string
	Content     []byte
}

// referencePublished is the stored result of one publication.
type referencePublished struct {
	Document core.ReferenceDocument
	Version  core.ReferenceDocumentVersion
	Created  bool
}

// referenceInputError is a publication that the caller must correct. Its text
// is safe to show, because it names only the caller's own input.
type referenceInputError struct{ err error }

func (e referenceInputError) Error() string { return e.err.Error() }
func (e referenceInputError) Unwrap() error { return e.err }

// publishReferenceDocument is the one write path for reference documents. REST
// and MCP both call it, so the byte limit, Markdown checks, name rule, and
// predecessor check cannot drift apart between clients. The workspace and the
// actor come from ctx, never from the publication.
func (s *Server) publishReferenceDocument(ctx context.Context, publication referencePublication) (referencePublished, error) {
	if err := core.CheckReferenceDocumentSize(publication.Content); err != nil {
		return referencePublished{}, err
	}
	markdown, err := core.NormalizeReferenceMarkdown(publication.Filename, publication.ContentType, publication.Content)
	if err != nil {
		return referencePublished{}, referenceInputError{err}
	}
	version := core.ReferenceDocumentVersion{Filename: publication.Filename, ContentType: publication.ContentType, Content: markdown}
	if publication.DocumentID == "" {
		name := strings.TrimSpace(publication.Name)
		if err = core.ValidateReferenceDocumentName(name); err != nil {
			return referencePublished{}, referenceInputError{err}
		}
		document, first, createErr := s.Store.CreateReferenceDocument(ctx, core.ReferenceDocument{ID: "ref-" + core.NewTaskID(), Name: name}, version)
		if createErr != nil {
			return referencePublished{}, createErr
		}
		return referencePublished{Document: document, Version: first, Created: true}, nil
	}
	if publication.BaseVersion < 0 {
		return referencePublished{}, referenceInputError{errors.New("base_version must be a positive version number")}
	}
	version.SupersedesVersion = publication.BaseVersion
	next, err := s.Store.SupersedeReferenceDocument(ctx, publication.DocumentID, version)
	if err != nil {
		return referencePublished{}, err
	}
	return referencePublished{Document: core.ReferenceDocument{ID: next.DocumentID, Workspace: next.Workspace, CurrentVersion: next.Version}, Version: next}, nil
}

// referenceUpload reads one multipart reference document write: the file, the
// create-only name, the optional predecessor, and the optional claim pair.
func referenceUpload(w http.ResponseWriter, r *http.Request) (referencePublication, namedClaim, error) {
	// Keep every accepted request in memory while parsing. The body cap leaves
	// bounded room for multipart headers and fields above the file limit, and
	// matching it here prevents oversized file parts from spilling to disk.
	if err := parseWholeFormToLimit(w, r, maxReferenceUploadBytes, maxReferenceUploadBytes); err != nil {
		return referencePublication{}, namedClaim{}, err
	}
	defer r.MultipartForm.RemoveAll()
	claim, err := formNamedClaim(r)
	if err != nil {
		return referencePublication{}, namedClaim{}, referenceInputError{err}
	}
	base, err := formBaseVersion(r)
	if err != nil {
		return referencePublication{}, namedClaim{}, referenceInputError{err}
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		return referencePublication{}, namedClaim{}, err
	}
	defer file.Close()
	content, err := io.ReadAll(io.LimitReader(file, maxReferenceDocumentBytes+1))
	if err != nil {
		return referencePublication{}, namedClaim{}, err
	}
	if err = core.CheckReferenceDocumentSize(content); err != nil {
		return referencePublication{}, namedClaim{}, err
	}
	return referencePublication{
		Name:        r.FormValue("name"),
		BaseVersion: base,
		Filename:    header.Filename,
		ContentType: header.Header.Get("Content-Type"),
		Content:     content,
	}, claim, nil
}

// formBaseVersion reads the optional base_version field. It must appear at
// most once and hold a positive whole number.
func formBaseVersion(r *http.Request) (int, error) {
	values := r.MultipartForm.Value["base_version"]
	if len(values) == 0 {
		return 0, nil
	}
	if len(values) > 1 {
		return 0, errors.New("base_version must be sent once")
	}
	base, err := strconv.Atoi(strings.TrimSpace(values[0]))
	if err != nil || base < 1 {
		return 0, errors.New("base_version must be a positive version number")
	}
	return base, nil
}

const includeDeletedParameter = "include_deleted"

// listedReferenceDocument is one row of the document list. A live document
// carries a zero deletion time, so the row states the answer outright and no
// reader has to interpret that time.
type listedReferenceDocument struct {
	core.ReferenceDocument
	Deleted bool `json:"deleted"`
}

// readIncludeDeleted reads the optional choice to list deleted documents too.
// A caller who misspells the choice must learn that, because the shorter
// default list would look like a complete answer.
func readIncludeDeleted(rawQuery string) (bool, error) {
	values, err := url.ParseQuery(rawQuery)
	if err != nil && namesIncludeDeleted(rawQuery) {
		return false, errors.New(includeDeletedParameter + " cannot be read because the query is not encoded correctly")
	}
	list, ok := values[includeDeletedParameter]
	if !ok {
		return false, nil
	}
	if len(list) != 1 {
		return false, errors.New(includeDeletedParameter + " must be supplied once")
	}
	switch list[0] {
	case "true":
		return true, nil
	case "false":
		return false, nil
	}
	return false, errors.New(includeDeletedParameter + " must be true or false")
}

// namesIncludeDeleted reports whether a query with an encoding error names the
// parameter. The parser drops a pair that it cannot decode, so its result
// cannot tell a broken choice from an absent one.
func namesIncludeDeleted(rawQuery string) bool {
	for pair := range strings.SplitSeq(rawQuery, "&") {
		key, _, _ := strings.Cut(pair, "=")
		if name, err := url.QueryUnescape(key); err == nil && name == includeDeletedParameter {
			return true
		}
	}
	return false
}

func (s *Server) listReferenceDocuments(w http.ResponseWriter, r *http.Request) {
	page, ok := readListPage(w, r, defaultHistoryPageLimit)
	if !ok {
		return
	}
	includeDeleted, err := readIncludeDeleted(r.URL.RawQuery)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	documents, total, err := s.Store.ListReferenceDocumentPage(r.Context(), includeDeleted, page.query())
	rows := make([]listedReferenceDocument, len(documents))
	for i, document := range documents {
		rows[i] = listedReferenceDocument{ReferenceDocument: document, Deleted: !document.DeletedAt.IsZero()}
	}
	writeCorpusPage(w, r, page, rows, total, err)
}
func (s *Server) listReferenceDocumentVersions(w http.ResponseWriter, r *http.Request) {
	page, ok := readListPage(w, r, defaultHistoryPageLimit)
	if !ok {
		return
	}
	versions, total, err := s.Store.ListReferenceDocumentVersionPage(r.Context(), chi.URLParam(r, "id"), page.query())
	if errors.Is(err, store.ErrNotFound) {
		writeStoreError(w, err)
		return
	}
	writeCorpusPage(w, r, page, versions, total, err)
}
func (s *Server) createReferenceDocument(w http.ResponseWriter, r *http.Request) {
	publication, claim, err := referenceUpload(w, r)
	if err != nil {
		writeReferenceUploadError(w, err)
		return
	}
	publication.DocumentID, publication.BaseVersion = "", 0
	published, err := s.publishReferenceDocumentOutsideClaim(r.Context(), claim, publication)
	if err != nil {
		writeReferencePublishError(w, err)
		return
	}
	writeJSON(w, 201, map[string]any{"document": published.Document, "version": published.Version})
}
func (s *Server) supersedeReferenceDocument(w http.ResponseWriter, r *http.Request) {
	publication, claim, err := referenceUpload(w, r)
	if err != nil {
		writeReferenceUploadError(w, err)
		return
	}
	// The route names the document, so the create-only name field is ignored
	// here as it always was.
	publication.Name, publication.DocumentID = "", chi.URLParam(r, "id")
	published, err := s.publishReferenceDocumentOutsideClaim(r.Context(), claim, publication)
	if err != nil {
		writeReferencePublishError(w, err)
		return
	}
	writeJSON(w, 201, published.Version)
}

// publishReferenceDocumentOutsideClaim refuses a write that names a live work
// order claim before it publishes. Work orders implement settled authority, so
// a session that holds one must never change the workspace's reference text.
func (s *Server) publishReferenceDocumentOutsideClaim(ctx context.Context, claim namedClaim, publication referencePublication) (referencePublished, error) {
	if err := s.refuseNamedLiveClaim(ctx, claim); err != nil {
		return referencePublished{}, err
	}
	return s.publishReferenceDocument(ctx, publication)
}

func writeReferenceUploadError(w http.ResponseWriter, err error) {
	if errors.Is(err, errBodyTooLarge) {
		writeBodyTooLarge(w)
		return
	}
	if errors.Is(err, core.ErrReferenceDocumentTooLarge) {
		http.Error(w, "reference document exceeds 2 MiB or form is invalid", http.StatusRequestEntityTooLarge)
		return
	}
	http.Error(w, err.Error(), http.StatusBadRequest)
}

// writeReferencePublishError answers a refused or failed publication. A store
// failure answers generic text, so no driver detail reaches the caller.
func writeReferencePublishError(w http.ResponseWriter, err error) {
	var input referenceInputError
	switch {
	case writeTypedRefusal(w, err, http.StatusForbidden):
	case errors.Is(err, core.ErrReferenceDocumentTooLarge):
		writeReferenceUploadError(w, err)
	case errors.As(err, &input):
		http.Error(w, input.Error(), http.StatusBadRequest)
	case isReferenceDocumentNameConflict(err):
		http.Error(w, "a reference document with that name already exists", http.StatusConflict)
	case errors.Is(err, store.ErrReferenceDocumentVersionConflict):
		http.Error(w, referenceVersionConflictText, http.StatusConflict)
	default:
		writeStoreError(w, err)
	}
}

// referenceVersionConflictText is the answer when the named predecessor is no
// longer the current version. It carries no version numbers, so it reads the
// same from every client.
const referenceVersionConflictText = "the reference document has a newer version than base_version; read the current version and revise from it"

func isReferenceDocumentNameConflict(err error) bool {
	return errors.Is(err, store.ErrReferenceDocumentNameConflict)
}
func (s *Server) deleteReferenceDocument(w http.ResponseWriter, r *http.Request) {
	if err := s.Store.DeleteReferenceDocument(r.Context(), chi.URLParam(r, "id")); err != nil {
		writeStoreError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func writeStoreError(w http.ResponseWriter, err error) {
	if errors.Is(err, store.ErrNotFound) {
		http.Error(w, err.Error(), 404)
		return
	}
	http.Error(w, "reference document store unavailable", 500)
}
