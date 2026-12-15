package gitx

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/go-git/go-git/v5"
	gitconfig "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	gitssh "github.com/go-git/go-git/v5/plumbing/transport/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/redact"
)

// Builtin is a pure-Go Engine based on go-git. It needs no external
// binaries but does not support LFS, bundles or SHA-256 repositories, and
// its fsck is a reachability walk rather than git's full validation.
type Builtin struct {
	timeout time.Duration
}

// NewBuiltin returns the go-git engine.
func NewBuiltin(cfg config.Git) *Builtin { return &Builtin{timeout: timeoutOf(cfg)} }

// Name implements Engine.
func (b *Builtin) Name() string { return "builtin" }

// Capabilities implements Engine.
func (b *Builtin) Capabilities() Capabilities { return Capabilities{} }

// Version implements Engine.
func (b *Builtin) Version(context.Context) (string, error) { return "go-git v5", nil }

func (b *Builtin) ctx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, b.timeout)
}

func builtinAuth(c Credentials) (transport.AuthMethod, error) {
	switch {
	case c.Bearer != "":
		return &githttp.TokenAuth{Token: c.Bearer}, nil
	case len(c.SSHKey) > 0:
		keys, err := gitssh.NewPublicKeys("git", c.SSHKey, c.SSHKeyPassphrase)
		if err != nil {
			return nil, fmt.Errorf("parsing ssh key: %w", err)
		}
		if c.KnownHostsFile != "" {
			cb, err := knownhosts.New(c.KnownHostsFile)
			if err != nil {
				return nil, fmt.Errorf("reading known hosts: %w", err)
			}
			keys.HostKeyCallback = cb
		} else {
			cb, err := gitssh.NewKnownHostsCallback()
			if err != nil {
				return nil, fmt.Errorf("no known_hosts available for ssh host verification: %w", err)
			}
			keys.HostKeyCallback = cb
		}
		return keys, nil
	case c.Username != "" || c.Password != "":
		u := c.Username
		if u == "" {
			u = "bilge-pump"
		}
		return &githttp.BasicAuth{Username: u, Password: c.Password}, nil
	}
	return nil, nil
}

func openBare(dir string) (*git.Repository, error) {
	r, err := git.PlainOpen(dir)
	if err != nil {
		return nil, fmt.Errorf("opening repository %s: %w", dir, err)
	}
	return r, nil
}

// Mirror implements Engine.
func (b *Builtin) Mirror(ctx context.Context, url, dir string, opts MirrorOptions) error {
	ctx, cancel := b.ctx(ctx)
	defer cancel()
	repo, err := git.PlainOpen(dir)
	if err != nil {
		_ = os.RemoveAll(dir)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		repo, err = git.PlainInit(dir, true)
		if err != nil {
			return fmt.Errorf("initializing mirror: %w", err)
		}
	}
	specs := opts.RefSpecs
	if len(specs) == 0 {
		specs = []string{"+refs/*:refs/*"}
	}
	rs := make([]gitconfig.RefSpec, 0, len(specs))
	for _, s := range specs {
		rs = append(rs, gitconfig.RefSpec(s))
	}
	_ = repo.DeleteRemote("origin")
	remote, err := repo.CreateRemote(&gitconfig.RemoteConfig{Name: "origin", URLs: []string{url}, Fetch: rs, Mirror: true})
	if err != nil {
		return fmt.Errorf("configuring remote: %w", err)
	}
	auth, err := builtinAuth(opts.Credentials)
	if err != nil {
		return err
	}
	err = remote.FetchContext(ctx, &git.FetchOptions{RemoteName: "origin", RefSpecs: rs, Auth: auth, Force: true, Prune: true, Tags: git.AllTags, Progress: opts.Progress})
	switch {
	case err == nil, errors.Is(err, git.NoErrAlreadyUpToDate):
	case errors.Is(err, transport.ErrEmptyRemoteRepository):
		return ErrEmptyRepository
	default:
		return fmt.Errorf("fetching %s: %s", redact.URL(url), redact.Error(err))
	}
	if len(opts.ExcludeRefPrefixes) > 0 {
		refs, err := b.ListRefs(ctx, dir)
		if err != nil {
			return err
		}
		for _, r := range refs {
			for _, p := range opts.ExcludeRefPrefixes {
				if strings.HasPrefix(r.Name, p) {
					if err := repo.Storer.RemoveReference(plumbing.ReferenceName(r.Name)); err != nil {
						return err
					}
					break
				}
			}
		}
	}
	// Point HEAD at the remote default branch.
	if lst, err := remote.ListContext(ctx, &git.ListOptions{Auth: auth}); err == nil {
		for _, r := range lst {
			if r.Name() == plumbing.HEAD && r.Type() == plumbing.SymbolicReference {
				_ = repo.Storer.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, r.Target()))
			}
		}
	}
	refs, err := b.ListRefs(ctx, dir)
	if err != nil {
		return err
	}
	if len(refs) == 0 {
		return ErrEmptyRepository
	}
	return nil
}

