package forum

import (
	"context"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// AddLink stores a related link on a thread (forum_moderate; req-forum
// AC-4.1). The target must exist in the workspace; a repo_path needs only
// its repository to. A link the thread already holds is returned with
// created false and nothing is written (component-forum invariant 12).
func (s *Service) AddLink(ctx context.Context, workspaceID string, principal Principal, threadID string, input store.ForumLinkInput) (store.ForumThreadLink, bool, error) {
	if err := s.authorize(ctx, workspaceID, principal, false, core.CapabilityViewWorkspace, core.CapabilityForumModerate); err != nil {
		return store.ForumThreadLink{}, false, err
	}
	normalized, err := store.NormalizeForumLinkInput(input)
	if err != nil {
		return store.ForumThreadLink{}, false, storeError(err, "target_ref")
	}
	if err := pathID(threadID); err != nil {
		return store.ForumThreadLink{}, false, err
	}
	link, created, err := s.Store.AddForumThreadLink(scope(ctx, workspaceID, principal, ""), threadID, normalized)
	if err != nil {
		return store.ForumThreadLink{}, false, storeError(err, "target_ref")
	}
	return link, created, nil
}

// RemoveLink removes one link of any relation (forum_moderate). A missing
// thread, then a missing link, answers 404; an archived thread 409.
func (s *Service) RemoveLink(ctx context.Context, workspaceID string, principal Principal, threadID, linkID string) error {
	if err := s.authorize(ctx, workspaceID, principal, false, core.CapabilityViewWorkspace, core.CapabilityForumModerate); err != nil {
		return err
	}
	if err := pathID(threadID); err != nil {
		return err
	}
	if err := pathID(linkID); err != nil {
		return err
	}
	return storeError(s.Store.RemoveForumThreadLink(scope(ctx, workspaceID, principal, ""), threadID, linkID), "link_id")
}
