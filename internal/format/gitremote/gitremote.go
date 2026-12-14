// Package gitremote implements the "git-remote" format: a live replica of
// each repository on another git server (for example a hot standby on a
// second provider), maintained with mirror-push semantics.
//
// Characteristics and limitations:
//
//   - Only the latest state is kept; there is no point-in-time history and
//     snapshots cannot be deleted (Delete returns storage.ErrNotSupported).
//   - Only repository git data (and LFS objects, when git-lfs is available)
//     is replicated. Metadata and wikis are not; use an object-storage
//     format alongside for complete backups. Org and gist units are rejected
//     with storage.ErrNotSupported so the engine can skip them.
//   - refs/pull/* are never pushed verbatim (hosting providers reject them);
//     with GitRemote.IncludePullRefs they are pushed as refs/bilge-pump/pull/*.
//   - The list of replicated units is tracked in a local state file under
//     the destination cache directory. Each unit appears as one synthetic
//     snapshot with ID "git-remote:<unitKey>".
package gitremote

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	neturl "net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/format"
	"github.com/bogware/bilge-pump/internal/gitx"
	"github.com/bogware/bilge-pump/internal/guard"
	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/storage"
)

// Kind is the format name.
const Kind = "git-remote"

// IDPrefix prefixes synthetic snapshot IDs.
const IDPrefix = "git-remote:"

func init() { format.Register(Kind, New) }

type entry struct {
	Unit    model.Unit        `json:"unit"`
	URL     string            `json:"url"`
	Time    time.Time         `json:"time"`
	Refs    map[string]string `json:"refs"`
	HeadRef string            `json:"headRef,omitempty"`
	Tags    map[string]string `json:"tags,omitempty"`
}

type stateFile struct {
	Version int               `json:"version"`
	Units   map[string]*entry `json:"units"`
}

// Format is the git-remote format.
type Format struct {
	opts format.Options
	git  gitx.Engine

	mu        sync.Mutex
	statePath string
}

// New constructs the git-remote format.
func New(_ context.Context, opts format.Options) (format.Format, error) {
	gr := opts.Destination.GitRemote
	if gr == nil || gr.URLTemplate == "" {
		return nil, errors.New("git-remote format requires gitRemote.urlTemplate")
	}
	if opts.Git == nil {
		return nil, errors.New("git-remote format requires a git engine")
	}
	if !strings.Contains(gr.URLTemplate, "{name}") {
		return nil, errors.New("gitRemote.urlTemplate must contain {name} so each repository gets its own target")
	}
	cache := opts.CacheDir
	if cache == "" {
		cache = filepath.Join(os.TempDir(), "bilge-pump-git-remote")
	}
	name := model.SanitizeKeySegment(opts.Destination.Name)
	return &Format{opts: opts, git: opts.Git, statePath: filepath.Join(cache, "git-remote-"+name+".json")}, nil
}

// Kind implements format.Format.
func (f *Format) Kind() string { return Kind }

// Init implements format.Format.
func (f *Format) Init(context.Context) error {
	return os.MkdirAll(filepath.Dir(f.statePath), 0o700)
}

// TargetURL expands the URL template for a unit.
func TargetURL(tmpl string, u model.Unit) string {
	r := strings.NewReplacer(
		"{host}", u.Host,
		"{provider}", u.Provider,
		"{owner}", u.Owner,
		"{owner_path}", strings.ReplaceAll(u.Owner, "/", "-"),
		"{name}", u.Name,
	)
	return r.Replace(tmpl)
}

func (f *Format) credentials(ctx context.Context) (gitx.Credentials, error) {
	gr := f.opts.Destination.GitRemote
	var c gitx.Credentials
	c.Username = gr.Username
	if f.opts.Secrets == nil {
		if gr.Password != "" || gr.SSHKey != "" {
			return c, errors.New("git-remote credentials are configured but no secret resolver was provided")
		}
		return c, nil
	}
	pw, err := f.opts.Secrets(ctx, gr.Password)
	if err != nil {
		return c, err
	}
	c.Password = pw
	key, err := f.opts.Secrets(ctx, gr.SSHKey)
	if err != nil {
		return c, err
	}
	if key != "" {
		c.SSHKey = []byte(key)
	}
	return c, nil
}

