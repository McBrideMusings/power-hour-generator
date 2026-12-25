package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"powerhour/internal/config"
)

func TestConfigEditKeepsCommentsAndOtherValues(t *testing.T) {
	file := filepath.Join(t.TempDir(), "powerhour.yaml")
	before := "# the show\ncollections:\n    interstitials:\n        plan: i.yaml # hand written\n        fade: 1\n        overlays:\n            - type: drink\n              size: 90\n"
	if err := os.WriteFile(file, []byte(before), 0o644); err != nil {
		t.Fatal(err)
	}
	at := []string{"collections", "interstitials", "overlays", "0"}
	err := applyYAMLChanges([]yamlChange{
		{file: file, path: append(at[:4:4], "text"), value: "Cheers: 2027!"},
		{file: file, path: append(at[:4:4], "size"), value: ""},
		{file: file, path: []string{"collections", "interstitials", "fade"}, value: "0.5"},
	})
	if err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(file)
	for _, want := range []string{"# the show", "# hand written", "fade: 0.5"} {
		if !strings.Contains(string(data), want) {
			t.Errorf("missing %q in:\n%s", want, data)
		}
	}
	cfg, err := config.Load(file)
	if err != nil {
		t.Fatal(err)
	}
	options := cfg.Collections["interstitials"].Overlays[0].Options
	if options["text"] != "Cheers: 2027!" || options["size"] != "" {
		t.Errorf("overlay options = %v", options)
	}
}

// Writing powerhour.yaml for a collection that another file defines would define
// it twice, and the project would no longer load.
func TestConfigWritesTheFileThatDefinesTheCollection(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"powerhour.yaml": "collection_files: [c.yaml]\n",
		"c.yaml":         "inter:\n    plan: i.yaml\n    fade_in: 3\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	configFile := filepath.Join(dir, "powerhour.yaml")
	cfg, err := config.Load(configFile)
	if err != nil {
		t.Fatal(err)
	}
	file, at, err := collectionLocation(configFile, cfg, "inter")
	if err != nil {
		t.Fatal(err)
	}
	if file != filepath.Join(dir, "c.yaml") || strings.Join(at, ".") != "inter" {
		t.Fatalf("location = %s %v", file, at)
	}
}
