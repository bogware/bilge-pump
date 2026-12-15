package cli

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/bogware/bilge-pump/internal/engine"
)

const shutdownTimeout = 10 * time.Second

// maxUnitRows is the number of unit rows printed before switching to a
// failures-only table.
const maxUnitRows = 50

func parseTags(kvs []string) (map[string]string, error) {
	if len(kvs) == 0 {
		return nil, nil
	}
	out := map[string]string{}
	for _, kv := range kvs {
		k, v, ok := strings.Cut(kv, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" {
			return nil, usagef("invalid tag %q: expected key=value", kv)
		}
		out[k] = strings.TrimSpace(v)
	}
	return out, nil
}

func (a *app) backupCmd() *cobra.Command {
	var req engine.BackupRequest
	var tags []string
	cmd := &cobra.Command{
		Use:   "backup",
		Short: "Run a backup of a policy now",
		Long: `Back up every unit (repository, org metadata, gist) in scope of a policy to its
destinations, then apply retention. Repositories that have not changed since
their newest snapshot keep it (see --full). Exit code 3 means some units failed.`,
		Example: `  bilge-pump backup
  bilge-pump backup --policy nightly --unit 'example-org/*' --dry-run
  bilge-pump backup --destination s3-primary --tag reason=pre-migration`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			pol, err := a.policyName(req.Policy)
			if err != nil {
				return err
			}
			req.Policy = pol
			if req.Tags, err = parseTags(tags); err != nil {
				return err
			}
			if req.Trigger == "" {
				req.Trigger = engine.TriggerManual
			}
			eng, err := a.engine(ctx)
			if err != nil {
				return err
			}
			res, err := eng.Backup(ctx, req)
			a.flushMetrics(ctx)
			if err != nil {
				return err
			}
			if err := a.renderRun(res); err != nil {
				return err
			}
			return runExit(res.Status)
		},
	}
	f := cmd.Flags()
	f.StringVar(&req.Policy, "policy", "", "policy to run (default: the only policy)")
	f.StringSliceVar(&req.Sources, "source", nil, "restrict to these sources (repeatable)")
	f.StringSliceVar(&req.Destinations, "destination", nil, "restrict to these destinations (repeatable)")
	f.StringSliceVar(&req.Units, "unit", nil, "restrict to unit keys or owner/name globs (repeatable)")
	f.BoolVar(&req.DryRun, "dry-run", false, "discover and plan without fetching or writing")
	f.BoolVar(&req.Full, "full", false, "back up every repository, even if it has not changed")
	f.StringVar(&req.Shard, "shard", "", "back up one part of the policy, such as 2/4 (run every part to cover all of it)")
	f.StringArrayVar(&tags, "tag", nil, "add a snapshot tag key=value (repeatable; implies --full)")
	return cmd
}

// runExit maps a run status to an exit code.
func runExit(s engine.Status) error {
	switch s {
	case engine.StatusSuccess:
		return nil
	case engine.StatusSkipped:
		return silentExit(ExitSkipped)
	case engine.StatusPartial:
		return silentExit(ExitPartial)
	default:
		return silentExit(ExitFailure)
	}
}

