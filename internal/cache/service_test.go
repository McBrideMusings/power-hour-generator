package cache

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"powerhour/internal/paths"
	"powerhour/internal/tools"
	"powerhour/pkg/csvplan"
)

type fakeRunner struct {
	downloadCalls    int
	probeCalls       int
	lastDownloadArgs []string
}

func (f *fakeRunner) Run(_ context.Context, command string, args []string, opts RunOptions) (RunResult, error) {
	base := filepath.Base(command)
	switch base {
	case "yt-dlp":
		isIDProbe := false
		for _, arg := range args {
			if arg == "--dump-json" {
				isIDProbe = true
				break
			}
		}
		if isIDProbe {
			output := `{"id":"videoid","extractor_key":"youtube"}`
			return RunResult{Stdout: []byte(output)}, nil
		}

		var template string
		var pathFile string
		for i := 0; i < len(args); i++ {
			switch args[i] {
			case "--output":
				if i+1 < len(args) {
					template = args[i+1]
					i++
				}
			case "--print-to-file":
				if i+2 < len(args) && args[i+1] == "after_move:filepath" {
					pathFile = args[i+2]
					i += 2
				}
			}
		}
		if template == "" || pathFile == "" {
			return RunResult{}, fmt.Errorf("fake runner: missing expected args")
		}
		target := strings.ReplaceAll(template, "%(id)s", "videoid")
		target = strings.ReplaceAll(target, "%(title)s", "Video_Title")
		target = strings.ReplaceAll(target, "%(artist)s", "Artist")
		target = strings.Replace(target, ".%(ext)s", ".mp4", 1)
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return RunResult{}, err
		}
		if err := os.WriteFile(target, []byte("media"), 0o644); err != nil {
			return RunResult{}, err
		}
		if err := os.WriteFile(pathFile, []byte(target), 0o644); err != nil {
			return RunResult{}, err
		}
		if opts.Stdout != nil {
			_, _ = opts.Stdout.Write([]byte("downloaded\n"))
		}
		f.downloadCalls++
		f.lastDownloadArgs = append([]string(nil), args...)
		return RunResult{Stdout: []byte("downloaded\n")}, nil
	case "ffprobe":
		output := `{"format":{"format_name":"mp4","format_long_name":"MPEG","duration":"10.0"},"streams":[]}`
		if opts.Stdout != nil {
			_, _ = opts.Stdout.Write([]byte(output))
		}
		if opts.Stderr != nil {
			_, _ = opts.Stderr.Write([]byte{})
		}
		f.probeCalls++
		return RunResult{Stdout: []byte(output)}, nil
	default:
		return RunResult{}, fmt.Errorf("fake runner: unexpected command %s", base)
	}
}

type fakeRunnerWithMetadata struct {
	fakeRunner
	idProbe string
}

func (f *fakeRunnerWithMetadata) Run(ctx context.Context, command string, args []string, opts RunOptions) (RunResult, error) {
	for _, arg := range args {
		if arg == "--dump-json" && strings.TrimSpace(f.idProbe) != "" {
			return RunResult{Stdout: []byte(f.idProbe)}, nil
		}
	}
	return f.fakeRunner.Run(ctx, command, args, opts)
}

func testPaths(t *testing.T) paths.ProjectPaths {
	t.Helper()
	root := t.TempDir()
	meta := filepath.Join(root, ".powerhour")
	return paths.ProjectPaths{
		Root:        root,
		ConfigFile:  filepath.Join(root, "powerhour.yaml"),
		CSVFile:     filepath.Join(root, "powerhour.csv"),
		CookiesFile: filepath.Join(root, "cookies.txt"),
		MetaDir:     meta,
		CacheDir:    filepath.Join(root, "cache"),
		SegmentsDir: filepath.Join(root, "segments"),
		LogsDir:     filepath.Join(root, "logs"),
		IndexFile:   filepath.Join(meta, "index.json"),
	}
}

