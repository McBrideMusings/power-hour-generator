package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// OverlayEntry specifies a single overlay preset or raw filter for a collection.
type OverlayEntry struct {
	Type    string            `yaml:"type"`
	Options map[string]string `yaml:",inline"`
	Filters []string          `yaml:"filters,omitempty"`
}

// CollectionConfig defines a collection of clips with configurable CSV headers.
type CollectionConfig struct {
	Plan           string         `yaml:"plan"`
	File           string         `yaml:"file,omitempty"`
	Duration       int            `yaml:"duration,omitempty"`
	OutputDir      string         `yaml:"output_dir"`
	Fade           float64        `yaml:"fade,omitempty"`
	FadeIn         float64        `yaml:"fade_in,omitempty"`
	FadeOut        float64        `yaml:"fade_out,omitempty"`
	Overlays       []OverlayEntry `yaml:"overlays,omitempty"`
	LinkHeader     string         `yaml:"link_header"`
	StartHeader    string         `yaml:"start_header"`
	DurationHeader string         `yaml:"duration_header"`
	// Selection controls whether this collection's pool is consumed once
	// ("once", the default — the pool runs out) or cycles ("repeat" —
	// modulo wraparound). A property of the pool itself, not of any one
	// sequence/interleave entry that references it.
	Selection string `yaml:"selection,omitempty"`
	// Library names where this collection's downloaded videos live: "folder"
	// (the default) or "mtvarr".
	Library string `yaml:"library,omitempty"`
	// Sheet is the address of the shared Google Sheet tab this collection's
	// rows come from. Only `powerhour sheet` reads it, and only its `sync`
	// changes the plan.
	Sheet string `yaml:"sheet,omitempty"`
	// Target is how many clips the show wants from this collection, 0 for none said.
	Target int `yaml:"target,omitempty"`
	// Display is a presentational label template for this collection's rows,
	// using the same {token} syntax as overlay text. Any declared column or
	// defaults value is a valid token. Purely presentational — never affects
	// segment hashing or rendering. Empty renders fall back to a cleaned
	// basename of the row's link.
	Display string `yaml:"display,omitempty"`
	// FieldMap describes how yt-dlp metadata fields back this collection's
	// canonical columns. Keys are collection columns ("title", "artist",
	// "link"); values are ordered lists of cache entry fields consulted to
	// fill that column. When unset, DefaultCollectionFieldMap is used.
	FieldMap map[string][]string `yaml:"field_map,omitempty"`
}

// Values for CollectionConfig.Library.
const (
	LibraryFolder = "folder"
	LibraryMtvarr = "mtvarr"
)

// LibraryName returns the normalized library name, "folder" when unset.
func (c CollectionConfig) LibraryName() string {
	if name := strings.ToLower(strings.TrimSpace(c.Library)); name != "" {
		return name
	}
	return LibraryFolder
}

// Selection is the normalized form of CollectionConfig.Selection — whether a
// collection's pool is consumed once or cycles. The yaml field itself stays
// a plain string (validation.go and playback/reconcile.go read it as one);
// this named type exists only where callers (playback.Cycle and its
// callers) need a typed value instead of a bare string.
type Selection string

const (
	// SelectionOnce consumes each pool row exactly once — the pool runs out.
	SelectionOnce Selection = "once"
	// SelectionRepeat cycles the pool with modulo wraparound.
	SelectionRepeat Selection = "repeat"
)

// ParseSelection normalizes a raw selection string (trimmed, lowercased).
// An empty string defaults to SelectionOnce, matching CollectionConfig's own
// applyDefaults; any other value passes through unchanged so a caller can
// still detect and reject an unrecognized selection.
func ParseSelection(s string) Selection {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return SelectionOnce
	}
	return Selection(s)
}

// SelectionValue returns the normalized Selection for this collection.
func (c CollectionConfig) SelectionValue() Selection {
	return ParseSelection(c.Selection)
}

// TimelineConfig defines the playback sequence for the power hour.
type TimelineConfig struct {
	Sequence []SequenceEntry `yaml:"sequence"`
}

