//go:build !windows

package cli

import (
	"os"
	"os/signal"
	"syscall"
)

// reloadSignals delivers SIGHUP for configuration reloads.
func reloadSignals() <-chan os.Signal {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGHUP)
	return ch
}
