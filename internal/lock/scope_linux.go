//go:build linux

package lock

import "os"

// procScope identifies this process's PID namespace, e.g. "pid:[4026531836]".
// Containers have their own; an unreadable namespace yields "" (no
// dead-owner takeover).
func procScope() string {
	ns, err := os.Readlink("/proc/self/ns/pid")
	if err != nil || ns == "" {
		return ""
	}
	return "linux/" + ns
}