// SequenceEntry defines how a single collection or inline file appears in the timeline.
// Exactly one of Collection or File must be set.
type SequenceEntry struct {
	Collection string            `yaml:"collection,omitempty"`
	Slice      string            `yaml:"slice,omitempty"`      // default: start:end; only valid with Collection
	File       string            `yaml:"file,omitempty"`       // inline file path; mutually exclusive with Collection
	Interleave *InterleaveConfig `yaml:"interleave,omitempty"` // only valid with Collection
	Fade       float64           `yaml:"fade,omitempty"`
	FadeIn     float64           `yaml:"fade_in,omitempty"`
	FadeOut    float64           `yaml:"fade_out,omitempty"`
	Project    string            `yaml:"project,omitempty"` // editor project File is exported from
}

// NeedsExport reports whether the entry's editor project was saved after File
// was last written, so File no longer shows what the project holds.
func (e SequenceEntry) NeedsExport(root string) bool {
	modified := func(path string) (time.Time, bool) {
		if !filepath.IsAbs(path) {
			path = filepath.Join(root, path)
		}
		info, err := os.Stat(path)
		if err != nil {
			return time.Time{}, false
		}
		return info.ModTime(), true
	}
	if e.File == "" || e.Project == "" {
		return false
	}
	saved, ok := modified(e.Project)
	exported, found := modified(e.File)
	return ok && found && saved.After(exported)
}

// ResolveFade computes effective fade-in and fade-out durations from the three
// fade fields. fade is a shorthand that splits evenly; individual values
// override the split when set.
func ResolveFade(fade, fadeIn, fadeOut float64) (in, out float64) {
	in, out = fadeIn, fadeOut
	if fade > 0 {
		if in == 0 {
			in = fade / 2
		}
		if out == 0 {
			out = fade / 2
		}
	}
	return
}

// InterleaveConfig describes how to splice a second collection into a sequence entry.
type InterleaveConfig struct {
	Collection string `yaml:"collection"`
	Every      int    `yaml:"every"`
	// Placement controls where interstitials appear relative to the primary clip groups.
	// Valid values: "between" (default), "after", "before", "around".
	//   between - interstitials play between groups, not before the first or after the last
	//   after   - interstitials play after every Nth group, including the last (legacy behavior)
	//   before  - interstitials play before every Nth group, including the first
	//   around  - interstitials play before every group AND after the last primary
	Placement string `yaml:"placement,omitempty"`
}

var allowedVideoPresets = map[string]struct{}{
	"ultrafast": {},
	"superfast": {},
	"veryfast":  {},
	"faster":    {},
	"fast":      {},
	"medium":    {},
	"slow":      {},
	"slower":    {},
	"veryslow":  {},
	"placebo":   {},
}

// EncodingConfig captures concat encoding settings for a project.
// All fields are optional; the concat command merges project overrides >
// global defaults > built-in fallback. Mirrors tools.EncodingDefaults.
type EncodingConfig struct {
	// Video
	VideoCodec   string `yaml:"video_codec,omitempty"`
	Width        int    `yaml:"width,omitempty"`
	Height       int    `yaml:"height,omitempty"`
	FPS          int    `yaml:"fps,omitempty"`
	CRF          int    `yaml:"crf,omitempty"`
	Preset       string `yaml:"preset,omitempty"`
	VideoBitrate string `yaml:"video_bitrate,omitempty"`
	Container    string `yaml:"container,omitempty"`

	// Audio
	AudioCodec   string `yaml:"audio_codec,omitempty"`
	AudioBitrate string `yaml:"audio_bitrate,omitempty"`
	SampleRate   int    `yaml:"sample_rate,omitempty"`
	Channels     int    `yaml:"channels,omitempty"`

	// Loudness normalization
	LoudnormEnabled  *bool    `yaml:"loudnorm_enabled,omitempty"`
	LoudnormLUFS     *float64 `yaml:"loudnorm_lufs,omitempty"`
	LoudnormTruePeak *float64 `yaml:"loudnorm_true_peak_db,omitempty"`
	LoudnormLRA      *float64 `yaml:"loudnorm_lra_db,omitempty"`
}

