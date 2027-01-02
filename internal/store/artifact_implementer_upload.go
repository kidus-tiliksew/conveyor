package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/changes"
	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// Optional review evidence that an implementer uploads under its live claim
// (DEC-268; component-artifacts). One upload arrives as ordered chunks and one
// finalize. Each backend locks the task operation and the order row, and then
// runs ApplyImplementerEvidence, so the claim rule and the upload rule are the
// same on every backend. Unfinished chunks and receipts live in private
// staging for one claim attempt. They never enter artifacts, lineage, or
// events. The final file is an ordinary verification_evidence artifact.

const (
	// MaxImplementerEvidenceChunkBytes bounds one decoded chunk. Its base64
	// text and framing fit the MCP request body bound.
	MaxImplementerEvidenceChunkBytes = 3 << 20
	// MaxImplementerEvidenceChunks bounds the chunks of one upload.
	MaxImplementerEvidenceChunks = 32
	// ImplementerUploadExpiryLimit bounds the claim attempts one cleanup run
	// handles, and ImplementerUploadExpiryBudget bounds its time.
	ImplementerUploadExpiryLimit  = 100
	ImplementerUploadExpiryBudget = 5 * time.Second
	// ImplementerUploadCleanupActor is the system actor that runs the cleanup.
	ImplementerUploadCleanupActor = "implementer-upload-cleanup"
	// ImplementerEvidenceUnchanged is what each refusal states did not change.
	ImplementerEvidenceUnchanged = "This request changed nothing."
)

// Stable codes of the implementer evidence refusals.
const (
	EvidenceCodeReview    = "evidence_review"
	EvidenceCodeVerify    = "evidence_verify"
	EvidenceCodePlan      = "evidence_plan"
	EvidenceCodeRisk      = "evidence_risk"
	EvidenceCodeSubmitted = "evidence_submitted"
	EvidenceCodeLease     = "evidence_lease"
	EvidenceCodeDeadline  = "evidence_deadline"
	EvidenceCodeReleased  = "evidence_released"
	EvidenceCodeSession   = "evidence_session"
	EvidenceCodeType      = "evidence_type"
	EvidenceCodeLimit     = "evidence_limit"
	EvidenceCodeTotal     = "evidence_total"
	EvidenceCodeSize      = "evidence_size"
	EvidenceCodeHash      = "evidence_hash"
	EvidenceCodeMissing   = "evidence_missing"
	EvidenceCodeOrder     = "evidence_order"
	EvidenceCodeConflict  = "evidence_conflict"
	EvidenceCodeOverrun   = "evidence_overrun"
	EvidenceCodeTarget    = "evidence_target"
	EvidenceCodeBase64    = "evidence_base64"
	EvidenceCodeChunk     = "evidence_chunk"
	EvidenceCodeCount     = "evidence_count"
	EvidenceCodeMedia     = "evidence_media"
	EvidenceCodeReplay    = "evidence_replay"
	EvidenceCodeInput     = "evidence_input"
)

// implementerEvidenceRefusals holds the message of each code and, for a
// request the caller can correct, the correction. A claim loss has no
// correction: the caller stops and reads the task status.
var implementerEvidenceRefusals = map[string]struct{ message, correction string }{
	EvidenceCodeReview:    {"Review claims cannot upload this evidence.", ""},
	EvidenceCodeVerify:    {"Verification claims cannot upload this evidence.", ""},
	EvidenceCodePlan:      {"Plan claims cannot upload this evidence.", ""},
	EvidenceCodeRisk:      {"Risk claims cannot upload this evidence.", ""},
	EvidenceCodeSubmitted: {"The implementer already submitted this order.", ""},
	EvidenceCodeLease:     {"The claim lease expired.", ""},
	EvidenceCodeDeadline:  {"The execution deadline passed.", ""},
	EvidenceCodeReleased:  {"The implementer released this claim.", ""},
	EvidenceCodeSession:   {"This session does not hold the claim.", ""},
	EvidenceCodeType:      {"This file type is not supported.", "Send a PNG, JPEG, or WebP image, or an MP4 or WebM recording."},
	EvidenceCodeLimit:     {"The declared size exceeds the media limit.", "Send an image of at most 10 MiB or a recording of at most 25 MiB."},
	EvidenceCodeTotal:     {"The chunks exceed the media limit.", "Start a new upload with a smaller file."},
	EvidenceCodeSize:      {"The final size differs from the upload.", "Finalize with the size of the bytes that you sent."},
	EvidenceCodeHash:      {"The file hash differs from the upload.", "Finalize with the SHA-256 of the bytes that you sent, or start a new upload."},
	EvidenceCodeMissing:   {"The upload lacks a chunk.", "Send the missing chunks in order, starting at index 0 for a new upload."},
	EvidenceCodeOrder:     {"Send the next chunk in order.", "Send the chunk at the next_index of the last reply."},
	EvidenceCodeConflict:  {"This chunk already has different bytes.", "Send the next chunk, or start a new upload with a new upload_id."},
	EvidenceCodeOverrun:   {"The chunk exceeds the declared file size.", "Start a new upload with the correct size_bytes."},
	EvidenceCodeTarget:    {"The upload ID does not match.", "Use the upload_id of the current upload, or start a new upload at index 0."},
	EvidenceCodeBase64:    {"The chunk is not valid base64.", "Encode the chunk as standard base64 with padding and no line breaks."},
	EvidenceCodeChunk:     {"The chunk exceeds 3 MiB.", "Split the file into chunks of at most 3 MiB."},
	EvidenceCodeCount:     {"The upload exceeds 32 chunks.", "Start a new upload with larger chunks."},
	EvidenceCodeMedia:     {"The bytes do not match the file type.", "Start a new upload with a complete file of the declared type."},
	EvidenceCodeReplay:    {"This upload already finished with different details.", "Repeat the same finalize request, or start a new upload with a new upload_id."},
	EvidenceCodeInput:     {"Send one chunk or one final request.", "Send index and content, or send finalize, with only the declared fields."},
}

