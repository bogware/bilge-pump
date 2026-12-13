package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func newTestStore(t *testing.T) Store {
	t.Helper()
	st, err := OpenSQLite(context.Background(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

// RunConformance exercises a Store implementation; shared with the
// Postgres integration test.
func RunConformance(t *testing.T, st Store) {
	ctx := context.Background()
	t.Run("settings", func(t *testing.T) {
		if _, ok, err := st.GetSetting(ctx, "missing"); err != nil || ok {
			t.Fatalf("missing setting: ok=%v err=%v", ok, err)
		}
		if err := st.SetSetting(ctx, "k", "v1"); err != nil {
			t.Fatal(err)
		}
		if err := st.SetSetting(ctx, "k", "v2"); err != nil {
			t.Fatal(err)
		}
		if v, ok, _ := st.GetSetting(ctx, "k"); !ok || v != "v2" {
			t.Fatalf("got %q %v", v, ok)
		}
	})
	t.Run("users-sessions-tokens", func(t *testing.T) {
		u := &User{ID: "u1", Username: "example-user", Role: "admin", PasswordHash: "x"}
		if err := st.CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
		if err := st.CreateUser(ctx, &User{ID: "u2", Username: "example-user", Role: "viewer"}); !errors.Is(err, ErrDuplicate) {
			t.Fatalf("want duplicate, got %v", err)
		}
		got, err := st.GetUserByName(ctx, "example-user")
		if err != nil || got.ID != "u1" || got.Workspace != "default" {
			t.Fatalf("get user: %+v %v", got, err)
		}
		got.FailedLogins = 3
		got.MustChangePassword = true
		if err := st.UpdateUser(ctx, got); err != nil {
			t.Fatal(err)
		}
		got, _ = st.GetUser(ctx, "u1")
		if got.FailedLogins != 3 || !got.MustChangePassword {
			t.Fatalf("update not persisted: %+v", got)
		}
		now := time.Now().UTC()
		se := &Session{IDHash: "h1", UserID: "u1", CSRF: "c", Created: now, Expires: now.Add(time.Hour), LastSeen: now}
		if err := st.CreateSession(ctx, se); err != nil {
			t.Fatal(err)
		}
		expired := &Session{IDHash: "h2", UserID: "u1", CSRF: "c", Created: now, Expires: now.Add(-time.Hour), LastSeen: now}
		if err := st.CreateSession(ctx, expired); err != nil {
			t.Fatal(err)
		}
		if n, err := st.DeleteExpiredSessions(ctx, now); err != nil || n != 1 {
			t.Fatalf("expired sessions deleted: %d %v", n, err)
		}
		if _, err := st.GetSession(ctx, "h1"); err != nil {
			t.Fatal(err)
		}
		tok := &APIToken{ID: "t1", UserID: "u1", Name: "ci", Prefix: "abcd", Hash: "hash1", Role: "operator"}
		if err := st.CreateToken(ctx, tok); err != nil {
			t.Fatal(err)
		}
		if got, err := st.GetTokenByHash(ctx, "hash1"); err != nil || got.Name != "ci" {
			t.Fatalf("token: %+v %v", got, err)
		}
		// Revoking all other sessions keeps the named one.
		for _, h := range []string{"h3", "h4"} {
			if err := st.CreateSession(ctx, &Session{IDHash: h, UserID: "u1", CSRF: "c", Created: now, Expires: now.Add(time.Hour), LastSeen: now}); err != nil {
				t.Fatal(err)
			}
		}
		if err := st.DeleteUserSessionsExcept(ctx, "u1", "h3"); err != nil {
			t.Fatal(err)
		}
		if _, err := st.GetSession(ctx, "h3"); err != nil {
			t.Fatalf("kept session: %v", err)
		}
		for _, h := range []string{"h1", "h4"} {
			if _, err := st.GetSession(ctx, h); !errors.Is(err, ErrNotFound) {
				t.Fatalf("session %s should be deleted, got %v", h, err)
			}
		}
		if err := st.CreateSession(ctx, se); err != nil {
			t.Fatal(err)
		}
		// Revoking a user's tokens.
		if err := st.CreateToken(ctx, &APIToken{ID: "t2", UserID: "u1", Name: "other", Prefix: "efgh", Hash: "hash2", Role: "viewer"}); err != nil {
			t.Fatal(err)
		}
		if err := st.DeleteUserTokens(ctx, "u1"); err != nil {
			t.Fatal(err)
		}
		if ts, err := st.ListTokens(ctx, "u1"); err != nil || len(ts) != 0 {
			t.Fatalf("tokens after revoke: %d %v", len(ts), err)
		}
		if err := st.CreateToken(ctx, tok); err != nil {
			t.Fatal(err)
		}
		// Deleting the user cascades to sessions and tokens.
		if err := st.DeleteUser(ctx, "u1"); err != nil {
			t.Fatal(err)
		}
		if _, err := st.GetSession(ctx, "h1"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("session should cascade, got %v", err)
		}
		if _, err := st.GetTokenByHash(ctx, "hash1"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("token should cascade, got %v", err)
		}
	})
	t.Run("config-versions", func(t *testing.T) {
		v1 := &ConfigVersion{YAML: "version: 1\n", Author: "a"}
		if err := st.SaveConfigVersion(ctx, v1, true); err != nil {
			t.Fatal(err)
		}
		v2 := &ConfigVersion{YAML: "version: 1\n# two\n", Author: "a"}
		if err := st.SaveConfigVersion(ctx, v2, true); err != nil {
			t.Fatal(err)
		}
		act, err := st.ActiveConfig(ctx)
		if err != nil || act.ID != v2.ID {
			t.Fatalf("active: %+v %v", act, err)
		}
		if err := st.ActivateConfig(ctx, v1.ID); err != nil {
			t.Fatal(err)
		}
		act, _ = st.ActiveConfig(ctx)
		if act.ID != v1.ID {
			t.Fatalf("rollback failed")
		}
		vs, _ := st.ListConfigVersions(ctx, 10)
		if len(vs) < 2 {
			t.Fatalf("versions: %d", len(vs))
		}
	})
	t.Run("jobs", func(t *testing.T) {
		base := time.Now().UTC().Add(-time.Minute)
		for i, id := range []string{"j1", "j2", "j3"} {
			j := &Job{ID: id, Type: JobBackup, Policy: "nightly", Created: base.Add(time.Duration(i) * time.Second)}
			if id == "j3" {
				j.Policy = "weekly"
			}
			if err := st.EnqueueJob(ctx, j); err != nil {
				t.Fatal(err)
			}
		}
		sched := time.Date(2026, 1, 1, 2, 0, 0, 0, time.UTC)
		if err := st.EnqueueJob(ctx, &Job{ID: "s1", Type: JobVerify, ScheduleKey: "verify:nightly", ScheduledFor: sched}); err != nil {
			t.Fatal(err)
		}
		if err := st.EnqueueJob(ctx, &Job{ID: "s2", Type: JobVerify, ScheduleKey: "verify:nightly", ScheduledFor: sched}); !errors.Is(err, ErrDuplicate) {
			t.Fatalf("duplicate scheduled job: %v", err)
		}
		now := time.Now().UTC()
		a, err := st.LeaseJob(ctx, "w1", time.Minute, now)
		if err != nil || a == nil || a.ID != "j1" || a.Attempts != 1 {
			t.Fatalf("lease 1: %+v %v", a, err)
		}
		// j2 has the same policy as running j1 and must be skipped.
		b, err := st.LeaseJob(ctx, "w2", time.Minute, now)
		if err != nil || b == nil || b.ID != "j3" {
			t.Fatalf("lease 2 should skip same-policy backup: %+v %v", b, err)
		}
		if cancel, err := st.RenewLease(ctx, "j1", "w1", now.Add(2*time.Minute)); err != nil || cancel {
			t.Fatalf("renew: %v %v", cancel, err)
		}
		if _, err := st.RenewLease(ctx, "j1", "other", now.Add(time.Minute)); !errors.Is(err, ErrConflict) {
			t.Fatalf("renew by non-owner: %v", err)
		}
		if _, err := st.RequestCancel(ctx, "j1", now); err != nil {
			t.Fatal(err)
		}
		if cancel, _ := st.RenewLease(ctx, "j1", "w1", now.Add(2*time.Minute)); !cancel {
			t.Fatal("cancel flag not visible")
		}
		if err := st.FinishJob(ctx, "j1", "w1", JobCancelled, "{}", "cancelled", now); err != nil {
			t.Fatal(err)
		}
		// Expire j3's lease: it is re-queued.
		rq, fl, err := st.RequeueExpired(ctx, now.Add(5*time.Minute), 3)
		if err != nil || rq != 1 || fl != 0 {
			t.Fatalf("requeue: %d %d %v", rq, fl, err)
		}
		j3, _ := st.GetJob(ctx, "j3")
		if j3.Status != JobQueued {
			t.Fatalf("j3 status %s", j3.Status)
		}
		// Queued job cancellation is immediate.
		got, err := st.RequestCancel(ctx, "s1", now)
		if err != nil || got.Status != JobCancelled {
			t.Fatalf("cancel queued: %+v %v", got, err)
		}
		list, err := st.ListJobs(ctx, JobFilter{Type: JobBackup, Limit: 2})
		if err != nil || len(list) != 2 {
			t.Fatalf("list: %d %v", len(list), err)
		}
		next, _ := st.ListJobs(ctx, JobFilter{Type: JobBackup, Limit: 2, Before: list[1].Created, BeforeID: list[1].ID})
		if len(next) != 1 {
			t.Fatalf("pagination: %d", len(next))
		}
		latest, err := st.LatestJobs(ctx, JobBackup)
		if err != nil || len(latest) != 2 {
			t.Fatalf("latest per policy: %d %v", len(latest), err)
		}
		evs := []JobEvent{{JobID: "j1", Seq: 1, Time: now, Level: "info", Type: "log", Message: "a"}, {JobID: "j1", Seq: 2, Time: now, Level: "info", Type: "log", Message: "b"}}
		if err := st.AppendJobEvents(ctx, evs); err != nil {
			t.Fatal(err)
		}
		got2, _ := st.ListJobEvents(ctx, "j1", 1, 10)
		if len(got2) != 1 || got2[0].Message != "b" {
			t.Fatalf("events after seq: %+v", got2)
		}
	})
	t.Run("max-attempts", func(t *testing.T) {
		now := time.Now().UTC()
		if err := st.EnqueueJob(ctx, &Job{ID: "m1", Type: JobDrill, Created: now.Add(-time.Hour)}); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 3; i++ {
			var j *Job
			for {
				var err error
				j, err = st.LeaseJob(ctx, "w", time.Second, now)
				if err != nil {
					t.Fatal(err)
				}
				if j == nil || j.ID == "m1" {
					break
				}
				_ = st.FinishJob(ctx, j.ID, "w", JobSuccess, "", "", now)
			}
			if j == nil {
				t.Fatalf("iteration %d: m1 not leasable", i)
			}
			_, _, _ = st.RequeueExpired(ctx, now.Add(time.Minute), 3)
		}
		m1, _ := st.GetJob(ctx, "m1")
		if m1.Status != JobFailed {
			t.Fatalf("after max attempts status=%s attempts=%d", m1.Status, m1.Attempts)
		}
	})
	t.Run("snapshots", func(t *testing.T) {
		now := time.Now().UTC()
		rows := []SnapshotRow{{ID: "a", UnitKey: "u/1", Time: now, Size: 10, Info: "{}"}, {ID: "b", UnitKey: "u/2", Time: now, Size: 5, Info: "{}"}}
		if err := st.ReplaceSnapshots(ctx, "dest", rows); err != nil {
			t.Fatal(err)
		}
		sum, err := st.SnapshotSummary(ctx)
		if err != nil || len(sum) != 1 || sum[0].Bytes != 15 || sum[0].Units != 2 {
			t.Fatalf("summary %+v %v", sum, err)
		}
		if err := st.DeleteSnapshot(ctx, "dest", "a"); err != nil {
			t.Fatal(err)
		}
		list, _ := st.ListSnapshots(ctx, "dest", "", 0)
		if len(list) != 1 {
			t.Fatalf("list %d", len(list))
		}
	})
	t.Run("audit", func(t *testing.T) {
		for i := 0; i < 5; i++ {
			if err := st.AppendAudit(ctx, &AuditEntry{Actor: "example-user", Action: "test", Target: "x", Details: `{"i":1}`}); err != nil {
				t.Fatal(err)
			}
		}
		n, broken, _, err := VerifyAudit(ctx, st)
		if err != nil || broken != 0 || n < 5 {
			t.Fatalf("verify: n=%d broken=%d err=%v", n, broken, err)
		}
	})
}

func TestSQLiteConformance(t *testing.T) { RunConformance(t, newTestStore(t)) }

func TestMigrationsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.db")
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		st, err := OpenSQLite(ctx, path)
		if err != nil {
			t.Fatalf("open %d: %v", i, err)
		}
		if err := st.SetSetting(ctx, "k", "v"); err != nil {
			t.Fatal(err)
		}
		st.Close()
	}
}

func TestAuditTamperDetection(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	for i := 0; i < 4; i++ {
		if err := st.AppendAudit(ctx, &AuditEntry{Actor: "a", Action: "act", Details: "{}"}); err != nil {
			t.Fatal(err)
		}
	}
	db := st.(*sqlStore).db
	if _, err := db.Exec(`UPDATE audit_log SET actor = 'mallory' WHERE seq = 2`); err != nil {
		t.Fatal(err)
	}
	_, broken, reason, err := VerifyAudit(ctx, st)
	if err != nil || broken != 2 {
		t.Fatalf("modification not detected: broken=%d reason=%s err=%v", broken, reason, err)
	}
	if _, err := db.Exec(`UPDATE audit_log SET actor = 'a' WHERE seq = 2`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM audit_log WHERE seq = 3`); err != nil {
		t.Fatal(err)
	}
	_, broken, _, _ = VerifyAudit(ctx, st)
	if broken != 4 {
		t.Fatalf("deletion not detected: broken=%d", broken)
	}
}
