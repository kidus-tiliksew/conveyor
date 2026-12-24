package logqueue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/eventlog"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
)

// discardHandlerTimeout caps the protected time of one discard attempt, its
// claim, handler, and discard append together. The context is detached from
// shutdown, as an outcome append is (component-durable-queue, The runtime).
const discardHandlerTimeout = 30 * time.Second

// errDiscardRetryWaiting reports a discard whose next retry is not due yet, so
// both callers keep their retry armed. Each retry appends a claim, so a wake
// must not start one early.
var errDiscardRetryWaiting = errors.New("discard retry is not due yet")

// errDiscardLost reports an event after a discard's trusted version that is not
// a rerun request: the job is no longer this process's to finish.
var errDiscardLost = errors.New("the job moved on")

// discardAppendRounds bounds the appends of one discard event, as
// appendOutcome's rounds bound every other outcome.
const discardAppendRounds = 8

// pendingDiscard is a job whose discard this process must retry. The stream's
// running job is the durable intent. job is the running job this process may
// finish: its Head is the version of the claim it trusts, or a later version
// that followReruns proved to add only rerun requests. handled records that the
// handler already succeeded, so a retry only records the discard, and delay and
// nextAt space the retries.
type pendingDiscard struct {
	job     Job
	reason  string
	handled bool
	delay   time.Duration
	nextAt  time.Time
}

// discardBudget is the protected time of one discard attempt. Half the rescue
// threshold stays beyond it, so another replica cannot take the job over until
// well after the attempt's context has ended, even with some clock skew between
// replicas.
func (rt *Runtime) discardBudget() time.Duration {
	if half := rt.opts.RescueStuckAfter / 2; half > 0 && half < discardHandlerTimeout {
		return half
	}
	return discardHandlerTimeout
}

// rescue reschedules or discards jobs whose claim is older than the
// threshold: their worker is presumed dead. The attempt counts. It also
// retries each discard this process left unfinished. One job's failure does not
// stop the others; the joined error makes both callers retry
// (req-task-lifecycle-and-queue AC-6.2; req-bounded-automatic-recovery AC-4.1).
func (rt *Runtime) rescue(ctx context.Context, ws *workspace) error {
	rt.checkMovedDiscards(ctx, ws)
	now := rt.opts.Now().UTC()
	type candidate struct {
		job     Job
		pending pendingDiscard
	}
	rt.mu.Lock()
	var stuck []candidate
	for stream, pending := range ws.discards {
		if !ws.running[pending.job.Kind+"|"+string(stream)] {
			stuck = append(stuck, candidate{job: pending.job, pending: pending})
		}
	}
	for _, job := range ws.jobs {
		if job.State != StateRunning || ws.running[job.Kind+"|"+string(job.Stream)] {
			continue
		}
		if _, retrying := ws.discards[job.Stream]; retrying {
			continue
		}
		if rt.opts.RescueStuckAfter > 0 && !job.ClaimedAt.IsZero() && now.Sub(job.ClaimedAt) > rt.opts.RescueStuckAfter {
			stuck = append(stuck, candidate{job: *job})
		}
	}
	rt.mu.Unlock()
	var errs []error
	for _, c := range stuck {
		// Each rescue is a claim of its own, and a discard handler before it can
		// take long, so an archive in between must stop the next one.
		if open, err := rt.admit(ctx, ws); err != nil || !open {
			return errors.Join(append(errs, err)...)
		}
		job := c.job
		reason := "rescued: claim exceeded " + rt.opts.RescueStuckAfter.String()
		if c.pending.reason != "" {
			reason = c.pending.reason
		}
		if job.Attempt >= job.MaxAttempts {
			if reg, ok := rt.registration(job.Kind); ok && reg.Discarded != nil {
				if err := rt.rescueWithDiscardHandler(ws, reg, job, reason, c.pending.handled); err != nil {
					errs = append(errs, err)
				}
				continue
			}
		}
		payload := outcomePayload{Attempt: job.Attempt, Error: reason}
		kind := KindRescued
		if job.Attempt >= job.MaxAttempts {
			kind = KindDiscarded
		} else {
			payload.NextAt = now.Add(rt.retryDelay(job.Kind, job.Attempt))
		}
		if err := rt.appendOutcome(ctx, job, kind, payload, now); err != nil {
			if !eventlog.IsVersionConflict(err) {
				// Each protected cause is wrapped before the join, so the
				// joined text keeps other kinds' causes as they are.
				errs = append(errs, rt.rescueAppendError(job, err))
			}
			continue
		}
		rt.opts.Logf("logqueue: rescued %s attempt %d/%d as %s", rt.logJobID(job), job.Attempt, job.MaxAttempts, kind)
	}
	return errors.Join(errs...)
}

