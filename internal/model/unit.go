package model

import (
	"fmt"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"
)

// UnitType is the granularity of a snapshot.
type UnitType string

// Unit types.
const (
	UnitRepo UnitType = "repo" // a repository: git, lfs, wiki and per-repo metadata
	UnitOrg  UnitType = "org"  // org / project level metadata (teams, org secrets, work items, ...)
	UnitGist UnitType = "gist" // a GitHub gist
)

// Unit is something that can be snapshotted independently.
type Unit struct {
	Type UnitType `json:"type"`
	// Provider kind, e.g. "github", "azuredevops", "plaingit".
	Provider string `json:"provider"`
	// Source is the configured source name that discovered this unit.
	Source string `json:"source"`
	// Host is the provider host, e.g. "github.com", "dev.azure.com", "ghe.example.com".
	Host string `json:"host"`
	// Owner is the org / user (GitHub) or "organization/project" (Azure DevOps).
	Owner string `json:"owner"`
	// Name is the repository or gist name (empty for org units).
	Name string `json:"name,omitempty"`
	// ID is the provider's immutable identifier, when available.
	ID string `json:"id,omitempty"`

	Repo *RepoInfo `json:"repo,omitempty"`
}

// RepoInfo carries repository attributes discovered from the provider.
type RepoInfo struct {
	CloneURL      string            `json:"cloneUrl"`
	SSHURL        string            `json:"sshUrl,omitempty"`
	WikiURL       string            `json:"wikiUrl,omitempty"`
	WebURL        string            `json:"webUrl,omitempty"`
	DefaultBranch string            `json:"defaultBranch,omitempty"`
	Description   string            `json:"description,omitempty"`
	Visibility    string            `json:"visibility,omitempty"` // public | private | internal
	Archived      bool              `json:"archived,omitempty"`
	Fork          bool              `json:"fork,omitempty"`
	Template      bool              `json:"template,omitempty"`
	Empty         bool              `json:"empty,omitempty"`
	Disabled      bool              `json:"disabled,omitempty"`
	HasWiki       bool              `json:"hasWiki,omitempty"`
	HasLFS        bool              `json:"hasLfs,omitempty"`
	SizeKB        int64             `json:"sizeKb,omitempty"`
	Topics        []string          `json:"topics,omitempty"`
	Language      string            `json:"language,omitempty"`
	CreatedAt     time.Time         `json:"createdAt,omitzero"`
	PushedAt      time.Time         `json:"pushedAt,omitzero"`
	Extra         map[string]string `json:"extra,omitempty"`
}

var unsafeKeyChars = regexp.MustCompile(`[^A-Za-z0-9._\-]`)

// SanitizeKeySegment makes s safe for use as a single path / object key segment.
func SanitizeKeySegment(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "_"
	}
	s = unsafeKeyChars.ReplaceAllStringFunc(s, func(m string) string {
		var b strings.Builder
		for _, c := range []byte(m) {
			fmt.Fprintf(&b, "~%02X", c)
		}
		return b.String()
	})
	if s == "." || s == ".." {
		s = strings.ReplaceAll(s, ".", "~2E")
	}
	return s
}

// Key returns the stable unit key, e.g.
// "github/github.com/example-org/repo/widgets". Keys are path-safe and are
// used for workspace directories, object prefixes and retention series.
func (u Unit) Key() string {
	segs := []string{SanitizeKeySegment(u.Provider), SanitizeKeySegment(u.Host)}
	for _, o := range strings.Split(u.Owner, "/") {
		segs = append(segs, SanitizeKeySegment(o))
	}
	segs = append(segs, string(u.Type))
	if u.Name != "" {
		segs = append(segs, SanitizeKeySegment(u.Name))
	}
	return path.Join(segs...)
}

// DisplayName is a human friendly identifier, e.g. "example-org/widgets".
func (u Unit) DisplayName() string {
	if u.Name == "" {
		return u.Owner + " (" + string(u.Type) + ")"
	}
	return u.Owner + "/" + u.Name
}

// DisplayKey turns a unit key (provider/host/owner.../type[/name]) into a
// compact name: "owner/name" for repositories and gists, "owner (org)" for
// organization-level units. Other keys are returned unchanged.
func DisplayKey(key string) string {
	segs := strings.Split(key, "/")
	n := len(segs)
	switch {
	case n >= 5 && (segs[n-2] == "repo" || segs[n-2] == "gist"):
		return strings.Join(segs[2:n-2], "/") + "/" + segs[n-1]
	case n >= 4 && segs[n-1] == "org":
		return strings.Join(segs[2:n-1], "/") + " (org)"
	default:
		return key
	}
}

// HostFromURL extracts the host from a URL, tolerating scp-like git URLs.
func HostFromURL(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		return u.Hostname()
	}
	// git@host:owner/repo.git
	if at := strings.Index(raw, "@"); at >= 0 {
		rest := raw[at+1:]
		if c := strings.Index(rest, ":"); c >= 0 {
			return rest[:c]
		}
	}
	return ""
}