// ImplementerEvidenceInputRefusal refuses a request that the caller can
// correct. cause stays in the error chain and never reaches the caller. The
// one exception is an image over a size limit: that error holds numbers only,
// and without them the caller cannot tell what to change.
func ImplementerEvidenceInputRefusal(code string, cause error) error {
	text := implementerEvidenceRefusals[code]
	var limit *core.ArtifactImageLimitError
	if errors.As(cause, &limit) {
		text.message = "Conveyor cannot open this image: " + limit.Error() + "."
	}
	if cause == nil {
		cause = ErrRefusal
	}
	return core.RefuseInput(cause, code, text.message, ImplementerEvidenceUnchanged, text.correction)
}

// implementerEvidenceClaimLoss refuses a caller whose claim cannot upload.
func implementerEvidenceClaimLoss(code, taskID string, cause error) error {
	return core.NewRefusal(cause, code, implementerEvidenceRefusals[code].message, ImplementerEvidenceUnchanged,
		readStep(taskID, "Stop, and read the task status."))
}

// ImplementerEvidenceChunk is one decoded chunk. ContentType and the optional
// SizeBytes, zero when undeclared, belong to the chunk at index 0 only.
type ImplementerEvidenceChunk struct {
	Index       int
	Content     []byte
	ContentType string
	SizeBytes   int64
}

// ImplementerEvidenceFinalize names the complete file. Name is the sanitized
// base name and ContentType the normalized type.
type ImplementerEvidenceFinalize struct {
	Name        string `json:"name"`
	ContentType string `json:"content_type"`
	SizeBytes   int64  `json:"size_bytes"`
	SHA256      string `json:"sha256"`
}

// ImplementerEvidenceRequest is one admitted upload call. Exactly one of Chunk
// and Finalize is set. TaskID, JobID, and AttemptID come from the order that
// admission read, never from the caller.
type ImplementerEvidenceRequest struct {
	TaskID, JobID, WorkOrderID, AttemptID string
	UploadID                              string
	Chunk                                 *ImplementerEvidenceChunk
	Finalize                              *ImplementerEvidenceFinalize
}

// ImplementerEvidenceResult is the position after a chunk, or the stored
// artifact after a finalize.
type ImplementerEvidenceResult struct {
	NextIndex     int
	ReceivedBytes int64
	Artifact      *core.Artifact
}

// ImplementerEvidenceStore owns the claim-bound evidence upload.
type ImplementerEvidenceStore interface {
	// WriteImplementerEvidence applies one chunk or one finalize. It judges
	// the claim binding of ctx, the claim attempt, the lease, and the
	// execution deadline on the order row it locked, at the start and again
	// before it commits or answers a repeated call.
	WriteImplementerEvidence(context.Context, ImplementerEvidenceRequest) (ImplementerEvidenceResult, error)
	// ExpireImplementerUploads deletes the staging of at most limit claim
	// attempts that ended, and moves the expiry of a renewed one. It returns
	// the attempts it handled. Final files and links stay.
	ExpireImplementerUploads(ctx context.Context, limit int) (int, error)
}

// implementerEvidenceSeam is a test-only clock and step callback.
type implementerEvidenceSeam struct {
	now  func() time.Time
	step func(string) error
}

type implementerEvidenceSeamKey struct{}

// The steps a test seam sees inside the locked write.
const (
	// ImplementerEvidenceStepLocked follows the task and order locks and
	// comes before the first claim check.
	ImplementerEvidenceStepLocked = "locked"
	// ImplementerEvidenceStepLinked follows the file and link writes of a
	// finalize.
	ImplementerEvidenceStepLinked = "linked"
	// ImplementerEvidenceStepWaiting comes when the in-memory backend finds
	// its lock held and is about to wait. A database reports its own waits.
	ImplementerEvidenceStepWaiting = "waiting"
)

