package library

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
	"slices"
	"strconv"
	"strings"
	"time"

	"powerhour/internal/config"
)

// MtvarrKeyEnv names the environment variable holding the mtvarr API key.
const MtvarrKeyEnv = "MTVARR_API_KEY"

const (
	mtvarrLookupTimeout = 20 * time.Second
	mtvarrUploadStall   = 2 * time.Minute
	mtvarrPageSize      = 200
)

// Mtvarr is a music video library served by mtvarr. Its files are read from
// the library's share, mounted on this machine.
type Mtvarr struct {
	base   *url.URL
	mount  string
	key    string
	client *http.Client
	stall  time.Duration // an upload fails after this long with no progress
}

// NewMtvarr returns a client for the configured service.
func NewMtvarr(cfg *config.MtvarrConfig, key string) (*Mtvarr, error) {
	if cfg == nil || strings.TrimSpace(cfg.URL) == "" || strings.TrimSpace(cfg.Mount) == "" {
		return nil, errors.New("library mtvarr needs library.mtvarr.url and library.mtvarr.mount in powerhour.yaml")
	}
	base, err := url.Parse(strings.TrimSpace(cfg.URL))
	if err != nil || base.Host == "" || (base.Scheme != "http" && base.Scheme != "https") {
		return nil, fmt.Errorf("library.mtvarr.url %q is not an http address", cfg.URL)
	}
	if strings.TrimSpace(key) == "" {
		return nil, fmt.Errorf("library mtvarr needs its API key in the %s environment variable", MtvarrKeyEnv)
	}
	return &Mtvarr{base: base, mount: filepath.Clean(strings.TrimSpace(cfg.Mount)), key: key, client: &http.Client{}, stall: mtvarrUploadStall}, nil
}

func (m *Mtvarr) Name() string  { return "mtvarr" }
func (m *Mtvarr) Managed() bool { return true }

type mtvarrVideo struct {
	ID        int     `json:"id"`
	Title     string  `json:"title"`
	YouTubeID *string `json:"youtube_id"`
	Version   *string `json:"version"`
	Kind      string  `json:"kind"`
	Year      *int    `json:"year"`
	Artist    struct {
		Name string `json:"name"`
	} `json:"artist"`
	File *struct {
		RelativePath string   `json:"relative_path"`
		Size         int64    `json:"size"`
		Duration     *float64 `json:"duration_seconds"`
	} `json:"file"`
}

// video converts the API's shape, refusing a path that would leave the mount.
func (m *Mtvarr) video(v mtvarrVideo) (Video, error) {
	rel := filepath.FromSlash(v.File.RelativePath)
	if !filepath.IsLocal(rel) {
		return Video{}, fmt.Errorf("mtvarr video %d has a file path outside its library: %q", v.ID, v.File.RelativePath)
	}
	out := Video{
		Ref:       strconv.Itoa(v.ID),
		Name:      Name{Artist: v.Artist.Name, Title: v.Title},
		Path:      filepath.Join(m.mount, rel),
		SizeBytes: v.File.Size,
	}
	if v.File.Duration != nil {
		out.Duration = *v.File.Duration
	}
	return out, nil
}

// Find looks the video up by its YouTube id.
func (m *Mtvarr) Find(ctx context.Context, req Request) (Video, bool, error) {
	if req.VideoID == "" {
		return Video{}, false, nil
	}
	var found []mtvarrVideo
	if err := m.get(ctx, "videos", url.Values{"youtube_id": {req.VideoID}}, &found); err != nil {
		return Video{}, false, err
	}
	for _, v := range found {
		// An older mtvarr ignores the filter and answers with its first page.
		if v.YouTubeID == nil || *v.YouTubeID != req.VideoID {
			return Video{}, false, errors.New("mtvarr answered a lookup by YouTube id with other videos; it needs a version that supports youtube_id")
		}
		if v.File == nil {
			continue
		}
		out, err := m.video(v)
		if err != nil {
			return Video{}, false, err
		}
		info, err := os.Stat(out.Path)
		if err != nil {
			return Video{}, false, fmt.Errorf("mtvarr has %s – %s but it is not at %s; is the library share mounted at %s? (%w)", out.Artist, out.Title, out.Path, m.mount, err)
		}
		out.SizeBytes = info.Size()
		return out, true, nil
	}
	return Video{}, false, nil
}

