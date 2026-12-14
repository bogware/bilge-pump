package kopia

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kopia/kopia/fs"
	"github.com/kopia/kopia/fs/localfs"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/compression"
	"github.com/kopia/kopia/repo/manifest"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/policy"
	"github.com/kopia/kopia/snapshot/upload"

	"github.com/bogware/bilge-pump/internal/config"
	bformat "github.com/bogware/bilge-pump/internal/format"
	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/redact"
)

// Manifest labels written by bilge-pump. Kopia reserves "type", "hostname",
// "username" and "path".
const (
	labelUnit      = "bilge-pump:unit"
	labelTagPrefix = "bilge-pump:tag:"
	labelSnapshot  = "bilge-pump:snapshot"
	labelHold      = "bilge-pump:legal-hold"
	labelRetain    = "bilge-pump:retain-until"

	stateManifestType = "bilge-pump-snapshot-state"
	descPrefix        = "bilge-pump:"
	summaryVersion    = 1
)

// summary is stored (as JSON, prefixed with "bilge-pump:") in the kopia snapshot
// manifest description.
type summary struct {
	V              int                        `json:"v"`
	Unit           model.Unit                 `json:"unit"`
	Refs           map[string]string          `json:"refs,omitempty"`
	ArtifactCounts map[model.ArtifactKind]int `json:"artifactCounts,omitempty"`
	Tags           map[string]string          `json:"tags,omitempty"`
	Encrypted      bool                       `json:"encrypted"`
	RetainUntil    time.Time                  `json:"retainUntil,omitzero"`
	ToolVersion    string                     `json:"toolVersion,omitempty"`
	Hostname       string                     `json:"hostname,omitempty"`
}

type stateEmpty struct{}

func sourceInfo(unitKey string) snapshot.SourceInfo {
	return snapshot.SourceInfo{Host: clientHost, UserName: clientUser, Path: "/" + unitKey}
}

// buildPolicyTree creates the upload policy (compression, no ignore rules,
// fail on any read error).
func buildPolicyTree(c config.Compression) (*policy.Tree, error) {
	p := *policy.DefaultPolicy
	name, err := compressorName(c)
	if err != nil {
		return nil, err
	}
	p.CompressionPolicy = policy.CompressionPolicy{
		CompressorName: name,
		// Git packs and already-compressed artifacts gain nothing.
		NeverCompress: []string{".7z", ".bundle", ".gz", ".jpg", ".pack", ".png", ".zip", ".zst"},
	}
	p.FilesPolicy = policy.FilesPolicy{}
	f := policy.OptionalBool(false)
	p.ErrorHandlingPolicy = policy.ErrorHandlingPolicy{IgnoreFileErrors: &f, IgnoreDirectoryErrors: &f, IgnoreUnknownTypes: &f}
	return policy.BuildTree(nil, &p), nil
}

func compressorName(c config.Compression) (compression.Name, error) {
	switch c.Algorithm {
	case "", "zstd":
		switch {
		case c.Level > 0 && c.Level <= 2:
			return "zstd-fastest", nil
		case c.Level >= 10:
			return "zstd-better-compression", nil
		default:
			return "zstd", nil
		}
	case "gzip":
		switch {
		case c.Level == 1:
			return "gzip-best-speed", nil
		case c.Level >= 9:
			return "gzip-best-compression", nil
		default:
			return "gzip", nil
		}
	case "s2":
		if c.Level > 1 {
			return "s2-better", nil
		}
		return "s2-default", nil
	case "none":
		return "none", nil
	default:
		return "", fmt.Errorf("compression algorithm %q is not supported by the kopia format", c.Algorithm)
	}
}

