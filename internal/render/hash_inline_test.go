package render

import (
	"os"
	"path/filepath"
	"testing"

	"powerhour/internal/config"
)

func TestInlineHashFollowsAReplacedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "intro.mp4")
	cfg := config.Config{}
	cfg.Timeline.Sequence = []config.SequenceEntry{{File: path}}
	hash := func(body string) string {
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return SegmentInputHash(InlineSegment(cfg, 0, path, "out.mp4"), "t")
	}
	if hash("first") == hash("second export") {
		t.Fatal("a file written over at the same path kept its hash")
	}
}
