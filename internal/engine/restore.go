package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/bogware/bilge-pump/internal/gitx"
	"github.com/bogware/bilge-pump/internal/guard"
	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/notify"
	"github.com/bogware/bilge-pump/internal/provider"
	"github.com/bogware/bilge-pump/internal/redact"
)

var gitKinds = map[model.ArtifactKind]bool{model.ArtifactGit: true, model.ArtifactPullRefs: true, model.ArtifactLFS: true, model.ArtifactWiki: true}

func (e *Engine) restore(ctx context.Context, req RestoreRequest) (res *RestoreResult, err error) {
	start := nowUTC()
	runID := req.RunID
	if runID == "" {
		runID = model.NewID(start)
	}
	res = &RestoreResult{RunID: runID, Target: req.Target, Status: StatusRunning, DryRun: req.DryRun, StartedAt: start}
	defer func() {
		res.FinishedAt = nowUTC()
		if err != nil {
			res.Status = StatusFailed
			res.Error = redact.Error(err)
		}
		e.emit(Event{Type: EvRestoreDone, RunID: runID, UnitKey: res.Snapshot.UnitKey, Destination: req.Destination, Level: levelFor(res.Status),
			Message: fmt.Sprintf("restore %s: %s", runID, res.Status), Fields: map[string]any{"status": string(res.Status)}})
		e.notifyRestore(context.WithoutCancel(ctx), res)
		// Errors are reported in the result; only programming/config errors
		// before anything started are returned as err.
	}()

	// Restores may create resources and write to what they created, never
	// to anything else (see internal/guard).
	g := guard.New(guard.Write, e.ledger, runID)
	ctx = guard.WithGuard(ctx, g)

	d, err := e.destination(ctx, req.Destination)
	if err != nil {
		return res, err
	}
	snap, err := e.findSnapshot(ctx, d, req.SnapshotID, req.UnitKey, req.At)
	if err != nil {
		return res, err
	}
	res.Snapshot = snap
	if req.Target.Type != TargetLocal {
		if err := e.protectDestinationUnits(ctx, g, d, snap); err != nil {
			return res, err
		}
	}
	// Refuse a git target that is (inside) a backup source before
	// downloading anything; the push itself is checked again later.
	if req.Target.Type == TargetGit && req.Target.URL != "" && !g.OwnsURL(req.Target.URL) {
		if err := g.CheckCreate(guard.Resource{Provider: "git", Kind: guard.KindRemote, URLs: []string{req.Target.URL}}); err != nil {
			return res, err
		}
	}
	e.emit(Event{Type: EvRestoreStart, RunID: runID, UnitKey: snap.UnitKey, Destination: req.Destination,
		Message: fmt.Sprintf("restoring snapshot %s of %s (%s) to %s", snap.ID, snap.UnitKey, snap.Time.Format(time.RFC3339), describeTarget(req.Target))})

	var kinds model.ArtifactSet
	if len(req.Kinds) > 0 {
		kinds = model.NewArtifactSet(req.Kinds...)
		if kinds.Has(model.ArtifactLFS) || kinds.Has(model.ArtifactPullRefs) {
			kinds[model.ArtifactGit] = true
		}
	}

	work, err := e.tempDir("restore-")
	if err != nil {
		return res, err
	}
	defer os.RemoveAll(work)
	wsDir := filepath.Join(work, "ws")
	e.emit(Event{Type: EvRestorePhase, RunID: runID, Message: "materializing snapshot", Fields: map[string]any{"phase": "materialize"}})
	if err := d.format.Materialize(ctx, snap.ID, wsDir, kinds); err != nil {
		return res, fmt.Errorf("materializing snapshot: %w", err)
	}
	m, err := model.ReadManifest(wsDir)
	if err != nil {
		return res, fmt.Errorf("reading snapshot manifest: %w", err)
	}
	if err := g.Protect(false, guard.FromUnit(m.Unit)); err != nil { // includes clone URLs
		return res, err
	}
	if kinds == nil {
		kinds = model.ArtifactSet{}
		for _, a := range m.Artifacts {
			kinds[a.Kind] = true
		}
		if len(m.Refs) > 0 {
			kinds[model.ArtifactGit] = true
		}
	}

	switch req.Target.Type {
	case TargetLocal:
		err = e.restoreLocal(ctx, req, wsDir, m, res)
	case TargetGit:
		err = e.restoreGit(ctx, req, wsDir, m, kinds, res)
	case TargetProvider:
		err = e.restoreProvider(ctx, req, wsDir, m, kinds, res)
	default:
		err = fmt.Errorf("unknown restore target type %q (local, git, provider)", req.Target.Type)
	}
	if err != nil {
		return res, err
	}
	res.Status = StatusSuccess
	if len(res.Warnings) > 0 || (res.Import != nil && len(res.Import.Warnings) > 0) {
		res.Status = StatusPartial
	}
	return res, nil
}

