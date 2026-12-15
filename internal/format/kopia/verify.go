package kopia

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/blob"
	"github.com/kopia/kopia/repo/content"
	"github.com/kopia/kopia/repo/maintenance"
	"github.com/kopia/kopia/repo/manifest"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/snapshotfs"
	"github.com/kopia/kopia/snapshot/snapshotmaintenance"

	bformat "github.com/bogware/bilge-pump/internal/format"
	"github.com/bogware/bilge-pump/internal/redact"
)

const maxVerifyErrors = 1000

// Verify implements format.Format. It checks that every content referenced
// by matching snapshots exists in the index and in a stored pack blob, and
// downloads ReadDataPercent of file contents to validate checksums and
// decryption. It uses a separate connection without local caches, so all
// reads (indexes, directory metadata and file data) come from storage and a
// locally cached copy cannot hide a corrupt or missing blob.
func (f *Format) Verify(ctx context.Context, opts bformat.VerifyOptions) (*bformat.VerifyReport, error) {
	start := time.Now()
	if _, err := f.repository(ctx); err != nil {
		return nil, err
	}
	infos, err := f.List(ctx, opts.Filter)
	if err != nil {
		return nil, err
	}
	rep, err := f.openUncached(ctx)
	if err != nil {
		return nil, err
	}
	defer func() {
		if cerr := rep.Close(context.WithoutCancel(ctx)); cerr != nil {
			f.log.Debug("closing verification connection", "error", redact.Error(cerr))
		}
	}()
	report := &bformat.VerifyReport{Snapshots: len(infos)}

	var blobMap map[blob.ID]blob.Metadata
	if dr, ok := rep.(repo.DirectRepository); ok {
		blobMap = map[blob.ID]blob.Metadata{}
		for _, prefix := range content.PackBlobIDPrefixes {
			if err := dr.BlobReader().ListBlobs(ctx, prefix, func(bm blob.Metadata) error {
				blobMap[bm.BlobID] = bm
				return nil
			}); err != nil {
				return nil, fmt.Errorf("listing pack blobs: %s", redact.Error(err))
			}
		}
	}

	pct := opts.ReadDataPercent
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	v := snapshotfs.NewVerifier(ctx, rep, snapshotfs.VerifierOptions{
		VerifyFilesPercent: pct,
		MaxErrors:          maxVerifyErrors,
		BlobMap:            blobMap,
	})
	res, verr := v.InParallel(ctx, func(tw *snapshotfs.TreeWalker) error {
		for _, info := range infos {
			m, err := snapshot.LoadSnapshot(ctx, rep, manifest.ID(info.ID))
			if err != nil {
				report.Errors = append(report.Errors, fmt.Sprintf("snapshot %s: loading manifest: %s", info.ID, redact.Error(err)))
				continue
			}
			if m.RootEntry == nil {
				report.Errors = append(report.Errors, fmt.Sprintf("snapshot %s: no root entry", info.ID))
				continue
			}
			root, err := snapshotfs.SnapshotRoot(rep, m)
			if err != nil {
				report.Errors = append(report.Errors, fmt.Sprintf("snapshot %s: opening root: %s", info.ID, redact.Error(err)))
				continue
			}
			// Errors are accumulated by the tree walker.
			_ = tw.Process(ctx, root, info.UnitKey+"@"+info.ID)
		}
		return nil
	})
	for _, e := range res.ErrorStrings {
		report.Errors = append(report.Errors, redact.String(e))
	}
	if verr != nil && len(res.ErrorStrings) == 0 {
		if errors.Is(verr, context.Canceled) || errors.Is(verr, context.DeadlineExceeded) {
			return nil, verr
		}
		report.Errors = append(report.Errors, redact.Error(verr))
	}
	report.Objects = int(res.Stats.ProcessedObjectCount)
	report.BytesRead = res.Stats.ReadBytes
	if report.Snapshots == 0 {
		report.Warnings = append(report.Warnings, "no snapshots matched the filter")
	}
	report.DurationSec = time.Since(start).Seconds()
	return report, nil
}

