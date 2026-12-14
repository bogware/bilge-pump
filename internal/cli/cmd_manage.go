package cli

import (
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/version"
)

func (a *app) sourcesCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "sources", Aliases: []string{"source"}, Short: "List and check configured sources"}
	cmd.AddCommand(&cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List sources",
		Args:    cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			cfg, err := a.loadConfig()
			if err != nil {
				return err
			}
			if a.p.json {
				return a.p.JSON(cfg.Sources)
			}
			t := newTable("NAME", "TYPE", "ENDPOINT", "AUTH", "SCOPE")
			for _, s := range cfg.Sources {
				endpoint, auth, scope := describeSource(s)
				t.add(s.Name, s.Type, endpoint, auth, scope)
			}
			a.p.Table(t)
			return nil
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use:   "check [NAME...]",
		Short: "Verify source connectivity and credentials",
		RunE: func(cmd *cobra.Command, names []string) error {
			ctx := cmd.Context()
			cfg, err := a.loadConfig()
			if err != nil {
				return err
			}
			if len(names) == 0 {
				for _, s := range cfg.Sources {
					names = append(names, s.Name)
				}
			}
			for _, n := range names {
				if _, ok := cfg.Source(n); !ok {
					return usagef("unknown source %q", n)
				}
			}
			eng, err := a.engine(ctx)
			if err != nil {
				return err
			}
			type row struct {
				Source    string   `json:"source"`
				OK        bool     `json:"ok"`
				Identity  string   `json:"identity,omitempty"`
				RateLimit string   `json:"rateLimit,omitempty"`
				Warnings  []string `json:"warnings,omitempty"`
				Error     string   `json:"error,omitempty"`
			}
			var rows []row
			failed := false
			for _, n := range names {
				res, err := eng.CheckSource(ctx, n)
				id := res.Identity
				if id == "" {
					id = res.Summary
				}
				r := row{Source: n, OK: err == nil, Identity: id, RateLimit: res.RateLimit, Warnings: res.Warnings}
				if err != nil {
					r.Error = err.Error()
					failed = true
				}
				rows = append(rows, r)
			}
			if a.p.json {
				if err := a.p.JSON(rows); err != nil {
					return err
				}
			} else {
				t := newTable("SOURCE", "STATUS", "IDENTITY", "RATE LIMIT", "DETAIL")
				t.styleCol(1, a.p.status)
				for _, r := range rows {
					st, detail := "ok", strings.Join(r.Warnings, "; ")
					if !r.OK {
						st, detail = "fail", r.Error
					} else if len(r.Warnings) > 0 {
						st = "warn"
					}
					t.add(r.Source, st, r.Identity, r.RateLimit, detail)
				}
				a.p.Table(t)
			}
			if failed {
				return silentExit(ExitFailure)
			}
			return nil
		},
	})
	return cmd
}

func describeSource(s config.Source) (endpoint, auth, scope string) {
	switch {
	case s.GitHub != nil:
		g := s.GitHub
		endpoint = g.APIURL
		if endpoint == "" {
			endpoint = "github.com"
		}
		auth = g.Auth.Method
		var parts []string
		if len(g.Enterprises) > 0 {
			parts = append(parts, plural(len(g.Enterprises), "enterprise", "enterprises"))
		}
		if len(g.Organizations) > 0 {
			parts = append(parts, "orgs: "+strings.Join(g.Organizations, ","))
		}
		if len(g.Users) > 0 {
			parts = append(parts, "users: "+strings.Join(g.Users, ","))
		}
		if len(g.Repositories) > 0 {
			parts = append(parts, plural(len(g.Repositories), "repo", "repos"))
		}
		if g.AuthenticatedUser {
			parts = append(parts, "authenticated user")
		}
		scope = strings.Join(parts, "; ")
	case s.AzureDevOps != nil:
		z := s.AzureDevOps
		endpoint = z.URL
		if endpoint == "" {
			endpoint = "dev.azure.com"
		}
		auth = z.Auth.Method
		var parts []string
		if len(z.Organizations) > 0 {
			parts = append(parts, "orgs: "+strings.Join(z.Organizations, ","))
		}
		if len(z.Projects) > 0 {
			parts = append(parts, plural(len(z.Projects), "project", "projects"))
		}
		if len(z.Repositories) > 0 {
			parts = append(parts, plural(len(z.Repositories), "repo", "repos"))
		}
		scope = strings.Join(parts, "; ")
	case s.PlainGit != nil:
		endpoint = "git remotes"
		auth = "per repository"
		scope = plural(len(s.PlainGit.Repositories), "repo", "repos")
	default:
		endpoint, auth, scope = "-", "-", "not supported yet"
	}
	if s.RestoreOnly {
		scope = "restore only"
	}
	return endpoint, auth, truncate(scope, 60)
}