func (a *app) renderRun(res *engine.RunResult) error {
	if a.p.json {
		return a.p.JSON(res)
	}
	p := a.p
	dur := res.FinishedAt.Sub(res.StartedAt)
	title := "Backup"
	if res.DryRun {
		title = "Backup plan (dry run)"
	}
	p.Heading(fmt.Sprintf("%s %s: %s", title, res.RunID, p.status(string(res.Status))))
	if res.SkipReason != "" {
		p.KV([][2]string{{"policy", res.Policy}, {"reason", res.SkipReason}})
		return nil
	}
	s := res.Stats
	p.KV([][2]string{
		{"policy", res.Policy},
		{"duration", humanDuration(dur)},
		{"units", fmt.Sprintf("%d total, %d succeeded, %d unchanged, %d failed, %d skipped", s.UnitsTotal, s.UnitsSucceeded, s.UnitsUnchanged, s.UnitsFailed, s.UnitsSkipped)},
		{"snapshots", strconv.Itoa(s.Snapshots)},
		{"uploaded", humanBytes(s.BytesUploaded)},
		{"warnings", strconv.Itoa(s.Warnings)},
	})
	units := res.Units
	failuresOnly := len(units) > maxUnitRows
	if len(units) > 0 {
		p.Println()
		t := newTable("UNIT", "STATUS", "SNAPSHOTS", "SIZE", "TIME", "DETAIL")
		t.styleCol(1, p.status)
		for _, u := range units {
			if failuresOnly && u.Status != engine.StatusFailed {
				continue
			}
			detail := u.Error
			if detail == "" {
				detail = u.SkipReason
			}
			if detail == "" && len(u.Warnings) > 0 {
				detail = fmt.Sprintf("%s: %s", plural(len(u.Warnings), "warning", "warnings"), u.Warnings[0])
			}
			t.add(displayKey(u.UnitKey), string(u.Status), strconv.Itoa(len(u.Snapshots)), humanBytes(u.Bytes), humanSeconds(u.DurationSec), truncate(detail, 80))
		}
		if failuresOnly {
			p.Printf("%d units; showing failures only (use --output json for the full list)\n", len(units))
		}
		if len(t.rows) > 0 {
			p.Table(t)
		}
	}
	if n := len(res.NewUnits); n > 0 {
		p.Printf("%s backed up for the first time\n", plural(n, "repository or unit was", "repositories and units were"))
	}
	for _, al := range res.SourceAlerts() {
		p.Printf("%s %s\n", p.style(styleWarn, "source alert:"), al)
	}
	for _, pr := range res.Pruned {
		p.Printf("retention %s: kept %d, deleted %d, locked %d\n", pr.Destination, len(pr.Kept), len(pr.Deleted), len(pr.Locked))
		for _, e := range pr.Errors {
			p.Printf("  %s %s\n", p.style(styleFail, "error:"), e)
		}
	}
	for _, e := range res.Errors {
		p.Printf("%s %s\n", p.style(styleFail, "error:"), e)
	}
	return nil
}

func (a *app) discoverCmd() *cobra.Command {
	var policy string
	var sources []string
	cmd := &cobra.Command{
		Use:   "discover",
		Short: "List the units in scope of a policy or sources",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if len(sources) == 0 {
				pol, err := a.policyName(policy)
				if err != nil {
					return err
				}
				policy = pol
			}
			eng, err := a.engine(ctx)
			if err != nil {
				return err
			}
			units, err := eng.Discover(ctx, policy, sources)
			if err != nil {
				return err
			}
			if a.p.json {
				return a.p.JSON(units)
			}
			t := newTable("UNIT", "TYPE", "SOURCE", "VISIBILITY", "FLAGS", "SIZE")
			for _, u := range units {
				vis, flags, size := "", []string{}, ""
				if r := u.Repo; r != nil {
					vis = r.Visibility
					if r.Archived {
						flags = append(flags, "archived")
					}
					if r.Fork {
						flags = append(flags, "fork")
					}
					if r.Empty {
						flags = append(flags, "empty")
					}
					if r.HasLFS {
						flags = append(flags, "lfs")
					}
					if r.SizeKB > 0 {
						size = humanBytes(r.SizeKB * 1024)
					}
				}
				t.add(u.DisplayName(), string(u.Type), u.Source, vis, strings.Join(flags, ","), size)
			}
			a.p.Table(t)
			a.p.Printf("%s\n", plural(len(units), "unit", "units"))
			return nil
		},
	}
	cmd.Flags().StringVar(&policy, "policy", "", "policy whose sources and scope to use")
	cmd.Flags().StringSliceVar(&sources, "source", nil, "discover these sources instead of a policy (repeatable)")
	return cmd
}

