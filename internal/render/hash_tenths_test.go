package render

import (
	"testing"

	"powerhour/internal/project"
	"powerhour/pkg/csvplan"
)

// A whole-second clip must hash as it did when lengths were integers, or every
// finished render in every project is thrown away.
func TestSegmentInputHashKeepsWholeSecondValue(t *testing.T) {
	var seg Segment
	seg.Clip = project.Clip{DurationSeconds: 5, Row: csvplan.Row{Link: "a.mp4", StartRaw: "0:47", CustomFields: map[string]string{"duration": "5"}}}
	const want = "sha256:a73156875d9a12f85624bddf231c9e1587e7b2eef85be6c68d2a85f4667e74db"
	if got := SegmentInputHash(seg, "$ID"); got != want {
		t.Fatalf("hash = %s, want %s", got, want)
	}
}
