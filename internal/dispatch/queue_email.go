package dispatch

import (
	"context"
	"errors"
	"log"
	"net/mail"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/mailer"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// The email_send worker sends one queued email through the process's one
// sender (req-outbound-email AC-3.1; component-email-delivery invariant 8;
// DEC-160(2)). Its outcomes:
//
//   - the arguments name another workspace than the queue's: one log line,
//     then complete with no recipient check and no send, mail disabled or not;
//   - mail disabled: one log line, then complete with no send;
//   - the job's workspace, or one whose content the email shows, is archived:
//     one log line, then complete with no send;
//   - the archive state cannot be read: a transient failure;
//   - the recipient check refuses: one log line, then complete with no send;
//   - the recipient check cannot read: a transient failure;
//   - sent: complete;
//   - a permanent send failure: one log line, then complete, so nothing
//     retries. That line is the record of the message that was not sent;
//   - an HTTP 429 that asks for a wait from 1 second to 5 minutes: snooze for
//     that wait, which uses no attempt;
//   - any other failure: return a safe error, so the queue retries with its
//     backoff and discards the job after its last attempt.
//
// No log line and no returned error holds the address, the subject, the
// body, a header, the idempotency key, or text from the provider. A log line
// names the recipient domain, the provider, and the classified summary.

const (
	// emailSnoozeMin and emailSnoozeMax bound the Retry-After wait the worker
	// honors. The worker enforces the bound, not the transport.
	emailSnoozeMin = time.Second
	emailSnoozeMax = 5 * time.Minute
	// emailUnknown stands in for a domain or provider the worker cannot name
	// safely.
	emailUnknown = "unknown"
)

// Fixed failures. The runtime stores the returned error's text in the job
// stream, so none of them carries a value from the job or the provider.
var (
	errEmailJobInvalid       = errors.New("email job: the job data is not valid")
	errEmailSendUnclassified = errors.New("email job: the send failed with an error that has no class")
	errEmailRecipientCheck   = errors.New("email job: the recipient check could not read")
	errEmailWorkspaceState   = errors.New("email job: the state of the workspaces could not be read")
)

type emailSendWorker struct {
	dispatcher *Dispatcher
}

func (w *emailSendWorker) logf(format string, args ...any) {
	if w.dispatcher.emailLogf != nil {
		w.dispatcher.emailLogf(format, args...)
		return
	}
	log.Printf(format, args...)
}

// Work handles one email_send job. The workspace comes from the runtime
// envelope, never from the arguments.
func (w *emailSendWorker) Work(ctx context.Context, job queue.Job) error {
	args, err := queue.DecodeArgs[queue.EmailSendArgs](job)
	if err == nil && !queue.ArgsWorkspaceMatches(job, args.WorkspaceID) {
		w.logf("email not sent: the job data names another workspace, so the email job completes with no send. %s recipient_domain=%s", foreignJobNames(job, args.WorkspaceID), recipientDomain(args.To))
		return nil
	}
	ctx = store.WithWorkspace(ctx, job.WorkspaceID)
	sender := w.dispatcher.MailSender
	if sender == nil {
		w.logf("email not sent: mail delivery is disabled, so the email job completes with no send. workspace=%s", job.WorkspaceID)
		return nil
	}
	if err != nil || args.IdempotencyKey == "" {
		return w.failed(job, emailUnknown, emailUnknown, errEmailJobInvalid)
	}
	domain := recipientDomain(args.To)
	allowed := true
	if args.RecipientUserID != "" && w.dispatcher.CheckEmailRecipient != nil {
		if allowed, err = w.dispatcher.CheckEmailRecipient(ctx, args.RecipientUserID, args.RecipientWorkspaceIDs); err != nil {
			return w.failed(job, domain, emailUnknown, errEmailRecipientCheck)
		}
	}
	// The text is already written, so an email that shows an archived
	// workspace cannot be sent in part. This is the last read before the send,
	// because an archive can commit during the recipient check.
	archived, err := w.archivedWorkspace(ctx, job.WorkspaceID, args.RecipientWorkspaceIDs)
	switch {
	case err != nil:
		return w.failed(job, domain, emailUnknown, errEmailWorkspaceState)
	case archived != "":
		w.logf("email not sent: the workspace that sends it, or one whose content it shows, is archived, so the email job completes with no send, and every other entry of a digest is lost with it. workspace=%s archived_workspace=%s recipient_domain=%s", job.WorkspaceID, archived, domain)
		return nil
	case !allowed:
		w.logf("email not sent: the recipient check refused the email, so the email job completes with no send. workspace=%s recipient_domain=%s", job.WorkspaceID, domain)
		return nil
	}
	_, err = sender.Send(ctx, mailer.Message{
		To: args.To, Subject: args.Subject, Text: args.Text, HTML: args.HTML,
		ReplyTo: args.ReplyTo, Headers: args.Headers, IdempotencyKey: args.IdempotencyKey,
	})
	if err == nil {
		return nil
	}
	var sendErr *mailer.SendError
	if !errors.As(err, &sendErr) || sendErr == nil {
		return w.failed(job, domain, emailUnknown, errEmailSendUnclassified)
	}
	// The classified error alone is kept: a wrapper's text is not
	// classified and can hold a value the worker must not log or store.
	provider := emailProvider(err)
	switch {
	case mailer.IsPermanent(err):
		w.logf("email not sent: the mail provider refused the email permanently, so the email job completes with no retry. workspace=%s recipient_domain=%s provider=%s reason=%q",
			job.WorkspaceID, domain, provider, sendErr.Error())
		return nil
	case mailer.IsTransient(err):
		if delay, ok := emailSnooze(mailer.RetryAfter(err)); ok {
			return queue.Snooze(delay)
		}
		return w.failed(job, domain, provider, sendErr)
	default:
		return w.failed(job, domain, provider, errEmailSendUnclassified)
	}
}

// archivedWorkspace names the first archived workspace among the job's own and
// the ones whose content the email shows, or nothing when all are live. One
// read answers for all of them, because an archive can commit between two.
func (w *emailSendWorker) archivedWorkspace(ctx context.Context, own string, shown []string) (string, error) {
	if w.dispatcher.ArchivedWorkspaceOf == nil {
		return "", nil
	}
	return w.dispatcher.ArchivedWorkspaceOf(ctx, append([]string{own}, shown...)...)
}

// failed returns a counted failure. After the last attempt the queue
// discards the job, so the worker first writes one log line for the email
// that was not sent (component-email-delivery, State and failure).
func (w *emailSendWorker) failed(job queue.Job, domain, provider string, err error) error {
	if job.Attempt >= job.MaxAttempts {
		w.logf("email not sent: the last attempt failed, so the queue stops the email job. workspace=%s recipient_domain=%s provider=%s reason=%q",
			job.WorkspaceID, domain, provider, err.Error())
	}
	return err
}

// emailSnooze returns the Retry-After wait the worker honors: from 1 second
// to 5 minutes inclusive. Any other wait, or none, uses the counted backoff.
func emailSnooze(delay time.Duration, ok bool) (time.Duration, bool) {
	if !ok || delay < emailSnoozeMin || delay > emailSnoozeMax {
		return 0, false
	}
	return delay, true
}

// emailProvider is the provider label of a classified failure. Only the
// known labels pass; any other value is unknown.
func emailProvider(err error) string {
	provider, ok := mailer.ErrorProvider(err)
	if !ok {
		return emailUnknown
	}
	switch provider {
	case mailer.ProviderResend, mailer.ProviderSMTP:
		return provider
	}
	return emailUnknown
}

// recipientDomain is the lower-case domain of a single address, for the log.
// A value that does not parse as one address, or whose domain holds any
// character other than an ASCII letter, a digit, a dot, or a hyphen, is
// unknown, so a log line never carries a local part, a display name, or a
// line break.
func recipientDomain(to string) string {
	address, err := mail.ParseAddress(to)
	if err != nil {
		return emailUnknown
	}
	at := strings.LastIndexByte(address.Address, '@')
	if at < 0 {
		return emailUnknown
	}
	domain := strings.ToLower(address.Address[at+1:])
	if domain == "" || len(domain) > 253 {
		return emailUnknown
	}
	for _, r := range domain {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '.' || r == '-') {
			return emailUnknown
		}
	}
	return domain
}