// IsAncestor implements Engine.
func (b *Builtin) IsAncestor(_ context.Context, dir, old, now string) (bool, error) {
	repo, err := openBare(dir)
	if err != nil {
		return false, err
	}
	oc, err := resolveCommit(repo, old)
	if err != nil {
		return false, err
	}
	nc, err := resolveCommit(repo, now)
	if err != nil {
		return false, err
	}
	return oc.IsAncestor(nc)
}

// ListRefs implements Engine.
func (b *Builtin) ListRefs(_ context.Context, dir string) ([]Ref, error) {
	repo, err := openBare(dir)
	if err != nil {
		return nil, err
	}
	iter, err := repo.References()
	if err != nil {
		return nil, err
	}
	var out []Ref
	err = iter.ForEach(func(r *plumbing.Reference) error {
		if r.Type() != plumbing.HashReference || r.Name() == plumbing.HEAD || !strings.HasPrefix(r.Name().String(), "refs/") {
			return nil
		}
		out = append(out, Ref{Name: r.Name().String(), Target: r.Hash().String()})
		return nil
	})
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, err
}

// Commits implements Engine.
func (b *Builtin) Commits(ctx context.Context, dir string, refPrefixes []string, fn func(Commit) error) error {
	repo, err := openBare(dir)
	if err != nil {
		return err
	}
	refs, err := b.ListRefs(ctx, dir)
	if err != nil {
		return err
	}
	var stack []plumbing.Hash
	for _, r := range refs {
		if !HasRefPrefix(r.Name, refPrefixes) {
			continue
		}
		h := plumbing.NewHash(r.Target)
		// Peel annotated tags, including tags of tags.
		isCommit := true
		for depth := 0; depth < 10; depth++ {
			t, err := repo.TagObject(h)
			if err != nil {
				break // not a tag
			}
			if t.TargetType == plumbing.TagObject {
				h = t.Target
				continue
			}
			c, err := t.Commit()
			if err != nil {
				isCommit = false // tag of a tree or blob
				break
			}
			h = c.Hash
			break
		}
		if !isCommit {
			continue
		}
		stack = append(stack, h)
	}
	seen := map[plumbing.Hash]bool{}
	for len(stack) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		h := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if seen[h] {
			continue
		}
		seen[h] = true
		c, err := repo.CommitObject(h)
		if err != nil {
			if errors.Is(err, plumbing.ErrObjectNotFound) {
				continue // shallow history or a non-commit ref
			}
			return err
		}
		if err := fn(Commit{OID: h.String(), AuthorEmail: c.Author.Email, CommitterEmail: c.Committer.Email, Message: c.Message}); err != nil {
			return err
		}
		stack = append(stack, c.ParentHashes...)
	}
	return nil
}

// Head implements Engine.
func (b *Builtin) Head(_ context.Context, dir string) (string, error) {
	repo, err := openBare(dir)
	if err != nil {
		return "", err
	}
	r, err := repo.Storer.Reference(plumbing.HEAD)
	if err != nil {
		return "", err
	}
	if r.Type() == plumbing.SymbolicReference {
		return r.Target().String(), nil
	}
	return "", nil
}

