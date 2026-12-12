// Package plaingit implements a provider for arbitrary git remotes (any
// server reachable over https://, ssh:// or scp-like URLs). It only provides
// git data (all refs, LFS and an optional wiki remote). Restoring to plain git
// servers is done with the engine's "git" restore target, so EnsureRepo and
// Import are not supported.
package plaingit

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"strings"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/gitx"
	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/provider"
)

// Kind is the provider type name.
const Kind = "plaingit"

// skipReason is recorded for every non-git artifact kind.
const skipReason = "plain git sources only provide git data"

func init() { provider.Register(Kind, New) }

// Provider backs up a fixed list of git remotes.
type Provider struct {
	name    string
	repos   []config.PlainGitRepo
	secrets func(ctx context.Context, ref config.SecretRef) (string, error)
}

// New constructs the provider from a source configuration.
func New(_ context.Context, src config.Source, opts provider.Options) (provider.Provider, error) {
	if src.PlainGit == nil || len(src.PlainGit.Repositories) == 0 {
		return nil, errors.New("plaingit: at least one repository is required")
	}
	secrets := opts.Secrets
	if secrets == nil {
		secrets = func(context.Context, config.SecretRef) (string, error) {
			return "", errors.New("no secret resolver configured")
		}
	}
	p := &Provider{name: src.Name, repos: src.PlainGit.Repositories, secrets: secrets}
	seen := map[string]bool{}
	for i, r := range p.repos {
		u, err := unitFor(src.Name, r)
		if err != nil {
			return nil, fmt.Errorf("plaingit: repositories[%d]: %w", i, err)
		}
		if seen[u.Key()] {
			return nil, fmt.Errorf("plaingit: repositories[%d]: duplicate repository %s (set a distinct name)", i, u.DisplayName())
		}
		seen[u.Key()] = true
	}
	return p, nil
}

// Name implements provider.Provider.
func (p *Provider) Name() string { return p.name }

// Kind implements provider.Provider.
func (p *Provider) Kind() string { return Kind }

// Capabilities implements provider.Provider.
func (p *Provider) Capabilities() provider.Capabilities {
	return provider.Capabilities{
		Backup:    model.NewArtifactSet(model.ArtifactGit, model.ArtifactLFS, model.ArtifactWiki),
		Restore:   model.ArtifactSet{},
		UnitTypes: []model.UnitType{model.UnitRepo},
	}
}

// Check validates every URL and resolves every referenced secret. It does
// not contact the remotes.
func (p *Provider) Check(ctx context.Context) (provider.CheckResult, error) {
	res := provider.CheckResult{Summary: fmt.Sprintf("%d git remote(s) configured; URLs and credentials resolve (remotes are not contacted)", len(p.repos))}
	var errs []error
	for _, r := range p.repos {
		u, err := unitFor(p.name, r)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if _, err := p.credentials(ctx, r); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", u.DisplayName(), err))
		}
		if isHTTPURL(r.URL) && strings.HasPrefix(strings.ToLower(r.URL), "http://") {
			res.Warnings = append(res.Warnings, fmt.Sprintf("%s uses unencrypted http://", u.DisplayName()))
		}
		if r.KnownHosts != "" {
			if _, err := os.Stat(r.KnownHosts); err != nil {
				errs = append(errs, fmt.Errorf("%s: knownHosts: %w", u.DisplayName(), err))
			}
		}
	}
	return res, errors.Join(errs...)
}

// Discover emits one repository unit per configured remote.
func (p *Provider) Discover(ctx context.Context, fn func(model.Unit) error) error {
	for _, r := range p.repos {
		if err := ctx.Err(); err != nil {
			return err
		}
		u, err := unitFor(p.name, r)
		if err != nil {
			return err
		}
		if err := fn(u); err != nil {
			return err
		}
	}
	return nil
}

// GitCredentials implements provider.Provider.
func (p *Provider) GitCredentials(ctx context.Context, u model.Unit) (gitx.Credentials, error) {
	for _, r := range p.repos {
		ru, err := unitFor(p.name, r)
		if err != nil {
			continue
		}
		if ru.Key() == u.Key() {
			return p.credentials(ctx, r)
		}
	}
	return gitx.Credentials{}, fmt.Errorf("plaingit: unknown repository %s", u.DisplayName())
}