func TestServiceResolveDownload(t *testing.T) {
	pp := testPaths(t)
	idx, err := Load(pp)
	if err != nil {
		t.Fatalf("load index: %v", err)
	}

	runner := &fakeRunner{}
	svc := &Service{
		Paths:            pp,
		Logger:           log.New(io.Discard, "", 0),
		Runner:           runner,
		ytDLP:            "yt-dlp",
		ffprobe:          "ffprobe",
		filenameTemplate: "$ID",
	}

	row := csvplan.Row{Index: 1, Title: "Example", Link: "https://example.com/video"}
	res, err := svc.Resolve(context.Background(), idx, row, ResolveOptions{})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if res.Status != ResolveStatusDownloaded {
		t.Fatalf("expected status downloaded, got %s", res.Status)
	}
	if res.Entry.CachedPath == "" {
		t.Fatalf("expected cached path")
	}
	if _, err := os.Stat(res.Entry.CachedPath); err != nil {
		t.Fatalf("cached file missing: %v", err)
	}
	if filepath.Base(res.Entry.CachedPath) != "videoid.mp4" {
		t.Fatalf("unexpected cache filename: %s", res.Entry.CachedPath)
	}
	if !res.Probed {
		t.Fatalf("expected probe to run")
	}
	if runner.downloadCalls != 1 {
		t.Fatalf("expected 1 download call, got %d", runner.downloadCalls)
	}
	if runner.probeCalls != 1 {
		t.Fatalf("expected 1 probe call, got %d", runner.probeCalls)
	}

	entry, ok := idx.GetByIdentifier(res.Entry.Identifier)
	if !ok {
		t.Fatalf("index missing entry")
	}
	if entry.CachedPath != res.Entry.CachedPath {
		t.Fatalf("index cached path mismatch")
	}
}

func TestNormalizeMetadataAppliesArtistAliasAndTrack(t *testing.T) {
	cfg := NormalizationConfig{
		ArtistAliases: map[string]string{
			aliasKey("ASAPROCKYUPTOWN"): "A$AP Rocky",
		},
	}

	got := NormalizeMetadata(cfg, NormalizationInput{
		Title:    "A$AP Rocky - L$D (Official Video)",
		Track:    "L$D",
		Uploader: "ASAPROCKYUPTOWN",
	})

	if got.Artist != "A$AP Rocky" {
		t.Fatalf("artist = %q, want %q", got.Artist, "A$AP Rocky")
	}
	if got.Title != "L$D" {
		t.Fatalf("title = %q, want %q", got.Title, "L$D")
	}
	if got.Confidence != "high" {
		t.Fatalf("confidence = %q, want high", got.Confidence)
	}
}

func TestServiceResolveStoresNormalizedMetadata(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if err := tools.SaveMetadataNormalizationConfig(tools.MetadataNormalizationConfig{
		ArtistAliases: map[string]string{
			aliasKey("ASAPROCKYUPTOWN"): "A$AP Rocky",
		},
	}); err != nil {
		t.Fatalf("save metadata config: %v", err)
	}

	pp := testPaths(t)
	idx, err := Load(pp)
	if err != nil {
		t.Fatalf("load index: %v", err)
	}

	runner := &fakeRunnerWithMetadata{
		idProbe: `{"id":"videoid","extractor_key":"youtube","title":"A$AP Rocky - L$D (Official Video)","track":"L$D","uploader":"ASAPROCKYUPTOWN","channel":"ASAPROCKYUPTOWN"}`,
	}
	svc := &Service{
		Paths:            pp,
		Logger:           log.New(io.Discard, "", 0),
		Runner:           runner,
		ytDLP:            "yt-dlp",
		ffprobe:          "ffprobe",
		filenameTemplate: "$ID",
	}

	row := csvplan.Row{Index: 1, Link: "https://example.com/video"}
	res, err := svc.Resolve(context.Background(), idx, row, ResolveOptions{})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if res.Entry.Artist != "A$AP Rocky" {
		t.Fatalf("artist = %q, want %q", res.Entry.Artist, "A$AP Rocky")
	}
	if res.Entry.Title != "L$D" {
		t.Fatalf("title = %q, want %q", res.Entry.Title, "L$D")
	}
	if res.Entry.Uploader != "ASAPROCKYUPTOWN" {
		t.Fatalf("uploader = %q", res.Entry.Uploader)
	}
}

