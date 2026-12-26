package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"powerhour/internal/config"
	"powerhour/internal/project"
	"powerhour/pkg/csvplan"
)

func TestGroupsSplitTheSongsAndKeepClips(t *testing.T) {
	dir := t.TempDir()
	write := func(name, text string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("powerhour.yaml", `# the show
collections:
    songs:
        plan: songs.yaml
    interstitials:
        plan: interstitials.yaml
        selection: repeat
timeline:
    sequence:
        - collection: songs
          interleave:
            collection: interstitials
            every: 1
            placement: between
`)
	songs := "columns: [id, title, link]\nrows:\n"
	for _, id := range []string{"a00001", "a00002", "a00003", "a00004"} {
		songs += "    - {id: " + id + ", title: s, link: s.mp4}\n"
	}
	write("songs.yaml", songs)
	write("interstitials.yaml", "columns: [id, label, link]\nrows:\n    - {id: b00001, label: one, link: c.mp4}\n    - {id: b00002, label: two, link: c.mp4}\n")

	old := projectDir
	projectDir = dir
	t.Cleanup(func() { projectDir = old })

	run := func(args ...string) string {
		t.Helper()
		cmd := newGroupsCmd()
		var out strings.Builder
		cmd.SetOut(&out)
		cmd.SetArgs(args)
		if err := cmd.Execute(); err != nil {
			t.Fatalf("groups %v: %v", args, err)
		}
		return out.String()
	}
	check := func(want ...string) {
		t.Helper()
		got := run()
		for _, w := range want {
			if !strings.Contains(strings.Join(strings.Fields(got), " "), w) {
				t.Fatalf("want %q in:\n%s", w, got)
			}
		}
	}

	run("set", "interstitials=50%", "newyear")
	check("interstitials songs 1-2 2 clips", "newyear songs 3-4 0 clips")
	run("rename", "interstitials", "christmas")
	run("move", "b00002", "newyear")
	check("christmas songs 1-2 1 clips", "newyear songs 3-4 1 clips")
	run("set", "christmas=3", "newyear")
	check("christmas songs 1-3 1 clips", "newyear songs 4-4 1 clips")

	// A new group takes the old name, but not the plan the renamed group kept.
	run("set", "christmas=1", "newyear=20", "interstitials")
	// A configured end past the last song is reported as written.
	check("christmas songs 1-1 1 clips", "newyear songs 2-4 1 clips", "interstitials songs 0-0 0 clips")
	if got := run(); !strings.Contains(got, "christmas") {
		t.Fatal(got)
	}
	_, cfg, collections, err := loadGroupProject()
	if err != nil {
		t.Fatal(err)
	}
	groups, err := listGroups(cfg, collections)
	if err != nil || groups[1].Until != "20" {
		t.Fatalf("want the second group to end at 20: %+v %v", groups, err)
	}
	if cfg.Collections["interstitials"].Plan == cfg.Collections["christmas"].Plan {
		t.Fatal("two groups share a plan file")
	}

	data, _ := os.ReadFile(filepath.Join(dir, "powerhour.yaml"))
	if !strings.Contains(string(data), "# the show") {
		t.Errorf("comment lost:\n%s", data)
	}

	cmd := newGroupsCmd()
	cmd.SetArgs([]string{"set", "christmas"})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	if err := cmd.Execute(); err == nil {
		t.Error("removing a group that still has a clip must fail")
	}
}

func TestGroupsListACollectionSplitAroundAnIntermissionOnce(t *testing.T) {
	cfg := config.Config{}
	il := &config.InterleaveConfig{Collection: "breaks", Every: 1, Placement: "between"}
	cfg.Timeline.Sequence = []config.SequenceEntry{
		{Collection: "songs", Slice: "start:2", Interleave: il},
		{File: "intermission.mp4"},
		{Collection: "songs", Interleave: il},
	}
	collections := map[string]project.Collection{"songs": {Rows: make([]csvplan.CollectionRow, 4)}, "breaks": {Rows: make([]csvplan.CollectionRow, 1)}}
	got, err := listGroups(cfg, collections)
	if err != nil || len(got) != 1 || got[0].From != 1 || got[0].To != 4 || got[0].Until != "" {
		t.Fatalf("got %+v %v", got, err)
	}
}
