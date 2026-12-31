package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"powerhour/internal/config"
	"powerhour/internal/paths"
	"powerhour/internal/render"
	"powerhour/pkg/csvplan"
)

type overlayValue struct {
	Key     string `json:"key"`
	Value   string `json:"value"` // empty when the config leaves it to the default
	Default string `json:"default"`
}

type collectionValues struct {
	Duration string         `json:"duration"` // the plan's default clip length in seconds
	Fade     float64        `json:"fade"`
	Overlay  []overlayValue `json:"overlay"`
}

func newConfigCmd() *cobra.Command {
	var duration, fade float64
	var target int
	var overlay []string
	var levelVolume bool

	cmd := &cobra.Command{
		Use:   "config [collection]",
		Short: "Print the effective configuration, or show and change one collection's values",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("level-volume") {
				if len(args) != 0 {
					return fmt.Errorf("--level-volume is for the whole show, not one collection")
				}
				pp, err := paths.Resolve(projectDir)
				if err != nil {
					return err
				}
				return applyYAMLChanges([]yamlChange{{file: pp.ConfigFile, path: []string{"audio", "loudnorm", "enabled"}, value: strconv.FormatBool(levelVolume)}})
			}
			if len(args) == 0 {
				if cmd.Flags().Changed("duration") || cmd.Flags().Changed("fade") || cmd.Flags().Changed("overlay") || cmd.Flags().Changed("target") {
					return fmt.Errorf("--duration, --fade and --overlay need a collection")
				}
				return runConfigShow(cmd, args)
			}
			pp, err := paths.Resolve(projectDir)
			if err != nil {
				return err
			}
			cfg, err := config.Load(pp.ConfigFile)
			if err != nil {
				return err
			}
			name := args[0]
			coll, ok := cfg.Collections[name]
			if !ok {
				return fmt.Errorf("collection %q not found", name)
			}
			// A single-file collection has no plan.
			plan := coll.Plan
			if plan != "" && !filepath.IsAbs(plan) {
				plan = filepath.Join(filepath.Dir(pp.ConfigFile), plan)
			}
			file, at, err := collectionLocation(pp.ConfigFile, cfg, name)
			if err != nil {
				return err
			}
			// at is capped so that every append copies it.
			at = at[:len(at):len(at)]

			var changes []yamlChange
			if cmd.Flags().Changed("duration") {
				if _, err := csvplan.ParseDuration(csvplan.FormatDuration(duration)); err != nil {
					return err
				}
				if ext := strings.ToLower(filepath.Ext(plan)); ext != ".yaml" && ext != ".yml" {
					return fmt.Errorf("collection %q has no YAML plan to hold a default duration", name)
				}
				changes = append(changes, yamlChange{file: plan, path: []string{"defaults", coll.DurationHeader}, value: csvplan.FormatDuration(duration)})
			}
			if cmd.Flags().Changed("target") {
				if target < 0 {
					return fmt.Errorf("target must be 0 or more")
				}
				value := strconv.Itoa(target)
				if target == 0 {
					value = ""
				}
				changes = append(changes, yamlChange{file: file, path: append(at, "target"), value: value})
			}
			if cmd.Flags().Changed("fade") {
				if !(fade >= 0) || math.IsInf(fade, 1) {
					return fmt.Errorf("fade must be 0 or more")
				}
				// fade_in and fade_out override fade, so they go.
				changes = append(changes,
					yamlChange{file: file, path: append(at, "fade"), value: strconv.FormatFloat(fade, 'f', -1, 64)},
					yamlChange{file: file, path: append(at, "fade_in")},
					yamlChange{file: file, path: append(at, "fade_out")})
			}
			drink := slices.IndexFunc(coll.Overlays, func(o config.OverlayEntry) bool { return o.Type == "drink" })
			for _, pair := range overlay {
				key, value, found := strings.Cut(pair, "=")
				if !found || !slices.ContainsFunc(render.DrinkOptions(), func(o render.DrinkOption) bool { return o.Key == key }) {
					return fmt.Errorf("--overlay takes key=value with a drink overlay key, not %q", pair)
				}
				if drink < 0 {
					return fmt.Errorf("collection %q has no drink overlay", name)
				}
				switch key {
				case "size", "outline_width", "shadow_offset_x", "shadow_offset_y", "bottom_margin":
					if _, err := strconv.Atoi(value); value != "" && err != nil {
						return fmt.Errorf("%s takes a whole number, not %q", key, value)
					}
				}
				changes = append(changes, yamlChange{file: file, path: append(at, "overlays", strconv.Itoa(drink), key), value: value})
			}
			if len(changes) > 0 {
				if err := applyYAMLChanges(changes); err != nil {
					return err
				}
				if cfg, err = config.Load(pp.ConfigFile); err != nil {
					return err
				}
				coll = cfg.Collections[name]
			}

			out, err := readCollectionValues(coll, plan, drink)
			if err != nil {
				return err
			}
			if outputJSON {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(out)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%-16s %s\n%-16s %g\n", "duration", out.Duration, "fade", out.Fade)
			for _, o := range out.Overlay {
				shown := o.Value
				if shown == "" {
					shown = o.Default + " (default)"
				}
				fmt.Fprintf(cmd.OutOrStdout(), "%-16s %s\n", o.Key, shown)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&levelVolume, "level-volume", true, "give every clip one volume change to the same loudness; false keeps each source's own")
	cmd.Flags().Float64Var(&duration, "duration", 0, "default clip length in seconds, to a tenth")
	cmd.Flags().IntVar(&target, "target", 0, "how many clips the show wants from the collection; 0 removes it")
	cmd.Flags().Float64Var(&fade, "fade", 0, "fade in and out in seconds, split evenly")
	cmd.Flags().StringArrayVar(&overlay, "overlay", nil, "drink overlay setting as key=value; an empty value goes back to the default")
	return cmd
}

// collectionLocation finds the file that defines a collection, powerhour.yaml or
// one of its collection_files, and the key path to the collection in it.
func collectionLocation(configFile string, cfg config.Config, name string) (string, []string, error) {
	for _, file := range cfg.CollectionFiles {
		if !filepath.IsAbs(file) {
			file = filepath.Join(filepath.Dir(configFile), file)
		}
		data, err := os.ReadFile(file)
		if err != nil {
			return "", nil, err
		}
		var held map[string]yaml.Node
		if err := yaml.Unmarshal(data, &held); err != nil {
			return "", nil, fmt.Errorf("%s: %w", file, err)
		}
		if _, ok := held[name]; ok {
			return file, []string{name}, nil
		}
	}
	return configFile, []string{"collections", name}, nil
}

func readCollectionValues(coll config.CollectionConfig, plan string, drink int) (collectionValues, error) {
	fadeIn, fadeOut := config.ResolveFade(coll.Fade, coll.FadeIn, coll.FadeOut)
	out := collectionValues{Fade: fadeIn + fadeOut, Overlay: []overlayValue{}}
	if plan != "" {
		data, err := os.ReadFile(plan)
		if err != nil {
			return out, err
		}
		var held struct {
			Defaults map[string]any `yaml:"defaults"`
		}
		// A bare list or a CSV plan has no defaults block.
		if yaml.Unmarshal(data, &held) == nil && held.Defaults[coll.DurationHeader] != nil {
			out.Duration = fmt.Sprint(held.Defaults[coll.DurationHeader])
		}
	} else if coll.Duration > 0 {
		out.Duration = strconv.Itoa(coll.Duration)
	}
	if drink >= 0 {
		for _, o := range render.DrinkOptions() {
			out.Overlay = append(out.Overlay, overlayValue{Key: o.Key, Value: coll.Overlays[drink].Options[o.Key], Default: o.Default})
		}
	}
	return out, nil
}

type yamlChange struct {
	file  string
	path  []string // mapping keys, or a list position
	value string   // empty removes the key
}

// applyYAMLChanges edits single values in place, so the comments in a hand-written file survive.
func applyYAMLChanges(changes []yamlChange) error {
	docs := map[string]*yaml.Node{}
	for _, c := range changes {
		doc := docs[c.file]
		if doc == nil {
			var err error
			if doc, _, err = readYAMLDoc(c.file); err != nil {
				return err
			}
			docs[c.file] = doc
		}
		if !setYAMLValue(doc.Content[0], c.path, c.value) {
			return fmt.Errorf("%s: no place for %s", c.file, strings.Join(c.path, "."))
		}
	}
	for file, doc := range docs {
		if err := writeYAMLDoc(file, doc); err != nil {
			return err
		}
	}
	return nil
}

// readYAMLDoc returns a file's document node and its top value.
func readYAMLDoc(file string) (*yaml.Node, *yaml.Node, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, nil, err
	}
	doc := &yaml.Node{}
	if err := yaml.Unmarshal(data, doc); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", file, err)
	}
	if len(doc.Content) == 0 {
		return nil, nil, fmt.Errorf("%s is empty", file)
	}
	return doc, doc.Content[0], nil
}