// Candidates lists files with the same artist and title and no YouTube id. It
// reads the whole catalog, because mtvarr's search is literal and would not
// find "Guns N' Roses" for "Guns N Roses".
func (m *Mtvarr) Candidates(ctx context.Context, req Request) ([]Video, error) {
	if _, ok := firstComplete(req.Names); !ok {
		return nil, nil
	}
	var out []Video
	for offset := 0; ; offset += mtvarrPageSize {
		var page []mtvarrVideo
		q := url.Values{"has_file": {"true"}, "sort": {"id"}, "limit": {strconv.Itoa(mtvarrPageSize)}, "offset": {strconv.Itoa(offset)}}
		if err := m.get(ctx, "videos", q, &page); err != nil {
			return nil, err
		}
		for _, v := range page {
			held := Name{Artist: v.Artist.Name, Title: v.Title}
			if v.File == nil || v.YouTubeID != nil || !slices.ContainsFunc(req.Names, held.matches) {
				continue
			}
			video, err := m.video(v)
			if err != nil {
				return nil, err
			}
			out = append(out, video)
		}
		if len(page) < mtvarrPageSize {
			return out, nil
		}
	}
}

// Link stores the YouTube id on an mtvarr video.
func (m *Mtvarr) Link(ctx context.Context, ref, videoID string) error {
	body, err := json.Marshal(map[string]string{"youtube_id": videoID})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, mtvarrLookupTimeout)
	defer cancel()
	return m.do(ctx, http.MethodPatch, "videos/"+url.PathEscape(ref), nil, strings.NewReader(string(body)), int64(len(body)), "application/json", nil)
}

// mtvarrUnsorted is the kind mtvarr gives a video nobody has categorized.
const mtvarrUnsorted = "other"

