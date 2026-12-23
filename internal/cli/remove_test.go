package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestKeepDuplicatesThenRemoveOneRowByID(t *testing.T) {
	dir := t.TempDir()
	projectDir = dir
	outputJSON = false
	t.Cleanup(func() { projectDir = "" })
	writeTestProjectFiles(t, dir)

	run := func(args ...string) {
		t.Helper()
		cmd := newAddCmd()
		if args[0] == "remove" {
			cmd = newRemoveCmd()
		}
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetArgs(args[1:])
		if err := cmd.Execute(); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}
	plan := func() string {
		data, err := os.ReadFile(filepath.Join(dir, "songs.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	clip := func(id, start string) string {
		return "- id: " + id + "\n  title: T\n  artist: A\n  start_time: \"" + start + "\"\n  duration: \"5\"\n  link: /films/one.mp4\n"
	}

	run("add", "--collection", "songs", "--keep-duplicates", "--", clip("aaaaaa", "0:10"))
	run("add", "--collection", "songs", "--keep-duplicates", "--", clip("bbbbbb", "0:20"))
	if got := strings.Count(plan(), "/films/one.mp4"); got != 2 {
		t.Fatalf("rows from one file = %d, want 2\n%s", got, plan())
	}

	run("remove", "--collection", "songs", "aaaaaa")
	if got := plan(); strings.Contains(got, "aaaaaa") || !strings.Contains(got, "bbbbbb") {
		t.Fatalf("wrong row removed\n%s", got)
	}
}