func TestServiceResolveNoDownload(t *testing.T) {
	pp := testPaths(t)
	idx, err := Load(pp)
	if err != nil {
		t.Fatalf("load index: %v", err)
	}

	runner := &fakeRunner{}
	svc := &Service{
		Paths:            pp,
		Logger:           log.New(io.Discard, "", 0),
		Runner:           runner,
		ytDLP:            "yt-dlp",
		ffprobe:          "ffprobe",
		filenameTemplate: "$ID",
	}

	row := csvplan.Row{Index: 1, Title: "Example", Link: "https://example.com/video"}
	res, err := svc.Resolve(context.Background(), idx, row, ResolveOptions{NoDownload: true})
	if err != nil {
		t.Fatalf("resolve dry run: %v", err)
	}
	if res.Status != ResolveStatusMissing {
		t.Fatalf("expected missing status, got %s", res.Status)
	}
	if !res.Updated {
		t.Fatal("expected no-download to record metadata change")
	}
	if res.Probed {
		t.Fatal("expected dry run to skip probe")
	}
	if runner.downloadCalls != 0 {
		t.Fatalf("expected no downloads in dry run, got %d", runner.downloadCalls)
	}
	if runner.probeCalls != 0 {
		t.Fatalf("expected no probes in dry run, got %d", runner.probeCalls)
	}
	if _, exists := idx.LookupLink(row.Link); !exists {
		t.Fatal("expected no-download to record link mapping")
	}
	if _, ok := idx.GetByIdentifier(res.Entry.Identifier); ok {
		t.Fatal("expected no-download to avoid writing to index")
	}

	// Local files are never downloaded, so NoDownload has no effect — they
	// resolve as cached by pointing directly at the source file.
	localPath := filepath.Join(pp.Root, "clip.mp4")
	if err := os.WriteFile(localPath, []byte("data"), 0o644); err != nil {
		t.Fatalf("write local file: %v", err)
	}
	localRow := csvplan.Row{Index: 2, Title: "Local", Link: localPath}
	resLocal, err := svc.Resolve(context.Background(), idx, localRow, ResolveOptions{NoDownload: true})
	if err != nil {
		t.Fatalf("resolve dry run local: %v", err)
	}
	if resLocal.Status != ResolveStatusCached {
		t.Fatalf("expected cached status for local file, got %s", resLocal.Status)
	}
	if resLocal.Entry.CachedPath != localPath {
		t.Fatalf("expected CachedPath to point at original file %s, got %s", localPath, resLocal.Entry.CachedPath)
	}
}

func TestServiceResolveDownloadCustomTemplate(t *testing.T) {
	pp := testPaths(t)
	idx, err := Load(pp)
	if err != nil {
		t.Fatalf("load index: %v", err)
	}

	runner := &fakeRunner{}
	svc := &Service{
		Paths:            pp,
		Logger:           log.New(io.Discard, "", 0),
		Runner:           runner,
		ytDLP:            "yt-dlp",
		ffprobe:          "ffprobe",
		filenameTemplate: "$INDEX_$ID",
	}

	row := csvplan.Row{Index: 5, Title: "Example", Link: "https://example.com/video"}
	src, err := svc.resolveSource(context.Background(), idx, row, false)
	if err != nil {
		t.Fatalf("resolve source: %v", err)
	}
	key := HashIdentifier(src.Identifier)
	short := truncateHash(key, 10)
	remoteVals, _ := filenameTemplateValues(row, src, key, short)
	if remoteVals["INDEX"] != "005" {
		t.Fatalf("unexpected index value: %q", remoteVals["INDEX"])
	}
	if result := applyFilenameTemplate("$INDEX_$ID", remoteVals); result != "005_%(id)s" {
		t.Fatalf("unexpected template expansion: %s", result)
	}
	parts := svc.buildFilenameParts(row, src, key)
	if parts.Remote != "005_videoid" {
		t.Fatalf("unexpected remote template: %s", parts.Remote)
	}
	res, err := svc.Resolve(context.Background(), idx, row, ResolveOptions{})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if res.Status != ResolveStatusDownloaded {
		t.Fatalf("expected downloaded status, got %s", res.Status)
	}
	if filepath.Base(res.Entry.CachedPath) != "005_videoid.mp4" {
		t.Fatalf("unexpected cached filename: %s", res.Entry.CachedPath)
	}
}

