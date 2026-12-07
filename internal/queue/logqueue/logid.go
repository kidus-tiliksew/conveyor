package logqueue

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/kidus-tiliksew/conveyor/internal/eventlog"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog/jobindex"
)

// Key-free diagnostics for kinds whose registration sets HideKeyInLogs
// (component-email-delivery invariant 8; component-durable-queue invariant
// 11). The runtime's own process log lines and the error text it logs name
// such a job by a label, job/<kind>:key-<tag>, with @<generation> when the
// line knows the generation. The tag is the first 12 hex digits of an
// HMAC-SHA256 under a random 32-byte secret that one process holds in memory
// for all its runtimes, so lines for one stream match within one daemon run
// and nobody can recover the key from them. A restart makes new tags.
// Protected error text holds the operation, the label, and a fixed cause
// class, never a driver or handler error. Every other kind keeps its
// original IDs, format strings, and error text. The stream, the handler's
// job ID, the stored events, and the outcome text do not change.

// diagnosticTagLen is the number of hex digits of a diagnostic tag.
const diagnosticTagLen = 12

// redactedTag stands in for the tag when the process secret cannot be made.
const redactedTag = "redacted"

// diagnosticSecretSize is the byte length of the tag secret.
const diagnosticSecretSize = 32

// The tag secret comes from one source per release target (approved plan
// version 4):
//
//   - linux/amd64 and linux/arm64: only unix.Getrandom with GRND_NONBLOCK,
//     retried on EINTR. EAGAIN (the kernel generator is not ready yet),
//     ENOSYS, any other error, or a short count is a failure. There is no
//     device fallback, and the read never waits and never ends the process
//     (logid_entropy_linux.go).
//   - darwin/amd64 and darwin/arm64: /dev/urandom through os.Open and
//     io.ReadFull. A failed open or a read that cannot fill the buffer is a
//     failure (logid_entropy_other.go).
//
// In Go 1.24, crypto/rand.Read and crypto/rand.Reader end the process on a
// read error and wait for the Linux generator, so neither is used here. The
// first protected diagnostic fills one 32-byte secret per process or caches
// the failure, and a failure selects the fixed redacted tag.

// diagnosticSecrets makes one secret on first use and keeps it, or the
// failure, for the life of the value. fill supplies the entropy.
type diagnosticSecrets struct {
	fill   func([]byte) error
	once   sync.Once
	secret []byte
	err    error
}

// get returns the secret, or the setup failure. The failure is never
// formatted into a log line or an error, and a partial secret is never kept.
func (s *diagnosticSecrets) get() ([]byte, error) {
	s.once.Do(func() {
		secret := make([]byte, diagnosticSecretSize)
		if err := s.fill(secret); err != nil {
			s.err = err
			return
		}
		s.secret = secret
	})
	return s.secret, s.err
}

// deviceFill fills a buffer from the device that open returns. A failed open
// or a read that cannot fill the whole buffer is an error.
func deviceFill(open func() (io.ReadCloser, error)) func([]byte) error {
	return func(b []byte) error {
		source, err := open()
		if err != nil {
			return err
		}
		defer source.Close()
		_, err = io.ReadFull(source, b)
		return err
	}
}

// processDiagnosticSecrets is the one secret of this process, shared by all
// its runtimes. It lives in memory only. processEntropyFill is the release
// target's source.
var processDiagnosticSecrets = &diagnosticSecrets{fill: processEntropyFill}

// diagnosticTag frames workspace, kind, and key as separate inputs of the
// HMAC, so no two different triples share an input.
func diagnosticTag(secret []byte, secretErr error, workspace, kind, key string) string {
	if secretErr != nil || len(secret) == 0 {
		return redactedTag
	}
	mac := hmac.New(sha256.New, secret)
	for _, part := range []string{workspace, kind, key} {
		var size [8]byte
		binary.BigEndian.PutUint64(size[:], uint64(len(part)))
		mac.Write(size[:])
		mac.Write([]byte(part))
	}
	return hex.EncodeToString(mac.Sum(nil))[:diagnosticTagLen]
}

// streamKindKey splits a job stream at the first separator after its type.
// The rest is the key, kept whole whatever it holds.
func streamKindKey(stream eventlog.StreamID) (kind, key string) {
	kind, key, _ = strings.Cut(stream.EntityID(), ":")
	return kind, key
}

// diagnosticStreamLabel is the key-free label of a job stream.
func diagnosticStreamLabel(secret []byte, secretErr error, workspace string, stream eventlog.StreamID) string {
	kind, key := streamKindKey(stream)
	return StreamType + "/" + kind + ":key-" + diagnosticTag(secret, secretErr, workspace, kind, key)
}

// hidesKey reports whether stream's kind keeps its key out of logs. It reads
// the registration, so a caller must not hold rt.mu.
func (rt *Runtime) hidesKey(stream eventlog.StreamID) bool {
	if stream.Type() != StreamType {
		return false
	}
	kind, _ := streamKindKey(stream)
	reg, ok := rt.registration(kind)
	return ok && reg.HideKeyInLogs
}

// logStreamID is the stream as a log line names it.
func (rt *Runtime) logStreamID(workspace string, stream eventlog.StreamID) string {
	if !rt.hidesKey(stream) {
		return string(stream)
	}
	secret, err := rt.diagnostics.get()
	return diagnosticStreamLabel(secret, err, workspace, stream)
}

// logJobID is job.ID() as a log line names it.
func (rt *Runtime) logJobID(job Job) string {
	if !rt.hidesKey(job.Stream) {
		return job.ID()
	}
	secret, err := rt.diagnostics.get()
	return fmt.Sprintf("%s@%d", diagnosticStreamLabel(secret, err, job.Workspace, job.Stream), job.Generation)
}

// diagnosticError prints only safe text and unwraps to its cause, so
// errors.Is and errors.As still see a version conflict or a cancellation.
type diagnosticError struct {
	text  string
	cause error
}

func (e *diagnosticError) Error() string { return e.text }

func (e *diagnosticError) Unwrap() error { return e.cause }

// causeClass is the fixed class a protected error prints for its cause.
func causeClass(err error) string {
	switch {
	case eventlog.IsVersionConflict(err):
		return "version conflict"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline exceeded"
	}
	return "failure"
}

// protectedError is "<operation> <label>: <class>", wrapping cause.
func protectedError(operation, label string, cause error) error {
	return &diagnosticError{text: fmt.Sprintf("%s %s: %s", operation, label, causeClass(cause)), cause: cause}
}

// protectStreamError protects a stream-level error of a hidden kind. An
// error that an inner site already protected passes as it is, so no second
// wrapper adds unsafe text. Every other kind's error passes unchanged.
func (rt *Runtime) protectStreamError(operation, workspace string, stream eventlog.StreamID, err error) error {
	if err == nil || !rt.hidesKey(stream) {
		return err
	}
	var protected *diagnosticError
	if errors.As(err, &protected) {
		return err
	}
	return protectedError(operation, rt.logStreamID(workspace, stream), err)
}

// protectRepairError protects a startup repair failure whose per-stream
// context names a hidden kind. Other failures keep their text.
func (rt *Runtime) protectRepairError(workspace string, err error) error {
	var repair *jobindex.StreamRepairError
	if !errors.As(err, &repair) || !rt.hidesKey(repair.Stream) {
		return fmt.Errorf("repair job index: %w", err)
	}
	return protectedError("repair job index:", rt.logStreamID(workspace, repair.Stream), err)
}
