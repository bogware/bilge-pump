package keyring

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"io"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/bogware/bilge-pump/internal/storage"
)

const testPass = "correct horse battery staple"

func mustPass(t *testing.T, p string) *PassphraseWrapper {
	t.Helper()
	w, err := NewPassphraseWrapper(p)
	if err != nil {
		t.Fatal(err)
	}
	w.WorkFactor = 10 // keep tests fast
	return w
}

func mustAge(t *testing.T) (*AgeWrapper, *age.X25519Identity) {
	t.Helper()
	id, err := age.GenerateX25519Identity() //nolint:staticcheck // keyring identities are X25519 by design (see keyring package)
	if err != nil {
		t.Fatal(err)
	}
	w, err := NewAgeWrapper([]string{id.Recipient().String()}, id.String())
	if err != nil {
		t.Fatal(err)
	}
	return w, id
}

func encrypt(t *testing.T, k *Keyring, msg string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w, err := k.Encrypt(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(w, msg); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func decrypt(t *testing.T, k *Keyring, ct []byte) string {
	t.Helper()
	r, err := k.Decrypt(bytes.NewReader(ct))
	if err != nil {
		t.Fatalf("decrypt: %v", err)
	}
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestPassphraseTooShort(t *testing.T) {
	if _, err := NewPassphraseWrapper("short"); err == nil {
		t.Fatal("expected error")
	}
}

func TestCreateUnlockPassphrase(t *testing.T) {
	ctx := context.Background()
	pw := mustPass(t, testPass)
	k, err := Create(ctx, []Wrapper{pw})
	if err != nil {
		t.Fatal(err)
	}
	ct := encrypt(t, k, "hello")

	b, err := Marshal(k.File())
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(b, []byte("AGE-SECRET-KEY")) {
		t.Fatal("keyring file contains a plaintext identity")
	}
	f, err := Unmarshal(b)
	if err != nil {
		t.Fatal(err)
	}
	k2, err := Unlock(ctx, f, []Wrapper{mustPass(t, testPass)})
	if err != nil {
		t.Fatal(err)
	}
	if got := decrypt(t, k2, ct); got != "hello" {
		t.Fatalf("got %q", got)
	}
	if k2.Recipient() != k.Recipient() {
		t.Fatal("recipient changed across unlock")
	}

	if _, err := Unlock(ctx, f, []Wrapper{mustPass(t, "wrong passphrase entirely")}); err == nil {
		t.Fatal("wrong passphrase unlocked keyring")
	}
	if _, err := Create(ctx, nil); err == nil {
		t.Fatal("create without wrappers succeeded")
	}
}

func TestAnyWrapperUnlocks(t *testing.T) {
	ctx := context.Background()
	aw, _ := mustAge(t)
	k, err := Create(ctx, []Wrapper{mustPass(t, testPass), aw})
	if err != nil {
		t.Fatal(err)
	}
	ct := encrypt(t, k, "data")
	if _, err := Unlock(ctx, k.File(), []Wrapper{aw}); err != nil {
		t.Fatalf("age unlock: %v", err)
	}
	k3, err := Unlock(ctx, k.File(), []Wrapper{mustPass(t, "wrong passphrase entirely"), aw})
	if err != nil {
		t.Fatalf("second wrapper should unlock: %v", err)
	}
	if decrypt(t, k3, ct) != "data" {
		t.Fatal("decrypt mismatch")
	}

	// Wrap-only age wrapper cannot unlock.
	wrapOnly, err := NewAgeWrapper([]string{mustRecipient(t)}, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wrapOnly.Unwrap(ctx, []byte("x")); !errors.Is(err, ErrCannotUnwrap) {
		t.Fatalf("expected ErrCannotUnwrap, got %v", err)
	}
	// A wrapper not present in the keyring yields ErrNoWrapper.
	other, _ := mustAge(t)
	if _, err := Unlock(ctx, k.File(), []Wrapper{other}); !errors.Is(err, ErrNoWrapper) {
		t.Fatalf("expected ErrNoWrapper, got %v", err)
	}
}

func mustRecipient(t *testing.T) string {
	id, err := age.GenerateX25519Identity() //nolint:staticcheck // keyring identities are X25519 by design (see keyring package)
	if err != nil {
		t.Fatal(err)
	}
	return id.Recipient().String()
}

func TestAgeWrapperIDStable(t *testing.T) {
	a, b := mustRecipient(t), mustRecipient(t)
	w1, _ := NewAgeWrapper([]string{a, b}, "")
	w2, _ := NewAgeWrapper([]string{b, a}, "")
	if w1.ID() != w2.ID() || !strings.HasPrefix(w1.ID(), "age:") {
		t.Fatalf("IDs differ: %s %s", w1.ID(), w2.ID())
	}
	if _, err := NewAgeWrapper([]string{"not-a-key"}, ""); err == nil {
		t.Fatal("expected invalid recipient error")
	}
	if _, err := NewAgeWrapper(nil, ""); err == nil {
		t.Fatal("expected no recipients error")
	}
}

func TestAddRemoveWrapper(t *testing.T) {
	ctx := context.Background()
	pw := mustPass(t, testPass)
	k, err := Create(ctx, []Wrapper{pw})
	if err != nil {
		t.Fatal(err)
	}
	aw, _ := mustAge(t)
	if err := k.AddWrapper(ctx, aw); err != nil {
		t.Fatal(err)
	}
	// Re-adding replaces rather than duplicates.
	if err := k.AddWrapper(ctx, aw); err != nil {
		t.Fatal(err)
	}
	ids := k.Wrappers()
	sort.Strings(ids)
	if len(ids) != 2 {
		t.Fatalf("wrappers = %v", ids)
	}
	if _, err := Unlock(ctx, k.File(), []Wrapper{aw}); err != nil {
		t.Fatalf("added wrapper cannot unlock: %v", err)
	}
	if err := k.RemoveWrapper("passphrase"); err != nil {
		t.Fatal(err)
	}
	if _, err := Unlock(ctx, k.File(), []Wrapper{pw}); err == nil {
		t.Fatal("removed wrapper still unlocks")
	}
	if err := k.RemoveWrapper(aw.ID()); err == nil {
		t.Fatal("removing the last wrapper must fail")
	}
}

func TestRotate(t *testing.T) {
	ctx := context.Background()
	pw := mustPass(t, testPass)
	k, err := Create(ctx, []Wrapper{pw})
	if err != nil {
		t.Fatal(err)
	}
	oldRecipient := k.Recipient()
	secretBefore, err := k.DerivedSecret("kopia")
	if err != nil {
		t.Fatal(err)
	}
	oldCT := encrypt(t, k, "old")
	if err := k.Rotate(ctx, []Wrapper{pw}); err != nil {
		t.Fatal(err)
	}
	if k.Recipient() == oldRecipient {
		t.Fatal("rotation did not change the recipient")
	}
	newCT := encrypt(t, k, "new")

	k2, err := Unlock(ctx, k.File(), []Wrapper{pw})
	if err != nil {
		t.Fatal(err)
	}
	if decrypt(t, k2, oldCT) != "old" || decrypt(t, k2, newCT) != "new" {
		t.Fatal("decrypt after rotation failed")
	}
	if k2.Recipient() != k.Recipient() {
		t.Fatal("current recipient not preserved across unlock")
	}
	secretAfter, err := k2.DerivedSecret("kopia")
	if err != nil {
		t.Fatal(err)
	}
	if secretBefore != secretAfter {
		t.Fatal("derived secret changed across rotation/unlock")
	}
	other, _ := k2.DerivedSecret("other-purpose")
	if other == secretAfter || len(secretAfter) != 64 {
		t.Fatal("derived secrets must be purpose-separated 32-byte hex values")
	}

	// New data must only be decryptable with the new identity.
	newIDs, err := age.ParseIdentities(strings.NewReader(identityFor(t, k2, len(k2.File().Identities)-1)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := age.Decrypt(bytes.NewReader(newCT), newIDs...); err != nil {
		t.Fatalf("new data not encrypted to new identity: %v", err)
	}
}

func identityFor(t *testing.T, k *Keyring, idx int) string {
	t.Helper()
	rec := k.File().Identities[idx]
	id, ok := k.identities[rec.ID]
	if !ok {
		t.Fatal("identity not unlocked")
	}
	return id.secret
}

func TestTamperDetection(t *testing.T) {
	ctx := context.Background()
	pw := mustPass(t, testPass)
	k, err := Create(ctx, []Wrapper{pw})
	if err != nil {
		t.Fatal(err)
	}
	f := k.File()
	f.Identities[0].Recipient = mustRecipient(t)
	if _, err := Unlock(ctx, f, []Wrapper{pw}); err == nil || !strings.Contains(err.Error(), "tampered") {
		t.Fatalf("expected tamper error, got %v", err)
	}

	f2 := k.File()
	f2.FormatVersion = FormatVersion + 1
	if _, err := Unlock(ctx, f2, []Wrapper{pw}); err == nil {
		t.Fatal("expected newer format version error")
	}
	if _, err := Unlock(ctx, File{FormatVersion: 1}, []Wrapper{pw}); err == nil {
		t.Fatal("expected empty keyring error")
	}
}

func TestExportIdentitiesWithAgeCLIFormat(t *testing.T) {
	ctx := context.Background()
	k, err := Create(ctx, []Wrapper{mustPass(t, testPass)})
	if err != nil {
		t.Fatal(err)
	}
	ct := encrypt(t, k, "break glass")
	ids, err := age.ParseIdentities(strings.NewReader(k.ExportIdentities()))
	if err != nil {
		t.Fatalf("exported identities are not age identity file format: %v", err)
	}
	r, err := age.Decrypt(bytes.NewReader(ct), ids...)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(r)
	if string(b) != "break glass" {
		t.Fatalf("got %q", b)
	}
}

// memBackend is a minimal in-memory storage.Backend for these tests.
type memBackend struct {
	mu      sync.Mutex
	objects map[string][]byte
	atomic  bool
	// beforeCreate runs inside Put for IfNotExists writes (race injection).
	beforeCreate func()
}

func newMem(atomic bool) *memBackend {
	return &memBackend{objects: map[string][]byte{}, atomic: atomic}
}

func (m *memBackend) Name() string { return "mem" }
func (m *memBackend) Kind() string { return "memory" }
func (m *memBackend) Capabilities() storage.Capabilities {
	return storage.Capabilities{AtomicCreate: m.atomic}
}

func (m *memBackend) Put(_ context.Context, key string, r io.Reader, _ int64, opts storage.PutOptions) error {
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if opts.IfNotExists && m.beforeCreate != nil {
		f := m.beforeCreate
		m.beforeCreate = nil
		f()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if opts.IfNotExists {
		if _, ok := m.objects[key]; ok {
			return storage.ErrAlreadyExists
		}
	}
	m.objects[key] = b
	return nil
}

func (m *memBackend) Get(_ context.Context, key string) (io.ReadCloser, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.objects[key]
	if !ok {
		return nil, storage.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(append([]byte(nil), b...))), nil
}

func (m *memBackend) GetRange(ctx context.Context, key string, _, _ int64) (io.ReadCloser, error) {
	return m.Get(ctx, key)
}

func (m *memBackend) Stat(_ context.Context, key string) (storage.ObjectInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.objects[key]
	if !ok {
		return storage.ObjectInfo{}, storage.ErrNotFound
	}
	return storage.ObjectInfo{Key: key, Size: int64(len(b)), ModTime: time.Now()}, nil
}

func (m *memBackend) List(_ context.Context, prefix string, fn func(storage.ObjectInfo) error) error {
	m.mu.Lock()
	keys := make([]string, 0, len(m.objects))
	for k := range m.objects {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	m.mu.Unlock()
	sort.Strings(keys)
	for _, k := range keys {
		if err := fn(storage.ObjectInfo{Key: k}); err != nil {
			return err
		}
	}
	return nil
}

func (m *memBackend) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objects, key)
	return nil
}

func (m *memBackend) Close() error { return nil }

func (m *memBackend) count(prefix string) int {
	n := 0
	_ = m.List(context.Background(), prefix, func(storage.ObjectInfo) error { n++; return nil })
	return n
}

func TestOpenOrCreate(t *testing.T) {
	for _, atomic := range []bool{true, false} {
		ctx := context.Background()
		b := newMem(atomic)
		pw := mustPass(t, testPass)
		k, created, err := OpenOrCreate(ctx, b, []Wrapper{pw})
		if err != nil || !created {
			t.Fatalf("atomic=%v create: %v %v", atomic, created, err)
		}
		if b.count("bilge-pump/keyring-history/") != 1 {
			t.Fatal("history copy not written")
		}
		k2, created, err := OpenOrCreate(ctx, b, []Wrapper{pw})
		if err != nil || created {
			t.Fatalf("reopen: %v %v", created, err)
		}
		if k2.Recipient() != k.Recipient() {
			t.Fatal("reopen returned a different keyring")
		}

		// A newly configured wrapper is added to the stored keyring.
		aw, _ := mustAge(t)
		if _, _, err := OpenOrCreate(ctx, b, []Wrapper{pw, aw}); err != nil {
			t.Fatal(err)
		}
		if k4, _, err := OpenOrCreate(ctx, b, []Wrapper{aw}); err != nil || k4.Recipient() != k.Recipient() {
			t.Fatalf("added wrapper cannot open: %v", err)
		}

		// Explicit create over an existing keyring fails.
		if err := Save(ctx, b, k.File(), true); !errors.Is(err, storage.ErrAlreadyExists) {
			t.Fatalf("expected ErrAlreadyExists, got %v", err)
		}
	}
}

func TestOpenOrCreateRace(t *testing.T) {
	ctx := context.Background()
	b := newMem(true)
	pw := mustPass(t, testPass)

	// Another process wins the race between Load and the atomic create.
	var winner *Keyring
	b.beforeCreate = func() {
		k, err := Create(ctx, []Wrapper{pw})
		if err != nil {
			t.Error(err)
			return
		}
		winner = k
		data, _ := Marshal(k.File())
		b.mu.Lock()
		b.objects[ObjectKey] = data
		b.mu.Unlock()
	}
	k, created, err := OpenOrCreate(ctx, b, []Wrapper{pw})
	if err != nil {
		t.Fatal(err)
	}
	if created {
		t.Fatal("loser must not report created")
	}
	if winner == nil || k.Recipient() != winner.Recipient() {
		t.Fatal("loser did not adopt the winner's keyring")
	}
}

func TestOpenOrCreateConcurrent(t *testing.T) {
	ctx := context.Background()
	b := newMem(true)
	pw := mustPass(t, testPass)
	const n = 8
	recips := make([]string, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			k, _, err := OpenOrCreate(ctx, b, []Wrapper{pw})
			if err != nil {
				t.Error(err)
				return
			}
			recips[i] = k.Recipient()
		}(i)
	}
	wg.Wait()
	for i := 1; i < n; i++ {
		if recips[i] != recips[0] {
			t.Fatalf("concurrent initializers disagree: %v", recips)
		}
	}
}

// injectIdentity appends an identity generated by someone who can write to
// storage but holds no key: its secret is wrapped to the (public) age
// wrapper recipient, so the age wrapper can unwrap it.
func injectIdentity(t *testing.T, f File, wrapTo *age.X25519Identity, wrapperID string, e *Endorsement) (File, string) {
	t.Helper()
	hid, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	ct, err := ageSeal([]byte(hid.String()), wrapTo.Recipient())
	if err != nil {
		t.Fatal(err)
	}
	pub := hid.Recipient().String()
	rec := IdentityRecord{ID: identityID(pub), Recipient: pub, Created: time.Now().UTC(), Endorsement: e,
		Wraps: []WrapRecord{{Type: "age", ID: wrapperID, Ciphertext: ct}}}
	f.Identities = append(append([]IdentityRecord(nil), f.Identities...), rec)
	return f, pub
}

func TestInjectedIdentityIsRejected(t *testing.T) {
	ctx := context.Background()
	aw, awID := mustAge(t)
	pw := mustPass(t, testPass)
	k, err := Create(ctx, []Wrapper{pw, aw})
	if err != nil {
		t.Fatal(err)
	}
	genesis := k.File().Identities[0].ID
	// A forged endorsement: the attacker cannot derive the genesis MAC key,
	// so they MAC with a key of their own.
	other, err := Create(ctx, []Wrapper{pw})
	if err != nil {
		t.Fatal(err)
	}
	_, otherID := other.current()
	for name, e := range map[string]*Endorsement{
		"none":           nil,
		"garbage":        {By: genesis, MAC: strings.Repeat("ab", 32)},
		"wrong endorser": {By: "0011223344556677", MAC: strings.Repeat("ab", 32)},
	} {
		t.Run(name, func(t *testing.T) {
			f, pub := injectIdentity(t, k.File(), awID, aw.ID(), e)
			if name == "garbage" {
				// Even a well-formed MAC by another identity is refused.
				rec := f.Identities[1]
				mac, err := endorsementMAC(otherID, genesis, 1, genesis, rec)
				if err != nil {
					t.Fatal(err)
				}
				f.Identities[1].Endorsement.MAC = hex.EncodeToString(mac)
			}
			for _, ws := range [][]Wrapper{{aw}, {pw, aw}} {
				k2, err := Unlock(ctx, f, ws)
				if !errors.Is(err, ErrTampered) {
					t.Fatalf("injected identity accepted (recipient %v): %v", k2 != nil && k2.Recipient() == pub, err)
				}
			}
		})
	}
}

func TestReorderedOrRewrittenIdentitiesAreRejected(t *testing.T) {
	ctx := context.Background()
	pw := mustPass(t, testPass)
	k, err := Create(ctx, []Wrapper{pw})
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := k.Rotate(ctx, []Wrapper{pw}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Unlock(ctx, k.File(), []Wrapper{pw}); err != nil {
		t.Fatalf("rotated keyring does not verify: %v", err)
	}
	// Swap the two newest identities: the old one would become current.
	f := k.File()
	f.Identities = append([]IdentityRecord(nil), f.Identities...)
	f.Identities[1], f.Identities[2] = f.Identities[2], f.Identities[1]
	if _, err := Unlock(ctx, f, []Wrapper{pw}); !errors.Is(err, ErrTampered) {
		t.Fatalf("reordered keyring accepted: %v", err)
	}
	// An ID that does not match its recipient.
	f = k.File()
	f.Identities = append([]IdentityRecord(nil), f.Identities...)
	f.Identities[2].ID = f.Identities[1].ID
	if _, err := Unlock(ctx, f, []Wrapper{pw}); !errors.Is(err, ErrTampered) {
		t.Fatalf("mismatched ID accepted: %v", err)
	}
}

func TestNewestIdentityLockedRefusesEncryption(t *testing.T) {
	ctx := context.Background()
	pw := mustPass(t, testPass)
	aw, _ := mustAge(t)
	k, err := Create(ctx, []Wrapper{pw})
	if err != nil {
		t.Fatal(err)
	}
	old := encrypt(t, k, "old")
	if err := k.Rotate(ctx, []Wrapper{aw}); err != nil {
		t.Fatal(err)
	}
	k2, err := Unlock(ctx, k.File(), []Wrapper{pw})
	if err != nil {
		t.Fatal(err)
	}
	if decrypt(t, k2, old) != "old" {
		t.Fatal("old data unreadable")
	}
	if _, err := k2.Encrypt(io.Discard); err == nil {
		t.Fatal("encrypted to an older identity while the newest is locked")
	}
	// Only the newest unlocked: its endorser cannot be checked.
	if _, err := Unlock(ctx, k.File(), []Wrapper{aw}); !errors.Is(err, ErrNoWrapper) {
		t.Fatalf("unverifiable identity accepted: %v", err)
	}
}

func TestMACKey(t *testing.T) {
	ctx := context.Background()
	pw := mustPass(t, testPass)
	k, err := Create(ctx, []Wrapper{pw})
	if err != nil {
		t.Fatal(err)
	}
	a, err := k.MACKey(k.CurrentID(), PurposeSnapshotDocument)
	if err != nil || len(a) != 32 {
		t.Fatalf("mac key: %v", err)
	}
	b, _ := k.MACKey(k.CurrentID(), purposeEndorsement)
	if bytes.Equal(a, b) {
		t.Fatal("MAC keys are not purpose-separated")
	}
	if _, err := k.MACKey("0011223344556677", PurposeSnapshotDocument); err == nil {
		t.Fatal("MAC key for an unknown identity")
	}
}

func TestCheckTrust(t *testing.T) {
	ctx := context.Background()
	pw := mustPass(t, testPass)
	path := t.TempDir() + "/trust.json"
	k, err := Create(ctx, []Wrapper{pw})
	if err != nil {
		t.Fatal(err)
	}
	if ch, err := k.CheckTrust(path); err != nil || !ch.First {
		t.Fatalf("first use: %+v %v", ch, err)
	}
	before := k.File()
	if err := k.Rotate(ctx, []Wrapper{pw}); err != nil {
		t.Fatal(err)
	}
	if ch, err := k.CheckTrust(path); err != nil || ch.First || len(ch.Added) != 1 || ch.Added[0] != k.CurrentID() {
		t.Fatalf("rotation: %+v %v", ch, err)
	}
	if ch, err := k.CheckTrust(path); err != nil || len(ch.Added) != 0 {
		t.Fatalf("unchanged: %+v %v", ch, err)
	}
	// Rolled back to the keyring before the rotation.
	old, err := Unlock(ctx, before, []Wrapper{pw})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.CheckTrust(path); !errors.Is(err, ErrTampered) {
		t.Fatalf("rollback accepted: %v", err)
	}
	// Replaced by a different keyring.
	other, err := Create(ctx, []Wrapper{pw})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.CheckTrust(path); !errors.Is(err, ErrTampered) {
		t.Fatalf("replaced keyring accepted: %v", err)
	}
}
