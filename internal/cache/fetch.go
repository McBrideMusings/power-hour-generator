package cache

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"powerhour/pkg/csvplan"
)

// ProgressPrefix starts each line written to Service.Progress; the rest of the line is JSON.
const ProgressPrefix = "powerhour-progress "

const (
	downloadProgress = ProgressPrefix + `{"stage":"download","done":%(progress.downloaded_bytes|0)d,"total":%(progress.total_bytes,progress.total_bytes_estimate|0)d,"video":%(info.vcodec)j,"title":%(info.title)j}`
	convertProgress  = ProgressPrefix + `{"stage":"convert","title":%(info.title)j}`
)

type fetchResult struct {
	Path      string
	SizeBytes int64
	ETag      string
	Notes     []string
}

func (s *Service) fetchURL(ctx context.Context, row csvplan.Row, baseName string, src sourceInfo) (fetchResult, error) {
	if err := os.MkdirAll(s.Paths.CacheDir, 0o755); err != nil {
		return fetchResult{}, fmt.Errorf("ensure cache dir: %w", err)
	}
	if err := os.MkdirAll(s.Paths.LogsDir, 0o755); err != nil {
		return fetchResult{}, fmt.Errorf("ensure logs dir: %w", err)
	}

	logPath := filepath.Join(s.Paths.LogsDir, fmt.Sprintf("fetch_%03d.log", row.Index))
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return fetchResult{}, fmt.Errorf("open fetch log: %w", err)
	}
	defer logFile.Close()

	logWriter := s.logWriter(logFile)

	writeProxyBanner(ctx, logWriter, s.ytDLPProxy)
	if s.ytDLPSourceAddr != "" {
		fmt.Fprintf(logWriter, "[powerhour] yt-dlp source address: %s\n", s.ytDLPSourceAddr)
	}

	pathFile, err := os.CreateTemp(s.Paths.LogsDir, "yt-dlp-path-*.txt")
	if err != nil {
		return fetchResult{}, fmt.Errorf("create yt-dlp path temp: %w", err)
	}
	pathFilePath := pathFile.Name()
	pathFile.Close()
	defer os.Remove(pathFilePath)

	template := filepath.Join(s.Paths.CacheDir, baseName+".%(ext)s")

	args := []string{
		"--no-playlist",
		"--force-overwrites",
		// Left alone, yt-dlp takes YouTube's VP9 and Opus and writes .webm.
		"--format-sort", "vcodec:h264,res,acodec:aac",
		"--merge-output-format", "mp4",
		"--remux-video", "mp4",
		"--output", template,
		"--print-to-file", "after_move:filepath", pathFilePath,
	}

	stdout := logWriter
	if s.Progress != nil {
		args = append(args, "--progress", "--newline",
			"--progress-template", "download:"+downloadProgress,
			"--progress-template", "postprocess:"+convertProgress)
		stdout = io.MultiWriter(logWriter, s.Progress)
	} else {
		args = append(args, "--no-progress")
	}

	args = append(args, s.siteArgs()...)
	args = append(args, src.Raw)

	if s.refused.Load() && ExtractYouTubeID(src.Raw) != "" {
		return fetchResult{}, ErrRefused
	}
	s.logf("yt-dlp row=%d source=%s", row.Index, src.Raw)
	res, runErr := s.Runner.Run(ctx, s.ytDLP, args, RunOptions{Stdout: stdout, Stderr: logWriter})
	if runErr != nil {
		if s.noteRefusal(res.Stderr) {
			return fetchResult{}, ErrRefused
		}
		return fetchResult{}, fmt.Errorf("yt-dlp: %w (see %s)", runErr, logPath)
	}

	data, err := os.ReadFile(pathFilePath)
	if err != nil {
		return fetchResult{}, fmt.Errorf("read yt-dlp output file: %w", err)
	}

	targetPath := strings.TrimSpace(string(data))
	if targetPath == "" {
		return fetchResult{}, fmt.Errorf("yt-dlp did not report output path (see %s)", logPath)
	}

	if !filepath.IsAbs(targetPath) {
		targetPath = filepath.Join(s.Paths.CacheDir, targetPath)
	}

	abs, err := filepath.Abs(targetPath)
	if err != nil {
		return fetchResult{}, fmt.Errorf("resolve downloaded path: %w", err)
	}
	targetPath = abs

	rel, err := filepath.Rel(s.Paths.CacheDir, targetPath)
	if err != nil {
		return fetchResult{}, fmt.Errorf("resolve downloaded relative path: %w", err)
	}
	if strings.HasPrefix(rel, "..") {
		return fetchResult{}, fmt.Errorf("downloaded path %q outside cache dir", targetPath)
	}

	info, err := os.Stat(targetPath)
	if err != nil {
		return fetchResult{}, fmt.Errorf("stat downloaded file: %w", err)
	}

	fetched := fetchResult{
		Path:      targetPath,
		SizeBytes: info.Size(),
		Notes:     []string{"downloaded via yt-dlp"},
	}
	return fetched, nil
}

// ErrRefused reports that YouTube has stopped answering this address: it asks
// for a sign-in, or says there were too many requests.
var ErrRefused = errors.New("YouTube is refusing this network address; set another way out in downloads.proxy, or fetch again later")