func levelFor(s Status) string {
	switch s {
	case StatusSuccess:
		return "info"
	case StatusPartial:
		return "warn"
	default:
		return "error"
	}
}

func describeTarget(t RestoreTarget) string {
	switch t.Type {
	case TargetLocal:
		return "local path " + t.Path
	case TargetGit:
		return "git remote " + redact.URL(t.URL)
	case TargetProvider:
		return fmt.Sprintf("source %s as %s/%s", t.Source, t.Owner, t.Name)
	}
	return t.Type
}

func (e *Engine) notifyRestore(ctx context.Context, res *RestoreResult) {
	if e.notifier == nil || res.DryRun {
		return
	}
	// Restores notify every notifier of policies that wrote to the destination.
	var names []string
	seen := map[string]bool{}
	for _, p := range e.cfg.Policies {
		for _, d := range p.Destinations {
			if d == res.Snapshot.Destination || res.Snapshot.Destination == "" {
				for _, n := range p.Notifications {
					if !seen[n] {
						seen[n] = true
						names = append(names, n)
					}
				}
			}
		}
	}
	ev := notify.Event{Time: res.FinishedAt, RunID: res.RunID, Severity: "info", Type: notify.EventRestoreSuccess,
		Title:   "bilge-pump: restore of " + res.Snapshot.UnitKey + " " + string(res.Status),
		Summary: fmt.Sprintf("Snapshot %s restored to %s.", res.Snapshot.ID, describeTarget(res.Target)),
		Facts:   []notify.Fact{{Name: "Snapshot time", Value: res.Snapshot.Time.Format(time.RFC3339)}}}
	if res.Status == StatusFailed {
		ev.Type, ev.Severity = notify.EventRestoreFailure, "error"
		ev.Failures = []string{res.Error}
	}
	e.dispatch(ctx, names, ev)
}

// restoreLocal writes either the complete workspace (bare) or a working tree.
//
// Bare: <path>/ receives repo.git, wiki.git, lfs/, metadata/, manifest.json.
// Working tree: <path>/ is a checkout of the repository; wiki, metadata and
// the manifest are written next to it in <path>.bilge-pump/.
func (e *Engine) restoreLocal(ctx context.Context, req RestoreRequest, ws string, m *model.UnitManifest, res *RestoreResult) error {
	t := req.Target
	if t.Path == "" {
		return errors.New("local restore needs a target path")
	}
	dst, err := filepath.Abs(t.Path)
	if err != nil {
		return err
	}
	if err := ensureEmptyDir(dst); err != nil {
		return err
	}
	res.Path = dst
	if req.DryRun {
		return nil
	}
	if t.Bare {
		return copyTree(ws, dst)
	}
	repoDir := filepath.Join(ws, model.WorkspaceRepoDir)
	extras := dst + ".bilge-pump"
	if err := ensureEmptyDir(extras); err != nil {
		return err
	}
	if _, err := os.Stat(repoDir); err == nil && len(m.Refs) > 0 {
		e.emit(Event{Type: EvRestorePhase, RunID: res.RunID, Message: "checking out working tree", Fields: map[string]any{"phase": "checkout"}})
		rev := t.Ref
		if rev == "" {
			rev = m.HeadRef
		}
		if err := e.git.Checkout(ctx, repoDir, dst, rev); err != nil {
			return fmt.Errorf("checkout: %w", err)
		}
		lfsDir := filepath.Join(ws, model.WorkspaceLFSDir)
		if _, err := os.Stat(lfsDir); err == nil {
			if err := e.git.LFSCheckout(ctx, dst, lfsDir); err != nil {
				res.Warnings = append(res.Warnings, "LFS files were not populated: "+redact.Error(err))
				res.ManualSteps = append(res.ManualSteps, fmt.Sprintf("LFS objects are in %s; run `git -c lfs.storage=%s lfs checkout` inside %s", filepath.Join(extras, "lfs"), filepath.Join(extras, "lfs"), dst))
			}
		}
	} else if err := os.MkdirAll(dst, 0o700); err != nil {
		return err
	}
	for _, name := range []string{model.WorkspaceWikiDir, model.WorkspaceLFSDir, model.WorkspaceMetadataDir, model.WorkspaceManifest} {
		src := filepath.Join(ws, name)
		if _, err := os.Stat(src); err != nil {
			continue
		}
		if err := copyTree(src, filepath.Join(extras, name)); err != nil {
			return err
		}
	}
	return nil
}

