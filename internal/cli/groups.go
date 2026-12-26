package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"powerhour/internal/config"
	"powerhour/internal/paths"
	"powerhour/internal/playback"
	"powerhour/internal/project"
	"powerhour/pkg/csvplan"
)

// A group is one timeline entry of the interleaved primary collection (the
// songs): a range of songs, and the collection whose clips play between them.
type groupOutput struct {
	Name  string `json:"name"`
	Until string `json:"until"` // where the group ends: a song number, a percent, or empty for the last
	From  int    `json:"from"`  // the songs it plays between, counted from 1; 0 when it holds none
	To    int    `json:"to"`
	Clips int    `json:"clips"`
}

type groupSpec struct{ name, until string }

var groupName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

func newGroupsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "groups",
		Short: "List or change which interstitials play between which songs",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			pp, cfg, collections, err := loadGroupProject()
			if err != nil {
				return err
			}
			groups, err := listGroups(cfg, collections)
			if err != nil {
				return fmt.Errorf("%s: %w", pp.ConfigFile, err)
			}
			if outputJSON {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]any{"groups": groups})
			}
			for _, g := range groups {
				songs, noun := "no songs", "clips"
				if g.From > 0 {
					songs = fmt.Sprintf("songs %d-%d", g.From, g.To)
				}
				if g.Clips == 1 {
					noun = "clip"
				}
				fmt.Fprintf(cmd.OutOrStdout(), "%-20s %s  %d %s\n", g.Name, songs, g.Clips, noun)
			}
			return nil
		},
	}
	cmd.AddCommand(&cobra.Command{
		Use:   "set <name[=end]>...",
		Short: "Set the groups in show order; each but the last ends at a song number or percent",
		Long:  "Set the groups in show order, for example: powerhour groups set christmas=50% newyear",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			specs := make([]groupSpec, len(args))
			for i, arg := range args {
				specs[i].name, specs[i].until, _ = strings.Cut(arg, "=")
			}
			pp, cfg, collections, err := loadGroupProject()
			if err != nil {
				return err
			}
			return setGroups(pp, cfg, collections, specs)
		},
	}, &cobra.Command{
		Use:   "rename <group> <new-name>",
		Short: "Rename a group",
		Args:  cobra.ExactArgs(2),
		RunE: func(_ *cobra.Command, args []string) error {
			pp, cfg, collections, err := loadGroupProject()
			if err != nil {
				return err
			}
			return renameGroup(pp, cfg, collections, args[0], args[1])
		},
	}, &cobra.Command{
		Use:   "move <row-id> <group>",
		Short: "Move a clip to another group",
		Args:  cobra.ExactArgs(2),
		RunE: func(_ *cobra.Command, args []string) error {
			_, cfg, collections, err := loadGroupProject()
			if err != nil {
				return err
			}
			return moveToGroup(cfg, collections, args[0], args[1])
		},
	})
	return cmd
}

func loadGroupProject() (paths.ProjectPaths, config.Config, map[string]project.Collection, error) {
	pp, err := paths.Resolve(projectDir)
	if err != nil {
		return pp, config.Config{}, nil, err
	}
	cfg, err := config.Load(pp.ConfigFile)
	if err != nil {
		return pp, cfg, nil, err
	}
	pp = paths.ApplyConfig(pp, cfg)
	resolver, err := project.NewCollectionResolver(cfg, pp)
	if err != nil {
		return pp, cfg, nil, err
	}
	collections, err := resolver.LoadCollections()
	return pp, cfg, collections, err
}

// groupEntries returns the primary collection and the positions of its entries
// in the timeline sequence.
func groupEntries(cfg config.Config) (string, []int, error) {
	primary := ""
	for _, e := range cfg.Timeline.Sequence {
		if e.Collection != "" && e.Interleave != nil {
			primary = e.Collection
			break
		}
	}
	if primary == "" {
		return "", nil, fmt.Errorf("the timeline interleaves no collection")
	}
	var at []int
	for i, e := range cfg.Timeline.Sequence {
		if e.Collection == primary {
			at = append(at, i)
		}
	}
	return primary, at, nil
}

