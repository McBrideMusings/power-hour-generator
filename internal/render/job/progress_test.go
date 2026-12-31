package job

import (
	"errors"
	"path/filepath"
	"testing"

	"powerhour/internal/render"
	"powerhour/internal/render/state"
)

// A finished clip is in the saved state at once; a failed one is not.
func TestRecorderSavesEachFinishedClip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "render-state.json")
	made := render.Segment{OutputPath: "made.mp4"}
	broken := render.Segment{OutputPath: "broken.mp4"}
	rs := &state.RenderState{Segments: map[string]state.SegmentState{}}
	r := &recorder{state: rs, path: path, segments: map[string]render.Segment{"made.mp4": made, "broken.mp4": broken}}

	r.Complete(render.Result{OutputPath: "made.mp4"})
	r.Complete(render.Result{OutputPath: "broken.mp4", Err: errors.New("ffmpeg")})

	saved, err := state.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := saved.Segments[state.SegmentKey(made)]; !ok || len(saved.Segments) != 1 {
		t.Fatalf("saved %v", saved.Segments)
	}
}
