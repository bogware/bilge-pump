// Package engine orchestrates backup, restore, verification, drills and
// pruning. It is the single implementation used by both the CLI and the
// server; front ends only translate user input into requests and render
// results and events.
package engine

import (
	"time"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/format"
	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/provider"
)

// Status of a run, unit, check or restore.
type Status string

// Statuses.
const (
	StatusPending   Status = "pending"
	StatusRunning   Status = "running"
	StatusSuccess   Status = "success"
	StatusPartial   Status = "partial" // some units failed
	StatusFailed    Status = "failed"
	StatusCancelled Status = "cancelled"
	StatusSkipped   Status = "skipped"
	// StatusUnchanged: the source is the same as in the newest snapshot of
	// every destination, so no new snapshot was needed.
	StatusUnchanged Status = "unchanged"
)

// Triggers recorded on runs.
const (
	TriggerManual   = "manual"
	TriggerSchedule = "schedule"
	TriggerAPI      = "api"
	TriggerDrill    = "drill"
)

// ----------------------------------------------------------------------------
// Backup
// ----------------------------------------------------------------------------

// BackupRequest starts a backup run of a policy.
type BackupRequest struct {
	Policy string `json:"policy"`
	// Sources / Destinations restrict the run to a subset (default: all of the policy's).
	Sources      []string `json:"sources,omitempty"`
	Destinations []string `json:"destinations,omitempty"`
	// Units restricts to unit keys or "owner/name" globs.
	Units   []string `json:"units,omitempty"`
	Trigger string   `json:"trigger,omitempty"`
	DryRun  bool     `json:"dryRun,omitempty"` // discover and plan only
	// Full captures every unit, including those that have not changed. Runs
	// with Tags are always full.
	Full bool              `json:"full,omitempty"`
	Tags map[string]string `json:"tags,omitempty"`
	// Shard ("INDEX/COUNT", such as "2/4") backs up one part of the policy.
	// Run every index to cover all of it, at the same time or one by one.
	Shard string `json:"shard,omitempty"`
	// RunID may be preassigned by the server (job ID); generated otherwise.
	RunID string `json:"runId,omitempty"`
}

// RunResult describes a finished backup run.
type RunResult struct {
	RunID      string        `json:"runId"`
	Policy     string        `json:"policy"`
	Trigger    string        `json:"trigger"`
	Status     Status        `json:"status"`
	DryRun     bool          `json:"dryRun,omitempty"`
	Full       bool          `json:"full,omitempty"`
	Shard      string        `json:"shard,omitempty"`
	StartedAt  time.Time     `json:"startedAt"`
	FinishedAt time.Time     `json:"finishedAt"`
	SkipReason string        `json:"skipReason,omitempty"` // status skipped
	Units      []UnitResult  `json:"units"`
	Pruned     []PruneResult `json:"pruned,omitempty"`
	Stats      RunStats      `json:"stats"`
	// NewUnits were backed up for the first time. MissingUnits have
	// snapshots but are no longer found in the sources; each is listed
	// once, by the first run that misses it.
	NewUnits     []string          `json:"newUnits,omitempty"`
	MissingUnits []string          `json:"missingUnits,omitempty"`
	Errors       []string          `json:"errors,omitempty"` // run-level errors (discovery, destination init)
	Tags         map[string]string `json:"tags,omitempty"`
}

// RunStats aggregates a run.
type RunStats struct {
	UnitsTotal     int   `json:"unitsTotal"`
	UnitsSucceeded int   `json:"unitsSucceeded"`
	UnitsFailed    int   `json:"unitsFailed"`
	UnitsSkipped   int   `json:"unitsSkipped"`
	UnitsUnchanged int   `json:"unitsUnchanged"`
	Snapshots      int   `json:"snapshots"`
	BytesUploaded  int64 `json:"bytesUploaded"`
	Warnings       int   `json:"warnings"`
}

// UnitResult is the outcome for one unit in a run.
type UnitResult struct {
	UnitKey string     `json:"unitKey"`
	Unit    model.Unit `json:"unit"`
	Status  Status     `json:"status"`
	// Snapshots maps destination name to snapshot ID.
	Snapshots   map[string]string       `json:"snapshots,omitempty"`
	Bytes       int64                   `json:"bytes,omitempty"`
	DurationSec float64                 `json:"durationSec"`
	Error       string                  `json:"error,omitempty"`
	Warnings    []string                `json:"warnings,omitempty"`
	Skipped     []model.SkippedArtifact `json:"skipped,omitempty"`
	// Changes compares the refs with the previous snapshot (nil: no
	// previous snapshot, or the same refs).
	Changes *RefChanges `json:"changes,omitempty"`
	// SkipReason is set when the unit was skipped entirely (dry-run, filter)
	// or left as it was (unchanged).
	SkipReason string `json:"skipReason,omitempty"`
}

