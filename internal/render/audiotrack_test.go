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