func pushOptions(creds gitx.Credentials, includePull, force bool) gitx.PushOptions {
	o := gitx.PushOptions{Credentials: creds, RefPrefixes: []string{"refs/heads/", "refs/tags/", "refs/notes/"}, Force: force}
	if includePull {
		o.RefPrefixes = append(o.RefPrefixes, "refs/pull/")
		o.Rename = map[string]string{"refs/pull/": "refs/bilge-pump/pull/"}
	}
	return o
}

func (e *Engine) restoreGit(ctx context.Context, req RestoreRequest, ws string, m *model.UnitManifest, kinds model.ArtifactSet, res *RestoreResult) error {
	t := req.Target
	if t.URL == "" {
		return errors.New("git restore needs a target URL")
	}
	creds, err := e.targetCredentials(ctx, t)
	if err != nil {
		return err
	}
	res.TargetURL = redact.URL(t.URL)
	// A plain git push cannot turn Azure Repos commit mention linking off.
	if scan := e.commitRefScanner(t.URL, false); scan != nil {
		if err := e.checkCommitReferences(ctx, req, ws, m, kinds, scan, "", res); err != nil {
			return err
		}
	}
	if !req.DryRun {
		if err := e.claimGitTarget(ctx, t.URL, creds); err != nil {
			return err
		}
	}
	if err := e.pushWorkspace(ctx, req, ws, m, kinds, t.URL, "", creds, res); err != nil {
		return err
	}
	// A push cannot set a remote's default branch; servers usually pick
	// main, master or the first branch pushed.
	if branch := pushedHead(m, kinds); branch != "" && branch != "main" && branch != "master" && !req.DryRun {
		res.ManualSteps = append(res.ManualSteps, fmt.Sprintf("Set the default branch of the restored repository to %s.", branch))
	}
	return nil
}

// claimGitTarget makes sure a plain git remote may receive a restore (see
// guard.ClaimRemote); --force never overrides this.
func (e *Engine) claimGitTarget(ctx context.Context, url string, creds gitx.Credentials) error {
	lister, _ := e.git.(gitx.RemoteLister)
	return guard.ClaimRemote(ctx, lister, url, creds)
}

// protectDestinationUnits protects, for this run, the source of the
// snapshot being restored and every unit backed up to the destination: they
// are the inputs bilge-pump must never write to. This works even on a fresh
// disaster-recovery host whose ledger has no history.
func (e *Engine) protectDestinationUnits(ctx context.Context, g *guard.Guard, d *destination, snap model.SnapshotInfo) error {
	rs := e.configuredScopes()
	add := func(u model.Unit) { rs = append(rs, e.unitScopes(u)...) }
	add(snap.Unit)
	all, err := d.format.List(ctx, model.SnapshotFilter{})
	if err != nil {
		return fmt.Errorf("listing backed-up units to protect them: %w", err)
	}
	seen := map[string]bool{}
	for _, s := range all {
		if !seen[s.UnitKey] {
			seen[s.UnitKey] = true
			add(s.Unit)
		}
	}
	return g.Protect(false, rs...)
}