// ----------------------------------------------------------------------------
// Snapshots, retention
// ----------------------------------------------------------------------------

// PruneRequest applies retention.
type PruneRequest struct {
	Policy       string   `json:"policy"`
	Destinations []string `json:"destinations,omitempty"`
	DryRun       bool     `json:"dryRun,omitempty"`
}

// PruneResult describes retention decisions for one destination.
type PruneResult struct {
	Destination string           `json:"destination"`
	Kept        []RetentionEntry `json:"kept"`
	Deleted     []RetentionEntry `json:"deleted"`
	Locked      []RetentionEntry `json:"locked,omitempty"` // would delete, but protected
	Errors      []string         `json:"errors,omitempty"`
	DryRun      bool             `json:"dryRun,omitempty"`
}

// RetentionEntry is a snapshot with the reasons for its retention decision.
type RetentionEntry struct {
	SnapshotID string    `json:"snapshotId"`
	UnitKey    string    `json:"unitKey"`
	Time       time.Time `json:"time"`
	Reasons    []string  `json:"reasons,omitempty"`
}

// ----------------------------------------------------------------------------
// Restore
// ----------------------------------------------------------------------------

// Restore target types.
const (
	TargetLocal    = "local"    // directory: bare mirror or working tree, plus metadata
	TargetGit      = "git"      // any git URL (push)
	TargetProvider = "provider" // a configured source (creates repo, imports metadata)
)

// RestoreRequest restores one snapshot.
type RestoreRequest struct {
	Destination string `json:"destination"`
	// SnapshotID selects an exact snapshot; otherwise UnitKey (+ optional At)
	// selects the newest snapshot at or before At.
	SnapshotID string    `json:"snapshotId,omitempty"`
	UnitKey    string    `json:"unitKey,omitempty"`
	At         time.Time `json:"at,omitzero"`

	Target RestoreTarget `json:"target"`
	// Kinds restricts artifact kinds (default: everything in the snapshot
	// that the target supports).
	Kinds []model.ArtifactKind `json:"kinds,omitempty"`
	// UserMap maps source users to target users for metadata import.
	UserMap map[string]string `json:"userMap,omitempty"`
	// NotifyUsers lets a provider restore notify people (assignments,
	// review requests, mentions). Default false: restores are quiet and only
	// users named in UserMap are assigned.
	NotifyUsers bool `json:"notifyUsers,omitempty"`
	DryRun      bool `json:"dryRun,omitempty"`
	// RunID may be preassigned by the server.
	RunID string `json:"runId,omitempty"`
}

// RestoreTarget describes where to restore.
type RestoreTarget struct {
	Type string `json:"type"` // local | git | provider

	// local
	Path string `json:"path,omitempty"`
	// Bare writes a bare mirror instead of a working tree (default false).
	Bare bool `json:"bare,omitempty"`
	// Ref to check out for working trees (default: HEAD of the snapshot).
	Ref string `json:"ref,omitempty"`

	// git
	URL      string           `json:"url,omitempty"`
	Username string           `json:"username,omitempty"`
	Password config.SecretRef `json:"password,omitempty"`
	SSHKey   config.SecretRef `json:"sshKey,omitempty"`

	// provider
	Source        string `json:"source,omitempty"`
	Owner         string `json:"owner,omitempty"`
	Name          string `json:"name,omitempty"`
	Visibility    string `json:"visibility,omitempty"`
	Create        bool   `json:"create,omitempty"`
	AllowExisting bool   `json:"allowExisting,omitempty"`

	// git + provider
	IncludePullRefs bool `json:"includePullRefs,omitempty"`
	// Force allows non-fast-forward ref updates on the target.
	Force bool `json:"force,omitempty"`
	// AllowCommitReferences pushes history whose commit messages reference
	// issues or pull requests in other repositories on the target's server
	// (e.g. "fixes example-org/widgets#12"), or Azure DevOps work items
	// ("#12") where commit mention linking could not be turned off. By
	// default the restore refuses: the server would link or add events to
	// those items, and closing keywords could close them, writing into
	// resources the restore must not change.
	AllowCommitReferences bool `json:"allowCommitReferences,omitempty"`
}

// RestoreResult describes a finished restore.
type RestoreResult struct {
	RunID       string                 `json:"runId"`
	Snapshot    model.SnapshotInfo     `json:"snapshot"`
	Target      RestoreTarget          `json:"target"`
	Status      Status                 `json:"status"`
	DryRun      bool                   `json:"dryRun,omitempty"`
	Path        string                 `json:"path,omitempty"`
	RefsPushed  int                    `json:"refsPushed,omitempty"`
	LFSObjects  int                    `json:"lfsObjects,omitempty"`
	Import      *provider.ImportReport `json:"import,omitempty"`
	Warnings    []string               `json:"warnings,omitempty"`
	Error       string                 `json:"error,omitempty"`
	StartedAt   time.Time              `json:"startedAt"`
	FinishedAt  time.Time              `json:"finishedAt"`
	TargetURL   string                 `json:"targetUrl,omitempty"`
	ManualSteps []string               `json:"manualSteps,omitempty"`
}

