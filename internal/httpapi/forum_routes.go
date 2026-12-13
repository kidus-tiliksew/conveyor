package httpapi

import (
	"net/http"
	"net/url"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kidus-tiliksew/conveyor/internal/forum"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// Workspace Forum REST handlers (component-forum v2, Public surfaces and
// State and failure; req-forum AC-2.2, AC-2.3, AC-3.1 to AC-3.6, AC-4.1 to
// AC-4.3). Each request is judged in the design's order: admission (the
// route guards), the body size (413), the page parameters (plain 400), the
// closed schema and fields that need no stored row (422), the path rows
// (404), and then the service's handle, claim, state, bound, and row
// checks. The handlers pass only the authenticated principal to the
// service, never an author field from the request.

// forumPage reads the shared page parameters. A route with a default page
// always pages; one without pages only when the request names a limit.
func forumPage(w http.ResponseWriter, r *http.Request, defaultLimit int) (listPage, *store.PageQuery, bool) {
	page, ok := readListPage(w, r, defaultLimit)
	if !ok {
		return listPage{}, nil, false
	}
	if !page.Paged {
		return page, nil, true
	}
	query := page.query()
	return page, &query, true
}

// forumQueryValue reads an optional query filter given at most once.
func forumQueryValue(values url.Values, name string) (*string, error) {
	list, ok := values[name]
	if !ok {
		return nil, nil
	}
	if len(list) != 1 {
		return nil, forumValidation(name, name+" must be given once")
	}
	return &list[0], nil
}

// forumQueryBool reads an optional true or false filter.
func forumQueryBool(values url.Values, name string) (*bool, error) {
	value, err := forumQueryValue(values, name)
	if err != nil || value == nil {
		return nil, err
	}
	switch *value {
	case "true":
		result := true
		return &result, nil
	case "false":
		result := false
		return &result, nil
	}
	return nil, forumValidation(name, name+" must be true or false")
}

func forumCallerOrFail(w http.ResponseWriter, r *http.Request) (string, forum.Principal, bool) {
	workspaceID, principal, ok := forumCaller(r.Context())
	if !ok {
		writeForumError(w, r, &forum.Error{Status: http.StatusUnauthorized, Code: forum.CodeUnauthorized, Message: "The credential is missing, not valid, or not admitted on this route."})
	}
	return workspaceID, principal, ok
}

func (s *Server) listForumSubforums(w http.ResponseWriter, r *http.Request) {
	workspaceID, principal, ok := forumCallerOrFail(w, r)
	if !ok {
		return
	}
	page, query, ok := forumPage(w, r, 0)
	if !ok {
		return
	}
	includeArchived, err := forumQueryBool(r.URL.Query(), "include_archived")
	if err != nil {
		writeForumError(w, r, err)
		return
	}
	result, err := s.Forum.ListSubforums(r.Context(), workspaceID, principal, includeArchived != nil && *includeArchived, query)
	if err != nil {
		writeForumError(w, r, err)
		return
	}
	rows := make([]forumSubforumJSON, 0, len(result.Subforums))
	for _, subforum := range result.Subforums {
		rows = append(rows, forumSubforumOf(subforum))
	}
	page.writeHeaders(w, result.Total)
	writeJSON(w, http.StatusOK, map[string]any{"subforums": rows})
}

func readSubforumFields(body forumBody) (forum.SubforumPatch, error) {
	var patch forum.SubforumPatch
	var err error
	if patch.Name, err = body.str("name"); err != nil {
		return patch, err
	}
	if patch.Description, err = body.str("description"); err != nil {
		return patch, err
	}
	if patch.HumansOnly, err = body.boolean("humans_only"); err != nil {
		return patch, err
	}
	if patch.MaxAgentRounds, err = body.integer("max_agent_rounds"); err != nil {
		return patch, err
	}
	return patch, nil
}

func (s *Server) createForumSubforum(w http.ResponseWriter, r *http.Request) {
	workspaceID, principal, ok := forumCallerOrFail(w, r)
	if !ok {
		return
	}
	body, err := readForumBody(w, r, "slug", "name", "description", "humans_only", "max_agent_rounds")
	if err != nil {
		writeForumError(w, r, err)
		return
	}
	slug, err := body.str("slug")
	if err != nil {
		writeForumError(w, r, err)
		return
	}
	fields, err := readSubforumFields(body)
	if err != nil {
		writeForumError(w, r, err)
		return
	}
	created, err := s.Forum.CreateSubforum(r.Context(), workspaceID, principal, forum.SubforumInput{Slug: slug, Name: fields.Name, Description: fields.Description, HumansOnly: fields.HumansOnly, MaxAgentRounds: fields.MaxAgentRounds})
	if err != nil {
		writeForumError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, forumSubforumOf(created))
}

func (s *Server) updateForumSubforum(w http.ResponseWriter, r *http.Request) {
	workspaceID, principal, ok := forumCallerOrFail(w, r)
	if !ok {
		return
	}
	body, err := readForumBody(w, r, "name", "description", "humans_only", "max_agent_rounds")
	if err != nil {
		writeForumError(w, r, err)
		return
	}
	patch, err := readSubforumFields(body)
	if err != nil {
		writeForumError(w, r, err)
		return
	}
	updated, err := s.Forum.UpdateSubforum(r.Context(), workspaceID, principal, chi.URLParam(r, "subforumID"), patch)
	if err != nil {
		writeForumError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, forumSubforumOf(updated))
}

func (s *Server) archiveForumSubforum(w http.ResponseWriter, r *http.Request) {
	workspaceID, principal, ok := forumCallerOrFail(w, r)
	if !ok {
		return
	}
	archived, err := s.Forum.ArchiveSubforum(r.Context(), workspaceID, principal, chi.URLParam(r, "subforumID"))
	if err != nil {
		writeForumError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, forumSubforumOf(archived))
}

func (s *Server) listForumMembers(w http.ResponseWriter, r *http.Request) {
	workspaceID, principal, ok := forumCallerOrFail(w, r)
	if !ok {
		return
	}
	page, query, ok := forumPage(w, r, 0)
	if !ok {
		return
	}
	result, err := s.Forum.ListMembers(r.Context(), workspaceID, principal, query)
	if err != nil {
		writeForumError(w, r, err)
		return
	}
	rows := make([]forumMentionJSON, 0, len(result.Members))
	for _, member := range result.Members {
		rows = append(rows, forumMentionJSON{UserID: member.UserID, DisplayName: member.DisplayName})
	}
	page.writeHeaders(w, result.Total)
	writeJSON(w, http.StatusOK, map[string]any{"members": rows})
}

func (s *Server) listForumThreads(w http.ResponseWriter, r *http.Request) {
	workspaceID, principal, ok := forumCallerOrFail(w, r)
	if !ok {
		return
	}
	page, query, ok := forumPage(w, r, store.ForumDefaultThreadPageLimit)
	if !ok {
		return
	}
	values := r.URL.Query()
	filter := forum.ThreadQuery{Page: query}
	var err error
	if filter.SubforumID, err = forumQueryValue(values, "subforum_id"); err == nil {
		if filter.State, err = forumQueryValue(values, "state"); err == nil {
			if filter.UnreadOnly, err = forumQueryBool(values, "unread_only"); err == nil {
				filter.Q, err = forumQueryValue(values, "q")
			}
		}
	}
	if err != nil {
		writeForumError(w, r, err)
		return
	}
	if filter.UnreadOnly != nil && principal.IsCompanion() {
		writeForumError(w, r, forumValidation("unread_only", "unread_only is only for a person"))
		return
	}
	result, err := s.Forum.ListThreads(r.Context(), workspaceID, principal, filter)
	if err != nil {
		writeForumError(w, r, err)
		return
	}
	rows := make([]forumThreadJSON, 0, len(result.Threads))
	for _, thread := range result.Threads {
		rows = append(rows, forumThreadOf(thread, false))
	}
	page.writeHeaders(w, result.Total)
	writeJSON(w, http.StatusOK, map[string]any{"threads": rows})
}

// readForumClaim reads the claim pair of a post body.
func readForumClaim(body forumBody) (forum.ClaimInput, error) {
	var claim forum.ClaimInput
	var err error
	if claim.WorkOrderID, err = body.str("work_order_id"); err != nil {
		return claim, err
	}
	claim.SessionID, err = body.str("session_id")
	return claim, err
}

func (s *Server) createForumThread(w http.ResponseWriter, r *http.Request) {
	workspaceID, principal, ok := forumCallerOrFail(w, r)
	if !ok {
		return
	}
	body, err := readForumBody(w, r, "subforum_id", "title", "body", "humans_only", "links", "agent_handle", "work_order_id", "session_id")
	if err != nil {
		writeForumError(w, r, err)
		return
	}
	var input forum.ThreadInput
	if input.SubforumID, err = body.str("subforum_id"); err == nil {
		if input.Title, err = body.str("title"); err == nil {
			if input.Body, err = body.str("body"); err == nil {
				if input.HumansOnly, err = body.boolean("humans_only"); err == nil {
					if input.Links, err = body.links("links"); err == nil {
						if input.AgentHandle, err = body.str("agent_handle"); err == nil {
							input.Claim, err = readForumClaim(body)
						}
					}
				}
			}
		}
	}
	if err != nil {
		writeForumError(w, r, err)
		return
	}
	result, err := s.Forum.CreateThread(r.Context(), workspaceID, principal, input)
	if err != nil {
		writeForumError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, forumThreadOf(result.Thread, true))
}

func (s *Server) getForumThread(w http.ResponseWriter, r *http.Request) {
	workspaceID, principal, ok := forumCallerOrFail(w, r)
	if !ok {
		return
	}
	page, query, ok := forumPage(w, r, store.ForumDefaultCommentPageLimit)
	if !ok {
		return
	}
	view, err := s.Forum.GetThread(r.Context(), workspaceID, principal, chi.URLParam(r, "threadID"), query)
	if err != nil {
		writeForumError(w, r, err)
		return
	}
	comments := make([]forumCommentJSON, 0, len(view.Comments.Comments))
	for _, comment := range view.Comments.Comments {
		comments = append(comments, forumCommentOf(comment))
	}
	body := map[string]any{"thread": forumThreadOf(view.Thread, true), "links": forumLinksOf(view.Links), "comments": comments}
	// A person's detail also carries the caller's own thread subscription,
	// read as GET .../subscription reads it. A Companion's has none, and no
	// lookup runs for its owner. A failed read fails the read
	// (component-forum v2, Public surfaces; component-operator-notifications
	// v5, Public surfaces).
	if !principal.IsCompanion() && s.ForumSubscriptions != nil {
		state, err := s.forumSubscriptionState(r.Context(), workspaceID, view.Thread.ID, principal.UserID)
		if err != nil {
			writeForumError(w, r, err)
			return
		}
		body["subscription_state"] = state
	}
	page.writeHeaders(w, view.Comments.Total)
	writeJSON(w, http.StatusOK, body)
}

func (s *Server) updateForumThread(w http.ResponseWriter, r *http.Request) {
	workspaceID, principal, ok := forumCallerOrFail(w, r)
	if !ok {
		return
	}
	body, err := readForumBody(w, r, "state", "humans_only")
	if err != nil {
		writeForumError(w, r, err)
		return
	}
	var patch forum.ThreadPatch
	if patch.State, err = body.str("state"); err == nil {
		patch.HumansOnly, err = body.boolean("humans_only")
	}
	if err != nil {
		writeForumError(w, r, err)
		return
	}
	updated, err := s.Forum.UpdateThread(r.Context(), workspaceID, principal, chi.URLParam(r, "threadID"), patch)
	if err != nil {
		writeForumError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, forumThreadOf(updated, true))
}

func (s *Server) createForumComment(w http.ResponseWriter, r *http.Request) {
	workspaceID, principal, ok := forumCallerOrFail(w, r)
	if !ok {
		return
	}
	body, err := readForumBody(w, r, "body", "parent_comment_id", "agent_handle", "work_order_id", "session_id")
	if err != nil {
		writeForumError(w, r, err)
		return
	}
	var input forum.CommentInput
	if input.Body, err = body.str("body"); err == nil {
		if input.ParentCommentID, err = body.str("parent_comment_id"); err == nil {
			if input.AgentHandle, err = body.str("agent_handle"); err == nil {
				input.Claim, err = readForumClaim(body)
			}
		}
	}
	if err != nil {
		writeForumError(w, r, err)
		return
	}
	result, err := s.Forum.CreateComment(r.Context(), workspaceID, principal, chi.URLParam(r, "threadID"), input)
	if err != nil {
		writeForumError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, forumCommentOf(*result.Comment))
}

func (s *Server) markForumThreadRead(w http.ResponseWriter, r *http.Request) {
	workspaceID, principal, ok := forumCallerOrFail(w, r)
	if !ok {
		return
	}
	cursor, err := s.Forum.MarkRead(r.Context(), workspaceID, principal, chi.URLParam(r, "threadID"))
	if err != nil {
		writeForumError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"thread_id": cursor.ThreadID, "last_read_at": cursor.LastReadAt.UTC().Format(time.RFC3339Nano)})
}

