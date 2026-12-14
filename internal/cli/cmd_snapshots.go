package cli

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/bogware/bilge-pump/internal/cli/when"
	"github.com/bogware/bilge-pump/internal/model"
)

func (a *app) snapshotsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "snapshots",
		Aliases: []string{"snapshot", "snap"},
		Short:   "List, inspect, forget and legally hold snapshots",
	}
	cmd.AddCommand(a.snapshotsListCmd(), a.snapshotsShowCmd(), a.snapshotsForgetCmd(), a.snapshotsHoldCmd(true), a.snapshotsHoldCmd(false))
	return cmd
}

// snapshotRow is a snapshot annotated with its destination (for JSON output
// across destinations).
func (a *app) snapshotsListCmd() *cobra.Command {
	var dest, unit, before, after string
	var tags []string
	cmd := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List snapshots",
		Example: `  bilge-pump snapshots list
  bilge-pump snapshots list --destination s3-primary --unit github/github.com/example-org/
  bilge-pump snapshots list --after "7d ago" --tag trigger=manual`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			now := time.Now()
			var f model.SnapshotFilter
			var err error
			if f.Before, err = when.Parse(before, now); err != nil {
				return &usageError{err}
			}
			if f.After, err = when.Parse(after, now); err != nil {
				return &usageError{err}
			}
			if f.Tags, err = parseTags(tags); err != nil {
				return err
			}
			if strings.HasSuffix(unit, "/") {
				f.UnitKeyPrefix = unit
			} else if unit != "" {
				f.UnitKey = unit
			}
			cfg, err := a.loadConfig()
			if err != nil {
				return err
			}
			var dests []string
			if dest != "" {
				if _, err := a.destinationName(dest); err != nil {
					return err
				}
				dests = []string{dest}
			} else {
				for _, d := range cfg.Destinations {
					dests = append(dests, d.Name)
				}
			}
			eng, err := a.engine(ctx)
			if err != nil {
				return err
			}
			all, errs := listSnapshots(ctx, eng, dests, f)
			if a.p.json {
				if err := a.p.JSON(all); err != nil {
					return err
				}
			} else {
				t := newTable("ID", "DESTINATION", "UNIT", "TIME", "SIZE", "ENC", "LOCK", "TRIGGER")
				t.styleCol(6, func(s string) string {
					if s == "-" {
						return s
					}
					return a.p.style(styleWarn, s)
				})
				for _, s := range all {
					t.add(s.ID, s.Destination, displayKey(s.UnitKey), formatTime(s.Time), humanBytes(s.Size), yesNo(s.Encrypted), lockText(s, now), s.Tags[model.TagTrigger])
				}
				a.p.Table(t)
				a.p.Printf("%s\n", plural(len(all), "snapshot", "snapshots"))
			}
			for _, e := range errs {
				fmt.Fprintln(a.io.Err, "Error: "+e.Error())
			}
			if len(errs) > 0 {
				return silentExit(ExitFailure)
			}
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&dest, "destination", "", "destination (default: all)")
	f.StringVar(&unit, "unit", "", "unit key, or a key prefix ending in /")
	f.StringVar(&before, "before", "", "only snapshots at or before this time")
	f.StringVar(&after, "after", "", "only snapshots at or after this time")
	f.StringArrayVar(&tags, "tag", nil, "require tag key=value (repeatable)")
	return cmd
}

func listSnapshots(ctx context.Context, eng EngineAPI, dests []string, f model.SnapshotFilter) ([]model.SnapshotInfo, []error) {
	var all []model.SnapshotInfo
	var errs []error
	for _, d := range dests {
		snaps, err := eng.Snapshots(ctx, d, f)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", d, err))
			continue
		}
		for _, s := range snaps {
			if s.Destination == "" {
				s.Destination = d
			}
			all = append(all, s)
		}
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].Time.Before(all[j].Time) })
	return all, errs
}

func lockText(s model.SnapshotInfo, now time.Time) string {
	var parts []string
	if s.LegalHold {
		parts = append(parts, "hold")
	}
	if !s.RetainUntil.IsZero() && s.RetainUntil.After(now) {
		parts = append(parts, "until "+s.RetainUntil.Local().Format("2006-01-02"))
	}
	if len(parts) == 0 {
		return "-"
	}
	return strings.Join(parts, ", ")
}

