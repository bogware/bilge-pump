//go:build !unix && !windows

package lock

// processRunning cannot check other processes on this platform; leases are
// then only taken over after they expire.
func processRunning(int) bool { return true }
