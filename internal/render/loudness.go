package render

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"

	"powerhour/internal/cache"
	"powerhour/internal/project"
)

var integratedLoudness = regexp.MustCompile(`I:\s+(-?[\d.]+) LUFS`)

// silenceLUFS is where the meter bottoms out: there is nothing to turn up.
const silenceLUFS = -70

// measureGain returns the one volume change, in dB, that brings the clip to
// the target loudness. A clip with no sound gets none.
func (s *Service) measureGain(ctx context.Context, seg Segment, input string) (float64, error) {
	args := []string{"-hide_banner", "-nostdin"}
	if seg.Clip.SourceKind == project.SourceKindPlan {
		args = append(args, "-ss", formatTimecode(seg.Clip.Row.Start))
	}
	args = append(args, "-t", formatFloat(seg.Clip.DurationSeconds), "-i", input)
	stream := "0:a:0?"
	if seg.AudioStream != nil {
		stream = "0:" + strconv.Itoa(*seg.AudioStream)
	}
	filter := "ebur128=framelog=quiet"
	if s.Config.Audio.Channels == 2 {
		filter = "aformat=channel_layouts=stereo," + filter
	}
	args = append(args, "-map", stream, "-af", filter, "-f", "null", "-")

	var log bytes.Buffer
	_, err := s.Runner.Run(ctx, s.ffmpegPath, args, cache.RunOptions{Dir: s.Paths.Root, Stderr: &log})
	if strings.Contains(log.String(), "does not contain any stream") {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("measure loudness: %w", err)
	}
	return gainFromLog(log.String(), s.Config.Audio.Loudnorm.IntegratedLUFSValue())
}

func gainFromLog(log string, target float64) (float64, error) {
	found := integratedLoudness.FindAllStringSubmatch(log, -1)
	if len(found) == 0 {
		return 0, errors.New("measure loudness: ffmpeg reported no loudness")
	}
	measured, err := strconv.ParseFloat(found[len(found)-1][1], 64)
	if err != nil {
		return 0, fmt.Errorf("measure loudness: %w", err)
	}
	if measured <= silenceLUFS {
		return 0, nil
	}
	return math.Round((target-measured)*100) / 100, nil
}