func (a *app) pruneCmd() *cobra.Command {
	var req engine.PruneRequest
	cmd := &cobra.Command{
		Use:   "prune",
		Short: "Apply a policy's retention rules and delete expired snapshots",
		Long: `Apply retention (keep-last, hourly/daily/weekly/monthly/yearly, keep-within,
keep-tags, min-keep). Snapshots under retention lock or legal hold are never
deleted. Use --dry-run to see the decisions and their reasons first.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			pol, err := a.policyName(req.Policy)
			if err != nil {
				return err
			}
			req.Policy = pol
			if !req.DryRun {
				if err := a.confirm(fmt.Sprintf("Delete snapshots outside the retention rules of policy %q", pol)); err != nil {
					return err
				}
			}
			eng, err := a.engine(ctx)
			if err != nil {
				return err
			}
			results, err := eng.Prune(ctx, req)
			if err != nil {
				return err
			}
			if a.p.json {
				return a.p.JSON(results)
			}
			failed := false
			for _, r := range results {
				verb := "deleted"
				if r.DryRun || req.DryRun {
					verb = "would delete"
				}
				a.p.Heading(fmt.Sprintf("%s: kept %d, %s %d, locked %d", r.Destination, len(r.Kept), verb, len(r.Deleted), len(r.Locked)))
				t := newTable("DECISION", "SNAPSHOT", "UNIT", "TIME", "REASONS")
				t.styleCol(0, a.p.status)
				for _, e := range r.Deleted {
					t.add("delete", e.SnapshotID, displayKey(e.UnitKey), formatTime(e.Time), strings.Join(e.Reasons, "; "))
				}
				for _, e := range r.Locked {
					t.add("locked", e.SnapshotID, displayKey(e.UnitKey), formatTime(e.Time), strings.Join(e.Reasons, "; "))
				}
				if len(t.rows) > 0 {
					a.p.Table(t)
				}
				for _, e := range r.Errors {
					failed = true
					a.p.Printf("  %s %s\n", a.p.style(styleFail, "error:"), e)
				}
			}
			if failed {
				return silentExit(ExitFailure)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&req.Policy, "policy", "", "policy whose retention to apply")
	cmd.Flags().StringSliceVar(&req.Destinations, "destination", nil, "restrict to destinations (repeatable)")
	cmd.Flags().BoolVar(&req.DryRun, "dry-run", false, "show decisions without deleting")
	return cmd
}

func (a *app) verifyCmd() *cobra.Command {
	var req engine.VerifyRequest
	cmd := &cobra.Command{
		Use:   "verify",
		Short: "Check the integrity of stored backups",
		Long: `Verify storage-level integrity of destinations. With --deep, the latest
snapshot of every unit is materialized and checked with git fsck, ref and
metadata comparisons.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if req.ReadDataPercent < 0 || req.ReadDataPercent > 100 {
				return usagef("--read-data must be between 0 and 100")
			}
			if req.Policy == "" {
				if cfg, err := a.loadConfig(); err == nil && len(cfg.Policies) == 1 {
					req.Policy = cfg.Policies[0].Name
				}
			}
			eng, err := a.engine(ctx)
			if err != nil {
				return err
			}
			results, err := eng.Verify(ctx, req)
			if err != nil {
				return err
			}
			if a.p.json {
				return a.p.JSON(results)
			}
			ok := true
			t := newTable("DESTINATION", "STATUS", "SNAPSHOTS", "OBJECTS", "READ", "ERRORS")
			t.styleCol(1, a.p.status)
			for _, r := range results {
				snaps, objs, read, errs := "-", "-", "-", 0
				if r.Report != nil {
					snaps, objs, read = strconv.Itoa(r.Report.Snapshots), strconv.Itoa(r.Report.Objects), humanBytes(r.Report.BytesRead)
					errs = len(r.Report.Errors)
				}
				if r.Error != "" {
					errs++
				}
				if r.Status != engine.StatusSuccess {
					ok = false
				}
				t.add(r.Destination, string(r.Status), snaps, objs, read, strconv.Itoa(errs))
			}
			a.p.Table(t)
			for _, r := range results {
				if r.Error != "" {
					a.p.Printf("%s %s: %s\n", a.p.style(styleFail, "error:"), r.Destination, r.Error)
				}
				if r.Report != nil {
					for _, e := range r.Report.Errors {
						a.p.Printf("%s %s: %s\n", a.p.style(styleFail, "error:"), r.Destination, e)
					}
				}
				a.renderChecks(r.Deep)
			}
			if !ok {
				return silentExit(ExitFailure)
			}
			return nil
		},
	}
	f := cmd.Flags()
	f.StringSliceVar(&req.Destinations, "destination", nil, "destinations to verify (default: all)")
	f.StringVar(&req.Policy, "policy", "", "take verification settings from this policy")
	f.BoolVar(&req.Deep, "deep", false, "materialize and fsck the latest snapshot of every unit")
	f.Float64Var(&req.ReadDataPercent, "read-data", 0, "percentage of content to read back (0-100, default from policy)")
	return cmd
}

