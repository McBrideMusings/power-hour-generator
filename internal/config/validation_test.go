package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateStrict_OverlayEntries_Valid(t *testing.T) {
	cfg := Config{
		Collections: map[string]CollectionConfig{
			"songs":  {Plan: "x.csv", Overlays: []OverlayEntry{{Type: "song-info"}}},
			"drinks": {Plan: "y.csv", Overlays: []OverlayEntry{{Type: "drink"}}},
		},
	}

	results := cfg.validateOverlayEntries()
	if len(results) != 0 {
		t.Fatalf("expected no results, got %v", results)
	}
}

func TestValidateStrict_OverlayEntries_UnknownType(t *testing.T) {
	cfg := Config{
		Collections: map[string]CollectionConfig{
			"bad": {Plan: "x.csv", Overlays: []OverlayEntry{{Type: "bogus"}}},
		},
	}

	results := cfg.validateOverlayEntries()
	var errs []ValidationResult
	for _, r := range results {
		if r.Level == "error" {
			errs = append(errs, r)
		}
	}
	if len(errs) != 1 {
		t.Fatalf("expected 1 error, got %d: %v", len(errs), errs)
	}
}

func TestValidateStrict_OverlayEntries_MissingType(t *testing.T) {
	cfg := Config{
		Collections: map[string]CollectionConfig{
			"bad": {Plan: "x.csv", Overlays: []OverlayEntry{{}}},
		},
	}

	results := cfg.validateOverlayEntries()
	var errs []ValidationResult
	for _, r := range results {
		if r.Level == "error" {
			errs = append(errs, r)
		}
	}
	if len(errs) != 1 {
		t.Fatalf("expected 1 error, got %d: %v", len(errs), errs)
	}
}

func TestValidateStrict_OverlayEntries_CustomRequiresFilters(t *testing.T) {
	cfg := Config{
		Collections: map[string]CollectionConfig{
			"bad": {Plan: "x.csv", Overlays: []OverlayEntry{{Type: "custom"}}},
		},
	}

	results := cfg.validateOverlayEntries()
	var errs []ValidationResult
	for _, r := range results {
		if r.Level == "error" {
			errs = append(errs, r)
		}
	}
	if len(errs) != 1 {
		t.Fatalf("expected 1 error, got %d: %v", len(errs), errs)
	}
}

func TestValidateStrict_OverlayEntries_NonCustomRejectsFilters(t *testing.T) {
	cfg := Config{
		Collections: map[string]CollectionConfig{
			"bad": {Plan: "x.csv", Overlays: []OverlayEntry{{Type: "song-info", Filters: []string{"drawtext=text='hi'"}}}},
		},
	}

	results := cfg.validateOverlayEntries()
	var errs []ValidationResult
	for _, r := range results {
		if r.Level == "error" {
			errs = append(errs, r)
		}
	}
	if len(errs) != 1 {
		t.Fatalf("expected 1 error, got %d: %v", len(errs), errs)
	}
}

func TestValidateStrict_OverlayEntries_CustomWithFiltersValid(t *testing.T) {
	cfg := Config{
		Collections: map[string]CollectionConfig{
			"custom": {Plan: "x.csv", Overlays: []OverlayEntry{{Type: "custom", Filters: []string{"drawtext=text='hi'"}}}},
		},
	}

	results := cfg.validateOverlayEntries()
	if len(results) != 0 {
		t.Fatalf("expected no results, got %v", results)
	}
}

func TestValidateStrict_OverlayEntries_NoneValid(t *testing.T) {
	cfg := Config{
		Collections: map[string]CollectionConfig{
			"raw": {Plan: "x.csv", Overlays: []OverlayEntry{{Type: "none"}}},
		},
	}

	results := cfg.validateOverlayEntries()
	if len(results) != 0 {
		t.Fatalf("expected no results, got %v", results)
	}
}

func TestValidateStrict_PlanPaths(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "exists.csv"), []byte("a"), 0644); err != nil {
		t.Fatal(err)
	}

	cfg := Config{
		Collections: map[string]CollectionConfig{
			"good": {Plan: "exists.csv"},
			"bad":  {Plan: "missing.csv"},
		},
	}

	results := cfg.validatePlanPaths(dir)
	var errs []ValidationResult
	for _, r := range results {
		if r.Level == "error" {
			errs = append(errs, r)
		}
	}
	if len(errs) != 1 {
		t.Fatalf("expected 1 error, got %d: %v", len(errs), errs)
	}
}

