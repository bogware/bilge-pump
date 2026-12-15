package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/engine"
	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/redact"
	"github.com/bogware/bilge-pump/internal/scheduler"
	"github.com/bogware/bilge-pump/internal/server/store"
)

func (s *Server) signalWake() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// worker leases and executes jobs until leasing stops.
func (s *Server) worker(n int) {
	defer s.workersWG.Done()
	for {
		if s.stopLeasing.Load() {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		job, err := s.store.LeaseJob(ctx, s.instanceID, leaseDuration, s.now())
		cancel()
		if err != nil {
			s.log.Error("leasing job", "worker", n, "error", err)
		}
		if job == nil {
			select {
			case <-s.wake:
			case <-time.After(2 * time.Second):
			case <-s.jobsCtx.Done():
				return
			}
			continue
		}
		s.execute(job)
		// Let peers waiting on the same signal look for more work.
		s.signalWake()
	}
}

// jobEvent emits a server-generated event into a job's log.
func (s *Server) jobEvent(jobID, typ, level, msg string, fields map[string]any) {
	s.events.Emit(engine.Event{Time: s.now(), Type: typ, Level: level, RunID: jobID, Message: msg, Fields: fields})
}

// execute runs one leased job to completion.
func (s *Server) execute(job *store.Job) {
	rt := s.acquire()
	defer rt.release()

	ctx, cancel := context.WithCancel(s.jobsCtx)
	defer cancel()
	s.runMu.Lock()
	s.running[job.ID] = cancel
	s.runMu.Unlock()
	defer func() {
		s.runMu.Lock()
		delete(s.running, job.ID)
		s.runMu.Unlock()
	}()

	last, _ := s.store.LastJobEventSeq(ctx, job.ID)
	s.events.register(job.ID, last)
	defer s.events.unregister(job.ID)

	s.jobEvent(job.ID, "job.start", "info", fmt.Sprintf("%s job started on %s (attempt %d)", job.Type, s.instanceID, job.Attempts), nil)
	s.audit(context.Background(), "system", "job.start", job.ID, map[string]any{"type": job.Type, "policy": job.Policy, "attempt": job.Attempts}, "")

	// Heartbeat: renew the lease and watch for cancellation requests.
	hbDone := make(chan struct{})
	go func() {
		t := time.NewTicker(leaseRenewEvery)
		defer t.Stop()
		for {
			select {
			case <-hbDone:
				return
			case <-t.C:
				rctx, rcancel := context.WithTimeout(context.Background(), 15*time.Second)
				cancelReq, err := s.store.RenewLease(rctx, job.ID, s.instanceID, s.now().Add(leaseDuration))
				rcancel()
				switch {
				case errors.Is(err, store.ErrConflict):
					s.log.Error("lost job lease; cancelling", "job", job.ID)
					cancel()
					return
				case err != nil:
					s.log.Warn("renewing job lease", "job", job.ID, "error", err)
				case cancelReq:
					s.jobEvent(job.ID, "job.cancel", "warn", "cancellation requested", nil)
					cancel()
				}
			}
		}
	}()

	var (
		result any
		status string
		runErr error
	)
	func() {
		defer func() {
			if r := recover(); r != nil {
				runErr = fmt.Errorf("job panicked: %v", r)
			}
		}()
		result, status, runErr = s.dispatch(ctx, rt, job)
	}()
	close(hbDone)

	errMsg := ""
	if runErr != nil {
		errMsg = redact.Error(runErr)
		if status == "" || status == store.JobSuccess {
			status = store.JobFailed
		}
	}
	if ctx.Err() != nil && (runErr != nil || status == store.JobFailed) {
		status = store.JobCancelled
		if errMsg == "" {
			errMsg = "cancelled"
		}
	}
	if status == "" {
		status = store.JobFailed
	}
	resJSON := ""
	if result != nil {
		if b, err := json.Marshal(result); err == nil {
			resJSON = string(b)
		}
	}
	level := "info"
	if status != store.JobSuccess {
		level = "warn"
	}
	msg := fmt.Sprintf("%s job finished: %s", job.Type, status)
	if errMsg != "" {
		msg += ": " + errMsg
	}
	s.jobEvent(job.ID, "job.done", level, msg, map[string]any{"status": status})
	// Monitoring can alert on these lines (the AWS module does).
	s.log.Info("job finished", "type", job.Type, "policy", job.Policy, "status", status, "job", job.ID)
	s.events.flush(10 * time.Second)

	fctx, fcancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer fcancel()
	if err := s.store.FinishJob(fctx, job.ID, s.instanceID, status, resJSON, errMsg, s.now()); err != nil {
		s.log.Error("recording job result", "job", job.ID, "error", err)
	}
	s.hub.notify(job.ID)
	s.audit(fctx, "system", "job.finish", job.ID, map[string]any{"type": job.Type, "policy": job.Policy, "status": status}, "")

	if rt.eng != nil && (job.Type == store.JobBackup || job.Type == store.JobPrune) {
		go s.refreshSnapshotsForJob(rt, job)
	}
}

func engineStatus(st engine.Status) string {
	switch st {
	case engine.StatusSuccess, engine.StatusSkipped:
		return store.JobSuccess
	case engine.StatusPartial:
		return store.JobPartial
	case engine.StatusCancelled:
		return store.JobCancelled
	default:
		return store.JobFailed
	}
}

// dispatch decodes the job request and calls the engine.
func (s *Server) dispatch(ctx context.Context, rt *runtime, job *store.Job) (any, string, error) {
	if rt.eng == nil {
		return nil, store.JobFailed, fmt.Errorf("engine unavailable: %w", rt.engErr)
	}
	eng := rt.eng
	switch job.Type {
	case store.JobBackup:
		var req engine.BackupRequest
		if err := json.Unmarshal([]byte(job.Request), &req); err != nil {
			return nil, store.JobFailed, fmt.Errorf("decoding request: %w", err)
		}
		req.RunID = job.ID
		if req.Trigger == "" {
			req.Trigger = job.Trigger
		}
		res, err := eng.Backup(ctx, req)
		if res == nil {
			return nil, store.JobFailed, err
		}
		if res.SkipReason != "" {
			// Not a success: monitoring must not count it as a backup.
			return res, store.JobCancelled, errors.New(res.SkipReason)
		}
		return res, engineStatus(res.Status), err
	case store.JobRestore:
		var req engine.RestoreRequest
		if err := json.Unmarshal([]byte(job.Request), &req); err != nil {
			return nil, store.JobFailed, fmt.Errorf("decoding request: %w", err)
		}
		req.RunID = job.ID
		res, err := eng.Restore(ctx, req)
		if res == nil {
			return nil, store.JobFailed, err
		}
		return res, engineStatus(res.Status), err
	case store.JobVerify:
		var req engine.VerifyRequest
		if err := json.Unmarshal([]byte(job.Request), &req); err != nil {
			return nil, store.JobFailed, fmt.Errorf("decoding request: %w", err)
		}
		req.RunID = job.ID
		res, err := eng.Verify(ctx, req)
		status := store.JobSuccess
		failed := 0
		for _, r := range res {
			if r.Status != engine.StatusSuccess {
				failed++
			}
		}
		if failed > 0 {
			status = store.JobPartial
			if failed == len(res) {
				status = store.JobFailed
			}
		}
		if err != nil && len(res) == 0 {
			status = store.JobFailed
		}
		return res, status, err
	case store.JobDrill:
		var req engine.DrillRequest
		if err := json.Unmarshal([]byte(job.Request), &req); err != nil {
			return nil, store.JobFailed, fmt.Errorf("decoding request: %w", err)
		}
		req.RunID = job.ID
		if req.Trigger == "" {
			req.Trigger = job.Trigger
		}
		res, err := eng.Drill(ctx, req)
		if res == nil {
			return nil, store.JobFailed, err
		}
		return res, engineStatus(res.Status), err
	case store.JobPrune:
		var req engine.PruneRequest
		if err := json.Unmarshal([]byte(job.Request), &req); err != nil {
			return nil, store.JobFailed, fmt.Errorf("decoding request: %w", err)
		}
		res, err := eng.Prune(ctx, req)
		status := store.JobSuccess
		for _, r := range res {
			if len(r.Errors) > 0 {
				status = store.JobPartial
			}
		}
		if err != nil {
			status = store.JobFailed
		}
		return res, status, err
	default:
		return nil, store.JobFailed, fmt.Errorf("unknown job type %q", job.Type)
	}
}

// enqueue validates and queues a job.
func (s *Server) enqueue(ctx context.Context, actor, ip, jobType, policy, trigger string, req any) (*store.Job, error) {
	b, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	now := s.now()
	j := &store.Job{ID: model.NewID(now), Type: jobType, Policy: policy, Request: string(b), Created: now, CreatedBy: actor, Trigger: trigger}
	if err := s.store.EnqueueJob(ctx, j); err != nil {
		return nil, fmt.Errorf("queueing job: %w", err)
	}
	s.audit(ctx, actor, "job.enqueue", j.ID, map[string]any{"type": jobType, "policy": policy, "trigger": trigger}, ip)
	s.signalWake()
	return j, nil
}

// cancelJob requests cancellation; jobs running on this instance stop
// immediately, others at their next heartbeat.
func (s *Server) cancelJob(ctx context.Context, id string) (*store.Job, error) {
	j, err := s.store.RequestCancel(ctx, id, s.now())
	if err != nil {
		return nil, err
	}
	s.runMu.Lock()
	if c, ok := s.running[id]; ok {
		c()
	}
	s.runMu.Unlock()
	s.hub.notify(id)
	return j, nil
}

// ---------------------------------------------------------------------------
// Scheduling
// ---------------------------------------------------------------------------

// registerSchedules (re)creates scheduler entries for cfg's policies.
func (s *Server) registerSchedules(cfg *config.Config) {
	s.sched.RemoveAll()
	if !config.BoolOr(s.bootstrap.Server.Scheduler, true) {
		return
	}
	for _, p := range cfg.Policies {
		if p.Schedule.Cron != "" && config.BoolOr(p.Schedule.Enabled, true) {
			s.addSchedule("backup:"+p.Name, p.Schedule.Cron, p.Schedule.Timezone, p.Schedule.Jitter.D(), store.JobBackup, p.Name,
				engine.BackupRequest{Policy: p.Name, Trigger: engine.TriggerSchedule})
		}
		if p.Verify.Schedule != "" {
			s.addSchedule("verify:"+p.Name, p.Verify.Schedule, p.Schedule.Timezone, 0, store.JobVerify, p.Name,
				engine.VerifyRequest{Policy: p.Name, Destinations: p.Destinations})
		}
		if p.Drill.Enabled && p.Drill.Schedule != "" {
			s.addSchedule("drill:"+p.Name, p.Drill.Schedule, p.Schedule.Timezone, 0, store.JobDrill, p.Name,
				engine.DrillRequest{Policy: p.Name, Trigger: engine.TriggerSchedule})
		}
	}
}

func (s *Server) addSchedule(key, spec, tz string, jitter time.Duration, jobType, policy string, req any) {
	err := s.sched.Add(key, spec, tz, jitter, func(ctx context.Context) {
		s.enqueueScheduled(ctx, key, jobType, policy, req)
	})
	if err != nil {
		s.log.Error("invalid schedule; policy will not run automatically", "schedule", key, "error", err)
	}
}

// scheduledFor returns the minute the entry fired at, identical across
// replicas, so the unique (schedule_key, scheduled_for) index prevents
// duplicate jobs.
func (s *Server) scheduledFor(key string) time.Time {
	for _, e := range s.sched.Entries() {
		if e.Name == key && !e.Prev.IsZero() {
			return e.Prev.UTC().Truncate(time.Minute)
		}
	}
	return s.now().Truncate(time.Minute)
}

func (s *Server) enqueueScheduled(ctx context.Context, key, jobType, policy string, req any) {
	b, err := json.Marshal(req)
	if err != nil {
		return
	}
	now := s.now()
	j := &store.Job{ID: model.NewID(now), Type: jobType, Policy: policy, Request: string(b), Created: now, CreatedBy: "scheduler", Trigger: engine.TriggerSchedule, ScheduleKey: key, ScheduledFor: s.scheduledFor(key)}
	if err := s.store.EnqueueJob(ctx, j); err != nil {
		if errors.Is(err, store.ErrDuplicate) {
			s.log.Debug("scheduled job already queued by another instance", "schedule", key)
			return
		}
		s.log.Error("queueing scheduled job", "schedule", key, "error", err)
		return
	}
	s.audit(ctx, "scheduler", "job.enqueue", j.ID, map[string]any{"type": jobType, "policy": policy, "trigger": "schedule"}, "")
	s.signalWake()
}

// enqueueMissedRuns queues one backup for policies with missedRuns:
// run-once whose last run is older than their previous scheduled time.
func (s *Server) enqueueMissedRuns(ctx context.Context) {
	cfg := s.current().cfg
	for _, p := range cfg.Policies {
		if p.Schedule.Cron == "" || p.Schedule.MissedRuns != "run-once" || !config.BoolOr(p.Schedule.Enabled, true) {
			continue
		}
		jobs, err := s.store.ListJobs(ctx, store.JobFilter{Type: store.JobBackup, Policy: p.Name, Limit: 1})
		if err != nil || len(jobs) == 0 {
			continue
		}
		next, err := scheduler.NextRun(p.Schedule.Cron, p.Schedule.Timezone, jobs[0].Created)
		if err != nil || !next.Before(s.now().Add(-time.Minute)) {
			continue
		}
		s.log.Info("policy missed a scheduled run while the server was down; queueing one now", "policy", p.Name)
		key := "backup:" + p.Name
		j := &store.Job{ID: model.NewID(s.now()), Type: store.JobBackup, Policy: p.Name, Created: s.now(), CreatedBy: "scheduler", Trigger: engine.TriggerSchedule,
			ScheduleKey: key, ScheduledFor: next.UTC().Truncate(time.Minute)}
		b, _ := json.Marshal(engine.BackupRequest{Policy: p.Name, Trigger: engine.TriggerSchedule})
		j.Request = string(b)
		if err := s.store.EnqueueJob(ctx, j); err == nil {
			s.signalWake()
		}
	}
}

// ---------------------------------------------------------------------------
// Snapshot cache
// ---------------------------------------------------------------------------

func (s *Server) refreshSnapshotsForJob(rt *runtime, job *store.Job) {
	var dests []string
	if p, ok := rt.cfg.Policy(job.Policy); ok {
		dests = p.Destinations
	}
	var req struct {
		Destinations []string `json:"destinations"`
	}
	if json.Unmarshal([]byte(job.Request), &req) == nil && len(req.Destinations) > 0 {
		dests = req.Destinations
	}
	ctx, cancel := context.WithTimeout(s.jobsCtx, 10*time.Minute)
	defer cancel()
	for _, d := range dests {
		if err := s.refreshSnapshots(ctx, rt, d); err != nil {
			s.log.Warn("refreshing snapshot cache", "destination", d, "error", redact.Error(err))
		}
	}
}

// refreshSnapshots reloads the snapshot cache for a destination.
func (s *Server) refreshSnapshots(ctx context.Context, rt *runtime, dest string) error {
	if rt.eng == nil {
		return fmt.Errorf("engine unavailable: %w", rt.engErr)
	}
	infos, err := rt.eng.Snapshots(ctx, dest, model.SnapshotFilter{})
	if err != nil {
		return err
	}
	rows := make([]store.SnapshotRow, 0, len(infos))
	for _, in := range infos {
		b, _ := json.Marshal(in)
		rows = append(rows, store.SnapshotRow{Destination: dest, ID: in.ID, UnitKey: in.UnitKey, Time: in.Time, Size: in.Size, Info: string(b)})
	}
	return s.store.ReplaceSnapshots(ctx, dest, rows)
}
