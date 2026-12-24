package storetest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	"github.com/kidus-tiliksew/conveyor/internal/testimage"
)

// ImplementerEvidenceRows is everything an evidence upload can leave behind,
// each list sorted and with its repeats. Staging holds one entry per manifest
// or chunk row with the hash of its contents, Blobs one per stored file, and
// Links one per link row.
type ImplementerEvidenceRows struct {
	Staging []string
	Blobs   []string
	Links   []string
}

// evidenceClaim is one live implement claim and the calls it makes.
type evidenceClaim struct {
	x     Fixture
	order core.WorkOrder
	ctx   context.Context
}

const evidenceClaimant = "run:evidence-implementer"

func claimEvidenceOrder(t *testing.T, x Fixture, orderID, claimant, session string) evidenceClaim {
	t.Helper()
	claimed, err := ClaimWorkOrder(x.Context, x.Backend, orderID, core.WorkOrderClaim{ClaimantID: claimant, OwnerUserID: "evidence-implementer", SessionID: session,
		ClientToken: session + "-" + core.NewTaskID(), Lease: time.Hour, ExecutionTimeout: 4 * time.Hour})
	requireOK(t, err)
	stored, err := x.Backend.GetWorkOrder(x.Context, orderID)
	requireOK(t, err)
	if stored.AttemptID == "" || stored.AttemptID != claimed.AttemptID {
		t.Fatalf("claim attempt=%q stored=%q", claimed.AttemptID, stored.AttemptID)
	}
	return evidenceClaim{x: x, order: stored, ctx: store.WithClaimBinding(x.Context, store.ClaimBinding{WorkOrderID: orderID, SessionID: session, ClaimantID: claimant})}
}

func newEvidenceClaim(t *testing.T, x Fixture) evidenceClaim {
	t.Helper()
	order := newAggregateOrder(t, x)
	return claimEvidenceOrder(t, x, order.ID, evidenceClaimant, order.ID+"-session")
}

func (c evidenceClaim) request(uploadID string) store.ImplementerEvidenceRequest {
	return store.ImplementerEvidenceRequest{TaskID: c.order.TaskID, JobID: c.order.JobID, WorkOrderID: c.order.ID, AttemptID: c.order.AttemptID, UploadID: uploadID}
}

func (c evidenceClaim) chunk(uploadID string, index int, content []byte) store.ImplementerEvidenceRequest {
	request := c.request(uploadID)
	request.Chunk = &store.ImplementerEvidenceChunk{Index: index, Content: content}
	if index == 0 {
		request.Chunk.ContentType = "image/png"
	}
	return request
}

func (c evidenceClaim) finalize(uploadID string, content []byte) store.ImplementerEvidenceRequest {
	request := c.request(uploadID)
	sum := sha256.Sum256(content)
	request.Finalize = &store.ImplementerEvidenceFinalize{Name: uploadID + ".png", ContentType: "image/png", SizeBytes: int64(len(content)), SHA256: hex.EncodeToString(sum[:])}
	return request
}

func (c evidenceClaim) write(t *testing.T, request store.ImplementerEvidenceRequest) store.ImplementerEvidenceResult {
	t.Helper()
	result, err := c.x.Backend.WriteImplementerEvidence(c.ctx, request)
	requireOK(t, err)
	return result
}

// stage sends content in two chunks.
func (c evidenceClaim) stage(t *testing.T, uploadID string, content []byte) {
	t.Helper()
	half := len(content) / 2
	if got := c.write(t, c.chunk(uploadID, 0, content[:half])); got.NextIndex != 1 || got.ReceivedBytes != int64(half) || got.Artifact != nil {
		t.Fatalf("first chunk result=%+v", got)
	}
	if got := c.write(t, c.chunk(uploadID, 1, content[half:])); got.NextIndex != 2 || got.ReceivedBytes != int64(len(content)) {
		t.Fatalf("second chunk result=%+v", got)
	}
}

// upload stages and finishes content.
func (c evidenceClaim) upload(t *testing.T, uploadID string, content []byte) core.Artifact {
	t.Helper()
	c.stage(t, uploadID, content)
	result := c.write(t, c.finalize(uploadID, content))
	if result.Artifact == nil || result.Artifact.ID != evidenceDigest(content) || result.Artifact.TaskID != c.order.TaskID ||
		result.Artifact.Role != core.ArtifactRoleVerificationEvidence || result.Artifact.SizeBytes != int64(len(content)) {
		t.Fatalf("finalize result=%+v", result.Artifact)
	}
	return *result.Artifact
}

