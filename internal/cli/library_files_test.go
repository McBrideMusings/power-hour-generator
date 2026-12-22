package cli

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"powerhour/internal/cache"
)

// Prune and import walk every indexed file; only powerhour's own downloads
// may be deleted or moved.
func TestLibraryPruneAndImportLeaveForeignFilesAlone(t *testing.T) {
	for _, command := range []string{"prune", "import"} {
		t.Run(command, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			libDir := t.TempDir()
			t.Setenv("POWERHOUR_LIBRARY", libDir)
			project := t.TempDir()
			files := t.TempDir()

			idx := &cache.Index{Entries: map[string]cache.Entry{}}
			add := func(name string, sourceType cache.SourceType, lib string) string {
				path := filepath.Join(files, name)
				if err := os.WriteFile(path, []byte(name), 0o644); err != nil {
					t.Fatal(err)
				}
				idx.SetEntry(cache.Entry{Identifier: name, SourceType: sourceType, CachedPath: path, Library: lib})
				return path
			}
			download := add("download.webm", cache.SourceTypeURL, "")
			original := add("original.mkv", cache.SourceTypeLocal, "")
			managed := add("managed.mkv", cache.SourceTypeURL, "mtvarr")

			idx.Decline("IwBS6QGsH_4", "7")

			indexFile := filepath.Join(libDir, "index.json")
			args := []string{"library", "prune", "--older-than", "1d"}
			if command == "import" {
				if err := os.WriteFile(filepath.Join(project, "powerhour.yaml"), []byte("version: 1\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				indexFile = filepath.Join(project, ".powerhour", "index.json")
				args = []string{"library", "import", "--project", project}
			}
			for id, e := range idx.Entries {
				e.LastUsedAt = e.LastUsedAt.AddDate(2000, 0, 0)
				idx.Entries[id] = e
			}
			if err := cache.SaveToPath(indexFile, idx); err != nil {
				t.Fatal(err)
			}

			cmd := newRootCmd()
			cmd.SetArgs(args)
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			if err := cmd.Execute(); err != nil {
				t.Fatal(err)
			}
			lib, err := cache.LoadFromPath(filepath.Join(libDir, "index.json"))
			if err != nil {
				t.Fatal(err)
			}
			if !lib.IsDeclined("IwBS6QGsH_4", "7") {
				t.Error("a declined match was forgotten")
			}
			if _, err := os.Stat(download); err == nil {
				t.Error("powerhour's own download was not handled")
			}
			for _, path := range []string{original, managed} {
				if _, err := os.Stat(path); err != nil {
					t.Errorf("%s is gone: %v", filepath.Base(path), err)
				}
			}
		})
	}
}