// listGroups returns one group per interleaved collection, in the order they
// first play. A collection with several entries (a show split around an
// intermission) is one group covering all of them.
func listGroups(cfg config.Config, collections map[string]project.Collection) ([]groupOutput, error) {
	_, at, err := groupEntries(cfg)
	if err != nil {
		return nil, err
	}
	placements, err := project.BuildTimelinePlacements(cfg.Timeline, collections)
	if err != nil {
		return nil, err
	}
	songs := map[int]int{}
	for _, p := range placements {
		if p.SourceFile == "" && !p.Interleaved {
			songs[p.SequenceEntryIndex]++
		}
	}
	out := []groupOutput{}
	index := map[string]int{}
	// done counts the songs played; asked counts where the config says each
	// entry ends, which stays put while songs are still being added.
	done, asked := 0, 0
	for n, i := range at {
		e := cfg.Timeline.Sequence[i]
		from, to := done+1, done+songs[i]
		done = to
		_, end, _ := strings.Cut(e.Slice, ":")
		until := strconv.Itoa(done)
		if count, err := strconv.Atoi(end); err == nil && count > 0 {
			asked += count
			until = strconv.Itoa(asked)
		} else {
			asked = done
			if n == 0 && strings.HasSuffix(end, "%") {
				until = end
			}
		}
		if e.Interleave == nil {
			continue
		}
		name := e.Interleave.Collection
		g, seen := index[name]
		if !seen {
			g = len(out)
			index[name] = g
			out = append(out, groupOutput{Name: name, Clips: len(collections[name].Rows)})
		}
		if songs[i] > 0 {
			if out[g].From == 0 {
				out[g].From = from
			}
			out[g].To = to
		}
		out[g].Until = ""
		if n < len(at)-1 {
			out[g].Until = until
		}
	}
	return out, nil
}

// groupSlices turns each group's end (a song number or percent, counted over
// all songs) into a timeline slice, which is counted over the songs left.
func groupSlices(specs []groupSpec, total int) ([]string, error) {
	out := make([]string, len(specs))
	done := 0
	for i, s := range specs {
		if i == len(specs)-1 {
			if s.until != "" {
				return nil, fmt.Errorf("the last group runs to the end: %q takes no end", s.name)
			}
			return out, nil
		}
		text, percent := strings.CutSuffix(s.until, "%")
		n, err := strconv.Atoi(text)
		if err != nil || n <= 0 || (percent && n >= 100) {
			return nil, fmt.Errorf("group %q needs an end: a song number or a percent", s.name)
		}
		end := n
		if percent {
			end = total * n / 100
		}
		// A number past the last song stays valid: songs are still being added.
		if end <= done && !(percent && total == 0) {
			return nil, fmt.Errorf("group %q would hold no songs", s.name)
		}
		if percent && i == 0 {
			out[i] = "start:" + s.until
		} else {
			out[i] = "start:" + strconv.Itoa(end-done)
		}
		done = end
	}
	return out, nil
}

