package config

import (
	"os"
	"path/filepath"
	"time"

	"github.com/bogware/bilge-pump/internal/model"
)

// Default values.
const (
	DefaultConcurrency     = 4
	DefaultRetries         = 2
	DefaultUnitTimeout     = Duration(6 * time.Hour)
	DefaultGitTimeout      = Duration(6 * time.Hour)
	DefaultFormat          = "kopia"
	DefaultCompression     = "zstd"
	DefaultListen          = ":8080"
	DefaultWorkers         = 2
	DefaultDrillSampleSize = 5
	DefaultDrillMaxAge     = Duration(48 * time.Hour)
	DefaultFullEvery       = Duration(7 * 24 * time.Hour)
	DefaultBundleFullEvery = 30
	DefaultBundleFullIntvl = Duration(30 * 24 * time.Hour)
	DefaultSessionTTL      = Duration(12 * time.Hour)
	DefaultReadDataPercent = 10
)

// Bool returns a pointer to b (helper for optional booleans).
func Bool(b bool) *bool { return &b }

// BoolOr dereferences p or returns def.
func BoolOr(p *bool, def bool) bool {
	if p == nil {
		return def
	}
	return *p
}

// DefaultCacheDir returns the default persistent cache directory.
func DefaultCacheDir() string {
	if d := os.Getenv("BILGE_PUMP_CACHE_DIR"); d != "" {
		return d
	}
	if d, err := os.UserCacheDir(); err == nil {
		return filepath.Join(d, "bilge-pump")
	}
	return filepath.Join(os.TempDir(), "bilge-pump-cache")
}

// ApplyDefaults fills unset fields with defaults. It is idempotent.
func ApplyDefaults(c *Config) {
	if c.Version == 0 {
		c.Version = CurrentVersion
	}
	if c.Workspace.CacheDir == "" {
		c.Workspace.CacheDir = DefaultCacheDir()
	}
	if c.Workspace.TempDir == "" {
		c.Workspace.TempDir = filepath.Join(c.Workspace.CacheDir, "tmp")
	}
	if c.Git.Engine == "" {
		c.Git.Engine = "auto"
	}
	if c.Git.Timeout == 0 {
		c.Git.Timeout = DefaultGitTimeout
	}
	if c.Git.LFS == nil {
		c.Git.LFS = Bool(true)
	}
	for i := range c.Destinations {
		d := &c.Destinations[i]
		if d.Format == "" {
			d.Format = DefaultFormat
		}
		if d.Encryption.Mode == "" {
			d.Encryption.Mode = "age"
		}
		if d.Compression.Algorithm == "" {
			d.Compression.Algorithm = DefaultCompression
		}
		if d.Immutability.Mode == "" {
			d.Immutability.Mode = "none"
		}
		if d.Bundle.FullEvery == 0 {
			d.Bundle.FullEvery = DefaultBundleFullEvery
		}
		if d.Bundle.FullInterval == 0 {
			d.Bundle.FullInterval = DefaultBundleFullIntvl
		}
		if d.Format == "git-remote" && d.Storage.Type == "" {
			// git-remote does not use object storage.
			d.Storage.Type = "none"
		}
	}
	for i := range c.Policies {
		p := &c.Policies[i]
		if p.Concurrency == 0 {
			p.Concurrency = DefaultConcurrency
		}
		if p.Retries == 0 {
			p.Retries = DefaultRetries
		}
		if p.UnitTimeout == 0 {
			p.UnitTimeout = DefaultUnitTimeout
		}
		if p.Schedule.MissedRuns == "" {
			p.Schedule.MissedRuns = "skip"
		}
		if p.Incremental.SkipUnchanged == nil {
			p.Incremental.SkipUnchanged = Bool(true)
		}
		if p.Incremental.FullEvery == 0 {
			p.Incremental.FullEvery = DefaultFullEvery
		}
		if p.Retention.Prune == nil {
			p.Retention.Prune = Bool(true)
		}
		if p.Verify.Fsck == nil {
			p.Verify.Fsck = Bool(true)
		}
		if p.Verify.AfterWrite == nil {
			p.Verify.AfterWrite = Bool(true)
		}
		if p.Verify.ReadDataPercent == 0 {
			p.Verify.ReadDataPercent = DefaultReadDataPercent
		}
		if p.Drill.SampleSize == 0 {
			p.Drill.SampleSize = DefaultDrillSampleSize
		}
		if p.Drill.Target == "" {
			p.Drill.Target = "local"
		}
		if p.Drill.Cleanup == nil {
			p.Drill.Cleanup = Bool(true)
		}
		if p.Drill.MaxAge == 0 {
			p.Drill.MaxAge = DefaultDrillMaxAge
		}
	}
	for i := range c.Notifications {
		n := &c.Notifications[i]
		if len(n.On) == 0 {
			n.On = []string{"failure", "partial", "drill-failure", "verify-failure", "source-alert"}
		}
		if n.Email != nil {
			if n.Email.Port == 0 {
				n.Email.Port = 587
			}
			if n.Email.TLS == "" {
				n.Email.TLS = "starttls"
			}
		}
	}
	s := &c.Server
	if s.Listen == "" {
		s.Listen = DefaultListen
	}
	if s.Store.Driver == "" {
		s.Store.Driver = "sqlite"
	}
	if s.Store.Driver == "sqlite" && s.Store.Path == "" {
		s.Store.Path = filepath.Join(c.Workspace.CacheDir, "server.db")
	}
	if s.ConfigMode == "" {
		s.ConfigMode = "database"
	}
	if s.Workers == 0 {
		s.Workers = DefaultWorkers
	}
	if s.Auth.SessionTTL == 0 {
		s.Auth.SessionTTL = DefaultSessionTTL
	}
	if s.Auth.OIDC != nil && s.Auth.OIDC.GroupsClaim == "" {
		s.Auth.OIDC.GroupsClaim = "groups"
	}
	if c.Telemetry.Log.Level == "" {
		c.Telemetry.Log.Level = "info"
	}
	if c.Telemetry.Log.Format == "" {
		c.Telemetry.Log.Format = "text"
	}
}