func TestValidateStrict_FilePaths_Missing(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{
		Collections: map[string]CollectionConfig{
			"opening": {File: "missing.mp4"},
		},
	}
	results := cfg.validatePlanPaths(dir)
	var errs []ValidationResult
	for _, r := range results {
		if r.Level == "error" {
			errs = append(errs, r)
		}
	}
	if len(errs) != 1 {
		t.Fatalf("expected 1 error for missing file, got %d: %v", len(errs), errs)
	}
}

func TestValidateStrict_FilePaths_Exists(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "opening.mp4"), []byte("fake"), 0644)
	cfg := Config{
		Collections: map[string]CollectionConfig{
			"opening": {File: "opening.mp4"},
		},
	}
	results := cfg.validatePlanPaths(dir)
	if len(results) != 0 {
		t.Fatalf("expected no errors, got %v", results)
	}
}

func TestValidateStrict_PlanPaths_AllExist(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "a.csv"), []byte("a"), 0644)
	os.WriteFile(filepath.Join(dir, "b.csv"), []byte("b"), 0644)

	cfg := Config{
		Collections: map[string]CollectionConfig{
			"c1": {Plan: "a.csv"},
			"c2": {Plan: "b.csv"},
		},
	}

	results := cfg.validatePlanPaths(dir)
	if len(results) != 0 {
		t.Fatalf("expected no results, got %v", results)
	}
}

func TestValidateDisplayTemplates_UndeclaredColumnErrors(t *testing.T) {
	dir := t.TempDir()
	planYAML := "columns:\n  - link\n  - start_time\nrows:\n  - link: https://youtu.be/x\n    start_time: \"0:00\"\n"
	if err := os.WriteFile(filepath.Join(dir, "plan.yaml"), []byte(planYAML), 0644); err != nil {
		t.Fatal(err)
	}

	cfg := Config{
		Collections: map[string]CollectionConfig{
			"interstitials": {Plan: "plan.yaml", Display: "{label}"},
		},
	}

	results := cfg.validateDisplayTemplates(dir)
	var errs []ValidationResult
	for _, r := range results {
		if r.Level == "error" {
			errs = append(errs, r)
		}
	}
	if len(errs) != 1 {
		t.Fatalf("expected 1 error for undeclared display column, got %d: %v", len(errs), results)
	}
}

func TestValidateDisplayTemplates_DefaultsSuppliedColumnPasses(t *testing.T) {
	dir := t.TempDir()
	planYAML := "columns:\n  - link\n  - start_time\ndefaults:\n  label: \"\"\nrows:\n  - link: https://youtu.be/x\n    start_time: \"0:00\"\n"
	if err := os.WriteFile(filepath.Join(dir, "plan.yaml"), []byte(planYAML), 0644); err != nil {
		t.Fatal(err)
	}

	cfg := Config{
		Collections: map[string]CollectionConfig{
			"interstitials": {Plan: "plan.yaml", Display: "{label}"},
		},
	}

	results := cfg.validateDisplayTemplates(dir)
	if len(results) != 0 {
		t.Fatalf("expected no errors for column supplied via defaults, got %v", results)
	}
}

func TestValidateDisplayTemplates_IndexAlwaysAllowed(t *testing.T) {
	dir := t.TempDir()
	planYAML := "columns:\n  - link\n  - start_time\nrows:\n  - link: https://youtu.be/x\n    start_time: \"0:00\"\n"
	if err := os.WriteFile(filepath.Join(dir, "plan.yaml"), []byte(planYAML), 0644); err != nil {
		t.Fatal(err)
	}

	cfg := Config{
		Collections: map[string]CollectionConfig{
			"interstitials": {Plan: "plan.yaml", Display: "{index}"},
		},
	}

	results := cfg.validateDisplayTemplates(dir)
	if len(results) != 0 {
		t.Fatalf("expected {index} to always be allowed, got %v", results)
	}
}

