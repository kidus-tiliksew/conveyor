package httpapi

import (
	"net/http"

	"github.com/kidus-tiliksew/conveyor/internal/forum"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// Forum creates over MCP (component-mcp-protocol v48 invariant 44;
// component-forum v2 invariants 4 to 6 and 9 to 12; req-forum AC-3.1 to
// AC-3.5, AC-5.2; DEC-170). Each call delegates once to the Forum service
// that serves POST /threads and POST /threads/{threadID}/comments, with the
// authenticated principal and never an author field. The service judges
// the handle, the claim pair and its live claim, the claim post bound, agent
// pacing, redaction, mentions, links, and row state, and commits the post
// with its links, counters, read position, and event at once. The answer
// holds only the stored post's ID and its thread's ID, taken from the write:
// nothing is read again and nothing more is written. A create takes no
// idempotency key, so a repeated call stores a second post.

// mcpForumCreated is the answer of a create.
type mcpForumCreated struct {
	ID       string `json:"id"`
	ThreadID string `json:"thread_id"`
}

func mcpForumClaim(args map[string]any) forum.ClaimInput {
	return forum.ClaimInput{WorkOrderID: mcpForumString(args, "work_order_id"), SessionID: mcpForumString(args, "session_id")}
}

func mcpForumLinkInputs(args map[string]any) []store.ForumLinkInput {
	values, _ := args["links"].([]any)
	links := make([]store.ForumLinkInput, 0, len(values))
	for _, value := range values {
		fields, _ := value.(map[string]any)
		kind, _ := fields["target_kind"].(string)
		ref, _ := fields["target_ref"].(string)
		links = append(links, store.ForumLinkInput{TargetKind: kind, TargetRef: ref})
	}
	return links
}

func (s *Server) mcpForumCreateThread(r *http.Request, workspace string, principal forum.Principal, args map[string]any) (any, error) {
	input := forum.ThreadInput{
		SubforumID:  mcpForumString(args, "subforum_id"),
		Title:       mcpForumString(args, "title"),
		Body:        mcpForumString(args, "body"),
		HumansOnly:  mcpForumBoolArg(args, "humans_only"),
		AgentHandle: mcpForumString(args, "agent_handle"),
		Claim:       mcpForumClaim(args),
	}
	if _, supplied := args["links"]; supplied {
		input.Links = mcpForumLinkInputs(args)
	}
	result, err := s.Forum.CreateThread(r.Context(), workspace, principal, input)
	if err != nil {
		return nil, err
	}
	return mcpForumCreated{ID: result.Thread.ID, ThreadID: result.Thread.ID}, nil
}

func (s *Server) mcpForumCreateComment(r *http.Request, workspace string, principal forum.Principal, args map[string]any) (any, error) {
	input := forum.CommentInput{
		Body:            mcpForumString(args, "body"),
		ParentCommentID: mcpForumString(args, "parent_comment_id"),
		AgentHandle:     mcpForumString(args, "agent_handle"),
		Claim:           mcpForumClaim(args),
	}
	result, err := s.Forum.CreateComment(r.Context(), workspace, principal, args["thread_id"].(string), input)
	if err != nil {
		return nil, err
	}
	// The comment committed: the answer never turns into an error after the
	// write (component-mcp-protocol invariant 44).
	created := mcpForumCreated{ThreadID: result.Thread.ID}
	if result.Comment != nil {
		created.ID = result.Comment.ID
	}
	return created, nil
}
