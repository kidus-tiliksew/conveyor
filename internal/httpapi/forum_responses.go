package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5/middleware"

	"github.com/kidus-tiliksew/conveyor/internal/forum"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// Forum wire shapes (component-forum v2, Public surfaces). Each response is
// an explicit projection, so a stored field reaches a caller only when the
// design names it: a post's author is actor_type with user_id and
// display_name for a person, or companion_id, companion_name, and
// agent_handle for a Companion connection. No response carries a session
// ID, an owner's user ID, an actor ID, a credential, or store error text.

// forumBodyLimit bounds a Forum request body (component-forum invariant 9).
const forumBodyLimit = 256 << 10

type forumSubforumJSON struct {
	ID             string     `json:"id"`
	Slug           string     `json:"slug"`
	Name           string     `json:"name"`
	Description    string     `json:"description"`
	HumansOnly     bool       `json:"humans_only"`
	MaxAgentRounds int        `json:"max_agent_rounds"`
	ArchivedAt     *time.Time `json:"archived_at"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
}

func forumSubforumOf(subforum store.ForumSubforum) forumSubforumJSON {
	return forumSubforumJSON{ID: subforum.ID, Slug: subforum.Slug, Name: subforum.Name, Description: subforum.Description, HumansOnly: subforum.HumansOnly,
		MaxAgentRounds: subforum.MaxAgentRounds, ArchivedAt: subforum.ArchivedAt, CreatedAt: subforum.CreatedAt, UpdatedAt: subforum.UpdatedAt}
}

type forumAuthorJSON struct {
	ActorType     string `json:"actor_type"`
	UserID        string `json:"user_id,omitempty"`
	DisplayName   string `json:"display_name,omitempty"`
	CompanionID   string `json:"companion_id,omitempty"`
	CompanionName string `json:"companion_name,omitempty"`
	AgentHandle   string `json:"agent_handle,omitempty"`
}

func forumAuthorOf(author store.ForumAuthor) forumAuthorJSON {
	if author.ActorType == store.ForumActorCompanion {
		return forumAuthorJSON{ActorType: author.ActorType, CompanionID: author.CompanionID, CompanionName: author.CompanionName, AgentHandle: author.AgentHandle}
	}
	return forumAuthorJSON{ActorType: author.ActorType, UserID: author.UserID, DisplayName: author.DisplayName}
}

type forumMentionJSON struct {
	UserID      string `json:"user_id"`
	DisplayName string `json:"display_name"`
}

func forumMentionsOf(mentions []store.ForumMention) []forumMentionJSON {
	out := make([]forumMentionJSON, 0, len(mentions))
	for _, mention := range mentions {
		out = append(out, forumMentionJSON{UserID: mention.UserID, DisplayName: mention.DisplayName})
	}
	return out
}

func forumHandlesOf(handles []string) []string {
	return append([]string{}, handles...)
}

type forumThreadJSON struct {
	ID                string             `json:"id"`
	SubforumID        string             `json:"subforum_id"`
	Title             string             `json:"title"`
	Body              *string            `json:"body,omitempty"`
	State             string             `json:"state"`
	HumansOnly        bool               `json:"humans_only"`
	Author            forumAuthorJSON    `json:"author"`
	MentionedUsers    []forumMentionJSON `json:"mentioned_users"`
	MentionedHandles  []string           `json:"mentioned_handles"`
	OriginWorkOrderID string             `json:"origin_work_order_id,omitempty"`
	LastActivityAt    time.Time          `json:"last_activity_at"`
	CommentCount      int                `json:"comment_count"`
	CreatedAt         time.Time          `json:"created_at"`
	UpdatedAt         time.Time          `json:"updated_at"`
	HasUnread         *bool              `json:"has_unread,omitempty"`
}

// forumThreadOf projects a thread. withBody is false for a list row, which
// carries no body.
func forumThreadOf(thread store.ForumThread, withBody bool) forumThreadJSON {
	out := forumThreadJSON{ID: thread.ID, SubforumID: thread.SubforumID, Title: thread.Title, State: string(thread.State), HumansOnly: thread.HumansOnly,
		Author: forumAuthorOf(thread.Author), MentionedUsers: forumMentionsOf(thread.MentionedUsers), MentionedHandles: forumHandlesOf(thread.MentionedHandles),
		OriginWorkOrderID: thread.OriginWorkOrderID, LastActivityAt: thread.LastActivityAt, CommentCount: thread.CommentCount, CreatedAt: thread.CreatedAt,
		UpdatedAt: thread.UpdatedAt}
	if withBody {
		body := thread.Body
		out.Body = &body
	}
	if thread.HasUnread != nil {
		value := *thread.HasUnread
		out.HasUnread = &value
	}
	return out
}

type forumCommentJSON struct {
	ID                string             `json:"id"`
	ThreadID          string             `json:"thread_id"`
	ParentCommentID   *string            `json:"parent_comment_id"`
	Body              string             `json:"body"`
	Author            forumAuthorJSON    `json:"author"`
	MentionedUsers    []forumMentionJSON `json:"mentioned_users"`
	MentionedHandles  []string           `json:"mentioned_handles"`
	OriginWorkOrderID string             `json:"origin_work_order_id,omitempty"`
	CreatedAt         time.Time          `json:"created_at"`
}

func forumCommentOf(comment store.ForumComment) forumCommentJSON {
	out := forumCommentJSON{ID: comment.ID, ThreadID: comment.ThreadID, Body: comment.Body, Author: forumAuthorOf(comment.Author),
		MentionedUsers: forumMentionsOf(comment.MentionedUsers), MentionedHandles: forumHandlesOf(comment.MentionedHandles),
		OriginWorkOrderID: comment.OriginWorkOrderID, CreatedAt: comment.CreatedAt}
	if comment.ParentCommentID != "" {
		parent := comment.ParentCommentID
		out.ParentCommentID = &parent
	}
	return out
}

type forumLinkJSON struct {
	ID             string    `json:"id"`
	ThreadID       string    `json:"thread_id"`
	TargetKind     string    `json:"target_kind"`
	TargetRef      string    `json:"target_ref"`
	Relation       string    `json:"relation"`
	IdempotencyKey string    `json:"idempotency_key,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
}