func TestValidateDisplayTemplates_DeclaredColumnPasses(t *testing.T) {
	dir := t.TempDir()
	planYAML := "columns:\n  - title\n  - artist\n  - link\n  - start_time\nrows:\n  - title: Song\n    artist: Artist\n    link: https://youtu.be/x\n    start_time: \"0:00\"\n"
	if err := os.WriteFile(filepath.Join(dir, "plan.yaml"), []byte(planYAML), 0644); err != nil {
		t.Fatal(err)
	}

	cfg := Config{
		Collections: map[string]CollectionConfig{
			"songs": {Plan: "plan.yaml", Display: "{title} – {artist}"},
		},
	}

	results := cfg.validateDisplayTemplates(dir)
	if len(results) != 0 {
		t.Fatalf("expected no errors for declared columns, got %v", results)
	}
}

func TestValidateDisplayTemplates_FileCollectionSkipped(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{
		Collections: map[string]CollectionConfig{
			"opening": {File: "missing.mp4", Display: "{whatever}"},
		},
	}

	results := cfg.validateDisplayTemplates(dir)
	if len(results) != 0 {
		t.Fatalf("expected file: collections to be skipped, got %v", results)
	}
}

func TestValidateDisplayTemplates_UnsetDisplaySkipped(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{
		Collections: map[string]CollectionConfig{
			"songs": {Plan: "missing.yaml"},
		},
	}

	results := cfg.validateDisplayTemplates(dir)
	if len(results) != 0 {
		t.Fatalf("expected collections without a display template to be skipped, got %v", results)
	}
}

var testTokens = []string{"INDEX", "INDEX_PAD3", "SAFE_TITLE", "ARTIST"}

func TestValidateStrict_SegmentTemplate_ValidTokens(t *testing.T) {
	cfg := Config{
		Outputs: OutputConfig{
			SegmentTemplate: "$INDEX_PAD3_$SAFE_TITLE",
		},
	}

	results := cfg.validateSegmentTemplate(testTokens)
	if len(results) != 0 {
		t.Fatalf("expected no results for valid tokens, got %v", results)
	}
}

func TestValidateStrict_SegmentTemplate_UnknownToken(t *testing.T) {
	cfg := Config{
		Outputs: OutputConfig{
			SegmentTemplate: "$INDEX_PAD3_$BOGUS_TOKEN",
		},
	}

	results := cfg.validateSegmentTemplate(testTokens)
	var errs []ValidationResult
	for _, r := range results {
		if r.Level == "error" {
			errs = append(errs, r)
		}
	}
	if len(errs) != 1 {
		t.Fatalf("expected 1 error for unknown token, got %d: %v", len(errs), errs)
	}
}

func TestValidateStrict_CacheConfig_Valid(t *testing.T) {
	cfg := Default()
	cfg.Collections["songs"] = CollectionConfig{
		Plan: "songs.yaml",
		FieldMap: map[string][]string{
			"title":  {"title", "track"},
			"artist": {"artist", "uploader"},
			"link":   {"source", "links"},
		},
	}

	results := cfg.validateCacheConfig()
	if len(results) != 0 {
		t.Fatalf("expected no results, got %v", results)
	}
}

func TestValidateStrict_CacheConfig_UnknownFieldMapKey(t *testing.T) {
	cfg := Default()
	cfg.Collections["songs"] = CollectionConfig{
		Plan: "songs.yaml",
		FieldMap: map[string][]string{
			"titel": {"title", "track"},
		},
	}

	results := cfg.validateCacheConfig()
	if len(results) != 1 {
		t.Fatalf("expected 1 result, got %d: %v", len(results), results)
	}
	if results[0].Level != "warning" {
		t.Fatalf("expected warning level, got %q", results[0].Level)
	}
	if !strings.Contains(results[0].Message, `"titel"`) {
		t.Fatalf("expected message to name the unknown key %q, got %q", "titel", results[0].Message)
	}
}

func TestValidateStrict_CacheConfig_UnknownField(t *testing.T) {
	cfg := Default()
	cfg.Cache.View.Columns = []string{"bogus"}

	results := cfg.validateCacheConfig()
	if len(results) != 1 {
		t.Fatalf("expected 1 error, got %d: %v", len(results), results)
	}
}

