package httpapi

import (
	"context"
	"net/http"
	"slices"

	"github.com/go-chi/chi/v5"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/forum"
	"github.com/kidus-tiliksew/conveyor/internal/redact"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// Workspace Forum admission (component-forum v2, Public surfaces;
// component-http-api invariants 4 and 9; req-accounts-and-membership AC-2.8,
// AC-3.5). Five routes admit a Companion connection token: the three reads
// (GET /subforums, GET /threads, GET /threads/{threadID}) and the two posts
// (POST /threads, POST /threads/{threadID}/comments). A Companion token there
// must name its own workspace and hold forum_participate, or it answers 403
// forbidden. Every other Forum route takes only a person's credential
// through the unchanged human guards, which refuse a Companion token with
// 401, so a Companion never reaches moderation, links, graduation, the
// member list, or a read mark, and never borrows its owner's authority. A
// person needs view_workspace everywhere and the route's own capability;
// a missing capability answers 404 workspace_not_found as every human
// workspace route does.

// newForumService builds the Forum service over a store that keeps a
// Forum. The daemon adds the Companion emitter (cmd/conveyord).
func (s *Server) newForumService(backend store.Store) *forum.Service {
	forumStore, ok := backend.(store.ForumStore)
	if !ok {
		return nil
	}
	service := &forum.Service{Store: forumStore, Intake: s.forumIntake}
	if s.Memberships != nil {
		service.Authorizer = s.Memberships
	}
	if companionStore, ok := backend.(store.CompanionStore); ok {
		service.Companions = companionStore
	}
	service.WorkOrders = backend
	if secrets, ok := backend.(redact.SecretSource); ok {
		service.Secrets = secrets
	}
	return service
}

// requireForum answers 404 when the server has no Forum service.
func (s *Server) requireForum(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.Forum == nil {
			http.NotFound(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// forumMember is the human guard chain: view_workspace and then each named
// capability.
func (s *Server) forumMember(capabilities ...core.Capability) []func(http.Handler) http.Handler {
	chain := []func(http.Handler) http.Handler{s.requireForum, s.requireWorkspaceAuth, s.resolveWorkspaceContext, s.requireWorkspaceCapability(core.CapabilityViewWorkspace)}
	for _, capability := range capabilities {
		chain = append(chain, s.requireWorkspaceCapability(capability))
	}
	return chain
}

// requireForumCompanionOrMember admits a Companion token of the path's
// workspace that holds forum_participate, or a person through the human
// guard chain with view_workspace and the named capabilities.
func (s *Server) requireForumCompanionOrMember(capabilities ...core.Capability) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		human := next
		chain := s.forumMember(capabilities...)
		for index := len(chain) - 1; index >= 1; index-- {
			human = chain[index](human)
		}
		return s.requireForum(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			token, ok := companionBearer(r)
			if !ok {
				human.ServeHTTP(w, r)
				return
			}
			authenticated, ok := s.authenticateCompanion(w, r, token)
			if !ok {
				return
			}
			connection, _ := companionFromContext(authenticated.Context())
			if !slices.Contains(connection.Capabilities, core.CapabilityForumParticipate) {
				writeForumError(w, authenticated, &forum.Error{Status: http.StatusForbidden, Code: forum.CodeForbidden, Message: "The caller may not make this request."})
				return
			}
			next.ServeHTTP(w, authenticated)
		}))
	}
}

// mountForumRoutes mounts the Forum routes under
// /v1/workspaces/{workspace_id}/forum.
func (s *Server) mountForumRoutes(r chi.Router) {
	const base = "/workspaces/{workspace_id}/forum"
	read := s.requireForumCompanionOrMember()
	post := s.requireForumCompanionOrMember(core.CapabilityForumParticipate)
	r.With(read).Get(base+"/subforums", s.listForumSubforums)
	r.With(s.forumMember(core.CapabilityManageWorkspace)...).Post(base+"/subforums", s.createForumSubforum)
	r.With(s.forumMember(core.CapabilityManageWorkspace)...).Patch(base+"/subforums/{subforumID}", s.updateForumSubforum)
	r.With(s.forumMember(core.CapabilityManageWorkspace)...).Post(base+"/subforums/{subforumID}/archive", s.archiveForumSubforum)
	r.With(s.forumMember()...).Get(base+"/members", s.listForumMembers)
	r.With(read).Get(base+"/threads", s.listForumThreads)
	r.With(post).Post(base+"/threads", s.createForumThread)
	r.With(read).Get(base+"/threads/{threadID}", s.getForumThread)
	r.With(s.forumMember(core.CapabilityForumModerate)...).Patch(base+"/threads/{threadID}", s.updateForumThread)
	r.With(post).Post(base+"/threads/{threadID}/comments", s.createForumComment)
	r.With(s.forumMember()...).Post(base+"/threads/{threadID}/read", s.markForumThreadRead)
	r.With(s.forumMember(core.CapabilityForumModerate)...).Post(base+"/threads/{threadID}/links", s.addForumThreadLink)
	r.With(s.forumMember(core.CapabilityForumModerate)...).Delete(base+"/threads/{threadID}/links/{linkID}", s.removeForumThreadLink)
	r.With(s.forumMember(core.CapabilityForumModerate, core.CapabilityCreateTasks)...).Post(base+"/threads/{threadID}/graduate/task", s.graduateForumThread)
	r.With(s.forumMember(core.CapabilityForumModerate)...).Post(base+"/threads/{threadID}/export-planning", s.exportForumThread)
}

// forumCaller returns the request's workspace and authenticated principal:
// the Companion connection that authenticated it, or the person whose
// credential did. It reads nothing from the request body or headers.
func forumCaller(ctx context.Context) (string, forum.Principal, bool) {
	workspaceID, scoped := store.WorkspaceFromContext(ctx)
	if !scoped || workspaceID == "" {
		return "", forum.Principal{}, false
	}
	if connection, ok := companionFromContext(ctx); ok {
		return workspaceID, forum.Companion(connection), true
	}
	credential, ok := store.CredentialFromContext(ctx)
	if !ok || credential.Kind != core.CredentialUser || credential.OwnerUserID == "" {
		return "", forum.Principal{}, false
	}
	return workspaceID, forum.Person(credential.OwnerUserID), true
}
