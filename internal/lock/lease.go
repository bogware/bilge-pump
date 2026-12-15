package lock

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bogware/bilge-pump/internal/storage"
)

// leaseDoc is the JSON stored in a lease object.
type leaseDoc struct {
	Owner   string    `json:"owner"`
	Token   string    `json:"token"`
	Expires time.Time `json:"expires"`
	Renewed time.Time `json:"renewed"`
	// Scope identifies the process-ID namespace the owner's PID belongs to
	// (see procScope). A dead-owner takeover needs it to match ours.
	Scope string `json:"scope,omitempty"`
}

// Lease is a time-limited exclusive claim on a storage key.
//
// On backends with AtomicCreate the claim is made with a conditional put and
// is exclusive. On other backends the lease is written and read back to
// confirm ownership: this detects most races but two writers that interleave
// precisely can both believe they won. Formats therefore only use leases as
// a guard against accidental concurrent runs, never as the sole integrity
// mechanism (snapshot objects are written under unique IDs).
type Lease struct {
	b     storage.Backend
	key   string
	owner string
	ttl   time.Duration

	mu    sync.Mutex
	token string
	held  bool
}

func newToken() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func readLease(ctx context.Context, b storage.Backend, key string) (*leaseDoc, error) {
	rc, err := b.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, 64<<10))
	if err != nil {
		return nil, err
	}
	var d leaseDoc
	if err := json.Unmarshal(data, &d); err != nil {
		// A corrupt lease is treated as expired.
		return &leaseDoc{}, nil
	}
	return &d, nil
}

func writeLease(ctx context.Context, b storage.Backend, key string, d leaseDoc, ifNotExists bool) error {
	data, err := json.Marshal(d)
	if err != nil {
		return err
	}
	return b.Put(ctx, key, bytes.NewReader(data), int64(len(data)), storage.PutOptions{ContentType: "application/json", IfNotExists: ifNotExists})
}

// Hooks for tests.
var (
	processAlive  = processRunning
	localHostname = os.Hostname
	localScope    = procScope
)

// ownerGone reports whether a lease owner of the form "<host>/<pid>" (see
// format/internal/common.Owner) names a process on this host that is no
// longer running, i.e. a writer that crashed or was killed without releasing
// its lease. It is conservative: other hosts, unparsable owners, this
// process's own PID and any doubt about the process count as alive, so such
// leases are only taken over once they expire. Hosts sharing a destination
// must have distinct host names. The lease's scope must also equal ours:
// containers that share a host name (e.g. replicas started with the same
// hostname) have separate PID namespaces, and a PID from another namespace
// says nothing about this one. An empty scope never matches.
func ownerGone(owner, scope string) bool {
	if scope == "" || scope != localScope() {
		return false
	}
	i := strings.LastIndexByte(owner, '/')
	if i <= 0 {
		return false
	}
	pid, err := strconv.Atoi(owner[i+1:])
	if err != nil || pid <= 0 || pid == os.Getpid() {
		return false
	}
	host, err := localHostname()
	if err != nil || host == "" || host != owner[:i] {
		return false
	}
	return !processAlive(pid)
}