// SetHead implements Engine.
func (b *Builtin) SetHead(_ context.Context, dir, ref string) error {
	if !strings.HasPrefix(ref, "refs/") {
		return fmt.Errorf("invalid HEAD target %q", ref)
	}
	repo, err := openBare(dir)
	if err != nil {
		return err
	}
	return repo.Storer.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, plumbing.ReferenceName(ref)))
}

// ObjectFormat implements Engine.
func (b *Builtin) ObjectFormat(context.Context, string) (string, error) { return "sha1", nil }

// Fsck implements Engine: every object reachable from every ref is loaded
// and fully read.
func (b *Builtin) Fsck(ctx context.Context, dir string) (FsckResult, error) {
	repo, err := openBare(dir)
	if err != nil {
		return FsckResult{}, err
	}
	refs, err := b.ListRefs(ctx, dir)
	if err != nil {
		return FsckResult{}, err
	}
	seen := map[plumbing.Hash]bool{}
	var problems []string
	add := func(format string, args ...any) {
		if len(problems) < 1000 {
			problems = append(problems, fmt.Sprintf(format, args...))
		}
	}
	var walkTree func(h plumbing.Hash) error
	walkTree = func(h plumbing.Hash) error {
		if seen[h] {
			return nil
		}
		seen[h] = true
		t, err := repo.TreeObject(h)
		if err != nil {
			add("missing or corrupt tree %s: %v", h, err)
			return nil
		}
		for _, e := range t.Entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			switch e.Mode {
			case filemode.Dir:
				if err := walkTree(e.Hash); err != nil {
					return err
				}
			case filemode.Submodule:
			default:
				if seen[e.Hash] {
					continue
				}
				seen[e.Hash] = true
				blob, err := repo.BlobObject(e.Hash)
				if err != nil {
					add("missing blob %s (%s): %v", e.Hash, e.Name, err)
					continue
				}
				rc, err := blob.Reader()
				if err != nil {
					add("corrupt blob %s: %v", e.Hash, err)
					continue
				}
				if _, err := io.Copy(io.Discard, rc); err != nil {
					add("corrupt blob %s: %v", e.Hash, err)
				}
				rc.Close()
			}
		}
		return nil
	}
	walkCommit := func(h plumbing.Hash) error {
		stack := []plumbing.Hash{h}
		for len(stack) > 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
			c := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if seen[c] {
				continue
			}
			seen[c] = true
			commit, err := repo.CommitObject(c)
			if err != nil {
				add("missing or corrupt commit %s: %v", c, err)
				continue
			}
			if err := walkTree(commit.TreeHash); err != nil {
				return err
			}
			stack = append(stack, commit.ParentHashes...)
		}
		return nil
	}
	var visit func(h plumbing.Hash) error
	visit = func(h plumbing.Hash) error {
		obj, err := repo.Storer.EncodedObject(plumbing.AnyObject, h)
		if err != nil {
			add("missing object %s: %v", h, err)
			return nil
		}
		switch obj.Type() {
		case plumbing.CommitObject:
			return walkCommit(h)
		case plumbing.TagObject:
			if seen[h] {
				return nil
			}
			seen[h] = true
			tag, err := repo.TagObject(h)
			if err != nil {
				add("corrupt tag %s: %v", h, err)
				return nil
			}
			return visit(tag.Target)
		case plumbing.TreeObject:
			return walkTree(h)
		default:
			return nil
		}
	}
	for _, r := range refs {
		if err := visit(plumbing.NewHash(r.Target)); err != nil {
			return FsckResult{}, err
		}
	}
	res := FsckResult{OK: len(problems) == 0, Problems: problems}
	res.Output = fmt.Sprintf("checked %d objects reachable from %d refs; %d problems", len(seen), len(refs), len(problems))
	return res, nil
}

