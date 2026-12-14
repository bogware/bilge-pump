package wizard

import (
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/engine"
	"github.com/bogware/bilge-pump/internal/model"
)

// RestoreAnswers holds the restore wizard's choices.
type RestoreAnswers struct {
	Destination string
	Snapshot    model.SnapshotInfo
	TargetType  string // local | git | provider

	Path string
	Bare bool
	Ref  string

	URL         string
	GitUsername string
	GitPassword SecretAnswer
	GitSSHKey   SecretAnswer

	Source        string
	Owner         string
	Name          string
	Visibility    string
	Create        bool
	AllowExisting bool

	IncludePullRefs bool
	Kinds           []model.ArtifactKind
	UserMap         map[string]string
	DryRun          bool
}

// gitKinds are the artifact kinds a plain git target can receive.
var gitKinds = model.NewArtifactSet(model.ArtifactGit, model.ArtifactPullRefs, model.ArtifactLFS, model.ArtifactWiki)

// AvailableKinds returns the artifact kinds present in a snapshot that the
// target type can restore, in canonical order.
func AvailableKinds(s model.SnapshotInfo, targetType string) []model.ArtifactKind {
	present := model.ArtifactSet{}
	for k, n := range s.ArtifactCounts {
		if n > 0 {
			present[k] = true
		}
	}
	if len(s.Refs) > 0 || len(present) == 0 {
		present[model.ArtifactGit] = true
	}
	if targetType == engine.TargetGit {
		present = present.Intersect(gitKinds)
	}
	return present.Sorted()
}

// BuildRestoreRequest turns answers into an engine request.
func BuildRestoreRequest(a RestoreAnswers) (engine.RestoreRequest, error) {
	if a.Destination == "" || a.Snapshot.ID == "" {
		return engine.RestoreRequest{}, errors.New("a destination and snapshot must be selected")
	}
	t := engine.RestoreTarget{Type: a.TargetType, IncludePullRefs: a.IncludePullRefs}
	switch a.TargetType {
	case engine.TargetLocal:
		if a.Path == "" {
			return engine.RestoreRequest{}, errors.New("a local path is required")
		}
		t.Path, t.Bare, t.Ref = a.Path, a.Bare, a.Ref
	case engine.TargetGit:
		if a.URL == "" {
			return engine.RestoreRequest{}, errors.New("a git URL is required")
		}
		t.URL, t.Username, t.Password, t.SSHKey = a.URL, a.GitUsername, a.GitPassword.Ref(), a.GitSSHKey.Ref()
	case engine.TargetProvider:
		if a.Source == "" || a.Owner == "" || a.Name == "" {
			return engine.RestoreRequest{}, errors.New("source, owner and name are required for provider restores")
		}
		t.Source, t.Owner, t.Name, t.Visibility, t.Create, t.AllowExisting = a.Source, a.Owner, a.Name, a.Visibility, a.Create, a.AllowExisting
	default:
		return engine.RestoreRequest{}, fmt.Errorf("unknown target type %q", a.TargetType)
	}
	for _, r := range []config.SecretRef{t.Password, t.SSHKey} {
		if err := config.ValidateSecretRef(r); err != nil {
			return engine.RestoreRequest{}, err
		}
	}
	return engine.RestoreRequest{
		Destination: a.Destination,
		SnapshotID:  a.Snapshot.ID,
		Target:      t,
		Kinds:       a.Kinds,
		UserMap:     a.UserMap,
		DryRun:      a.DryRun,
	}, nil
}

// RestoreWarnings lists things the operator should know before confirming.
func RestoreWarnings(a RestoreAnswers, now time.Time) []string {
	var w []string
	kinds := model.NewArtifactSet(a.Kinds...)
	if len(a.Kinds) == 0 {
		kinds = model.NewArtifactSet(AvailableKinds(a.Snapshot, a.TargetType)...)
	}
	if a.AllowExisting {
		w = append(w, "restoring into an existing repository: refs with the same names will be updated")
	}
	if a.TargetType == engine.TargetProvider {
		if kinds.Has(model.ArtifactSecrets) {
			w = append(w, "secrets cannot be read from the source platform; they will be created with placeholder values (BILGE_PUMP_PLACEHOLDER_<NAME>) that you must replace")
		}
		if kinds.Has(model.ArtifactIssues) || kinds.Has(model.ArtifactPullRequests) || kinds.Has(model.ArtifactWorkItems) {
			w = append(w, "issues, pull requests and work items are recreated by the restoring identity; original authors and dates are kept as attribution notes")
		}
		if !a.Create {
			w = append(w, "the target repository must already exist (repository creation is off)")
		}
	}
	if a.TargetType == engine.TargetGit && a.IncludePullRefs {
		w = append(w, "pull request refs will be pushed as refs/bilge-pump/pull/*")
	}
	if age := now.Sub(a.Snapshot.Time); age > 7*24*time.Hour {
		w = append(w, fmt.Sprintf("the selected snapshot is %d days old", int(age.Hours()/24)))
	}
	if !a.Snapshot.Encrypted {
		w = append(w, "this snapshot is not encrypted at rest")
	}
	return w
}

// UnitChoice groups snapshots of one unit for selection.
type UnitChoice struct {
	UnitKey   string
	Display   string
	Latest    time.Time
	Count     int
	Snapshots []model.SnapshotInfo // newest first
}

// GroupByUnit groups snapshots by unit, newest snapshot first within each
// unit, units sorted by display name.
func GroupByUnit(snaps []model.SnapshotInfo) []UnitChoice {
	by := map[string]*UnitChoice{}
	for _, s := range snaps {
		c, ok := by[s.UnitKey]
		if !ok {
			c = &UnitChoice{UnitKey: s.UnitKey, Display: s.Unit.DisplayName()}
			if c.Display == "" || c.Display == "/" {
				c.Display = s.UnitKey
			}
			by[s.UnitKey] = c
		}
		c.Snapshots = append(c.Snapshots, s)
		c.Count++
		if s.Time.After(c.Latest) {
			c.Latest = s.Time
		}
	}
	out := make([]UnitChoice, 0, len(by))
	for _, c := range by {
		sort.Slice(c.Snapshots, func(i, j int) bool { return c.Snapshots[i].Time.After(c.Snapshots[j].Time) })
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Display == out[j].Display {
			return out[i].UnitKey < out[j].UnitKey
		}
		return out[i].Display < out[j].Display
	})
	return out
}

// SnapshotAt returns the newest snapshot at or before t (snaps newest first).
func SnapshotAt(snaps []model.SnapshotInfo, t time.Time) (model.SnapshotInfo, bool) {
	for _, s := range snaps {
		if !s.Time.After(t) {
			return s, true
		}
	}
	return model.SnapshotInfo{}, false
}