func forumLinkOf(link store.ForumThreadLink) forumLinkJSON {
	return forumLinkJSON{ID: link.ID, ThreadID: link.ThreadID, TargetKind: link.TargetKind, TargetRef: link.TargetRef, Relation: link.Relation,
		IdempotencyKey: link.IdempotencyKey, CreatedAt: link.CreatedAt}
}

func forumLinksOf(links []store.ForumThreadLink) []forumLinkJSON {
	out := make([]forumLinkJSON, 0, len(links))
	for _, link := range links {
		out = append(out, forumLinkOf(link))
	}
	return out
}

// forumInternalMessage is the message of the generic 500.
const forumInternalMessage = "An internal error occurred."

// writeForumError answers a Forum refusal as JSON {error, message} with
// fields on validation_failed, and any other failure as the generic 500
// after a redacted log line with the request ID (component-forum, State and
// failure; DEC-105(1)).
func writeForumError(w http.ResponseWriter, r *http.Request, err error) {
	if typed := forum.AsError(err); typed != nil {
		if typed.Status == http.StatusUnauthorized {
			w.Header().Set("WWW-Authenticate", "Bearer")
		}
		body := map[string]any{"error": typed.Code, "message": typed.Message}
		if typed.Code == forum.CodeValidationFailed {
			fields := typed.Fields
			if fields == nil {
				fields = []forum.FieldError{}
			}
			body["fields"] = fields
		}
		writeJSON(w, typed.Status, body)
		return
	}
	log.Printf("httpapi: forum request failed: request_id=%q method=%s path=%q error=%q", middleware.GetReqID(r.Context()), r.Method, r.URL.Path, redactedErrorLogText(err))
	writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal_error", "message": forumInternalMessage})
}

// forumValidation is a 422 refusal of one field.
func forumValidation(field, message string) *forum.Error {
	return &forum.Error{Status: http.StatusUnprocessableEntity, Code: forum.CodeValidationFailed, Message: "A request field is not valid.", Fields: []forum.FieldError{{Field: field, Message: message}}}
}

