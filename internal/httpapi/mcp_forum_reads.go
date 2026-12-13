package httpapi

import (
	"encoding/json"
	"net/http"

	"github.com/kidus-tiliksew/conveyor/internal/forum"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// Forum reads over MCP (component-mcp-protocol v48 invariant 44;
// req-forum AC-5.1; req-security-boundaries AC-4.2). Each read is one
// bounded service read under a fresh admission: it keeps no snapshot, moves
// no read mark, records no consultation, and returns no has_unread or
// subscription_state. A page holds whole items only. It ends at the last
// item that keeps the encoded result within the tool's bound, next_offset
// names the first item left out, and a page that cannot hold its first
// remaining item fails with no partial result. No body, description,
// comment, or link is cut.

// mcpForumListPage is the page of list_subforums and list_forum_threads.
type mcpForumListPage struct {
	Items      []json.RawMessage `json:"items"`
	Total      int               `json:"total"`
	Limit      int               `json:"limit"`
	Offset     int               `json:"offset"`
	Evidence   string            `json:"evidence"`
	NextOffset *int              `json:"next_offset,omitempty"`
}

// mcpForumThreadPage is the page of get_forum_thread: the thread with its
// body and links, and one page of its comments as items.
type mcpForumThreadPage struct {
	Thread     forumThreadJSON   `json:"thread"`
	Links      []forumLinkJSON   `json:"links"`
	Items      []json.RawMessage `json:"items"`
	Total      int               `json:"total"`
	Limit      int               `json:"limit"`
	Offset     int               `json:"offset"`
	Evidence   string            `json:"evidence"`
	NextOffset *int              `json:"next_offset,omitempty"`
}

// encodeMCPForumItems encodes each item once.
func encodeMCPForumItems[T any](values []T) ([]json.RawMessage, error) {
	items := make([]json.RawMessage, 0, len(values))
	for _, value := range values {
		data, err := json.Marshal(value)
		if err != nil {
			return nil, err
		}
		items = append(items, data)
	}
	return items, nil
}

// boundMCPForumPage cuts items to the whole items that fit bound with the
// fixed part, sets next_offset, and checks the final encoding. setItems
// stores the kept items and the next offset in the page; encode encodes it.
func boundMCPForumPage(items []json.RawMessage, offset, total, bound int, setItems func([]json.RawMessage, *int), encode func() ([]byte, error)) error {
	setItems([]json.RawMessage{}, nil)
	base, err := encode()
	if err != nil {
		return err
	}
	// A fetch can return more rows than a separate count named, as a row can
	// enter the filter between the count and the fetch. Every fetched row is
	// a known row, so a page that leaves one out names it in next_offset
	// (component-mcp-protocol v48 invariant 44; req-forum AC-5.1).
	total = max(total, offset+len(items))
	fit := mcpForumFit(len(base), items, offset, total, bound)
	if fit == 0 && (len(items) > 0 || len(base) > bound) {
		return mcpForumBudgetError(bound)
	}
	for ; ; fit-- {
		var next *int
		// A page continues only after an item it holds. An empty fetch ends
		// the read even when a separate count still names more rows, as a
		// row can leave the filter between the count and the fetch
		// (component-mcp-protocol v48 invariant 44).
		if fit > 0 && offset+fit < total {
			value := offset + fit
			next = &value
		}
		setItems(append([]json.RawMessage{}, items[:fit]...), next)
		data, err := encode()
		if err != nil {
			return err
		}
		if len(data) <= bound {
			return nil
		}
		if fit == 0 {
			return mcpForumBudgetError(bound)
		}
	}
}

func (s *Server) mcpForumListSubforums(r *http.Request, workspace string, principal forum.Principal, args map[string]any) (any, error) {
	page := mcpForumPage(args)
	includeArchived := false
	if value := mcpForumBoolArg(args, "include_archived"); value != nil {
		includeArchived = *value
	}
	result, err := s.Forum.ListSubforums(r.Context(), workspace, principal, includeArchived, &page)
	if err != nil {
		return nil, err
	}
	rows := make([]forumSubforumJSON, 0, len(result.Subforums))
	for _, subforum := range result.Subforums {
		rows = append(rows, forumSubforumOf(subforum))
	}
	return mcpForumList(rows, result.Total, page, mcpForumEvidence(workspace, ""))
}

func (s *Server) mcpForumListThreads(r *http.Request, workspace string, principal forum.Principal, args map[string]any) (any, error) {
	page := mcpForumPage(args)
	query := forum.ThreadQuery{SubforumID: mcpForumString(args, "subforum_id"), State: mcpForumString(args, "state"), Page: &page}
	result, err := s.Forum.ListThreads(r.Context(), workspace, principal, query)
	if err != nil {
		return nil, err
	}
	rows := make([]forumThreadJSON, 0, len(result.Threads))
	for _, thread := range result.Threads {
		row := forumThreadOf(thread, false)
		row.HasUnread = nil
		rows = append(rows, row)
	}
	return mcpForumList(rows, result.Total, page, mcpForumEvidence(workspace, ""))
}

func mcpForumList[T any](rows []T, total int, page store.PageQuery, evidence string) (any, error) {
	items, err := encodeMCPForumItems(rows)
	if err != nil {
		return nil, err
	}
	out := mcpForumListPage{Total: total, Limit: page.Limit, Offset: page.Offset, Evidence: evidence}
	err = boundMCPForumPage(items, page.Offset, total, mcpForumListResponseBytes,
		func(kept []json.RawMessage, next *int) { out.Items, out.NextOffset = kept, next },
		func() ([]byte, error) { return json.Marshal(out) })
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Server) mcpForumGetThread(r *http.Request, workspace string, principal forum.Principal, args map[string]any) (any, error) {
	page := mcpForumPage(args)
	threadID := args["thread_id"].(string)
	view, err := s.Forum.GetThread(r.Context(), workspace, principal, threadID, &page)
	if err != nil {
		return nil, err
	}
	thread := forumThreadOf(view.Thread, true)
	thread.HasUnread = nil
	comments := make([]forumCommentJSON, 0, len(view.Comments.Comments))
	for _, comment := range view.Comments.Comments {
		comments = append(comments, forumCommentOf(comment))
	}
	items, err := encodeMCPForumItems(comments)
	if err != nil {
		return nil, err
	}
	out := mcpForumThreadPage{Thread: thread, Links: forumLinksOf(view.Links), Total: view.Comments.Total, Limit: page.Limit, Offset: page.Offset,
		Evidence: mcpForumEvidence(workspace, view.Thread.ID)}
	err = boundMCPForumPage(items, page.Offset, view.Comments.Total, mcpForumThreadResponseBytes,
		func(kept []json.RawMessage, next *int) { out.Items, out.NextOffset = kept, next },
		func() ([]byte, error) { return json.Marshal(out) })
	if err != nil {
		return nil, err
	}
	return out, nil
}
