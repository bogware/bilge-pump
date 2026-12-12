//go:build unix

package lock

import (
	"errors"
	"syscall"
)

// processRunning reports whether a process with this PID exists. A process
// owned by another user (EPERM) counts as running.
func processRunning(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
