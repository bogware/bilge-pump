package guard

import (
	"context"
	"fmt"

	"github.com/bogware/bilge-pump/internal/gitx"
)

// Git wraps a git engine so that pushes need a write-mode guard on the
// context and an owned, unprotected remote, and every URL fetched from is
// recorded as protected. Optional interfaces of the wrapped engine
// (gitx.RemoteLister) stay available.
func Git(e gitx.Engine) gitx.Engine {
	if e == nil {
		return nil
	}
	if _, ok := e.(*guardedGit); ok {
		return e
	}
	g := &guardedGit{Engine: e}
	if l, ok := e.(gitx.RemoteLister); ok {
		return &guardedLister{guardedGit: g, lister: l}
	}
	return g
}

type guardedGit struct {
	gitx.Engine
}

// Unwrap returns the wrapped engine.
func (g *guardedGit) Unwrap() gitx.Engine { return g.Engine }

func checkPush(ctx context.Context, url string) error {
	return FromContext(ctx).CheckPush(url) // nil guard refuses
}

// protectFetch records a fetched URL as a protected backup source when the
// guard captures sources (NewCapture). Other runs fetch from replicas or
// from what they restored, which must stay writable.
func protectFetch(ctx context.Context, url string) error {
	if g := FromContext(ctx); g != nil && g.protectFetches {
		return g.ProtectURL(url)
	}
	return nil
}

func (g *guardedGit) Mirror(ctx context.Context, url, dir string, opts gitx.MirrorOptions) error {
	if err := protectFetch(ctx, url); err != nil {
		return err
	}
	return g.Engine.Mirror(ctx, url, dir, opts)
}

func (g *guardedGit) LFSFetchAll(ctx context.Context, dir, url, lfsDir string, creds gitx.Credentials) (gitx.LFSStats, error) {
	if err := protectFetch(ctx, url); err != nil {
		return gitx.LFSStats{}, err
	}
	return g.Engine.LFSFetchAll(ctx, dir, url, lfsDir, creds)
}

func (g *guardedGit) Push(ctx context.Context, dir, url string, opts gitx.PushOptions) error {
	if err := checkPush(ctx, url); err != nil {
		return err
	}
	return g.Engine.Push(ctx, dir, url, opts)
}

func (g *guardedGit) LFSPushAll(ctx context.Context, dir, url, lfsDir string, creds gitx.Credentials) error {
	if err := checkPush(ctx, url); err != nil {
		return err
	}
	return g.Engine.LFSPushAll(ctx, dir, url, lfsDir, creds)
}

type guardedLister struct {
	*guardedGit
	lister gitx.RemoteLister
}

func (g *guardedLister) LsRemote(ctx context.Context, url string, creds gitx.Credentials) ([]gitx.Ref, error) {
	return g.lister.LsRemote(ctx, url, creds)
}

// ClaimRemote makes sure the guard on ctx lets bilge-pump push to a git remote:
// the remote must already be owned (created or claimed by bilge-pump earlier), or
// be empty, in which case it is claimed. A non-empty remote bilge-pump did not
// populate is refused. lister may be nil if the engine cannot list remotes.
func ClaimRemote(ctx context.Context, lister gitx.RemoteLister, url string, creds gitx.Credentials) error {
	g := FromContext(ctx)
	if g.OwnsURL(url) {
		return nil
	}
	if err := g.CheckCreate(Resource{Provider: "git", Kind: KindRemote, URLs: []string{url}}); err != nil {
		return err
	}
	if lister == nil {
		return denied("cannot confirm that %s is empty with this git engine; use the system git engine", RedactURL(url))
	}
	refs, err := lister.LsRemote(ctx, url, creds)
	if err != nil {
		return fmt.Errorf("checking %s before writing to it: %w", RedactURL(url), err)
	}
	if len(refs) > 0 {
		return denied("%s already has %d refs and bilge-pump did not create it; use a new, empty repository (or `bilge-pump guard adopt` it if it is dedicated to bilge-pump)", RedactURL(url), len(refs))
	}
	return g.ClaimEmptyRemote(url)
}