func (a *app) destinationsCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "destinations", Aliases: []string{"destination", "dest"}, Short: "List, check and initialise destinations"}
	cmd.AddCommand(&cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List destinations",
		Args:    cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			cfg, err := a.loadConfig()
			if err != nil {
				return err
			}
			if a.p.json {
				return a.p.JSON(cfg.Destinations)
			}
			t := newTable("NAME", "FORMAT", "STORAGE", "ENCRYPTION", "COMPRESSION", "IMMUTABILITY")
			t.styleCol(3, func(s string) string {
				if s == "none" {
					return a.p.style(styleWarn, s)
				}
				return s
			})
			for _, d := range cfg.Destinations {
				enc := "none"
				if d.Encrypted() {
					var ws []string
					for _, w := range d.Encryption.Wrappers {
						ws = append(ws, w.Type)
					}
					enc = "age (" + strings.Join(ws, ", ") + ")"
				}
				imm := d.Immutability.Mode
				if imm != "none" && imm != "" {
					imm += " " + d.Immutability.Period.String()
				}
				t.add(d.Name, d.Format, describeStorage(d.Storage), enc, d.Compression.Algorithm, imm)
			}
			a.p.Table(t)
			return nil
		},
	})
	check := func(use, short string, initOnly bool) *cobra.Command {
		return &cobra.Command{
			Use:   use,
			Short: short,
			RunE: func(cmd *cobra.Command, names []string) error {
				ctx := cmd.Context()
				cfg, err := a.loadConfig()
				if err != nil {
					return err
				}
				if initOnly && len(names) != 1 {
					return usagef("destinations init takes exactly one destination name")
				}
				if len(names) == 0 {
					for _, d := range cfg.Destinations {
						names = append(names, d.Name)
					}
				}
				for _, n := range names {
					if _, ok := cfg.Destination(n); !ok {
						return usagef("unknown destination %q", n)
					}
				}
				eng, err := a.engine(ctx)
				if err != nil {
					return err
				}
				type row struct {
					Destination string `json:"destination"`
					OK          bool   `json:"ok"`
					Error       string `json:"error,omitempty"`
				}
				var rows []row
				failed := false
				for _, n := range names {
					err := eng.CheckDestination(ctx, n)
					r := row{Destination: n, OK: err == nil}
					if err != nil {
						r.Error = err.Error()
						failed = true
					}
					rows = append(rows, r)
				}
				if a.p.json {
					if err := a.p.JSON(rows); err != nil {
						return err
					}
				} else {
					t := newTable("DESTINATION", "STATUS", "DETAIL")
					t.styleCol(1, a.p.status)
					for _, r := range rows {
						st, detail := "ok", "reachable, writable, keyring unlocked"
						if !r.OK {
							st, detail = "fail", r.Error
						}
						t.add(r.Destination, st, detail)
					}
					a.p.Table(t)
				}
				if failed {
					return silentExit(ExitFailure)
				}
				return nil
			},
		}
	}
	cmd.AddCommand(check("check [NAME...]", "Verify destinations are reachable, writable and their keyrings unlock", false))
	cmd.AddCommand(check("init NAME", "Initialise a destination (create repository structures and keyring)", true))
	return cmd
}

func describeStorage(s config.Storage) string {
	var loc string
	switch {
	case s.Filesystem != nil:
		loc = s.Filesystem.Path
	case s.S3 != nil:
		loc = "s3://" + s.S3.Bucket
		if s.S3.Endpoint != "" {
			loc += " @ " + s.S3.Endpoint
		}
	case s.Azure != nil:
		loc = "azure://" + s.Azure.AccountName + "/" + s.Azure.Container
	case s.GCS != nil:
		loc = "gs://" + s.GCS.Bucket
	case s.SFTP != nil:
		loc = "sftp://" + s.SFTP.Host + s.SFTP.Path
	case s.WebDAV != nil:
		loc = s.WebDAV.URL
	case s.Rclone != nil:
		loc = "rclone " + s.Rclone.Remote
	default:
		return s.Type
	}
	if s.Prefix != "" {
		loc += " /" + s.Prefix
	}
	return truncate(loc, 60)
}

