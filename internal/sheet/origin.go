package sheet

import (
	"cmp"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"powerhour/internal/project"
	"powerhour/pkg/csvplan"
)

// Origin says where a plan row's values come from and which of them were changed here.
type Origin struct {
	// OffSheet is set for a row of a collection with a sheet that the sheet does not hold.
	OffSheet bool `json:"off_sheet"`
	// Source holds each value as the sheet has it, or for a row added here, as the catalog gave it.
	Source map[string]string `json:"source"`
	// Overrides are the columns whose value in the plan differs from Source.
	Overrides []string `json:"overrides"`
	// Moved holds, for an overridden column the sheet has since changed, the sheet's earlier value.
	Moved map[string]string `json:"moved"`
}

// CatalogColumns are the columns only the catalog fills: a plan value for one is always an override.
var CatalogColumns = []string{"version", "kind", "year"}

// AddedPath is where the catalog's values are kept for rows added to a plan here.
func AddedPath(plan string) string {
	return strings.TrimSuffix(plan, filepath.Ext(plan)) + ".added.yaml"
}

func loadAdded(plan string) (map[string]map[string]string, error) {
	data, err := os.ReadFile(AddedPath(plan))
	if errors.Is(err, os.ErrNotExist) {
		return map[string]map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := map[string]map[string]string{}
	return out, yaml.Unmarshal(data, &out)
}

// SaveAdded records what a row added here took from the catalog.
func SaveAdded(plan, id string, values map[string]string) error {
	all, err := loadAdded(plan)
	if err != nil {
		return err
	}
	all[id] = values
	data, err := yaml.Marshal(all)
	if err != nil {
		return err
	}
	return os.WriteFile(AddedPath(plan), data, 0o644)
}

// Value is a row's value for a column.
func Value(coll project.Collection, r csvplan.CollectionRow, column string) string {
	if column == cmp.Or(project.CollectionOptionsForConfig(coll).LinkHeader, "link") {
		return r.Link
	}
	return r.CustomFields[column]
}

// Origins says where each plan row's values come from, by row id. source is the
// collection's sheet, "" when it has none. It reads no sheet and writes nothing.
func Origins(coll project.Collection, source string) (map[string]Origin, error) {
	added, err := loadAdded(coll.Plan)
	if err != nil {
		return nil, err
	}
	var last base
	if source != "" {
		if last, err = loadBase(coll.Plan, source); err != nil {
			return nil, err
		}
	}
	opts := project.CollectionOptionsForConfig(coll)
	c := &comparer{coll: coll, link: cmp.Or(opts.LinkHeader, "link"), start: cmp.Or(opts.StartHeader, "start_time")}
	held := map[string]map[string]string{}
	columns := map[string]bool{}
	for _, row := range last.Rows {
		held[row["id"]] = row
		for name := range row {
			if name != "id" {
				columns[name] = true
			}
		}
	}
	out := map[string]Origin{}
	blank := project.BuildCollectionRow(coll, "")
	for _, r := range coll.Rows {
		o := Origin{Source: map[string]string{}, Overrides: []string{}, Moved: map[string]string{}}
		if row, ok := held[r.RowID]; ok {
			for name := range columns {
				o.Source[name] = row[name]
				// An empty cell stands for what a new row gets.
				if name != c.link {
					o.Source[name] = cmp.Or(row[name], blank.CustomFields[name])
				}
			}
		} else {
			o.OffSheet = len(last.Rows) > 0
			maps.Copy(o.Source, added[r.RowID])
		}
		for _, name := range slices.Sorted(maps.Keys(o.Source)) {
			if !c.same(name, o.Source[name], Value(coll, r, name)) {
				o.Overrides = append(o.Overrides, name)
				if was, ok := last.Moved[r.RowID][name]; ok {
					o.Moved[name] = was
				}
			}
		}
		for _, name := range CatalogColumns {
			if _, ok := o.Source[name]; !ok && r.CustomFields[name] != "" {
				o.Overrides = append(o.Overrides, name)
			}
		}
		out[r.RowID] = o
	}
	return out, nil
}

// Keep forgets that the sheet changed under an edit, leaving the edit as it is.
func Keep(coll project.Collection, source, id, column string) error {
	last, err := loadBase(coll.Plan, source)
	if err != nil || last.Moved[id] == nil {
		return err
	}
	delete(last.Moved[id], column)
	if len(last.Moved[id]) == 0 {
		delete(last.Moved, id)
	}
	return saveBase(coll.Plan, last)
}