// AcquireLease claims key for owner for ttl. A lease whose expiry has
// passed, or whose owner is a process on this host that is no longer
// running, may be taken over. It returns ErrLeaseHeld when another owner
// holds a live lease.
func AcquireLease(ctx context.Context, b storage.Backend, key, owner string, ttl time.Duration) (*Lease, error) {
	if ttl <= 0 {
		return nil, errors.New("lease ttl must be positive")
	}
	l := &Lease{b: b, key: key, owner: owner, ttl: ttl, token: newToken()}
	now := time.Now().UTC()
	doc := leaseDoc{Owner: owner, Token: l.token, Expires: now.Add(ttl), Renewed: now, Scope: localScope()}
	atomic := b.Capabilities().AtomicCreate

	existing, err := readLease(ctx, b, key)
	switch {
	case err == nil:
		if existing.Expires.After(now) && existing.Token != "" && !ownerGone(existing.Owner, existing.Scope) {
			return nil, fmt.Errorf("%w: %s (expires %s)", ErrLeaseHeld, existing.Owner, existing.Expires.Format(time.RFC3339))
		}
		// Stale: take over by deleting then recreating. On a bucket with
		// default retention the stale lease cannot be deleted; overwrite it
		// (a new object version) and confirm by reading it back instead.
		if err := b.Delete(ctx, key); err != nil {
			if !errors.Is(err, storage.ErrImmutable) {
				return nil, fmt.Errorf("removing stale lease: %w", err)
			}
			atomic = false
		}
	case storage.IsNotFound(err):
	default:
		return nil, fmt.Errorf("reading lease: %w", err)
	}

	if err := writeLease(ctx, b, key, doc, atomic); err != nil {
		if errors.Is(err, storage.ErrAlreadyExists) {
			return nil, fmt.Errorf("%w: lost race acquiring %s", ErrLeaseHeld, key)
		}
		return nil, fmt.Errorf("writing lease: %w", err)
	}
	if !atomic {
		got, err := readLease(ctx, b, key)
		if err != nil {
			return nil, fmt.Errorf("confirming lease: %w", err)
		}
		if got.Token != l.token {
			return nil, fmt.Errorf("%w: lost race acquiring %s to %s", ErrLeaseHeld, key, got.Owner)
		}
	}
	l.held = true
	return l, nil
}

// Renew extends the lease by its ttl. It fails if ownership was lost.
func (l *Lease) Renew(ctx context.Context) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.held {
		return errors.New("lease not held")
	}
	cur, err := readLease(ctx, l.b, l.key)
	if err != nil {
		return fmt.Errorf("renewing lease: %w", err)
	}
	if cur.Token != l.token {
		l.held = false
		return fmt.Errorf("%w: lease %s was taken over by %s", ErrLeaseHeld, l.key, cur.Owner)
	}
	now := time.Now().UTC()
	return writeLease(ctx, l.b, l.key, leaseDoc{Owner: l.owner, Token: l.token, Expires: now.Add(l.ttl), Renewed: now, Scope: localScope()}, false)
}

// Release deletes the lease if still owned. Safe to call more than once, also
// after an error.
func (l *Lease) Release(ctx context.Context) error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.held {
		return nil
	}
	cur, err := readLease(ctx, l.b, l.key)
	if err != nil && !storage.IsNotFound(err) {
		return err
	}
	if err == nil && cur.Token == l.token {
		err = l.b.Delete(ctx, l.key)
		if errors.Is(err, storage.ErrImmutable) {
			// Default retention on the bucket keeps the lease object; mark it
			// released by overwriting it with an expired, tokenless lease.
			now := time.Now().UTC()
			err = writeLease(ctx, l.b, l.key, leaseDoc{Owner: l.owner, Expires: now, Renewed: now}, false)
		}
		if err != nil {
			return err // still held, so that the caller can try again
		}
	}
	l.held = false
	return nil
}

// KeepAlive renews the lease every ttl/3 until ctx is done. Errors are
// delivered to onErr (may be nil).
func (l *Lease) KeepAlive(ctx context.Context, onErr func(error)) {
	t := time.NewTicker(l.ttl / 3)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := l.Renew(ctx); err != nil && onErr != nil && ctx.Err() == nil {
				onErr(err)
			}
		}
	}
}

// WaitLease is AcquireLease, but waits up to wait for another holder to
// release the lease.
func WaitLease(ctx context.Context, b storage.Backend, key, owner string, ttl, wait time.Duration) (*Lease, error) {
	deadline := time.Now().Add(wait)
	for {
		l, err := AcquireLease(ctx, b, key, owner, ttl)
		if err == nil || !errors.Is(err, ErrLeaseHeld) || time.Now().After(deadline) {
			return l, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// Hold renews the lease in the background until release is called, which
// also gives it up.
func (l *Lease) Hold(ctx context.Context) (release func()) {
	ctx = context.WithoutCancel(ctx)
	kctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); l.KeepAlive(kctx, nil) }()
	return func() {
		cancel()
		<-done
		rctx, rcancel := context.WithTimeout(ctx, 30*time.Second)
		defer rcancel()
		// Others wait for the whole ttl if this fails.
		for range 3 {
			if l.Release(rctx) == nil {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
}
