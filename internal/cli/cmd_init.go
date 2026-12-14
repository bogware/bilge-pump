package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/engine"
	"github.com/bogware/bilge-pump/internal/wizard"
)

func (a *app) initCmd() *cobra.Command {
	var output, format string
	var nonInteractive, force bool
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Create a configuration with the guided setup wizard",
		Long: `Walk through sources, credentials, scope, artifacts, destinations, encryption,
immutability, retention, schedules, drills and notifications, then write a
configuration file (mode 0600). Secrets are stored as references only.

With --non-interactive (or without a terminal) a commented example
configuration is written instead.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			enc := config.Encoding(strings.ToLower(format))
			if enc != config.YAML && enc != config.TOML {
				return usagef("--format must be yaml or toml")
			}
			if output == "" {
				output = "bilge-pump." + string(enc)
			}
			if nonInteractive || !a.interactive() {
				b, err := wizard.ExampleConfig(enc)
				if err != nil {
					return err
				}
				if output == "-" {
					_, err = a.io.Out.Write(b)
					return err
				}
				if err := wizard.WriteConfigFile(output, b, force); err != nil {
					return err
				}
				fmt.Fprintf(a.io.Err, "Wrote example configuration to %s. Edit it, then run `bilge-pump config validate` and `bilge-pump doctor`.\n", output)
				return nil
			}
			path, err := wizard.RunInit(ctx, wizard.InitOptions{
				OutputPath:  output,
				Format:      enc,
				Force:       force,
				In:          a.io.In,
				Out:         a.io.Out,
				DeviceLogin: a.hooks.DeviceLogin,
				StoreSecret: a.hooks.StoreSecret,
				Check:       a.initCheck,
				FirstBackup: a.initFirstBackup,
			})
			if errors.Is(err, wizard.ErrAborted) {
				fmt.Fprintln(a.io.Err, "Setup cancelled; nothing was written.")
				return silentExit(ExitFailure)
			}
			if err != nil {
				return err
			}
			_ = path
			return nil
		},
	}
	cmd.Flags().StringVar(&output, "output-file", "", "configuration file to write (default bilge-pump.yaml / bilge-pump.toml; - for stdout)")
	cmd.Flags().StringVar(&format, "format", "yaml", "yaml or toml")
	cmd.Flags().BoolVar(&nonInteractive, "non-interactive", false, "write a commented example configuration without prompting")
	cmd.Flags().BoolVar(&force, "force", false, "overwrite an existing file")
	cmd.Annotations = map[string]string{annOutputFile: "true"}
	cmd.PreRun = func(*cobra.Command, []string) {
		if output == "" && a.outFile != "" {
			output = a.outFile
		}
	}
	return cmd
}

// useConfig switches the app to a freshly written configuration file.
func (a *app) useConfig(path string) error {
	if a.eng != nil {
		_ = a.eng.Close()
		a.eng = nil
	}
	a.cfg, a.tel, a.cfgPath = nil, nil, path
	_, err := a.loadConfig()
	return err
}

// initCheck verifies sources and destinations of a new configuration.
func (a *app) initCheck(ctx context.Context, path string) error {
	if err := a.useConfig(path); err != nil {
		return err
	}
	eng, err := a.engine(ctx)
	if err != nil {
		return err
	}
	var problems []string
	t := newTable("CHECK", "STATUS", "DETAIL")
	t.styleCol(1, a.p.status)
	for _, s := range a.cfg.Sources {
		res, err := eng.CheckSource(ctx, s.Name)
		if err != nil {
			t.add("source "+s.Name, "fail", err.Error())
			problems = append(problems, "source "+s.Name+": "+err.Error())
			continue
		}
		detail := res.Identity
		if detail == "" {
			detail = res.Summary
		}
		if len(res.Warnings) > 0 {
			detail += " (" + strings.Join(res.Warnings, "; ") + ")"
		}
		t.add("source "+s.Name, "ok", detail)
	}
	for _, d := range a.cfg.Destinations {
		if err := eng.CheckDestination(ctx, d.Name); err != nil {
			t.add("destination "+d.Name, "fail", err.Error())
			problems = append(problems, "destination "+d.Name+": "+err.Error())
			continue
		}
		t.add("destination "+d.Name, "ok", "reachable, writable, keyring ready")
	}
	a.p.Table(t)
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "\n"))
	}
	return nil
}

// initFirstBackup runs the first backup of the new configuration.
func (a *app) initFirstBackup(ctx context.Context, path string, dryRun bool) error {
	if err := a.useConfig(path); err != nil {
		return err
	}
	eng, err := a.engine(ctx)
	if err != nil {
		return err
	}
	res, err := eng.Backup(ctx, engine.BackupRequest{Policy: a.cfg.Policies[0].Name, DryRun: dryRun, Trigger: engine.TriggerManual})
	if err != nil {
		return err
	}
	return a.renderRun(res)
}