// admit asks whether the workspace may do delayed work now.
func (rt *Runtime) admit(ctx context.Context, ws *workspace) (bool, error) {
	if rt.opts.Admit == nil {
		return true, nil
	}
	open, err := rt.opts.Admit(ctx, ws.id)
	if err != nil {
		return false, fmt.Errorf("workspace check: %w", err)
	}
	return open, nil
}

// checkMovedDiscards applies the ownership test to each remembered retry whose
// job moved in this process's tail. A rerun request leaves the retry this
// process's to make, and every other event drops it. A failed or incomplete
// read proves neither, so the retry keeps its trusted version, and its next
// claim, which must match the head exactly, tests it again.
func (rt *Runtime) checkMovedDiscards(ctx context.Context, ws *workspace) {
	type movedDiscard struct {
		job  Job
		head eventlog.Version
	}
	var moved []movedDiscard
	rt.mu.Lock()
	for stream, pending := range ws.discards {
		current, ok := ws.jobs[stream]
		if ok && current.Head > pending.job.Head && !ws.running[pending.job.Kind+"|"+string(stream)] {
			moved = append(moved, movedDiscard{job: pending.job, head: current.Head})
		}
	}
	rt.mu.Unlock()
	for _, m := range moved {
		job, err := rt.followReruns(ctx, m.job, m.head)
		if err != nil && !errors.Is(err, errDiscardLost) {
			continue
		}
		rt.mu.Lock()
		// The other rescue may have made an attempt since; its retry is newer.
		if pending, ok := ws.discards[job.Stream]; ok && pending.job.Head == m.job.Head {
			if err != nil {
				delete(ws.discards, job.Stream)
			} else {
				pending.job = job
				ws.discards[job.Stream] = pending
			}
		}
		rt.mu.Unlock()
	}
}

// rescueWithDiscardHandler runs one discard attempt, unless this process is
// already running one for the job. The poll loop and the alarm both rescue, so
// job can be a snapshot from before the other's attempt ended. Such a snapshot
// does nothing: its claim would conflict with this process's own, and that must
// not read as losing the job to another replica. The rescue whose attempt failed
// keeps the retry armed.
func (rt *Runtime) rescueWithDiscardHandler(ws *workspace, reg queue.Registration, job Job, reason string, handled bool) error {
	key := job.Kind + "|" + string(job.Stream)
	now := rt.opts.Now().UTC()
	rt.mu.Lock()
	var trusted eventlog.Version
	pending, retrying := ws.discards[job.Stream]
	if retrying {
		trusted = pending.job.Head
	} else if current, ok := ws.jobs[job.Stream]; ok {
		trusted = current.Head
	}
	if ws.dropped || ws.running[key] || trusted != job.Head {
		rt.mu.Unlock()
		return nil
	}
	// The other rescue's failed claim leaves the version as it was, so the
	// retry time comes from the retry and not from the caller's snapshot.
	if retrying && now.Before(pending.nextAt) {
		rt.mu.Unlock()
		return errDiscardRetryWaiting
	}
	ws.running[key] = true
	rt.mu.Unlock()
	defer func() {
		rt.mu.Lock()
		delete(ws.running, key)
		rt.mu.Unlock()
	}()
	return rt.finishDiscard(ws, reg, job, reason, handled)
}

