package cli

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"

	"github.com/spf13/cobra"

	"powerhour/internal/config"
	"powerhour/internal/logx"
	"powerhour/internal/paths"
	"powerhour/internal/project"
	"powerhour/pkg/csvplan"
)

func newSetCmd() *cobra.Command {
	var name, start, label string
	var duration int

	cmd := &cobra.Command{
		Use:   "set <row-id>",
		Short: "Change a row's start time, duration or label",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			glogf, gcloser := logx.StartCommand("set")
			defer gcloser.Close()
			glogf("set started: collection=%s id=%s start=%s duration=%d", name, args[0], start, duration)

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
				if duration <= 0 {
					return fmt.Errorf("duration must be greater than 0")
				}
				row.DurationSeconds = duration
				row.CustomFields[cmp.Or(opts.DurationHeader, "duration")] = strconv.Itoa(duration)
			}
			if cmd.Flags().Changed("label") {
				row.CustomFields["label"] = label
			}
			if err := project.WriteCollectionPlan(coll); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Changed row %s in %s\n", args[0], name)
			return nil
		},
	}

	cmd.Flags().StringVar(&name, "collection", "", "Collection name (required)")
	cmd.Flags().StringVar(&start, "start", "", "New start time, for example 0:47:47.2")
	cmd.Flags().IntVar(&duration, "duration", 0, "New length in whole seconds")
	cmd.Flags().StringVar(&label, "label", "", "New label")
	cmd.MarkFlagRequired("collection")
	return cmd
}
