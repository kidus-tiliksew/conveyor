package httpapi

import (
	"context"
	"crypto/sha256"
	"fmt"

	"github.com/kidus-tiliksew/conveyor/internal/redact"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// eventsETagProbe runs after the redactor snapshot is captured and before the
// tag is admitted. Tests use it to invalidate the cache between those steps.
var eventsETagProbe func()

// eventsPageBoundProbe runs after a revision lookup and before the page read
// on the 200 path. Tests append between those steps.
var eventsPageBoundProbe func()

// eventsPageRenderedProbe runs after the page is redacted and before a tag is
// published. Tests register a secret between those steps.
var eventsPageRenderedProbe func()

// eventPageBindAttempts is how many times a 200 re-reads a page whose
// revision moved during the read. A page that never settles is served
// without a strong tag.
const eventPageBindAttempts = 4

// eventsPageETag is the strong tag for GET /v1/tasks/{id}/events. It includes
// the page, the captured redaction snapshot, and the store's
// EventPageRevision. It does not hash the body. A store that cannot report a
// revision gets no tag: a zero revision would not change when the page does.
// conditional is false in that case, so a missing revision never admits a 304.
func (s *Server) eventsPageETag(ctx context.Context, taskID string, page listPage, snap redact.RedactionSnapshot) (tag string, conditional bool, err error) {
	reviser, ok := s.Store.(store.EventPageReviser)
	if !ok {
		return "", false, nil
	}
	revision, err := reviser.EventPageRevision(ctx, taskID)
	if err != nil {
		return "", false, err
	}
	return eventsPageTag(page, snap, revision), true, nil
}

func eventsPageTag(page listPage, snap redact.RedactionSnapshot, revision store.EventPageRevision) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d:%d:%d:%d:%s:%s:%d:%d",
		page.Limit, page.Offset, snap.Generation, snap.Registry, snap.Source, snap.Process, revision.Count, revision.MaxID)))
	return fmt.Sprintf("\"%x\"", sum)
}