// Config captures the rendering and overlay configuration for a project.
type Config struct {
	Version         int                         `yaml:"version"`
	Video           VideoConfig                 `yaml:"video"`
	Audio           AudioConfig                 `yaml:"audio"`
	CollectionFiles []string                    `yaml:"collection_files,omitempty"`
	Collections     map[string]CollectionConfig `yaml:"collections"`
	Timeline        TimelineConfig              `yaml:"timeline"`
	Outputs         OutputConfig                `yaml:"outputs"`
	Plan            PlanConfig                  `yaml:"plan"`
	Files           FileOverrides               `yaml:"files"`
	Tools           ToolPins                    `yaml:"tools"`
	Downloads       DownloadsConfig             `yaml:"downloads"`
	Cache           CacheConfig                 `yaml:"cache"`
	Library         LibraryConfig               `yaml:"library"`
	SegmentsBaseDir string                      `yaml:"segments_base_dir"`
	Encoding        EncodingConfig              `yaml:"encoding,omitempty"`
	TUI             TUIConfig                   `yaml:"tui,omitempty"`
}

// TUIConfig controls interactive dashboard behavior.
type TUIConfig struct {
	// AutoRerender re-renders a collection row automatically after an inline
	// edit leaves its segment stale (start_time/duration/overlay inputs
	// changed since the last render).
	AutoRerender bool `yaml:"auto_rerender,omitempty"`
}

// CacheConfig controls how cache metadata is displayed and searched in the TUI.
type CacheConfig struct {
	View  CacheViewConfig  `yaml:"view"`
	Ytdlp CacheYtdlpConfig `yaml:"ytdlp,omitempty"`
}

// CacheViewConfig controls the cache tab's displayed columns. Each entry names
// a yt-dlp cache field to show as its own column, in order.
type CacheViewConfig struct {
	Columns []string `yaml:"columns,omitempty"`
}

// CacheYtdlpConfig controls how cached yt-dlp metadata is searched when the
// user types a query into a collection's add-clip slot.
type CacheYtdlpConfig struct {
	SearchFields []string `yaml:"search_fields,omitempty"`
}

// DefaultCollectionFieldMap returns the fallback cache→collection field
// mapping used when a collection does not declare its own field_map.
func DefaultCollectionFieldMap() map[string][]string {
	return map[string][]string{
		"title":  {"title", "track"},
		"artist": {"artist", "uploader", "channel"},
		"link":   {"source", "links"},
	}
}

// ResolveCollectionFieldMap returns the collection's field map merged over the
// default mapping, so missing keys fall back to the default order.
func (c CollectionConfig) ResolveCollectionFieldMap() map[string][]string {
	out := DefaultCollectionFieldMap()
	for key, values := range c.FieldMap {
		key = strings.TrimSpace(strings.ToLower(key))
		if key == "" {
			continue
		}
		cleaned := normalizeCacheFieldList(values)
		if len(cleaned) == 0 {
			continue
		}
		out[key] = cleaned
	}
	return out
}

// ToolPins captures optional version pinning for managed external tools.
type ToolPins map[string]ToolPin

// ToolPin represents overrides for an individual tool.
type ToolPin struct {
	Version        string `yaml:"version"`
	MinimumVersion string `yaml:"minimum_version"`
	Proxy          string `yaml:"proxy"`
	SourceAddress  string `yaml:"source_address"`
}

// DownloadsConfig controls caching/downloading behaviour.
type DownloadsConfig struct {
	FilenameTemplate string `yaml:"filename_template"`
}

// LibraryConfig controls the shared media library.
type LibraryConfig struct {
	Mode string `yaml:"mode,omitempty"` // "shared" (default) or "local"
	Path string `yaml:"path,omitempty"` // custom library root path override
	// Mtvarr connects collections that set `library: mtvarr`.
	Mtvarr *MtvarrConfig `yaml:"mtvarr,omitempty"`
}

// MtvarrConfig locates an mtvarr service. Its API key is never stored here;
// it comes from the MTVARR_API_KEY environment variable.
type MtvarrConfig struct {
	URL   string `yaml:"url"`   // the service's address
	Mount string `yaml:"mount"` // where its library share is mounted on this machine
}

// VideoConfig contains video sizing and framerate information.
type VideoConfig struct {
	Width  int    `yaml:"width"`
	Height int    `yaml:"height"`
	FPS    int    `yaml:"fps"`
	Codec  string `yaml:"codec"`
	CRF    int    `yaml:"crf"`
	Preset string `yaml:"preset"`
}

// AudioConfig describes audio encoding parameters.
type AudioConfig struct {
	ACodec      string         `yaml:"acodec"`
	BitrateKbps int            `yaml:"bitrate_kbps"`
	SampleRate  int            `yaml:"sample_rate"`
	Channels    int            `yaml:"channels"`
	Loudnorm    LoudnormConfig `yaml:"loudnorm"`
}