func (e *Engine) targetCredentials(ctx context.Context, t RestoreTarget) (gitx.Credentials, error) {
	var c gitx.Credentials
	c.Username = t.Username
	pw, err := e.secrets.Resolve(ctx, t.Password)
	if err != nil {
		return c, err
	}
	c.Password = pw
	key, err := e.secrets.Resolve(ctx, t.SSHKey)
	if err != nil {
		return c, err
	}
	if key != "" {
		c.SSHKey = []byte(key)
	}
	return c, nil
}

func (e *Engine) pushWorkspace(ctx context.Context, req RestoreRequest, ws string, m *model.UnitManifest, kinds model.ArtifactSet, url, wikiURL string, creds gitx.Credentials, res *RestoreResult) error {
	repoDir := filepath.Join(ws, model.WorkspaceRepoDir)
	if !kinds.Has(model.ArtifactGit) || len(m.Refs) == 0 {
		return nil
	}
	if _, err := os.Stat(repoDir); err != nil {
		return fmt.Errorf("snapshot has no git data: %w", err)
	}
	for ref := range m.Refs {
		if strings.HasPrefix(ref, "refs/heads/") || strings.HasPrefix(ref, "refs/tags/") || strings.HasPrefix(ref, "refs/notes/") ||
			(req.Target.IncludePullRefs && strings.HasPrefix(ref, "refs/pull/")) {
			res.RefsPushed++
		}
	}
	if req.DryRun {
		return nil
	}
	e.emit(Event{Type: EvRestorePhase, RunID: res.RunID, Message: fmt.Sprintf("pushing %d refs", res.RefsPushed), Fields: map[string]any{"phase": "push"}})
	if err := e.git.Push(ctx, repoDir, url, pushOptions(creds, req.Target.IncludePullRefs, req.Target.Force)); err != nil {
		if hint := pushRefusalHint(err); hint != "" {
			return fmt.Errorf("pushing git data: %w\n%s", err, hint)
		}
		return fmt.Errorf("pushing git data: %w", err)
	}
	lfsDir := filepath.Join(ws, model.WorkspaceLFSDir)
	if _, err := os.Stat(lfsDir); err == nil && kinds.Has(model.ArtifactLFS) {
		if !e.git.Capabilities().LFS {
			res.Warnings = append(res.Warnings, "snapshot contains LFS objects but git-lfs is not available; LFS content was not pushed")
		} else {
			e.emit(Event{Type: EvRestorePhase, RunID: res.RunID, Message: "pushing LFS objects", Fields: map[string]any{"phase": "lfs"}})
			if err := e.git.LFSPushAll(ctx, repoDir, url, lfsDir, creds); err != nil {
				res.Warnings = append(res.Warnings, "LFS push failed: "+redact.Error(err))
			} else {
				res.LFSObjects = m.LFSObjects
			}
		}
	}
	wikiDir := filepath.Join(ws, model.WorkspaceWikiDir)
	if _, err := os.Stat(wikiDir); err == nil && kinds.Has(model.ArtifactWiki) {
		if wikiURL == "" {
			res.Warnings = append(res.Warnings, "snapshot contains a wiki but the target has no wiki URL; wiki was not restored")
		} else {
			e.emit(Event{Type: EvRestorePhase, RunID: res.RunID, Message: "pushing wiki", Fields: map[string]any{"phase": "wiki"}})
			if err := e.git.Push(ctx, wikiDir, wikiURL, gitx.PushOptions{Credentials: creds, RefPrefixes: []string{"refs/heads/"}, Force: req.Target.Force}); err != nil {
				res.Warnings = append(res.Warnings, "wiki push failed: "+redact.Error(err))
				res.ManualSteps = append(res.ManualSteps, "initialize the wiki on the target (create one page in the UI) and re-run the restore with --kinds wiki")
			}
		}
	}
	return nil
}

