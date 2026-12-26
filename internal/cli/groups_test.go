package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