// OutputConfig captures naming templates for generated assets.
type OutputConfig struct {
	SegmentTemplate string `yaml:"segment_template"`
}

// LoudnormConfig controls optional EBU R128 loudness normalization.
type LoudnormConfig struct {
	Enabled        *bool    `yaml:"enabled,omitempty"`
	IntegratedLUFS *float64 `yaml:"integrated_lufs,omitempty"`
	TruePeak       *float64 `yaml:"true_peak_db,omitempty"`
	LRA            *float64 `yaml:"lra_db,omitempty"`
}

// EnabledValue returns the effective enabled flag applying defaults.
func (l LoudnormConfig) EnabledValue() bool {
	if l.Enabled == nil {
		return false
	}
	return *l.Enabled
}

// IntegratedLUFSValue returns the configured Integrated LUFS target.
func (l LoudnormConfig) IntegratedLUFSValue() float64 {
	if l.IntegratedLUFS == nil {
		return 0
	}
	return *l.IntegratedLUFS
}

// TruePeakValue returns the configured true peak ceiling in dB.
func (l LoudnormConfig) TruePeakValue() float64 {
	if l.TruePeak == nil {
		return 0
	}
	return *l.TruePeak
}

// LRAValue returns the allowed loudness range.
func (l LoudnormConfig) LRAValue() float64 {
	if l.LRA == nil {
		return 0
	}
	return *l.LRA
}

func (l *LoudnormConfig) applyDefaults(defaults LoudnormConfig) {
	if l == nil {
		return
	}
	if l.Enabled == nil && defaults.Enabled != nil {
		l.Enabled = boolPtr(defaults.EnabledValue())
	}
	if l.IntegratedLUFS == nil && defaults.IntegratedLUFS != nil {
		l.IntegratedLUFS = floatPtr(*defaults.IntegratedLUFS)
	}
	if l.TruePeak == nil && defaults.TruePeak != nil {
		l.TruePeak = floatPtr(*defaults.TruePeak)
	}
	if l.LRA == nil && defaults.LRA != nil {
		l.LRA = floatPtr(*defaults.LRA)
	}
}

// FileOverrides captures optional alternate project file locations.
type FileOverrides struct {
	Plan    string `yaml:"plan"`
	Cookies string `yaml:"cookies"`
}

// PlanConfig captures plan-specific overrides such as alternate headers.
type PlanConfig struct {
	Headers            map[string][]string `yaml:"headers"`
	DefaultDurationSec int                 `yaml:"default_duration_s"`
}

// Default returns the baseline configuration.
func Default() Config {
	return Config{
		Version: 1,
		Video: VideoConfig{
			Width:  1920,
			Height: 1080,
			FPS:    30,
			Codec:  "libx264",
			CRF:    20,
			Preset: "medium",
		},
		Audio: AudioConfig{
			ACodec:      "aac",
			BitrateKbps: 192,
			SampleRate:  48000,
			Channels:    2,
			Loudnorm: LoudnormConfig{
				Enabled:        boolPtr(true),
				IntegratedLUFS: floatPtr(-14.0),
				TruePeak:       floatPtr(-1.5),
				LRA:            floatPtr(11.0),
			},
		},
		Collections: map[string]CollectionConfig{
			"songs": {
				Plan:           "songs.yaml",
				OutputDir:      "songs",
				Overlays:       []OverlayEntry{{Type: "song-info"}},
				LinkHeader:     "link",
				StartHeader:    "start_time",
				DurationHeader: "duration",
				Selection:      "once",
				Display:        "{title} – {artist}",
			},
			"interstitials": {
				Plan:           "interstitials.yaml",
				OutputDir:      "interstitials",
				Overlays:       []OverlayEntry{{Type: "drink"}},
				LinkHeader:     "link",
				StartHeader:    "start_time",
				DurationHeader: "duration",
				Selection:      "repeat",
				Display:        "{label}",
			},
		},
		Timeline: TimelineConfig{
			Sequence: []SequenceEntry{
				{
					Collection: "songs",
					Interleave: &InterleaveConfig{
						Collection: "interstitials",
						Every:      1,
					},
				},
			},
		},
		Files: FileOverrides{},
		Outputs: OutputConfig{
			SegmentTemplate: "$INDEX_PAD3_$SAFE_TITLE",
		},
		Plan: PlanConfig{
			DefaultDurationSec: 60,
		},
		Tools:     ToolPins{},
		Downloads: DownloadsConfig{FilenameTemplate: "$VIDEO_TITLE [$ID]"},
		Cache: CacheConfig{
			View: CacheViewConfig{
				Columns: []string{"title", "artist", "duration", "disk_usage"},
			},
			Ytdlp: CacheYtdlpConfig{
				SearchFields: []string{"title", "artist"},
			},
		},
		SegmentsBaseDir: "segments",
		TUI: TUIConfig{
			AutoRerender: true,
		},
	}
}

