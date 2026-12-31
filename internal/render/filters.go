package render

import (
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"powerhour/internal/config"
	"powerhour/internal/project"
	"powerhour/pkg/csvplan"
)

// BuildFilterGraph constructs the ffmpeg video filter graph for a segment.
func BuildFilterGraph(seg Segment, cfg config.Config) (string, error) {
	width := cfg.Video.Width
	height := cfg.Video.Height
	if width <= 0 || height <= 0 {
		return "", errors.New("invalid video dimensions")
	}
	if cfg.Video.FPS <= 0 {
		return "", errors.New("invalid video fps")
	}

	clip := seg.Clip
	clipDuration := clip.DurationSeconds
	if clipDuration <= 0 {
		return "", fmt.Errorf("clip %s#%d missing duration", clip.ClipType, clip.TypeIndex)
	}

	filters := []string{
		// Square the pixels first: fitting an anamorphic picture by its stored size stretches it.
		"scale=w='iw*sar':h=ih",
		fmt.Sprintf("scale=w=%d:h=%d:force_original_aspect_ratio=1:flags=lanczos", width, height),
		fmt.Sprintf("pad=w=%d:h=%d:x=(ow-iw)/2:y=(oh-ih)/2:color=black", width, height),
		"setsar=1",
		fmt.Sprintf("fps=%d", cfg.Video.FPS),
	}

	overlays := ExpandOverlays(seg.Overlays, EffectiveRow(clip), clipDuration)
	filters = append(filters, overlays...)

	// Fades come last so the drawn text goes to black with the picture.
	if fadeIn := math.Min(clipDuration, clip.FadeInSeconds); fadeIn > 0 {
		filters = append(filters, fmt.Sprintf("fade=t=in:st=0:d=%s", formatFloat(fadeIn)))
	}
	if fadeOut := math.Min(clipDuration, clip.FadeOutSeconds); fadeOut > 0 {
		start := math.Max(clipDuration-fadeOut, 0)
		filters = append(filters, fmt.Sprintf("fade=t=out:st=%s:d=%s", formatFloat(start), formatFloat(fadeOut)))
	}

	return strings.Join(filters, ","), nil
}

// BuildAudioFilters builds the ffmpeg audio filter chain. gainDB is the clip's
// one volume change; the limiter only holds the peaks it would push too high.
func BuildAudioFilters(cfg config.Config, gainDB float64) string {
	filters := []string{}

	if cfg.Audio.Loudnorm.EnabledValue() {
		ceiling := math.Pow(10, cfg.Audio.Loudnorm.TruePeakValue()/20)
		filters = append(filters,
			fmt.Sprintf("volume=%sdB", formatFloat(gainDB)),
			fmt.Sprintf("alimiter=limit=%.3f:level=false:latency=true", ceiling))
	}

	if cfg.Audio.SampleRate > 0 {
		filters = append(filters, fmt.Sprintf("aresample=%d", cfg.Audio.SampleRate))
	}

	return strings.Join(filters, ",")
}