func setGroups(pp paths.ProjectPaths, cfg config.Config, collections map[string]project.Collection, specs []groupSpec) error {
	primary, at, err := groupEntries(cfg)
	if err != nil {
		return err
	}
	sequence := cfg.Timeline.Sequence
	old := map[string]bool{}
	for _, i := range at {
		if il := sequence[i].Interleave; il != nil {
			old[il.Collection] = true
		}
	}
	seen := map[string]bool{}
	for _, s := range specs {
		if !groupName.MatchString(s.name) {
			return fmt.Errorf("a group name is lower case letters, numbers, - and _: %q", s.name)
		}
		if seen[s.name] {
			return fmt.Errorf("group %q is named twice", s.name)
		}
		seen[s.name] = true
		if _, exists := cfg.Collections[s.name]; exists && !old[s.name] {
			return fmt.Errorf("collection %q already exists and is not a group", s.name)
		}
	}
	for name := range old {
		if !seen[name] && len(collections[name].Rows) > 0 {
			return fmt.Errorf("group %q still has %d clips: move or delete them first", name, len(collections[name].Rows))
		}
	}
	slicesOf, err := groupSlices(specs, len(collections[primary].Rows))
	if err != nil {
		return err
	}
	inPlace := len(at) == len(specs)
	if !inPlace && at[len(at)-1]-at[0] != len(at)-1 {
		return fmt.Errorf("other entries sit between the %s entries: edit the timeline in %s", primary, filepath.Base(pp.ConfigFile))
	}

	doc, root, err := readYAMLDoc(pp.ConfigFile)
	if err != nil {
		return err
	}
	seqNode := yamlChild(yamlChild(root, "timeline"), "sequence")
	colls := yamlChild(root, "collections")
	if seqNode == nil || colls == nil || len(seqNode.Content) != len(sequence) {
		return fmt.Errorf("%s: no timeline sequence to change", pp.ConfigFile)
	}

	// New groups copy the first group's settings, with a plan of their own.
	template := sequence[at[0]].Interleave
	if template == nil {
		return fmt.Errorf("the first %s entry interleaves nothing", primary)
	}
	from := yamlChild(colls, template.Collection)
	if from == nil {
		return fmt.Errorf("collection %q is defined outside %s: add the group there by hand", template.Collection, filepath.Base(pp.ConfigFile))
	}
	source := collections[template.Collection]
	base := filepath.Dir(pp.ConfigFile)
	// Two collections on one plan file, or one segment folder, overwrite each
	// other, so a new group takes names nothing else holds.
	plans := map[string]bool{pp.ConfigFile: true, playback.Path(pp.Root): true}
	folders := map[string]bool{}
	for name, c := range cfg.Collections {
		if c.Plan != "" {
			plans[filepath.Join(base, c.Plan)] = true
		}
		dir := c.OutputDir
		if dir == "" {
			dir = name
		}
		folders[dir] = true
	}
	free := func(name string, taken func(string) bool) string {
		out := name
		for n := 2; taken(out); n++ {
			out = name + "-" + strconv.Itoa(n)
		}
		return out
	}
	var newPlans []string
	for _, s := range specs {
		if old[s.name] {
			continue
		}
		node, err := cloneYAML(from)
		if err != nil {
			return err
		}
		plan := free(s.name, func(n string) bool {
			path := filepath.Join(base, n+".yaml")
			return plans[path] || (fileExists(path) && !isClipPlan(path))
		}) + ".yaml"
		dir := free(s.name, func(n string) bool { return folders[n] })
		plans[filepath.Join(base, plan)], folders[dir] = true, true
		setYAMLValue(node, []string{"plan"}, plan)
		setYAMLValue(node, []string{"output_dir"}, dir)
		colls.Content = append(colls.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: s.name}, node)
		newPlans = append(newPlans, filepath.Join(base, plan))
	}
	for name := range old {
		if !seen[name] {
			setYAMLValue(colls, []string{name}, "")
		}
	}

	// A group keeps its own entry, with its settings and comments. A new one
	// takes over the entry standing where it goes, or copies the first.
	entries := map[string]*yaml.Node{}
	used := map[*yaml.Node]bool{}
	for _, i := range at {
		if il := sequence[i].Interleave; il != nil && entries[il.Collection] == nil {
			entries[il.Collection] = seqNode.Content[i]
		}
	}
	nodes := make([]*yaml.Node, len(specs))
	for i, s := range specs {
		if node := entries[s.name]; node != nil {
			nodes[i], used[node] = node, true
		}
	}
	for i := range specs {
		if nodes[i] != nil {
			continue
		}
		if inPlace && !used[seqNode.Content[at[i]]] {
			nodes[i] = seqNode.Content[at[i]]
		} else if nodes[i], err = cloneYAML(seqNode.Content[at[0]]); err != nil {
			return err
		}
		used[nodes[i]] = true
	}
	// A group that hands over to the next one also plays a clip after its last song.
	placement := func(i int) string {
		if i == len(specs)-1 || (inPlace && at[i]+1 != at[i+1]) {
			return "between"
		}
		return "after"
	}
	for i, node := range nodes {
		setYAMLValue(node, []string{"slice"}, slicesOf[i])
		if yamlChild(node, "interleave") == nil {
			var il yaml.Node
			if err := il.Encode(template); err != nil {
				return err
			}
			node.Content = append(node.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: "interleave"}, &il)
		}
		setYAMLValue(node, []string{"interleave", "collection"}, specs[i].name)
		setYAMLValue(node, []string{"interleave", "placement"}, placement(i))
	}
	if inPlace {
		for i, node := range nodes {
			seqNode.Content[at[i]] = node
		}
	} else {
		seqNode.Content = slices.Replace(seqNode.Content, at[0], at[len(at)-1]+1, nodes...)
	}

	for _, plan := range newPlans {
		// A group removed earlier leaves its plan behind, and gets it back.
		if fileExists(plan) {
			continue
		}
		if err := csvplan.WriteYAML(plan, source.Headers, source.Defaults, nil); err != nil {
			return err
		}
	}
	return writeYAMLDoc(pp.ConfigFile, doc)
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// isClipPlan reports whether a YAML file holds a clip plan's rows.
func isClipPlan(path string) bool {
	_, root, err := readYAMLDoc(path)
	return err == nil && yamlChild(root, "rows") != nil
}