// WithImplementerEvidenceSeamForTest makes the uploads and cleanups run with
// the returned context read now as their clock and call step inside the locked
// write. Either may be nil. Production callers never set it.
func WithImplementerEvidenceSeamForTest(ctx context.Context, now func() time.Time, step func(string) error) context.Context {
	return context.WithValue(ctx, implementerEvidenceSeamKey{}, implementerEvidenceSeam{now: now, step: step})
}

// ImplementerEvidenceNow is the current time of an upload or a cleanup.
func ImplementerEvidenceNow(ctx context.Context) time.Time {
	if seam, _ := ctx.Value(implementerEvidenceSeamKey{}).(implementerEvidenceSeam); seam.now != nil {
		return seam.now().UTC()
	}
	return time.Now().UTC()
}

func implementerEvidenceStep(ctx context.Context, step string) error {
	if seam, _ := ctx.Value(implementerEvidenceSeamKey{}).(implementerEvidenceSeam); seam.step != nil {
		return seam.step(step)
	}
	return nil
}

// ImplementerEvidenceClaimRefusal judges a caller against one read of the
// order: the bound session, claimant, and Companion attribution, then the
// claim attempt, the stage, the state, and both deadlines, each strictly after
// now. Admission passes the order's own attempt. It names a specific cause
// only for an order that no other claimant holds, so it never tells one
// person the state of another person's claim (DEC-255;
// component-mcp-protocol).
func ImplementerEvidenceClaimRefusal(ctx context.Context, binding ClaimBinding, attemptID string, order core.WorkOrder, now time.Time) error {
	if binding.SessionID == "" || order.ID != binding.WorkOrderID {
		return ErrWorkOrderClaimUnauthorized
	}
	if order.WorkerID != "" || order.ClaimantID != "" && order.ClaimantID != binding.ClaimantID {
		return ErrWorkOrderClaimUnauthorized
	}
	if order.SessionID == "" {
		return implementerEvidenceEndedClaim(order, ErrWorkOrderClaimLost)
	}
	if order.SessionID != binding.SessionID {
		return implementerEvidenceClaimLoss(EvidenceCodeSession, order.TaskID, ErrWorkOrderClaimUnauthorized)
	}
	if err := ClaimBindingRefusal(ctx, binding, order); err != nil {
		return err
	}
	if order.AttemptID != attemptID {
		return implementerEvidenceClaimLoss(EvidenceCodeSession, order.TaskID, ErrWorkOrderClaimUnauthorized)
	}
	if code := implementerEvidenceStageCode(order.Stage); code != "" {
		return implementerEvidenceClaimLoss(code, order.TaskID, ErrWorkOrderClaimUnauthorized)
	}
	if order.State != core.WorkOrderClaimed {
		return implementerEvidenceEndedClaim(order, ErrWorkOrderClaimLost)
	}
	// A claim without a recorded deadline is not a live claim here.
	if !order.ExecutionDeadline.After(now) {
		return implementerEvidenceClaimLoss(EvidenceCodeDeadline, order.TaskID, ErrWorkOrderClaimLost)
	}
	if !order.LeaseExpiresAt.After(now) {
		return implementerEvidenceClaimLoss(EvidenceCodeLease, order.TaskID, ErrWorkOrderClaimLost)
	}
	return nil
}

// implementerEvidenceStageCode is the refusal code of a stage that cannot
// upload this evidence, or "" for the implement stage.
func implementerEvidenceStageCode(stage core.Stage) string {
	switch stage {
	case core.StageImplement:
		return ""
	case core.StageReview:
		return EvidenceCodeReview
	case core.StageVerify:
		return EvidenceCodeVerify
	case core.StageRisk:
		return EvidenceCodeRisk
	}
	return EvidenceCodePlan
}

// implementerEvidenceEndedClaim names the visible outcome of an order that no
// claim holds any more. An order that ended another way answers that this
// session does not hold the claim.
func implementerEvidenceEndedClaim(order core.WorkOrder, cause error) error {
	code := implementerEvidenceStageCode(order.Stage)
	switch {
	case code != "":
	case order.State == core.WorkOrderSubmitted || order.State == core.WorkOrderCompleted:
		code = EvidenceCodeSubmitted
	case order.State == core.WorkOrderTimedOut:
		code = EvidenceCodeDeadline
	case order.State == core.WorkOrderQueued && order.LastAttemptOutcome == core.WorkOrderOutcomeExpired:
		code = EvidenceCodeLease
	case order.State == core.WorkOrderQueued && order.LastAttemptOutcome == core.WorkOrderOutcomeReleased:
		code = EvidenceCodeReleased
	default:
		code = EvidenceCodeSession
	}
	return implementerEvidenceClaimLoss(code, order.TaskID, cause)
}