// Push implements Engine.
func (b *Builtin) Push(ctx context.Context, dir, url string, opts PushOptions) error {
	ctx, cancel := b.ctx(ctx)
	defer cancel()
	specs, err := pushRefSpecs(opts)
	if err != nil {
		return err
	}
	repo, err := openBare(dir)
	if err != nil {
		return err
	}
	rs := make([]gitconfig.RefSpec, 0, len(specs))
	for _, s := range specs {
		rs = append(rs, gitconfig.RefSpec(s))
	}
	remote, err := repo.CreateRemoteAnonymous(&gitconfig.RemoteConfig{Name: "anonymous", URLs: []string{url}})
	if err != nil {
		return err
	}
	auth, err := builtinAuth(opts.Credentials)
	if err != nil {
		return err
	}
	err = remote.PushContext(ctx, &git.PushOptions{RemoteName: "anonymous", RefSpecs: rs, Auth: auth, Prune: opts.Prune, Force: opts.Force, Progress: opts.Progress})
	if err != nil && !errors.Is(err, git.NoErrAlreadyUpToDate) {
		return fmt.Errorf("pushing to %s: %s", redact.URL(url), redact.Error(err))
	}
	return nil
}

// InitBare implements Engine.
func (b *Builtin) InitBare(_ context.Context, dir, objectFormat string) error {
	if objectFormat != "" && objectFormat != "sha1" {
		return fmt.Errorf("object format %s: %w", objectFormat, ErrUnsupported)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	_, err := git.PlainInit(dir, true)
	return err
}

// UpdateRefs implements Engine.
func (b *Builtin) UpdateRefs(ctx context.Context, dir string, refs []Ref, prune bool) error {
	repo, err := openBare(dir)
	if err != nil {
		return err
	}
	want := map[string]bool{}
	for _, r := range refs {
		if !strings.HasPrefix(r.Name, "refs/") {
			return fmt.Errorf("invalid ref %q", r.Name)
		}
		h := plumbing.NewHash(r.Target)
		if _, err := repo.Storer.EncodedObject(plumbing.AnyObject, h); err != nil {
			return fmt.Errorf("ref %s: object %s not found: %w", r.Name, r.Target, err)
		}
		want[r.Name] = true
		if err := repo.Storer.SetReference(plumbing.NewHashReference(plumbing.ReferenceName(r.Name), h)); err != nil {
			return err
		}
	}
	if prune {
		cur, err := b.ListRefs(ctx, dir)
		if err != nil {
			return err
		}
		for _, r := range cur {
			if !want[r.Name] {
				if err := repo.Storer.RemoveReference(plumbing.ReferenceName(r.Name)); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// BundleCreate implements Engine (unsupported).
func (b *Builtin) BundleCreate(context.Context, string, []string, io.Writer) error {
	return fmt.Errorf("bundle create: %w", ErrUnsupported)
}

// BundleUnbundle implements Engine (unsupported).
func (b *Builtin) BundleUnbundle(context.Context, string, string) error {
	return fmt.Errorf("bundle unbundle: %w", ErrUnsupported)
}

// BundleVerify implements Engine (unsupported).
func (b *Builtin) BundleVerify(context.Context, string, string) error {
	return fmt.Errorf("bundle verify: %w", ErrUnsupported)
}

// LFSFetchAll implements Engine (unsupported).
func (b *Builtin) LFSFetchAll(context.Context, string, string, string, Credentials) (LFSStats, error) {
	return LFSStats{}, fmt.Errorf("lfs fetch: %w", ErrUnsupported)
}

// LFSPushAll implements Engine (unsupported).
func (b *Builtin) LFSPushAll(context.Context, string, string, string, Credentials) error {
	return fmt.Errorf("lfs push: %w", ErrUnsupported)
}

// LFSCheckout implements Engine (unsupported).
func (b *Builtin) LFSCheckout(context.Context, string, string) error {
	return fmt.Errorf("lfs checkout: %w", ErrUnsupported)
}

func resolveCommit(repo *git.Repository, rev string) (*object.Commit, error) {
	h, err := repo.ResolveRevision(plumbing.Revision(rev))
	if err != nil {
		return nil, fmt.Errorf("resolving %s: %w", rev, err)
	}
	obj, err := repo.Object(plumbing.AnyObject, *h)
	if err != nil {
		return nil, err
	}
	for {
		switch o := obj.(type) {
		case *object.Commit:
			return o, nil
		case *object.Tag:
			obj, err = o.Object()
			if err != nil {
				return nil, err
			}
		default:
			return nil, fmt.Errorf("%s does not point to a commit", rev)
		}
	}
}

// CatFile implements Engine.
func (b *Builtin) CatFile(_ context.Context, dir, rev, path string, w io.Writer) error {
	repo, err := openBare(dir)
	if err != nil {
		return err
	}
	c, err := resolveCommit(repo, rev)
	if err != nil {
		return err
	}
	f, err := c.File(strings.TrimPrefix(filepath.ToSlash(path), "/"))
	if err != nil {
		return fmt.Errorf("reading %s at %s: %w", path, rev, err)
	}
	rc, err := f.Reader()
	if err != nil {
		return err
	}
	defer rc.Close()
	_, err = io.Copy(w, rc)
	return err
}

// Archive implements Engine.
func (b *Builtin) Archive(ctx context.Context, dir, rev string, paths []string, w io.Writer) error {
	repo, err := openBare(dir)
	if err != nil {
		return err
	}
	c, err := resolveCommit(repo, rev)
	if err != nil {
		return err
	}
	tree, err := c.Tree()
	if err != nil {
		return err
	}
	tw := tar.NewWriter(w)
	match := func(name string) bool {
		if len(paths) == 0 {
			return true
		}
		for _, p := range paths {
			p = strings.TrimSuffix(filepath.ToSlash(p), "/")
			if name == p || strings.HasPrefix(name, p+"/") {
				return true
			}
		}
		return false
	}
	err = tree.Files().ForEach(func(f *object.File) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !match(f.Name) {
			return nil
		}
		mode := int64(0o644)
		if f.Mode == filemode.Executable {
			mode = 0o755
		}
		hdr := &tar.Header{Name: f.Name, Mode: mode, Size: f.Size, ModTime: c.Committer.When, Typeflag: tar.TypeReg}
		if f.Mode == filemode.Symlink {
			target, err := f.Contents()
			if err != nil {
				return err
			}
			hdr = &tar.Header{Name: f.Name, Mode: 0o777, Linkname: target, ModTime: c.Committer.When, Typeflag: tar.TypeSymlink}
			return tw.WriteHeader(hdr)
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		rc, err := f.Reader()
		if err != nil {
			return err
		}
		defer rc.Close()
		_, err = io.Copy(tw, rc)
		return err
	})
	if err != nil {
		return err
	}
	return tw.Close()
}

// Checkout implements Engine.
func (b *Builtin) Checkout(ctx context.Context, dir, dst, rev string) error {
	src, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	srcRepo, err := openBare(src)
	if err != nil {
		return err
	}
	if rev == "" {
		rev = "HEAD"
		if _, err := resolveCommit(srcRepo, rev); err != nil {
			// HEAD can dangle in mirrors; fall back to main, master or any branch.
			rev = ""
			for _, c := range []string{"refs/heads/main", "refs/heads/master"} {
				if _, err := srcRepo.Reference(plumbing.ReferenceName(c), true); err == nil {
					rev = c
					break
				}
			}
			if rev == "" {
				if refs, err := b.ListRefs(ctx, src); err == nil {
					for _, r := range refs {
						if strings.HasPrefix(r.Name, "refs/heads/") {
							rev = r.Name
							break
						}
					}
				}
			}
			if rev == "" {
				return errors.New("repository has no branches to check out")
			}
		}
	}
	c, err := resolveCommit(srcRepo, rev)
	if err != nil {
		return err
	}
	repo, err := git.PlainCloneContext(ctx, dst, false, &git.CloneOptions{URL: src, NoCheckout: true, Tags: git.AllTags})
	if err != nil {
		return fmt.Errorf("cloning working tree: %w", err)
	}
	wt, err := repo.Worktree()
	if err != nil {
		return err
	}
	branch := strings.TrimPrefix(rev, "refs/heads/")
	if r, err := srcRepo.Reference(plumbing.NewBranchReferenceName(branch), true); err == nil && r.Hash() == c.Hash {
		if err := repo.Storer.SetReference(plumbing.NewHashReference(plumbing.NewBranchReferenceName(branch), c.Hash)); err != nil {
			return err
		}
		return wt.Checkout(&git.CheckoutOptions{Branch: plumbing.NewBranchReferenceName(branch), Force: true})
	}
	return wt.Checkout(&git.CheckoutOptions{Hash: c.Hash, Force: true})
}

var _ Engine = (*Builtin)(nil)