// ----------------------------------------------------------------------------
// Verify / drill
// ----------------------------------------------------------------------------

// VerifyRequest checks destination integrity.
type VerifyRequest struct {
	Destinations []string `json:"destinations,omitempty"` // default all
	Policy       string   `json:"policy,omitempty"`       // default settings from policy
	// ReadDataPercent overrides the policy setting.
	ReadDataPercent float64 `json:"readDataPercent,omitempty"`
	// Deep materializes the latest snapshot of each unit and runs fsck and
	// manifest checks (expensive).
	Deep   bool                 `json:"deep,omitempty"`
	Filter model.SnapshotFilter `json:"filter,omitzero"`
	RunID  string               `json:"runId,omitempty"`
}

// VerifyResult is the outcome for one destination.
type VerifyResult struct {
	Destination string               `json:"destination"`
	Status      Status               `json:"status"`
	Report      *format.VerifyReport `json:"report,omitempty"`
	Deep        []SnapshotCheck      `json:"deep,omitempty"`
	Error       string               `json:"error,omitempty"`
}

// SnapshotCheck is a deep check of one snapshot.
type SnapshotCheck struct {
	Destination string  `json:"destination"`
	SnapshotID  string  `json:"snapshotId"`
	UnitKey     string  `json:"unitKey"`
	AgeHours    float64 `json:"ageHours"`
	// ConfirmedAt is when a backup run last found the source unchanged
	// since this snapshot.
	ConfirmedAt  time.Time `json:"confirmedAt,omitzero"`
	Materialized bool      `json:"materialized"`
	FsckOK       bool      `json:"fsckOk"`
	RefsMatch    bool      `json:"refsMatch"`
	MetadataOK   bool      `json:"metadataOk"`
	// ProviderRestored is set for provider drills.
	ProviderRestored *bool   `json:"providerRestored,omitempty"`
	DurationSec      float64 `json:"durationSec"`
	Error            string  `json:"error,omitempty"`
}

// OK reports whether every check passed.
func (c SnapshotCheck) OK() bool {
	return c.Error == "" && c.Materialized && c.FsckOK && c.RefsMatch && c.MetadataOK && (c.ProviderRestored == nil || *c.ProviderRestored)
}

// DrillRequest runs a restore drill for a policy.
type DrillRequest struct {
	Policy string `json:"policy"`
	// SampleSize overrides the policy (0 = policy default).
	SampleSize int    `json:"sampleSize,omitempty"`
	Trigger    string `json:"trigger,omitempty"`
	RunID      string `json:"runId,omitempty"`
}

// DrillResult is the outcome of a drill.
type DrillResult struct {
	RunID      string          `json:"runId"`
	Policy     string          `json:"policy"`
	Status     Status          `json:"status"`
	StartedAt  time.Time       `json:"startedAt"`
	FinishedAt time.Time       `json:"finishedAt"`
	Checks     []SnapshotCheck `json:"checks"`
	// ReportFiles lists written report paths (JSON, JUnit XML, Markdown).
	ReportFiles []string `json:"reportFiles,omitempty"`
	Errors      []string `json:"errors,omitempty"`
}

// ----------------------------------------------------------------------------
// Doctor / keys
// ----------------------------------------------------------------------------

// Check statuses for doctor.
const (
	CheckOK   = "ok"
	CheckWarn = "warn"
	CheckFail = "fail"
)

// DoctorReport is a redacted environment diagnosis.
type DoctorReport struct {
	Version string        `json:"version"`
	Checks  []DoctorCheck `json:"checks"`
}

// DoctorCheck is one diagnostic.
type DoctorCheck struct {
	Category string `json:"category"` // tooling | config | source | destination | keyring
	Name     string `json:"name"`
	Status   string `json:"status"`
	Detail   string `json:"detail,omitempty"`
}

// Failed reports whether any check failed.
func (r *DoctorReport) Failed() bool {
	for _, c := range r.Checks {
		if c.Status == CheckFail {
			return true
		}
	}
	return false
}

// KeyringStatus describes a destination's keyring.
type KeyringStatus struct {
	Destination string    `json:"destination"`
	Encrypted   bool      `json:"encrypted"`
	Exists      bool      `json:"exists"`
	Identities  int       `json:"identities"`
	Recipient   string    `json:"recipient,omitempty"`
	Wrappers    []string  `json:"wrappers,omitempty"`
	Created     time.Time `json:"created,omitzero"`
	Updated     time.Time `json:"updated,omitzero"`
}