func (e *Engine) restoreProvider(ctx context.Context, req RestoreRequest, ws string, m *model.UnitManifest, kinds model.ArtifactSet, res *RestoreResult) error {
	t := req.Target
	if t.Source == "" || t.Owner == "" {
		return errors.New("provider restore needs a source and an owner")
	}
	p, err := e.provider(ctx, t.Source)
	if err != nil {
		return err
	}
	caps := p.Capabilities()
	var target model.Unit
	switch m.Unit.Type {
	case model.UnitOrg:
		owner := t.Owner
		pe, projects := p.(projectEnsurer)
		if projects && strings.Contains(m.Unit.Owner, "/") && !strings.Contains(owner, "/") && t.Name != "" {
			// A project-level unit (Azure DevOps) restores into ORG/PROJECT:
			// provider:SOURCE/ORG/PROJECT gives the project as the name.
			owner += "/" + t.Name
		}
		target = model.Unit{Type: model.UnitOrg, Provider: p.Kind(), Source: t.Source, Owner: owner}
		// Providers whose org-level units live in projects (Azure DevOps)
		// create the target project, so project-level artifacts land in a
		// project bilge-pump owns.
		if projects && !req.DryRun {
			e.emit(Event{Type: EvRestorePhase, RunID: res.RunID, Message: "preparing project " + owner, Fields: map[string]any{"phase": "ensure-project"}})
			if target, err = pe.EnsureProject(ctx, owner, t.Create, m); err != nil {
				return fmt.Errorf("preparing target project: %w", err)
			}
		}
	default:
		name := t.Name
		if name == "" {
			name = m.Unit.Name
		}
		var scan func(string) []string
		if rs, ok := p.(commitReferenceScanner); ok {
			scan = func(msg string) []string { return rs.ForeignReferences(t.Owner, name, msg) }
		}
		// Providers that turn commit links off on the target are checked
		// once the target is prepared, and only if that failed.
		ld, late := p.(provider.CommitLinkDisabler)
		late = late && ld.DisablesCommitLinks()
		if scan != nil && (!late || req.DryRun) {
			note := ""
			if late {
				note = "; the restore turns off commit mention linking on the target repository before pushing, and refuses to push if it cannot"
			}
			if err := e.checkCommitReferences(ctx, req, ws, m, kinds, scan, note, res); err != nil {
				return err
			}
		}
		if req.DryRun {
			e.checkPrivateEmails(ctx, p, t.Owner, ws, m, kinds, res)
			target = model.Unit{Type: m.Unit.Type, Provider: p.Kind(), Source: t.Source, Owner: t.Owner, Name: name}
		} else {
			e.emit(Event{Type: EvRestorePhase, RunID: res.RunID, Message: fmt.Sprintf("preparing repository %s/%s", t.Owner, name), Fields: map[string]any{"phase": "ensure-repo"}})
			target, err = p.EnsureRepo(ctx, provider.RepoTarget{Owner: t.Owner, Name: name, Visibility: t.Visibility, Create: t.Create, AllowExisting: t.AllowExisting}, m)
			if err != nil {
				return fmt.Errorf("preparing target repository: %w", err)
			}
			if check, note := lateCommitCheck(target); scan != nil && late && check {
				if err := e.checkCommitReferences(ctx, req, ws, m, kinds, scan, note, res); err != nil {
					if !t.AllowExisting {
						return fmt.Errorf("%w\nThe target repository %s/%s exists now; turn off commit mention linking and resolution in its settings, then re-run the restore with --allow-existing", err, t.Owner, name)
					}
					return err
				}
			}
		}
		if target.Repo != nil {
			res.TargetURL = target.Repo.WebURL
			if target.Repo.Extra["requiresForcePush"] == "true" {
				// e.g. new gists are created with a placeholder commit that
				// the restored history must replace.
				req.Target.Force = true
			}
			creds, err := p.GitCredentials(ctx, target)
			if err != nil {
				return err
			}
			if err := e.pushWorkspace(ctx, req, ws, m, kinds, target.Repo.CloneURL, target.Repo.WikiURL, creds, res); err != nil {
				if !req.DryRun && !t.AllowExisting {
					return fmt.Errorf("%w\nThe target repository %s/%s exists now; once the problem is fixed, re-run the restore with --allow-existing to continue into it", err, t.Owner, name)
				}
				return err
			}
			if branch := pushedHead(m, kinds); branch != "" && !req.DryRun {
				if ds, ok := p.(provider.DefaultBranchSetter); ok {
					if err := ds.SetDefaultBranch(ctx, target, m.HeadRef); err != nil {
						res.ManualSteps = append(res.ManualSteps, fmt.Sprintf("Set the default branch of %s/%s to %s (setting it automatically failed: %v).", t.Owner, name, branch, redact.Error(err)))
					}
				} else {
					res.ManualSteps = append(res.ManualSteps, fmt.Sprintf("Make sure the default branch of %s/%s is %s.", t.Owner, name, branch))
				}
			}
		} else if !req.DryRun {
			return errors.New("provider did not return clone URLs for the target repository")
		}
	}

	meta := model.ArtifactSet{}
	var unsupported []string
	for k := range kinds {
		if gitKinds[k] {
			continue
		}
		if caps.Restore.Has(k) {
			meta[k] = true
		} else if _, ok := m.Artifact(k); ok {
			unsupported = append(unsupported, string(k))
		}
	}
	if len(unsupported) > 0 {
		slices.Sort(unsupported)
		res.Warnings = append(res.Warnings, fmt.Sprintf("skipped, because %s cannot restore them: %s", p.Kind(), strings.Join(unsupported, ", ")))
	}
	if len(meta) == 0 {
		return nil
	}
	e.emit(Event{Type: EvRestorePhase, RunID: res.RunID, Message: "importing metadata", Fields: map[string]any{"phase": "metadata"}})
	rep, err := p.Import(ctx, target, meta, provider.NewWorkspaceReader(ws), provider.ImportOptions{
		UserMap: req.UserMap, Attribution: true, DryRun: req.DryRun, SourceUnit: m.Unit, NotifyUsers: req.NotifyUsers,
	})
	res.Import = rep
	if rep != nil {
		res.ManualSteps = append(res.ManualSteps, rep.ManualSteps...)
		for _, s := range rep.PlaceholderSecrets {
			res.ManualSteps = append(res.ManualSteps, "set the real value of placeholder secret "+s)
		}
	}
	if err != nil {
		return fmt.Errorf("importing metadata: %w", err)
	}
	return nil
}