// forumBody is a decoded closed-schema JSON object body. Fields are read
// with presence: an absent field is nil, and null, a wrong type, or an
// unknown field answers 422 (component-forum invariant 9).
type forumBody map[string]json.RawMessage

// forumBodyTooLarge is the 413 refusal of a body over the Forum bound.
func forumBodyTooLarge() *forum.Error {
	return &forum.Error{Status: http.StatusRequestEntityTooLarge, Code: "body_too_large", Message: "The request body exceeds the size limit."}
}

// discardForumBody applies the 256 KiB body bound to a route that reads no
// body: a larger body answers 413, and any bytes within the bound are read
// and ignored (component-forum invariant 9). ok is false after it answered.
func discardForumBody(w http.ResponseWriter, r *http.Request) bool {
	_, err := readBoundedBody(w, r, forumBodyLimit)
	if errors.Is(err, errBodyTooLarge) {
		writeForumError(w, r, forumBodyTooLarge())
		return false
	}
	if err != nil {
		writeForumError(w, r, forumValidation("body", "the request body could not be read"))
		return false
	}
	return true
}

// readForumBody reads at most 256 KiB and decodes one JSON object. A larger
// body answers 413 before any field is judged; anything that is not one
// object answers 422.
func readForumBody(w http.ResponseWriter, r *http.Request, allowed ...string) (forumBody, error) {
	raw, err := readBoundedBody(w, r, forumBodyLimit)
	if errors.Is(err, errBodyTooLarge) {
		return nil, forumBodyTooLarge()
	}
	if err != nil {
		return nil, forumValidation("body", "the request body could not be read")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var body forumBody
	if err := decoder.Decode(&body); err != nil || body == nil {
		return nil, forumValidation("body", "the request body must be one JSON object")
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, forumValidation("body", "the request body must be one JSON object")
	}
	for name := range body {
		known := false
		for _, field := range allowed {
			if name == field {
				known = true
				break
			}
		}
		if !known {
			return nil, forumValidation(name, name+" is not a field of this request")
		}
	}
	return body, nil
}

func (b forumBody) str(name string) (*string, error) {
	raw, ok := b[name]
	if !ok {
		return nil, nil
	}
	var value string
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, &value) != nil {
		return nil, forumValidation(name, name+" must be a string")
	}
	return &value, nil
}

func (b forumBody) boolean(name string) (*bool, error) {
	raw, ok := b[name]
	if !ok {
		return nil, nil
	}
	var value bool
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, &value) != nil {
		return nil, forumValidation(name, name+" must be true or false")
	}
	return &value, nil
}

func (b forumBody) integer(name string) (*int, error) {
	raw, ok := b[name]
	if !ok {
		return nil, nil
	}
	value, err := strconv.Atoi(string(bytes.TrimSpace(raw)))
	if err != nil {
		return nil, forumValidation(name, name+" must be a whole number")
	}
	return &value, nil
}

// links reads an array of link objects, each the closed schema
// {target_kind, target_ref}.
func (b forumBody) links(name string) ([]store.ForumLinkInput, error) {
	raw, ok := b[name]
	if !ok {
		return nil, nil
	}
	var items []json.RawMessage
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, &items) != nil {
		return nil, forumValidation(name, name+" must be an array of link objects")
	}
	out := make([]store.ForumLinkInput, 0, len(items))
	for _, item := range items {
		var fields forumBody
		if json.Unmarshal(item, &fields) != nil || fields == nil {
			return nil, forumValidation(name, "each link must be an object with target_kind and target_ref")
		}
		for field := range fields {
			if field != "target_kind" && field != "target_ref" {
				return nil, forumValidation(name, field+" is not a field of a link")
			}
		}
		kind, err := fields.str("target_kind")
		if err != nil {
			return nil, err
		}
		ref, err := fields.str("target_ref")
		if err != nil {
			return nil, err
		}
		if kind == nil || ref == nil {
			return nil, forumValidation(name, "each link needs target_kind and target_ref")
		}
		out = append(out, store.ForumLinkInput{TargetKind: *kind, TargetRef: *ref})
	}
	return out, nil
}