// ImplementerEvidenceType normalizes a declared type and size with the policy
// of the operator upload. A size of zero checks only the type.
func ImplementerEvidenceType(contentType string, sizeBytes int64) (string, error) {
	normalized, err := core.NormalizeVerificationEvidenceContentType(contentType, 1)
	if err != nil {
		return "", ImplementerEvidenceInputRefusal(EvidenceCodeType, err)
	}
	if sizeBytes != 0 {
		if _, err = core.NormalizeVerificationEvidenceContentType(contentType, sizeBytes); err != nil {
			return "", ImplementerEvidenceInputRefusal(EvidenceCodeLimit, err)
		}
	}
	return normalized, nil
}

// ImplementerUploadChunk records one stored chunk of the active upload.
type ImplementerUploadChunk struct {
	SHA256    string `json:"sha256"`
	SizeBytes int64  `json:"size_bytes"`
}

// ImplementerUpload is the header of one unfinished upload.
type ImplementerUpload struct {
	UploadID      string                   `json:"upload_id"`
	ContentType   string                   `json:"content_type"`
	SizeBytes     int64                    `json:"size_bytes,omitempty"`
	ReceivedBytes int64                    `json:"received_bytes"`
	Chunks        []ImplementerUploadChunk `json:"chunks"`
}

// ImplementerUploadReceipt answers a repeated finalize.
type ImplementerUploadReceipt struct {
	Finalize ImplementerEvidenceFinalize `json:"finalize"`
	Artifact core.Artifact               `json:"artifact"`
}

// ImplementerUploadManifest is the staging state of one claim attempt: at most
// one unfinished upload, the receipts of the finished ones, and the IDs a
// later upload replaced. An upload ID is never used again in its attempt, so a
// chunk row of an earlier upload can never join a later one.
type ImplementerUploadManifest struct {
	Revision  int64                               `json:"revision"`
	Active    *ImplementerUpload                  `json:"active,omitempty"`
	Receipts  map[string]ImplementerUploadReceipt `json:"receipts,omitempty"`
	Discarded []string                            `json:"discarded,omitempty"`
}

// ImplementerUploadRows is one backend's staging and artifact access for one
// claim attempt, inside the transaction that holds the order lock.
type ImplementerUploadRows interface {
	// LoadManifest returns the attempt's current manifest, or a zero one.
	LoadManifest() (ImplementerUploadManifest, error)
	// StoreManifest replaces the manifest and sets the staging expiry.
	StoreManifest(manifest ImplementerUploadManifest, expiresAt time.Time) error
	StoreChunk(uploadID string, index int, content []byte) error
	// LoadContent returns the joined bytes of every chunk upload names.
	LoadContent(upload ImplementerUpload) ([]byte, error)
	DropChunks(uploadID string) error
	StoreArtifact(artifact core.Artifact, content []byte) (core.Artifact, error)
	// ConfirmArtifact returns once a finished upload's link is readable.
	ConfirmArtifact(artifact core.Artifact) error
}

// ApplyImplementerEvidence runs one upload call over the order that the
// backend read under its lock. Any error must roll back every write of rows.
func ApplyImplementerEvidence(ctx context.Context, request ImplementerEvidenceRequest, order core.WorkOrder, rows ImplementerUploadRows) (ImplementerEvidenceResult, error) {
	if err := implementerEvidenceStep(ctx, ImplementerEvidenceStepLocked); err != nil {
		return ImplementerEvidenceResult{}, err
	}
	guard := func() error {
		binding, bound := ClaimBindingFromContext(ctx)
		if !bound {
			return ErrWorkOrderClaimUnauthorized
		}
		if err := ImplementerEvidenceClaimRefusal(ctx, binding, request.AttemptID, order, ImplementerEvidenceNow(ctx)); err != nil {
			return err
		}
		return ClaimBindingTargetRefusal(ctx, binding, order, request.TaskID, request.JobID)
	}
	if err := guard(); err != nil {
		return ImplementerEvidenceResult{}, err
	}
	if !implementerUploadID(request.UploadID) || (request.Chunk == nil) == (request.Finalize == nil) {
		return ImplementerEvidenceResult{}, ImplementerEvidenceInputRefusal(EvidenceCodeInput, nil)
	}
	manifest, err := rows.LoadManifest()
	if err != nil {
		return ImplementerEvidenceResult{}, err
	}
	write := implementerEvidenceWrite{ctx: ctx, request: request, order: order, rows: rows, manifest: manifest}
	var result ImplementerEvidenceResult
	if request.Chunk != nil {
		result, err = write.chunk(*request.Chunk)
	} else {
		result, err = write.finalize(*request.Finalize)
	}
	if err != nil {
		return ImplementerEvidenceResult{}, err
	}
	// Lock waits, media checks, and writes take time, so the claim is judged
	// again before the change commits or a repeated call is answered.
	if err = guard(); err != nil {
		return ImplementerEvidenceResult{}, err
	}
	return result, nil
}

type implementerEvidenceWrite struct {
	ctx      context.Context
	request  ImplementerEvidenceRequest
	order    core.WorkOrder
	rows     ImplementerUploadRows
	manifest ImplementerUploadManifest
}