// Load reads the YAML configuration from disk if it exists, otherwise returns
// the default configuration.
func Load(path string) (Config, error) {
	contents, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			cfg := Default()
			cfg.ApplyDefaults()
			return cfg, nil
		}
		return Config{}, fmt.Errorf("read config: %w", err)
	}

	// Unmarshal into a bare Config, not Default(): yaml.v3 merges into a
	// pre-populated map/slice field rather than replacing it, so seeding
	// Collections/Timeline from Default() here would leave the default
	// "interstitials" collection and its sequence entry behind even when
	// the file declares its own collections and never mentions it.
	// ApplyDefaults below still backfills every scalar field.
	var cfg Config
	if err := yaml.Unmarshal(contents, &cfg); err != nil {
		return Config{}, fmt.Errorf("can't read %s: %w", filepath.Base(path), err)
	}

	projectRoot := filepath.Dir(path)
	if err := cfg.loadCollectionFiles(projectRoot); err != nil {
		return Config{}, err
	}

	cfg.ApplyDefaults()
	return cfg, nil
}

// ApplyDefaults ensures nested fields fall back to sensible defaults when the
// YAML omits them.
func (c *Config) ApplyDefaults() {
	defaults := Default()

	if c.Tools == nil {
		c.Tools = ToolPins{}
	}

	if c.Version == 0 {
		c.Version = defaults.Version
	}
	if c.Video.Width == 0 {
		c.Video.Width = defaults.Video.Width
	}
	if c.Video.Height == 0 {
		c.Video.Height = defaults.Video.Height
	}
	if c.Video.FPS == 0 {
		c.Video.FPS = defaults.Video.FPS
	}
	c.Video.Codec = strings.TrimSpace(c.Video.Codec)
	if c.Video.Codec == "" {
		c.Video.Codec = defaults.Video.Codec
	}
	if c.Video.CRF < 0 || c.Video.CRF > 51 {
		c.Video.CRF = defaults.Video.CRF
	}
	if c.Video.CRF == 0 {
		c.Video.CRF = defaults.Video.CRF
	}
	preset := strings.ToLower(strings.TrimSpace(c.Video.Preset))
	if preset == "" {
		c.Video.Preset = defaults.Video.Preset
	} else {
		if _, ok := allowedVideoPresets[preset]; ok {
			c.Video.Preset = preset
		} else {
			c.Video.Preset = defaults.Video.Preset
		}
	}
	if strings.TrimSpace(c.Audio.ACodec) == "" {
		c.Audio.ACodec = defaults.Audio.ACodec
	}
	if c.Audio.BitrateKbps <= 0 {
		c.Audio.BitrateKbps = defaults.Audio.BitrateKbps
	}
	if c.Audio.SampleRate == 0 {
		c.Audio.SampleRate = defaults.Audio.SampleRate
	}
	if c.Audio.SampleRate != 0 && c.Audio.SampleRate != 44100 && c.Audio.SampleRate != 48000 {
		c.Audio.SampleRate = defaults.Audio.SampleRate
	}
	if c.Audio.Channels == 0 {
		c.Audio.Channels = defaults.Audio.Channels
	}
	if c.Audio.Channels != 1 && c.Audio.Channels != 2 {
		c.Audio.Channels = defaults.Audio.Channels
	}
	c.Audio.Loudnorm.applyDefaults(defaults.Audio.Loudnorm)
	if strings.TrimSpace(c.Outputs.SegmentTemplate) == "" {
		c.Outputs.SegmentTemplate = defaults.Outputs.SegmentTemplate
	}
	if c.Plan.DefaultDurationSec <= 0 {
		c.Plan.DefaultDurationSec = defaults.Plan.DefaultDurationSec
	}
	if strings.TrimSpace(c.Downloads.FilenameTemplate) == "" {
		c.Downloads.FilenameTemplate = defaults.Downloads.FilenameTemplate
	}
	c.Cache.applyDefaults(defaults.Cache)
	if strings.TrimSpace(c.SegmentsBaseDir) == "" {
		c.SegmentsBaseDir = "segments"
	}
	c.applyCollectionDefaults()
}

