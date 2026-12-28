package cache

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"powerhour/internal/config"
	"powerhour/internal/library"
	"powerhour/internal/paths"
	"powerhour/internal/tools"
	"powerhour/pkg/csvplan"
)

type Logger interface {
	Printf(format string, v ...any)
}

type noopLogger struct{}

func (noopLogger) Printf(string, ...any) {}

func (s *Service) logf(format string, v ...any) {
	if s == nil || s.Logger == nil {
		return
	}
	s.Logger.Printf(format, v...)
}

type Service struct {
	Paths       paths.ProjectPaths
	Logger      Logger
	Runner      Runner
	ytDLP       string
	ffprobe     string
	CookiesPath string
	// Progress, when set, receives a download\'s ProgressPrefix lines as they happen.
	Progress         io.Writer
	ytDLPProxy       string
	ytDLPSourceAddr  string
	logOutput        io.Writer
	filenameTemplate string
	config           config.Config
	refused          atomic.Bool // YouTube stopped answering; see ErrRefused
}

type ResolveOptions struct {
	Force      bool
	Reprobe    bool
	NoDownload bool
	Collection string // names the collection whose library holds the video; empty uses the folder
}

type ResolveStatus string

const (
	ResolveStatusCached     ResolveStatus = "cached"
	ResolveStatusDownloaded ResolveStatus = "downloaded"
	ResolveStatusMatched    ResolveStatus = "matched"
	ResolveStatusMissing    ResolveStatus = "missing"
)

type ResolveResult struct {
	Entry      Entry
	Status     ResolveStatus
	Probed     bool
	Updated    bool
	ID         string
	Identifier string
	// Warning is set when the row is usable but its library could not be
	// reached or updated; the next fetch tries again.
	Warning string
	// Pending is set when the row is usable from a local copy while the
	// library holds a possible match nobody has ruled on.
	Pending *library.MatchError

	local Entry // powerhour's own copy, once a managed library has the video
}

type sourceInfo struct {
	Raw        string
	Type       SourceType
	Identifier string
	LocalPath  string
	ID         string
	Extractor  string

	// yt-dlp metadata
	Title       string
	Artist      string
	Album       string
	Track       string
	Uploader    string
	Channel     string
	UploadDate  string
	Description string
	Duration    float64

	// queryErr is why yt-dlp could not describe the video. A library may
	// still hold a video that is gone from its site.
	queryErr error
}

// LocalSourceMissingError is returned when a local file reference doesn't exist.
// This is distinct from other errors because local files aren't "fetched" —
// they're just validated, so a missing local file is a warning, not a failure.
type LocalSourceMissingError struct {
	Path string
}

func (e *LocalSourceMissingError) Error() string {
	return fmt.Sprintf("local source not found: %s", e.Path)
}

type filenameParts struct {
	Remote string
}

var nowFunc = time.Now

func NewService(ctx context.Context, pp paths.ProjectPaths, logger Logger, runner Runner) (*Service, error) {
	return NewServiceWithStatus(ctx, pp, logger, runner, nil)
}

// NewServiceWithStatus is like NewService but accepts a StatusFunc callback
// to report per-tool progress during tool detection and installation.
func NewServiceWithStatus(ctx context.Context, pp paths.ProjectPaths, logger Logger, runner Runner, statusFn tools.StatusFunc) (*Service, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if logger == nil {
		logger = noopLogger{}
	}
	if runner == nil {
		runner = CmdRunner{}
	}
	if err := pp.EnsureMetaDirs(); err != nil {
		return nil, err
	}

	cfg, err := config.Load(pp.ConfigFile)
	if err != nil {
		return nil, err
	}
	pp = paths.ApplyConfig(pp, cfg)
	pp = paths.ApplyLibrary(pp, cfg.LibraryShared(), cfg.LibraryPath())
	if err := os.MkdirAll(pp.CacheDir, 0o755); err != nil {
		return nil, fmt.Errorf("create cache dir: %w", err)
	}
	ctx = tools.WithMinimums(ctx, cfg.ToolMinimums())

	cookiesPath := ""
	if exists, _ := paths.FileExists(pp.CookiesFile); exists {
		cookiesPath = pp.CookiesFile
		logger.Printf("using cookies file: %s", cookiesPath)
	}
	globalCfg := tools.LoadGlobalConfig()
	ytProxy := cfg.ToolProxy("yt-dlp")
	if ytProxy == "" {
		ytProxy = globalCfg.Downloads.Proxy
	}
	ytSourceAddr := cfg.ToolSourceAddress("yt-dlp")
	if ytSourceAddr == "" {
		ytSourceAddr = globalCfg.Downloads.SourceAddress
	}

	toolStatuses, err := tools.EnsureAll(ctx, []string{"yt-dlp", "ffmpeg"}, statusFn)
	if err != nil {
		return nil, err
	}

	ytStatus := toolStatuses["yt-dlp"]
	ytPath := firstNonEmpty(ytStatus.Path, ytStatus.Paths["yt-dlp"])
	if ytPath == "" {
		return nil, errors.New("yt-dlp path not resolved")
	}

	ffStatus := toolStatuses["ffmpeg"]
	ffprobePath := ffStatus.Paths["ffprobe"]
	if ffprobePath == "" {
		return nil, errors.New("ffprobe path not recorded in manifest")
	}

	svc := &Service{
		Paths:            pp,
		Logger:           logger,
		Runner:           runner,
		ytDLP:            ytPath,
		ffprobe:          ffprobePath,
		CookiesPath:      cookiesPath,
		ytDLPProxy:       ytProxy,
		ytDLPSourceAddr:  ytSourceAddr,
		filenameTemplate: cfg.DownloadFilenameTemplate(),
		config:           cfg,
	}
	return svc, nil
}