// Write implements format.Format.
func (f *Format) Write(ctx context.Context, req bformat.WriteRequest) (model.SnapshotInfo, error) {
	if req.Manifest == nil {
		return model.SnapshotInfo{}, errors.New("write request has no manifest")
	}
	rep, err := f.repository(ctx)
	if err != nil {
		return model.SnapshotInfo{}, err
	}
	unitKey := req.Manifest.Unit.Key()
	si := sourceInfo(unitKey)

	root, err := localfs.Directory(req.Workspace)
	if err != nil {
		return model.SnapshotInfo{}, fmt.Errorf("opening workspace: %w", err)
	}

	prev, err := snapshot.FindPreviousManifests(ctx, rep, si, nil)
	if err != nil {
		f.log.Warn("could not load previous snapshot for hash cache", "unit", unitKey, "error", redact.Error(err))
		prev = nil
	}

	sum := summary{
		V:              summaryVersion,
		Unit:           req.Manifest.Unit,
		Refs:           req.Manifest.Refs,
		ArtifactCounts: artifactCounts(req.Manifest),
		Tags:           req.Tags,
		Encrypted:      f.opts.Keyring != nil,
		RetainUntil:    req.RetainUntil,
		ToolVersion:    f.opts.ToolVersion,
		Hostname:       f.opts.Hostname,
	}
	desc, err := json.Marshal(sum)
	if err != nil {
		return model.SnapshotInfo{}, err
	}

	labels := map[string]string{labelUnit: unitKey}
	for k, v := range req.Tags {
		labels[labelTagPrefix+k] = v
	}

	var man *snapshot.Manifest
	wsOpts := repo.WriteSessionOptions{Purpose: "bilge-pump:snapshot:" + unitKey}
	if req.Progress != nil {
		wsOpts.OnUpload = req.Progress
	}
	err = repo.WriteSession(ctx, rep, wsOpts, func(ctx context.Context, w repo.RepositoryWriter) error {
		u := upload.NewUploader(w)
		u.FailFast = true
		u.DisableIgnoreRules = true

		done := make(chan struct{})
		defer close(done)
		go func() {
			select {
			case <-ctx.Done():
				u.Cancel()
			case <-done:
			}
		}()

		m, uerr := u.Upload(ctx, root, f.policy, si, prev...)
		if uerr != nil {
			return fmt.Errorf("uploading workspace: %w", uerr)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if m.IncompleteReason != "" {
			return fmt.Errorf("snapshot incomplete: %s", m.IncompleteReason)
		}
		if m.Stats.ErrorCount > 0 {
			return fmt.Errorf("snapshot encountered %d read errors", m.Stats.ErrorCount)
		}
		m.Description = descPrefix + string(desc)
		m.Tags = labels
		if !req.Time.IsZero() {
			m.StartTime = fs.UTCTimestampFromTime(req.Time)
		}
		id, serr := snapshot.SaveSnapshot(ctx, w, m)
		if serr != nil {
			return fmt.Errorf("saving snapshot manifest: %w", serr)
		}
		if req.LegalHold || !req.RetainUntil.IsZero() {
			if _, err := w.PutManifest(ctx, stateLabels(string(id), req.LegalHold, req.RetainUntil), stateEmpty{}); err != nil {
				return fmt.Errorf("saving snapshot state: %w", err)
			}
		}
		man = m
		return nil
	})
	if err != nil {
		return model.SnapshotInfo{}, fmt.Errorf("kopia snapshot of %s: %s", unitKey, redact.Error(err))
	}
	st := snapState{hold: req.LegalHold, retainUntil: req.RetainUntil}
	return f.toInfo(man, &sum, st), nil
}

func artifactCounts(m *model.UnitManifest) map[model.ArtifactKind]int {
	if len(m.Artifacts) == 0 {
		return nil
	}
	out := map[model.ArtifactKind]int{}
	for _, a := range m.Artifacts {
		c := a.Count
		if c == 0 {
			c = 1
		}
		out[a.Kind] += c
	}
	return out
}

func stateLabels(id string, hold bool, until time.Time) map[string]string {
	l := map[string]string{
		manifest.TypeLabelKey: stateManifestType,
		labelSnapshot:         id,
		labelHold:             strconv.FormatBool(hold),
	}
	if !until.IsZero() {
		l[labelRetain] = until.UTC().Format(time.RFC3339Nano)
	}
	return l
}

type snapState struct {
	hold        bool
	retainUntil time.Time
	ids         []manifest.ID
}

// loadStates returns mutable snapshot state keyed by snapshot ID.
func loadStates(ctx context.Context, rep repo.Repository, snapshotID string) (map[string]snapState, error) {
	labels := map[string]string{manifest.TypeLabelKey: stateManifestType}
	if snapshotID != "" {
		labels[labelSnapshot] = snapshotID
	}
	entries, err := rep.FindManifests(ctx, labels)
	if err != nil {
		return nil, fmt.Errorf("loading snapshot state: %w", err)
	}
	// Newest state wins.
	sort.Slice(entries, func(i, j int) bool { return entries[i].ModTime.Before(entries[j].ModTime) })
	out := map[string]snapState{}
	for _, e := range entries {
		id := e.Labels[labelSnapshot]
		s := out[id]
		s.hold = e.Labels[labelHold] == "true"
		s.retainUntil = time.Time{}
		if v := e.Labels[labelRetain]; v != "" {
			if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
				s.retainUntil = t
			}
		}
		s.ids = append(s.ids, e.ID)
		out[id] = s
	}
	return out, nil
}

