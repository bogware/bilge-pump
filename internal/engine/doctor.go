package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/crypto/keyring"
	"github.com/bogware/bilge-pump/internal/crypto/kms"
	"github.com/bogware/bilge-pump/internal/guard"
	"github.com/bogware/bilge-pump/internal/provider"
	"github.com/bogware/bilge-pump/internal/redact"
	"github.com/bogware/bilge-pump/internal/scheduler"
	"github.com/bogware/bilge-pump/internal/storage"
	"github.com/bogware/bilge-pump/internal/version"
)

func (e *Engine) doctor(ctx context.Context) *DoctorReport {
	r := &DoctorReport{Version: version.Get().String()}
	add := func(cat, name, status, detail string) {
		r.Checks = append(r.Checks, DoctorCheck{Category: cat, Name: name, Status: status, Detail: redact.String(detail)})
	}

	// Tooling.
	if v, err := e.git.Version(ctx); err != nil {
		add("tooling", "git engine", CheckFail, err.Error())
	} else {
		caps := e.git.Capabilities()
		detail := fmt.Sprintf("%s engine, %s", e.git.Name(), v)
		status := CheckOK
		switch {
		case !config.BoolOr(e.cfg.Git.LFS, true):
			status = CheckWarn
			detail += "; LFS handling is disabled in the configuration (git.lfs: false), so LFS objects are not backed up"
		case !caps.LFS:
			status = CheckWarn
			detail += "; git-lfs not available (LFS objects will not be backed up)"
		}
		if !caps.Bundle {
			detail += "; bundle format unavailable"
		}
		add("tooling", "git engine", status, detail)
	}

	// Workspace.
	probe := filepath.Join(e.cfg.Workspace.CacheDir, ".doctor-probe")
	if err := os.WriteFile(probe, []byte("ok"), 0o600); err != nil {
		add("config", "cache directory", CheckFail, fmt.Sprintf("%s is not writable: %v", e.cfg.Workspace.CacheDir, err))
	} else {
		_ = os.Remove(probe)
		add("config", "cache directory", CheckOK, e.cfg.Workspace.CacheDir)
	}

	// Policies / schedules.
	if len(e.cfg.Policies) == 0 {
		add("config", "policies", CheckWarn, "no policies configured")
	}
	for _, p := range e.cfg.Policies {
		for label, spec := range map[string]string{"schedule": p.Schedule.Cron, "verify schedule": p.Verify.Schedule, "drill schedule": p.Drill.Schedule} {
			if spec == "" {
				continue
			}
			if err := scheduler.Validate(spec); err != nil {
				add("config", fmt.Sprintf("policy %s %s", p.Name, label), CheckFail, err.Error())
			}
		}
		if !p.Drill.Enabled {
			add("config", "policy "+p.Name+" drills", CheckWarn, "automated restore drills are disabled; enable drill.enabled to prove backups are restorable")
		}
	}

	// Sources.
	for _, s := range e.cfg.Sources {
		res, err := e.checkSource(ctx, s.Name)
		if err != nil {
			status := CheckFail
			if errors.Is(err, provider.ErrNotImplemented) {
				status = CheckWarn
			}
			add("source", s.Name, status, err.Error())
			continue
		}
		detail := res.Summary
		if res.Identity != "" {
			detail = "authenticated as " + res.Identity
		}
		if res.RateLimit != "" {
			detail += "; " + res.RateLimit
		}
		status := CheckOK
		if len(res.Warnings) > 0 {
			status = CheckWarn
			detail += "; " + strings.Join(res.Warnings, "; ")
		}
		add("source", s.Name, status, detail)
		e.checkSourceWriteAccess(ctx, s.Name, add)
	}

	// Write guard.
	owned, protected := 0, 0
	for _, en := range e.ledger.Entries() {
		if en.Role == guard.RoleOwned {
			owned++
		} else {
			protected++
		}
	}
	add("safety", "write guard", CheckOK, fmt.Sprintf("backup sources are read-only; restores write only to resources bilge-pump created (%d owned, %d protected; ledger %s)", owned, protected, e.ledger.Path()))
	for _, w := range e.guardHostWarnings() {
		add("safety", "write guard hosts", CheckWarn, w)
	}

	// Destinations.
	for _, d := range e.cfg.Destinations {
		status := CheckOK
		detail := fmt.Sprintf("%s format on %s storage", d.Format, d.Storage.Type)
		if err := e.checkDestination(ctx, d.Name); err != nil {
			if !errors.Is(err, errProbeRetained) && !errors.Is(err, errNotInitialized) {
				add("destination", d.Name, CheckFail, err.Error())
				continue
			}
			status = CheckWarn
			detail += "; " + err.Error()
		}
		if !d.Encrypted() {
			status = CheckWarn
			detail += "; NOT encrypted"
		}
		if d.Immutability.Mode == "none" {
			detail += "; no immutability"
		}
		add("destination", d.Name, status, detail)
	}
	return r
}

