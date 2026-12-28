package cli

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"powerhour/internal/config"
	"powerhour/internal/logx"
	"powerhour/internal/paths"
	"powerhour/internal/playback"
	"powerhour/internal/project"
	"powerhour/internal/sheet"
	"powerhour/pkg/csvplan"
)

func newSetCmd() *cobra.Command {
	var name, start, label string
	var duration float64
	var position int
	var fields, reverts, keeps []string

	cmd := &cobra.Command{
		Use:   "set <row-id>",
		Short: "Change a row's values or its place in its plan",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			glogf, gcloser := logx.StartCommand("set")
			defer gcloser.Close()
			glogf("set started: collection=%s id=%s start=%s duration=%g", name, args[0], start, duration)

			pp, err := paths.Resolve(projectDir)
			if err != nil {
				return err
			}
			cfg, err := config.Load(pp.ConfigFile)
			if err != nil {
				return err
			}
			pp = paths.ApplyConfig(pp, cfg)
			resolver, err := project.NewCollectionResolver(cfg, pp)
			if err != nil {
				return err
			}
			collections, err := resolver.LoadCollections()
			if err != nil {
				return err
			}
			coll, ok := collections[name]
			if !ok {
				return fmt.Errorf("collection %q not found", name)
			}
			idx := slices.IndexFunc(coll.Rows, func(r csvplan.CollectionRow) bool { return r.RowID == args[0] })
			if idx < 0 {
				return fmt.Errorf("collection %q has no row with id %q", name, args[0])
			}

			row := &coll.Rows[idx]
			opts := project.CollectionOptionsForConfig(coll)
			if cmd.Flags().Changed("start") {
				at, err := csvplan.ParseStartTime(start)
				if err != nil {
					return err
				}
				row.Start, row.StartRaw = at, start
				row.CustomFields[cmp.Or(opts.StartHeader, "start_time")] = start
			}
			if cmd.Flags().Changed("duration") {
				seconds, err := csvplan.ParseDuration(csvplan.FormatDuration(duration))
				if err != nil {
					return err
				}
				row.DurationSeconds = seconds
				row.CustomFields[cmp.Or(opts.DurationHeader, "duration")] = csvplan.FormatDuration(seconds)
			}
			if cmd.Flags().Changed("label") {
				row.CustomFields["label"] = label
			}
			for _, pair := range fields {
				column, value, found := strings.Cut(pair, "=")
				if !found {
					return fmt.Errorf("--field takes column=value, not %q", pair)
				}
				if err := setValue(coll, row, column, value); err != nil {
					return err
				}
			}
			if len(fields)+len(reverts)+len(keeps) > 0 {
				// A value set by hand answers the notice that the sheet changed under it.
				touched := slices.Clone(keeps)
				for _, pair := range fields {
					column, _, _ := strings.Cut(pair, "=")
					touched = append(touched, column)
				}
				origins, err := sheet.Origins(coll, coll.Config.Sheet)
				if err != nil {
					return err
				}
				origin := origins[row.RowID]
				for _, column := range reverts {
					columns := []string{column}
					if column == "all" {
						columns = origin.Overrides
					}
					touched = append(touched, columns...)
					for _, c := range columns {
						value, ok := origin.Source[c]
						if !ok && !slices.Contains(sheet.CatalogColumns, c) {
							return fmt.Errorf("%q has no value to go back to", c)
						}
						if err := setValue(coll, row, c, value); err != nil {
							return err
						}
					}
				}
				for _, column := range touched {
					if coll.Config.Sheet == "" {
						break
					}
					if err := sheet.Keep(coll, coll.Config.Sheet, row.RowID, column); err != nil {
						return err
					}
				}
			}
			if cmd.Flags().Changed("position") {
				if position < 1 || position > len(coll.Rows) {
					return fmt.Errorf("position must be between 1 and %d", len(coll.Rows))
				}
				moved := coll.Rows[idx]
				coll.Rows = slices.Insert(slices.Delete(coll.Rows, idx, idx+1), position-1, moved)
				for i := range coll.Rows {
					coll.Rows[i].Index = i + 1
				}
			}
			if err := project.WriteCollectionPlan(coll); err != nil {
				return err
			}
			if cmd.Flags().Changed("position") {
				order, found, err := playback.Load(pp.Root)
				if err != nil {
					return err
				}
				if found {
					collections[name] = coll
					order, err = playback.Relay(order, cfg, collections, name)
					if err != nil {
						return err
					}
					if err := playback.Save(pp.Root, order); err != nil {
						return err
					}
				}
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Changed row %s in %s\n", args[0], name)
			return nil
		},
	}

	cmd.Flags().StringVar(&name, "collection", "", "Collection name (required)")
	cmd.Flags().StringVar(&start, "start", "", "New start time, for example 0:47:47.2")
	cmd.Flags().Float64Var(&duration, "duration", 0, "New length in seconds, to tenths")
	cmd.Flags().StringVar(&label, "label", "", "New label")
	cmd.Flags().IntVar(&position, "position", 0, "New 1-based place in the plan")
	cmd.Flags().StringArrayVar(&fields, "field", nil, "New value as column=value; repeatable")
	cmd.Flags().StringArrayVar(&reverts, "revert", nil, "Set a column back to the sheet's or catalog's value, or `all`; repeatable")
	cmd.Flags().StringArrayVar(&keeps, "keep", nil, "Keep an edited column although the sheet has changed it since; repeatable")
	cmd.MarkFlagRequired("collection")
	return cmd
}
