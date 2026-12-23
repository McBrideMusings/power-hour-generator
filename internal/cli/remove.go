package cli

import (
	"fmt"
	"slices"

	"github.com/spf13/cobra"

	"powerhour/internal/config"
	"powerhour/internal/logx"
	"powerhour/internal/paths"
	"powerhour/internal/project"
	"powerhour/pkg/csvplan"
)

func newRemoveCmd() *cobra.Command {
	var name string

	cmd := &cobra.Command{
		Use:   "remove <row-id>",
		Short: "Remove a row from a collection by its id",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			glogf, gcloser := logx.StartCommand("remove")
			defer gcloser.Close()
			glogf("remove started: collection=%s id=%s", name, args[0])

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
			coll.Rows = slices.Delete(coll.Rows, idx, idx+1)
			for i := range coll.Rows {
				coll.Rows[i].Index = i + 1
			}
			if err := project.WriteCollectionPlan(coll); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Removed row %s from %s\n", args[0], name)
			return nil
		},
	}

	cmd.Flags().StringVar(&name, "collection", "", "Collection name to remove from (required)")
	cmd.MarkFlagRequired("collection")
	return cmd
}
