package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/format"
	"github.com/bogware/bilge-pump/internal/guard"
	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/notify"
	"github.com/bogware/bilge-pump/internal/redact"
)

func (e *Engine) verify(ctx context.Context, req VerifyRequest) ([]VerifyResult, error) {
	runID := req.RunID
	if runID == "" {
		runID = model.NewID(nowUTC())
	}
	var pol *config.Policy
	if req.Policy != "" || len(e.cfg.Policies) == 1 {
		p, err := e.resolvePolicy(req.Policy)
		if err != nil {
			return nil, err
		}
		pol = p
	}
	dests := req.Destinations
	if len(dests) == 0 {
		if pol != nil {
			dests = pol.Destinations
		} else {
			for _, d := range e.cfg.Destinations {
				dests = append(dests, d.Name)
			}
		}
	}
	pct := req.ReadDataPercent
	if pct == 0 && pol != nil {
		pct = pol.Verify.ReadDataPercent
	}
	e.emit(Event{Type: EvVerifyStart, RunID: runID, Message: verifyingMessage(len(dests))})
	var out []VerifyResult
	var failures []string
	for _, name := range dests {
		vr := VerifyResult{Destination: name, Status: StatusSuccess}
		d, err := e.destination(ctx, name)
		if err != nil {
			vr.Status, vr.Error = StatusFailed, redact.Error(err)
			out = append(out, vr)
			failures = append(failures, name+": "+vr.Error)
			continue
		}
		rep, err := d.format.Verify(ctx, format.VerifyOptions{ReadDataPercent: pct, Filter: req.Filter})
		if err != nil {
			vr.Status, vr.Error = StatusFailed, redact.Error(err)
		}
		vr.Report = rep
		if rep != nil && !rep.OK() {
			vr.Status = StatusFailed
			for _, e := range rep.Errors {
				failures = append(failures, name+": "+e)
			}
		}
		if req.Deep && d.cfg.Format != "git-remote" {
			list, err := d.format.List(ctx, req.Filter)
			if err != nil {
				vr.Status, vr.Error = StatusFailed, redact.Error(err)
			} else {
				for _, s := range latestPerUnit(list) {
					c := e.deepCheck(ctx, runID, d, s)
					vr.Deep = append(vr.Deep, c)
					if !c.OK() {
						vr.Status = StatusFailed
						failures = append(failures, fmt.Sprintf("%s: %s: %s", name, s.UnitKey, c.Error))
					}
				}
			}
		}
		errCount := 0
		if rep != nil {
			errCount = len(rep.Errors)
		}
		e.emit(Event{Type: EvVerifyDone, RunID: runID, Destination: name, Level: levelFor(vr.Status),
			Message: fmt.Sprintf("verification of %s: %s", name, vr.Status), Fields: map[string]any{"status": string(vr.Status), "errors": errCount}})
		out = append(out, vr)
	}
	if len(failures) > 0 && pol != nil {
		e.dispatch(context.WithoutCancel(ctx), pol.Notifications, notify.Event{
			Type: notify.EventVerifyFailure, Severity: "error", Time: nowUTC(), Policy: pol.Name, RunID: runID,
			Title: "bilge-pump: backup verification failed", Summary: fmt.Sprintf("%d problem(s) found while verifying backups.", len(failures)), Failures: failures,
		})
	}
	return out, nil
}

