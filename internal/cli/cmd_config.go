package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/bogware/bilge-pump/internal/config"
)

func (a *app) configCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "config",
		Short: "Validate, show, export and describe configuration",
	}
	cmd.AddCommand(a.configValidateCmd(), a.configShowCmd(), a.configSchemaCmd(), a.configExportCmd())
	return cmd
}

func (a *app) configValidateCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "validate",
		Short: "Validate the configuration file (syntax, references, secret reference format)",
		Args:  cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			cfg, err := a.loadConfig()
			if err != nil {
				return err
			}
			summary := map[string]any{
				"file":          a.cfgFile,
				"valid":         true,
				"sources":       len(cfg.Sources),
				"destinations":  len(cfg.Destinations),
				"policies":      len(cfg.Policies),
				"notifications": len(cfg.Notifications),
			}
			var warnings []string
			for _, d := range cfg.Destinations {
				if !d.Encrypted() && d.Format != "git-remote" {
					warnings = append(warnings, fmt.Sprintf("destination %q stores backups unencrypted", d.Name))
				}
			}
			for _, s := range cfg.Sources {
				if s.Type == "gitlab" || s.Type == "bitbucket" {
					warnings = append(warnings, fmt.Sprintf("source %q uses provider %s which is not supported yet", s.Name, s.Type))
				}
			}
			summary["warnings"] = warnings
			if a.p.json {
				return a.p.JSON(summary)
			}
			a.p.Printf("%s %s: %s, %s, %s, %s\n",
				a.p.status("ok"), a.cfgFile,
				plural(len(cfg.Sources), "source", "sources"),
				plural(len(cfg.Destinations), "destination", "destinations"),
				plural(len(cfg.Policies), "policy", "policies"),
				plural(len(cfg.Notifications), "notification", "notifications"))
			for _, w := range warnings {
				a.p.Printf("%s %s\n", a.p.style(styleWarn, "warning:"), w)
			}
			return nil
		},
	}
}

func (a *app) configShowCmd() *cobra.Command {
	var resolved bool
	cmd := &cobra.Command{
		Use:   "show",
		Short: "Print the effective configuration (defaults applied; secrets stay as references)",
		Args:  cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			cfg, err := a.loadConfig()
			if err != nil {
				return err
			}
			if !resolved {
				b, err := os.ReadFile(a.cfgFile)
				if err != nil {
					return err
				}
				_, err = a.io.Out.Write(b)
				return err
			}
			enc := config.YAML
			if a.p.json {
				enc = config.JSON
			}
			b, err := config.Marshal(cfg, enc)
			if err != nil {
				return err
			}
			_, err = a.io.Out.Write(b)
			return err
		},
	}
	cmd.Flags().BoolVar(&resolved, "resolved", true, "apply defaults (false prints the file as written)")
	return cmd
}

func (a *app) configSchemaCmd() *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Annotations: map[string]string{annOutputFile: "true"},
		Use:         "schema",
		Short:       "Print the JSON Schema for configuration files (for editor validation)",
		Long: `Print the JSON Schema (draft 2020-12) describing bilge-pump configuration files.

Add this line to the top of bilge-pump.yaml for editor completion with the YAML
language server:

  # yaml-language-server: $schema=` + SchemaID,
		Args: cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			if output == "" {
				output = a.outFile
			}
			b, err := GenerateSchema()
			if err != nil {
				return err
			}
			b = append(b, '\n')
			if output == "" || output == "-" {
				_, err = a.io.Out.Write(b)
				return err
			}
			if err := os.MkdirAll(filepath.Dir(output), 0o750); err != nil {
				return err
			}
			return os.WriteFile(output, b, 0o644)
		},
	}
	cmd.Flags().StringVar(&output, "output-file", "", "write to file instead of stdout (also accepted as --output FILE)")
	return cmd
}

func (a *app) configExportCmd() *cobra.Command {
	var format, output string
	var force bool
	cmd := &cobra.Command{
		Annotations: map[string]string{annOutputFile: "true"},
		Use:         "export",
		Short:       "Convert the configuration to YAML, TOML or JSON",
		Args:        cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			if output == "" {
				output = a.outFile
			}
			cfg, err := a.loadConfig()
			if err != nil {
				return err
			}
			enc := config.Encoding(strings.ToLower(format))
			if enc != config.YAML && enc != config.TOML && enc != config.JSON {
				return usagef("--format must be yaml, toml or json")
			}
			b, err := config.Marshal(cfg, enc)
			if err != nil {
				return err
			}
			if output == "" || output == "-" {
				_, err = a.io.Out.Write(b)
				return err
			}
			return writeFileSafe(output, b, force)
		},
	}
	cmd.Flags().StringVar(&format, "format", "yaml", "yaml, toml or json")
	cmd.Flags().StringVar(&output, "output-file", "", "write to file instead of stdout (also accepted as --output FILE)")
	cmd.Flags().BoolVar(&force, "force", false, "overwrite an existing file")
	return cmd
}

// writeFileSafe writes a config-like file with 0600 permissions, refusing
// to overwrite unless force is set.
func writeFileSafe(path string, b []byte, force bool) error {
	flags := os.O_CREATE | os.O_WRONLY | os.O_TRUNC
	if !force {
		flags |= os.O_EXCL
	}
	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(path, flags, 0o600)
	if errors.Is(err, os.ErrExist) {
		return fmt.Errorf("%s already exists (use --force to overwrite)", path)
	}
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
