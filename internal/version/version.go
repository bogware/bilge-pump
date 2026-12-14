// Package version exposes build information injected at link time:
//
//	-ldflags "-X github.com/bogware/bilge-pump/internal/version.Version=v1.2.3
//	          -X github.com/bogware/bilge-pump/internal/version.Commit=abc123
//	          -X github.com/bogware/bilge-pump/internal/version.Date=2026-01-01T00:00:00Z"
package version

import (
	"fmt"
	"runtime"
	"runtime/debug"
)

// Set by the linker.
var (
	Version = "dev"
	Commit  = ""
	Date    = ""
)

// Info is structured build information.
type Info struct {
	Version   string `json:"version"`
	Commit    string `json:"commit,omitempty"`
	Date      string `json:"date,omitempty"`
	GoVersion string `json:"goVersion"`
	Platform  string `json:"platform"`
}

// Get returns build information, falling back to VCS stamps embedded by the
// Go toolchain for development builds.
func Get() Info {
	i := Info{Version: Version, Commit: Commit, Date: Date, GoVersion: runtime.Version(), Platform: runtime.GOOS + "/" + runtime.GOARCH}
	if i.Commit == "" {
		if bi, ok := debug.ReadBuildInfo(); ok {
			for _, s := range bi.Settings {
				switch s.Key {
				case "vcs.revision":
					i.Commit = s.Value
				case "vcs.time":
					if i.Date == "" {
						i.Date = s.Value
					}
				}
			}
		}
	}
	return i
}

// String is a one-line description.
func (i Info) String() string {
	c := i.Commit
	if len(c) > 12 {
		c = c[:12]
	}
	return fmt.Sprintf("bilge-pump %s (commit %s, built %s, %s, %s)", i.Version, c, i.Date, i.GoVersion, i.Platform)
}

// UserAgent is used for outbound HTTP requests. It identifies the tool only,
// never the operator.
func UserAgent() string { return "bilge-pump/" + Version + " (+https://github.com/bogware/bilge-pump)" }
