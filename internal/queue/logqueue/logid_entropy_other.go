//go:build !linux

package logqueue

import (
	"io"
	"os"
)

// diagnosticEntropyPath is the macOS random device. Darwin treats
// /dev/random and /dev/urandom alike and has no Linux-style readiness result
// on this path (approved plan version 4).
const diagnosticEntropyPath = "/dev/urandom"

// processEntropyFill is the source of the process tag secret off Linux: the
// device read through os.Open and io.ReadFull, which return every failure.
var processEntropyFill = deviceFill(func() (io.ReadCloser, error) {
	return os.Open(diagnosticEntropyPath)
})