// finishDiscard makes one attempt to finalize an exhausted job. Every attempt,
// first or retry, on rescue or after a handler's last attempt, takes the same
// three steps under one budget, so ownership is never assumed from an earlier
// claim (DEC-50; component-durable-queue, The runtime).
//
//  1. An expected-version job.claimed naming the next attempt proves this
//     process's view is the stream's head and renews the claim. A rerun request
//     since that view only moves the expected version. A replica behind any
//     other event, including a newer generation, loses that append and has no
//     effect. The job stays active, so no newer generation can start while the
//     claim holds.
//  2. The Discarded handler runs. Its context ends within the budget, which is
//     at most half the rescue threshold, so its writes stop before another
//     replica may take the job over.
//  3. job.discarded is recorded only after the handler succeeded.
//
// A failure leaves the job running, which is the durable intent, and remembers
// the retry. A restart or another replica finds the job again once its claim
// goes stale. The context is detached from shutdown, so an outcome still lands
// during a drain.
func (rt *Runtime) finishDiscard(ws *workspace, reg queue.Registration, job Job, reason string, handled bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), rt.discardBudget())
	defer cancel()
	job, err := rt.claimDiscard(ctx, ws, job)
	if errors.Is(err, errDiscardLost) {
		rt.abandonDiscard(ws, job)
		return nil
	}
	if err != nil {
		rt.rememberDiscard(ws, job, reason, handled)
		return rt.discardError("claim discard of", job, err)
	}
	if !handled {
		err = reg.Discarded(ctx, queue.Job{
			WorkspaceID: ws.id, ID: job.ID(), Kind: job.Kind, Attempt: min(job.Attempt, job.MaxAttempts), MaxAttempts: job.MaxAttempts, Args: job.Args,
		}, reason)
		if err != nil {
			rt.rememberDiscard(ws, job, reason, false)
			return rt.discardError("discard handler for", job, err)
		}
	}
	now := rt.opts.Now().UTC()
	job, err = rt.appendDiscard(ctx, job, KindDiscarded, outcomePayload{Attempt: job.Attempt, Error: reason}, now)
	if errors.Is(err, errDiscardLost) {
		rt.abandonDiscard(ws, job)
		return nil
	}
	if err != nil {
		rt.rememberDiscard(ws, job, reason, true)
		return rt.discardError("record discard of", job, err)
	}
	rt.mu.Lock()
	delete(ws.discards, job.Stream)
	rt.mu.Unlock()
	rt.opts.Logf("logqueue: discarded %s attempt %d/%d", rt.logJobID(job), job.Attempt, job.MaxAttempts)
	signal(ws.fold)
	signal(ws.alarmReread)
	return nil
}

// claimDiscard appends this process's claim on an exhausted job and applies it
// to the index, as a worker's claim is. ClaimedAt is read once, before the first
// append, so the claim's age never understates the time the budget has used. On
// an error the returned job is the unclaimed one, at its last trusted version.
func (rt *Runtime) claimDiscard(ctx context.Context, ws *workspace, job Job) (Job, error) {
	now := rt.opts.Now().UTC()
	attempt := job.Attempt + 1
	job, err := rt.appendDiscard(ctx, job, KindClaimed, claimedPayload{Attempt: attempt, Worker: rt.opts.WorkerID, ClaimedAt: now}, now)
	if err != nil {
		return job, err
	}
	job.State, job.Attempt, job.ClaimedAt, job.ClaimedBy, job.RerunRequested = StateRunning, attempt, now, rt.opts.WorkerID, false
	rt.mu.Lock()
	// The tail may already show this claim and an event after it.
	if current, ok := ws.jobs[job.Stream]; ok && current.Head < job.Head {
		current.State, current.Attempt, current.ClaimedAt, current.ClaimedBy, current.Head = StateRunning, attempt, now, rt.opts.WorkerID, job.Head
	}
	rt.mu.Unlock()
	return job, nil
}