func TestValidateStrict_CacheConfig_UnknownCollectionFieldMap(t *testing.T) {
	cfg := Default()
	cfg.Collections["songs"] = CollectionConfig{
		Plan: "songs.yaml",
		FieldMap: map[string][]string{
			"title": {"bogus"},
		},
	}

	results := cfg.validateCacheConfig()
	if len(results) != 1 {
		t.Fatalf("expected 1 error, got %d: %v", len(results), results)
	}
}

func TestValidateStrict_SegmentTemplate_MixedTokens(t *testing.T) {
	cfg := Config{
		Outputs: OutputConfig{
			SegmentTemplate: "$INDEX_$UNKNOWN1_$ARTIST_$UNKNOWN2",
		},
	}

	results := cfg.validateSegmentTemplate(testTokens)
	var errs []ValidationResult
	for _, r := range results {
		if r.Level == "error" {
			errs = append(errs, r)
		}
	}
	if len(errs) != 2 {
		t.Fatalf("expected 2 errors for unknown tokens, got %d: %v", len(errs), errs)
	}
}

func TestValidateStrict_NoCollections(t *testing.T) {
	cfg := Config{}

	results := cfg.ValidateStrict("/tmp", nil)
	if len(results) != 0 {
		t.Fatalf("expected no results for empty config, got %v", results)
	}
}

func TestValidateTimeline_Empty(t *testing.T) {
	cfg := Config{}
	results := cfg.validateTimeline("")
	if len(results) != 0 {
		t.Fatalf("expected no results for empty timeline, got %v", results)
	}
}

func TestValidateTimeline_Valid(t *testing.T) {
	cfg := Config{
		Collections: map[string]CollectionConfig{
			"intro":         {Plan: "intro.csv"},
			"songs":         {Plan: "songs.csv"},
			"interstitials": {Plan: "interstitials.csv"},
			"outro":         {Plan: "outro.csv"},
		},
		Timeline: TimelineConfig{
			Sequence: []SequenceEntry{
				{Collection: "intro", Slice: "start:1"},
				{Collection: "songs", Interleave: &InterleaveConfig{Collection: "interstitials", Every: 1}},
				{Collection: "outro", Slice: "start:1"},
			},
		},
	}
	results := cfg.validateTimeline("")
	if len(results) != 0 {
		t.Fatalf("expected no results for valid timeline, got %v", results)
	}
}

func TestValidateTimeline_MissingCollection(t *testing.T) {
	cfg := Config{
		Collections: map[string]CollectionConfig{},
		Timeline: TimelineConfig{
			Sequence: []SequenceEntry{
				{Collection: "nonexistent"},
			},
		},
	}
	results := cfg.validateTimeline("")
	var errs []ValidationResult
	for _, r := range results {
		if r.Level == "error" {
			errs = append(errs, r)
		}
	}
	if len(errs) != 1 {
		t.Fatalf("expected 1 error for missing collection, got %d: %v", len(errs), errs)
	}
}

func TestValidateTimeline_MissingInterleaveCollection(t *testing.T) {
	cfg := Config{
		Collections: map[string]CollectionConfig{
			"songs": {Plan: "songs.csv"},
		},
		Timeline: TimelineConfig{
			Sequence: []SequenceEntry{
				{Collection: "songs", Interleave: &InterleaveConfig{Collection: "nonexistent", Every: 1}},
			},
		},
	}
	results := cfg.validateTimeline("")
	var errs []ValidationResult
	for _, r := range results {
		if r.Level == "error" {
			errs = append(errs, r)
		}
	}
	if len(errs) != 1 {
		t.Fatalf("expected 1 error for missing interleave collection, got %d: %v", len(errs), errs)
	}
}

func TestValidateTimeline_EveryZero(t *testing.T) {
	cfg := Config{
		Collections: map[string]CollectionConfig{
			"songs":         {Plan: "songs.csv"},
			"interstitials": {Plan: "interstitials.csv"},
		},
		Timeline: TimelineConfig{
			Sequence: []SequenceEntry{
				{Collection: "songs", Interleave: &InterleaveConfig{Collection: "interstitials", Every: 0}},
			},
		},
	}
	results := cfg.validateTimeline("")
	var errs []ValidationResult
	for _, r := range results {
		if r.Level == "error" {
			errs = append(errs, r)
		}
	}
	if len(errs) != 1 {
		t.Fatalf("expected 1 error for every=0, got %d: %v", len(errs), errs)
	}
}

