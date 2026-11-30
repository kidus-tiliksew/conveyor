package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/redact"
)

// A reply message is a report that a person sent through a crate's reply
// link. It has no environment and the reply link as its source
// (component-feedback-reports v9 invariants 35 to 38; component-reply-links
// v2 invariants 5, 8, 11, and 13; req-production-feedback AC-9.3).

// FeedbackSourceReplyLink is the source kind of a reply message. Its label
// is the ID of the reply link it came through, and its actor is the system
// (component-feedback-reports invariant 35).
const FeedbackSourceReplyLink = "reply_link"

// The types a person chooses for a reply message (component-reply-links
// invariant 8).
const (
	ReplyMessageProblem = "problem"
	ReplyMessageRequest = "request"
)

// Reply message bounds. A reply message's summary holds at most 2,000
// characters, and a watcher's entry keeps its bound of 1,000
// (component-feedback-reports invariant 35). At most 50 messages of one
// crate's links are in the Inbox at once (component-reply-links invariant
// 11).
const (
	ReplyMessageSummaryMax   = 2000
	MaxReplyMessagesInInbox  = 50
	replyMessageLinkIDMaxLen = 64
)

// ErrReplyLinkRevoked refuses a reply message whose link is revoked by the
// time of the write. The write stores nothing (component-reply-links
// invariant 5).
var ErrReplyLinkRevoked = errors.New("reply link revoked")

// ErrReplyMessageLimit refuses a reply message while 50 messages of the
// link's crate are in the Inbox. The write stores nothing
// (component-reply-links invariant 11).
var ErrReplyMessageLimit = errors.New("reply message limit")

// ErrReplyLinkMissing reports a reply message whose reply link the
// workspace does not hold. A read that would serve it fails, so no reply
// message loses its link without notice.
var ErrReplyLinkMissing = errors.New("a reply message names a reply link the workspace does not hold")

// ReplyMessage is one message that passed the checks of the message route:
// the reply link's ID, the type, the text, and the server's time of arrival
// (component-feedback-reports invariant 35).
type ReplyMessage struct {
	LinkID    string
	Type      string
	Text      string
	ArrivedAt time.Time
}

// ReplyMessageStore stores reply messages (component-feedback-reports
// invariant 35; feature-production-feedback-people PE-3). No route calls it
// before the public message route exists.
type ReplyMessageStore interface {
	// RecordReplyMessage stores one reply message in one transaction: it
	// reads the reply link of the context's workspace again, refuses a link
	// that is revoked with ErrReplyLinkRevoked, counts the open reply
	// messages in the Inbox whose link belongs to the link's crate, and
	// refuses the fiftieth and later with ErrReplyMessageLimit. Otherwise it
	// stores the report, its confirmed link to the crate, and one
	// feedback_report.opened event, and returns the stored report. A link
	// the workspace does not hold answers ErrNotFound. Every refusal stores
	// nothing.
	RecordReplyMessage(ctx context.Context, message ReplyMessage) (FeedbackReport, error)
}

// IsReplyMessage reports whether a report is a reply message. A report is a
// reply message by its source, never by its kind: a watcher's report of kind
// message keeps its environment and every rule it has
// (component-feedback-reports invariant 35).
func (r FeedbackReport) IsReplyMessage() bool { return r.Origin.Source == FeedbackSourceReplyLink }

// ReplyLinkID is the ID of the reply link a reply message came through, and
// "" for any other report.
func (r FeedbackReport) ReplyLinkID() string {
	if !r.IsReplyMessage() {
		return ""
	}
	return r.Origin.Label
}

// FeedbackReportReply is what a served reply message names of its link: the
// link's ID, whether it is revoked now, and the crate it belongs to, with
// the crate's name at the read. The link's crate never changes, so a reply
// still names the crate after a person removes the report's link to it
// (component-feedback-reports invariant 36).
type FeedbackReportReply struct {
	LinkID    string
	Revoked   bool
	CrateID   string
	CrateName string
}