// absentUpload refuses an upload ID that no unfinished upload has.
func (w *implementerEvidenceWrite) absentUpload() error {
	if w.manifest.Active == nil && len(w.manifest.Receipts) == 0 && len(w.manifest.Discarded) == 0 {
		return ImplementerEvidenceInputRefusal(EvidenceCodeMissing, nil)
	}
	return ImplementerEvidenceInputRefusal(EvidenceCodeTarget, nil)
}

func (w *implementerEvidenceWrite) store() error {
	w.manifest.Revision++
	return w.rows.StoreManifest(w.manifest, implementerUploadExpiry(w.order))
}

func (w *implementerEvidenceWrite) chunk(chunk ImplementerEvidenceChunk) (ImplementerEvidenceResult, error) {
	refuse := func(code string) (ImplementerEvidenceResult, error) {
		return ImplementerEvidenceResult{}, ImplementerEvidenceInputRefusal(code, nil)
	}
	if len(chunk.Content) == 0 || chunk.Index < 0 || chunk.SizeBytes < 0 {
		return refuse(EvidenceCodeInput)
	}
	if len(chunk.Content) > MaxImplementerEvidenceChunkBytes {
		return refuse(EvidenceCodeChunk)
	}
	id := w.request.UploadID
	if _, finished := w.manifest.Receipts[id]; finished {
		return refuse(EvidenceCodeReplay)
	}
	if slices.Contains(w.manifest.Discarded, id) {
		return refuse(EvidenceCodeTarget)
	}
	var upload ImplementerUpload
	replaced := ""
	if w.manifest.Active != nil && w.manifest.Active.UploadID == id {
		upload = *w.manifest.Active
		upload.Chunks = slices.Clone(upload.Chunks)
	} else {
		if chunk.Index != 0 {
			return ImplementerEvidenceResult{}, w.absentUpload()
		}
		upload = ImplementerUpload{UploadID: id}
		// The first chunk of a new upload replaces an unfinished one, so a
		// bad file never blocks the claim.
		if w.manifest.Active != nil {
			replaced = w.manifest.Active.UploadID
		}
	}
	if chunk.Index == 0 {
		contentType, err := ImplementerEvidenceType(chunk.ContentType, chunk.SizeBytes)
		if err != nil {
			return ImplementerEvidenceResult{}, err
		}
		if len(upload.Chunks) == 0 {
			upload.ContentType, upload.SizeBytes = contentType, chunk.SizeBytes
		} else if upload.ContentType != contentType || upload.SizeBytes != chunk.SizeBytes {
			return refuse(EvidenceCodeConflict)
		}
	}
	digest, size := implementerEvidenceDigest(chunk.Content), int64(len(chunk.Content))
	next := len(upload.Chunks)
	if chunk.Index < next {
		if stored := upload.Chunks[chunk.Index]; stored.SHA256 != digest || stored.SizeBytes != size {
			return refuse(EvidenceCodeConflict)
		}
		return ImplementerEvidenceResult{NextIndex: next, ReceivedBytes: upload.ReceivedBytes}, nil
	}
	if chunk.Index != next {
		return refuse(EvidenceCodeOrder)
	}
	if next >= MaxImplementerEvidenceChunks {
		return refuse(EvidenceCodeCount)
	}
	total := upload.ReceivedBytes + size
	if _, err := core.NormalizeVerificationEvidenceContentType(upload.ContentType, total); err != nil {
		return ImplementerEvidenceResult{}, ImplementerEvidenceInputRefusal(EvidenceCodeTotal, err)
	}
	if upload.SizeBytes != 0 && total > upload.SizeBytes {
		return refuse(EvidenceCodeOverrun)
	}
	if replaced != "" {
		if err := w.rows.DropChunks(replaced); err != nil {
			return ImplementerEvidenceResult{}, err
		}
		w.manifest.Discarded = append(slices.Clone(w.manifest.Discarded), replaced)
	}
	if err := w.rows.StoreChunk(id, chunk.Index, chunk.Content); err != nil {
		return ImplementerEvidenceResult{}, err
	}
	upload.Chunks = append(upload.Chunks, ImplementerUploadChunk{SHA256: digest, SizeBytes: size})
	upload.ReceivedBytes = total
	w.manifest.Active = &upload
	if err := w.store(); err != nil {
		return ImplementerEvidenceResult{}, err
	}
	return ImplementerEvidenceResult{NextIndex: next + 1, ReceivedBytes: total}, nil
}