func (s *Server) addForumThreadLink(w http.ResponseWriter, r *http.Request) {
	workspaceID, principal, ok := forumCallerOrFail(w, r)
	if !ok {
		return
	}
	body, err := readForumBody(w, r, "target_kind", "target_ref")
	if err != nil {
		writeForumError(w, r, err)
		return
	}
	kind, err := body.str("target_kind")
	if err != nil {
		writeForumError(w, r, err)
		return
	}
	ref, err := body.str("target_ref")
	if err != nil {
		writeForumError(w, r, err)
		return
	}
	if kind == nil {
		writeForumError(w, r, forumValidation("target_kind", "target_kind is required"))
		return
	}
	if ref == nil {
		writeForumError(w, r, forumValidation("target_ref", "target_ref is required"))
		return
	}
	link, created, err := s.Forum.AddLink(r.Context(), workspaceID, principal, chi.URLParam(r, "threadID"), store.ForumLinkInput{TargetKind: *kind, TargetRef: *ref})
	if err != nil {
		writeForumError(w, r, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, forumLinkOf(link))
}

func (s *Server) removeForumThreadLink(w http.ResponseWriter, r *http.Request) {
	workspaceID, principal, ok := forumCallerOrFail(w, r)
	if !ok {
		return
	}
	if err := s.Forum.RemoveLink(r.Context(), workspaceID, principal, chi.URLParam(r, "threadID"), chi.URLParam(r, "linkID")); err != nil {
		writeForumError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) graduateForumThread(w http.ResponseWriter, r *http.Request) {
	workspaceID, principal, ok := forumCallerOrFail(w, r)
	if !ok {
		return
	}
	body, err := readForumBody(w, r, "repo", "idempotency_key")
	if err != nil {
		writeForumError(w, r, err)
		return
	}
	var input forum.GraduationInput
	if input.Repo, err = body.str("repo"); err == nil {
		input.IdempotencyKey, err = body.str("idempotency_key")
	}
	if err != nil {
		writeForumError(w, r, err)
		return
	}
	result, err := s.Forum.Graduate(r.Context(), workspaceID, principal, chi.URLParam(r, "threadID"), input)
	if err != nil {
		writeForumError(w, r, err)
		return
	}
	status := http.StatusOK
	if result.Created {
		status = http.StatusCreated
	}
	writeJSON(w, status, map[string]any{"task_id": result.TaskID, "thread": forumThreadOf(result.Thread, true), "links": forumLinksOf(result.Links)})
}

func (s *Server) exportForumThread(w http.ResponseWriter, r *http.Request) {
	workspaceID, principal, ok := forumCallerOrFail(w, r)
	if !ok {
		return
	}
	markdown, err := s.Forum.ExportPlanning(r.Context(), workspaceID, principal, chi.URLParam(r, "threadID"))
	if err != nil {
		writeForumError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"markdown": markdown})
}