// deepCheck materializes a snapshot and validates it.
func (e *Engine) deepCheck(ctx context.Context, runID string, d *destination, s model.SnapshotInfo) (c SnapshotCheck) {
	start := time.Now()
	c = SnapshotCheck{Destination: d.cfg.Name, SnapshotID: s.ID, UnitKey: s.UnitKey, AgeHours: time.Since(s.Time).Hours()}
	defer func() { c.DurationSec = time.Since(start).Seconds() }()
	work, err := e.tempDir("verify-")
	if err != nil {
		c.Error = err.Error()
		return c
	}
	defer os.RemoveAll(work)
	ws := filepath.Join(work, "ws")
	if err := d.format.Materialize(ctx, s.ID, ws, nil); err != nil {
		c.Error = "materialize: " + redact.Error(err)
		return c
	}
	c.Materialized = true
	m, err := model.ReadManifest(ws)
	if err != nil {
		c.Error = "manifest: " + err.Error()
		return c
	}
	repoDir := filepath.Join(ws, model.WorkspaceRepoDir)
	if len(m.Refs) > 0 {
		fr, err := e.git.Fsck(ctx, repoDir)
		switch {
		case err != nil:
			c.Error = "fsck: " + redact.Error(err)
			return c
		case !fr.OK:
			c.Error = "fsck: " + strings.Join(fr.Problems, "; ")
			return c
		}
		c.FsckOK = true
		refs, err := e.git.ListRefs(ctx, repoDir)
		if err != nil {
			c.Error = "list refs: " + err.Error()
			return c
		}
		got := refMap(refs)
		c.RefsMatch = len(got) == len(m.Refs)
		for k, v := range m.Refs {
			if got[k] != v {
				c.RefsMatch = false
				break
			}
		}
		if !c.RefsMatch {
			c.Error = "restored refs do not match the manifest"
			return c
		}
	} else {
		c.FsckOK, c.RefsMatch = true, true
	}
	c.MetadataOK = true
	for _, a := range m.Artifacts {
		if a.SHA256 == "" {
			continue
		}
		sum, err := fileSHA256(filepath.Join(ws, filepath.FromSlash(a.Path)))
		if err != nil || sum != a.SHA256 {
			c.MetadataOK = false
			c.Error = fmt.Sprintf("metadata %s checksum mismatch", a.Path)
			return c
		}
	}
	e.emit(Event{Type: EvDrillCheck, RunID: runID, UnitKey: s.UnitKey, Destination: d.cfg.Name, Message: fmt.Sprintf("snapshot %s of %s verified", s.ID, s.UnitKey)})
	return c
}

