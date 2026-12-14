package wizard

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"charm.land/huh/v2"
	"sigs.k8s.io/yaml"

	"github.com/bogware/bilge-pump/internal/cli/when"
	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/engine"
	"github.com/bogware/bilge-pump/internal/model"
)

// RestoreEngine is the engine surface used by the restore wizard.
type RestoreEngine interface {
	Snapshots(ctx context.Context, destination string, f model.SnapshotFilter) ([]model.SnapshotInfo, error)
	Restore(ctx context.Context, req engine.RestoreRequest) (*engine.RestoreResult, error)
}

// RestoreOptions configure the restore wizard.
type RestoreOptions struct {
	Engine     RestoreEngine
	Config     *config.Config
	In         io.Reader
	Out        io.Writer
	Accessible bool
	// Render prints the final restore result.
	Render func(*engine.RestoreResult)
	// Now is injectable for tests (default time.Now).
	Now func() time.Time
}

// RunRestore guides the operator through selecting a snapshot and a target,
// confirms, runs the restore and renders the result.
func RunRestore(ctx context.Context, opts RestoreOptions) (*engine.RestoreResult, error) {
	if opts.Engine == nil || opts.Config == nil {
		return nil, errors.New("restore wizard needs an engine and configuration")
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	u := newUI(ctx, opts.In, opts.Out, opts.Accessible)
	cfg := opts.Config
	if len(cfg.Destinations) == 0 {
		return nil, errors.New("no destinations configured")
	}
	u.note("Restore wizard", "Pick a backup, pick where it goes, review, confirm. Nothing changes until you confirm.")

	var a RestoreAnswers
	a.Destination = cfg.Destinations[0].Name
	if len(cfg.Destinations) > 1 {
		var opts []huh.Option[string]
		for _, d := range cfg.Destinations {
			opts = append(opts, huh.NewOption(fmt.Sprintf("%s (%s on %s)", d.Name, d.Format, d.Storage.Type), d.Name))
		}
		if err := u.run(huh.NewGroup(huh.NewSelect[string]().Title("Restore from which destination?").Options(opts...).Value(&a.Destination))); err != nil {
			return nil, err
		}
	}
	snaps, err := opts.Engine.Snapshots(ctx, a.Destination, model.SnapshotFilter{})
	if err != nil {
		return nil, fmt.Errorf("listing snapshots: %w", err)
	}
	units := GroupByUnit(snaps)
	if len(units) == 0 {
		return nil, fmt.Errorf("destination %s has no snapshots", a.Destination)
	}

	unitIdx := 0
	var unitOpts []huh.Option[int]
	for i, c := range units {
		unitOpts = append(unitOpts, huh.NewOption(fmt.Sprintf("%s  (%d snapshots, latest %s)", c.Display, c.Count, c.Latest.Local().Format("2006-01-02 15:04")), i))
	}
	if err := u.run(huh.NewGroup(huh.NewSelect[int]().Title("Which repository or unit? (type / to filter)").Options(unitOpts...).Filtering(true).Height(15).Value(&unitIdx))); err != nil {
		return nil, err
	}
	unit := units[unitIdx]

	const pointInTime = -1
	snapIdx := 0
	var snapOpts []huh.Option[int]
	for i, s := range unit.Snapshots {
		label := fmt.Sprintf("%s  %s", s.Time.Local().Format("2006-01-02 15:04:05"), s.ID)
		if s.LegalHold {
			label += "  [legal hold]"
		}
		if t := s.Tags[model.TagTrigger]; t != "" && t != engine.TriggerSchedule {
			label += "  (" + t + ")"
		}
		snapOpts = append(snapOpts, huh.NewOption(label, i))
	}
	snapOpts = append(snapOpts, huh.NewOption("Point in time... (enter a date/time)", pointInTime))
	if err := u.run(huh.NewGroup(huh.NewSelect[int]().Title("Which snapshot?").Options(snapOpts...).Height(12).Value(&snapIdx))); err != nil {
		return nil, err
	}
	if snapIdx == pointInTime {
		var at string
		if err := u.run(huh.NewGroup(huh.NewInput().Title("Restore the state as of").Placeholder("2026-03-01 14:00, yesterday, 3d ago").Value(&at).Validate(func(s string) error {
			t, err := when.Parse(s, opts.Now())
			if err != nil {
				return err
			}
			if _, ok := SnapshotAt(unit.Snapshots, t); !ok {
				return errors.New("no snapshot exists at or before that time")
			}
			return nil
		}))); err != nil {
			return nil, err
		}
		t, _ := when.Parse(at, opts.Now())
		a.Snapshot, _ = SnapshotAt(unit.Snapshots, t)
	} else {
		a.Snapshot = unit.Snapshots[snapIdx]
	}

	if err := askTarget(u, cfg, unit, &a); err != nil {
		return nil, err
	}

	avail := AvailableKinds(a.Snapshot, a.TargetType)
	if len(avail) > 1 {
		var chosen []string
		var kopts []huh.Option[string]
		for _, k := range avail {
			label := string(k)
			if n := a.Snapshot.ArtifactCounts[k]; n > 0 {
				label = fmt.Sprintf("%s (%d)", k, n)
			}
			kopts = append(kopts, huh.NewOption(label, string(k)).Selected(true))
			chosen = append(chosen, string(k))
		}
		if err := u.run(huh.NewGroup(huh.NewMultiSelect[string]().Title("What should be restored?").Options(kopts...).Value(&chosen).Validate(func(v []string) error {
			if len(v) == 0 {
				return errors.New("select at least one kind")
			}
			return nil
		}))); err != nil {
			return nil, err
		}
		if len(chosen) != len(avail) {
			for _, c := range chosen {
				a.Kinds = append(a.Kinds, model.ArtifactKind(c))
			}
		}
	}

	if a.TargetType == engine.TargetProvider {
		var mapFile string
		if err := u.run(huh.NewGroup(huh.NewInput().Title("User mapping file (optional)").Description("YAML mapping of source users to target users, e.g. `octo-user: example-user`.").Value(&mapFile).Validate(func(s string) error {
			if strings.TrimSpace(s) == "" {
				return nil
			}
			_, err := loadUserMapFile(s)
			return err
		}))); err != nil {
			return nil, err
		}
		if m, err := loadUserMapFile(mapFile); err == nil {
			a.UserMap = m
		}
	}

	req, err := BuildRestoreRequest(a)
	if err != nil {
		return nil, err
	}
	summary := restoreSummary(a)
	warnings := RestoreWarnings(a, opts.Now())
	if len(warnings) > 0 {
		summary += "\n\nWarnings:\n  - " + strings.Join(warnings, "\n  - ")
	}
	u.note("Review", summary)

	mode := "run"
	if err := u.run(huh.NewGroup(huh.NewSelect[string]().Title("Proceed?").Options(
		huh.NewOption("Restore now", "run"),
		huh.NewOption("Dry run first (show what would happen)", "dry"),
		huh.NewOption("Cancel", "cancel"),
	).Value(&mode))); err != nil {
		return nil, err
	}
	switch mode {
	case "cancel":
		return nil, ErrAborted
	case "dry":
		req.DryRun = true
	}
	if a.TargetType == engine.TargetProvider && !req.DryRun {
		var typed string
		if err := u.run(huh.NewGroup(huh.NewInput().Title(fmt.Sprintf("Type the repository name %q to confirm the restore into %s", a.Name, a.Source)).Value(&typed).Validate(func(s string) error {
			if strings.TrimSpace(s) != a.Name {
				return errors.New("does not match")
			}
			return nil
		}))); err != nil {
			return nil, err
		}
	}
	res, err := opts.Engine.Restore(ctx, req)
	if err != nil {
		return nil, err
	}
	if opts.Render != nil {
		opts.Render(res)
	}
	return res, nil
}

func askTarget(u *ui, cfg *config.Config, unit UnitChoice, a *RestoreAnswers) error {
	a.TargetType = engine.TargetLocal
	name := unit.Snapshots[0].Unit.Name
	if name == "" {
		name = "restore"
	}
	a.Path = "./" + name
	a.Name = name
	if err := u.run(huh.NewGroup(huh.NewSelect[string]().Title("Restore to").Options(
		huh.NewOption("A local directory (working tree or bare mirror, plus metadata)", engine.TargetLocal),
		huh.NewOption("A git URL (push all refs to any git server)", engine.TargetGit),
		huh.NewOption("A configured platform (create the repo; restore issues, PRs, wiki, releases, settings)", engine.TargetProvider),
	).Value(&a.TargetType))); err != nil {
		return err
	}
	var err error
	switch a.TargetType {
	case engine.TargetLocal:
		err = u.run(huh.NewGroup(
			huh.NewInput().Title("Directory").Value(&a.Path).Validate(func(s string) error {
				if strings.TrimSpace(s) == "" {
					return errors.New("a directory is required")
				}
				if entries, err := os.ReadDir(s); err == nil && len(entries) > 0 {
					return errors.New("directory exists and is not empty")
				}
				return nil
			}),
			huh.NewConfirm().Title("Bare mirror instead of a working tree?").Value(&a.Bare),
			huh.NewInput().Title("Ref to check out (empty = default branch)").Value(&a.Ref),
		))
	case engine.TargetGit:
		if err = u.run(huh.NewGroup(
			huh.NewInput().Title("Target git URL").Placeholder("https://git.example.com/team/repo.git").Value(&a.URL).Validate(func(s string) error {
				if strings.TrimSpace(s) == "" {
					return errors.New("a URL is required")
				}
				return nil
			}),
			huh.NewInput().Title("Username (optional)").Value(&a.GitUsername),
			huh.NewConfirm().Title("Also push pull request refs (as refs/bilge-pump/pull/*)?").Value(&a.IncludePullRefs),
			huh.NewConfirm().Title("Allow pushing into a non-empty repository?").Value(&a.AllowExisting),
		)); err != nil {
			return err
		}
		a.GitPassword, err = askSecretRef(u, "Password / token reference (optional, e.g. env:GIT_TOKEN)")
		if err == nil && (strings.HasPrefix(a.URL, "ssh") || strings.HasPrefix(a.URL, "git@")) {
			a.GitSSHKey, err = askSecretRef(u, "SSH key reference (optional, e.g. file:/home/me/.ssh/id_ed25519)")
		}
	case engine.TargetProvider:
		var srcOpts []huh.Option[string]
		names := make([]string, 0, len(cfg.Sources))
		for _, s := range cfg.Sources {
			if s.Type == "github" || s.Type == "azuredevops" {
				names = append(names, s.Name)
			}
		}
		sort.Strings(names)
		if len(names) == 0 {
			return errors.New("no GitHub or Azure DevOps sources are configured to restore into")
		}
		for _, n := range names {
			srcOpts = append(srcOpts, huh.NewOption(n, n))
		}
		a.Source = names[0]
		a.Owner = unit.Snapshots[0].Unit.Owner
		a.Create = true
		a.Visibility = "private"
		err = u.run(huh.NewGroup(
			huh.NewSelect[string]().Title("Target source").Options(srcOpts...).Value(&a.Source),
			huh.NewInput().Title("Owner (organization/user; Azure DevOps: organization/project)").Value(&a.Owner).Validate(func(s string) error {
				if strings.TrimSpace(s) == "" {
					return errors.New("an owner is required")
				}
				return nil
			}),
			huh.NewInput().Title("Repository name").Value(&a.Name).Validate(func(s string) error {
				if strings.TrimSpace(s) == "" {
					return errors.New("a name is required")
				}
				return nil
			}),
			huh.NewConfirm().Title("Create the repository if it does not exist?").Value(&a.Create),
			huh.NewSelect[string]().Title("Visibility for a new repository").Options(huh.NewOption("private", "private"), huh.NewOption("internal", "internal"), huh.NewOption("public", "public")).Value(&a.Visibility),
			huh.NewConfirm().Title("Allow restoring into an existing, non-empty repository?").Value(&a.AllowExisting),
			huh.NewConfirm().Title("Also push pull request refs (as refs/bilge-pump/pull/*)?").Value(&a.IncludePullRefs),
		))
	}
	return err
}

func askSecretRef(u *ui, title string) (SecretAnswer, error) {
	var ref string
	if err := u.run(huh.NewGroup(huh.NewInput().Title(title).Value(&ref).Validate(func(s string) error {
		return config.ValidateSecretRef(config.SecretRef(strings.TrimSpace(s)))
	}))); err != nil {
		return SecretAnswer{}, err
	}
	kind, val, _ := strings.Cut(strings.TrimSpace(ref), ":")
	return SecretAnswer{Kind: kind, Value: val}, nil
}

func loadUserMapFile(path string) (map[string]string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	m := map[string]string{}
	if err := yaml.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("expected a flat YAML mapping: %w", err)
	}
	return m, nil
}

func restoreSummary(a RestoreAnswers) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Snapshot:    %s (%s)\n", a.Snapshot.ID, a.Snapshot.Time.Local().Format("2006-01-02 15:04:05"))
	fmt.Fprintf(&b, "Unit:        %s\n", a.Snapshot.UnitKey)
	fmt.Fprintf(&b, "Destination: %s\n", a.Destination)
	switch a.TargetType {
	case engine.TargetLocal:
		kind := "working tree"
		if a.Bare {
			kind = "bare mirror"
		}
		fmt.Fprintf(&b, "Target:      local %s at %s", kind, a.Path)
	case engine.TargetGit:
		fmt.Fprintf(&b, "Target:      git push to %s", a.URL)
	case engine.TargetProvider:
		fmt.Fprintf(&b, "Target:      %s: %s/%s (create: %v)", a.Source, a.Owner, a.Name, a.Create)
	}
	kinds := "everything available"
	if len(a.Kinds) > 0 {
		var ks []string
		for _, k := range a.Kinds {
			ks = append(ks, string(k))
		}
		kinds = strings.Join(ks, ", ")
	}
	fmt.Fprintf(&b, "\nArtifacts:   %s", kinds)
	return b.String()
}
