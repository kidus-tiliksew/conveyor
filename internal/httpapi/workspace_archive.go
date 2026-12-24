package httpapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kidus-tiliksew/conveyor/internal/store"
)

const (
	workspaceNameMismatchCode    = "workspace_name_mismatch"
	workspaceNameMismatchMessage = "The typed name does not match the workspace name. The workspace is not archived. Send the exact workspace name."

	// The restore clients read this code, so it must not change.
	workspaceSettingsNotLoadedCode    = "workspace_settings_not_loaded"
	workspaceSettingsNotLoadedMessage = "The workspace was not restored and stays archived. Its settings do not load on this server. The person who runs the server has to look at the server log."
)

// workspaceArchives returns the archive store of the configured workspace
// backend. A server without one cannot archive, list, or restore, so its
// routes answer the usual not-found refusal.
func (s *Server) workspaceArchives() (store.WorkspaceArchiveStore, bool) {
	archives, ok := s.Workspaces.(store.WorkspaceArchiveStore)
	return archives, ok
}

// requireArchivedWorkspaceClass admits a signed-in person to the archived
// workspace routes. It resolves no workspace, because the ordinary resolution
// refuses every archived one. The store decides which archived workspaces the
// person operates, so no handler reads a role.
func (s *Server) requireArchivedWorkspaceClass(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authenticated, ok := s.withHumanCredential(w, r)
		if !ok {
			return
		}
		next.ServeHTTP(w, authenticated)
	})
}

type workspaceArchivedResponse struct {
	ID         string    `json:"id"`
	Archived   bool      `json:"archived"`
	ArchivedAt time.Time `json:"archived_at"`
	ArchivedBy string    `json:"archived_by"`
}

type workspaceRestoredResponse struct {
	ID       string `json:"id"`
	Archived bool   `json:"archived"`
}

// getWorkspaceArchivePreview serves what an operator sees before an archive.
func (s *Server) getWorkspaceArchivePreview(w http.ResponseWriter, r *http.Request) {
	archives, ok := s.workspaceArchives()
	workspaceID, scoped := store.WorkspaceFromContext(r.Context())
	if !ok || !scoped {
		writeWorkspaceNotFound(w)
		return
	}
	preview, err := archives.WorkspaceArchivePreview(r.Context(), workspaceID)
	if err != nil {
		writeWorkspaceArchiveFailure(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, preview)
}

// archiveWorkspace archives the resolved workspace when the request carries
// its exact name. A workspace that another request archived first answers as
// every archived workspace does.
func (s *Server) archiveWorkspace(w http.ResponseWriter, r *http.Request) {
	archives, ok := s.workspaceArchives()
	workspaceID, scoped := store.WorkspaceFromContext(r.Context())
	if !ok || !scoped {
		writeWorkspaceNotFound(w)
		return
	}
	var request struct {
		Name string `json:"name"`
	}
	if err := decodeStrictBoundedJSON(w, r, accountRouteBodyLimit, &request); err != nil {
		writeBodyDecodeError(w, err)
		return
	}
	state, err := archives.ArchiveWorkspace(r.Context(), workspaceID, request.Name)
	if errors.Is(err, store.ErrWorkspaceNameMismatch) {
		w.Header().Set(refusalErrorCodeHeader, workspaceNameMismatchCode)
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": workspaceNameMismatchCode, "message": workspaceNameMismatchMessage})
		return
	}
	if err != nil {
		writeWorkspaceArchiveFailure(w, r, err)
		return
	}
	if !state.Changed {
		writeWorkspaceNotFound(w)
		return
	}
	writeJSON(w, http.StatusOK, workspaceArchivedResponse{ID: state.ID, Archived: true, ArchivedAt: state.ArchivedAt, ArchivedBy: state.ArchivedBy})
}

// listArchivedWorkspaces lists the archived workspaces that the caller
// operates. A caller who operates none gets an empty list.
func (s *Server) listArchivedWorkspaces(w http.ResponseWriter, r *http.Request) {
	archives, ok := s.workspaceArchives()
	if !ok {
		writeWorkspaceNotFound(w)
		return
	}
	page, ok := readListPage(w, r, 0)
	if !ok {
		return
	}
	items, err := archives.ListArchivedWorkspaces(r.Context())
	if err != nil {
		writeWorkspaceArchiveFailure(w, r, err)
		return
	}
	if items == nil {
		items = []store.ArchivedWorkspace{}
	}
	writeWorkspaceMembershipPage(w, page, items)
}

// restoreWorkspace restores an archived workspace that the caller operates. A
// live workspace and one that the caller does not operate answer alike.
func (s *Server) restoreWorkspace(w http.ResponseWriter, r *http.Request) {
	archives, ok := s.workspaceArchives()
	if !ok {
		writeWorkspaceNotFound(w)
		return
	}
	workspaceID := strings.TrimSpace(chi.URLParam(r, "workspace_id"))
	for _, selector := range []string{r.URL.Query().Get("workspace_id"), r.Header.Get("X-Workspace-ID")} {
		if selector = strings.TrimSpace(selector); selector != "" && selector != workspaceID {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "workspace_conflict", "message": "path workspace conflicts with supplied context"})
			return
		}
	}
	body, err := readBoundedBody(w, r, accountRouteBodyLimit)
	if err == nil && len(bytes.TrimSpace(body)) != 0 {
		err = errors.New("a restore takes no request body")
	}
	if err != nil {
		writeBodyDecodeError(w, err)
		return
	}
	ctx := r.Context()
	if s.CheckWorkspaceRestore != nil {
		ctx = store.WithWorkspaceRestoreCheck(ctx, s.CheckWorkspaceRestore)
	}
	state, err := archives.RestoreWorkspace(ctx, workspaceID)
	if errors.Is(err, store.ErrWorkspaceSettingsNotLoaded) {
		log.Printf(`level=error msg="workspace not restored: its settings do not load on this server" workspace=%s reason=%q`, workspaceID, redactedErrorLogText(err))
		w.Header().Set(refusalErrorCodeHeader, workspaceSettingsNotLoadedCode)
		writeJSON(w, http.StatusConflict, map[string]string{"error": workspaceSettingsNotLoadedCode, "message": workspaceSettingsNotLoadedMessage})
		return
	}
	if err != nil {
		writeWorkspaceArchiveFailure(w, r, err)
		return
	}
	if !state.Changed {
		writeWorkspaceNotFound(w)
		return
	}
	writeJSON(w, http.StatusOK, workspaceRestoredResponse{ID: state.ID})
}

