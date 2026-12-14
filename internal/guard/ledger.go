package guard

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/gofrs/flock"
)

// Role of a ledger entry.
type Role string

// Roles.
const (
	RoleOwned     Role = "owned"
	RoleProtected Role = "protected"
)

// How an entry came to be.
type How string

// Origins.
const (
	HowCreated How = "created" // bilge-pump created it
	HowClaimed How = "claimed" // an empty plain-git remote bilge-pump populated
	HowAdopted How = "adopted" // an operator handed it to bilge-pump explicitly
	// HowContained: inside a project/org bilge-pump owns (writable, not deletable).
	HowContained How = "contained"
	HowBackup    How = "backup" // read by a backup (protected)
	HowRun       How = "run"    // protected for the duration of one run
	HowManual    How = "manual" // protected explicitly by an operator
)

// Entry is one ledger record.
type Entry struct {
	Resource
	Role  Role      `json:"role"`
	How   How       `json:"how"`
	RunID string    `json:"runId,omitempty"`
	Time  time.Time `json:"time"`
	Note  string    `json:"note,omitempty"`
}

// index matches resources by name, ID and URL.
type index struct {
	byName map[string]Entry
	byID   map[string]Entry
	byURL  map[string]Entry
}

func newIndex() index {
	return index{byName: map[string]Entry{}, byID: map[string]Entry{}, byURL: map[string]Entry{}}
}

func (ix index) add(e Entry) {
	if k := e.nameKey(); k != "" {
		ix.byName[k] = e
	}
	if k := e.idKey(); k != "" {
		ix.byID[k] = e
	}
	for _, u := range e.URLs {
		if k := NormalizeURL(u); k != "" {
			ix.byURL[k] = e
		}
	}
}

// match returns an entry that shares a name, ID or URL with r.
func (ix index) match(r Resource) (Entry, bool) {
	if k := r.idKey(); k != "" {
		if e, ok := ix.byID[k]; ok {
			return e, true
		}
	}
	if k := r.nameKey(); k != "" {
		if e, ok := ix.byName[k]; ok {
			return e, true
		}
	}
	for _, u := range r.URLs {
		if e, ok := ix.byURL[NormalizeURL(u)]; ok {
			return e, true
		}
	}
	return Entry{}, false
}

// Ledger records which remote resources bilge-pump owns and which are protected
// backup sources. A file-backed ledger is shared safely between processes on
// one host (file lock + atomic replace).
type Ledger struct {
	path string

	mu      sync.Mutex
	entries []Entry
	// loaded is the file the entries were read from (see loadLocked).
	loaded os.FileInfo
	owned  index
	prot   index
}

type ledgerFile struct {
	Version int     `json:"version"`
	Entries []Entry `json:"entries"`
}

// NewMemoryLedger returns a ledger that is not persisted.
func NewMemoryLedger() *Ledger {
	l := &Ledger{}
	l.rebuild()
	return l
}

// OpenLedger opens (or prepares to create) the ledger file at path.
func OpenLedger(path string) (*Ledger, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	l := &Ledger{path: path}
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.loadLocked(); err != nil {
		return nil, err
	}
	return l, nil
}

// Path returns the ledger file path ("" for a memory ledger).
func (l *Ledger) Path() string { return l.path }

func (l *Ledger) rebuild() {
	l.owned, l.prot = newIndex(), newIndex()
	for _, e := range l.entries {
		if e.Role == RoleOwned {
			l.owned.add(e)
		} else {
			l.prot.add(e)
		}
	}
}

// loadLocked reloads the file when it changed on disk. Caller holds l.mu.
func (l *Ledger) loadLocked() error {
	if l.path == "" {
		return nil
	}
	fi, err := os.Stat(l.path)
	if errors.Is(err, os.ErrNotExist) {
		l.entries, l.loaded = nil, nil
		l.rebuild()
		return nil
	}
	if err != nil {
		return err
	}
	// Every write replaces the file by rename, so a changed file is a
	// different file. Modification times alone are not enough: on Linux
	// two writes in quick succession can get the same timestamp.
	if l.loaded != nil && os.SameFile(fi, l.loaded) && fi.Size() == l.loaded.Size() &&
		fi.ModTime().Equal(l.loaded.ModTime()) && l.owned.byName != nil {
		return nil
	}
	data, err := os.ReadFile(l.path)
	if err != nil {
		return err
	}
	var f ledgerFile
	if err := json.Unmarshal(data, &f); err != nil {
		return fmt.Errorf("reading guard ledger %s: %w", l.path, err)
	}
	if f.Version != 1 {
		return fmt.Errorf("guard ledger %s has unsupported version %d", l.path, f.Version)
	}
	l.entries, l.loaded = f.Entries, pin(fi)
	l.rebuild()
	return nil
}