func fileSHA256(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (e *Engine) drill(ctx context.Context, req DrillRequest) (*DrillResult, error) {
	pol, err := e.resolvePolicy(req.Policy)
	if err != nil {
		return nil, err
	}
	start := nowUTC()
	runID := req.RunID
	if runID == "" {
		runID = model.NewID(start)
	}
	res := &DrillResult{RunID: runID, Policy: pol.Name, StartedAt: start, Status: StatusRunning}
	// Drills restore into new repositories and delete them afterwards; the
	// write guard limits both to what the drill itself created.
	dg := guard.New(guard.Write, e.ledger, runID)
	if err := dg.Protect(false, e.configuredScopes()...); err != nil {
		return nil, err
	}
	ctx = guard.WithGuard(ctx, dg)
	e.emit(Event{Type: EvDrillStart, RunID: runID, Policy: pol.Name, Message: "restore drill started for policy " + pol.Name})
	sample := req.SampleSize
	if sample == 0 {
		sample = pol.Drill.SampleSize
	}
	for _, name := range pol.Destinations {
		d, err := e.destination(ctx, name)
		if err != nil {
			res.Errors = append(res.Errors, redact.Error(err))
			continue
		}
		if d.cfg.Format == "git-remote" {
			continue
		}
		list, err := d.format.List(ctx, model.SnapshotFilter{Tags: map[string]string{model.TagPolicy: pol.Name}})
		if err != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("%s: %s", name, redact.Error(err)))
			continue
		}
		latest := latestPerUnit(list)
		if len(latest) == 0 {
			res.Errors = append(res.Errors, fmt.Sprintf("%s: no snapshots to drill", name))
			continue
		}
		n := sample
		if pol.Drill.SamplePercent > 0 {
			n = int(float64(len(latest))*pol.Drill.SamplePercent/100 + 0.999)
		}
		if n <= 0 || n > len(latest) {
			n = len(latest)
		}
		rand.Shuffle(len(latest), func(i, j int) { latest[i], latest[j] = latest[j], latest[i] })
		for _, s := range latest[:n] {
			c := e.deepCheck(ctx, runID, d, s)
			if c.OK() && pol.Drill.MaxAge > 0 && c.AgeHours > pol.Drill.MaxAge.D().Hours() {
				c.Error = fmt.Sprintf("latest snapshot is %.0fh old (max %s)", c.AgeHours, pol.Drill.MaxAge)
			}
			if c.OK() && pol.Drill.Target == "provider" {
				ok := e.providerDrill(ctx, runID, pol, name, s, &c)
				c.ProviderRestored = &ok
			}
			res.Checks = append(res.Checks, c)
		}
	}
	res.FinishedAt = nowUTC()
	failed := 0
	for _, c := range res.Checks {
		if !c.OK() {
			failed++
		}
	}
	switch {
	case len(res.Checks) == 0 || (failed == len(res.Checks)):
		res.Status = StatusFailed
	case failed > 0 || len(res.Errors) > 0:
		res.Status = StatusPartial
	default:
		res.Status = StatusSuccess
	}
	res.ReportFiles, err = e.writeDrillReports(pol, res)
	if err != nil {
		res.Errors = append(res.Errors, "writing reports: "+err.Error())
	}
	e.emit(Event{Type: EvDrillDone, RunID: runID, Policy: pol.Name, Level: levelFor(res.Status),
		Message: fmt.Sprintf("restore drill %s: %d checks, %d failed", res.Status, len(res.Checks), failed),
		Fields:  map[string]any{"status": string(res.Status), "checks": len(res.Checks), "failed": failed}})
	ev := notify.Event{Time: res.FinishedAt, Policy: pol.Name, RunID: runID,
		Facts: []notify.Fact{{Name: "Checks", Value: fmt.Sprint(len(res.Checks))}, {Name: "Failed", Value: fmt.Sprint(failed)}}}
	if res.Status == StatusSuccess {
		ev.Type, ev.Severity, ev.Title = notify.EventDrillSuccess, "info", "bilge-pump: restore drill passed for "+pol.Name
	} else {
		ev.Type, ev.Severity, ev.Title = notify.EventDrillFailure, "error", "bilge-pump: restore drill failed for "+pol.Name
		for _, c := range res.Checks {
			if !c.OK() {
				ev.Failures = append(ev.Failures, c.UnitKey+": "+c.Error)
			}
		}
		ev.Failures = append(ev.Failures, res.Errors...)
	}
	ev.Summary = fmt.Sprintf("%d of %d sampled snapshots restored and verified.", len(res.Checks)-failed, len(res.Checks))
	e.dispatch(context.WithoutCancel(ctx), pol.Notifications, ev)
	return res, nil
}

type repoDeleter interface {
	DeleteRepo(ctx context.Context, u model.Unit) error
}

// providerDrill restores a snapshot into a sandbox org and optionally
// deletes it afterwards.
func (e *Engine) providerDrill(ctx context.Context, runID string, pol *config.Policy, dest string, s model.SnapshotInfo, c *SnapshotCheck) bool {
	if s.Unit.Type != model.UnitRepo {
		return true
	}
	name := fmt.Sprintf("%s-bilge-pump-drill-%s", model.SanitizeKeySegment(s.Unit.Name), strings.ToLower(runID[len(runID)-8:]))
	rr, err := e.restore(ctx, RestoreRequest{Destination: dest, SnapshotID: s.ID, Target: RestoreTarget{
		Type: TargetProvider, Source: pol.Drill.TargetSource, Owner: pol.Drill.TargetOwner, Name: name, Visibility: "private", Create: true,
	}, Kinds: []model.ArtifactKind{model.ArtifactGit, model.ArtifactLFS}})
	if err != nil || rr.Status == StatusFailed {
		msg := ""
		if rr != nil {
			msg = rr.Error
		}
		if err != nil {
			msg = redact.Error(err)
		}
		c.Error = "provider drill restore failed: " + msg
		return false
	}
	if config.BoolOr(pol.Drill.Cleanup, true) {
		p, err := e.provider(ctx, pol.Drill.TargetSource)
		if err == nil {
			if del, ok := p.(repoDeleter); ok {
				if err := del.DeleteRepo(ctx, model.Unit{Type: model.UnitRepo, Owner: pol.Drill.TargetOwner, Name: name, Provider: p.Kind()}); err != nil {
					e.log.Warn("could not delete drill repository", "repo", name, "error", redact.Error(err))
				}
			}
		}
	}
	return true
}