func (e *Engine) checkSource(ctx context.Context, name string) (provider.CheckResult, error) {
	p, err := e.provider(ctx, name)
	if err != nil {
		return provider.CheckResult{}, err
	}
	return p.Check(ctx)
}

func (e *Engine) checkDestination(ctx context.Context, name string) error {
	cfg, ok := e.cfg.Destination(name)
	if !ok {
		return fmt.Errorf("unknown destination %q", name)
	}
	e.impl.mu.Lock()
	_, open := e.impl.dests[name]
	e.impl.mu.Unlock()
	if !open && cfg.Format != "git-remote" {
		// Opening a destination creates its keyring and repository when
		// they are missing. A check must not do that (a mistyped path would
		// silently get a new, empty repository), so look first.
		b, err := storage.Open(ctx, name, cfg.Storage, e.secrets.Lookup)
		if err != nil {
			return fmt.Errorf("opening storage: %w", err)
		}
		defer b.Close()
		initialized, err := destinationInitialized(ctx, b, cfg)
		if err != nil {
			return err
		}
		if !initialized {
			if err := probeStorage(ctx, b); err != nil {
				return err
			}
			return errNotInitialized
		}
	}
	d, err := e.destination(ctx, name)
	if err != nil {
		return err
	}
	if d.storage == nil {
		return nil
	}
	return probeStorage(ctx, d.storage)
}

// errNotInitialized: storage works but holds no bilge-pump data yet.
var errNotInitialized = errors.New("storage is reachable and writable but holds no bilge-pump data yet; the first backup (or `bilge-pump destinations init`) creates the keyring and repository")

// destinationInitialized reports whether a destination already holds bilge-pump
// data: its keyring when encrypted, otherwise any object.
func destinationInitialized(ctx context.Context, b storage.Backend, cfg *config.Destination) (bool, error) {
	if cfg.Encrypted() {
		_, err := b.Stat(ctx, keyring.ObjectKey)
		if storage.IsNotFound(err) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("checking for the keyring: %w", err)
		}
		return true, nil
	}
	errFound := errors.New("found")
	err := b.List(ctx, "", func(storage.ObjectInfo) error { return errFound })
	if errors.Is(err, errFound) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("listing storage: %w", err)
	}
	return false, nil
}

// probeStorage writes, reads and deletes a probe object.
func probeStorage(ctx context.Context, b storage.Backend) error {
	// One fixed key: on a bucket with a default retention rule the probe
	// cannot be deleted, and a fixed key keeps that to one object (whose
	// versions expire) instead of a new locked object per run.
	key := "bilge-pump/doctor/probe"
	payload := []byte("bilge-pump doctor probe")
	if err := b.Put(ctx, key, bytes.NewReader(payload), int64(len(payload)), storage.PutOptions{ContentType: "text/plain"}); err != nil {
		return fmt.Errorf("write probe failed: %w", err)
	}
	rc, err := b.Get(ctx, key)
	if err != nil {
		return fmt.Errorf("read probe failed: %w", err)
	}
	got, err := io.ReadAll(rc)
	rc.Close()
	if err != nil {
		return fmt.Errorf("reading probe: %w", err)
	}
	if !bytes.Equal(got, payload) {
		return errors.New("read probe returned unexpected content")
	}
	if err := b.Delete(ctx, key); err != nil {
		if errors.Is(err, storage.ErrImmutable) {
			return errProbeRetained
		}
		return fmt.Errorf("delete probe failed: %w", err)
	}
	return nil
}