// Maintenance implements format.Format. Quick maintenance compacts indexes;
// full maintenance also garbage-collects unreferenced contents and packs of
// deleted snapshots (honouring kopia's safety margins) and, on immutable
// destinations, extends object locks. Without full, kopia's own schedule
// (kept in the repository) decides which of them is due.
//
// All bilge-pump instances share the kopia client identity "bilge-pump@bilge-pump". If the
// repository's maintenance owner is someone else (for example an operator's
// kopia CLI) bilge-pump claims ownership. Callers must ensure only one bilge-pump
// process runs maintenance for a destination at a time.
func (f *Format) Maintenance(ctx context.Context, full bool) error {
	rep, err := f.repository(ctx)
	if err != nil {
		return err
	}
	dr, ok := rep.(repo.DirectRepository)
	if !ok {
		return errors.New("kopia maintenance requires a direct repository connection")
	}
	if err := f.ensureMaintenanceParams(ctx, dr); err != nil {
		return err
	}
	mode := maintenance.ModeAuto
	if full {
		mode = maintenance.ModeFull
	}
	err = repo.DirectWriteSession(ctx, dr, repo.WriteSessionOptions{Purpose: "bilge-pump:maintenance"}, func(ctx context.Context, w repo.DirectRepositoryWriter) error {
		return snapshotmaintenance.Run(ctx, w, mode, false, maintenance.SafetyFull)
	})
	if err != nil {
		return fmt.Errorf("kopia %s maintenance: %s", mode, redact.Error(err))
	}
	return nil
}

func (f *Format) ensureMaintenanceParams(ctx context.Context, dr repo.DirectRepository) error {
	p, err := maintenance.GetParams(ctx, dr)
	if err != nil {
		return fmt.Errorf("reading maintenance params: %s", redact.Error(err))
	}
	want := *p
	owner := dr.ClientOptions().UsernameAtHost()
	want.Owner = owner
	if d := f.dest.Kopia.QuickMaintenance; d > 0 {
		want.QuickCycle = maintenance.CycleParams{Enabled: true, Interval: d.D()}
	}
	if d := f.dest.Kopia.FullMaintenance; d > 0 {
		want.FullCycle = maintenance.CycleParams{Enabled: true, Interval: d.D()}
	}
	im := f.dest.Immutability
	// Snapshots share data, so a new snapshot can consist of objects that were
	// written, and locked, long ago. Their locks have to be extended for the
	// snapshot to be protected. Kopia needs a day between the maintenance
	// interval and the end of the locks.
	want.ExtendObjectLocks = im.Mode == "governance" || im.Mode == "compliance"
	if want.ExtendObjectLocks && im.Period.D()-want.FullCycle.Interval < 24*time.Hour {
		f.log.Warn("the immutability period is too short to keep older data locked; use at least a day more than the full maintenance interval", "period", im.Period.D(), "fullMaintenance", want.FullCycle.Interval)
		want.ExtendObjectLocks = false
	}

	has, err := maintenance.HasParams(ctx, dr)
	if err != nil {
		return fmt.Errorf("reading maintenance params: %s", redact.Error(err))
	}
	if has && p.Owner == want.Owner && p.QuickCycle == want.QuickCycle && p.FullCycle == want.FullCycle && p.ExtendObjectLocks == want.ExtendObjectLocks {
		return nil
	}
	if has && p.Owner != owner && p.Owner != "" {
		f.log.Warn("claiming kopia maintenance ownership", "previousOwner", p.Owner, "owner", owner)
	}
	return repo.WriteSession(ctx, dr, repo.WriteSessionOptions{Purpose: "bilge-pump:maintenance-params"}, func(ctx context.Context, w repo.RepositoryWriter) error {
		return maintenance.SetParams(ctx, w, &want)
	})
}
