//go:build linux

package logqueue

import (
	"errors"
	"testing"

	"golang.org/x/sys/unix"
)

// TestJobDiagnosticLinuxEntropyThroughRuntime: the production Linux adapter,
// fed a fake getrandom, run through the runtime's claim, rescue, and stream
// paths. Every call passes GRND_NONBLOCK and asks for the full secret. A full
// count, also after an EINTR, gives the cached secret's tag on every path.
// EAGAIN, ENOSYS, any other error, or a short count gives the fixed redacted
// tag on every path, with one setup however many lines follow, no source error
// or raw identity in any diagnostic, and the next runtime operation still run
// (approved plan version 4).
func TestJobDiagnosticLinuxEntropyThroughRuntime(t *testing.T) {
	other := errors.New(entropyMarker + " " + hiddenKey)
	full := func(b []byte) (int, error) {
		for i := range b {
			b[i] = byte(i + 1)
		}
		return len(b), nil
	}
	cases := []struct {
		name     string
		answers  []func([]byte) (int, error)
		redacted bool
		calls    int
	}{
		{name: "full count", answers: []func([]byte) (int, error){full}, calls: 1},
		{name: "EINTR then full count", answers: []func([]byte) (int, error){
			func([]byte) (int, error) { return 0, unix.EINTR }, full,
		}, calls: 2},
		{name: "EAGAIN", answers: []func([]byte) (int, error){func([]byte) (int, error) { return 0, unix.EAGAIN }}, redacted: true, calls: 1},
		{name: "ENOSYS", answers: []func([]byte) (int, error){func([]byte) (int, error) { return 0, unix.ENOSYS }}, redacted: true, calls: 1},
		{name: "other error", answers: []func([]byte) (int, error){func([]byte) (int, error) { return 0, other }}, redacted: true, calls: 1},
		{name: "short count", answers: []func([]byte) (int, error){func(b []byte) (int, error) { return len(b) - 1, nil }}, redacted: true, calls: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls, fills, badFlags, badSize := 0, 0, 0, 0
			call := func(buf []byte, flags int) (int, error) {
				if flags != unix.GRND_NONBLOCK {
					badFlags++
				}
				if len(buf) != diagnosticSecretSize {
					badSize++
				}
				answer := tc.answers[min(calls, len(tc.answers)-1)]
				calls++
				return answer(buf)
			}
			adapter := getrandomFill(call)
			res := driveSecretPaths(t, func(b []byte) error {
				fills++
				return adapter(b)
			})
			checkSecretPaths(t, tc.name, res, tc.redacted)
			if fills != 1 || calls != tc.calls || badFlags != 0 || badSize != 0 {
				t.Fatalf("%s: fills=%d calls=%d (want 1 and %d) bad flags=%d bad size=%d", tc.name, fills, calls, tc.calls, badFlags, badSize)
			}
		})
	}
}