func evidenceDigest(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

func evidenceRows(t *testing.T, x Fixture) ImplementerEvidenceRows {
	t.Helper()
	if x.ImplementerEvidenceRows == nil {
		t.Fatal("conformance fixture must provide ImplementerEvidenceRows")
	}
	rows := x.ImplementerEvidenceRows(t, x.Context)
	for _, list := range []*[]string{&rows.Staging, &rows.Blobs, &rows.Links} {
		slices.Sort(*list)
		*list = append([]string{}, *list...)
	}
	return rows
}

func requireEvidenceRows(t *testing.T, label string, x Fixture, want ImplementerEvidenceRows) {
	t.Helper()
	if got := evidenceRows(t, x); !reflect.DeepEqual(got, want) {
		t.Fatalf("%s changed the store:\nbefore=%+v\nafter=%+v", label, want, got)
	}
}

// requireEvidenceStored proves one file and one evidence link of content.
func requireEvidenceStored(t *testing.T, x Fixture, taskID string, content []byte) {
	t.Helper()
	id := evidenceDigest(content)
	_, stored, err := x.Backend.GetArtifact(x.Context, id)
	requireOK(t, err)
	if !slices.Equal(stored, content) {
		t.Fatalf("artifact %s stored %d bytes that differ from the %d sent", id, len(stored), len(content))
	}
	rows, blobs, links := evidenceRows(t, x), 0, 0
	for _, blob := range rows.Blobs {
		if blob == id {
			blobs++
		}
	}
	for _, link := range rows.Links {
		if link == id+"|"+taskID+"|"+string(core.ArtifactRoleVerificationEvidence) {
			links++
		}
	}
	if blobs != 1 || links != 1 {
		t.Fatalf("artifact %s has %d files and %d evidence links, want one of each: %+v", id, blobs, links, rows)
	}
}

func requireEvidenceCode(t *testing.T, label string, err error, code string) {
	t.Helper()
	var refusal *core.Refusal
	if !errors.As(err, &refusal) || refusal.Code != code || refusal.Unchanged != store.ImplementerEvidenceUnchanged {
		t.Fatalf("%s: err=%v, want refusal %s", label, err, code)
	}
}

// evidencePaths are the four calls that a claim loss must refuse. Each one
// prepares its own claim and returns the call.
var evidencePaths = []struct {
	name    string
	prepare func(t *testing.T, c evidenceClaim, content []byte) store.ImplementerEvidenceRequest
}{
	{"chunk", func(t *testing.T, c evidenceClaim, content []byte) store.ImplementerEvidenceRequest {
		c.write(t, c.chunk("late", 0, content[:10]))
		return c.chunk("late", 1, content[10:])
	}},
	{"repeated chunk", func(t *testing.T, c evidenceClaim, content []byte) store.ImplementerEvidenceRequest {
		c.stage(t, "late", content)
		return c.chunk("late", 1, content[len(content)/2:])
	}},
	{"finalize", func(t *testing.T, c evidenceClaim, content []byte) store.ImplementerEvidenceRequest {
		c.stage(t, "late", content)
		return c.finalize("late", content)
	}},
	{"repeated finalize", func(t *testing.T, c evidenceClaim, content []byte) store.ImplementerEvidenceRequest {
		c.upload(t, "late", content)
		return c.finalize("late", content)
	}},
}

func runImplementerEvidence(t *testing.T, x Fixture) {
	t.Run("LockedExpiry", func(t *testing.T) { runEvidenceLockedExpiry(t, x) })
	t.Run("ChangedAttempt", func(t *testing.T) { runEvidenceChangedAttempt(t, x) })
	t.Run("Replay", func(t *testing.T) { runEvidenceReplay(t, x) })
	t.Run("Rollback", func(t *testing.T) { runEvidenceRollback(t, x) })
	t.Run("Replacement", func(t *testing.T) { runEvidenceReplacement(t, x) })
	t.Run("PixelFinalize", func(t *testing.T) { runEvidencePixelFinalize(t, x) })
	t.Run("Cleanup", func(t *testing.T) { runEvidenceCleanup(t, x) })
}

// runEvidenceLockedExpiry admits each call while the claim is live, lets the
// lease or the execution deadline pass while the call holds the order lock,
// and requires the locked check to refuse it with nothing stored.
func runEvidenceLockedExpiry(t *testing.T, x Fixture) {
	for _, bound := range []struct {
		name, code string
		at         func(core.WorkOrder) time.Time
	}{
		{"lease", store.EvidenceCodeLease, func(o core.WorkOrder) time.Time { return o.LeaseExpiresAt }},
		{"execution deadline", store.EvidenceCodeDeadline, func(o core.WorkOrder) time.Time { return o.ExecutionDeadline }},
	} {
		for _, path := range evidencePaths {
			t.Run(bound.name+"/"+path.name, func(t *testing.T) {
				c := newEvidenceClaim(t, x)
				content := testimage.PNG("locked expiry " + bound.name + path.name)
				request := path.prepare(t, c, content)
				before := evidenceRows(t, x)

				ctx, cancel := context.WithTimeout(c.ctx, 30*time.Second)
				defer cancel()
				var clock atomic.Pointer[time.Time]
				live := time.Now().UTC()
				clock.Store(&live)
				arrived, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
				seam := store.WithImplementerEvidenceSeamForTest(ctx, func() time.Time { return *clock.Load() }, func(step string) error {
					if step != store.ImplementerEvidenceStepLocked {
						return nil
					}
					close(arrived)
					<-release
					return nil
				})
				// Admission reads the claim as live at the controlled time.
				binding, _ := store.ClaimBindingFromContext(c.ctx)
				admitted, err := x.Backend.GetWorkOrder(x.Context, c.order.ID)
				requireOK(t, err)
				requireOK(t, store.ImplementerEvidenceClaimRefusal(c.ctx, binding, c.order.AttemptID, admitted, *clock.Load()))
				go func() {
					_, err := x.Backend.WriteImplementerEvidence(seam, request)
					done <- err
				}()
				select {
				case <-arrived:
				case err := <-done:
					t.Fatalf("the call never reached its locked check: %v", err)
				}
				passed := bound.at(admitted)
				clock.Store(&passed)
				close(release)
				requireEvidenceCode(t, "a call whose "+bound.name+" passed under the lock", <-done, bound.code)
				requireEvidenceRows(t, "the refused call", x, before)

				// The same call inside the claim succeeds, so only the time
				// caused the refusal.
				result := c.write(t, request)
				after := evidenceRows(t, x)
				switch path.name {
				case "chunk":
					if result.NextIndex != 2 || len(after.Staging) != len(before.Staging)+1 {
						t.Fatalf("control chunk result=%+v rows=%+v", result, after)
					}
				case "finalize":
					requireEvidenceStored(t, x, c.order.TaskID, content)
					if len(after.Blobs) != len(before.Blobs)+1 || len(after.Links) != len(before.Links)+1 {
						t.Fatalf("control finalize rows=%+v", after)
					}
				default:
					requireEvidenceRows(t, "a repeated call", x, before)
				}
			})
		}
	}
}

// runEvidenceChangedAttempt refuses a call that an earlier claim attempt
// admitted. The next claimant's own upload works.
func runEvidenceChangedAttempt(t *testing.T, x Fixture) {
	end := func(t *testing.T, c evidenceClaim) {
		t.Helper()
		_, err := ReleaseWorkerClaim(x.Context, x.Backend, c.order.ID, "", core.WorkOrderRelease{SessionID: c.order.SessionID, Reason: "replaced", Cause: core.WorkOrderReleaseCauseOperatorAction, Outcome: core.WorkOrderOutcomeReleased})
		requireOK(t, err)
	}
	reclaim := func(t *testing.T, c evidenceClaim, claimant, session string) evidenceClaim {
		t.Helper()
		end(t, c)
		_, err := RecoverWorkOrder(x.Context, x.Backend, c.order.ID, "recover-"+c.order.ID, time.Hour)
		requireOK(t, err)
		return claimEvidenceOrder(t, x, c.order.ID, claimant, session)
	}
	for _, holder := range []struct {
		name string
		take func(t *testing.T, c evidenceClaim) *evidenceClaim
		// code is the specific refusal; an empty one is the generic answer
		// for an order that another person holds.
		code string
	}{
		{"the same session claims again", func(t *testing.T, c evidenceClaim) *evidenceClaim {
			next := reclaim(t, c, evidenceClaimant, c.order.SessionID)
			return &next
		}, store.EvidenceCodeSession},
		{"another session of the claimant", func(t *testing.T, c evidenceClaim) *evidenceClaim {
			next := reclaim(t, c, evidenceClaimant, c.order.ID+"-second")
			return &next
		}, store.EvidenceCodeSession},
		{"another claimant", func(t *testing.T, c evidenceClaim) *evidenceClaim {
			next := reclaim(t, c, "run:evidence-other", c.order.ID+"-other")
			return &next
		}, ""},
		{"no holder after a release", func(t *testing.T, c evidenceClaim) *evidenceClaim {
			end(t, c)
			return nil
		}, store.EvidenceCodeReleased},
		{"no holder after a submission", func(t *testing.T, c evidenceClaim) *evidenceClaim {
			submitEvidenceOrder(t, c)
			return nil
		}, store.EvidenceCodeSubmitted},
	} {
		for _, path := range evidencePaths {
			t.Run(holder.name+"/"+path.name, func(t *testing.T) {
				c := newEvidenceClaim(t, x)
				content := testimage.PNG("changed attempt " + holder.name + path.name)
				request := path.prepare(t, c, content)
				next := holder.take(t, c)
				before := evidenceRows(t, x)
				_, err := x.Backend.WriteImplementerEvidence(c.ctx, request)
				if holder.code != "" {
					requireEvidenceCode(t, "a call of the ended attempt", err, holder.code)
				} else {
					var refusal *core.Refusal
					if !errors.Is(err, store.ErrWorkOrderClaimUnauthorized) || errors.As(err, &refusal) {
						t.Fatalf("a former claimant's call: err=%v, want the generic refusal", err)
					}
				}
				requireEvidenceRows(t, "a call of the ended attempt", x, before)
				if next == nil {
					return
				}
				own := testimage.PNG("changed attempt own " + holder.name + path.name)
				next.upload(t, "late", own)
				requireEvidenceStored(t, x, c.order.TaskID, own)
			})
		}
	}
	t.Run("no claim binding", func(t *testing.T) {
		c := newEvidenceClaim(t, x)
		content := testimage.PNG("changed attempt unbound")
		before := evidenceRows(t, x)
		if _, err := x.Backend.WriteImplementerEvidence(x.Context, c.chunk("late", 0, content)); !errors.Is(err, store.ErrWorkOrderClaimUnauthorized) {
			t.Fatalf("an unbound call: err=%v", err)
		}
		requireEvidenceRows(t, "an unbound call", x, before)
		c.write(t, c.chunk("late", 0, content))
	})
}

func submitEvidenceOrder(t *testing.T, c evidenceClaim) {
	t.Helper()
	order := c.order
	order.State, order.HeadSHA = core.WorkOrderSubmitted, "evidence-head"
	_, err := taskops.ExecuteWorkOrder(c.x.Context, c.x.Backend, order.TaskID, core.WorkOrderCmdSubmitForReview, func(lease taskops.TaskLease) (core.Job, error) {
		return c.x.Backend.SubmitImplementationCommand(c.x.Context, lease, store.ImplementationSubmission{Order: order, EndedAt: time.Now().UTC().Truncate(time.Microsecond)})
	})
	requireOK(t, err)
}

// runEvidenceReplay answers a repeated finalize with the first answer and
// keeps one file and one link, also when two calls overlap.
func runEvidenceReplay(t *testing.T, x Fixture) {
	same := func(t *testing.T, first, second *core.Artifact) {
		t.Helper()
		a, err := json.Marshal(first)
		requireOK(t, err)
		b, err := json.Marshal(second)
		requireOK(t, err)
		if first == nil || string(a) != string(b) {
			t.Fatalf("replies differ:\nfirst=%s\nsecond=%s", a, b)
		}
	}
	t.Run("after another upload", func(t *testing.T) {
		c := newEvidenceClaim(t, x)
		content, other := testimage.PNG("replay first"), testimage.PNG("replay other")
		first := c.upload(t, "first", content)
		c.upload(t, "second", other)
		before := evidenceRows(t, x)
		again := c.write(t, c.finalize("first", content))
		same(t, &first, again.Artifact)
		requireEvidenceRows(t, "a repeated finalize", x, before)
		requireEvidenceStored(t, x, c.order.TaskID, content)
		requireEvidenceStored(t, x, c.order.TaskID, other)

		changed := c.finalize("first", content)
		changed.Finalize.Name = "renamed.png"
		_, err := x.Backend.WriteImplementerEvidence(c.ctx, changed)
		requireEvidenceCode(t, "a changed finalize", err, store.EvidenceCodeReplay)
		_, err = x.Backend.WriteImplementerEvidence(c.ctx, c.chunk("first", 0, content))
		requireEvidenceCode(t, "a chunk of a finished upload", err, store.EvidenceCodeReplay)
		requireEvidenceRows(t, "the refused calls", x, before)
	})
	t.Run("overlapping calls", func(t *testing.T) {
		c := newEvidenceClaim(t, x)
		content := testimage.PNG("replay overlap")
		c.stage(t, "overlap", content)
		ctx, cancel := context.WithTimeout(c.ctx, 30*time.Second)
		defer cancel()
		type answer struct {
			result store.ImplementerEvidenceResult
			err    error
		}
		linked, release, waiting := make(chan struct{}), make(chan struct{}), make(chan struct{})
		first, second := make(chan answer, 1), make(chan answer, 1)
		secondDone := make(chan struct{})
		go func() {
			result, err := x.Backend.WriteImplementerEvidence(store.WithImplementerEvidenceSeamForTest(ctx, nil, func(step string) error {
				if step == store.ImplementerEvidenceStepLinked {
					close(linked)
					<-release
				}
				return nil
			}), c.finalize("overlap", content))
			first <- answer{result, err}
		}()
		select {
		case <-linked:
		case got := <-first:
			t.Fatalf("the first finalize never reached its link: %+v", got)
		}
		go func() {
			defer close(secondDone)
			result, err := x.Backend.WriteImplementerEvidence(store.WithImplementerEvidenceSeamForTest(ctx, nil, func(step string) error {
				if step == store.ImplementerEvidenceStepWaiting {
					close(waiting)
				}
				return nil
			}), c.finalize("overlap", content))
			second <- answer{result, err}
		}()
		if x.AwaitImplementerEvidenceWait != nil {
			x.AwaitImplementerEvidenceWait(t, ctx, c.order.TaskID, secondDone)
		} else {
			select {
			case <-waiting:
			case <-secondDone:
				t.Fatal("the second finalize did not wait for the first")
			}
		}
		close(release)
		one, two := <-first, <-second
		requireOK(t, one.err)
		requireOK(t, two.err)
		same(t, one.result.Artifact, two.result.Artifact)
		requireEvidenceStored(t, x, c.order.TaskID, content)
	})
	t.Run("the operator uploads the same bytes", func(t *testing.T) {
		c := newEvidenceClaim(t, x)
		content := testimage.PNG("replay operator")
		c.upload(t, "shared", content)
		before := evidenceRows(t, x)
		_, err := x.Backend.CreateArtifact(x.Context, core.Artifact{Workspace: x.Workspace, Name: "operator.png", ContentType: "image/png", TaskID: c.order.TaskID, Role: core.ArtifactRoleVerificationEvidence}, content)
		requireOK(t, err)
		requireEvidenceRows(t, "the operator upload of a linked file", x, before)

		earlier := testimage.PNG("replay operator first")
		stored, err := x.Backend.CreateArtifact(x.Context, core.Artifact{Workspace: x.Workspace, Name: "operator-first.png", ContentType: "image/png", TaskID: c.order.TaskID, Role: core.ArtifactRoleVerificationEvidence}, earlier)
		requireOK(t, err)
		if got := c.upload(t, "after-operator", earlier); got.Name != stored.Name || !got.CreatedAt.Equal(stored.CreatedAt) {
			t.Fatalf("finalize of a stored file=%+v, want the stored metadata %+v", got, stored)
		}
		requireEvidenceStored(t, x, c.order.TaskID, earlier)
	})
}

// runEvidenceRollback fails a finalize after its file and link writes. Nothing
// stays, and the upload can still finish.
func runEvidenceRollback(t *testing.T, x Fixture) {
	injected := errors.New("injected failure after the link")
	for _, shared := range []bool{false, true} {
		for _, failure := range []string{"error", "lease"} {
			t.Run(fmt.Sprintf("%s/stored before=%t", failure, shared), func(t *testing.T) {
				c := newEvidenceClaim(t, x)
				content := testimage.PNG(fmt.Sprintf("rollback %s %t", failure, shared))
				if shared {
					other := newAggregateTask(t, x, core.StageImplement)
					_, err := x.Backend.CreateArtifact(x.Context, core.Artifact{Workspace: x.Workspace, Name: "shared.png", ContentType: "image/png", TaskID: other.ID, Role: core.ArtifactRoleTaskContext}, content)
					requireOK(t, err)
				}
				c.stage(t, "rollback", content)
				before := evidenceRows(t, x)
				reached := false
				clock := time.Now().UTC()
				_, err := x.Backend.WriteImplementerEvidence(store.WithImplementerEvidenceSeamForTest(c.ctx, func() time.Time { return clock }, func(step string) error {
					if step != store.ImplementerEvidenceStepLinked {
						return nil
					}
					reached = true
					if failure == "error" {
						return injected
					}
					clock = c.order.LeaseExpiresAt
					return nil
				}), c.finalize("rollback", content))
				if !reached {
					t.Fatalf("the finalize never wrote its link: %v", err)
				}
				if failure == "error" && !errors.Is(err, injected) {
					t.Fatalf("finalize err=%v, want the injected failure", err)
				}
				if failure == "lease" {
					requireEvidenceCode(t, "a finalize whose lease passed after the link", err, store.EvidenceCodeLease)
				}
				requireEvidenceRows(t, "the failed finalize", x, before)
				if _, _, err = x.Backend.GetArtifact(x.Context, evidenceDigest(content)); shared != (err == nil) {
					t.Fatalf("file after the failed finalize: err=%v, stored before=%t", err, shared)
				}
				c.write(t, c.finalize("rollback", content))
				requireEvidenceStored(t, x, c.order.TaskID, content)
			})
		}
	}
}

// runEvidenceReplacement proves that a bad upload never blocks the claim: the
// first chunk of a new upload discards it, and a finished upload stays.
func runEvidenceReplacement(t *testing.T, x Fixture) {
	c := newEvidenceClaim(t, x)
	kept := testimage.PNG("replacement kept")
	finished := c.upload(t, "finished", kept)
	base := evidenceRows(t, x)

	corrupt := slices.Clone(testimage.PNG("replacement corrupt"))
	corrupt = corrupt[:len(corrupt)-16]
	c.stage(t, "corrupt", corrupt)
	staged := evidenceRows(t, x)
	_, err := x.Backend.WriteImplementerEvidence(c.ctx, c.finalize("corrupt", corrupt))
	requireEvidenceCode(t, "a corrupt file", err, store.EvidenceCodeMedia)
	requireEvidenceRows(t, "the refused finalize", x, staged)

	// A refused first chunk discards nothing.
	refused := c.chunk("refused", 0, []byte("GIF89a"))
	refused.Chunk.ContentType = "image/gif"
	_, err = x.Backend.WriteImplementerEvidence(c.ctx, refused)
	requireEvidenceCode(t, "an unsupported first chunk", err, store.EvidenceCodeType)
	requireEvidenceRows(t, "the refused first chunk", x, staged)

	good := testimage.PNG("replacement good")
	c.write(t, c.chunk("good", 0, good[:20]))
	replaced := evidenceRows(t, x)
	for _, row := range replaced.Staging {
		if strings.Contains(row, "|corrupt|") {
			t.Fatalf("the discarded upload kept a chunk: %+v", replaced)
		}
	}
	if len(replaced.Staging) != len(base.Staging)+1 {
		t.Fatalf("staging after the replacement=%+v, want one manifest and one chunk more than %+v", replaced, base)
	}
	for name, request := range map[string]store.ImplementerEvidenceRequest{
		"first chunk": c.chunk("corrupt", 0, corrupt[:len(corrupt)/2]), "later chunk": c.chunk("corrupt", 2, []byte("x")), "finalize": c.finalize("corrupt", corrupt),
	} {
		_, err = x.Backend.WriteImplementerEvidence(c.ctx, request)
		requireEvidenceCode(t, "the "+name+" of the discarded upload", err, store.EvidenceCodeTarget)
	}
	requireEvidenceRows(t, "calls of the discarded upload", x, replaced)

	c.write(t, c.chunk("good", 1, good[20:]))
	c.write(t, c.finalize("good", good))
	requireEvidenceStored(t, x, c.order.TaskID, good)
	requireEvidenceStored(t, x, c.order.TaskID, kept)
	if _, _, err = x.Backend.GetArtifact(x.Context, evidenceDigest(corrupt)); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the corrupt file: err=%v, want not found", err)
	}
	if again := c.write(t, c.finalize("finished", kept)); again.Artifact == nil || again.Artifact.ID != finished.ID {
		t.Fatalf("the finished upload lost its receipt: %+v", again)
	}
	if after := evidenceRows(t, x); len(after.Blobs) != len(base.Blobs)+1 || len(after.Links) != len(base.Links)+1 {
		t.Fatalf("rows after the good file=%+v, want one file and one link more than %+v", after, base)
	}
}