func (a *app) snapshotsShowCmd() *cobra.Command {
	var dest string
	cmd := &cobra.Command{
		Use:   "show ID",
		Short: "Show snapshot details",
		Args:  exactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			d, err := a.destinationName(dest)
			if err != nil {
				return err
			}
			eng, err := a.engine(ctx)
			if err != nil {
				return err
			}
			s, err := eng.Snapshot(ctx, d, args[0])
			if err != nil {
				return err
			}
			if a.p.json {
				return a.p.JSON(s)
			}
			a.p.Heading("Snapshot " + s.ID)
			pairs := [][2]string{
				{"destination", d},
				{"format", s.Format},
				{"unit", s.UnitKey},
				{"time", formatTime(s.Time)},
				{"size", humanBytes(s.Size)},
				{"encrypted", yesNo(s.Encrypted)},
				{"lock", lockText(s, time.Now())},
			}
			if s.Parent != "" {
				pairs = append(pairs, [2]string{"parent", s.Parent})
			}
			keys := make([]string, 0, len(s.Tags))
			for k := range s.Tags {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				pairs = append(pairs, [2]string{"tag " + k, s.Tags[k]})
			}
			pairs = append(pairs, [2]string{"refs", fmt.Sprint(len(s.Refs))})
			a.p.KV(pairs)
			if len(s.ArtifactCounts) > 0 {
				a.p.Println()
				t := newTable("ARTIFACT", "COUNT")
				for _, k := range model.AllArtifacts {
					if c, ok := s.ArtifactCounts[k]; ok {
						t.add(string(k), fmt.Sprint(c))
					}
				}
				a.p.Table(t)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&dest, "destination", "", "destination holding the snapshot")
	return cmd
}

func (a *app) snapshotsForgetCmd() *cobra.Command {
	var dest string
	cmd := &cobra.Command{
		Use:   "forget ID...",
		Short: "Delete snapshots (refused while locked by retention or legal hold)",
		Args:  minArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			d, err := a.destinationName(dest)
			if err != nil {
				return err
			}
			if err := a.confirm(fmt.Sprintf("Permanently delete %s from %s", plural(len(args), "snapshot", "snapshots"), d)); err != nil {
				return err
			}
			eng, err := a.engine(ctx)
			if err != nil {
				return err
			}
			failed := 0
			type result struct {
				ID    string `json:"id"`
				OK    bool   `json:"ok"`
				Error string `json:"error,omitempty"`
			}
			var results []result
			for _, id := range args {
				if err := eng.Forget(ctx, d, id); err != nil {
					failed++
					results = append(results, result{ID: id, Error: err.Error()})
					if !a.p.json {
						fmt.Fprintf(a.io.Err, "Error: %s: %v\n", id, err)
					}
					continue
				}
				results = append(results, result{ID: id, OK: true})
				if !a.p.json {
					a.p.Printf("deleted %s\n", id)
				}
			}
			if a.p.json {
				if err := a.p.JSON(results); err != nil {
					return err
				}
			}
			if failed > 0 {
				return silentExit(ExitFailure)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&dest, "destination", "", "destination holding the snapshots")
	return cmd
}

func (a *app) snapshotsHoldCmd(on bool) *cobra.Command {
	var dest string
	use, short := "hold ID...", "Place a legal hold on snapshots (prevents deletion)"
	if !on {
		use, short = "release ID...", "Release legal holds"
	}
	cmd := &cobra.Command{
		Use:   use,
		Short: short,
		Args:  minArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			d, err := a.destinationName(dest)
			if err != nil {
				return err
			}
			if !on {
				if err := a.confirm(fmt.Sprintf("Release legal hold on %s in %s", plural(len(args), "snapshot", "snapshots"), d)); err != nil {
					return err
				}
			}
			eng, err := a.engine(ctx)
			if err != nil {
				return err
			}
			for _, id := range args {
				if err := eng.SetLegalHold(ctx, d, id, on); err != nil {
					return fmt.Errorf("%s: %w", id, err)
				}
				if on {
					a.p.Printf("legal hold placed on %s\n", id)
				} else {
					a.p.Printf("legal hold released on %s\n", id)
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&dest, "destination", "", "destination holding the snapshots")
	return cmd
}

// exactArgs / minArgs wrap cobra validators so failures map to exit code 2.
func exactArgs(n int) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if err := cobra.ExactArgs(n)(cmd, args); err != nil {
			return &usageError{err}
		}
		return nil
	}
}

func minArgs(n int) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if err := cobra.MinimumNArgs(n)(cmd, args); err != nil {
			return &usageError{err}
		}
		return nil
	}
}