// errProbeRetained: the destination works, but the bucket retains every
// object (a default retention rule), which bilge-pump does not need and which
// keeps temporary objects such as leases and probes for the whole period.
var errProbeRetained = errors.New("the storage retains every object it writes (a bucket default retention rule?); bilge-pump sets retention per object itself, so a default rule only keeps temporary objects such as leases and probes locked — see the storage guide")

func (e *Engine) keyringStatus(ctx context.Context, name string) (*KeyringStatus, error) {
	cfg, ok := e.cfg.Destination(name)
	if !ok {
		return nil, fmt.Errorf("unknown destination %q", name)
	}
	st := &KeyringStatus{Destination: name, Encrypted: cfg.Encrypted()}
	if !st.Encrypted || cfg.Format == "git-remote" {
		return st, nil
	}
	d, err := e.destination(ctx, name)
	if err != nil {
		return nil, err
	}
	f, err := keyring.Load(ctx, d.storage)
	if err != nil {
		if storage.IsNotFound(err) {
			return st, nil
		}
		return nil, err
	}
	st.Exists = true
	st.Identities = len(f.Identities)
	st.Created, st.Updated = f.Created, f.Updated
	if n := len(f.Identities); n > 0 {
		cur := f.Identities[n-1]
		st.Recipient = cur.Recipient
		for _, w := range cur.Wraps {
			st.Wrappers = append(st.Wrappers, w.ID)
		}
	}
	return st, nil
}

func (e *Engine) unlockedKeyring(ctx context.Context, name string) (*destination, []keyring.Wrapper, error) {
	d, err := e.destination(ctx, name)
	if err != nil {
		return nil, nil, err
	}
	if d.keyring == nil {
		return nil, nil, fmt.Errorf("destination %s is not encrypted", name)
	}
	ws, err := kms.Wrappers(ctx, d.cfg.Encryption, e.secrets.Func())
	if err != nil {
		return nil, nil, err
	}
	return d, ws, nil
}

func (e *Engine) rotateKey(ctx context.Context, name string) error {
	d, ws, err := e.unlockedKeyring(ctx, name)
	if err != nil {
		return err
	}
	if err := d.keyring.Rotate(ctx, ws); err != nil {
		return err
	}
	return keyring.Save(ctx, d.storage, d.keyring.File(), false)
}

func (e *Engine) exportIdentities(ctx context.Context, name string) (string, error) {
	d, _, err := e.unlockedKeyring(ctx, name)
	if err != nil {
		return "", err
	}
	e.log.Warn("exporting destination identities (break-glass)", "destination", name)
	return d.keyring.ExportIdentities(), nil
}

// checkSourceWriteAccess warns when a source credential could change the
// source. bilge-pump never needs that: the write guard refuses such writes, but
// a read-only credential is the strongest protection.
func (e *Engine) checkSourceWriteAccess(ctx context.Context, name string, add func(cat, name, status, detail string)) {
	p, err := e.provider(ctx, name)
	if err != nil {
		return
	}
	wr, ok := p.(provider.WriteAccessReporter)
	if !ok {
		return
	}
	canWrite, known, detail, err := wr.WriteAccess(ctx)
	switch {
	case err != nil:
		add("safety", "source "+name+" credential", CheckWarn, "could not determine credential permissions: "+err.Error())
	case !known:
		add("safety", "source "+name+" credential", CheckOK, "permissions unknown ("+detail+"); a read-only credential is recommended for backups")
	case canWrite:
		add("safety", "source "+name+" credential", CheckWarn, "the credential can write to the source ("+detail+"); bilge-pump's write guard refuses such writes, but use a read-only credential for backups and a separate one for restores")
	default:
		add("safety", "source "+name+" credential", CheckOK, "read-only")
	}
}
