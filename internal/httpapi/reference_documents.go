package httpapi

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

const (
	maxReferenceDocumentBytes     = 2 << 20
	maxReferenceMultipartOverhead = 64 << 10
	maxReferenceUploadBytes       = maxReferenceDocumentBytes + maxReferenceMultipartOverhead
)

func referenceUpload(w http.ResponseWriter, r *http.Request) (string, string, string, []byte, error) {
	// Keep every accepted request in memory while parsing. The body cap leaves
	// bounded room for multipart headers and fields above the file limit, and
	// matching it here prevents oversized file parts from spilling to disk.
	if err := parseWholeFormToLimit(w, r, maxReferenceUploadBytes, maxReferenceUploadBytes); err != nil {
		return "", "", "", nil, err
	}
	defer r.MultipartForm.RemoveAll()
	file, header, err := r.FormFile("file")
	if err != nil {
		return "", "", "", nil, err
	}
	defer file.Close()
	content, err := io.ReadAll(io.LimitReader(file, maxReferenceDocumentBytes+1))
	if err != nil {
		return "", "", "", nil, err
	}
	if len(content) > maxReferenceDocumentBytes {
		return "", "", "", nil, errors.New("reference document exceeds 2 MiB")
	}
	contentType := header.Header.Get("Content-Type")
	markdown, err := core.NormalizeReferenceMarkdown(header.Filename, contentType, content)
	if err != nil {
		return "", "", "", nil, err
	}
	return strings.TrimSpace(r.FormValue("name")), header.Filename, contentType, []byte(markdown), nil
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
	name, filename, contentType, content, err := referenceUpload(w, r)
	if err != nil {
		writeReferenceUploadError(w, err)
		return
	}
	if err = core.ValidateReferenceDocumentName(name); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	document, version, err := s.Store.CreateReferenceDocument(r.Context(), core.ReferenceDocument{ID: "ref-" + core.NewTaskID(), Name: name}, core.ReferenceDocumentVersion{Filename: filename, ContentType: contentType, Content: string(content)})
	if err != nil {
		if isReferenceDocumentNameConflict(err) {
			http.Error(w, "a reference document with that name already exists", http.StatusConflict)
			return
		}
		writeStoreError(w, err)
		return
	}
	writeJSON(w, 201, map[string]any{"document": document, "version": version})
}
func (s *Server) supersedeReferenceDocument(w http.ResponseWriter, r *http.Request) {
	_, filename, contentType, content, err := referenceUpload(w, r)
	if err != nil {
		writeReferenceUploadError(w, err)
		return
	}
	version, err := s.Store.SupersedeReferenceDocument(r.Context(), chi.URLParam(r, "id"), core.ReferenceDocumentVersion{Filename: filename, ContentType: contentType, Content: string(content)})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, 201, version)
}

func writeReferenceUploadError(w http.ResponseWriter, err error) {
	if errors.Is(err, errBodyTooLarge) {
		writeBodyTooLarge(w)
		return
	}
	if strings.Contains(err.Error(), "exceeds 2 MiB") {
		http.Error(w, "reference document exceeds 2 MiB or form is invalid", http.StatusRequestEntityTooLarge)
		return
	}
	http.Error(w, err.Error(), http.StatusBadRequest)
}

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