// ToolVersion returns the pinned version for a given tool name when defined.
func (c Config) ToolVersion(tool string) string {
	if c.Tools == nil {
		return ""
	}
	if pin, ok := c.Tools[tool]; ok {
		return strings.TrimSpace(pin.Version)
	}
	return ""
}

// ToolMinimum returns the minimum version override for a given tool name when defined.
func (c Config) ToolMinimum(tool string) string {
	if c.Tools == nil {
		return ""
	}
	if pin, ok := c.Tools[tool]; ok {
		return strings.TrimSpace(pin.MinimumVersion)
	}
	return ""
}

// ToolProxy returns the proxy override for a given tool name when defined.
func (c Config) ToolProxy(tool string) string {
	if c.Tools == nil {
		return ""
	}
	if pin, ok := c.Tools[tool]; ok {
		return strings.TrimSpace(pin.Proxy)
	}
	return ""
}

// ToolSourceAddress returns the source address override for a given tool name when defined.
func (c Config) ToolSourceAddress(tool string) string {
	if c.Tools == nil {
		return ""
	}
	if pin, ok := c.Tools[tool]; ok {
		return strings.TrimSpace(pin.SourceAddress)
	}
	return ""
}

// LibraryShared returns true when the shared media library should be used.
// Defaults to true when mode is empty or "shared".
func (c Config) LibraryShared() bool {
	mode := strings.TrimSpace(strings.ToLower(c.Library.Mode))
	return mode == "" || mode == "shared"
}

// LibraryPath returns the configured library path override, if any.
func (c Config) LibraryPath() string {
	return strings.TrimSpace(c.Library.Path)
}

// DownloadFilenameTemplate returns the configured filename template for downloads.
func (c Config) DownloadFilenameTemplate() string {
	return strings.TrimSpace(c.Downloads.FilenameTemplate)
}

// SegmentFilenameTemplate returns the configured template for rendered segments.
func (c Config) SegmentFilenameTemplate() string {
	return strings.TrimSpace(c.Outputs.SegmentTemplate)
}

// PlanDefaultDuration returns the default clip duration in seconds, falling back to 60.
func (c Config) PlanDefaultDuration() int {
	if c.Plan.DefaultDurationSec <= 0 {
		return 60
	}
	return c.Plan.DefaultDurationSec
}

// HeaderAliases returns normalized header alias definitions for the plan loader.
func (c Config) HeaderAliases() map[string][]string {
	if len(c.Plan.Headers) == 0 {
		return nil
	}

	aliases := make(map[string][]string, len(c.Plan.Headers))
	for key, values := range c.Plan.Headers {
		canonical := normalizePlanHeaderKey(key)
		if canonical == "" {
			continue
		}
		var cleaned []string
		for _, alias := range values {
			alias = strings.TrimSpace(alias)
			if alias == "" {
				continue
			}
			cleaned = append(cleaned, alias)
		}
		if len(cleaned) == 0 {
			continue
		}
		aliases[canonical] = cleaned
	}

	if len(aliases) == 0 {
		return nil
	}
	return aliases
}

// PlanFile returns the trimmed plan file override when provided.
func (c Config) PlanFile() string {
	return strings.TrimSpace(c.Files.Plan)
}

// CookiesFile returns the trimmed cookies file override when provided.
func (c Config) CookiesFile() string {
	return strings.TrimSpace(c.Files.Cookies)
}

// ToolMinimums returns a copy of all configured minimum version overrides.
func (c Config) ToolMinimums() map[string]string {
	if len(c.Tools) == 0 {
		return nil
	}
	mins := make(map[string]string, len(c.Tools))
	for name, pin := range c.Tools {
		if v := strings.TrimSpace(pin.MinimumVersion); v != "" {
			mins[name] = v
		}
	}
	if len(mins) == 0 {
		return nil
	}
	return mins
}

