// Package storage defines the object storage abstraction used by backup
// formats, and a registry of backend implementations.
//
// Keys are slash-separated relative paths ("units/github/.../snap.json").
// Backends map them onto their native namespace below a configured prefix.
// Implementations must be safe for concurrent use.
package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"sync"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
)

// Sentinel errors. Backends wrap these so callers can use errors.Is.
var (
	ErrNotFound      = errors.New("object not found")
	ErrImmutable     = errors.New("object is protected by retention or legal hold")
	ErrNotSupported  = errors.New("operation not supported by this storage backend")
	ErrAlreadyExists = errors.New("object already exists")
)

// RetentionMode is the WORM mode applied to an object.
type RetentionMode string

// Retention modes. Governance can be bypassed by privileged principals;
// compliance cannot be shortened by anyone until it expires.
const (
	RetentionNone       RetentionMode = ""
	RetentionGovernance RetentionMode = "governance"
	RetentionCompliance RetentionMode = "compliance"
)

// ObjectInfo describes a stored object.
type ObjectInfo struct {
	Key          string
	Size         int64
	ModTime      time.Time
	ETag         string
	ContentType  string
	Metadata     map[string]string
	RetainUntil  time.Time
	Retention    RetentionMode
	LegalHold    bool
	StorageClass string
}

// PutOptions control how an object is written.
type PutOptions struct {
	ContentType  string
	Metadata     map[string]string
	StorageClass string
	// IfNotExists makes the put fail with ErrAlreadyExists when the key exists
	// (used for locks / leases). Backends that cannot guarantee atomicity
	// return ErrNotSupported.
	IfNotExists bool
	// Retention / legal hold applied at write time (requires Immutable support).
	RetainUntil time.Time
	Retention   RetentionMode
	LegalHold   bool
}

// Capabilities advertises optional backend features.
type Capabilities struct {
	ObjectLock    bool // per-object retain-until (WORM)
	LegalHold     bool
	Versioning    bool
	AtomicCreate  bool // IfNotExists honoured atomically
	RangeRead     bool
	StorageClass  bool
	ServerSideEnc bool
}

// Backend is an object store.
type Backend interface {
	// Name is the configured destination storage name (for logs/metrics).
	Name() string
	// Kind is the backend type, e.g. "s3".
	Kind() string
	Capabilities() Capabilities

	// Put writes an object. size may be -1 when unknown.
	Put(ctx context.Context, key string, r io.Reader, size int64, opts PutOptions) error
	// Get opens an object for reading. Returns ErrNotFound if missing.
	Get(ctx context.Context, key string) (io.ReadCloser, error)
	// GetRange reads length bytes from offset (length < 0 = to end).
	GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error)
	// Stat returns object metadata. Returns ErrNotFound if missing.
	Stat(ctx context.Context, key string) (ObjectInfo, error)
	// List calls fn for every object whose key starts with prefix, in
	// lexical key order where the backend supports it. Returning an error
	// from fn stops iteration and is returned.
	List(ctx context.Context, prefix string, fn func(ObjectInfo) error) error
	// Delete removes an object. Missing objects are not an error. Returns
	// ErrImmutable if retention/legal hold prevents deletion.
	Delete(ctx context.Context, key string) error
	// Close releases resources.
	Close() error
}

// Immutable is implemented by backends supporting WORM retention.
type Immutable interface {
	// SetRetention sets or extends the retain-until date of an object.
	SetRetention(ctx context.Context, key string, mode RetentionMode, until time.Time) error
	// SetLegalHold places or releases a legal hold.
	SetLegalHold(ctx context.Context, key string, on bool) error
}

// Factory builds a backend from configuration. Secrets referenced by the
// config have already been resolved into cfg by the caller (see
// config.ResolvedSecrets) — factories receive a Resolver to look them up.
type Factory func(ctx context.Context, name string, cfg config.Storage, secrets SecretLookup) (Backend, error)

// SecretLookup resolves a secret reference (e.g. "env:AWS_SECRET") to its
// value. An empty reference returns "", nil.
type SecretLookup func(ctx context.Context, ref string) (string, error)

var (
	mu        sync.RWMutex
	factories = map[string]Factory{}
)

// Register makes a backend kind available. Called from backend packages'
// init functions.
func Register(kind string, f Factory) {
	mu.Lock()
	defer mu.Unlock()
	if _, dup := factories[kind]; dup {
		panic("storage: duplicate registration of " + kind)
	}
	factories[kind] = f
}

// Kinds returns registered backend kinds, sorted.
func Kinds() []string {
	mu.RLock()
	defer mu.RUnlock()
	out := make([]string, 0, len(factories))
	for k := range factories {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Open builds a backend for cfg.
func Open(ctx context.Context, name string, cfg config.Storage, secrets SecretLookup) (Backend, error) {
	mu.RLock()
	f, ok := factories[cfg.Type]
	mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("unknown storage type %q (available: %v)", cfg.Type, Kinds())
	}
	return f(ctx, name, cfg, secrets)
}

// IsNotFound reports whether err wraps ErrNotFound.
func IsNotFound(err error) bool { return errors.Is(err, ErrNotFound) }