func (w *implementerEvidenceWrite) finalize(final ImplementerEvidenceFinalize) (ImplementerEvidenceResult, error) {
	refuse := func(code string, cause error) (ImplementerEvidenceResult, error) {
		return ImplementerEvidenceResult{}, ImplementerEvidenceInputRefusal(code, cause)
	}
	if final.SizeBytes <= 0 || final.Name == "" {
		return refuse(EvidenceCodeInput, nil)
	}
	contentType, err := ImplementerEvidenceType(final.ContentType, final.SizeBytes)
	if err != nil {
		return ImplementerEvidenceResult{}, err
	}
	final.ContentType = contentType
	id := w.request.UploadID
	if receipt, finished := w.manifest.Receipts[id]; finished {
		if receipt.Finalize != final {
			return refuse(EvidenceCodeReplay, nil)
		}
		if err = w.rows.ConfirmArtifact(receipt.Artifact); err != nil {
			return ImplementerEvidenceResult{}, err
		}
		artifact := receipt.Artifact
		return ImplementerEvidenceResult{Artifact: &artifact}, nil
	}
	if w.manifest.Active == nil || w.manifest.Active.UploadID != id {
		return ImplementerEvidenceResult{}, w.absentUpload()
	}
	upload := *w.manifest.Active
	switch {
	case upload.ContentType != contentType:
		return refuse(EvidenceCodeMedia, nil)
	case upload.SizeBytes != 0 && upload.SizeBytes != final.SizeBytes:
		return refuse(EvidenceCodeSize, nil)
	case upload.SizeBytes != 0 && upload.ReceivedBytes < final.SizeBytes:
		return refuse(EvidenceCodeMissing, nil)
	case upload.ReceivedBytes != final.SizeBytes:
		return refuse(EvidenceCodeSize, nil)
	}
	content, err := w.rows.LoadContent(upload)
	if err != nil {
		return ImplementerEvidenceResult{}, err
	}
	if int64(len(content)) != final.SizeBytes {
		return ImplementerEvidenceResult{}, fmt.Errorf("staged evidence holds %d bytes, want %d", len(content), final.SizeBytes)
	}
	if implementerEvidenceDigest(content) != final.SHA256 {
		return refuse(EvidenceCodeHash, nil)
	}
	if _, err = core.ValidateArtifactMedia(contentType, content); err != nil {
		return refuse(EvidenceCodeMedia, err)
	}
	if _, err = core.ValidateVerificationEvidenceArtifact(contentType, content); err != nil {
		return refuse(EvidenceCodeMedia, err)
	}
	workspace, _ := WorkspaceFromContext(w.ctx)
	artifact, err := w.rows.StoreArtifact(core.Artifact{
		Workspace: workspace, Name: final.Name, ContentType: contentType, TaskID: w.order.TaskID,
		Role: core.ArtifactRoleVerificationEvidence, CreatedAt: ImplementerEvidenceNow(w.ctx).Truncate(time.Microsecond),
	}, content)
	if err != nil {
		return ImplementerEvidenceResult{}, err
	}
	artifact.CreatedAt = artifact.CreatedAt.UTC()
	if err = implementerEvidenceStep(w.ctx, ImplementerEvidenceStepLinked); err != nil {
		return ImplementerEvidenceResult{}, err
	}
	if err = w.rows.DropChunks(id); err != nil {
		return ImplementerEvidenceResult{}, err
	}
	receipts := make(map[string]ImplementerUploadReceipt, len(w.manifest.Receipts)+1)
	for key, receipt := range w.manifest.Receipts {
		receipts[key] = receipt
	}
	receipts[id] = ImplementerUploadReceipt{Finalize: final, Artifact: artifact}
	w.manifest.Receipts, w.manifest.Active = receipts, nil
	if err = w.store(); err != nil {
		return ImplementerEvidenceResult{}, err
	}
	return ImplementerEvidenceResult{Artifact: &artifact}, nil
}

func implementerEvidenceDigest(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

// implementerUploadID accepts 1 to 64 letters, digits, dots, underscores,
// colons, and hyphens.
func implementerUploadID(id string) bool {
	if len(id) == 0 || len(id) > 64 {
		return false
	}
	return strings.IndexFunc(id, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("._:-", r))
	}) < 0
}

// ValidImplementerUploadID reports whether id can name an upload.
func ValidImplementerUploadID(id string) bool { return implementerUploadID(id) }

// implementerUploadExpiry is the earlier deadline of a live claim. Its
// staging can go after that time.
func implementerUploadExpiry(order core.WorkOrder) time.Time {
	if order.ExecutionDeadline.Before(order.LeaseExpiresAt) {
		return order.ExecutionDeadline.UTC()
	}
	return order.LeaseExpiresAt.UTC()
}

// ImplementerUploadLive reports whether order is still the live implement
// claim of attemptID, and then the expiry its staging must have.
func ImplementerUploadLive(order core.WorkOrder, attemptID string, now time.Time) (time.Time, bool) {
	if order.Stage != core.StageImplement || order.State != core.WorkOrderClaimed || order.AttemptID != attemptID ||
		!order.ExecutionDeadline.After(now) || !order.LeaseExpiresAt.After(now) {
		return time.Time{}, false
	}
	return implementerUploadExpiry(order), true
}