// Marshal returns the YAML encoding of the configuration.
func (c Config) Marshal() ([]byte, error) {
	buf, err := yaml.Marshal(&c)
	if err != nil {
		return nil, fmt.Errorf("marshal config: %w", err)
	}
	return buf, nil
}

func boolPtr(v bool) *bool {
	return &v
}

func floatPtr(v float64) *float64 {
	return &v
}

func intPtr(v int) *int {
	return &v
}

func normalizePlanHeaderKey(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	value = strings.ToLower(value)
	replacer := strings.NewReplacer(
		" ", "_",
		"-", "_",
		".", "_",
		"/", "_",
	)
	value = replacer.Replace(value)
	value = strings.Trim(value, "_")
	for strings.Contains(value, "__") {
		value = strings.ReplaceAll(value, "__", "_")
	}
	return value
}

func normalizeHeaderName(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	return strings.ToLower(value)
}

func (c *Config) applyCollectionDefaults() {
	if c.Collections == nil {
		return
	}

	for name, collection := range c.Collections {
		// Apply default header names
		if normalizeHeaderName(collection.LinkHeader) == "" {
			collection.LinkHeader = "link"
		} else {
			collection.LinkHeader = normalizeHeaderName(collection.LinkHeader)
		}

		if normalizeHeaderName(collection.StartHeader) == "" {
			collection.StartHeader = "start_time"
		} else {
			collection.StartHeader = normalizeHeaderName(collection.StartHeader)
		}

		if collection.DurationHeader != "" {
			collection.DurationHeader = normalizeHeaderName(collection.DurationHeader)
		} else {
			collection.DurationHeader = "duration"
		}

		// Apply default output directory
		if strings.TrimSpace(collection.OutputDir) == "" {
			collection.OutputDir = name
		}

		// Apply default pool selection: "once" unless the collection asked
		// to repeat/cycle its rows.
		selection := strings.ToLower(strings.TrimSpace(collection.Selection))
		if selection == "" {
			selection = "once"
		}
		collection.Selection = selection

		c.Collections[name] = collection
	}
}

func (c *CacheConfig) applyDefaults(defaults CacheConfig) {
	if c == nil {
		return
	}
	c.View.Columns = normalizeCacheFieldList(c.View.Columns)
	if len(c.View.Columns) == 0 {
		c.View.Columns = append([]string(nil), defaults.View.Columns...)
	}
	c.Ytdlp.SearchFields = normalizeCacheFieldList(c.Ytdlp.SearchFields)
	if len(c.Ytdlp.SearchFields) == 0 {
		c.Ytdlp.SearchFields = append([]string(nil), defaults.Ytdlp.SearchFields...)
	}
}

func normalizeCacheFieldList(fields []string) []string {
	if len(fields) == 0 {
		return nil
	}
	out := make([]string, 0, len(fields))
	for _, field := range fields {
		field = strings.TrimSpace(strings.ToLower(field))
		if field == "" {
			continue
		}
		out = append(out, field)
	}
	return out
}

// ValidateCollections validates collection configurations and returns errors.
func (c Config) ValidateCollections() error {
	if c.Collections == nil {
		return nil
	}

	protectedHeaders := map[string]bool{
		"index": true,
		"id":    true,
	}

	for name, collection := range c.Collections {
		hasFile := strings.TrimSpace(collection.File) != ""
		hasPlan := strings.TrimSpace(collection.Plan) != ""

		if hasFile && hasPlan {
			return fmt.Errorf("collection %q: cannot specify both file and plan", name)
		}
		if !hasFile && !hasPlan {
			return fmt.Errorf("collection %q: either file or plan is required", name)
		}

		// Header validation only applies to plan-based collections
		if hasPlan {
			if protectedHeaders[normalizeHeaderName(collection.LinkHeader)] {
				return fmt.Errorf("collection %q: link_header cannot be %q (protected name)", name, collection.LinkHeader)
			}
			if protectedHeaders[normalizeHeaderName(collection.StartHeader)] {
				return fmt.Errorf("collection %q: start_header cannot be %q (protected name)", name, collection.StartHeader)
			}
			if collection.DurationHeader != "" && protectedHeaders[normalizeHeaderName(collection.DurationHeader)] {
				return fmt.Errorf("collection %q: duration_header cannot be %q (protected name)", name, collection.DurationHeader)
			}
		}
	}

	return nil
}
