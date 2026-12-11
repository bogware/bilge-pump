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

// AcquireLease claims key for owner for ttl. A lease whose expiry has
// passed may be taken over. It returns ErrLeaseHeld when another owner holds
// a live lease.
func AcquireLease(ctx context.Context, b storage.Backend, key, owner string, ttl time.Duration) (*Lease, error) {
	if ttl <= 0 {
		return nil, errors.New("lease ttl must be positive")
	}
	l := &Lease{b: b, key: key, owner: owner, ttl: ttl, token: newToken()}
	now := time.Now().UTC()
	doc := leaseDoc{Owner: owner, Token: l.token, Expires: now.Add(ttl), Renewed: now}
	atomic := b.Capabilities().AtomicCreate

	existing, err := readLease(ctx, b, key)
	switch {
	case err == nil:
		if existing.Expires.After(now) && existing.Token != "" {
			return nil, fmt.Errorf("%w: %s (expires %s)", ErrLeaseHeld, existing.Owner, existing.Expires.Format(time.RFC3339))
		}
		// Stale: take over by deleting then recreating.
		if err := b.Delete(ctx, key); err != nil {
			return nil, fmt.Errorf("removing stale lease: %w", err)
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
	return writeLease(ctx, l.b, l.key, leaseDoc{Owner: l.owner, Token: l.token, Expires: now.Add(l.ttl), Renewed: now}, false)
}

// Release deletes the lease if still owned. Safe to call more than once.
func (l *Lease) Release(ctx context.Context) error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.held {
		return nil
	}
	l.held = false
	cur, err := readLease(ctx, l.b, l.key)
	if err != nil {
		if storage.IsNotFound(err) {
			return nil
		}
		return err
	}
	if cur.Token != l.token {
		return nil
	}
	return l.b.Delete(ctx, l.key)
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