// writeWorkspaceArchiveFailure answers a missing workspace or right with the
// one not-found refusal and every other error as a store failure.
func writeWorkspaceArchiveFailure(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, store.ErrNotFound) {
		writeWorkspaceNotFound(w)
		return
	}
	writeStoreFailure(w, r, err)
}

// errWorkspaceStateRead reports that the archive state of an open request's
// workspace could not be read. The request then ends without its answer. It is
// a store failure with no store text, because the log line holds the cause.
var errWorkspaceStateRead = fmt.Errorf("workspace state: %w", store.ErrBackendOperation)

// requireOpenWorkspace checks that the workspace of a request that is already
// admitted is still not archived. A stream or a wait outlives its admission,
// so it calls this before each protected read and each output. It reads the
// current state and never the request's role memo. An archived workspace is
// errWorkspaceNotVisible, and a failed read is errWorkspaceStateRead.
//
// A server without a workspace registry, or with one that has no archive
// state, holds no archived workspace.
func (s *Server) requireOpenWorkspace(ctx context.Context) error {
	archives, _ := s.workspaceArchives()
	workspaceID, scoped := store.WorkspaceFromContext(ctx)
	if !scoped {
		return nil
	}
	return workspaceOpen(ctx, archives, workspaceID)
}

// workspaceOpen is the check of requireOpenWorkspace with the archive store.
func workspaceOpen(ctx context.Context, archives store.WorkspaceArchiveStore, workspaceID string) error {
	if archives == nil {
		return nil
	}
	open, err := store.WorkspaceOpen(ctx, archives, workspaceID)
	return workspaceOpenRefusal(open, err)
}

// backgroundAcceptTimeout bounds the state read that accepts background work.
const backgroundAcceptTimeout = 5 * time.Second

// acceptBackgroundWork reads the workspace's present run for work that goes on
// after a request. A request calls it once, when it is known to start such work
// and before its answer is written, and hands the run to all of that work. The
// work starts nothing when accepted is false: the workspace is archived, or its
// state is unreadable, which is logged. A server that keeps no archive state
// accepts all work with a run that carries nothing.
func (s *Server) acceptBackgroundWork(workspaceID string) (run store.WorkspaceRun, accepted bool) {
	archives, ok := s.workspaceArchives()
	if !ok {
		return store.WorkspaceRun{}, true
	}
	ctx, cancel := context.WithTimeout(context.Background(), backgroundAcceptTimeout)
	defer cancel()
	run, open, err := store.AcceptWorkspaceRun(ctx, archives, workspaceID)
	return run, workspaceOpenRefusal(open, err) == nil
}

func workspaceOpenRefusal(open bool, err error) error {
	if errors.Is(err, store.ErrNotFound) || err == nil && !open {
		return errWorkspaceNotVisible
	}
	if err != nil {
		log.Printf("httpapi: open workspace check: error=%q", redactedErrorLogText(err))
		return errWorkspaceStateRead
	}
	return nil
}
