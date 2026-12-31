package render

import (
	"strings"
	"testing"
	"time"

	"powerhour/internal/config"
	"powerhour/pkg/csvplan"
)

func TestBuildFilterGraphIncludesOverlays(t *testing.T) {
	cfg := config.Default()
	row := csvplan.Row{
		Index:           1,
		Title:           "Don't Stop, Believin'",
		Artist:          "Journey",
		Name:            "O'Brien",
		DurationSeconds: 60,
	}

	seg := newTestSegment(cfg, row)

	graph, err := BuildFilterGraph(seg, cfg)
	if err != nil {
		t.Fatalf("BuildFilterGraph error: %v", err)
	}

	expectations := []string{
		"scale=w=1920:h=1080",
		"pad=w=1920:h=1080",
		"fps=30",
		"fade=t=in",
		"fade=t=out",
		`drawtext=text=Don\\\'t Stop\, Believin\\\':expansion=none`,
		"drawtext=text=JOURNEY:",
		"enable='between(t\\,0\\,4)'",
		"alpha='if(lt(t\\,0)",
		`drawtext=text=Credit\\: O\\\'Brien:`,
		"drawtext=text=1:",
		"fontfile='",
	}

	for _, expected := range expectations {
		if !strings.Contains(graph, expected) {
			t.Fatalf("expected filter graph to contain %q\ngraph: %s", expected, graph)
		}
	}
	if strings.Index(graph, "fade=t=in") < strings.LastIndex(graph, "drawtext=") {
		t.Fatalf("fades must follow the drawn text\ngraph: %s", graph)
	}
}

func TestBuildAudioFilters(t *testing.T) {
	cfg := config.Default()
	filters := BuildAudioFilters(cfg, 5.5)

	expected := []string{
		"volume=5.5dB,alimiter=limit=0.841",
		"aresample=48000",
	}
	for _, token := range expected {
		if !strings.Contains(filters, token) {
			t.Fatalf("expected audio filters to contain %q, got %q", token, filters)
		}
	}
}

func TestEscapeDrawText(t *testing.T) {
	input := "Line 1\r\nIt's: 100%, ok\\"
	want := "Line 1\n" + `It\\\'s\\: 100%\, ok\\\\`

	if got := escapeDrawText(input); got != want {
		t.Fatalf("escapeDrawText(%q) = %q; want %q", input, got, want)
	}
}

func TestBuildFFmpegCmd(t *testing.T) {
	cfg := config.Default()
	row := csvplan.Row{
		Index:           2,
		Title:           "Another Song",
		Artist:          "Performer",
		DurationSeconds: 45,
		Start:           time.Minute + 30*time.Second,
	}

	seg := newTestSegment(cfg, row)
	graph, err := BuildFilterGraph(seg, cfg)
	if err != nil {
		t.Fatalf("BuildFilterGraph error: %v", err)
	}

	cmd, err := BuildFFmpegCmd(seg, "/tmp/out.mp4", graph, "aresample=48000", cfg)
	if err != nil {
		t.Fatalf("BuildFFmpegCmd error: %v", err)
	}

	includes := [][]string{
		{"-ss", "1:30.000"},
		{"-i", "/tmp/source.mp4"},
		{"-t", "45"},
		{"-vf", graph},
		{"-af", "aresample=48000"},
		{"-c:v", "libx264"},
		{"-preset", "medium"},
		{"-crf", "20"},
		{"-ar", "48000"},
		{"-ac", "2"},
		{"-b:a", "192k"},
		{"-c:a", cfg.Audio.ACodec},
		{"-movflags", "+faststart"},
		{"/tmp/out.mp4"},
	}

	for _, pair := range includes {
		if len(pair) == 1 {
			found := false
			for _, arg := range cmd {
				if arg == pair[0] {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("expected command to include %q\ncommand: %#v", pair[0], cmd)
			}
			continue
		}

		found := false
		for i := 0; i < len(cmd)-1; i++ {
			if cmd[i] == pair[0] && cmd[i+1] == pair[1] {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("expected command to include %q %q\ncommand: %#v", pair[0], pair[1], cmd)
		}
	}
}

func TestSafeFileSlug(t *testing.T) {
	cases := map[string]string{
		"Song Title!":    "song-title",
		"  MIXED_case  ": "mixed-case",
		"Symbols*&^%":    "symbols",
		"":               "",
	}

	for input, expected := range cases {
		if got := safeFileSlug(input); got != expected {
			t.Fatalf("safeFileSlug(%q) = %q; want %q", input, got, expected)
		}
	}
}

func TestGainFromLog(t *testing.T) {
	for log, want := range map[string]float64{
		"  I:         -20.0 LUFS": 6,
		"  I:          -8.5 LUFS": -5.5,
		"  I:         -70.0 LUFS": 0,
	} {
		if got, err := gainFromLog(log, -14); err != nil || got != want {
			t.Fatalf("gainFromLog(%q) = %v, %v; want %v", log, got, err, want)
		}
	}
	if _, err := gainFromLog("nothing measured", -14); err == nil {
		t.Fatal("expected an error when ffmpeg reports no loudness")
	}
}