func parseSummary(m *snapshot.Manifest) (*summary, bool) {
	if m == nil || m.Source.Host != clientHost || !strings.HasPrefix(m.Description, descPrefix) {
		return nil, false
	}
	var s summary
	if err := json.Unmarshal([]byte(strings.TrimPrefix(m.Description, descPrefix)), &s); err != nil {
		return nil, false
	}
	return &s, true
}

func (f *Format) toInfo(m *snapshot.Manifest, s *summary, st snapState) model.SnapshotInfo {
	info := model.SnapshotInfo{
		ID:             string(m.ID),
		Destination:    f.dest.Name,
		Format:         Kind,
		UnitKey:        strings.TrimPrefix(m.Source.Path, "/"),
		Unit:           s.Unit,
		Time:           m.StartTime.ToTime().UTC(),
		Tags:           s.Tags,
		Encrypted:      s.Encrypted,
		RetainUntil:    s.RetainUntil,
		Refs:           s.Refs,
		ArtifactCounts: s.ArtifactCounts,
		LegalHold:      st.hold,
	}
	if !st.retainUntil.IsZero() && st.retainUntil.After(info.RetainUntil) {
		info.RetainUntil = st.retainUntil
	}
	if m.RootEntry != nil && m.RootEntry.DirSummary != nil {
		info.Size = m.RootEntry.DirSummary.TotalFileSize
	} else {
		info.Size = m.Stats.TotalFileSize
	}
	return info
}

// List implements format.Format.
func (f *Format) List(ctx context.Context, filter model.SnapshotFilter) ([]model.SnapshotInfo, error) {
	rep, err := f.repository(ctx)
	if err != nil {
		return nil, err
	}
	if err := rep.Refresh(ctx); err != nil {
		f.log.Debug("kopia index refresh failed", "error", redact.Error(err))
	}
	var src *snapshot.SourceInfo
	if filter.UnitKey != "" {
		s := sourceInfo(filter.UnitKey)
		src = &s
	}
	ids, err := snapshot.ListSnapshotManifests(ctx, rep, src, nil)
	if err != nil {
		return nil, fmt.Errorf("listing snapshots: %s", redact.Error(err))
	}
	mans, err := snapshot.LoadSnapshots(ctx, rep, ids)
	if err != nil {
		return nil, fmt.Errorf("loading snapshots: %s", redact.Error(err))
	}
	states, err := loadStates(ctx, rep, "")
	if err != nil {
		return nil, err
	}
	out := make([]model.SnapshotInfo, 0, len(mans))
	for _, m := range mans {
		s, ok := parseSummary(m)
		if !ok {
			continue // not written by bilge-pump
		}
		info := f.toInfo(m, s, states[string(m.ID)])
		if filter.Match(info) {
			out = append(out, info)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Time.Equal(out[j].Time) {
			return out[i].ID < out[j].ID
		}
		return out[i].Time.Before(out[j].Time)
	})
	return out, nil
}

