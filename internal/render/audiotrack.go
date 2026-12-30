package render

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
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

// AudioTrack is one sound track of a source file, as a person picks between them.
type AudioTrack struct {
	Index    int    `json:"index"`
	Language string `json:"language"`
	Title    string `json:"title"`
	Channels int    `json:"channels"`
	// Render marks the track a row with no audio_track of its own is rendered with.
	Render bool `json:"render"`
}

func listAudio(probeJSON []byte) ([]AudioTrack, error) {
	var probe struct {
		Streams []audioStream `json:"streams"`
	}
	if err := json.Unmarshal(probeJSON, &probe); err != nil {
		return nil, err
	}
	picked, ok := pickEnglishAudio(probeJSON)
	tracks := []AudioTrack{}
	for i, st := range probe.Streams {
		tracks = append(tracks, AudioTrack{
			Index: st.Index, Language: st.Tags.Language, Title: st.Tags.Title, Channels: st.Channels,
			// With no English track ffmpeg takes the one with the most channels, the first of equals.
			Render: (ok && st.Index == picked) || (!ok && i == mostChannels(probe.Streams)),
		})
	}
	return tracks, nil
}

func mostChannels(streams []audioStream) int {
	best := 0
	for i, st := range streams {
		if st.Channels > streams[best].Channels {
			best = i
		}
	}
	return best
}

// AudioTracks probes source for its sound tracks.
func AudioTracks(ctx context.Context, ffprobe, source string) ([]AudioTrack, error) {
	var out bytes.Buffer
	args := []string{"-v", "error", "-select_streams", "a", "-show_streams", "-of", "json", source}
	if _, err := (cache.CmdRunner{}).Run(ctx, ffprobe, args, cache.RunOptions{Stdout: &out}); err != nil {
		return nil, fmt.Errorf("read audio tracks of %s: %w", source, err)
	}
	return listAudio(out.Bytes())
}

// audioFor is the stream a row renders with: the one it names in audio_track, else the English one.
func (s *Service) audioFor(ctx context.Context, row map[string]string, source string) (int, bool) {
	if n, err := strconv.Atoi(strings.TrimSpace(row["audio_track"])); err == nil {
		return n, true
	}
	return s.englishAudio(ctx, source)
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