func (e *Engine) restoreFile(ctx context.Context, destination, snapshotID, ref, path string, w io.Writer) error {
	d, err := e.destination(ctx, destination)
	if err != nil {
		return err
	}
	work, err := e.tempDir("restore-file-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	ws := filepath.Join(work, "ws")
	if err := d.format.Materialize(ctx, snapshotID, ws, model.NewArtifactSet(model.ArtifactGit)); err != nil {
		return fmt.Errorf("materializing snapshot: %w", err)
	}
	if ref == "" {
		ref = "HEAD"
	}
	return e.git.CatFile(ctx, filepath.Join(ws, model.WorkspaceRepoDir), ref, path, w)
}

// ensureEmptyDir fails if path exists and is a non-empty directory or a file.
func ensureEmptyDir(path string) error {
	fi, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s exists and is not a directory", path)
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return err
	}
	if len(entries) > 0 {
		return fmt.Errorf("%s is not empty; choose an empty or new directory", path)
	}
	return nil
}

// copyTree copies a file or directory tree.
func copyTree(src, dst string) error {
	return filepath.Walk(src, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return err
		}
		in, err := os.Open(p) //nolint:gosec // p comes from walking bilge-pump's own private workspace; symlinks are skipped above
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm()|0o600)
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			out.Close()
			return err
		}
		return out.Close()
	})
}

// projectEnsurer is implemented by providers that can create the project an
// org-level unit is restored into (Azure DevOps).
type projectEnsurer interface {
	EnsureProject(ctx context.Context, owner string, create bool, source *model.UnitManifest) (model.Unit, error)
}

