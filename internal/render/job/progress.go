package job

import (
	"sync"
	"time"

	"powerhour/internal/project"
	"powerhour/internal/render"
	"powerhour/internal/render/state"
)

// Planner is a reporter that also wants to know, before any of them starts,
// which segments are about to be encoded.
type Planner interface {
	Planned(segments []render.Segment)
}

// record notes in the render state that a result's segment is current.
func record(rs *state.RenderState, segments map[string]render.Segment, template string, res render.Result) bool {
	seg, ok := segments[res.OutputPath]
	if !ok || res.Skipped || res.Err != nil || res.OutputPath == "" {
		return false
	}
	rs.Segments[state.SegmentKey(seg)] = state.SegmentState{
		InputHash:  state.SegmentInputHash(seg, template),
		RenderedAt: time.Now(),
		SourcePath: seg.CachedPath,
		DurationS:  seg.Clip.DurationSeconds,
		OutputPath: seg.OutputPath,
	}
	return true
}

// recorder saves the render state as each segment is finished, so a clip reads
// as rendered while the rest are still being made, and stays so if the run is
// stopped. It passes every event on to next, which may be nil.
type recorder struct {
	next     render.ProgressReporter
	mu       sync.Mutex
	state    *state.RenderState
	path     string
	segments map[string]render.Segment
	template string
}

func (r *recorder) Complete(res render.Result) {
	r.mu.Lock()
	if record(r.state, r.segments, r.template, res) {
		// A failed save is reported by the one that ends the run.
		_ = r.state.Save(r.path)
	}
	r.mu.Unlock()
	if r.next != nil {
		r.next.Complete(res)
	}
}

func (r *recorder) Start(seg render.Segment) {
	if r.next != nil {
		r.next.Start(seg)
	}
}

func (r *recorder) Progress(seg render.Segment, pct float64) {
	if r.next != nil {
		r.next.Progress(seg, pct)
	}
}

func (r *recorder) Fetching(clip project.CollectionClip) {
	if r.next != nil {
		r.next.Fetching(clip)
	}
}

func (r *recorder) Fetched(clip project.CollectionClip, seg render.Segment) {
	if r.next != nil {
		r.next.Fetched(clip, seg)
	}
}

func (r *recorder) FetchError(clip project.CollectionClip, err error) {
	if r.next != nil {
		r.next.FetchError(clip, err)
	}
}
