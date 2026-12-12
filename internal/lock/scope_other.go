//go:build !linux

package lock

import "runtime"

// procScope identifies this process's PID namespace. Only Linux is
// container-aware; on Windows and macOS all processes of a host share one
// PID space. Other platforms return "" (no dead-owner takeover).
func procScope() string {
	switch runtime.GOOS {
	case "windows", "darwin":
		return runtime.GOOS
	}
	return ""
}