func (p *Provider) credentials(ctx context.Context, r config.PlainGitRepo) (gitx.Credentials, error) {
	var c gitx.Credentials
	c.Username = r.Username
	pw, err := p.secrets(ctx, r.Password)
	if err != nil {
		return c, fmt.Errorf("password: %w", err)
	}
	c.Password = pw
	key, err := p.secrets(ctx, r.SSHKey)
	if err != nil {
		return c, fmt.Errorf("sshKey: %w", err)
	}
	if key != "" {
		c.SSHKey = []byte(key)
	}
	pass, err := p.secrets(ctx, r.SSHKeyPassphrase)
	if err != nil {
		return c, fmt.Errorf("sshKeyPassphrase: %w", err)
	}
	c.SSHKeyPassphrase = pass
	c.KnownHostsFile = r.KnownHosts
	if c.Password != "" && c.Username == "" {
		// Most servers accept any non-empty user name with a token password.
		c.Username = "git"
	}
	return c, nil
}

// Export records every requested non-git kind as skipped.
func (p *Provider) Export(_ context.Context, _ model.Unit, kinds model.ArtifactSet, w provider.MetadataWriter) error {
	for _, k := range kinds.Sorted() {
		switch k {
		case model.ArtifactGit, model.ArtifactPullRefs, model.ArtifactLFS, model.ArtifactWiki:
			continue
		}
		w.Skip(k, skipReason)
	}
	return nil
}

// EnsureRepo is not supported; use the engine's git restore target.
func (p *Provider) EnsureRepo(context.Context, provider.RepoTarget, *model.UnitManifest) (model.Unit, error) {
	return model.Unit{}, fmt.Errorf("plaingit cannot create repositories; restore with a git target URL instead: %w", provider.ErrNotImplemented)
}

// Import is not supported; plain git sources carry no metadata.
func (p *Provider) Import(context.Context, model.Unit, model.ArtifactSet, provider.MetadataReader, provider.ImportOptions) (*provider.ImportReport, error) {
	return nil, fmt.Errorf("plaingit has no metadata to import: %w", provider.ErrNotImplemented)
}

func isHTTPURL(raw string) bool {
	l := strings.ToLower(raw)
	return strings.HasPrefix(l, "https://") || strings.HasPrefix(l, "http://")
}

// splitRemote returns host and repository path for https://, ssh://, git://,
// file:// and scp-like (user@host:path) URLs.
func splitRemote(raw string) (host, repoPath string, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", errors.New("url is empty")
	}
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil {
			return "", "", fmt.Errorf("invalid url: %w", err)
		}
		switch strings.ToLower(u.Scheme) {
		case "https", "http", "ssh", "git", "git+ssh", "ssh+git":
			if u.Host == "" {
				return "", "", errors.New("url has no host")
			}
			return u.Hostname(), strings.Trim(u.Path, "/"), nil
		case "file":
			return "local", strings.Trim(filepath2slash(u.Path), "/"), nil
		default:
			return "", "", fmt.Errorf("unsupported url scheme %q", u.Scheme)
		}
	}
	// scp-like: [user@]host:path. A single-letter "host" is a Windows drive.
	if c := strings.Index(raw, ":"); c > 0 && !strings.ContainsAny(raw[:c], "/\\") {
		h := raw[:c]
		if at := strings.LastIndex(h, "@"); at >= 0 {
			h = h[at+1:]
		}
		if len(h) > 1 {
			return h, strings.Trim(raw[c+1:], "/"), nil
		}
	}
	// Local path.
	return "local", strings.Trim(filepath2slash(raw), "/"), nil
}

func filepath2slash(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	if len(p) >= 2 && p[1] == ':' { // drop Windows drive letter
		p = p[2:]
	}
	return p
}

// unitFor builds the unit for a configured repository. Owner/Name come
// from r.Name ("owner/name" or "name") or the URL path.
func unitFor(source string, r config.PlainGitRepo) (model.Unit, error) {
	host, repoPath, err := splitRemote(r.URL)
	if err != nil {
		return model.Unit{}, err
	}
	nameSrc := r.Name
	if nameSrc == "" {
		nameSrc = repoPath
	}
	nameSrc = strings.TrimSuffix(strings.Trim(nameSrc, "/"), ".git")
	if nameSrc == "" {
		return model.Unit{}, fmt.Errorf("cannot derive a repository name from %q; set name", r.URL)
	}
	owner, name := path.Split(nameSrc)
	owner = strings.Trim(owner, "/")
	if owner == "" {
		owner = "_"
	}
	info := &model.RepoInfo{CloneURL: r.URL, WikiURL: r.WikiURL, HasWiki: r.WikiURL != ""}
	if !isHTTPURL(r.URL) && strings.Contains(r.URL, "@") {
		info.SSHURL = r.URL
	}
	return model.Unit{
		Type:     model.UnitRepo,
		Provider: Kind,
		Source:   source,
		Host:     host,
		Owner:    owner,
		Name:     name,
		Repo:     info,
	}, nil
}