// update applies fn to the entries under the file lock and persists them.
func (l *Ledger) update(fn func([]Entry) []Entry) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.path == "" {
		l.entries = fn(l.entries)
		l.rebuild()
		return nil
	}
	fl := flock.New(l.path + ".lock")
	if err := fl.Lock(); err != nil {
		return fmt.Errorf("locking guard ledger: %w", err)
	}
	defer func() { _ = fl.Unlock() }()
	l.loaded = nil // force reload under the lock
	if err := l.loadLocked(); err != nil {
		return err
	}
	entries := fn(append([]Entry(nil), l.entries...))
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].Time.Before(entries[j].Time) })
	data, err := json.MarshalIndent(ledgerFile{Version: 1, Entries: entries}, "", "  ")
	if err != nil {
		return err
	}
	tmp := l.path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, l.path); err != nil {
		return err
	}
	l.entries = entries
	if fi, err := os.Stat(l.path); err == nil {
		l.loaded = pin(fi)
	} else {
		l.loaded = nil
	}
	l.rebuild()
	return nil
}

func (l *Ledger) refresh() {
	l.mu.Lock()
	defer l.mu.Unlock()
	_ = l.loadLocked() // on error keep the last good state
}

func (l *Ledger) ownedMatch(r Resource) (Entry, bool) {
	l.refresh()
	l.mu.Lock()
	defer l.mu.Unlock()
	e, ok := l.owned.match(r)
	if !ok {
		return Entry{}, false
	}
	// A resource with the same name but a different immutable ID is not the
	// one bilge-pump created (it was deleted and re-created by someone else).
	if r.ID != "" && e.ID != "" && !sameID(r, e.Resource) {
		return Entry{}, false
	}
	return e, true
}

func sameID(a, b Resource) bool { return a.idKey() == b.idKey() }

func (l *Ledger) protectedMatch(r Resource) (Entry, bool) {
	l.refresh()
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.prot.match(r)
}

// Own records an owned resource.
func (l *Ledger) Own(e Entry) error {
	if e.Time.IsZero() {
		e.Time = time.Now().UTC()
	}
	e.Role = RoleOwned
	return l.update(func(es []Entry) []Entry {
		return append(removeMatching(es, e.Resource, RoleOwned), e)
	})
}

// Protect records protected resources (backup sources).
func (l *Ledger) Protect(runID string, rs ...Resource) error {
	if len(rs) == 0 {
		return nil
	}
	// Skip the write when everything is already recorded identically.
	l.refresh()
	l.mu.Lock()
	missing := false
	for _, r := range rs {
		if e, ok := l.prot.match(r); !ok || !covers(e.Resource, r) {
			missing = true
			break
		}
	}
	l.mu.Unlock()
	if !missing {
		return nil
	}
	now := time.Now().UTC()
	return l.update(func(es []Entry) []Entry {
		for _, r := range rs {
			es = append(removeMatching(es, r, RoleProtected), Entry{Resource: merge(es, r), Role: RoleProtected, How: HowBackup, RunID: runID, Time: now})
		}
		return es
	})
}

// covers reports whether a already carries every identifier of b.
func covers(a, b Resource) bool {
	if b.ID != "" && a.ID != b.ID {
		return false
	}
	if b.nameKey() != "" && a.nameKey() != b.nameKey() {
		return false
	}
	have := map[string]bool{}
	for _, u := range a.URLs {
		have[NormalizeURL(u)] = true
	}
	for _, u := range b.URLs {
		if !have[NormalizeURL(u)] {
			return false
		}
	}
	return true
}

// merge combines r with the identifiers of an existing protected entry for
// the same resource, so a rename keeps the old name protected too.
func merge(es []Entry, r Resource) Resource {
	ix := newIndex()
	for _, e := range es {
		if e.Role == RoleProtected {
			ix.add(e)
		}
	}
	if old, ok := ix.match(r); ok {
		seen := map[string]bool{}
		for _, u := range r.URLs {
			seen[NormalizeURL(u)] = true
		}
		for _, u := range old.URLs {
			if !seen[NormalizeURL(u)] {
				r.URLs = append(r.URLs, u)
			}
		}
		if r.ID == "" {
			r.ID = old.ID
		}
	}
	return r
}

func removeMatching(es []Entry, r Resource, role Role) []Entry {
	ix := newIndex()
	ix.add(Entry{Resource: r})
	out := es[:0]
	for _, e := range es {
		if e.Role == role {
			if _, ok := ix.match(e.Resource); ok {
				continue
			}
		}
		out = append(out, e)
	}
	return out
}

// Adopt records an existing resource as owned at an operator's explicit
// request. Protected resources are refused.
func (l *Ledger) Adopt(r Resource, note string) error {
	for _, c := range append([]Resource{r}, Containers(r)...) {
		if e, ok := l.protectedMatch(c); ok {
			return denied("adopting %s refused: it is (inside) backup source %s", r, e.Resource)
		}
	}
	return l.Own(Entry{Resource: r, How: HowAdopted, Note: note})
}

// Forget removes owned entries matching r (protected entries stay).
func (l *Ledger) Forget(r Resource) error {
	return l.update(func(es []Entry) []Entry { return removeMatching(es, r, RoleOwned) })
}

// Entries returns a copy of all entries.
func (l *Ledger) Entries() []Entry {
	l.refresh()
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]Entry(nil), l.entries...)
}

// pin resolves fi's file identity now. On Windows os.SameFile looks the
// identity up by path on first use, which for a stored FileInfo would
// silently resolve to whatever file has that path by then.
func pin(fi os.FileInfo) os.FileInfo {
	_ = os.SameFile(fi, fi)
	return fi
}