func (a *app) renderChecks(checks []engine.SnapshotCheck) {
	if len(checks) == 0 {
		return
	}
	t := newTable("UNIT", "DESTINATION", "SNAPSHOT", "AGE", "FSCK", "REFS", "METADATA", "RESULT")
	for _, c := range []int{4, 5, 6, 7} {
		t.styleCol(c, a.p.status)
	}
	for _, c := range checks {
		res := "ok"
		if !c.OK() {
			res = "fail"
		}
		t.add(displayKey(c.UnitKey), c.Destination, c.SnapshotID, fmt.Sprintf("%.0fh", c.AgeHours), yesNo(c.FsckOK), yesNo(c.RefsMatch), yesNo(c.MetadataOK), res)
	}
	a.p.Table(t)
	for _, c := range checks {
		if c.Error != "" {
			a.p.Printf("%s %s: %s\n", a.p.style(styleFail, "error:"), displayKey(c.UnitKey), c.Error)
		}
	}
}

func (a *app) drillCmd() *cobra.Command {
	var req engine.DrillRequest
	cmd := &cobra.Command{
		Use:   "drill",
		Short: "Run a restore drill: restore a sample of units and verify them",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			pol, err := a.policyName(req.Policy)
			if err != nil {
				return err
			}
			req.Policy = pol
			if req.SampleSize < 0 {
				return usagef("--sample must be positive")
			}
			if req.Trigger == "" {
				req.Trigger = engine.TriggerManual
			}
			eng, err := a.engine(ctx)
			if err != nil {
				return err
			}
			res, err := eng.Drill(ctx, req)
			a.flushMetrics(ctx)
			if err != nil {
				return err
			}
			if a.p.json {
				if err := a.p.JSON(res); err != nil {
					return err
				}
				return runExit(res.Status)
			}
			a.p.Heading(fmt.Sprintf("Drill %s: %s (%s)", res.RunID, a.p.status(string(res.Status)), humanDuration(res.FinishedAt.Sub(res.StartedAt))))
			a.renderChecks(res.Checks)
			for _, f := range res.ReportFiles {
				a.p.Printf("report: %s\n", f)
			}
			for _, e := range res.Errors {
				a.p.Printf("%s %s\n", a.p.style(styleFail, "error:"), e)
			}
			return runExit(res.Status)
		},
	}
	cmd.Flags().StringVar(&req.Policy, "policy", "", "policy to drill")
	cmd.Flags().IntVar(&req.SampleSize, "sample", 0, "number of units to sample (default from policy)")
	return cmd
}

func (a *app) doctorCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "doctor",
		Short: "Diagnose tooling, configuration, credentials and storage",
		Long: `Check git/git-lfs availability, configuration validity, source credentials,
destination reachability and keyrings. The output is redacted and safe to
attach to issues.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			eng, err := a.engine(ctx)
			if err != nil {
				return err
			}
			rep := eng.Doctor(ctx)
			if a.p.json {
				if err := a.p.JSON(rep); err != nil {
					return err
				}
			} else {
				a.p.Heading("bilge-pump doctor " + rep.Version)
				t := newTable("CATEGORY", "CHECK", "STATUS", "DETAIL")
				t.styleCol(2, a.p.status)
				for _, c := range rep.Checks {
					t.add(c.Category, c.Name, c.Status, c.Detail)
				}
				a.p.Table(t)
			}
			if rep.Failed() {
				return silentExit(ExitFailure)
			}
			return nil
		},
	}
}
