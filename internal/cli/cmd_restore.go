package cli

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"sigs.k8s.io/yaml"

	"github.com/bogware/bilge-pump/internal/cli/when"
	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/engine"
	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/wizard"
)

// ParseTarget parses a --to value:
//
//	local:PATH
//	git:URL
//	provider:SOURCE/OWNER/NAME   (OWNER may contain "/", e.g. org/project for Azure DevOps)
func ParseTarget(s string) (engine.RestoreTarget, error) {
	kind, rest, ok := strings.Cut(s, ":")
	if !ok || rest == "" {
		return engine.RestoreTarget{}, usagef("invalid --to %q: use local:PATH, git:URL or provider:SOURCE/OWNER/NAME", s)
	}
	switch kind {
	case engine.TargetLocal:
		return engine.RestoreTarget{Type: engine.TargetLocal, Path: rest}, nil
	case engine.TargetGit:
		return engine.RestoreTarget{Type: engine.TargetGit, URL: rest}, nil
	case engine.TargetProvider:
		segs := strings.Split(strings.Trim(rest, "/"), "/")
		if len(segs) < 3 {
			return engine.RestoreTarget{}, usagef("invalid --to %q: provider targets need SOURCE/OWNER/NAME", s)
		}
		for _, sg := range segs {
			if sg == "" {
				return engine.RestoreTarget{}, usagef("invalid --to %q: empty path segment", s)
			}
		}
		return engine.RestoreTarget{
			Type:   engine.TargetProvider,
			Source: segs[0],
			Owner:  strings.Join(segs[1:len(segs)-1], "/"),
			Name:   segs[len(segs)-1],
		}, nil
	default:
		return engine.RestoreTarget{}, usagef("invalid --to %q: unknown target type %q (local, git, provider)", s, kind)
	}
}

// parseKinds parses a comma separated artifact kind list.
func parseKinds(list []string) ([]model.ArtifactKind, error) {
	var out []model.ArtifactKind
	for _, item := range list {
		for _, s := range strings.Split(item, ",") {
			if s = strings.TrimSpace(s); s == "" {
				continue
			}
			k, err := model.ParseArtifactKind(s)
			if err != nil {
				return nil, &usageError{err}
			}
			out = append(out, k)
		}
	}
	return out, nil
}

// loadUserMap reads a YAML/JSON mapping of source users to target users.
func loadUserMap(path string) (map[string]string, error) {
	if path == "" {
		return nil, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading user map: %w", err)
	}
	m := map[string]string{}
	if err := yaml.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("parsing user map %s (expected a flat mapping source: target): %w", path, err)
	}
	return m, nil
}

type restoreFlags struct {
	destination, snapshot, unit, at, to string
	bare, includePull, create, allow    bool
	force, dryRun, notifyUsers          bool
	allowCommitRefs                     bool
	ref, visibility, userMap            string
	kinds                               []string
	gitUser, gitPassword, gitSSHKey     string
}