func renameGroup(pp paths.ProjectPaths, cfg config.Config, collections map[string]project.Collection, old, name string) error {
	_, at, err := groupEntries(cfg)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(at, func(i int) bool {
		il := cfg.Timeline.Sequence[i].Interleave
		return il != nil && il.Collection == old
	}) {
		return fmt.Errorf("no group %q", old)
	}
	if !groupName.MatchString(name) {
		return fmt.Errorf("a group name is lower case letters, numbers, - and _: %q", name)
	}
	if _, exists := collections[name]; exists {
		return fmt.Errorf("collection %q already exists", name)
	}
	doc, root, err := readYAMLDoc(pp.ConfigFile)
	if err != nil {
		return err
	}
	colls := yamlChild(root, "collections")
	key := -1
	for i := 0; colls != nil && i+1 < len(colls.Content); i += 2 {
		if colls.Content[i].Value == old {
			key = i
		}
	}
	if key < 0 {
		return fmt.Errorf("collection %q is defined outside %s: rename it there by hand", old, filepath.Base(pp.ConfigFile))
	}
	colls.Content[key].Value = name
	if seq := yamlChild(yamlChild(root, "timeline"), "sequence"); seq != nil {
		for _, e := range seq.Content {
			if c := yamlChild(yamlChild(e, "interleave"), "collection"); c != nil && c.Value == old {
				c.Value = name
			}
		}
	}
	// The stored order names collections, so its locks follow the rename.
	order, found, err := playback.Load(pp.Root)
	if err != nil {
		return err
	}
	if found {
		for i := range order.Slots {
			if order.Slots[i].Collection == old {
				order.Slots[i].Collection = name
			}
		}
		if err := playback.Save(pp.Root, order); err != nil {
			return err
		}
	}
	return writeYAMLDoc(pp.ConfigFile, doc)
}

func moveToGroup(cfg config.Config, collections map[string]project.Collection, id, to string) error {
	_, at, err := groupEntries(cfg)
	if err != nil {
		return err
	}
	var names []string
	for _, i := range at {
		if il := cfg.Timeline.Sequence[i].Interleave; il != nil {
			names = append(names, il.Collection)
		}
	}
	if !slices.Contains(names, to) {
		return fmt.Errorf("no group %q", to)
	}
	for _, from := range names {
		source := collections[from]
		i := slices.IndexFunc(source.Rows, func(r csvplan.CollectionRow) bool { return r.RowID == id })
		if i < 0 {
			continue
		}
		if from == to {
			return nil
		}
		target := collections[to]
		row := source.Rows[i]
		row.Index = len(target.Rows) + 1
		target.Rows = append(target.Rows, row)
		source.Rows = slices.Delete(source.Rows, i, i+1)
		for n := range source.Rows {
			source.Rows[n].Index = n + 1
		}
		// Written to the new group first: a failure between the two leaves a copy, never a loss.
		if err := project.WriteCollectionPlan(target); err != nil {
			return err
		}
		return project.WriteCollectionPlan(source)
	}
	return fmt.Errorf("no clip %q in any group", id)
}