func (f *Format) load() (*stateFile, error) {
	st := &stateFile{Version: 1, Units: map[string]*entry{}}
	b, err := os.ReadFile(f.statePath)
	if errors.Is(err, os.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, st); err != nil {
		return nil, fmt.Errorf("reading git-remote state %s: %w", f.statePath, err)
	}
	if st.Units == nil {
		st.Units = map[string]*entry{}
	}
	return st, nil
}

func (f *Format) save(st *stateFile) error {
	if err := os.MkdirAll(filepath.Dir(f.statePath), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp := f.statePath + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, f.statePath)
}

func pushPlan(refs []gitx.Ref, includePull bool) (prefixes []string, rename map[string]string) {
	seen := map[string]bool{}
	for _, r := range refs {
		parts := strings.SplitN(r.Name, "/", 3)
		if len(parts) < 3 {
			continue
		}
		p := parts[0] + "/" + parts[1] + "/"
		if p == "refs/pull/" || seen[p] {
			continue
		}
		seen[p] = true
		prefixes = append(prefixes, p)
	}
	sort.Strings(prefixes)
	if includePull {
		rename = map[string]string{"refs/pull/": "refs/bilge-pump/pull/"}
	}
	return prefixes, rename
}

// Write implements format.Format.
func (f *Format) Write(ctx context.Context, req format.WriteRequest) (model.SnapshotInfo, error) {
	if req.Manifest == nil {
		return model.SnapshotInfo{}, errors.New("write request has no manifest")
	}
	u := req.Manifest.Unit
	if u.Type != model.UnitRepo {
		return model.SnapshotInfo{}, fmt.Errorf("git-remote destinations replicate repositories only (unit %s): %w", u.Key(), storage.ErrNotSupported)
	}
	if !req.RetainUntil.IsZero() || req.LegalHold {
		return model.SnapshotInfo{}, fmt.Errorf("git-remote destinations cannot apply immutability: %w", storage.ErrNotSupported)
	}
	gr := f.opts.Destination.GitRemote
	url := TargetURL(gr.URLTemplate, u)
	linksOff := false
	if gr.CreateWith != "" {
		if format.EnsureRepoHook == nil {
			return model.SnapshotInfo{}, errors.New("gitRemote.createWith is set but repository creation is unavailable")
		}
		target := u
		if gr.TargetOwner != "" {
			target.Owner = gr.TargetOwner
		}
		// Create the repository the URL template actually points at (the
		// template may rename it, e.g. "{owner_path}-{name}").
		target.Name = repoNameFromURL(url, u.Name)
		off, err := format.EnsureRepoHook(ctx, f.opts.Destination, target)
		if err != nil {
			return model.SnapshotInfo{}, fmt.Errorf("ensuring target repository: %w", err)
		}
		linksOff = off
	}
	creds, err := f.credentials(ctx)
	if err != nil {
		return model.SnapshotInfo{}, err
	}
	// The replica must be a repository bilge-pump created (createWith) or an
	// empty one it claims now; it can never be a backup source.
	lister, _ := f.git.(gitx.RemoteLister)
	if err := guard.ClaimRemote(ctx, lister, url, creds); err != nil {
		return model.SnapshotInfo{}, fmt.Errorf("replica %s: %w", guard.RedactURL(url), err)
	}
	repoDir := filepath.Join(req.Workspace, model.WorkspaceRepoDir)
	refs, err := f.git.ListRefs(ctx, repoDir)
	if err != nil {
		return model.SnapshotInfo{}, err
	}
	prefixes, rename := pushPlan(refs, gr.IncludePullRefs)
	if err := f.checkCommitReferences(ctx, repoDir, url, linksOff, gr); err != nil {
		return model.SnapshotInfo{}, err
	}
	pushed := map[string]string{}
	if len(prefixes) > 0 || len(rename) > 0 {
		opts := gitx.PushOptions{Credentials: creds, RefPrefixes: prefixes, Rename: rename, Prune: true, Force: true}
		if len(prefixes) == 0 {
			opts.RefPrefixes = []string{"refs/heads/"}
		}
		if err := f.git.Push(ctx, repoDir, url, opts); err != nil {
			return model.SnapshotInfo{}, err
		}
	}
	for _, r := range refs {
		switch {
		case strings.HasPrefix(r.Name, "refs/pull/"):
			if gr.IncludePullRefs {
				pushed["refs/bilge-pump/pull/"+strings.TrimPrefix(r.Name, "refs/pull/")] = r.Target
			}
		default:
			pushed[r.Name] = r.Target
		}
	}
	lfsDir := filepath.Join(req.Workspace, model.WorkspaceLFSDir)
	if f.git.Capabilities().LFS && dirHasFiles(lfsDir) {
		if err := f.git.LFSPushAll(ctx, repoDir, url, lfsDir, creds); err != nil {
			return model.SnapshotInfo{}, err
		}
	}
	t := req.Time
	if t.IsZero() {
		t = time.Now()
	}
	e := &entry{Unit: u, URL: url, Time: t.UTC(), Refs: pushed, HeadRef: req.Manifest.HeadRef, Tags: req.Tags}
	f.mu.Lock()
	defer f.mu.Unlock()
	st, err := f.load()
	if err != nil {
		return model.SnapshotInfo{}, err
	}
	st.Units[u.Key()] = e
	if err := f.save(st); err != nil {
		return model.SnapshotInfo{}, err
	}
	return f.info(e), nil
}

