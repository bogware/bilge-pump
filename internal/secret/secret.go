// Package secret resolves config.SecretRef values from environment
// variables, files, the OS keychain and cloud secret managers.
//
// Resolved values are cached for the lifetime of a Resolver and registered
// with internal/redact so they never appear in logs or error messages.
package secret

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/redact"
)

// Backend resolves references for one scheme. value is the part after
// "scheme:".
type Backend interface {
	Resolve(ctx context.Context, value string) (string, error)
}

// BackendFunc adapts a function to Backend.
type BackendFunc func(ctx context.Context, value string) (string, error)

// Resolve implements Backend.
func (f BackendFunc) Resolve(ctx context.Context, value string) (string, error) { return f(ctx, value) }

var (
	regMu    sync.RWMutex
	registry = map[string]Backend{}
)

// Register adds a scheme backend. Cloud backends register from their own
// files so that the core stays dependency-light in tests.
func Register(scheme string, b Backend) {
	regMu.Lock()
	defer regMu.Unlock()
	registry[scheme] = b
}

// Schemes returns registered schemes.
func Schemes() []string {
	regMu.RLock()
	defer regMu.RUnlock()
	out := make([]string, 0, len(registry))
	for k := range registry {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Resolver resolves and caches secret references.
type Resolver struct {
	mu    sync.Mutex
	cache map[config.SecretRef]string
	// OnPlain is called when a plain: reference is used (to warn).
	OnPlain func(ref string)
}

// NewResolver returns a resolver with an empty cache.
func NewResolver() *Resolver {
	return &Resolver{cache: map[config.SecretRef]string{}}
}

// Resolve returns the secret value for ref. An empty ref yields "".
func (r *Resolver) Resolve(ctx context.Context, ref config.SecretRef) (string, error) {
	if ref == "" {
		return "", nil
	}
	r.mu.Lock()
	if v, ok := r.cache[ref]; ok {
		r.mu.Unlock()
		return v, nil
	}
	r.mu.Unlock()

	scheme, value, ok := strings.Cut(string(ref), ":")
	if !ok {
		return "", errors.New("secret reference is missing a scheme (e.g. env:NAME)")
	}
	if scheme == "plain" && r.OnPlain != nil {
		r.OnPlain(string(ref))
	}
	regMu.RLock()
	b, ok := registry[scheme]
	regMu.RUnlock()
	if !ok {
		return "", fmt.Errorf("unsupported secret scheme %q (available: %s)", scheme, strings.Join(Schemes(), ", "))
	}
	v, err := b.Resolve(ctx, value)
	if err != nil {
		// Never include the resolved value; the reference itself is not secret.
		return "", fmt.Errorf("resolving secret %s: %w", ref, err)
	}
	redact.Register(v)
	r.mu.Lock()
	r.cache[ref] = v
	r.mu.Unlock()
	return v, nil
}

// Func returns the resolver as a function value for packages that should
// not depend on this package.
func (r *Resolver) Func() func(context.Context, config.SecretRef) (string, error) {
	return r.Resolve
}

// Lookup adapts the resolver to the string-typed signature used by storage.
func (r *Resolver) Lookup(ctx context.Context, ref string) (string, error) {
	return r.Resolve(ctx, config.SecretRef(ref))
}

func init() {
	Register("env", BackendFunc(func(_ context.Context, name string) (string, error) {
		v, ok := os.LookupEnv(name)
		if !ok {
			return "", fmt.Errorf("environment variable %s is not set", name)
		}
		return v, nil
	}))
	Register("file", BackendFunc(func(_ context.Context, path string) (string, error) {
		b, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		return strings.TrimRight(string(b), "\r\n"), nil
	}))
	Register("plain", BackendFunc(func(_ context.Context, v string) (string, error) { return v, nil }))
}
