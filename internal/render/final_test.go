package render

import (
	"strings"
	"testing"

	"powerhour/internal/config"
	"powerhour/internal/project"
	"powerhour/pkg/csvplan"
)

// The last number of a collection is drawn with an exclamation mark, and
// becoming last outdates the clip.
func TestFinalNumberIsExclaimed(t *testing.T) {
	overlays := []config.OverlayEntry{{Type: "song-info"}}
	seg := Segment{Clip: project.Clip{Row: csvplan.Row{}, DurationSeconds: 60, PlaybackPosition: 60}, Overlays: overlays}
	drawn := func() string {
		return strings.Join(ExpandOverlays(overlays, EffectiveRow(seg.Clip), 60), "\n")
	}
	plain, before := drawn(), SegmentInputHash(seg, "t")
	seg.Clip.Final = true
	if strings.Contains(plain, "60!") || !strings.Contains(drawn(), "60") || drawn() == plain {
		t.Fatalf("number not exclaimed: %s", drawn())
	}
	if SegmentInputHash(seg, "t") == before {
		t.Fatal("hash unchanged")
	}
}