func writeYAMLDoc(file string, doc *yaml.Node) error {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(4)
	if err := enc.Encode(doc); err != nil {
		return err
	}
	if err := enc.Close(); err != nil {
		return err
	}
	if err := os.WriteFile(file+".tmp", buf.Bytes(), 0o644); err != nil {
		return err
	}
	return os.Rename(file+".tmp", file)
}

// yamlChild returns the value under key in a mapping, or nil.
func yamlChild(node *yaml.Node, key string) *yaml.Node {
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			return node.Content[i+1]
		}
	}
	return nil
}

func cloneYAML(node *yaml.Node) (*yaml.Node, error) {
	data, err := yaml.Marshal(node)
	if err != nil {
		return nil, err
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	return doc.Content[0], nil
}

func setYAMLValue(node *yaml.Node, path []string, value string) bool {
	key, rest := path[0], path[1:]
	if node.Kind == yaml.SequenceNode {
		i, err := strconv.Atoi(key)
		return err == nil && i < len(node.Content) && len(rest) > 0 && setYAMLValue(node.Content[i], rest, value)
	}
	if node.Kind != yaml.MappingNode {
		return false
	}
	scalar := &yaml.Node{Kind: yaml.ScalarNode, Value: value}
	if _, err := strconv.ParseFloat(value, 64); err != nil {
		scalar.Tag = "!!str" // quoted when the text would read as something else
	}
	if value == "true" || value == "false" {
		scalar.Tag = "!!bool"
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value != key {
			continue
		}
		switch {
		case len(rest) > 0:
			return setYAMLValue(node.Content[i+1], rest, value)
		case value == "":
			node.Content = slices.Delete(node.Content, i, i+2)
		default:
			scalar.LineComment = node.Content[i+1].LineComment
			node.Content[i+1] = scalar
		}
		return true
	}
	if len(rest) > 0 {
		child := &yaml.Node{Kind: yaml.MappingNode}
		node.Content = append(node.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: key}, child)
		return setYAMLValue(child, rest, value)
	}
	if value != "" {
		node.Content = append(node.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: key}, scalar)
	}
	return true
}
