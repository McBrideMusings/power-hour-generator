package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"

	"github.com/spf13/cobra"

	"powerhour/internal/config"
	"powerhour/internal/logx"
	"powerhour/internal/paths"
	"powerhour/internal/project"
	"powerhour/internal/sheet"
)

func newSheetCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "sheet",
		Short: "Compare a collection with its shared Google Sheet, or sync from it",
	}
	var name, expect string

	status := &cobra.Command{
		Use:   "status",
		Short: "List the rows that differ from the sheet; changes nothing",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runSheet(cmd, name, func(name, source string, load func() (project.Collection, error)) (sheet.Report, error) {
				return sheet.Status(cmd.Context(), name, load, source)
			}, false)
		},
	}
	sync := &cobra.Command{
		Use:   "sync",
		Short: "Bring the sheet's added, changed and removed rows into the collection",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runSheet(cmd, name, func(name, source string, load func() (project.Collection, error)) (sheet.Report, error) {
				return sheet.Sync(cmd.Context(), name, load, source, expect)
			}, true)
		},
	}
	sync.Flags().StringVar(&expect, "expect", "", "Sync only if the changes are still the ones with this digest from `sheet status --json`")
	cmd.PersistentFlags().StringVar(&name, "collection", "", "Collection name (default: the one collection with a sheet)")
	cmd.AddCommand(status, sync)
	return cmd
}

func runSheet(cmd *cobra.Command, name string, do func(name, source string, load func() (project.Collection, error)) (sheet.Report, error), synced bool) error {
	glogf, gcloser := logx.StartCommand("sheet")
	defer gcloser.Close()
	glogf("sheet started: collection=%s sync=%v", name, synced)

	pp, err := paths.Resolve(projectDir)
	if err != nil {
		return err
	}
	cfg, err := config.Load(pp.ConfigFile)
	if err != nil {
		return err
	}
	pp = paths.ApplyConfig(pp, cfg)

	if name, err = sheetCollection(cfg, name); err != nil {
		return err
	}
	if name == "" {
		if outputJSON {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
				Collection string `json:"collection"`
			}{})
		}
		return errors.New("no collection has a sheet: set `sheet:` on one in powerhour.yaml")
	}

	report, err := do(name, cfg.Collections[name].Sheet, func() (project.Collection, error) {
		resolver, err := project.NewCollectionResolver(cfg, pp)
		if err != nil {
			return project.Collection{}, err
		}
		collections, err := resolver.LoadCollections()
		if err != nil {
			return project.Collection{}, err
		}
		return collections[name], nil
	})
	if err != nil {
		return err
	}
	glogf("sheet: %d changes, %d waiting", len(report.Changes), len(report.Waiting))
	if outputJSON {
		return json.NewEncoder(cmd.OutOrStdout()).Encode(report)
	}
	printSheetReport(cmd.OutOrStdout(), report, synced)
	return nil
}

// sheetCollection is the named collection, or the only one with a sheet, or ""
// when none has one.
func sheetCollection(cfg config.Config, name string) (string, error) {
	if name != "" {
		cc, ok := cfg.Collections[name]
		if !ok {
			return "", fmt.Errorf("collection %q not found", name)
		}
		if cc.Sheet == "" {
			return "", fmt.Errorf("collection %q has no sheet: set `sheet:` on it in powerhour.yaml", name)
		}
		return name, nil
	}
	for _, n := range slices.Sorted(maps.Keys(cfg.Collections)) {
		if cfg.Collections[n].Sheet == "" {
			continue
		}
		if name != "" {
			return "", fmt.Errorf("both %q and %q have a sheet: pick one with --collection", name, n)
		}
		name = n
	}
	return name, nil
}

func printSheetReport(w io.Writer, r sheet.Report, synced bool) {
	switch n := len(r.Changes); {
	case n == 0 && len(r.Waiting)+len(r.Kept) > 0:
		fmt.Fprintf(w, "%s has nothing to sync; %d rows differ\n", r.Collection, len(r.Waiting)+len(r.Kept))
	case n == 0:
		fmt.Fprintf(w, "%s is in sync with its sheet\n", r.Collection)
	case synced:
		fmt.Fprintf(w, "Synced %d rows of %s\n", n, r.Collection)
	default:
		fmt.Fprintf(w, "%d rows of %s are out of sync\n", n, r.Collection)
	}
	for _, c := range r.Changes {
		fmt.Fprintf(w, "  %-6s  %s\n", c.Kind, c.Label)
		for _, f := range c.Fields {
			note := ""
			if f.Edited {
				note = " (replaces your edit)"
			}
			fmt.Fprintf(w, "          %s: %s -> %s%s\n", f.Column, f.From, f.To, note)
		}
	}
	for _, x := range r.Waiting {
		fmt.Fprintf(w, "  waits   %s: %s\n", x.Label, x.Reason)
	}
	for _, x := range r.Kept {
		fmt.Fprintf(w, "  kept    %s: %s\n", x.Label, x.Reason)
	}
}
