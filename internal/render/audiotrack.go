package render

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"

	"powerhour/internal/cache"
)

type audioStream struct {
	Index       int `json:"index"`
	Channels    int `json:"channels"`
	Disposition struct {
		Comment        int `json:"comment"`
		VisualImpaired int `json:"visual_impaired"`
	} `json:"disposition"`
	Tags struct {
		Language string `json:"language"`
		Title    string `json:"title"`
	} `json:"tags"`
}

// pickEnglishAudio returns the stream index of the main English track, or false
// when the source tags none, which leaves the choice to ffmpeg.
func pickEnglishAudio(probeJSON []byte) (int, bool) {
	var probe struct {
		Streams []audioStream `json:"streams"`
	}
	if err := json.Unmarshal(probeJSON, &probe); err != nil {
		return 0, false
	}
	best := -1
	for i, st := range probe.Streams {
		lang := strings.ToLower(st.Tags.Language)
		if lang != "eng" && lang != "en" {
			continue
		}
		if st.Disposition.Comment != 0 || st.Disposition.VisualImpaired != 0 ||
			strings.Contains(strings.ToLower(st.Tags.Title), "commentary") {
			continue
		}
		if best < 0 || st.Channels > probe.Streams[best].Channels {
			best = i
		}
	}
	if best < 0 {
		return 0, false
	}
	return probe.Streams[best].Index, true
}

// englishAudio probes source for its main English track.
func (s *Service) englishAudio(ctx context.Context, source string) (int, bool) {
	var out bytes.Buffer
	args := []string{"-v", "error", "-select_streams", "a", "-show_streams", "-of", "json", source}
	if _, err := s.Runner.Run(ctx, s.ffprobePath, args, cache.RunOptions{Stdout: &out}); err != nil {
		s.printf("warning: could not read audio tracks of %s: %v\n", source, err)
		return 0, false
	}
	return pickEnglishAudio(out.Bytes())
}
