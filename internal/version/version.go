// Package version exposes build information injected at link time:
//
//	-ldflags "-X github.com/bogware/bilge-pump/internal/version.Version=v1.2.3
//	          -X github.com/bogware/bilge-pump/internal/version.Commit=abc123
//	          -X github.com/bogware/bilge-pump/internal/version.Date=2026-01-01T00:00:00Z"
package version

import (
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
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

// Get returns build information. Without linker flags (for example after
// `go install ...@v0.5.0`) it falls back to the module version and VCS
// stamps the Go toolchain embeds.
func Get() Info {
	i := Info{Version: Version, Commit: Commit, Date: Date, GoVersion: runtime.Version(), Platform: runtime.GOOS + "/" + runtime.GOARCH}
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return i
	}
	if i.Version == "dev" {
		i.Version = moduleVersion(bi.Main.Version, i.Version)
	}
	if i.Commit == "" {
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
	return i
}

// moduleVersion turns a module version such as "v0.5.0" into "0.5.0".
// Local builds report "(devel)" or nothing; then fallback is kept.
func moduleVersion(v, fallback string) string {
	if v == "" || v == "(devel)" {
		return fallback
	}
	return strings.TrimPrefix(v, "v")
}

// String is a one-line description.
func (i Info) String() string {
	var parts []string
	if c := i.Commit; c != "" {
		if len(c) > 12 {
			c = c[:12]
		}
		parts = append(parts, "commit "+c)
	}
	if i.Date != "" {
		parts = append(parts, "built "+i.Date)
	}
	parts = append(parts, i.GoVersion, i.Platform)
	return "bilge-pump " + i.Version + " (" + strings.Join(parts, ", ") + ")"
}

// Current returns the version string, such as "0.5.0", as reported by Get.
// Record it in snapshots, events and telemetry instead of Version.
var Current = sync.OnceValue(func() string { return Get().Version })

// UserAgent is used for outbound HTTP requests. It identifies the tool only,
// never the operator.
func UserAgent() string {
	return "bilge-pump/" + Current() + " (+https://github.com/bogware/bilge-pump)"
}