func TestValidateTimeline_EveryNegative(t *testing.T) {
	cfg := Config{
		Collections: map[string]CollectionConfig{
			"songs":         {Plan: "songs.csv"},
			"interstitials": {Plan: "interstitials.csv"},
		},
		Timeline: TimelineConfig{
			Sequence: []SequenceEntry{
				{Collection: "songs", Interleave: &InterleaveConfig{Collection: "interstitials", Every: -1}},
			},
		},
	}
	results := cfg.validateTimeline("")
	var errs []ValidationResult
	for _, r := range results {
		if r.Level == "error" {
			errs = append(errs, r)
		}
	}
	if len(errs) != 1 {
		t.Fatalf("expected 1 error for every=-1, got %d: %v", len(errs), errs)
	}
}

func TestValidateTimeline_InvalidSlice(t *testing.T) {
	cfg := Config{
		Collections: map[string]CollectionConfig{
			"songs": {Plan: "songs.csv"},
		},
		Timeline: TimelineConfig{
			Sequence: []SequenceEntry{
				{Collection: "songs", Slice: "oops"},
			},
		},
	}
	results := cfg.validateTimeline("")
	var errs []ValidationResult
	for _, r := range results {
		if r.Level == "error" {
			errs = append(errs, r)
		}
	}
	if len(errs) != 1 {
		t.Fatalf("expected 1 error for invalid slice, got %d: %v", len(errs), errs)
	}
}

func TestValidateTimeline_EmptyCollectionName(t *testing.T) {
	cfg := Config{
		Collections: map[string]CollectionConfig{},
		Timeline: TimelineConfig{
			Sequence: []SequenceEntry{
				{Collection: ""},
			},
		},
	}
	results := cfg.validateTimeline("")
	var errs []ValidationResult
	for _, r := range results {
		if r.Level == "error" {
			errs = append(errs, r)
		}
	}
	if len(errs) != 1 {
		t.Fatalf("expected 1 error for empty collection name, got %d: %v", len(errs), errs)
	}
}

func TestValidateTimeline_FileBothCollectionAndFile(t *testing.T) {
	cfg := Config{
		Collections: map[string]CollectionConfig{"songs": {Plan: "songs.csv"}},
		Timeline: TimelineConfig{
			Sequence: []SequenceEntry{
				{Collection: "songs", File: "intro.mp4"},
			},
		},
	}
	results := cfg.validateTimeline("")
	var errs []ValidationResult
	for _, r := range results {
		if r.Level == "error" {
			errs = append(errs, r)
		}
	}
	if len(errs) == 0 {
		t.Fatal("expected error for entry with both collection and file set, got none")
	}
}

func TestValidateTimeline_FileWithSlice(t *testing.T) {
	cfg := Config{
		Collections: map[string]CollectionConfig{},
		Timeline: TimelineConfig{
			Sequence: []SequenceEntry{
				{File: "intro.mp4", Slice: "start:5"},
			},
		},
	}
	results := cfg.validateTimeline("")
	var errs []ValidationResult
	for _, r := range results {
		if r.Level == "error" {
			errs = append(errs, r)
		}
	}
	if len(errs) == 0 {
		t.Fatal("expected error for file entry with slice set, got none")
	}
}

func TestValidateTimeline_FileWithInterleave(t *testing.T) {
	cfg := Config{
		Collections: map[string]CollectionConfig{"interstitials": {Plan: "interstitials.csv"}},
		Timeline: TimelineConfig{
			Sequence: []SequenceEntry{
				{File: "intro.mp4", Interleave: &InterleaveConfig{Collection: "interstitials", Every: 1}},
			},
		},
	}
	results := cfg.validateTimeline("")
	var errs []ValidationResult
	for _, r := range results {
		if r.Level == "error" {
			errs = append(errs, r)
		}
	}
	if len(errs) == 0 {
		t.Fatal("expected error for file entry with interleave set, got none")
	}
}

