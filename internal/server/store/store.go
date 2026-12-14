// Package store persists bilge-pump server state (users, sessions, API tokens,
// configuration versions, jobs and their events, a snapshot cache and the
// hash-chained audit log) in SQLite or PostgreSQL.
//
// Both drivers share one schema: times are unix milliseconds, booleans are
// 0/1 integers and structured values are JSON text. Migrations are embedded,
// versioned and forward-only.
package store

import (
	"context"
	"errors"
	"time"
)

// Errors.
var (
	ErrNotFound  = errors.New("not found")
	ErrDuplicate = errors.New("duplicate")
	ErrConflict  = errors.New("conflict")
)

// Job statuses stored in the jobs table.
const (
	JobQueued    = "queued"
	JobRunning   = "running"
	JobSuccess   = "success"
	JobPartial   = "partial"
	JobFailed    = "failed"
	JobCancelled = "cancelled"
)

// Job types.
const (
	JobBackup  = "backup"
	JobRestore = "restore"
	JobVerify  = "verify"
	JobDrill   = "drill"
	JobPrune   = "prune"
)

// Finished reports whether a status is terminal.
func Finished(status string) bool {
	switch status {
	case JobSuccess, JobPartial, JobFailed, JobCancelled:
		return true
	}
	return false
}

// User is a console / API user.
type User struct {
	ID                 string    `json:"id"`
	Username           string    `json:"username"`
	DisplayName        string    `json:"displayName,omitempty"`
	Email              string    `json:"email,omitempty"`
	Role               string    `json:"role"`
	PasswordHash       string    `json:"-"`
	MustChangePassword bool      `json:"mustChangePassword,omitempty"`
	Disabled           bool      `json:"disabled,omitempty"`
	OIDCIssuer         string    `json:"oidcIssuer,omitempty"`
	OIDCSubject        string    `json:"oidcSubject,omitempty"`
	FailedLogins       int       `json:"-"`
	LockedUntil        time.Time `json:"lockedUntil,omitzero"`
	LastLogin          time.Time `json:"lastLogin,omitzero"`
	Created            time.Time `json:"created"`
	Workspace          string    `json:"workspace"`
}

// Local reports whether the user authenticates with a password.
func (u *User) Local() bool { return u.OIDCSubject == "" }

// Session is a browser session. IDHash is sha256(token).
type Session struct {
	IDHash   string
	UserID   string
	CSRF     string
	Created  time.Time
	Expires  time.Time
	LastSeen time.Time
	UAHash   string
	IPHash   string
	Via      string // local | oidc
}

// APIToken is a hashed bearer token.
type APIToken struct {
	ID       string    `json:"id"`
	UserID   string    `json:"userId"`
	Name     string    `json:"name"`
	Prefix   string    `json:"prefix"`
	Hash     string    `json:"-"`
	Role     string    `json:"role"`
	Created  time.Time `json:"created"`
	Expires  time.Time `json:"expires,omitzero"`
	LastUsed time.Time `json:"lastUsed,omitzero"`
}

// ConfigVersion is one stored configuration document.
type ConfigVersion struct {
	ID      int64     `json:"id"`
	YAML    string    `json:"yaml,omitempty"`
	Author  string    `json:"author"`
	Created time.Time `json:"created"`
	Comment string    `json:"comment,omitempty"`
	Active  bool      `json:"active"`
}

// Job is a queued or executed operation. ID is also the engine run ID.
type Job struct {
	ID              string    `json:"id"`
	Type            string    `json:"type"`
	Policy          string    `json:"policy,omitempty"`
	Request         string    `json:"request"` // JSON
	Status          string    `json:"status"`
	Attempts        int       `json:"attempts"`
	LeaseOwner      string    `json:"leaseOwner,omitempty"`
	LeaseExpires    time.Time `json:"leaseExpires,omitzero"`
	Created         time.Time `json:"created"`
	Started         time.Time `json:"started,omitzero"`
	Finished        time.Time `json:"finished,omitzero"`
	Result          string    `json:"result,omitempty"` // JSON
	Error           string    `json:"error,omitempty"`
	CreatedBy       string    `json:"createdBy,omitempty"`
	Trigger         string    `json:"trigger,omitempty"`
	ScheduleKey     string    `json:"scheduleKey,omitempty"`
	ScheduledFor    time.Time `json:"scheduledFor,omitzero"`
	CancelRequested bool      `json:"cancelRequested,omitempty"`
}

// JobFilter selects jobs. Results are newest first.
type JobFilter struct {
	Type     string
	Policy   string
	Status   string
	Limit    int
	Before   time.Time // cursor: created strictly before
	BeforeID string    // tie breaker for equal created times
}

// JobEvent is one persisted engine event for a job.
type JobEvent struct {
	JobID       string    `json:"jobId"`
	Seq         int64     `json:"seq"`
	Time        time.Time `json:"time"`
	Level       string    `json:"level"`
	Type        string    `json:"type"`
	Message     string    `json:"message"`
	UnitKey     string    `json:"unitKey,omitempty"`
	Destination string    `json:"destination,omitempty"`
	Fields      string    `json:"fields,omitempty"` // JSON
}

// SnapshotRow is a cached snapshot listing entry.
type SnapshotRow struct {
	Destination string    `json:"destination"`
	ID          string    `json:"id"`
	UnitKey     string    `json:"unitKey"`
	Time        time.Time `json:"time"`
	Size        int64     `json:"size"`
	Info        string    `json:"info"` // JSON model.SnapshotInfo
	Refreshed   time.Time `json:"refreshed"`
}