// noteRefusal recognizes a refusal in yt-dlp's error output. After one, the
// service asks YouTube nothing more, so a long fetch does not send it a
// request for every remaining row.
func (s *Service) noteRefusal(stderr []byte) bool {
	text := string(stderr)
	if !strings.Contains(text, "[youtube") || (!strings.Contains(text, "not a bot") && !strings.Contains(text, "HTTP Error 429")) {
		return false
	}
	s.refused.Store(true)
	return true
}

type proxyLocation struct {
	IP      string `json:"ip"`
	Country string `json:"country"`
	Region  string `json:"region"`
	City    string `json:"city"`
}

var lookupProxyLocation = fetchProxyLocation

// redactProxy returns a proxy string with any inline userinfo (user:pass@)
// stripped, keeping the scheme/host/port so logs stay useful for debugging
// without leaking credentials. Unparsable or host-less input is never
// echoed back verbatim.
func redactProxy(proxy string) string {
	u, err := url.Parse(proxy)
	if err != nil || u.Host == "" {
		return "<redacted>"
	}
	return u.Redacted()
}

func writeProxyBanner(ctx context.Context, w io.Writer, proxy string) {
	if w == nil || strings.TrimSpace(proxy) == "" {
		return
	}

	fmt.Fprintf(w, "[powerhour] yt-dlp proxy: %s\n", redactProxy(proxy))

	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	loc, err := lookupProxyLocation(ctx, proxy)
	if err != nil {
		fmt.Fprintf(w, "[powerhour] proxy lookup failed: %v\n", err)
		return
	}

	descParts := make([]string, 0, 3)
	if loc.City != "" {
		descParts = append(descParts, loc.City)
	}
	if loc.Region != "" {
		descParts = append(descParts, loc.Region)
	}
	if loc.Country != "" {
		descParts = append(descParts, loc.Country)
	}
	desc := strings.Join(descParts, ", ")

	switch {
	case loc.IP != "" && desc != "":
		fmt.Fprintf(w, "[powerhour] proxy exit IP %s (%s)\n", loc.IP, desc)
	case loc.IP != "":
		fmt.Fprintf(w, "[powerhour] proxy exit IP %s\n", loc.IP)
	case desc != "":
		fmt.Fprintf(w, "[powerhour] proxy location %s\n", desc)
	default:
		fmt.Fprintf(w, "[powerhour] proxy location unknown\n")
	}
}

func fetchProxyLocation(ctx context.Context, proxy string) (proxyLocation, error) {
	proxyURL, err := url.Parse(proxy)
	if err != nil {
		return proxyLocation{}, fmt.Errorf("parse proxy url: invalid proxy URL")
	}

	transport := &http.Transport{
		Proxy: http.ProxyURL(proxyURL),
	}

	client := &http.Client{
		Transport: transport,
		Timeout:   5 * time.Second,
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://ipwho.is", nil)
	if err != nil {
		return proxyLocation{}, fmt.Errorf("create proxy lookup request: %w", err)
	}

	resp, err := client.Do(req)
	if err != nil {
		return proxyLocation{}, fmt.Errorf("proxy lookup request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return proxyLocation{}, fmt.Errorf("proxy lookup unexpected status: %s", resp.Status)
	}

	var payload struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
		IP      string `json:"ip"`
		Country string `json:"country"`
		Region  string `json:"region"`
		City    string `json:"city"`
	}

	decoder := json.NewDecoder(resp.Body)
	if err := decoder.Decode(&payload); err != nil {
		return proxyLocation{}, fmt.Errorf("decode proxy lookup response: %w", err)
	}

	if !payload.Success && payload.Message != "" {
		return proxyLocation{}, fmt.Errorf("proxy lookup error: %s", payload.Message)
	}

	loc := proxyLocation{
		IP:      payload.IP,
		Country: payload.Country,
		Region:  payload.Region,
		City:    payload.City,
	}
	return loc, nil
}

func (s *Service) logWriter(base io.Writer) io.Writer {
	if base == nil {
		base = io.Discard
	}
	if s == nil || s.logOutput == nil {
		return base
	}
	if base == s.logOutput {
		return base
	}
	return io.MultiWriter(base, s.logOutput)
}

func TryLinkOrCopy(src, dest string) (bool, error) {
	if err := os.Link(src, dest); err == nil {
		return true, nil
	}
	if err := copyFile(src, dest); err != nil {
		return false, err
	}
	return false, nil
}

func copyFile(src, dest string) error {
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open source: %w", err)
	}
	defer in.Close()

	tmp, err := os.CreateTemp(filepath.Dir(dest), filepath.Base(dest)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp dest: %w", err)
	}

	if _, err := io.Copy(tmp, in); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return fmt.Errorf("copy data: %w", err)
	}

	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return fmt.Errorf("close temp dest: %w", err)
	}

	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		os.Remove(tmp.Name())
		return fmt.Errorf("chmod temp dest: %w", err)
	}

	if err := os.Rename(tmp.Name(), dest); err != nil {
		os.Remove(tmp.Name())
		return fmt.Errorf("rename temp dest: %w", err)
	}
	return nil
}