// Describe fills in version, kind and year. mtvarr puts the first and last in
// the file's name, so the video's path can change. The kind of a video just
// uploaded is only mtvarr's guess from its name, so the plan's replaces it.
func (m *Mtvarr) Describe(ctx context.Context, v Video, d Details) (Video, error) {
	if d == (Details{}) {
		return v, nil
	}
	path := "videos/" + url.PathEscape(v.Ref)
	var held mtvarrVideo
	if err := m.get(ctx, path, nil, &held); err != nil {
		return Video{}, err
	}
	changes := map[string]any{}
	if d.Version != "" && held.Version == nil {
		changes["version"] = d.Version
	}
	if d.Kind != "" && d.Kind != held.Kind && (v.New || held.Kind == mtvarrUnsorted) {
		changes["kind"] = d.Kind
	}
	if d.Year != 0 && held.Year == nil {
		changes["year"] = d.Year
	}
	if len(changes) == 0 {
		return v, nil
	}
	body, err := json.Marshal(changes)
	if err != nil {
		return Video{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, mtvarrLookupTimeout)
	defer cancel()
	var changed mtvarrVideo
	if err := m.do(ctx, http.MethodPatch, path, nil, strings.NewReader(string(body)), int64(len(body)), "application/json", &changed); err != nil {
		return Video{}, fmt.Errorf("categorize in mtvarr: %w", err)
	}
	if changed.File == nil {
		return Video{}, fmt.Errorf("mtvarr video %s has no file", v.Ref)
	}
	out, err := m.video(changed)
	if err != nil {
		return Video{}, err
	}
	out.SizeBytes = v.SizeBytes
	return out, nil
}

// Add uploads the download. mtvarr names and files it.
func (m *Mtvarr) Add(ctx context.Context, path string, req Request) (Video, error) {
	name, ok := firstComplete(req.Names)
	if !ok {
		return Video{}, errors.New("mtvarr needs an artist and a title to file a video; fill in both on the plan row")
	}
	f, err := os.Open(path)
	if err != nil {
		return Video{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return Video{}, err
	}
	q := url.Values{
		"youtube_id": {req.VideoID}, "artist": {name.Artist}, "title": {name.Title},
		"ext": {strings.TrimPrefix(filepath.Ext(path), ".")},
	}
	// Two cuts of one song share a file name unless the version is known here.
	if req.Details.Version != "" {
		q.Set("version", req.Details.Version)
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	watchdog := time.AfterFunc(m.stall, func() { cancel(fmt.Errorf("no progress for %s", m.stall)) })
	defer watchdog.Stop()
	body := progressReader{f, func() { watchdog.Reset(m.stall) }}
	var created mtvarrVideo
	if err := m.do(ctx, http.MethodPost, "videos/upload", q, body, info.Size(), "application/octet-stream", &created); err != nil {
		if errors.Is(err, errMtvarrConflict) {
			// Another machine may have stored this video since the lookup.
			if held, ok, findErr := m.Find(ctx, req); findErr == nil && ok {
				return held, nil
			}
		}
		return Video{}, fmt.Errorf("upload to mtvarr: %w", err)
	}
	if created.File == nil {
		return Video{}, errors.New("mtvarr accepted the upload but reports no file")
	}
	video, err := m.video(created)
	if err != nil {
		return Video{}, err
	}
	stored, err := os.Stat(video.Path)
	if err != nil {
		return Video{}, fmt.Errorf("uploaded to mtvarr, but the file is not at %s; is the library share mounted at %s? (%w)", video.Path, m.mount, err)
	}
	if stored.Size() != info.Size() {
		return Video{}, fmt.Errorf("uploaded to mtvarr, but %s is %d bytes and the download is %d", video.Path, stored.Size(), info.Size())
	}
	video.SizeBytes = stored.Size()
	video.New = true
	return video, nil
}

// Check reports whether the service answers with this key and the share is
// mounted.
func (m *Mtvarr) Check(ctx context.Context) error {
	var page []mtvarrVideo
	if err := m.get(ctx, "videos", url.Values{"limit": {"1"}}, &page); err != nil {
		return err
	}
	if info, err := os.Stat(m.mount); err != nil || !info.IsDir() {
		return fmt.Errorf("the library share is not mounted at %s", m.mount)
	}
	return nil
}

func firstComplete(names []Name) (Name, bool) {
	for _, n := range names {
		if strings.TrimSpace(n.Artist) != "" && strings.TrimSpace(n.Title) != "" {
			return n, true
		}
	}
	return Name{}, false
}

func (m *Mtvarr) get(ctx context.Context, path string, q url.Values, into any) error {
	ctx, cancel := context.WithTimeout(ctx, mtvarrLookupTimeout)
	defer cancel()
	return m.do(ctx, http.MethodGet, path, q, nil, 0, "", into)
}

func (m *Mtvarr) do(ctx context.Context, method, path string, q url.Values, body io.Reader, size int64, contentType string, into any) error {
	u := m.base.JoinPath(path)
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return err
	}
	req.Header.Set("X-Api-Key", m.key)
	if body != nil {
		req.ContentLength = size
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := m.client.Do(req)
	if err != nil {
		if cause := context.Cause(ctx); cause != nil {
			err = cause
		}
		return fmt.Errorf("mtvarr did not answer: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return mtvarrStatusError(resp)
	}
	if into == nil {
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(into); err != nil {
		return fmt.Errorf("read mtvarr's answer: %w", err)
	}
	return nil
}

// progressReader calls moved each time bytes are read.
type progressReader struct {
	io.Reader
	moved func()
}

func (r progressReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if n > 0 {
		r.moved()
	}
	return n, err
}

var errMtvarrConflict = errors.New("conflict")

func mtvarrStatusError(resp *http.Response) error {
	if resp.StatusCode == http.StatusUnauthorized {
		return fmt.Errorf("mtvarr refused the API key in %s", MtvarrKeyEnv)
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var payload struct {
		Detail any `json:"detail"`
	}
	if json.Unmarshal(raw, &payload) == nil && payload.Detail != nil {
		if resp.StatusCode == http.StatusConflict {
			return fmt.Errorf("mtvarr: %v (%w)", payload.Detail, errMtvarrConflict)
		}
		return fmt.Errorf("mtvarr: %v (%s)", payload.Detail, resp.Status)
	}
	return fmt.Errorf("mtvarr answered %s", resp.Status)
}