// DestinationSummary aggregates cached snapshots for a destination.
type DestinationSummary struct {
	Destination string    `json:"destination"`
	Snapshots   int       `json:"snapshots"`
	Units       int       `json:"units"`
	Bytes       int64     `json:"bytes"`
	Latest      time.Time `json:"latest,omitzero"`
	Refreshed   time.Time `json:"refreshed,omitzero"`
}

// AuditEntry is one record of the hash-chained audit log.
type AuditEntry struct {
	Seq      int64     `json:"seq"`
	Time     time.Time `json:"time"`
	Actor    string    `json:"actor"`
	Action   string    `json:"action"`
	Target   string    `json:"target,omitempty"`
	Details  string    `json:"details,omitempty"` // JSON
	IP       string    `json:"ip,omitempty"`
	PrevHash string    `json:"prevHash"`
	Hash     string    `json:"hash"`
}

// Store is the persistence interface used by the server.
type Store interface {
	Driver() string
	Ping(ctx context.Context) error
	Close() error

	GetSetting(ctx context.Context, key string) (string, bool, error)
	SetSetting(ctx context.Context, key, value string) error

	CountUsers(ctx context.Context) (int, error)
	CreateUser(ctx context.Context, u *User) error
	UpdateUser(ctx context.Context, u *User) error
	DeleteUser(ctx context.Context, id string) error
	GetUser(ctx context.Context, id string) (*User, error)
	GetUserByName(ctx context.Context, username string) (*User, error)
	GetUserBySubject(ctx context.Context, issuer, subject string) (*User, error)
	ListUsers(ctx context.Context) ([]User, error)

	CreateSession(ctx context.Context, s *Session) error
	GetSession(ctx context.Context, idHash string) (*Session, error)
	TouchSession(ctx context.Context, idHash string, lastSeen time.Time) error
	DeleteSession(ctx context.Context, idHash string) error
	DeleteUserSessions(ctx context.Context, userID string) error
	// DeleteUserSessionsExcept deletes the user's sessions other than keep
	// (a session ID hash; "" keeps none).
	DeleteUserSessionsExcept(ctx context.Context, userID, keep string) error
	DeleteExpiredSessions(ctx context.Context, now time.Time) (int64, error)

	CreateToken(ctx context.Context, t *APIToken) error
	GetTokenByHash(ctx context.Context, hash string) (*APIToken, error)
	ListTokens(ctx context.Context, userID string) ([]APIToken, error)
	DeleteToken(ctx context.Context, id string) error
	DeleteUserTokens(ctx context.Context, userID string) error
	TouchToken(ctx context.Context, id string, t time.Time) error

	SaveConfigVersion(ctx context.Context, v *ConfigVersion, activate bool) error
	ActiveConfig(ctx context.Context) (*ConfigVersion, error)
	GetConfigVersion(ctx context.Context, id int64) (*ConfigVersion, error)
	ListConfigVersions(ctx context.Context, limit int) ([]ConfigVersion, error)
	ActivateConfig(ctx context.Context, id int64) error

	// EnqueueJob inserts a queued job. Returns ErrDuplicate when a job with
	// the same (ScheduleKey, ScheduledFor) exists.
	EnqueueJob(ctx context.Context, j *Job) error
	GetJob(ctx context.Context, id string) (*Job, error)
	ListJobs(ctx context.Context, f JobFilter) ([]Job, error)
	// LeaseJob atomically claims the oldest runnable queued job. Backup jobs
	// are skipped while another backup of the same policy is running.
	// Returns nil, nil when there is nothing to do.
	LeaseJob(ctx context.Context, owner string, lease time.Duration, now time.Time) (*Job, error)
	// RenewLease extends a lease. Returns ErrConflict when the lease is no
	// longer held by owner. cancel reports a pending cancellation request.
	RenewLease(ctx context.Context, id, owner string, until time.Time) (cancel bool, err error)
	FinishJob(ctx context.Context, id, owner, status, result, errMsg string, now time.Time) error
	// RequestCancel marks a job for cancellation; queued jobs are cancelled
	// immediately. Returns the resulting job.
	RequestCancel(ctx context.Context, id string, now time.Time) (*Job, error)
	// RequeueExpired re-queues running jobs whose lease expired (attempts <
	// maxAttempts) and fails the rest.
	RequeueExpired(ctx context.Context, now time.Time, maxAttempts int) (requeued, failed int64, err error)
	LatestJobs(ctx context.Context, jobType string) ([]Job, error) // newest job per policy

	AppendJobEvents(ctx context.Context, evs []JobEvent) error
	ListJobEvents(ctx context.Context, jobID string, afterSeq int64, limit int) ([]JobEvent, error)
	LastJobEventSeq(ctx context.Context, jobID string) (int64, error)

	ReplaceSnapshots(ctx context.Context, destination string, rows []SnapshotRow) error
	UpsertSnapshot(ctx context.Context, row SnapshotRow) error
	DeleteSnapshot(ctx context.Context, destination, id string) error
	ListSnapshots(ctx context.Context, destination, unitKey string, limit int) ([]SnapshotRow, error)
	GetSnapshot(ctx context.Context, destination, id string) (*SnapshotRow, error)
	SnapshotUnits(ctx context.Context, destination string) ([]string, error)
	SnapshotSummary(ctx context.Context) ([]DestinationSummary, error)

	AppendAudit(ctx context.Context, e *AuditEntry) error
	ListAudit(ctx context.Context, beforeSeq int64, limit int) ([]AuditEntry, error)
	// IterateAudit calls fn for every entry in sequence order.
	IterateAudit(ctx context.Context, fn func(AuditEntry) error) error
}