func TestValidateTimeline_FileEntryValid(t *testing.T) {
	dir := t.TempDir()
	f, err := os.CreateTemp(dir, "intro*.mp4")
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	cfg := Config{
		Collections: map[string]CollectionConfig{"songs": {Plan: "songs.csv"}},
		Timeline: TimelineConfig{
			Sequence: []SequenceEntry{
				{File: filepath.Base(f.Name())},
				{Collection: "songs"},
			},
		},
	}
	results := cfg.validateTimeline(dir)
	for _, r := range results {
		if r.Level == "error" {
			t.Errorf("unexpected validation error: %s", r.Message)
		}
	}
}

func TestValidateExternalFiles_MissingCollectionFile(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{
		CollectionFiles: []string{"missing.yaml"},
	}
	results := cfg.validateExternalFiles(dir)
	var errs []ValidationResult
	for _, r := range results {
		if r.Level == "error" {
			errs = append(errs, r)
		}
	}
	if len(errs) != 1 {
		t.Fatalf("expected 1 error, got %d: %v", len(errs), errs)
	}
}

func TestValidateExternalFiles_AllPresent(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "colls.yaml"), []byte("{}"), 0644)

	cfg := Config{
		CollectionFiles: []string{"colls.yaml"},
	}
	results := cfg.validateExternalFiles(dir)
	if len(results) != 0 {
		t.Fatalf("expected no errors, got %v", results)
	}
}

func TestExtractTemplateTokens(t *testing.T) {
	tests := []struct {
		template string
		want     []string
	}{
		{"$INDEX_PAD3_$SAFE_TITLE", []string{"INDEX_PAD3", "SAFE_TITLE"}},
		{"no-tokens-here", nil},
		{"$$escaped", nil},
		{"$A_$B_$C", []string{"A", "B", "C"}},
		{"prefix_$TOKEN_suffix", []string{"TOKEN_suffix"}},
	}

	for _, tt := range tests {
		got := extractTemplateTokens(tt.template)
		if len(got) != len(tt.want) {
			t.Errorf("extractTemplateTokens(%q) = %v, want %v", tt.template, got, tt.want)
			continue
		}
		for i := range got {
			if got[i] != tt.want[i] {
				t.Errorf("extractTemplateTokens(%q)[%d] = %q, want %q", tt.template, i, got[i], tt.want[i])
			}
		}
	}
}

func TestExtractBraceTokens(t *testing.T) {
	tests := []struct {
		template string
		want     []string
	}{
		{"{title} – {artist}", []string{"title", "artist"}},
		{"{label}", []string{"label"}},
		{"no-tokens-here", nil},
		{"{index}", []string{"index"}},
		{"{}", nil},
	}

	for _, tt := range tests {
		got := extractBraceTokens(tt.template)
		if len(got) != len(tt.want) {
			t.Errorf("extractBraceTokens(%q) = %v, want %v", tt.template, got, tt.want)
			continue
		}
		for i := range got {
			if got[i] != tt.want[i] {
				t.Errorf("extractBraceTokens(%q)[%d] = %q, want %q", tt.template, i, got[i], tt.want[i])
			}
		}
	}
}

func TestValidateCollectionLibrary(t *testing.T) {
	mtvarr := &MtvarrConfig{URL: "http://mtvarr.test", Mount: "/mnt/videos"}
	tests := []struct {
		name    string
		library string
		mtvarr  *MtvarrConfig
		errors  int
	}{
		{"default", "", nil, 0},
		{"folder", "folder", nil, 0},
		{"mtvarr", "mtvarr", mtvarr, 0},
		{"mtvarr without settings", "mtvarr", nil, 1},
		{"mtvarr without a mount", "mtvarr", &MtvarrConfig{URL: "http://mtvarr.test"}, 1},
		{"unknown", "plex", mtvarr, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Config{
				Library:     LibraryConfig{Mtvarr: tt.mtvarr},
				Collections: map[string]CollectionConfig{"songs": {Library: tt.library}},
			}
			if got := cfg.validateCollectionLibrary(); len(got) != tt.errors {
				t.Fatalf("results = %+v, want %d", got, tt.errors)
			}
		})
	}
}
