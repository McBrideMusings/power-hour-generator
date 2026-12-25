package playback

import (
	"powerhour/internal/config"
	"powerhour/internal/project"
)

// Relay puts a repeat collection's unlocked slots back into its plan-file
// order, after a row of that plan moved. Reconcile never does this: it keeps a
// stored order as it is. Locked slots, and every other collection, stay.
func Relay(o Order, cfg config.Config, collections map[string]project.Collection, name string) (Order, error) {
	coll, ok := collections[name]
	if !ok || coll.Config.SelectionValue() != config.SelectionRepeat {
		return o, nil
	}
	canonical, err := Materialize(cfg, collections)
	if err != nil {
		return Order{}, err
	}
	var ids []string
	for _, s := range canonical.Slots {
		if s.Collection == name {
			ids = append(ids, s.RowID)
		}
	}
	out := o
	out.Slots = append([]Slot(nil), o.Slots...)
	n := 0
	for i := range out.Slots {
		if out.Slots[i].Collection != name || n >= len(ids) {
			continue
		}
		if !out.Slots[i].Locked {
			out.Slots[i].RowID = ids[n]
		}
		n++
	}
	return out, nil
}
