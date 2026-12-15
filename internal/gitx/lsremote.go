package gitx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/go-git/go-git/v5"
	gitconfig "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/storage/memory"

	"github.com/bogware/bilge-pump/internal/redact"
)

// RemoteLister is implemented by engines that can list remote refs without
// fetching objects.
type RemoteLister interface {
	LsRemote(ctx context.Context, url string, creds Credentials) ([]Ref, error)
}

// LsRemote lists the refs of a remote repository (peeled tag entries and
// HEAD are omitted).
func (s *System) LsRemote(ctx context.Context, url string, creds Credentials) ([]Ref, error) {
	var out bytes.Buffer
	// Without a GIT_DIR, git would read the configuration of a repository in
	// the current directory, and fail if that one is damaged.
	noRepo := []string{"GIT_DIR=" + filepath.Join(os.TempDir(), "bilge-pump-no-repository")}
	err := s.run(ctx, gitCmd{creds: &creds, remote: url, env: noRepo, args: []string{"ls-remote", "--refs", "--", url}, stdout: &out})
	if err != nil {
		return nil, fmt.Errorf("listing remote refs of %s: %w", redact.URL(url), err)
	}
	var refs []Ref
	for _, line := range strings.Split(out.String(), "\n") {
		oid, name, ok := strings.Cut(strings.TrimSpace(line), "\t")
		if ok && strings.HasPrefix(name, "refs/") {
			refs = append(refs, Ref{Name: name, Target: oid})
		}
	}
	sort.Slice(refs, func(i, j int) bool { return refs[i].Name < refs[j].Name })
	return refs, nil
}

// LsRemote lists the refs of a remote repository.
func (b *Builtin) LsRemote(ctx context.Context, url string, creds Credentials) ([]Ref, error) {
	auth, err := builtinAuth(creds)
	if err != nil {
		return nil, err
	}
	rem := git.NewRemote(memory.NewStorage(), &gitconfig.RemoteConfig{Name: "origin", URLs: []string{url}})
	lst, err := rem.ListContext(ctx, &git.ListOptions{Auth: auth})
	if err != nil {
		if errors.Is(err, transport.ErrEmptyRemoteRepository) {
			return nil, nil
		}
		return nil, fmt.Errorf("listing remote refs of %s: %s", redact.URL(url), redact.Error(err))
	}
	var refs []Ref
	for _, r := range lst {
		if r.Type() == plumbing.HashReference && strings.HasPrefix(r.Name().String(), "refs/") && !strings.HasSuffix(r.Name().String(), "^{}") {
			refs = append(refs, Ref{Name: r.Name().String(), Target: r.Hash().String()})
		}
	}
	sort.Slice(refs, func(i, j int) bool { return refs[i].Name < refs[j].Name })
	return refs, nil
}

var (
	_ RemoteLister = (*System)(nil)
	_ RemoteLister = (*Builtin)(nil)
)