// ImplementerUploadDeadline is the notice that a staging expiry raises when
// its transaction commits.
func ImplementerUploadDeadline(workspace string, at time.Time) changes.Notice {
	return changes.Notice{Workspace: workspace, Kind: changes.Deadline, At: at}
}

// ImplementerUploadAttempt names the staging of one claim attempt.
type ImplementerUploadAttempt struct{ TaskID, WorkOrderID, AttemptID string }

// AuthorizeImplementerUploadExpiry admits only the internal cleanup actor in a
// bound workspace.
func AuthorizeImplementerUploadExpiry(ctx context.Context) (string, error) {
	workspace, ok := WorkspaceFromContext(ctx)
	actor := ActorFromContext(ctx)
	if !ok || workspace == "" || actor.Role != core.ActorSystem || actor.ID != ImplementerUploadCleanupActor {
		return "", Refusef("implementer upload cleanup needs its system actor and a workspace")
	}
	return workspace, nil
}

// ImplementerUploadExpiryLimitOrDefault keeps one run's bound in 1 to 100.
func ImplementerUploadExpiryLimitOrDefault(limit int) int {
	if limit <= 0 || limit > ImplementerUploadExpiryLimit {
		return ImplementerUploadExpiryLimit
	}
	return limit
}

// ExpireImplementerUploadAttempts runs expire for each selected attempt. A
// failed attempt stays for a later run and does not stop the others.
func ExpireImplementerUploadAttempts(ctx context.Context, attempts []ImplementerUploadAttempt, expire func(ImplementerUploadAttempt) error) (int, error) {
	handled := 0
	var errs []error
	for _, attempt := range attempts {
		if err := ctx.Err(); err != nil {
			return handled, errors.Join(append(errs, err)...)
		}
		if err := expire(attempt); err != nil {
			errs = append(errs, fmt.Errorf("implementer upload of order %s: %w", attempt.WorkOrderID, err))
			continue
		}
		handled++
	}
	return handled, errors.Join(errs...)
}

type memoryUploadKey struct{ workspace, workOrderID, attemptID string }

type memoryUploadChunkKey struct {
	uploadID string
	index    int
}

// memoryImplementerUpload is one attempt's staging. A stored value is never
// changed in place: a write builds a copy and installs it.
type memoryImplementerUpload struct {
	taskID    string
	manifest  ImplementerUploadManifest
	chunks    map[memoryUploadChunkKey][]byte
	expiresAt time.Time
}

// memoryImplementerUploadRows is the private candidate of one memory write.
type memoryImplementerUploadRows struct {
	m         *memory
	ctx       context.Context
	candidate memoryImplementerUpload
	changed   bool
	restore   func()
}

func (r *memoryImplementerUploadRows) LoadManifest() (ImplementerUploadManifest, error) {
	return r.candidate.manifest, nil
}

func (r *memoryImplementerUploadRows) StoreManifest(manifest ImplementerUploadManifest, expiresAt time.Time) error {
	r.candidate.manifest, r.candidate.expiresAt, r.changed = manifest, expiresAt, true
	return nil
}

func (r *memoryImplementerUploadRows) StoreChunk(uploadID string, index int, content []byte) error {
	r.candidate.chunks[memoryUploadChunkKey{uploadID, index}] = slices.Clone(content)
	return nil
}

func (r *memoryImplementerUploadRows) LoadContent(upload ImplementerUpload) ([]byte, error) {
	content := make([]byte, 0, upload.ReceivedBytes)
	for index := range upload.Chunks {
		content = append(content, r.candidate.chunks[memoryUploadChunkKey{upload.UploadID, index}]...)
	}
	return content, nil
}

func (r *memoryImplementerUploadRows) DropChunks(uploadID string) error {
	for key := range r.candidate.chunks {
		if key.uploadID == uploadID {
			delete(r.candidate.chunks, key)
		}
	}
	return nil
}

func (r *memoryImplementerUploadRows) StoreArtifact(artifact core.Artifact, content []byte) (core.Artifact, error) {
	key := memoryArtifactKey{workspace: artifact.Workspace, id: implementerEvidenceDigest(content)}
	prior, existed := r.m.artifacts[key]
	prior.links = slices.Clone(prior.links)
	r.restore = func() {
		if existed {
			r.m.artifacts[key] = prior
		} else {
			delete(r.m.artifacts, key)
		}
	}
	return r.m.createArtifactLocked(r.ctx, artifact, content)
}

func (r *memoryImplementerUploadRows) ConfirmArtifact(core.Artifact) error { return nil }