// runEvidencePixelFinalize: finalize refuses an image over the pixel limit as a
// media fault that states the numbers, and keeps the staging, files and links.
func runEvidencePixelFinalize(t *testing.T, x Fixture) {
	c := newEvidenceClaim(t, x)
	good := testimage.PNG("evidence pixel good")
	c.upload(t, "good", good)
	requireEvidenceStored(t, x, c.order.TaskID, good)

	claim := artifactPixelClaim("evidence")
	c.stage(t, "claim", claim)
	staged := evidenceRows(t, x)
	_, err := x.Backend.WriteImplementerEvidence(c.ctx, c.finalize("claim", claim))
	requireEvidenceCode(t, "an image over the limit", err, store.EvidenceCodeMedia)
	if !strings.Contains(err.Error(), "the image claims 8000 x 8000 pixels, and the limit is 25,600,000 pixels") {
		t.Fatalf("the refusal does not state the numbers: %v", err)
	}
	requireEvidenceRows(t, "the refused finalize", x, staged)
	if _, _, err = x.Backend.GetArtifact(x.Context, evidenceDigest(claim)); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the refused image: err=%v, want not found", err)
	}
}

// runEvidenceCleanup deletes only the staging of ended claims, keeps a renewed
// claim's staging, and never deletes a final file or link.
func runEvidenceCleanup(t *testing.T, x Fixture) {
	cleaner := store.WithActor(x.Context, store.SystemActor(store.ImplementerUploadCleanupActor))
	at := func(when time.Time) context.Context {
		return store.WithImplementerEvidenceSeamForTest(cleaner, func() time.Time { return when }, nil)
	}
	clean := func(t *testing.T, st store.Backend, ctx context.Context, limit, want int) {
		t.Helper()
		handled, err := st.ExpireImplementerUploads(ctx, limit)
		if err != nil || handled != want {
			t.Fatalf("cleanup handled %d err=%v, want %d", handled, err, want)
		}
	}
	// Earlier suites leave ended claims; this run starts without them.
	for {
		handled, err := x.Backend.ExpireImplementerUploads(at(time.Now().UTC().Add(48*time.Hour)), 0)
		requireOK(t, err)
		if handled == 0 {
			break
		}
	}
	if rows := evidenceRows(t, x); len(rows.Staging) != 0 {
		t.Fatalf("staging after the first cleanup=%+v", rows)
	}
	// prepare leaves one finished file and one unfinished upload.
	prepare := func(t *testing.T, name string) (evidenceClaim, []byte) {
		t.Helper()
		c := newEvidenceClaim(t, x)
		final := testimage.PNG("cleanup final " + name)
		c.upload(t, "final", final)
		c.stage(t, "unfinished", testimage.PNG("cleanup unfinished "+name))
		if rows := evidenceRows(t, x); len(rows.Staging) != 3 {
			t.Fatalf("staging=%+v, want a manifest and two chunks", rows)
		}
		return c, final
	}
	gone := func(t *testing.T, c evidenceClaim, final []byte, before ImplementerEvidenceRows) {
		t.Helper()
		requireEvidenceRows(t, "the cleanup of files and links", x, ImplementerEvidenceRows{Staging: []string{}, Blobs: before.Blobs, Links: before.Links})
		requireEvidenceStored(t, x, c.order.TaskID, final)
	}
	t.Run("only its system actor runs it", func(t *testing.T) {
		if _, err := x.Backend.ExpireImplementerUploads(x.Context, 0); !errors.Is(err, store.ErrRefusal) {
			t.Fatalf("another actor: err=%v", err)
		}
	})
	t.Run("release", func(t *testing.T) {
		c, final := prepare(t, "release")
		before := evidenceRows(t, x)
		clean(t, x.Backend, cleaner, 0, 0)
		requireEvidenceRows(t, "the cleanup of a live claim", x, before)
		_, err := ReleaseWorkerClaim(x.Context, x.Backend, c.order.ID, "", core.WorkOrderRelease{SessionID: c.order.SessionID, Reason: "stopped", Cause: core.WorkOrderReleaseCauseOperatorAction, Outcome: core.WorkOrderOutcomeReleased})
		requireOK(t, err)
		clean(t, x.Backend, cleaner, 0, 1)
		gone(t, c, final, before)
	})
	t.Run("submission", func(t *testing.T) {
		c, final := prepare(t, "submission")
		before := evidenceRows(t, x)
		submitEvidenceOrder(t, c)
		clean(t, x.Backend, cleaner, 0, 1)
		gone(t, c, final, before)
	})
	t.Run("renewal and expiry", func(t *testing.T) {
		c, final := prepare(t, "expiry")
		before := evidenceRows(t, x)
		renewed, err := RenewWorkerClaim(x.Context, x.Backend, c.order.ID, "", c.order.SessionID, 2*time.Hour)
		requireOK(t, err)
		if !renewed.LeaseExpiresAt.After(c.order.LeaseExpiresAt) {
			t.Fatalf("renewal kept the lease %s", renewed.LeaseExpiresAt)
		}
		// The first expiry passes while the renewed claim is live, so the
		// staging stays and its expiry moves.
		clean(t, x.Backend, at(c.order.LeaseExpiresAt), 0, 1)
		requireEvidenceRows(t, "the cleanup of a renewed claim", x, before)
		clean(t, x.Backend, at(c.order.LeaseExpiresAt), 0, 0)
		stored, err := x.Backend.GetWorkOrder(x.Context, c.order.ID)
		requireOK(t, err)
		clean(t, x.Backend, at(stored.LeaseExpiresAt), 0, 1)
		gone(t, c, final, before)
	})
	t.Run("overdue after a restart, page by page", func(t *testing.T) {
		var last time.Time
		for i := range 3 {
			c := newEvidenceClaim(t, x)
			c.stage(t, "unfinished", testimage.PNG(fmt.Sprintf("cleanup page %d", i)))
			_, err := ReleaseWorkerClaim(x.Context, x.Backend, c.order.ID, "", core.WorkOrderRelease{SessionID: c.order.SessionID, Reason: "stopped", Cause: core.WorkOrderReleaseCauseOperatorAction, Outcome: core.WorkOrderOutcomeReleased})
			requireOK(t, err)
			last = c.order.LeaseExpiresAt
		}
		// An ended claim records no lease, so the staging expiry alone brings
		// the clock back.
		next, ok, err := x.Backend.NextDeadline(x.Context, last.Add(-time.Millisecond))
		if err != nil || !ok || next.After(last) {
			t.Fatalf("next deadline=%s ok=%t err=%v, want the staging expiry %s", next, ok, err, last)
		}
		restarted := x.Backend
		if x.ReopenVerification != nil {
			restarted = x.ReopenVerification(t)
		}
		overdue := at(last.Add(time.Hour))
		clean(t, restarted, overdue, 2, 2)
		clean(t, restarted, overdue, 2, 1)
		clean(t, restarted, overdue, 2, 0)
		if rows := evidenceRows(t, x); len(rows.Staging) != 0 {
			t.Fatalf("staging after three pages=%+v", rows)
		}
	})
	t.Run("staging adds no event", func(t *testing.T) {
		c := newEvidenceClaim(t, x)
		events, err := x.Backend.ListEvents(x.Context, c.order.TaskID)
		requireOK(t, err)
		c.stage(t, "quiet", testimage.PNG("cleanup quiet"))
		after, err := x.Backend.ListEvents(x.Context, c.order.TaskID)
		requireOK(t, err)
		if len(events) == 0 || len(after) != len(events) {
			t.Fatalf("events %d→%d", len(events), len(after))
		}
	})
}