// Source returns the named source.
func (c *Config) Source(name string) (*Source, bool) {
	for i := range c.Sources {
		if c.Sources[i].Name == name {
			return &c.Sources[i], true
		}
	}
	return nil, false
}

// Destination returns the named destination.
func (c *Config) Destination(name string) (*Destination, bool) {
	for i := range c.Destinations {
		if c.Destinations[i].Name == name {
			return &c.Destinations[i], true
		}
	}
	return nil, false
}

// Policy returns the named policy.
func (c *Config) Policy(name string) (*Policy, bool) {
	for i := range c.Policies {
		if c.Policies[i].Name == name {
			return &c.Policies[i], true
		}
	}
	return nil, false
}

// Notifier returns the named notifier.
func (c *Config) Notifier(name string) (*Notifier, bool) {
	for i := range c.Notifications {
		if c.Notifications[i].Name == name {
			return &c.Notifications[i], true
		}
	}
	return nil, false
}

// ArtifactSet resolves the selection into a set of kinds.
func (a ArtifactSelection) ArtifactSet() (model.ArtifactSet, error) {
	var set model.ArtifactSet
	if len(a.Include) == 0 {
		set = model.DefaultArtifacts()
	} else {
		set = model.ArtifactSet{}
		for _, s := range a.Include {
			if s == "all" {
				for _, k := range model.AllArtifacts {
					set[k] = true
				}
				continue
			}
			if s == "default" {
				for k := range model.DefaultArtifacts() {
					set[k] = true
				}
				continue
			}
			k, err := model.ParseArtifactKind(s)
			if err != nil {
				return nil, err
			}
			set[k] = true
		}
	}
	for _, s := range a.Exclude {
		k, err := model.ParseArtifactKind(s)
		if err != nil {
			return nil, err
		}
		delete(set, k)
	}
	// Dependent kinds.
	if !set[model.ArtifactGit] {
		delete(set, model.ArtifactPullRefs)
		delete(set, model.ArtifactLFS)
	}
	if !set[model.ArtifactReleases] {
		delete(set, model.ArtifactReleaseAssets)
	}
	return set, nil
}

// Encrypted reports whether the destination uses client-side encryption.
func (d *Destination) Encrypted() bool { return d.Encryption.Mode != "none" }