// QueryRemoteID queries yt-dlp for video metadata without downloading.
func (s *Service) QueryRemoteID(ctx context.Context, link string) (remoteIDInfo, error) {
	return s.queryRemoteID(ctx, link)
}

// RemoteIDInfo exposes the fields of remoteIDInfo for external callers.
type RemoteIDInfo = remoteIDInfo

// ProbeFile runs ffprobe on the given file path and returns probe metadata.
func (s *Service) ProbeFile(ctx context.Context, path string) (*ProbeMetadata, error) {
	row := csvplan.Row{Index: 0}
	return s.probe(ctx, row, path)
}

// SetLogOutput configures a secondary writer for fetch logs.
func (s *Service) SetLogOutput(w io.Writer) {
	if s == nil {
		return
	}
	s.logOutput = w
}

func (s *Service) templateString() string {
	if s == nil {
		return ""
	}
	return strings.TrimSpace(s.filenameTemplate)
}

func (s *Service) Resolve(ctx context.Context, idx *Index, row csvplan.Row, opts ResolveOptions) (ResolveResult, error) {
	if s == nil {
		return ResolveResult{}, errors.New("cache service is nil")
	}
	if idx == nil {
		return ResolveResult{}, errors.New("cache index is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	src, err := s.resolveSource(ctx, idx, row, opts.Force)
	if err != nil {
		var localMissing *LocalSourceMissingError
		if errors.As(err, &localMissing) {
			return ResolveResult{
				Status:     ResolveStatusMissing,
				Identifier: localMissing.Path,
				Entry:      Entry{Source: localMissing.Path, SourceType: SourceTypeLocal},
			}, nil
		}
		return ResolveResult{}, err
	}
	key := HashIdentifier(src.Identifier)

	var (
		linkKeyBefore string
		linkKnown     bool
	)
	if src.Type == SourceTypeURL {
		linkKeyBefore, linkKnown = idx.LookupLink(row.Link)
	}

	existing, ok := idx.GetByIdentifier(src.Identifier)
	now := nowFunc().UTC()
	result := ResolveResult{}
	entry := existing
	entry.Key = key
	entry.Identifier = src.Identifier
	entry.SourceType = src.Type
	entry.Source = sourceDisplayValue(src)
	if src.Type == SourceTypeURL {
		if src.ID != "" {
			entry.ID = src.ID
		}
		if src.Extractor != "" {
			entry.Extractor = src.Extractor
		}
		entry.Links = appendUnique(entry.Links, src.Raw)
		// Populate yt-dlp metadata (prefer artist over uploader, track over title)
		if src.Title != "" {
			entry.Title = src.Title
		}
		if src.Uploader != "" {
			entry.Uploader = src.Uploader
		}
		if src.Channel != "" {
			entry.Channel = src.Channel
		}
		if src.Track != "" {
			entry.Track = src.Track
		}
		if src.Album != "" {
			entry.Album = src.Album
		}
		if src.UploadDate != "" {
			entry.UploadDate = src.UploadDate
		}
		if src.Description != "" {
			entry.Description = src.Description
		}
		normalized := NormalizeMetadata(LoadNormalizationConfig(), NormalizationInput{
			Title:    entry.Title,
			Artist:   firstNonEmpty(src.Artist, existing.Artist),
			Track:    entry.Track,
			Album:    entry.Album,
			Uploader: entry.Uploader,
			Channel:  entry.Channel,
		})
		entry.Title = normalized.Title
		entry.Artist = normalized.Artist
	} else {
		entry.ID = ""
		entry.Extractor = ""
		entry.Links = nil
		entry.Uploader = ""
		entry.Channel = ""
	}
	entry.LastUsedAt = now
	result.Identifier = entry.Identifier
	result.ID = entry.ID

	metaChanged := hasMetadataChanged(existing, entry)

	// Local files are never copied into the cache — CachedPath points directly
	// to the original file on disk. We still record an index entry for probe
	// metadata but skip all cache-dir recovery and matching logic.
	cached := false
	if src.Type == SourceTypeLocal {
		info, statErr := os.Stat(src.LocalPath)
		if statErr != nil {
			return ResolveResult{
				Status:     ResolveStatusMissing,
				Identifier: src.LocalPath,
				Entry:      Entry{Source: src.LocalPath, SourceType: SourceTypeLocal},
			}, nil
		}
		entry.CachedPath = src.LocalPath
		entry.SizeBytes = info.Size()
		if ok && existing.CachedPath == src.LocalPath {
			entry.RetrievedAt = existing.RetrievedAt
			entry.Notes = existing.Notes
			entry.LastProbeAt = existing.LastProbeAt
			entry.Probe = existing.Probe
			result.Status = ResolveStatusCached
		} else {
			entry.RetrievedAt = now
			result.Status = ResolveStatusCached
			result.Updated = true
		}
		cached = true
	}

	if !cached {
		lib, err := s.libraryFor(opts.Collection, src)
		if err != nil {
			return ResolveResult{}, err
		}
		done, err := s.resolveFromLibrary(ctx, idx, row, src, lib, opts, existing, &entry, &result)
		if err != nil {
			return ResolveResult{}, err
		}
		if done {
			cached = result.Status != ResolveStatusDownloaded
		} else {
			result.Status = ResolveStatusMissing
			idx.SetLink(row.Link, src.Identifier)
			if !linkKnown || linkKeyBefore != src.Identifier {
				result.Updated = true
			}
			idx.DeleteEntry(entry.Identifier)
			result.Entry = entry
			return result, nil
		}
	}

	needProbe := entry.CachedPath != "" && (!cached || opts.Reprobe || entry.Probe == nil)
	if needProbe {
		probeMeta, probeErr := s.probe(ctx, row, entry.CachedPath)
		if probeErr != nil {
			return ResolveResult{}, probeErr
		}
		entry.LastProbeAt = now
		entry.Probe = probeMeta
		result.Probed = true
		result.Updated = true
	}

	linkChanged := src.Type == SourceTypeURL && (!linkKnown || linkKeyBefore != src.Identifier)
	if metaChanged || linkChanged {
		result.Updated = true
	}

	if strings.TrimSpace(entry.CachedPath) != "" {
		idx.SetEntry(entry)
		if entry.Library != "" {
			s.supersede(idx, result.local, entry.CachedPath)
		}
	} else {
		idx.DeleteEntry(entry.Identifier)
	}
	if src.Type == SourceTypeURL {
		idx.SetLink(row.Link, src.Identifier)
	}
	result.Entry = entry
	result.ID = entry.ID
	result.Identifier = entry.Identifier
	if result.Status == "" {
		result.Status = ResolveStatusCached
	}
	return result, nil
}

func (s *Service) buildFilenameParts(row csvplan.Row, src sourceInfo, key string) filenameParts {
	template := s.templateString()
	if template == "" {
		template = "$ID"
	}

	shortHash := truncateHash(key, 10)
	fallback := fmt.Sprintf("%03d_%s", row.Index, shortHash)

	remoteValues, _ := filenameTemplateValues(row, src, key, shortHash)

	if id := SanitizeSegment(src.ID); id != "" {
		remoteValues["ID"] = id
		remoteValues["REMOTE_ID"] = id
	}

	remote := cleanupFilename(applyFilenameTemplate(template, remoteValues))
	if remote == "" {
		remote = fallback
	}

	return filenameParts{
		Remote: remote,
	}
}

// ExpectedFilenameBase returns the sanitized base name that should be used for the cached file.
func (s *Service) ExpectedFilenameBase(row csvplan.Row, entry Entry) (string, error) {
	if s == nil {
		return "", errors.New("cache service is nil")
	}
	template := s.templateString()
	if template == "" {
		template = "$ID"
	}

	identifier := strings.TrimSpace(entry.Identifier)
	if identifier == "" {
		identifier = strings.TrimSpace(row.Link)
		if identifier == "" {
			identifier = fmt.Sprintf("row:%03d", row.Index)
		}
	}
	key := HashIdentifier(identifier)
	src := sourceInfoFromEntry(row, entry, identifier)

	shortHash := truncateHash(key, 10)
	remoteVals, localVals := filenameTemplateValues(row, src, key, shortHash)

	var values map[string]string
	switch entry.SourceType {
	case SourceTypeLocal:
		values = localVals
	default:
		values = remoteVals
		if id := resolveRemoteID(src, entry, shortHash); id != "" {
			values["ID"] = SanitizeSegment(id)
		}
	}

	base := cleanupFilename(applyFilenameTemplate(template, values))
	if base == "" {
		base = fmt.Sprintf("%03d_%s", row.Index, shortHash)
	}
	return base, nil
}

func (s *Service) resolveSource(ctx context.Context, idx *Index, row csvplan.Row, force bool) (sourceInfo, error) {
	raw := strings.TrimSpace(row.Link)
	if raw == "" {
		return sourceInfo{}, fmt.Errorf("row %d missing link", row.Index)
	}

	if looksLikeURL(raw) {
		info, err := s.resolveRemoteSource(ctx, idx, raw, force)
		if err != nil {
			return sourceInfo{}, err
		}
		info.Raw = raw
		info.Type = SourceTypeURL
		return info, nil
	}

	path := raw
	if !filepath.IsAbs(path) {
		path = filepath.Join(s.Paths.Root, raw)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return sourceInfo{}, fmt.Errorf("resolve path %q: %w", raw, err)
	}
	if _, err := os.Stat(abs); err != nil {
		return sourceInfo{}, &LocalSourceMissingError{Path: abs}
	}
	return sourceInfo{
		Raw:        raw,
		Type:       SourceTypeLocal,
		Identifier: abs,
		LocalPath:  abs,
	}, nil
}

func (s *Service) resolveRemoteSource(ctx context.Context, idx *Index, link string, force bool) (sourceInfo, error) {
	var known sourceInfo
	if existing, ok := idx.LookupLink(link); ok && strings.TrimSpace(existing) != "" && !force {
		known.Identifier = existing
		known.Extractor, known.ID = splitCanonicalIdentifier(existing)
		if entry, ok := idx.GetByIdentifier(existing); ok && fileExists(entry.CachedPath) {
			return known, nil
		}
		// The title and artist are not known, or the file is gone and a new one
		// is named after the video; ask for them.
	}

	info, err := s.queryRemoteID(ctx, link)
	if err != nil {
		if known.Identifier != "" {
			return known, nil
		}
		id := ExtractYouTubeID(link)
		if id == "" {
			return sourceInfo{}, err
		}
		return sourceInfo{Identifier: CanonicalRemoteIdentifier(link, "youtube", id), ID: id, Extractor: "youtube", queryErr: err}, nil
	}

	identifier := CanonicalRemoteIdentifier(link, info.Extractor, info.ID)
	return sourceInfo{
		Identifier:  identifier,
		ID:          strings.TrimSpace(info.ID),
		Extractor:   strings.TrimSpace(info.Extractor),
		Title:       info.Title,
		Artist:      info.Artist,
		Album:       info.Album,
		Track:       info.Track,
		Uploader:    info.Uploader,
		Channel:     info.Channel,
		UploadDate:  info.UploadDate,
		Description: info.Description,
		Duration:    info.Duration,
	}, nil
}

type remoteIDInfo struct {
	Duration    float64
	ID          string
	Extractor   string
	Title       string
	Artist      string
	Album       string
	Track       string
	Uploader    string
	Channel     string
	UploadDate  string
	Description string
}

// siteArgs is what every yt-dlp request carries: the sign-in, the way out to the network, and leave to run the
// scripts YouTube asks a browser to solve. yt-dlp skips a runtime that is not installed.
func (s *Service) siteArgs() []string {
	args := []string{"--js-runtimes", "deno", "--js-runtimes", "node", "--js-runtimes", "bun"}
	if s.CookiesPath != "" {
		args = append(args, "--cookies", s.CookiesPath)
	}
	if s.ytDLPProxy != "" {
		args = append(args, "--proxy", s.ytDLPProxy)
	}
	if s.ytDLPSourceAddr != "" {
		args = append(args, "--source-address", s.ytDLPSourceAddr)
	}
	return args
}

func (s *Service) queryRemoteID(ctx context.Context, link string) (remoteIDInfo, error) {
	if s == nil {
		return remoteIDInfo{}, errors.New("cache service is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	args := []string{
		"--no-playlist",
		"--no-progress",
		"--skip-download",
		"--dump-json",
		"--no-warnings",
		"--no-color",
	}
	args = append(args, s.siteArgs()...)
	args = append(args, link)

	if s.refused.Load() && ExtractYouTubeID(link) != "" {
		return remoteIDInfo{}, ErrRefused
	}
	res, err := s.Runner.Run(ctx, s.ytDLP, args, RunOptions{Dir: s.Paths.Root})
	if err != nil {
		if s.noteRefusal(res.Stderr) {
			return remoteIDInfo{}, ErrRefused
		}
		if stderr := bytes.TrimSpace(res.Stderr); len(stderr) > 0 {
			return remoteIDInfo{}, fmt.Errorf("yt-dlp id probe: %w: %s", err, stderr)
		}
		return remoteIDInfo{}, fmt.Errorf("yt-dlp id probe: %w", err)
	}

	raw := bytes.TrimSpace(res.Stdout)
	if len(raw) == 0 {
		return remoteIDInfo{}, errors.New("yt-dlp id probe returned empty output")
	}

	var payload struct {
		ID           string  `json:"id"`
		Extractor    string  `json:"extractor_key"`
		ExtractorAlt string  `json:"extractor"`
		Title        string  `json:"title"`
		Artist       string  `json:"artist"`
		Track        string  `json:"track"`
		Album        string  `json:"album"`
		Uploader     string  `json:"uploader"`
		Channel      string  `json:"channel"`
		UploadDate   string  `json:"upload_date"`
		Description  string  `json:"description"`
		Duration     float64 `json:"duration"`
	}

	decoder := json.NewDecoder(bytes.NewReader(raw))
	if err := decoder.Decode(&payload); err != nil {
		firstLine := raw
		if idx := bytes.IndexByte(raw, '\n'); idx >= 0 {
			firstLine = raw[:idx]
		}
		if err := json.Unmarshal(firstLine, &payload); err != nil {
			return remoteIDInfo{}, fmt.Errorf("parse yt-dlp id response: %w", err)
		}
	}

	extractor := strings.TrimSpace(payload.Extractor)
	if extractor == "" {
		extractor = strings.TrimSpace(payload.ExtractorAlt)
	}
	extractor = strings.ToLower(extractor)
	if extractor == "" {
		extractor = "unknown"
	}

	desc := strings.TrimSpace(payload.Description)
	if len(desc) > 500 {
		desc = desc[:500]
	}

	return remoteIDInfo{
		ID:          strings.TrimSpace(payload.ID),
		Extractor:   extractor,
		Title:       strings.TrimSpace(payload.Title),
		Artist:      strings.TrimSpace(payload.Artist),
		Album:       strings.TrimSpace(payload.Album),
		Track:       strings.TrimSpace(payload.Track),
		Uploader:    strings.TrimSpace(payload.Uploader),
		Channel:     strings.TrimSpace(payload.Channel),
		UploadDate:  strings.TrimSpace(payload.UploadDate),
		Description: desc,
		Duration:    payload.Duration,
	}, nil
}

func CanonicalRemoteIdentifier(link, extractor, id string) string {
	id = strings.TrimSpace(id)
	extractor = strings.TrimSpace(extractor)
	if extractor == "" {
		extractor = "unknown"
	}
	if id != "" {
		return fmt.Sprintf("%s:%s", extractor, id)
	}
	return fmt.Sprintf("urlhash:%s", HashIdentifier(link))
}

func splitCanonicalIdentifier(identifier string) (string, string) {
	identifier = strings.TrimSpace(identifier)
	if identifier == "" {
		return "", ""
	}
	parts := strings.SplitN(identifier, ":", 2)
	if len(parts) == 2 {
		return strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
	}
	return "", identifier
}

func sourceInfoFromEntry(row csvplan.Row, entry Entry, identifier string) sourceInfo {
	raw := strings.TrimSpace(row.Link)
	if raw == "" {
		raw = strings.TrimSpace(entry.Source)
	}
	info := sourceInfo{
		Raw:        raw,
		Type:       entry.SourceType,
		Identifier: identifier,
		ID:         strings.TrimSpace(entry.ID),
		Extractor:  strings.TrimSpace(entry.Extractor),
	}
	if entry.SourceType == SourceTypeLocal {
		path := strings.TrimSpace(entry.Source)
		if path == "" {
			path = identifier
		}
		info.LocalPath = path
	}
	return info
}

func sourceDisplayValue(src sourceInfo) string {
	if src.Type == SourceTypeLocal {
		if src.LocalPath != "" {
			return src.LocalPath
		}
	}
	return src.Raw
}

func appendUnique(values []string, candidate string) []string {
	candidate = strings.TrimSpace(candidate)
	if candidate == "" {
		return values
	}
	for _, existing := range values {
		if strings.EqualFold(strings.TrimSpace(existing), candidate) {
			return values
		}
	}
	return append(values, candidate)
}

func hasMetadataChanged(existing, updated Entry) bool {
	if strings.TrimSpace(existing.Identifier) != strings.TrimSpace(updated.Identifier) {
		return true
	}
	if existing.SourceType != updated.SourceType {
		return true
	}
	if strings.TrimSpace(existing.Source) != strings.TrimSpace(updated.Source) {
		return true
	}
	if strings.TrimSpace(existing.ID) != strings.TrimSpace(updated.ID) {
		return true
	}
	if strings.TrimSpace(existing.Extractor) != strings.TrimSpace(updated.Extractor) {
		return true
	}
	if strings.TrimSpace(existing.Uploader) != strings.TrimSpace(updated.Uploader) {
		return true
	}
	if strings.TrimSpace(existing.Channel) != strings.TrimSpace(updated.Channel) {
		return true
	}
	if strings.TrimSpace(existing.Title) != strings.TrimSpace(updated.Title) {
		return true
	}
	if strings.TrimSpace(existing.Artist) != strings.TrimSpace(updated.Artist) {
		return true
	}
	if strings.TrimSpace(existing.Track) != strings.TrimSpace(updated.Track) {
		return true
	}
	if strings.TrimSpace(existing.Album) != strings.TrimSpace(updated.Album) {
		return true
	}
	if len(existing.Links) != len(updated.Links) {
		return true
	}
	for i := range existing.Links {
		if strings.TrimSpace(existing.Links[i]) != strings.TrimSpace(updated.Links[i]) {
			return true
		}
	}
	return false
}

// resolveFromLibrary points entry at a file for a URL source: the indexed
// file, the library's, or a new download. It reports false when there is none
// and downloading is off.
func (s *Service) resolveFromLibrary(ctx context.Context, idx *Index, row csvplan.Row, src sourceInfo, lib library.Library, opts ResolveOptions, existing Entry, entry *Entry, result *ResolveResult) (bool, error) {
	now := entry.LastUsedAt
	req := s.libraryRequest(row, src, *entry, existing)
	if lib.Managed() {
		req.BaseName = withVideoID(req.BaseName, src.ID)
	}
	settled := !lib.Managed() || existing.Library == lib.Name()

	local := existing.CachedPath != "" && !opts.Force && fileExists(existing.CachedPath)
	if local && settled {
		result.Status = ResolveStatusCached
		return true, nil
	}

	if lib.Managed() {
		var err error
		if req.Details, err = planDetails(row); err != nil {
			return false, err
		}
	}

	// A managed library is asked even under Force: it owns its file, so
	// powerhour cannot replace it with a new download.
	if lib.Managed() || !opts.Force {
		found, ok, err := lib.Find(ctx, req)
		if err == nil && ok && !opts.NoDownload {
			found, err = lib.Describe(ctx, found, req.Details)
		}
		switch {
		case err != nil && !local:
			return false, err
		case err != nil:
			result.Status = ResolveStatusCached
			result.Warning = err.Error()
			return true, nil
		case ok:
			entry.CachedPath = found.Path
			entry.SizeBytes = found.SizeBytes
			entry.Library = ""
			result.Status = ResolveStatusMatched
			result.Updated = true
			if lib.Managed() {
				entry.Library = lib.Name()
				result.local = existing
			}
			switch {
			case found.Relocated:
				entry.Notes = appendUnique(existing.Notes, "recovered stale cached_path")
				result.Status = ResolveStatusCached
			case lib.Managed() && existing.Library == lib.Name():
				result.Status = ResolveStatusCached
			default:
				entry.RetrievedAt = now
				entry.Probe = nil
				entry.Notes = appendUnique(entry.Notes, "matched existing file in "+lib.Name())
			}
			return true, nil
		}
	}

	if lib.Managed() {
		pending, err := undecidedMatch(ctx, idx, lib, req)
		switch {
		case err != nil && !local:
			return false, err
		case err != nil:
			result.Status = ResolveStatusCached
			result.Warning = err.Error()
			return true, nil
		case pending != nil && !local:
			return false, pending
		case pending != nil:
			result.Status = ResolveStatusCached
			result.Pending = pending
			return true, nil
		}
		if !local && !opts.Force {
			// A download that never reached the library is still in the folder.
			if left, ok, err := library.NewFolder(s.Paths.CacheDir).Find(ctx, req); err != nil {
				return false, err
			} else if ok {
				entry.CachedPath, entry.SizeBytes, entry.Library = left.Path, left.SizeBytes, ""
				entry.RetrievedAt, entry.Probe = now, nil
				result.Updated = true
				local = true
			}
		}
	}

	if local {
		result.Status = ResolveStatusCached
	} else {
		if src.queryErr != nil {
			return false, src.queryErr
		}
		if opts.NoDownload {
			return false, nil
		}
		names := s.buildFilenameParts(row, src, entry.Key)
		if lib.Managed() {
			names.Remote = withVideoID(names.Remote, src.ID)
		}
		fetched, err := s.fetchURL(ctx, row, names.Remote, src)
		if err != nil {
			return false, err
		}
		entry.CachedPath = fetched.Path
		entry.SizeBytes = fetched.SizeBytes
		entry.ETag = fetched.ETag
		entry.RetrievedAt = now
		entry.Notes = fetched.Notes
		entry.Library = ""
		result.Status = ResolveStatusDownloaded
		result.Updated = true
	}

	if lib.Managed() && !opts.NoDownload {
		result.local = *entry
		if err := s.storeInLibrary(ctx, lib, req, entry); err != nil {
			result.Warning = err.Error()
		}
		result.Updated = true
	}
	return true, nil
}

func looksLikeURL(value string) bool {
	parsed, err := url.Parse(value)
	if err != nil {
		return false
	}
	if parsed.Scheme == "http" || parsed.Scheme == "https" {
		return true
	}
	return false
}

func filenameTemplateValues(row csvplan.Row, src sourceInfo, key, shortHash string) (map[string]string, map[string]string) {
	duration := ""
	if row.DurationSeconds > 0 {
		duration = csvplan.FormatDuration(row.DurationSeconds)
	}

	indexPadded := fmt.Sprintf("%03d", row.Index)
	indexRaw := strconv.Itoa(row.Index)

	title := SanitizeSegment(row.Title)
	artist := SanitizeSegment(row.Artist)
	name := SanitizeSegment(row.Name)
	start := SanitizeSegment(row.StartRaw)

	host := ""
	if src.Type == SourceTypeURL {
		if parsed, err := url.Parse(src.Raw); err == nil {
			host = parsed.Hostname()
		}
	}

	sourceID := SanitizeSegment(src.Identifier)
	canonicalID := sourceID
	if canonicalID == "" {
		canonicalID = SanitizeSegment(key)
	}

	common := map[string]string{
		"INDEX":         indexPadded,
		"INDEX_PAD3":    indexPadded,
		"INDEX_RAW":     indexRaw,
		"HASH":          key,
		"HASH10":        shortHash,
		"KEY":           key,
		"KEY10":         shortHash,
		"TITLE":         title,
		"ARTIST":        artist,
		"NAME":          name,
		"START":         start,
		"DURATION":      duration,
		"SOURCE_HOST":   SanitizeSegment(host),
		"SOURCE_ID":     sourceID,
		"ROW_ID":        indexRaw,
		"PLAN_TITLE":    title,
		"PLAN_ARTIST":   artist,
		"PLAN_NAME":     name,
		"PLAN_START":    start,
		"PLAN_DURATION": duration,
		"VIDEO_TITLE":   videoTitle(src.Title),
	}
	common["CANONICAL_ID"] = canonicalID

	if remoteID := SanitizeSegment(src.ID); remoteID != "" {
		common["REMOTE_ID"] = remoteID
	}
	if extractor := SanitizeSegment(src.Extractor); extractor != "" {
		common["SOURCE_EXTRACTOR"] = extractor
	}

	remote := cloneTemplateValues(common)
	remote["ID"] = "%(id)s"
	if remoteID := SanitizeSegment(src.ID); remoteID != "" {
		remote["REMOTE_ID"] = remoteID
	}

	local := cloneTemplateValues(common)
	localID := localIdentifier(src, shortHash)
	local["ID"] = localID

	return remote, local
}

func cloneTemplateValues(src map[string]string) map[string]string {
	dst := make(map[string]string, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func localIdentifier(src sourceInfo, shortHash string) string {
	if src.Type == SourceTypeLocal {
		base := filepath.Base(src.LocalPath)
		ext := filepath.Ext(base)
		name := strings.TrimSuffix(base, ext)
		if seg := SanitizeSegment(name); seg != "" {
			return seg
		}
	}
	if seg := SanitizeSegment(shortHash); seg != "" {
		return seg
	}
	return "source"
}

func resolveRemoteID(src sourceInfo, entry Entry, shortHash string) string {
	if src.Type != SourceTypeURL {
		return ""
	}

	if id := strings.TrimSpace(src.ID); id != "" {
		return id
	}
	if id := strings.TrimSpace(entry.ID); id != "" {
		return id
	}

	if _, id := splitCanonicalIdentifier(src.Identifier); strings.TrimSpace(id) != "" {
		return strings.TrimSpace(id)
	}

	if id := ExtractYouTubeID(src.Raw); id != "" {
		return id
	}
	if id := ExtractYouTubeID(entry.Source); id != "" {
		return id
	}
	for _, link := range entry.Links {
		if id := ExtractYouTubeID(link); id != "" {
			return id
		}
	}

	if entry.CachedPath != "" {
		base := strings.TrimSuffix(filepath.Base(entry.CachedPath), filepath.Ext(entry.CachedPath))
		if seg := SanitizeSegment(base); seg != "" {
			return seg
		}
	}

	return shortHash
}

func ExtractYouTubeID(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}

	host := strings.ToLower(u.Hostname())
	switch host {
	case "www.youtube.com", "youtube.com", "m.youtube.com", "music.youtube.com":
		if v := strings.TrimSpace(u.Query().Get("v")); v != "" {
			return v
		}
		// handle /shorts/<id> or /embed/<id> etc
		parts := strings.Split(strings.Trim(u.Path, "/"), "/")
		if len(parts) >= 2 {
			switch parts[0] {
			case "embed", "v", "shorts":
				return parts[1]
			}
		}
	case "youtu.be":
		segments := strings.Split(strings.Trim(u.Path, "/"), "/")
		if len(segments) > 0 && segments[0] != "" {
			return segments[0]
		}
	}
	return ""
}

func applyFilenameTemplate(template string, values map[string]string) string {
	var builder strings.Builder
	for i := 0; i < len(template); {
		ch := template[i]
		if ch != '$' {
			builder.WriteByte(ch)
			i++
			continue
		}

		if i+1 < len(template) && template[i+1] == '$' {
			builder.WriteByte('$')
			i += 2
			continue
		}

		j := i + 1
		for j < len(template) {
			c := template[j]
			switch {
			case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9':
				j++
				continue
			case c == '_':
				if j+1 < len(template) {
					next := template[j+1]
					if (next >= 'A' && next <= 'Z') || (next >= 'a' && next <= 'z') || (next >= '0' && next <= '9') {
						j++
						continue
					}
				}
				fallthrough
			default:
				break
			}
			break
		}

		if j == i+1 {
			builder.WriteByte('$')
			i++
			continue
		}

		token := template[i+1 : j]
		if val, ok := values[token]; ok {
			builder.WriteString(val)
		}
		i = j
	}
	return builder.String()
}

func cleanupFilename(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	value = strings.ReplaceAll(value, "/", "_")
	value = strings.ReplaceAll(value, "\\", "_")
	value = strings.ReplaceAll(value, ":", "_")
	for strings.Contains(value, "__") {
		value = strings.ReplaceAll(value, "__", "_")
	}
	value = strings.Trim(value, " .-")
	return value
}

func SanitizeSegment(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	var builder strings.Builder
	lastUnderscore := false
	for _, r := range value {
		switch {
		case r >= 'a' && r <= 'z':
			builder.WriteRune(r)
			lastUnderscore = false
		case r >= 'A' && r <= 'Z':
			builder.WriteRune(r)
			lastUnderscore = false
		case r >= '0' && r <= '9':
			builder.WriteRune(r)
			lastUnderscore = false
		case r == '-' || r == '.':
			builder.WriteRune(r)
			lastUnderscore = false
		default:
			if !lastUnderscore {
				builder.WriteByte('_')
				lastUnderscore = true
			}
		}
	}

	result := builder.String()
	result = strings.Trim(result, ".-")
	if len(result) > 150 {
		result = result[:150]
	}
	return result
}

// videoTitle is a video's own name as a file name: spaces and punctuation stay,
// and only what a file system or a yt-dlp output template would read goes.
func videoTitle(title string) string {
	title = strings.Map(func(r rune) rune {
		switch {
		case r == '%':
			return '％'
		case r < ' ' || strings.ContainsRune(`/\:*?"<>|$`, r):
			return ' '
		}
		return r
	}, title)
	title = strings.Join(strings.Fields(title), " ")
	// A file name holds 255 bytes, and the id and extension need some of them.
	for len(title) > 180 {
		_, size := utf8.DecodeLastRuneInString(title)
		title = title[:len(title)-size]
	}
	return strings.Trim(title, " .-")
}

func truncateHash(value string, n int) string {
	if len(value) <= n {
		return value
	}
	return value[:n]
}

func HashIdentifier(id string) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:])
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func fileExists(path string) bool {
	if path == "" {
		return false
	}
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	return !info.IsDir()
}
