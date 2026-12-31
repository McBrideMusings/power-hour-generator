package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestNeedsExportFollowsTheProject(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"intro.mp4", "intro.fcproj"} {
		if err := os.WriteFile(filepath.Join(root, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	entry := SequenceEntry{File: "intro.mp4", Project: "intro.fcproj"}
	at := func(name string, when time.Time) {
		if err := os.Chtimes(filepath.Join(root, name), when, when); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	at("intro.mp4", now)
	at("intro.fcproj", now.Add(-time.Minute))
	if entry.NeedsExport(root) {
		t.Fatal("exported after the last save")
	}
	at("intro.fcproj", now.Add(time.Minute))
	if !entry.NeedsExport(root) {
		t.Fatal("saved after the export")
	}
}