// buildRestoreRequest converts flags into an engine request.
func buildRestoreRequest(f restoreFlags, now time.Time) (engine.RestoreRequest, error) {
	var req engine.RestoreRequest
	if f.snapshot == "" && f.unit == "" {
		return req, usagef("--snapshot or --unit is required")
	}
	if f.snapshot != "" && (f.unit != "" || f.at != "") {
		return req, usagef("--snapshot cannot be combined with --unit/--at")
	}
	if f.to == "" {
		return req, usagef("--to is required (local:PATH, git:URL or provider:SOURCE/OWNER/NAME)")
	}
	target, err := ParseTarget(f.to)
	if err != nil {
		return req, err
	}
	at, err := when.Parse(f.at, now)
	if err != nil {
		return req, &usageError{err}
	}
	kinds, err := parseKinds(f.kinds)
	if err != nil {
		return req, err
	}
	userMap, err := loadUserMap(f.userMap)
	if err != nil {
		return req, err
	}
	for name, ref := range map[string]string{"--git-password": f.gitPassword, "--git-ssh-key": f.gitSSHKey} {
		if err := config.ValidateSecretRef(config.SecretRef(ref)); err != nil {
			return req, usagef("%s: %v", name, err)
		}
	}
	target.Bare = f.bare
	target.Ref = f.ref
	target.IncludePullRefs = f.includePull
	target.AllowCommitReferences = f.allowCommitRefs
	target.Create = f.create
	target.AllowExisting = f.allow
	target.Visibility = f.visibility
	target.Force = f.force
	target.Username = f.gitUser
	target.Password = config.SecretRef(f.gitPassword)
	target.SSHKey = config.SecretRef(f.gitSSHKey)
	if target.Type != engine.TargetLocal && (f.bare || f.ref != "") {
		return req, usagef("--bare and --ref only apply to local targets")
	}
	if target.Type != engine.TargetProvider && (f.create || f.visibility != "") {
		return req, usagef("--create and --visibility only apply to provider targets")
	}
	if f.visibility != "" && !oneOf(f.visibility, "public", "private", "internal") {
		return req, usagef("--visibility must be public, private or internal")
	}
	req = engine.RestoreRequest{
		Destination: f.destination,
		SnapshotID:  f.snapshot,
		UnitKey:     f.unit,
		At:          at,
		Target:      target,
		Kinds:       kinds,
		UserMap:     userMap,
		NotifyUsers: f.notifyUsers,
		DryRun:      f.dryRun,
	}
	return req, nil
}

func (a *app) restoreCmd() *cobra.Command {
	var f restoreFlags
	cmd := &cobra.Command{
		Use:   "restore",
		Short: "Restore a snapshot to a directory, a git URL or a provider",
		Long: `Restore a snapshot. Run without flags in a terminal for the guided restore wizard.

Targets:
  local:PATH                    a working tree (or --bare mirror) plus metadata
  git:URL                       push all refs to any git server
  provider:SOURCE/OWNER/NAME    create/restore a repository on a configured source,
                                including issues, PRs, wikis, releases and settings

Secrets are restored with placeholder values (BILGE_PUMP_PLACEHOLDER_<NAME>); the
restore report lists every secret that needs its real value.`,
		Example: `  bilge-pump restore
  bilge-pump restore --unit github/github.com/example-org/repo/widgets --to local:./widgets
  bilge-pump restore --unit github/github.com/example-org/repo/widgets --at "2d ago" --to local:./w --bare
  bilge-pump restore --snapshot 20260301T020000Z-1a2b3c4d --to provider:gh-dr/example-org-dr/widgets --create
  bilge-pump restore --snapshot 20260301T020000Z-1a2b3c4d --to git:https://git.example.com/mirror/widgets.git --git-username bot --git-password env:MIRROR_TOKEN`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if f.snapshot == "" && f.unit == "" && f.to == "" && cmd.Flags().NFlag() == 0 && a.interactive() && !a.p.json {
				return a.runRestoreWizard(cmd)
			}
			dest, err := a.destinationName(f.destination)
			if err != nil {
				return err
			}
			f.destination = dest
			req, err := buildRestoreRequest(f, time.Now())
			if err != nil {
				return err
			}
			if req.Target.Type == engine.TargetProvider {
				cfg, _ := a.loadConfig()
				if _, ok := cfg.Source(req.Target.Source); !ok {
					return usagef("unknown source %q in --to", req.Target.Source)
				}
				if !req.DryRun {
					if err := a.confirmTyped(fmt.Sprintf("This restores into %s/%s on source %q and may create repositories, issues and secrets.", req.Target.Owner, req.Target.Name, req.Target.Source), req.Target.Name); err != nil {
						return err
					}
				}
			}
			eng, err := a.engine(ctx)
			if err != nil {
				return err
			}
			res, err := eng.Restore(ctx, req)
			if err != nil {
				return err
			}
			if err := a.renderRestore(res); err != nil {
				return err
			}
			return runExit(res.Status)
		},
	}
	fl := cmd.Flags()
	fl.StringVar(&f.destination, "destination", "", "destination holding the snapshot (default: the only destination)")
	fl.StringVar(&f.snapshot, "snapshot", "", "snapshot ID to restore")
	fl.StringVar(&f.unit, "unit", "", "unit key; restores its newest snapshot (or the newest at/before --at)")
	fl.StringVar(&f.at, "at", "", "point in time for --unit: RFC 3339, YYYY-MM-DD, \"2d ago\"")
	fl.StringVar(&f.to, "to", "", "target: local:PATH | git:URL | provider:SOURCE/OWNER/NAME")
	fl.BoolVar(&f.bare, "bare", false, "local: write a bare mirror instead of a working tree")
	fl.StringVar(&f.ref, "ref", "", "local: ref to check out (default: snapshot HEAD)")
	fl.StringSliceVar(&f.kinds, "kinds", nil, "artifact kinds to restore, comma separated (default: all available)")
	fl.BoolVar(&f.includePull, "include-pull-refs", false, "push refs/pull/* as refs/bilge-pump/pull/*")
	fl.BoolVar(&f.create, "create", false, "provider: create the repository if missing")
	fl.BoolVar(&f.allow, "allow-existing", false, "allow restoring again into a non-empty repository that bilge-pump created earlier (never into one it did not create)")
	fl.BoolVar(&f.allowCommitRefs, "allow-commit-references", false, "git/provider: push history whose commit messages reference issues in other repositories or work items on the target server (the server would link or add events to them; closing keywords can close them)")
	fl.BoolVar(&f.notifyUsers, "notify-users", false, "provider: let the restore notify people (assignments, review requests, mentions); default is a quiet restore")
	fl.StringVar(&f.visibility, "visibility", "", "provider: visibility for created repositories (public, private, internal)")
	fl.StringVar(&f.userMap, "user-map", "", "YAML file mapping source users to target users")
	fl.StringVar(&f.gitUser, "git-username", "", "git: username for the target URL")
	fl.StringVar(&f.gitPassword, "git-password", "", "git: password/token secret reference (e.g. env:TOKEN)")
	fl.StringVar(&f.gitSSHKey, "git-ssh-key", "", "git: SSH private key secret reference (e.g. file:/path/key)")
	fl.BoolVar(&f.force, "force", false, "allow non-fast-forward ref updates on the target")
	fl.BoolVar(&f.dryRun, "dry-run", false, "report what would be restored without changing the target")

	cmd.AddCommand(a.restoreFileCmd())
	return cmd
}