// NormalizeReplyMessage checks a reply message before a backend reads
// anything: the link's ID, the type, the arrival, and the text bound of
// 2,000 characters, which applies before redaction. It redacts nothing.
func NormalizeReplyMessage(message ReplyMessage) (ReplyMessage, error) {
	if message.LinkID == "" || len(message.LinkID) > replyMessageLinkIDMaxLen {
		return ReplyMessage{}, fmt.Errorf("a reply message needs its reply link")
	}
	if message.ArrivedAt.IsZero() {
		return ReplyMessage{}, fmt.Errorf("a reply message needs its arrival time")
	}
	message.ArrivedAt = message.ArrivedAt.UTC()
	switch message.Type {
	case ReplyMessageProblem, ReplyMessageRequest:
	default:
		return ReplyMessage{}, feedbackFieldError("type", "must be problem or request")
	}
	if !utf8.ValidString(message.Text) || strings.ContainsRune(message.Text, 0) {
		return ReplyMessage{}, feedbackFieldError("text", "must be UTF-8 text without a NUL character")
	}
	if count := utf8.RuneCountInString(message.Text); count < 1 || count > ReplyMessageSummaryMax {
		return ReplyMessage{}, feedbackFieldError("text", "must be 1 to %d characters", ReplyMessageSummaryMax)
	}
	return message, nil
}

// PreparedReplyMessage is a normalized reply message with its text redacted
// by the current stored secrets, as PrepareFeedbackReports redacts a
// summary.
type PreparedReplyMessage struct {
	ReplyMessage
	Redactions core.RedactionStats
}

// PrepareReplyMessage normalizes a reply message and redacts its text. A
// backend calls it before it takes a lock, so the secret read never waits on
// the write (component-feedback-reports invariant 5; component-reply-links
// invariant 13).
func PrepareReplyMessage(ctx context.Context, source redact.SecretSource, message ReplyMessage) (PreparedReplyMessage, error) {
	message, err := NormalizeReplyMessage(message)
	if err != nil {
		return PreparedReplyMessage{}, err
	}
	redactor, err := redact.WithSecrets(ctx, source, nil)
	if err != nil {
		return PreparedReplyMessage{}, err
	}
	prepared := PreparedReplyMessage{ReplyMessage: message}
	prepared.Text, prepared.Redactions = redactor.Redact(message.Text)
	return prepared, nil
}

// ReplyMessageWrite is what one reply message stores: the report, its one
// confirmed link to the crate, and its one opened event.
type ReplyMessageWrite struct {
	Report FeedbackReport
	Link   FeedbackReportLink
	Event  core.Event
}

