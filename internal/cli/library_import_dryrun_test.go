package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"powerhour/internal/cache"
)

func TestLibraryImportDryRunNamesOnlyRealOrphans(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("POWERHOUR_LIBRARY", t.TempDir())
	project := t.TempDir()
	cacheDir := filepath.Join(project, "cache")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"original.mkv", "orphan.webm"} {
		if err := os.WriteFile(filepath.Join(cacheDir, name), []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(project, "powerhour.yaml"), []byte("version: 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	original := filepath.Join(cacheDir, "original.mkv")
	idx := &cache.Index{}
	idx.SetEntry(cache.Entry{Identifier: original, SourceType: cache.SourceTypeLocal, CachedPath: original})
	if err := cache.SaveToPath(filepath.Join(project, ".powerhour", "index.json"), idx); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	cmd := newRootCmd()
	cmd.SetArgs([]string{"library", "import", "--dry-run", "--project", project})
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	t.Cleanup(func() { importDryRun = false })
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "orphan.webm") || strings.Contains(out.String(), "original.mkv") {
		t.Fatalf("preview:\n%s", out.String())
	}
}
