package httpapi

import (
	"context"
	"crypto/sha256"
	"fmt"

	"github.com/kidus-tiliksew/conveyor/internal/redact"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// eventsPageETag is the strong tag for GET /v1/tasks/{id}/events. It includes
// the page, the process key-cache generation, the redactor registry revision,
// and the store's EventPageRevision. It does not hash the body.
func (s *Server) eventsPageETag(ctx context.Context, taskID string, page listPage) (string, error) {
	var revision store.EventPageRevision
	if reviser, ok := s.Store.(store.EventPageReviser); ok {
		got, err := reviser.EventPageRevision(ctx, taskID)
		if err != nil {
			return "", err
		}
		revision = got
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d:%d:%d:%d:%d:%d",
		page.Limit, page.Offset, redact.GitHubAppKeyGeneration(), redact.RegistryRevision(), revision.Count, revision.MaxID)))
	return fmt.Sprintf("\"%x\"", sum), nil
}
