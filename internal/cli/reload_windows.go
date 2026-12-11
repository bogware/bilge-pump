//go:build windows

package cli

import "os"

// reloadSignals returns nil on Windows (no SIGHUP); the daemon relies on
// file change detection instead.
func reloadSignals() <-chan os.Signal { return nil }
