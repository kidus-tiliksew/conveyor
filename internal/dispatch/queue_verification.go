package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

type verificationPublicationWorker struct{ dispatcher *Dispatcher }

// Legacy performs only translation. Source and stream IDs never resolve a
// workspace; older payloads are bound exclusively to the trusted partition.
func (w *verificationPublicationWorker) Legacy(ctx context.Context, job queue.Job) error {
	var a struct {
		store.VerificationPublication
		WorkspaceID string `json:"workspace_id"`
	}
	if err := core.DecodeVerificationRequest(job.Args, &a); err != nil {
		return store.ErrVerificationInvalid
	}
	if job.WorkspaceID == "" || a.WorkspaceID != "" && a.WorkspaceID != job.WorkspaceID {
		return store.VerificationDeliveryIdentityError()
	}
	// Reject alternate spellings too; legacy publications had no workspace field.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(job.Args, &fields); err != nil {
		return store.ErrVerificationInvalid
	}
	if raw, exists := fields["workspace_id"]; exists {
		var ws string
		if json.Unmarshal(raw, &ws) != nil || ws != job.WorkspaceID {
			return store.VerificationDeliveryIdentityError()
		}
	}
	if a.ID == "" || a.TaskID == "" {
		return store.ErrVerificationInvalid
	}
	b, ok := w.dispatcher.Store.(store.VerificationDeliveryStore)
	if !ok {
		return store.ErrVerificationInvalid
	}
	ctx = store.WithWorkspace(store.WithActor(ctx, store.SystemActor("verification-publication")), job.WorkspaceID)
	return b.TranslateVerificationPublication(ctx, a.VerificationPublication)
}