func (m *memory) WriteImplementerEvidence(ctx context.Context, request ImplementerEvidenceRequest) (ImplementerEvidenceResult, error) {
	if _, err := RequireActor(ctx); err != nil {
		return ImplementerEvidenceResult{}, err
	}
	workspace, ok := WorkspaceFromContext(ctx)
	if !ok || workspace == "" {
		return ImplementerEvidenceResult{}, ErrWorkspaceRequired
	}
	if !m.mu.TryLock() {
		if err := implementerEvidenceStep(ctx, ImplementerEvidenceStepWaiting); err != nil {
			return ImplementerEvidenceResult{}, err
		}
		m.mu.Lock()
	}
	defer m.mu.Unlock()
	if err := m.checkWorkOrderTokenLocked(ctx); err != nil {
		return ImplementerEvidenceResult{}, err
	}
	order, ok := m.workOrders[request.WorkOrderID]
	if !ok || m.tasks[order.TaskID].Workspace != workspace {
		return ImplementerEvidenceResult{}, memoryWorkOrderNotFound(request.WorkOrderID)
	}
	key := memoryUploadKey{workspace, request.WorkOrderID, request.AttemptID}
	stored := m.implementerUploads[key]
	rows := &memoryImplementerUploadRows{m: m, ctx: ctx, candidate: memoryImplementerUpload{
		taskID: order.TaskID, manifest: stored.manifest, chunks: make(map[memoryUploadChunkKey][]byte, len(stored.chunks)+1), expiresAt: stored.expiresAt,
	}}
	for chunk, content := range stored.chunks {
		rows.candidate.chunks[chunk] = content
	}
	result, err := ApplyImplementerEvidence(ctx, request, order, rows)
	if err != nil {
		if rows.restore != nil {
			rows.restore()
		}
		return ImplementerEvidenceResult{}, err
	}
	if rows.changed {
		if m.implementerUploads == nil {
			m.implementerUploads = map[memoryUploadKey]memoryImplementerUpload{}
		}
		m.implementerUploads[key] = rows.candidate
		m.raiseLocked(ImplementerUploadDeadline(workspace, rows.candidate.expiresAt))
	}
	return result, nil
}

func (m *memory) ExpireImplementerUploads(ctx context.Context, limit int) (int, error) {
	workspace, err := AuthorizeImplementerUploadExpiry(ctx)
	if err != nil {
		return 0, err
	}
	m.mu.RLock()
	now := ImplementerEvidenceNow(ctx)
	var due []memoryUploadKey
	for key, upload := range m.implementerUploads {
		if key.workspace != workspace {
			continue
		}
		if _, live := ImplementerUploadLive(m.workOrders[key.workOrderID], key.attemptID, now); !live || !upload.expiresAt.After(now) {
			due = append(due, key)
		}
	}
	slices.SortFunc(due, func(a, b memoryUploadKey) int {
		if order := m.implementerUploads[a].expiresAt.Compare(m.implementerUploads[b].expiresAt); order != 0 {
			return order
		}
		return strings.Compare(a.workOrderID+"\x00"+a.attemptID, b.workOrderID+"\x00"+b.attemptID)
	})
	attempts := make([]ImplementerUploadAttempt, 0, len(due))
	for _, key := range due[:min(len(due), ImplementerUploadExpiryLimitOrDefault(limit))] {
		attempts = append(attempts, ImplementerUploadAttempt{TaskID: m.implementerUploads[key].taskID, WorkOrderID: key.workOrderID, AttemptID: key.attemptID})
	}
	m.mu.RUnlock()
	return ExpireImplementerUploadAttempts(ctx, attempts, func(attempt ImplementerUploadAttempt) error {
		m.mu.Lock()
		defer m.mu.Unlock()
		key := memoryUploadKey{workspace, attempt.WorkOrderID, attempt.AttemptID}
		upload, ok := m.implementerUploads[key]
		if !ok {
			return nil
		}
		expiresAt, live := ImplementerUploadLive(m.workOrders[key.workOrderID], key.attemptID, ImplementerEvidenceNow(ctx))
		if !live {
			delete(m.implementerUploads, key)
			return nil
		}
		upload.expiresAt = expiresAt
		m.implementerUploads[key] = upload
		m.raiseLocked(ImplementerUploadDeadline(workspace, expiresAt))
		return nil
	})
}

// ImplementerUploadStagingForTest lists the staging rows that the in-memory
// backend st holds for workspace: one entry per manifest with the hash of its
// contents, and one per chunk with the hash of its bytes.
func ImplementerUploadStagingForTest(st Store, workspace string) []string {
	var m *memory
	switch backend := st.(type) {
	case *memory:
		m = backend
	case *volatileMemory:
		m = backend.memory
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	rows := []string{}
	for key, upload := range m.implementerUploads {
		if key.workspace != workspace {
			continue
		}
		manifest, err := json.Marshal(upload.manifest)
		if err != nil {
			panic(err)
		}
		rows = append(rows, key.attemptID+"||-1|"+implementerEvidenceDigest(manifest))
		for chunk, content := range upload.chunks {
			rows = append(rows, fmt.Sprintf("%s|%s|%d|%s", key.attemptID, chunk.uploadID, chunk.index, implementerEvidenceDigest(content)))
		}
	}
	slices.Sort(rows)
	return rows
}
