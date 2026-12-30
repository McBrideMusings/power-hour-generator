package render

import "testing"

func TestPickEnglishAudio(t *testing.T) {
	dubFirst := `{"streams":[
		{"index":1,"channels":6,"tags":{"language":"ger"}},
		{"index":2,"channels":2,"tags":{"language":"eng","title":"Commentary with the director"}},
		{"index":3,"channels":2,"tags":{"language":"eng"}},
		{"index":4,"channels":6,"tags":{"language":"eng"}}]}`
	if got, ok := pickEnglishAudio([]byte(dubFirst)); !ok || got != 4 {
		t.Fatalf("got %d %v, want 4 true", got, ok)
	}
	if _, ok := pickEnglishAudio([]byte(`{"streams":[{"index":1,"channels":2}]}`)); ok {
		t.Fatal("untagged audio should be left to ffmpeg")
	}
}

func TestListAudioMarksTheRenderTrack(t *testing.T) {
	for probe, want := range map[string]int{
		`{"streams":[{"index":1,"channels":6,"tags":{"language":"ger"}},{"index":2,"channels":2,"tags":{"language":"eng"}}]}`: 2,
		`{"streams":[{"index":1,"channels":2},{"index":2,"channels":6}]}`:                                                     2,
	} {
		tracks, err := listAudio([]byte(probe))
		if err != nil {
			t.Fatal(err)
		}
		for _, track := range tracks {
			if track.Render != (track.Index == want) {
				t.Fatalf("%s: track %d render=%v", probe, track.Index, track.Render)
			}
		}
	}
}
