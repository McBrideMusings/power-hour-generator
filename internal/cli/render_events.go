package cli

import (
	"encoding/json"
	"io"
	"powerhour/pkg/csvplan"
	"sync"

	"powerhour/internal/project"
	"powerhour/internal/render"
)

// renderEvent is one line of `render --progress-json`: what became of one clip.
type renderEvent struct {
	Event      string `json:"event"` // queued, start, progress, done or failed
	Collection string `json:"collection"`
	ID         string `json:"id"`
	Percent    int    `json:"percent,omitempty"`
}

type renderEvents struct {
	mu          sync.Mutex
	out         io.Writer
	collections map[int]string // by clip sequence
	percent     map[int]int
	ids         map[int]string
}

func newRenderEvents(out io.Writer, clips []project.CollectionClip) *renderEvents {
	collections := make(map[int]string, len(clips))
	for _, cc := range clips {
		collections[cc.Clip.Sequence] = cc.CollectionName
	}
	return &renderEvents{out: out, collections: collections, percent: map[int]int{}, ids: map[int]string{}}
}

func (e *renderEvents) say(event string, clip project.Clip, percent int) {
	line, err := json.Marshal(renderEvent{event, e.collections[clip.Sequence], clip.Row.RowID, percent})
	if err == nil {
		_, _ = e.out.Write(append(line, '\n'))
	}
}

func (e *renderEvents) Planned(segments []render.Segment) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, seg := range segments {
		e.ids[seg.Clip.Sequence] = seg.Clip.Row.RowID
		e.say("queued", seg.Clip, 0)
	}
}

func (e *renderEvents) Start(seg render.Segment) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.say("start", seg.Clip, 0)
}

// Progress says a clip's share done once for each whole percent.
func (e *renderEvents) Progress(seg render.Segment, pct float64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if now := int(pct * 100); now > e.percent[seg.Clip.Sequence] {
		e.percent[seg.Clip.Sequence] = now
		e.say("progress", seg.Clip, now)
	}
}

func (e *renderEvents) Complete(res render.Result) {
	if res.Skipped {
		return
	}
	event := "done"
	if res.Err != nil {
		event = "failed"
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.say(event, project.Clip{Sequence: res.Index, Row: csvplan.Row{RowID: e.ids[res.Index]}}, 0)
}

func (e *renderEvents) Fetching(project.CollectionClip)                {}
func (e *renderEvents) Fetched(project.CollectionClip, render.Segment) {}
func (e *renderEvents) FetchError(project.CollectionClip, error)       {}