func (a *app) keysCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "keys", Short: "Manage destination encryption keyrings"}
	var dest string
	status := &cobra.Command{
		Use:   "status",
		Short: "Show keyring status (identities, wrappers)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			d, err := a.destinationName(dest)
			if err != nil {
				return err
			}
			eng, err := a.engine(ctx)
			if err != nil {
				return err
			}
			st, err := eng.KeyringStatus(ctx, d)
			if err != nil {
				return err
			}
			if a.p.json {
				return a.p.JSON(st)
			}
			a.p.KV([][2]string{
				{"destination", st.Destination},
				{"encrypted", yesNo(st.Encrypted)},
				{"keyring exists", yesNo(st.Exists)},
				{"identities", fmt.Sprint(st.Identities)},
				{"current recipient", st.Recipient},
				{"wrappers", strings.Join(st.Wrappers, ", ")},
				{"created", formatTime(st.Created)},
				{"updated", formatTime(st.Updated)},
			})
			return nil
		},
	}
	rotate := &cobra.Command{
		Use:   "rotate",
		Short: "Add a new data identity; new snapshots use it, old ones stay readable",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			d, err := a.destinationName(dest)
			if err != nil {
				return err
			}
			if err := a.confirm(fmt.Sprintf("Rotate the data key of %s", d)); err != nil {
				return err
			}
			eng, err := a.engine(ctx)
			if err != nil {
				return err
			}
			if err := eng.RotateKey(ctx, d); err != nil {
				return err
			}
			a.p.Printf("rotated data key of %s\n", d)
			return nil
		},
	}
	var out string
	export := &cobra.Command{
		Use:   "export-identities",
		Short: "Export unwrapped identities for break-glass recovery with the age CLI",
		Long: `Export the destination's unwrapped age identities. Anyone holding the output can
decrypt every backup on this destination. Store it offline (e.g. printed and
sealed, or in a hardware-protected vault) and never commit it.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			d, err := a.destinationName(dest)
			if err != nil {
				return err
			}
			fmt.Fprintln(a.io.Err, "WARNING: the exported identities decrypt ALL backups on destination "+d+".")
			if err := a.confirm("Export unwrapped identities"); err != nil {
				return err
			}
			eng, err := a.engine(ctx)
			if err != nil {
				return err
			}
			ids, err := eng.ExportIdentities(ctx, d)
			if err != nil {
				return err
			}
			if out == "" || out == "-" {
				// Deliberately bypasses redaction: this is the explicit export.
				_, err = fmt.Fprint(a.io.Out, ids)
				return err
			}
			if err := writeFileSafe(out, []byte(ids), false); err != nil {
				return err
			}
			fmt.Fprintf(a.io.Err, "identities written to %s (mode 0600)\n", out)
			return nil
		},
	}
	export.Flags().StringVarP(&out, "out", "O", "", "write to this file (mode 0600) instead of stdout")
	for _, c := range []*cobra.Command{status, rotate, export} {
		c.Flags().StringVar(&dest, "destination", "", "destination (default: the only destination)")
		cmd.AddCommand(c)
	}
	return cmd
}

func (a *app) authCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "auth", Short: "Interactive authentication helpers"}
	var source, store string
	dev := &cobra.Command{
		Use:   "github-device",
		Short: "Log in to GitHub with the OAuth device flow and store the token in the OS keychain",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if a.hooks.DeviceLogin == nil || a.hooks.StoreSecret == nil {
				return errors.New("device login is not available in this build")
			}
			cfg, err := a.loadConfig()
			if err != nil {
				return err
			}
			src, ok := cfg.Source(source)
			if !ok {
				return usagef("unknown source %q", source)
			}
			if src.Type != "github" || src.GitHub == nil {
				return usagef("source %q is not a GitHub source", source)
			}
			if src.GitHub.Auth.ClientID == "" {
				return fmt.Errorf("source %q has no github.auth.clientId (an OAuth app client ID with device flow enabled)", source)
			}
			if store == "" {
				store = "keyring:bilge-pump/github-" + source
			}
			svc, acct, err := parseKeyringRef(store)
			if err != nil {
				return err
			}
			apiURL := src.GitHub.APIURL
			if apiURL == "" {
				apiURL = "https://api.github.com"
			}
			token, err := a.hooks.DeviceLogin(ctx, apiURL, src.GitHub.Auth.ClientID, []string{"repo", "read:org", "admin:org", "workflow", "gist", "read:project"}, func(uri, code string) {
				fmt.Fprintf(a.io.Err, "Open %s and enter the code: %s\nWaiting for authorization...\n", uri, code)
			})
			if err != nil {
				return fmt.Errorf("device login: %w", err)
			}
			if err := a.hooks.StoreSecret(svc, acct, token); err != nil {
				return fmt.Errorf("storing token in OS keychain: %w", err)
			}
			a.p.Printf("Token stored in the OS keychain. Reference it in your config:\n  github:\n    auth:\n      method: token\n      token: %s\n", store)
			return nil
		},
	}
	dev.Flags().StringVar(&source, "source", "", "GitHub source name")
	dev.Flags().StringVar(&store, "store", "", "keychain reference keyring:SERVICE/ACCOUNT (default keyring:bilge-pump/github-<source>)")
	_ = dev.MarkFlagRequired("source")
	cmd.AddCommand(dev)
	return cmd
}

// parseKeyringRef splits "keyring:service/account".
func parseKeyringRef(ref string) (service, account string, err error) {
	rest, ok := strings.CutPrefix(ref, "keyring:")
	if !ok {
		return "", "", usagef("--store must be a keyring:SERVICE/ACCOUNT reference")
	}
	service, account, ok = strings.Cut(rest, "/")
	if !ok || service == "" || account == "" {
		return "", "", usagef("--store must be keyring:SERVICE/ACCOUNT")
	}
	return service, account, nil
}

func (a *app) versionCmd() *cobra.Command {
	var asJSON bool
	return func() *cobra.Command {
		c := &cobra.Command{
			Use:   "version",
			Short: "Print version information",
			Args:  cobra.NoArgs,
			RunE: func(*cobra.Command, []string) error {
				info := version.Get()
				if asJSON || a.p.json {
					return a.p.JSON(info)
				}
				fmt.Fprintln(a.io.Out, info.String())
				return nil
			},
		}
		c.Flags().BoolVar(&asJSON, "json", false, "print as JSON")
		return c
	}()
}