func TestServiceResolveLocalReuse(t *testing.T) {
	pp := testPaths(t)
	idx, err := Load(pp)
	if err != nil {
		t.Fatalf("load index: %v", err)
	}

	source := filepath.Join(pp.Root, "source.mp4")
	if err := os.WriteFile(source, []byte("data"), 0o644); err != nil {
		t.Fatalf("write source: %v", err)
	}

	runner := &fakeRunner{}
	svc := &Service{
		Paths:   pp,
		Logger:  log.New(io.Discard, "", 0),
		Runner:  runner,
		ytDLP:   "yt-dlp",
		ffprobe: "ffprobe",
	}

	row := csvplan.Row{Index: 2, Title: "Local", Link: source}
	first, err := svc.Resolve(context.Background(), idx, row, ResolveOptions{})
	if err != nil {
		t.Fatalf("first resolve: %v", err)
	}
	if first.Status != ResolveStatusCached {
		t.Fatalf("expected cached status, got %s", first.Status)
	}
	if first.Entry.CachedPath != source {
		t.Fatalf("expected CachedPath to point at original file %s, got %s", source, first.Entry.CachedPath)
	}
	if runner.probeCalls != 1 {
		t.Fatalf("expected probe call on first run, got %d", runner.probeCalls)
	}

	second, err := svc.Resolve(context.Background(), idx, row, ResolveOptions{})
	if err != nil {
		t.Fatalf("second resolve: %v", err)
	}
	if second.Status != ResolveStatusCached {
		t.Fatalf("expected cached status, got %s", second.Status)
	}
	if second.Probed {
		t.Fatalf("did not expect probe on cache hit")
	}
	if runner.probeCalls != 1 {
		t.Fatalf("probe count changed on cache hit: %d", runner.probeCalls)
	}
}

func TestServiceResolveReprobe(t *testing.T) {
	pp := testPaths(t)
	idx, err := Load(pp)
	if err != nil {
		t.Fatalf("load index: %v", err)
	}

	source := filepath.Join(pp.Root, "source.mp4")
	if err := os.WriteFile(source, []byte("data"), 0o644); err != nil {
		t.Fatalf("write source: %v", err)
	}

	runner := &fakeRunner{}
	svc := &Service{
		Paths:   pp,
		Logger:  log.New(io.Discard, "", 0),
		Runner:  runner,
		ytDLP:   "yt-dlp",
		ffprobe: "ffprobe",
	}

	row := csvplan.Row{Index: 3, Title: "Reprobe", Link: source}
	if _, err := svc.Resolve(context.Background(), idx, row, ResolveOptions{}); err != nil {
		t.Fatalf("initial resolve: %v", err)
	}
	if runner.probeCalls != 1 {
		t.Fatalf("expected initial probe call, got %d", runner.probeCalls)
	}

	reprobeRes, err := svc.Resolve(context.Background(), idx, row, ResolveOptions{Reprobe: true})
	if err != nil {
		t.Fatalf("reprobe resolve: %v", err)
	}
	if reprobeRes.Status != ResolveStatusCached {
		t.Fatalf("expected cached status on reprobe, got %s", reprobeRes.Status)
	}
	if !reprobeRes.Probed {
		t.Fatalf("expected reprobe flag")
	}
	if runner.probeCalls != 2 {
		t.Fatalf("expected second probe call, got %d", runner.probeCalls)
	}
}

func TestServiceResolveDownloadWithCookies(t *testing.T) {
	pp := testPaths(t)
	idx, err := Load(pp)
	if err != nil {
		t.Fatalf("load index: %v", err)
	}

	cookiesPath := filepath.Join(pp.Root, "custom_cookies.txt")
	if err := os.WriteFile(cookiesPath, []byte("cookies"), 0o644); err != nil {
		t.Fatalf("write cookies: %v", err)
	}

	runner := &fakeRunner{}
	svc := &Service{
		Paths:       pp,
		Logger:      log.New(io.Discard, "", 0),
		Runner:      runner,
		ytDLP:       "yt-dlp",
		ffprobe:     "ffprobe",
		CookiesPath: cookiesPath,
	}

	row := csvplan.Row{Index: 1, Title: "Example", Link: "https://example.com/video"}
	if _, err := svc.Resolve(context.Background(), idx, row, ResolveOptions{}); err != nil {
		t.Fatalf("resolve: %v", err)
	}

	if !containsCookiesArg(runner.lastDownloadArgs, cookiesPath) {
		t.Fatalf("expected yt-dlp args to include cookies path, got %v", runner.lastDownloadArgs)
	}
}