// junit types for drill reports.
type junitSuites struct {
	XMLName xml.Name     `xml:"testsuites"`
	Suites  []junitSuite `xml:"testsuite"`
}

type junitSuite struct {
	Name     string      `xml:"name,attr"`
	Tests    int         `xml:"tests,attr"`
	Failures int         `xml:"failures,attr"`
	Time     float64     `xml:"time,attr"`
	Cases    []junitCase `xml:"testcase"`
}

type junitCase struct {
	Name      string        `xml:"name,attr"`
	Classname string        `xml:"classname,attr"`
	Time      float64       `xml:"time,attr"`
	Failure   *junitFailure `xml:"failure,omitempty"`
}

type junitFailure struct {
	Message string `xml:"message,attr"`
	Text    string `xml:",chardata"`
}

func (e *Engine) writeDrillReports(pol *config.Policy, res *DrillResult) ([]string, error) {
	dir := pol.Drill.ReportDir
	if dir == "" {
		dir = filepath.Join(e.cfg.Workspace.CacheDir, "reports", "drills")
	}
	dir = filepath.Join(dir, res.RunID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	var files []string
	write := func(name string, data []byte) error {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, data, 0o600); err != nil {
			return err
		}
		files = append(files, p)
		return nil
	}
	js, _ := json.MarshalIndent(res, "", "  ")
	if err := write("drill.json", js); err != nil {
		return files, err
	}
	suite := junitSuite{Name: "bilge-pump drill " + pol.Name, Tests: len(res.Checks), Time: res.FinishedAt.Sub(res.StartedAt).Seconds()}
	for _, c := range res.Checks {
		jc := junitCase{Name: c.UnitKey, Classname: c.Destination, Time: c.DurationSec}
		if !c.OK() {
			suite.Failures++
			jc.Failure = &junitFailure{Message: c.Error, Text: fmt.Sprintf("snapshot %s on %s", c.SnapshotID, c.Destination)}
		}
		suite.Cases = append(suite.Cases, jc)
	}
	xb, err := xml.MarshalIndent(junitSuites{Suites: []junitSuite{suite}}, "", "  ")
	if err != nil {
		return files, err
	}
	if err := write("drill.junit.xml", append([]byte(xml.Header), xb...)); err != nil {
		return files, err
	}
	var md strings.Builder
	fmt.Fprintf(&md, "# Restore drill — %s\n\n", pol.Name)
	fmt.Fprintf(&md, "- Run: `%s`\n- Status: **%s**\n- Started: %s\n- Duration: %s\n\n", res.RunID, res.Status, res.StartedAt.Format(time.RFC3339), res.FinishedAt.Sub(res.StartedAt).Round(time.Second))
	md.WriteString("| Unit | Destination | Snapshot | Age (h) | Fsck | Refs | Metadata | Result |\n|---|---|---|---|---|---|---|---|\n")
	for _, c := range res.Checks {
		result := "pass"
		if !c.OK() {
			result = "FAIL: " + strings.ReplaceAll(c.Error, "|", "\\|")
		}
		fmt.Fprintf(&md, "| %s | %s | %s | %.1f | %v | %v | %v | %s |\n", c.UnitKey, c.Destination, c.SnapshotID, c.AgeHours, c.FsckOK, c.RefsMatch, c.MetadataOK, result)
	}
	if len(res.Errors) > 0 {
		md.WriteString("\n## Errors\n\n")
		for _, er := range res.Errors {
			fmt.Fprintf(&md, "- %s\n", er)
		}
	}
	if err := write("drill.md", []byte(md.String())); err != nil {
		return files, err
	}
	return files, nil
}

func verifyingMessage(n int) string {
	if n == 1 {
		return "verifying 1 destination"
	}
	return fmt.Sprintf("verifying %d destinations", n)
}
