package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/bogware/bilge-pump/internal/guard"
)

const guardLong = `bilge-pump never changes what it backs up. Every unit a backup reads is recorded
as protected, and restores, drills and replicas may only write to resources
bilge-pump created itself (or that you adopt here). Protection always wins.

Resource references:
  github:OWNER                 organization or user account
  github:OWNER/REPO            repository
  github@HOST:OWNER[/REPO]     GitHub Enterprise Server / ghe.com
  gist:ID                      GitHub gist
  azuredevops:ORG/PROJECT      Azure DevOps project
  azuredevops:ORG/PROJECT/REPO Azure DevOps repository
  git:URL                      any git remote`

func (a *app) guardCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "guard",
		Short: "Inspect and manage the write guard (what bilge-pump may and may never change)",
		Long:  guardLong,
	}
	list := &cobra.Command{
		Use:   "list",
		Short: "List owned resources and protected backup sources",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			eng, err := a.engine(cmd.Context())
			if err != nil {
				return err
			}
			entries := eng.GuardEntries()
			if a.p.json {
				return a.p.JSON(entries)
			}
			t := newTable("ROLE", "HOW", "KIND", "RESOURCE", "ID", "SINCE")
			for _, e := range entries {
				t.add(string(e.Role), string(e.How), string(e.Kind), describeResource(e.Resource), e.ID, e.Time.Local().Format("2006-01-02 15:04"))
			}
			a.p.Table(t)
			a.p.Printf("%s\n", plural(len(entries), "entry", "entries"))
			return nil
		},
	}
	var note string
	adopt := &cobra.Command{
		Use:   "adopt RESOURCE",
		Short: "Hand an existing resource to bilge-pump as a dedicated restore target",
		Long: `Adopt an existing resource (for example an empty sandbox organization or
project) so restores and drills may write to it. Refused for anything a
configured source covers or that was ever backed up. Adopted resources are
never deleted by bilge-pump.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := guard.ParseSpec(args[0])
			if err != nil {
				return &usageError{err}
			}
			fmt.Fprintf(a.io.Err, "bilge-pump will be allowed to create and change content in %s.\n", describeResource(r))
			if err := a.confirm("Adopt " + describeResource(r)); err != nil {
				return err
			}
			eng, err := a.engine(cmd.Context())
			if err != nil {
				return err
			}
			if r, err = eng.GuardAdopt(args[0], note); err != nil {
				return err
			}
			a.p.Printf("adopted %s\n", describeResource(r))
			return nil
		},
	}
	adopt.Flags().StringVar(&note, "note", "", "why this resource is dedicated to bilge-pump (recorded in the ledger)")
	forget := &cobra.Command{
		Use:   "forget RESOURCE",
		Short: "Stop treating a resource as owned by bilge-pump (protection is never removed)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if _, err := guard.ParseSpec(args[0]); err != nil {
				return &usageError{err}
			}
			eng, err := a.engine(cmd.Context())
			if err != nil {
				return err
			}
			r, err := eng.GuardForget(args[0])
			if err != nil {
				return err
			}
			a.p.Printf("bilge-pump no longer owns %s\n", describeResource(r))
			return nil
		},
	}
	protect := &cobra.Command{
		Use:   "protect RESOURCE",
		Short: "Mark a resource as protected before it is ever backed up",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if _, err := guard.ParseSpec(args[0]); err != nil {
				return &usageError{err}
			}
			eng, err := a.engine(cmd.Context())
			if err != nil {
				return err
			}
			r, err := eng.GuardProtect(args[0])
			if err != nil {
				return err
			}
			a.p.Printf("protected %s\n", describeResource(r))
			return nil
		},
	}
	cmd.AddCommand(list, adopt, forget, protect)
	return cmd
}

func describeResource(r guard.Resource) string {
	if r.Kind == guard.KindRemote && len(r.URLs) > 0 {
		return guard.RedactURL(r.URLs[0])
	}
	s := r.String()
	if i := strings.Index(s, " "); i >= 0 {
		s = s[i+1:] // drop the kind prefix; the table has a KIND column
	}
	return s
}