func (f *Format) load(ctx context.Context, rep repo.Repository, id string) (*snapshot.Manifest, *summary, error) {
	m, err := snapshot.LoadSnapshot(ctx, rep, manifest.ID(id))
	if err != nil {
		if errors.Is(err, snapshot.ErrSnapshotNotFound) {
			return nil, nil, fmt.Errorf("%w: %s", bformat.ErrSnapshotNotFound, id)
		}
		return nil, nil, fmt.Errorf("loading snapshot %s: %s", id, redact.Error(err))
	}
	s, ok := parseSummary(m)
	if !ok {
		return nil, nil, fmt.Errorf("%w: %s is not a bilge-pump snapshot", bformat.ErrSnapshotNotFound, id)
	}
	return m, s, nil
}

// Get implements format.Format.
func (f *Format) Get(ctx context.Context, id string) (model.SnapshotInfo, error) {
	rep, err := f.repository(ctx)
	if err != nil {
		return model.SnapshotInfo{}, err
	}
	m, s, err := f.load(ctx, rep, id)
	if err != nil {
		return model.SnapshotInfo{}, err
	}
	states, err := loadStates(ctx, rep, id)
	if err != nil {
		return model.SnapshotInfo{}, err
	}
	return f.toInfo(m, s, states[id]), nil
}

// Delete implements format.Format. Blob space is reclaimed by full
// maintenance (subject to kopia's GC safety margins and blob retention).
func (f *Format) Delete(ctx context.Context, id string) error {
	rep, err := f.repository(ctx)
	if err != nil {
		return err
	}
	info, err := f.Get(ctx, id)
	if err != nil {
		return err
	}
	if info.Locked(time.Now()) {
		return fmt.Errorf("%w: %s", bformat.ErrLocked, id)
	}
	states, err := loadStates(ctx, rep, id)
	if err != nil {
		return err
	}
	return repo.WriteSession(ctx, rep, repo.WriteSessionOptions{Purpose: "bilge-pump:delete"}, func(ctx context.Context, w repo.RepositoryWriter) error {
		if err := w.DeleteManifest(ctx, manifest.ID(id)); err != nil {
			return fmt.Errorf("deleting snapshot %s: %w", id, err)
		}
		for _, sid := range states[id].ids {
			if err := w.DeleteManifest(ctx, sid); err != nil {
				return fmt.Errorf("deleting snapshot state: %w", err)
			}
		}
		return nil
	})
}

func (f *Format) updateState(ctx context.Context, id string, mutate func(*snapState)) error {
	rep, err := f.repository(ctx)
	if err != nil {
		return err
	}
	if _, _, err := f.load(ctx, rep, id); err != nil {
		return err
	}
	states, err := loadStates(ctx, rep, id)
	if err != nil {
		return err
	}
	st := states[id]
	mutate(&st)
	return repo.WriteSession(ctx, rep, repo.WriteSessionOptions{Purpose: "bilge-pump:state"}, func(ctx context.Context, w repo.RepositoryWriter) error {
		mds, err := w.FindManifests(ctx, map[string]string{manifest.TypeLabelKey: stateManifestType, labelSnapshot: id})
		if err != nil {
			return err
		}
		for _, md := range mds {
			if err := w.DeleteManifest(ctx, md.ID); err != nil {
				return err
			}
		}
		_, err = w.PutManifest(ctx, stateLabels(id, st.hold, st.retainUntil), stateEmpty{})
		return err
	})
}

// SetLegalHold implements format.Format. The hold is logical (enforced by
// bilge-pump, recorded in the repository); it does not add a storage-level lock.
func (f *Format) SetLegalHold(ctx context.Context, id string, on bool) error {
	return f.updateState(ctx, id, func(s *snapState) { s.hold = on })
}

// ExtendRetention implements format.Format. It records a later retain-until
// date that Delete honours. Storage-level blob locks are managed by kopia's
// rolling retention (see package docs); this does not shorten or extend them.
func (f *Format) ExtendRetention(ctx context.Context, id string, until time.Time) error {
	return f.updateState(ctx, id, func(s *snapState) {
		if until.After(s.retainUntil) {
			s.retainUntil = until
		}
	})
}