func dirHasFiles(p string) bool {
	found := false
	_ = filepath.WalkDir(p, func(_ string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	return found
}

func (f *Format) info(e *entry) model.SnapshotInfo {
	return model.SnapshotInfo{
		ID: IDPrefix + e.Unit.Key(), Destination: f.opts.Destination.Name, Format: Kind,
		UnitKey: e.Unit.Key(), Unit: e.Unit, Time: e.Time, Tags: e.Tags, Refs: e.Refs,
	}
}

// List implements format.Format.
func (f *Format) List(_ context.Context, filter model.SnapshotFilter) ([]model.SnapshotInfo, error) {
	f.mu.Lock()
	st, err := f.load()
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	var out []model.SnapshotInfo
	for _, e := range st.Units {
		if i := f.info(e); filter.Match(i) {
			out = append(out, i)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Time.Equal(out[j].Time) {
			return out[i].UnitKey < out[j].UnitKey
		}
		return out[i].Time.Before(out[j].Time)
	})
	return out, nil
}

func (f *Format) entry(id string) (*entry, error) {
	if !strings.HasPrefix(id, IDPrefix) {
		return nil, fmt.Errorf("%s: %w", id, format.ErrSnapshotNotFound)
	}
	f.mu.Lock()
	st, err := f.load()
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	e, ok := st.Units[strings.TrimPrefix(id, IDPrefix)]
	if !ok {
		return nil, fmt.Errorf("%s: %w", id, format.ErrSnapshotNotFound)
	}
	return e, nil
}

// Get implements format.Format.
func (f *Format) Get(_ context.Context, id string) (model.SnapshotInfo, error) {
	e, err := f.entry(id)
	if err != nil {
		return model.SnapshotInfo{}, err
	}
	return f.info(e), nil
}

// Materialize implements format.Format: the replica is mirrored back into
// a workspace. Only git data is available.
func (f *Format) Materialize(ctx context.Context, id string, dir string, kinds model.ArtifactSet) error {
	e, err := f.entry(id)
	if err != nil {
		return err
	}
	if entries, err := os.ReadDir(dir); err == nil && len(entries) > 0 {
		return fmt.Errorf("materialize target %s is not empty", dir)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	creds, err := f.credentials(ctx)
	if err != nil {
		return err
	}
	m := &model.UnitManifest{FormatVersion: model.ManifestFormatVersion, Unit: e.Unit, CapturedAt: e.Time, ToolVersion: f.opts.ToolVersion, HeadRef: e.HeadRef, Refs: map[string]string{}}
	if kinds == nil || kinds[model.ArtifactGit] {
		repoDir := filepath.Join(dir, model.WorkspaceRepoDir)
		err := f.git.Mirror(ctx, e.URL, repoDir, gitx.MirrorOptions{Credentials: creds})
		if err != nil && !errors.Is(err, gitx.ErrEmptyRepository) {
			return err
		}
		refs, err := f.git.ListRefs(ctx, repoDir)
		if err != nil {
			return err
		}
		for _, r := range refs {
			m.Refs[r.Name] = r.Target
		}
		if e.HeadRef != "" {
			_ = f.git.SetHead(ctx, repoDir, e.HeadRef)
		}
		m.Artifacts = append(m.Artifacts, model.ArtifactEntry{Kind: model.ArtifactGit, Path: model.WorkspaceRepoDir, Count: len(refs)})
		if (kinds == nil || kinds[model.ArtifactLFS]) && f.git.Capabilities().LFS {
			st, err := f.git.LFSFetchAll(ctx, repoDir, e.URL, filepath.Join(dir, model.WorkspaceLFSDir), creds)
			if err != nil {
				m.Warnings = append(m.Warnings, "LFS objects could not be fetched from the replica: "+err.Error())
			} else {
				m.LFSObjects, m.LFSBytes = st.Objects, st.Bytes
			}
		}
	}
	for _, k := range model.DefaultArtifacts().Sorted() {
		switch k {
		case model.ArtifactGit, model.ArtifactLFS:
		default:
			if kinds == nil || kinds[k] {
				m.Skipped = append(m.Skipped, model.SkippedArtifact{Kind: k, Reason: "not stored by git-remote destinations"})
			}
		}
	}
	return model.WriteManifest(dir, m)
}

// Delete implements format.Format (unsupported: a replica has no history).
func (f *Format) Delete(context.Context, string) error {
	return fmt.Errorf("git-remote replicas cannot delete snapshots: %w", storage.ErrNotSupported)
}

// SetLegalHold implements format.Format (unsupported).
func (f *Format) SetLegalHold(context.Context, string, bool) error {
	return fmt.Errorf("git-remote replicas do not support legal holds: %w", storage.ErrNotSupported)
}

// ExtendRetention implements format.Format (unsupported).
func (f *Format) ExtendRetention(context.Context, string, time.Time) error {
	return fmt.Errorf("git-remote replicas do not support retention: %w", storage.ErrNotSupported)
}

// Verify implements format.Format: remote refs are compared with the last
// pushed state; a ReadDataPercent sample is fully mirrored and fsck'd.
func (f *Format) Verify(ctx context.Context, opts format.VerifyOptions) (*format.VerifyReport, error) {
	start := time.Now()
	rep := &format.VerifyReport{}
	infos, err := f.List(ctx, opts.Filter)
	if err != nil {
		return nil, err
	}
	creds, err := f.credentials(ctx)
	if err != nil {
		return nil, err
	}
	lister, _ := f.git.(gitx.RemoteLister)
	for i, info := range infos {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		rep.Snapshots++
		e, err := f.entry(info.ID)
		if err != nil {
			rep.Errors = append(rep.Errors, err.Error())
			continue
		}
		var remote map[string]string
		deep := opts.ReadDataPercent >= 100 || (opts.ReadDataPercent > 0 && float64(i%100) < opts.ReadDataPercent)
		if deep || lister == nil {
			tmp, err := os.MkdirTemp(f.opts.TempDir, "bilge-pump-verify-*")
			if err != nil {
				return nil, err
			}
			repo := filepath.Join(tmp, "r.git")
			err = f.git.Mirror(ctx, e.URL, repo, gitx.MirrorOptions{Credentials: creds})
			if err == nil || errors.Is(err, gitx.ErrEmptyRepository) {
				var refs []gitx.Ref
				if refs, err = f.git.ListRefs(ctx, repo); err == nil {
					remote = refMap(refs)
					res, ferr := f.git.Fsck(ctx, repo)
					if ferr != nil || !res.OK {
						rep.Errors = append(rep.Errors, fmt.Sprintf("%s: fsck of replica failed: %v %v", info.UnitKey, ferr, res.Problems))
					}
				}
			}
			os.RemoveAll(tmp)
			if err != nil {
				rep.Errors = append(rep.Errors, fmt.Sprintf("%s: %v", info.UnitKey, err))
				continue
			}
		} else {
			refs, err := lister.LsRemote(ctx, e.URL, creds)
			if err != nil {
				rep.Errors = append(rep.Errors, fmt.Sprintf("%s: %v", info.UnitKey, err))
				continue
			}
			remote = refMap(refs)
		}
		rep.Objects += len(remote)
		for name, target := range e.Refs {
			if remote[name] != target {
				rep.Errors = append(rep.Errors, fmt.Sprintf("%s: replica ref %s is %q, expected %s", info.UnitKey, name, remote[name], target))
			}
		}
	}
	rep.DurationSec = time.Since(start).Seconds()
	return rep, nil
}

func refMap(refs []gitx.Ref) map[string]string {
	m := make(map[string]string, len(refs))
	for _, r := range refs {
		m[r.Name] = r.Target
	}
	return m
}

// Maintenance implements format.Format (nothing to do).
func (f *Format) Maintenance(context.Context, bool) error { return nil }

// Close implements format.Format.
func (f *Format) Close() error { return nil }

var _ format.Format = (*Format)(nil)

// repoNameFromURL returns the last path segment of a git URL without
// ".git" (URL-unescaped), or fallback if there is none.
func repoNameFromURL(raw, fallback string) string {
	p := raw
	if u, err := neturl.Parse(raw); err == nil && u.Path != "" {
		p = u.Path
	} else if i := strings.LastIndex(raw, ":"); i >= 0 && !strings.Contains(raw, "://") {
		p = raw[i+1:] // scp-like git@host:owner/name.git
	}
	p = strings.TrimSuffix(strings.TrimSuffix(p, "/"), ".git")
	if i := strings.LastIndex(p, "/"); i >= 0 {
		p = p[i+1:]
	}
	if un, err := neturl.PathUnescape(p); err == nil {
		p = un
	}
	if p == "" {
		return fallback
	}
	return p
}

// ErrCommitReferences reports replicated history whose commit messages the
// replica's server would resolve to items outside the replica.
var ErrCommitReferences = errors.New("replicated history references issues or work items outside the replica")

// checkCommitReferences refuses to push history whose commit messages the
// replica's server would act on ("fixes example-org/widgets#12" adds events
// to, and can close, an issue that is typically in the source), unless the
// destination allows it.
func (f *Format) checkCommitReferences(ctx context.Context, repoDir, url string, linksOff bool, gr *config.GitRemote) error {
	if gr.AllowCommitReferences || f.opts.CommitReferences == nil {
		return nil
	}
	scan := f.opts.CommitReferences(url, linksOff)
	if scan == nil {
		return nil
	}
	prefixes := []string{"refs/heads/", "refs/tags/", "refs/notes/"}
	if gr.IncludePullRefs {
		prefixes = append(prefixes, "refs/pull/")
	}
	seen := map[string]bool{}
	var refs []string
	err := f.git.Commits(ctx, repoDir, prefixes, func(c gitx.Commit) error {
		for _, r := range scan(c.Message) {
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
	return fmt.Errorf("replica %s: %w (%s): pushing would link or add events to them, and closing keywords such as \"fixes\" could close them. "+
		"Replicate to a different server, or set gitRemote.allowCommitReferences on destination %s if they may receive the events",
		guard.RedactURL(url), ErrCommitReferences, sample, f.opts.Destination.Name)
}