func (a *app) restoreFileCmd() *cobra.Command {
	var dest, snap, ref, path, out string
	cmd := &cobra.Command{
		Use:   "file",
		Short: "Extract a single file at a ref from a snapshot",
		Example: `  bilge-pump restore file --snapshot 20260301T020000Z-1a2b3c4d --ref main --path go.mod -o go.mod
  bilge-pump restore file --snapshot 20260301T020000Z-1a2b3c4d --ref v1.2.0 --path README.md`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if snap == "" || ref == "" || path == "" {
				return usagef("--snapshot, --ref and --path are required")
			}
			d, err := a.destinationName(dest)
			if err != nil {
				return err
			}
			eng, err := a.engine(ctx)
			if err != nil {
				return err
			}
			w := a.io.Out
			var file *os.File
			if out != "" && out != "-" {
				file, err = os.OpenFile(out, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
				if errors.Is(err, os.ErrExist) {
					return fmt.Errorf("%s already exists; refusing to overwrite", out)
				}
				if err != nil {
					return err
				}
				w = file
			}
			err = eng.RestoreFile(ctx, d, snap, ref, path, w)
			if file != nil {
				if cerr := file.Close(); err == nil {
					err = cerr
				}
				if err != nil {
					_ = os.Remove(out)
				}
			}
			return err
		},
	}
	f := cmd.Flags()
	f.StringVar(&dest, "destination", "", "destination holding the snapshot")
	f.StringVar(&snap, "snapshot", "", "snapshot ID")
	f.StringVar(&ref, "ref", "", "branch, tag or commit")
	f.StringVar(&path, "path", "", "file path inside the repository")
	f.StringVarP(&out, "out", "O", "-", "output file (- for stdout)")
	return cmd
}