// BuildFFmpegCmd assembles the ffmpeg CLI arguments for the segment render.
func BuildFFmpegCmd(seg Segment, outputPath, videoFilters, audioFilters string, cfg config.Config) ([]string, error) {
	sourcePath := strings.TrimSpace(seg.SourcePath)
	if sourcePath == "" {
		sourcePath = strings.TrimSpace(seg.CachedPath)
	}
	if sourcePath == "" {
		return nil, errors.New("source path is empty")
	}
	if strings.TrimSpace(outputPath) == "" {
		return nil, errors.New("output path is empty")
	}
	if strings.TrimSpace(videoFilters) == "" {
		return nil, errors.New("video filter graph is empty")
	}

	clip := seg.Clip
	duration := clip.DurationSeconds
	if duration <= 0 {
		return nil, fmt.Errorf("clip %s#%d missing duration", clip.ClipType, clip.TypeIndex)
	}

	args := []string{
		"-hide_banner",
		"-y",
	}

	if clip.SourceKind == project.SourceKindPlan {
		args = append(args, "-ss", formatTimecode(clip.Row.Start))
	}

	args = append(args, "-i", sourcePath)

	if seg.AudioStream != nil {
		args = append(args, "-map", "0:v:0", "-map", "0:"+strconv.Itoa(*seg.AudioStream))
	}

	args = append(args,
		"-t", csvplan.FormatDuration(duration),
		"-vf", videoFilters,
	)

	if strings.TrimSpace(audioFilters) != "" {
		args = append(args, "-af", audioFilters)
	}

	videoCodec := strings.TrimSpace(cfg.Video.Codec)
	if videoCodec == "" {
		videoCodec = "libx264"
	}
	args = append(args, "-c:v", videoCodec)

	if preset := strings.TrimSpace(cfg.Video.Preset); preset != "" {
		args = append(args, "-preset", preset)
	}

	if cfg.Video.CRF >= 0 {
		args = append(args, "-crf", strconv.Itoa(cfg.Video.CRF))
	}

	args = append(args, "-pix_fmt", "yuv420p")

	if acodec := strings.TrimSpace(cfg.Audio.ACodec); acodec != "" {
		args = append(args, "-c:a", acodec)
	}
	if cfg.Audio.BitrateKbps > 0 {
		args = append(args, "-b:a", fmt.Sprintf("%dk", cfg.Audio.BitrateKbps))
	}
	if cfg.Audio.SampleRate > 0 {
		args = append(args, "-ar", strconv.Itoa(cfg.Audio.SampleRate))
	}
	if cfg.Audio.Channels > 0 {
		args = append(args, "-ac", strconv.Itoa(cfg.Audio.Channels))
	}

	args = append(args,
		"-movflags", "+faststart",
		outputPath,
	)

	return args, nil
}

type drawTextOptions struct {
	Text          string
	Start         float64
	End           float64
	FadeIn        float64
	FadeOut       float64
	FontSize      int
	Font          string // fontconfig font name (e.g. "Impact")
	FontFile      string // explicit font file path
	FontColor     string
	OutlineColor  string
	OutlineWidth  int
	LineSpacing   int
	LetterSpacing int
	XExpr         string
	YExpr         string
	Persistent    bool
}

func buildDrawText(opts drawTextOptions) string {
	duration := opts.End - opts.Start
	if duration <= 0 {
		return ""
	}

	outlineWidth := opts.OutlineWidth
	if outlineWidth < 0 {
		outlineWidth = 0
	}

	values := []string{
		fmt.Sprintf("text=%s", escapeDrawText(opts.Text)),
		"expansion=none",
		fmt.Sprintf("fontsize=%d", max(opts.FontSize, 12)),
		fmt.Sprintf("fontcolor=%s", fallback(opts.FontColor, "white")),
		fmt.Sprintf("bordercolor=%s", fallback(opts.OutlineColor, "black")),
		fmt.Sprintf("borderw=%d", outlineWidth),
		fmt.Sprintf("x=%s", fallback(opts.XExpr, "40")),
		fmt.Sprintf("y=%s", fallback(opts.YExpr, "h-text_h-40")),
	}

	if opts.LineSpacing != 0 {
		values = append(values, fmt.Sprintf("line_spacing=%d", opts.LineSpacing))
	}

	if opts.LetterSpacing != 0 {
		values = append(values, fmt.Sprintf("letter_spacing=%d", opts.LetterSpacing))
	}

	if strings.TrimSpace(opts.FontFile) != "" {
		values = append(values, fmt.Sprintf("fontfile='%s'", escapeFFmpegPath(opts.FontFile)))
	} else if strings.TrimSpace(opts.Font) != "" {
		values = append(values, fmt.Sprintf("font='%s'", opts.Font))
	}

	if !opts.Persistent {
		enable := fmt.Sprintf("between(t,%s,%s)", formatFloat(opts.Start), formatFloat(opts.End))
		values = append(values, fmt.Sprintf("enable='%s'", escapeFilterValue(enable)))
		alpha := alphaExpression(opts.Start, opts.End, opts.FadeIn, opts.FadeOut)
		values = append(values, fmt.Sprintf("alpha='%s'", escapeFilterValue(alpha)))
	}

	return "drawtext=" + strings.Join(values, ":")
}