func (w *verificationPublicationWorker) Work(ctx context.Context, job queue.Job) error {
	var a queue.VerificationPublicationArgs
	err := core.DecodeVerificationRequest(job.Args, &a)
	if err != nil {
		return store.ErrVerificationInvalid
	}
	if !a.ValidWorkspace(job.WorkspaceID) {
		return store.VerificationDeliveryIdentityError()
	}
	b, ok := w.dispatcher.Store.(store.VerificationDeliveryStore)
	if !ok {
		return store.ErrVerificationInvalid
	}
	ctx = store.WithWorkspace(store.WithActor(ctx, store.SystemActor("verification-publication")), job.WorkspaceID)
	read := w.dispatcher.ReadVerificationPR
	if read == nil {
		read = github.ReadVerificationPullRequest
	}
	write := w.dispatcher.WriteVerificationPR
	if write == nil {
		write = github.WriteVerificationPullRequest
	}
	var deliveryErr error
	err = b.RunVerificationDelivery(ctx, a, func(d *core.VerificationDelivery, save func(string, core.VerificationDelivery) error) error {
		if d.State == "published" || d.State == "failed" || d.State == "superseded" {
			return nil
		}
		// The attempt is stored before the first call, so a crash during a call
		// still counts.
		if err := save("attempt", *d); err != nil {
			return err
		}
		observedHead, observedDigest := "", ""
		// appDenied tells missing App access from every other failure to get a
		// credential, which share the auth class.
		appDenied := false
		fail := func(class string) error {
			next := *d
			next.ErrorClass = class
			next.AppPermission = class == "auth" && appDenied
			next.ObservedHead = observedHead
			next.ObservedDigest = observedDigest
			if class == "head_mismatch" {
				next.NextAttemptAt = nil
				return save("fail", next)
			}
			now := store.VerificationDeliveryNow(ctx)
			delay := time.Second * time.Duration(1<<min(d.CycleAttempts-1, 12))
			at := now.Add(delay)
			command := "retry_error"
			if d.CycleAttempts >= verificationDeliveryRoundAttempts {
				// The store keeps this time only when the delivery may still
				// have its automatic round. Otherwise the delivery stops here.
				command = "fail"
				at = now.Add(verificationDeliveryRoundDelay)
			}
			next.NextAttemptAt = &at
			if err := save(command, next); err != nil {
				return err
			}
			if command == "retry_error" && job.Attempt >= job.MaxAttempts {
				// The queue's last try met a delivery with tries left, because
				// a newer summary took over a job that had used some. An error
				// here would discard the job, so the job waits instead.
				deliveryErr = queue.Snooze(delay)
				return nil
			}
			deliveryErr = errors.New("verification publication " + class)
			return nil
		}
		// No lock is held from here on. Each call to GitHub has its own check
		// just before it, and each save compares the row again, so a delivery
		// that a newer summary or a newer attempt replaced stops without a
		// write.
		if err := save("check", *d); err != nil {
			return err
		}
		forgeCtx, authErr := w.dispatcher.workspaceForgeContext(ctx, a.Repository)
		if authErr != nil {
			appDenied = github.ErrorCategory(authErr) == github.ForgePermission
			return fail("auth")
		}
		if err := save("check", *d); err != nil {
			return err
		}
		pr, err := read(forgeCtx, a.Repository, a.PullRequestNumber)
		if err != nil || !github.ValidSnapshotSHA(pr.Head.SHA) {
			return fail("forge")
		}
		next := *d
		next.ObservedHead = pr.Head.SHA
		next.ObservedDigest = github.VerificationBodyDigest(pr.Body, d.WorkspaceID, d.TaskID)
		observedHead, observedDigest = next.ObservedHead, next.ObservedDigest
		if pr.Head.SHA != d.TargetHead {
			return fail("head_mismatch")
		}
		if next.ObservedDigest == d.TargetDigest {
			next.ErrorClass = ""
			next.NextAttemptAt = nil
			return save("publish", next)
		}
		body := github.ComposeVerificationBody(pr.Body, d.WorkspaceID, d.TaskID, d.Summary)
		if err := save("check", *d); err != nil {
			return err
		}
		writeErr := write(forgeCtx, a.Repository, a.PullRequestNumber, body)
		// Even an error may mean GitHub accepted the write. Always reconcile by read.
		if err := save("check", *d); err != nil {
			return err
		}
		observed, readErr := read(forgeCtx, a.Repository, a.PullRequestNumber)
		if readErr != nil || !github.ValidSnapshotSHA(observed.Head.SHA) {
			return fail("forge")
		}
		next = *d
		next.ObservedHead = observed.Head.SHA
		next.ObservedDigest = github.VerificationBodyDigest(observed.Body, d.WorkspaceID, d.TaskID)
		observedHead, observedDigest = next.ObservedHead, next.ObservedDigest
		if next.ObservedHead != d.TargetHead {
			return fail("head_mismatch")
		}
		if next.ObservedDigest != d.TargetDigest {
			if writeErr != nil {
				return fail("forge")
			}
			return fail("readback_mismatch")
		}
		next.ErrorClass = ""
		next.NextAttemptAt = nil
		return save("publish", next)
	})
	if errors.Is(err, context.Canceled) {
		return queue.Snooze(time.Second)
	}
	if errors.Is(err, store.ErrVerificationConflict) {
		// Another writer owns the delivery now. A newer summary asked this
		// running job to run again, so a normal end makes the queue read that
		// summary next.
		return nil
	}
	if err != nil {
		return err
	}
	return deliveryErr
}

const (
	// verificationDeliveryRoundAttempts is how many failed attempts end a round.
	verificationDeliveryRoundAttempts = 5
	// verificationDeliveryRoundDelay is the wait before the automatic round.
	verificationDeliveryRoundDelay = 15 * time.Minute
)

func (w *verificationPublicationWorker) Discarded(ctx context.Context, job queue.Job, reason string) error {
	_ = reason
	var a queue.VerificationPublicationArgs
	if err := core.DecodeVerificationRequest(job.Args, &a); err != nil {
		return nil
	}
	if !a.ValidWorkspace(job.WorkspaceID) {
		return nil
	}
	b, ok := w.dispatcher.Store.(store.VerificationDeliveryStore)
	if !ok {
		return nil
	}
	ctx = store.WithWorkspace(store.WithActor(ctx, store.SystemActor("verification-publication")), job.WorkspaceID)
	err := b.RunVerificationDelivery(ctx, a, func(d *core.VerificationDelivery, save func(string, core.VerificationDelivery) error) error {
		if d.State != "pending" && d.State != "retrying" {
			return nil
		}
		if d.State == "pending" {
			if err := save("attempt", *d); err != nil {
				return err
			}
		}
		next := *d
		next.ErrorClass = "forge"
		next.NextAttemptAt = nil
		return save("fail", next)
	})
	if errors.Is(err, store.ErrVerificationConflict) {
		// Another writer changed the delivery between the read and the save, so
		// the discarded job no longer speaks for it.
		return nil
	}
	return err
}