// PlanReplyMessage plans the write of a reply message whose link is active
// and whose crate is under the limit (component-feedback-reports invariants
// 35 and 36). taken answers whether a stored report of the workspace holds
// an ID, under the backend's lock. Every backend writes exactly this plan:
//
//   - an open report of kind message with no environment, the redacted text
//     as its summary, the type as message_type, a count of 1, the arrival as
//     first_seen, last_seen, and its creation, its own ID as its key, the
//     Inbox flag set, linking ended at the arrival, and the reply link as
//     its source with the link's ID as its label and the system as its
//     actor;
//   - one link to the link's crate, confirmed by the system at the arrival,
//     with no evidence;
//   - one feedback_report.opened event with the system as its actor and the
//     report's, the crate's, and the reply link's IDs.
func PlanReplyMessage(ctx context.Context, prepared PreparedReplyMessage, link ReplyLinkRecord, taken FeedbackReportIDTaken) (ReplyMessageWrite, error) {
	if !link.Active() {
		return ReplyMessageWrite{}, ErrReplyLinkRevoked
	}
	id, err := allocateFeedbackReportID(feedbackReportIDDraw(ctx), prepared.ArrivedAt, map[string]bool{}, taken)
	if err != nil {
		return ReplyMessageWrite{}, err
	}
	system := SystemActor()
	at := EnvironmentTime(prepared.ArrivedAt)
	ended := at
	report := FeedbackReport{
		ID: id, Kind: FeedbackReportMessage, Key: id, Summary: prepared.Text, SummaryRedactions: prepared.Redactions,
		MessageType: prepared.Type, Count: 1, FirstSeen: at, LastSeen: at, FirstEntrySeen: at,
		State: FeedbackReportOpen, InInbox: true, CreatedAt: at, LinkingEndedAt: &ended,
		Origin: FeedbackReportOrigin{Source: FeedbackSourceReplyLink, Label: link.ID, Actor: system.ID},
	}
	confirmedAt := at
	crateLink := FeedbackReportLink{ID: FeedbackReportLinkID(id, 1), ReportID: id, CrateID: link.CrateID, State: FeedbackReportLinkConfirmed,
		Evidence: []FeedbackReportEvidence{}, CreatedAt: at, CreatedBy: system.ID, ConfirmedBy: system.ID, ConfirmedAt: &confirmedAt}
	event := core.Event{Kind: FeedbackReportOpenedEvent, ActorID: system.ID, ActorRole: system.Role, At: at,
		Payload: core.JSONPayload(map[string]string{"report_id": id, "crate_id": link.CrateID, "reply_link_id": link.ID})}
	return ReplyMessageWrite{Report: report, Link: crateLink, Event: event}, nil
}

// feedbackReportPayload is the start of every report event's payload: the
// report's ID, and the environment's ID only when the report has one. No
// payload holds an empty environment ID (component-feedback-reports
// invariant 20).
func feedbackReportPayload(report FeedbackReport) map[string]any {
	payload := map[string]any{"report_id": report.ID}
	if report.EnvironmentID != "" {
		payload["environment_id"] = report.EnvironmentID
	}
	return payload
}

// feedbackReportPayloadJSON renders feedbackReportPayload with the extra
// members.
func feedbackReportPayloadJSON(report FeedbackReport, extra map[string]any) json.RawMessage {
	payload := feedbackReportPayload(report)
	for key, value := range extra {
		payload[key] = value
	}
	return core.JSONPayload(payload)
}

// FeedbackReportNoEnvironment states the no_environment filter of a query:
// nil when the query does not state it, true to select the reports with no
// environment, and false to select the others.
func FeedbackReportNoEnvironment(value bool) *bool { return &value }

// ErrFeedbackReportFilterConflict refuses a query that selects the reports
// with no environment together with one environment
// (component-feedback-reports invariant 21).
var ErrFeedbackReportFilterConflict = errors.New("no_environment true cannot be combined with environment_id")

// FeedbackReportEnvironmentMatches reports whether a report meets the
// environment_id and no_environment filters of a query. The memory backend
// uses it, and the durable backends' queries state the same rule.
func FeedbackReportEnvironmentMatches(query FeedbackReportQuery, report FeedbackReport) bool {
	if query.EnvironmentID != "" && report.EnvironmentID != query.EnvironmentID {
		return false
	}
	if query.NoEnvironment != nil && *query.NoEnvironment != (report.EnvironmentID == "") {
		return false
	}
	return true
}

// CheckFeedbackReportActAnswer checks that the answer of an act can be
// served: a reply message needs its reply link in the details, and any
// other report its environment. An act whose answer fails it writes nothing.
func CheckFeedbackReportActAnswer(report FeedbackReport, details FeedbackReportDetails) error {
	if report.IsReplyMessage() {
		if _, ok := details.Replies[report.ReplyLinkID()]; !ok {
			return fmt.Errorf("%w: report %s", ErrReplyLinkMissing, report.ID)
		}
		return nil
	}
	if _, ok := details.Environments[report.EnvironmentID]; !ok {
		return fmt.Errorf("%w: report %s", ErrFeedbackReportEnvironmentMissing, report.ID)
	}
	return nil
}