// commitReferenceScanner is implemented by providers whose servers act on
// references in pushed commit messages: GitHub adds "referenced this issue"
// events to issues in other repositories and closes them on keywords such
// as "fixes"; Azure Repos links and resolves the work items of the target
// organization that "#12" names. ForeignReferences lists the references in
// message that point outside owner/name.
type commitReferenceScanner interface {
	ForeignReferences(owner, name, message string) []string
}

// ErrCommitReferences reports restored history whose commit messages
// reference issues outside the restore target.
var ErrCommitReferences = errors.New("restored history references issues or work items outside the restore target")

// checkCommitReferences refuses to push history whose commit messages the
// target server would resolve to issues in other repositories, typically
// the source itself ("fixes example-org/widgets#12"): pushing would write
// into them. A dry run reports it as a warning.
func (e *Engine) checkCommitReferences(ctx context.Context, req RestoreRequest, ws string, m *model.UnitManifest, kinds model.ArtifactSet, scan func(string) []string, note string, res *RestoreResult) error {
	if req.Target.AllowCommitReferences || !kinds.Has(model.ArtifactGit) || len(m.Refs) == 0 {
		return nil
	}
	repoDir := filepath.Join(ws, model.WorkspaceRepoDir)
	if !isDir(repoDir) {
		return nil // pushWorkspace reports the missing git data
	}
	prefixes := []string{"refs/heads/", "refs/tags/"}
	if req.Target.IncludePullRefs {
		prefixes = append(prefixes, "refs/pull/")
	}
	var refs []string
	seen := map[string]bool{}
	commits := 0
	err := e.git.Commits(ctx, repoDir, prefixes, func(c gitx.Commit) error {
		found := scan(c.Message)
		if len(found) > 0 {
			commits++
		}
		for _, r := range found {
			if k := strings.ToLower(r); !seen[k] {
				seen[k] = true
				refs = append(refs, r)
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("checking commit messages: %w", err)
	}
	if len(refs) == 0 {
		return nil
	}
	sample := strings.Join(refs[:min(len(refs), 5)], ", ")
	if len(refs) > 5 {
		sample += ", ..."
	}
	msg := fmt.Sprintf("%d commit message(s) reference %d issue(s), pull request(s) or work item(s) outside the restore target on the target server (%s); "+
		"pushing them would link or add events to those items and could close them through keywords such as \"fixes\"%s", commits, len(refs), sample, note)
	if req.DryRun {
		if note == "" { // a note already says what the restore does
			msg += "; the restore will refuse to push unless commit references are allowed (--allow-commit-references)"
		}
		res.Warnings = append(res.Warnings, msg)
		return nil
	}
	return fmt.Errorf("%w: %s. Restore to a different server, or pass --allow-commit-references (allowCommitReferences) "+
		"if those issues may receive the events", ErrCommitReferences, msg)
}

// checkPrivateEmails warns, when planning a restore, that the target server
// may refuse the push because restored history carries an email address the
// pushing account keeps private (GitHub GH007, which checks the author of
// the newest commit of each pushed ref). Whether the account blocks such
// pushes is not visible, so this is a warning; an unknown answer (the token
// may not read the account's addresses) is only logged.
func (e *Engine) checkPrivateEmails(ctx context.Context, p provider.Provider, owner, ws string, m *model.UnitManifest, kinds model.ArtifactSet, res *RestoreResult) {
	pe, ok := p.(provider.PrivateEmailer)
	repoDir := filepath.Join(ws, model.WorkspaceRepoDir)
	if !ok || !kinds.Has(model.ArtifactGit) || len(m.Refs) == 0 || !isDir(repoDir) {
		return
	}
	emails, err := pe.PrivateEmails(ctx, owner)
	if err != nil {
		e.log.Debug("cannot read the pushing account's email addresses", "err", redact.Error(err))
		return
	}
	if len(emails) == 0 {
		return
	}
	private := map[string]bool{}
	for _, a := range emails {
		private[strings.ToLower(a)] = true
	}
	prefixes := []string{"refs/heads/", "refs/tags/"}
	authors := map[string]string{}
	err = e.git.Commits(ctx, repoDir, prefixes, func(c gitx.Commit) error {
		authors[c.OID] = strings.ToLower(c.AuthorEmail)
		return nil
	})
	if err != nil {
		e.log.Debug("checking commit email addresses", "err", err)
		return
	}
	refs, err := e.git.ListRefs(ctx, repoDir)
	if err != nil {
		e.log.Debug("listing refs", "err", err)
		return
	}
	n := 0
	for _, r := range refs {
		// Annotated tags point at tag objects, not in authors; GitHub
		// checks the commits pushed branches and tags point at.
		if gitx.HasRefPrefix(r.Name, prefixes) && private[authors[r.Target]] {
			n++
		}
	}
	if n > 0 {
		res.Warnings = append(res.Warnings, fmt.Sprintf("%d branch(es) or tag(s) point at a commit authored with an email address that the pushing account keeps private; "+
			"if the account blocks command line pushes that expose it, the server refuses the push (GitHub GH007). %s", n, privateEmailOptions))
	}
}

// privateEmailOptions lists the ways around a GH007 refusal; the restored
// history itself must not change.
const privateEmailOptions = "Push as a GitHub App or another account (a restore-only source, see docs/guides/restore.md), " +
	"or turn off \"Block command line pushes that expose my email\" for the account while the restore runs."

// pushedHead returns the branch the source's HEAD pointed at, when the
// restore pushes it.
func pushedHead(m *model.UnitManifest, kinds model.ArtifactSet) string {
	branch, ok := strings.CutPrefix(m.HeadRef, "refs/heads/")
	if !ok || !kinds.Has(model.ArtifactGit) {
		return ""
	}
	if _, pushed := m.Refs[m.HeadRef]; !pushed {
		return ""
	}
	return branch
}

// lateCommitCheck reports whether restored commit messages must still be
// checked once a provider that turns commit links off has prepared target
// (it could not), and the reason to show.
func lateCommitCheck(target model.Unit) (check bool, note string) {
	if target.Repo == nil || target.Repo.Extra[provider.ExtraCommitLinksDisabled] == "true" {
		return false, ""
	}
	if why := target.Repo.Extra[provider.ExtraCommitLinksError]; why != "" {
		note = "; commit mention linking could not be turned off on the target repository (" + why + ")"
	}
	return true, note
}

// gitRemoteRepo extracts host, owner and repository name from an HTTPS,
// SSH or scp-style git remote URL ("git@host:owner/name.git").
func gitRemoteRepo(raw string) (host, owner, name string, ok bool) {
	var p string
	if u, err := url.Parse(raw); err == nil && u.Scheme != "" && u.Host != "" {
		host, p = u.Hostname(), u.Path
	} else if at, rest, found := strings.Cut(raw, "@"); found && !strings.Contains(at, "/") {
		h, path, found := strings.Cut(rest, ":")
		if !found {
			return "", "", "", false
		}
		host, p = h, path
	} else {
		return "", "", "", false
	}
	segs := strings.Split(strings.Trim(p, "/"), "/")
	if len(segs) < 2 {
		return "", "", "", false
	}
	owner, name = segs[len(segs)-2], strings.TrimSuffix(segs[len(segs)-1], ".git")
	return host, owner, name, owner != "" && name != ""
}

func isDir(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

// pushRefusalHint explains server-side refusals of a restore push that
// bilge-pump cannot work around, since the restored history must not change.
func pushRefusalHint(err error) string {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "GH007"):
		return "hint: GitHub refused the push because the pushing account blocks pushes that expose its private email address, " +
			"and restored branches or tags point at commits authored with it. " + privateEmailOptions
	case strings.Contains(msg, "GH013"):
		return "hint: a repository rule or secret scanning push protection on the target refused the push (the message above names " +
			"the rule or the secrets found). Restore into a repository the rule does not cover, or allow the push as the message describes."
	case strings.Contains(msg, "GH006"):
		return "hint: branch protection on the target refused the push. Restore into a repository without branch protection; " +
			"bilge-pump restores branch protection itself after pushing."
	case strings.Contains(msg, "pre-receive hook declined"):
		return "hint: a server-side pre-receive hook on the target refused the push; check the hook's message above."
	}
	return ""
}