// renderOverlayTemplate delegates to project.RenderRowTemplate, the single
// {token} rendering engine shared with collection display labels.
func renderOverlayTemplate(tmpl string, row csvplan.Row) string {
	return project.RenderRowTemplate(tmpl, row)
}

func alphaExpression(start, end, fadeIn, fadeOut float64) string {
	duration := end - start
	if duration <= 0 {
		return "0"
	}
	fadeIn = clamp(fadeIn, 0, duration)
	fadeOut = clamp(fadeOut, 0, duration)

	startStr := formatFloat(start)
	endStr := formatFloat(end)

	var builder strings.Builder
	builder.WriteString("if(lt(t,")
	builder.WriteString(startStr)
	builder.WriteString("),0,")

	if fadeIn > 0 {
		builder.WriteString("if(lt(t,")
		builder.WriteString(formatFloat(start + fadeIn))
		builder.WriteString("),(t-")
		builder.WriteString(startStr)
		builder.WriteString(")/")
		builder.WriteString(formatFloat(fadeIn))
		builder.WriteString(",")
	}

	if fadeOut > 0 {
		builder.WriteString("if(lt(t,")
		builder.WriteString(formatFloat(end - fadeOut))
		builder.WriteString("),1,if(lt(t,")
		builder.WriteString(endStr)
		builder.WriteString("),(")
		builder.WriteString(endStr)
		builder.WriteString("-t)/")
		builder.WriteString(formatFloat(fadeOut))
		builder.WriteString(",0))")
	} else {
		builder.WriteString("if(lt(t,")
		builder.WriteString(endStr)
		builder.WriteString("),1,0)")
	}

	if fadeIn > 0 {
		builder.WriteString(")")
	}
	builder.WriteString(")")

	return builder.String()
}

func formatTimecode(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	totalSeconds := d.Seconds()
	hours := int(totalSeconds) / 3600
	minutes := (int(totalSeconds) % 3600) / 60
	seconds := totalSeconds - float64(hours*3600+minutes*60)

	if hours > 0 {
		return fmt.Sprintf("%d:%02d:%06.3f", hours, minutes, seconds)
	}
	return fmt.Sprintf("%d:%06.3f", minutes, seconds)
}

func formatFloat(value float64) string {
	return strconv.FormatFloat(value, 'f', -1, 64)
}

func clamp(value, minVal, maxVal float64) float64 {
	return math.Max(minVal, math.Min(maxVal, value))
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func fallback(value, def string) string {
	if strings.TrimSpace(value) == "" {
		return def
	}
	return value
}

// ffmpeg reads the value twice (filtergraph, then drawtext options), so it is escaped twice and left unquoted.
var (
	drawTextOptionEscaper = strings.NewReplacer(`\`, `\\`, `'`, `\'`, `:`, `\:`)
	drawTextGraphEscaper  = strings.NewReplacer(`\`, `\\`, `'`, `\'`, `[`, `\[`, `]`, `\]`, `,`, `\,`, `;`, `\;`)
)

func escapeDrawText(value string) string {
	value = strings.ReplaceAll(value, "\r\n", "\n")
	value = strings.ReplaceAll(value, "\r", "\n")
	return drawTextGraphEscaper.Replace(drawTextOptionEscaper.Replace(value))
}

func escapeFFmpegPath(value string) string {
	value = filepath.Clean(value)
	value = strings.ReplaceAll(value, `\`, `\\`)
	value = strings.ReplaceAll(value, ":", `\:`)
	value = strings.ReplaceAll(value, "'", `\'`)
	return value
}

func escapeFilterValue(value string) string {
	value = escapeFilterValueNoQuotes(value)
	value = strings.ReplaceAll(value, "'", `\'`)
	return value
}

func escapeFilterValueNoQuotes(value string) string {
	value = strings.ReplaceAll(value, `\`, `\\`)
	value = strings.ReplaceAll(value, ":", `\:`)
	value = strings.ReplaceAll(value, ",", `\,`)
	return value
}
