//go:build linux

package logqueue

import (
	"errors"

	"golang.org/x/sys/unix"
)

// errEntropyShort is a getrandom call that returned fewer bytes than asked.
var errEntropyShort = errors.New("logqueue: getrandom returned a short count")

// getrandomFill is the Linux entropy adapter. It calls getrandom-shaped call
// with GRND_NONBLOCK, so a generator that is not ready returns EAGAIN instead
// of a wait. It retries only EINTR. Any other error, or a count other than the
// full buffer, is a failure. There is no device fallback (approved plan
// version 4). Production and tests use this same adapter.
func getrandomFill(call func(buf []byte, flags int) (int, error)) func([]byte) error {
	return func(b []byte) error {
		for {
			n, err := call(b, unix.GRND_NONBLOCK)
			if errors.Is(err, unix.EINTR) {
				continue
			}
			if err != nil {
				return err
			}
			if n != len(b) {
				return errEntropyShort
			}
			return nil
		}
	}
}

// processEntropyFill is the Linux source of the process tag secret.
var processEntropyFill = getrandomFill(unix.Getrandom)
