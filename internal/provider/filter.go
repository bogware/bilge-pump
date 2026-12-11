package provider

import (
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/model"
)

// Filter applies config.Scope rules to discovered units.
type Filter struct {
	scope        config.Scope
	includeRegex []*regexp.Regexp
	excludeRegex []*regexp.Regexp
	now          func() time.Time
}

// NewFilter compiles a scope.
func NewFilter(s config.Scope) (*Filter, error) {
	f := &Filter{scope: s, now: time.Now}
	for _, r := range s.IncludeRegex {
		re, err := regexp.Compile(r)
		if err != nil {
			return nil, fmt.Errorf("includeRegex %q: %w", r, err)
		}
		f.includeRegex = append(f.includeRegex, re)
	}
	for _, r := range s.ExcludeRegex {
		re, err := regexp.Compile(r)
		if err != nil {
			return nil, fmt.Errorf("excludeRegex %q: %w", r, err)
		}
		f.excludeRegex = append(f.excludeRegex, re)
	}
	return f, nil
}

// Match reports whether u is in scope, and a reason when it is not.
// Org and gist units are only subject to include/exclude patterns.
func (f *Filter) Match(u model.Unit) (bool, string) {
	full := u.Owner
	if u.Name != "" {
		full += "/" + u.Name
	}
	if len(f.scope.Include) > 0 || len(f.includeRegex) > 0 {
		ok := false
		for _, p := range f.scope.Include {
			if GlobMatch(p, full) {
				ok = true
				break
			}
		}
		for _, re := range f.includeRegex {
			if re.MatchString(full) {
				ok = true
				break
			}
		}
		if !ok {
			return false, "not matched by include patterns"
		}
	}
	for _, p := range f.scope.Exclude {
		if GlobMatch(p, full) {
			return false, "excluded by pattern " + p
		}
	}
	for _, re := range f.excludeRegex {
		if re.MatchString(full) {
			return false, "excluded by regex " + re.String()
		}
	}
	r := u.Repo
	if u.Type != model.UnitRepo || r == nil {
		return true, ""
	}
	if !config.BoolOr(f.scope.IncludeForks, true) && r.Fork {
		return false, "fork"
	}
	if !config.BoolOr(f.scope.IncludeArchived, true) && r.Archived {
		return false, "archived"
	}
	if !config.BoolOr(f.scope.IncludeEmpty, true) && r.Empty {
		return false, "empty"
	}
	if !config.BoolOr(f.scope.IncludeDisabled, true) && r.Disabled {
		return false, "disabled"
	}
	if len(f.scope.Visibility) > 0 && r.Visibility != "" {
		ok := false
		for _, v := range f.scope.Visibility {
			if strings.EqualFold(v, r.Visibility) {
				ok = true
			}
		}
		if !ok {
			return false, "visibility " + r.Visibility
		}
	}
	if len(f.scope.Topics) > 0 {
		ok := false
		for _, want := range f.scope.Topics {
			for _, t := range r.Topics {
				if strings.EqualFold(want, t) {
					ok = true
				}
			}
		}
		if !ok {
			return false, "missing required topic"
		}
	}
	for _, ex := range f.scope.ExcludeTopics {
		for _, t := range r.Topics {
			if strings.EqualFold(ex, t) {
				return false, "excluded topic " + t
			}
		}
	}
	if f.scope.MaxSizeMB > 0 && r.SizeKB > f.scope.MaxSizeMB*1024 {
		return false, fmt.Sprintf("size %d MB exceeds maxSizeMB", r.SizeKB/1024)
	}
	if f.scope.PushedWithin > 0 && !r.PushedAt.IsZero() && f.now().Sub(r.PushedAt) > f.scope.PushedWithin.D() {
		return false, "not pushed within " + f.scope.PushedWithin.String()
	}
	return true, ""
}

// GlobMatch matches name against a glob where "*" matches within one path
// segment, "**" matches across segments, "?" matches one character, and
// matching is case-insensitive (VCS owners and names are case-insensitive on
// the supported platforms).
func GlobMatch(pattern, name string) bool {
	return globMatch(strings.ToLower(pattern), strings.ToLower(name))
}

func globMatch(p, s string) bool {
	for len(p) > 0 {
		switch {
		case strings.HasPrefix(p, "**"):
			rest := strings.TrimPrefix(p[2:], "/")
			if rest == "" {
				return true
			}
			for i := 0; i <= len(s); i++ {
				if globMatch(rest, s[i:]) {
					return true
				}
			}
			return false
		case p[0] == '*':
			rest := p[1:]
			for i := 0; i <= len(s); i++ {
				if i > 0 && s[i-1] == '/' {
					break
				}
				if globMatch(rest, s[i:]) {
					return true
				}
			}
			return false
		case p[0] == '?':
			if len(s) == 0 || s[0] == '/' {
				return false
			}
			p, s = p[1:], s[1:]
		default:
			if len(s) == 0 || p[0] != s[0] {
				return false
			}
			p, s = p[1:], s[1:]
		}
	}
	return len(s) == 0
}