func containsCookiesArg(args []string, path string) bool {
	for i := 0; i < len(args)-1; i++ {
		if args[i] == "--cookies" && args[i+1] == path {
			return true
		}
	}
	return false
}

func TestServiceResolveDownloadWithProxy(t *testing.T) {
	pp := testPaths(t)
	idx, err := Load(pp)
	if err != nil {
		t.Fatalf("load index: %v", err)
	}

	proxy := "socks5://127.0.0.1:9050"

	runner := &fakeRunner{}
	svc := &Service{
		Paths:      pp,
		Logger:     log.New(io.Discard, "", 0),
		Runner:     runner,
		ytDLP:      "yt-dlp",
		ffprobe:    "ffprobe",
		ytDLPProxy: proxy,
	}

	row := csvplan.Row{Index: 1, Title: "Example", Link: "https://example.com/video"}
	if _, err := svc.Resolve(context.Background(), idx, row, ResolveOptions{}); err != nil {
		t.Fatalf("resolve: %v", err)
	}

	if !containsProxyArg(runner.lastDownloadArgs, proxy) {
		t.Fatalf("expected yt-dlp args to include proxy, got %v", runner.lastDownloadArgs)
	}
}

func TestServiceResolveDownloadWithSourceAddress(t *testing.T) {
	pp := testPaths(t)
	idx, err := Load(pp)
	if err != nil {
		t.Fatalf("load index: %v", err)
	}

	addr := "10.73.182.220"

	runner := &fakeRunner{}
	svc := &Service{
		Paths:           pp,
		Logger:          log.New(io.Discard, "", 0),
		Runner:          runner,
		ytDLP:           "yt-dlp",
		ffprobe:         "ffprobe",
		ytDLPSourceAddr: addr,
	}

	row := csvplan.Row{Index: 1, Title: "Example", Link: "https://example.com/video"}
	if _, err := svc.Resolve(context.Background(), idx, row, ResolveOptions{}); err != nil {
		t.Fatalf("resolve: %v", err)
	}

	if !containsFlagArg(runner.lastDownloadArgs, "--source-address", addr) {
		t.Fatalf("expected yt-dlp args to include --source-address, got %v", runner.lastDownloadArgs)
	}
}

func containsProxyArg(args []string, proxy string) bool {
	return containsFlagArg(args, "--proxy", proxy)
}

func containsFlagArg(args []string, flag, value string) bool {
	for i := 0; i < len(args)-1; i++ {
		if args[i] == flag && args[i+1] == value {
			return true
		}
	}
	return false
}

func TestFetchAsksForMP4(t *testing.T) {
	root := t.TempDir()
	runner := &fakeRunner{}
	var progress strings.Builder
	svc := &Service{Paths: paths.ProjectPaths{CacheDir: root, LogsDir: root}, Logger: noopLogger{}, Runner: runner, Progress: &progress, ytDLP: "yt-dlp"}
	// The fake writes no file, so only the arguments matter here.
	_, _ = svc.fetchURL(context.Background(), csvplan.Row{Index: 1}, "x", sourceInfo{Raw: "https://youtu.be/abcdefghijk"})
	got := strings.Join(runner.lastDownloadArgs, " ")
	for _, want := range []string{"--format-sort vcodec:h264,res,acodec:aac", "--merge-output-format mp4", "--remux-video mp4", "--progress --newline"} {
		if !strings.Contains(got, want) {
			t.Errorf("yt-dlp args lack %q: %s", want, got)
		}
	}
}

func TestDownloadIsNamedAfterTheVideo(t *testing.T) {
	svc := &Service{filenameTemplate: "$VIDEO_TITLE [$ID]"}
	got := svc.buildFilenameParts(csvplan.Row{Index: 1}, sourceInfo{ID: "abcdefghijk", Type: SourceTypeURL, Title: `SNL: 100% "Duet" / $ID`}, "key").Remote
	// $ID stays as yt-dlp's own field, which it fills with the video's id.
	if want := "SNL 100\uff05 Duet ID [%(id)s]"; got != want && got != strings.Replace(want, "%(id)s", "abcdefghijk", 1) {
		t.Errorf("name = %q, want %q", got, want)
	}
}