func (a *app) renderRestore(res *engine.RestoreResult) error {
	if a.p.json {
		return a.p.JSON(res)
	}
	RenderRestoreResult(a.p, res)
	return nil
}

// RenderRestoreResult prints a restore report.
func RenderRestoreResult(p *printer, res *engine.RestoreResult) {
	title := "Restore"
	if res.DryRun {
		title = "Restore plan (dry run)"
	}
	p.Heading(fmt.Sprintf("%s %s: %s", title, res.RunID, p.status(string(res.Status))))
	pairs := [][2]string{
		{"snapshot", res.Snapshot.ID + " (" + formatTime(res.Snapshot.Time) + ")"},
		{"unit", res.Snapshot.Unit.DisplayName()},
		{"target", describeTarget(res.Target)},
		{"duration", humanDuration(res.FinishedAt.Sub(res.StartedAt))},
	}
	if res.Path != "" {
		pairs = append(pairs, [2]string{"path", res.Path})
	}
	if res.TargetURL != "" {
		pairs = append(pairs, [2]string{"url", res.TargetURL})
	}
	if res.RefsPushed > 0 {
		pairs = append(pairs, [2]string{"refs pushed", fmt.Sprint(res.RefsPushed)})
	}
	if res.LFSObjects > 0 {
		pairs = append(pairs, [2]string{"LFS objects", fmt.Sprint(res.LFSObjects)})
	}
	p.KV(pairs)
	if imp := res.Import; imp != nil {
		t := newTable("ARTIFACT", "CREATED", "SKIPPED")
		for _, k := range model.AllArtifacts {
			c, s := imp.Created[k], imp.Skipped[k]
			if c > 0 || s > 0 {
				t.add(string(k), fmt.Sprint(c), fmt.Sprint(s))
			}
		}
		if len(t.rows) > 0 {
			p.Println()
			p.Table(t)
		}
		if len(imp.PlaceholderSecrets) > 0 {
			p.Println()
			p.Heading(p.style(styleWarn, "Secrets restored with placeholder values (set the real values now):"))
			for _, s := range imp.PlaceholderSecrets {
				p.Printf("  - %s\n", s)
			}
		}
		for _, w := range imp.Warnings {
			p.Printf("%s %s\n", p.style(styleWarn, "warning:"), w)
		}
	}
	steps := res.ManualSteps // the engine already includes the import's steps
	if len(steps) > 0 {
		p.Println()
		p.Heading("Manual follow-up steps:")
		for i, s := range steps {
			p.Printf("  %d. %s\n", i+1, s)
		}
	}
	for _, w := range res.Warnings {
		p.Printf("%s %s\n", p.style(styleWarn, "warning:"), w)
	}
	if res.Error != "" {
		p.Printf("%s %s\n", p.style(styleFail, "error:"), res.Error)
	}
}

func describeTarget(t engine.RestoreTarget) string {
	switch t.Type {
	case engine.TargetLocal:
		kind := "working tree"
		if t.Bare {
			kind = "bare mirror"
		}
		return "local " + kind + " " + t.Path
	case engine.TargetGit:
		return "git " + t.URL
	case engine.TargetProvider:
		return fmt.Sprintf("provider %s: %s/%s", t.Source, t.Owner, t.Name)
	}
	return t.Type
}

func (a *app) runRestoreWizard(cmd *cobra.Command) error {
	ctx := cmd.Context()
	eng, err := a.engine(ctx)
	if err != nil {
		return err
	}
	res, err := wizard.RunRestore(ctx, wizard.RestoreOptions{
		Engine: eng,
		Config: a.cfg,
		In:     a.io.In,
		Out:    a.io.Out,
		Render: func(r *engine.RestoreResult) { RenderRestoreResult(a.p, r) },
	})
	if err != nil {
		if errors.Is(err, wizard.ErrAborted) {
			return silentExit(ExitFailure)
		}
		return err
	}
	return runExit(res.Status)
}