// appendDiscard appends one event of a discard at exactly job.Head. Only that
// append's success permits the next step. A rerun request that arrived first
// moves the expected version, and any other event is errDiscardLost. The
// returned job holds the new head, or on an error the last trusted one.
func (rt *Runtime) appendDiscard(ctx context.Context, job Job, kind string, payload any, now time.Time) (Job, error) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return job, err
	}
	for range discardAppendRounds {
		var head eventlog.Version
		head, err = rt.log.Append(ctx, job.Workspace, job.Stream, job.Head, []eventlog.NewEvent{{
			Kind: kind, ActorID: rt.opts.WorkerID, ActorRole: "system", Payload: encoded, At: now,
		}})
		if err == nil {
			job.Head = head
			return job, nil
		}
		var conflict *eventlog.VersionConflictError
		if !errors.As(err, &conflict) {
			return job, err
		}
		if conflict.Actual <= job.Head {
			// The head is no later than the trusted version, yet it is not that
			// version, so this stream does not hold the job this process trusts.
			return job, errDiscardLost
		}
		next, moveErr := rt.followReruns(ctx, job, conflict.Actual)
		if errors.Is(moveErr, errDiscardLost) {
			return job, moveErr
		}
		if moveErr != nil {
			err = moveErr // No proof either way, so the trusted version stays.
			continue
		}
		job = next
	}
	return job, err
}

// followReruns is the ownership test of a discard. It reads the events after
// job.Head, the version of a running job this process trusts, and returns the
// job at the last of them when each is a rerun request. Any other event is
// errDiscardLost: a claim by a worker of the same name, or one at the same
// attempt, is still another claim. A read with a gap, or one that ends before
// through, a version the stream is known to have reached, proves nothing.
func (rt *Runtime) followReruns(ctx context.Context, job Job, through eventlog.Version) (Job, error) {
	events, err := rt.log.Read(ctx, job.Workspace, job.Stream, job.Head, 0)
	if err != nil {
		return job, err
	}
	head := job.Head
	for _, event := range events {
		if event.Version != head+1 {
			return job, fmt.Errorf("incomplete read: version %d follows %d", event.Version, head)
		}
		if event.Kind != KindRerunRequested {
			return job, errDiscardLost
		}
		head = event.Version
	}
	if head < through {
		return job, fmt.Errorf("incomplete read: it ends at version %d, before %d", head, through)
	}
	job.Head = head
	return job, nil
}

// rememberDiscard records the retry and spaces it on the bounded backoff.
func (rt *Runtime) rememberDiscard(ws *workspace, job Job, reason string, handled bool) {
	now := rt.opts.Now().UTC()
	rt.mu.Lock()
	defer rt.mu.Unlock()
	delay := nextLoadRetry(ws.discards[job.Stream].delay)
	ws.discards[job.Stream] = pendingDiscard{job: job, reason: reason, handled: handled, delay: delay, nextAt: now.Add(delay)}
}

// abandonDiscard drops a discard this process no longer owns and re-reads the
// stream, so a partial history never stands in for the truth.
func (rt *Runtime) abandonDiscard(ws *workspace, job Job) {
	rt.opts.Logf("logqueue: %s moved on; another owner finishes its discard", rt.logJobID(job))
	rt.mu.Lock()
	delete(ws.discards, job.Stream)
	rt.mu.Unlock()
	rt.refresh(ws, job.Stream)
}

// discardError is "<operation> <job ID>: <cause>" for a discard step. A kind
// that hides its key gets its label and a fixed cause class instead.
func (rt *Runtime) discardError(operation string, job Job, err error) error {
	if rt.hidesKey(job.Stream) {
		return protectedError(operation, rt.logJobID(job), err)
	}
	return fmt.Errorf("%s %s: %w", operation, job.ID(), err)
}

// rescueAppendError is a failed rescue append as the joined rescue error
// carries it: the cause itself, or for a kind that hides its key, its label
// and a fixed cause class.
func (rt *Runtime) rescueAppendError(job Job, err error) error {
	if rt.hidesKey(job.Stream) {
		return protectedError("rescue", rt.logJobID(job), err)
	}
	return err
}
