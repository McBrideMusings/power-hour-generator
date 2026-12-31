package cli

import (
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/charmbracelet/lipgloss"
	"github.com/spf13/cobra"

	"powerhour/internal/cache"
	"powerhour/internal/config"
	"powerhour/internal/logx"
	"powerhour/internal/paths"
	"powerhour/internal/playback"
	"powerhour/internal/project"
	"powerhour/internal/render"
	"powerhour/internal/render/job"
	"powerhour/internal/render/state"
	"powerhour/internal/sheet"
	"powerhour/pkg/csvplan"
)

var statusCollection string

func newStatusCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show project status with per-row cache and render state",
		RunE:  runStatus,
	}
	cmd.Flags().StringVar(&statusCollection, "collection", "", "Check only this collection's rows; leaves out the timeline")
	return cmd
}

// timelineEntryOutput is the JSON-serializable form of a resolved timeline entry.
type timelineEntryOutput struct {
	Sequence     int     `json:"sequence"`
	Collection   string  `json:"collection"`
	Index        int     `json:"index"`
	SegmentPath  string  `json:"segment_path"`
	SourceFile   string  `json:"source_file,omitempty"` // set for inline file entries
	StoredHash   string  `json:"stored_hash,omitempty"`
	ComputedHash string  `json:"computed_hash,omitempty"`
	NeedsExport  bool    `json:"needs_export,omitempty"` // a file whose editor project was saved after it
	Project      string  `json:"project,omitempty"`      // that project
	Locked       bool    `json:"locked"`
	SourcePath   string  `json:"source_path,omitempty"` // the full video on disk, when there is one
	RowID        string  `json:"row_id,omitempty"`      // this and the rest: collection entries only
	Selection    string  `json:"selection,omitempty"`   // "repeat": the row may play in many slots
	Title        string  `json:"title,omitempty"`
	Label        string  `json:"label,omitempty"` // how the row is named, a collection without titles included
	Artist       string  `json:"artist,omitempty"`
	Name         string  `json:"name,omitempty"`
	Link         string  `json:"link,omitempty"`
	StartTime    string  `json:"start_time,omitempty"`
	Duration     float64 `json:"duration,omitempty"`
	CacheStatus  string  `json:"cache_status,omitempty"`
	RenderStatus string  `json:"render_status,omitempty"`
	OffSheet     bool    `json:"off_sheet,omitempty"` // not a row of the collection's sheet
	Overridden   bool    `json:"overridden,omitempty"`
	SheetMoved   bool    `json:"sheet_moved,omitempty"` // the sheet changed under an edit
}

// rowStatus captures per-row cache and render status.
type rowStatus struct {
	Collection string  `json:"collection"`
	Index      int     `json:"index"`
	RowID      string  `json:"id,omitempty"`
	Duration   float64 `json:"duration,omitempty"`
	// RenderedPath is the file that holds the render when it is not SegmentPath:
	// the row moved, and the next render renames it.
	RenderedPath string `json:"rendered_path,omitempty"`
	Title        string `json:"title"`
	CacheStatus  string `json:"cache_status"`
	RenderStatus string `json:"render_status"`
	RenderReason string `json:"render_reason,omitempty"`
	SegmentPath  string `json:"segment_path"`
	SourcePath   string `json:"source_path,omitempty"`
	StoredHash   string `json:"stored_hash,omitempty"`
	ComputedHash string `json:"computed_hash,omitempty"`
}

// collectionSummary aggregates row statuses for a collection.
type collectionSummary struct {
	Name         string `json:"name"`
	Total        int    `json:"total"`
	Cached       int    `json:"cached"`
	CacheMissing int    `json:"cache_missing"`
	Rendered     int    `json:"rendered"`
	Stale        int    `json:"stale"`
	Missing      int    `json:"missing"`
	Target       int    `json:"target,omitempty"` // clips the show wants, 0 for none said
}

// collectionPalette maps sorted collection index to a terminal color.
// Index 0 gets no color (default). Subsequent collections get distinct colors.
var collectionPalette = []string{"", "3", "6", "5", "2", "4", "1"}

func buildCollectionStyles(names []string) map[string]lipgloss.Style {
	styles := make(map[string]lipgloss.Style, len(names))
	for i, name := range names {
		color := collectionPalette[i%len(collectionPalette)]
		if color == "" {
			styles[name] = lipgloss.NewStyle().Inline(true)
		} else {
			styles[name] = lipgloss.NewStyle().Foreground(lipgloss.Color(color)).Inline(true)
		}
	}
	return styles
}

func runStatus(cmd *cobra.Command, _ []string) error {
	glogf, gcloser := logx.StartCommand("status")
	defer gcloser.Close()
	glogf("status started")

	pp, err := paths.Resolve(projectDir)
	if err != nil {
		return err
	}
	glogf("project resolved: %s", pp.Root)

	cfg, err := config.Load(pp.ConfigFile)
	if err != nil {
		return err
	}
	pp = paths.ApplyConfig(pp, cfg)
	pp = paths.ApplyLibrary(pp, cfg.LibraryShared(), cfg.LibraryPath())

	if len(cfg.Collections) == 0 {
		return fmt.Errorf("no collections configured")
	}

	resolver, err := project.NewCollectionResolver(cfg, pp)
	if err != nil {
		return err
	}

	collections, err := resolver.LoadCollections()
	if err != nil {
		return err
	}

	// Load cache index and render state
	idx, _ := cache.Load(pp)
	rs, _ := state.Load(pp.RenderStateFile)

	// Build per-row statuses
	tmpl := cfg.SegmentFilenameTemplate()
	order, _, err := playback.ResolveOrder(pp.Root, cfg, collections)
	if err != nil {
		return err
	}
	// Rows are checked against their files, which is slow for a whole show on a
	// network share; the timeline needs every row, so a filtered run has none.
	checked := collections
	if statusCollection != "" {
		coll, ok := collections[statusCollection]
		if !ok {
			return fmt.Errorf("collection %q not found", statusCollection)
		}
		checked = map[string]project.Collection{statusCollection: coll}
	}
	rows, summaries := buildRowStatuses(pp, cfg, idx, rs, checked, playback.NewPositionIndex(order, collections), tmpl)

	// Resolve timeline
	var timelineEntries []timelineEntryOutput
	hasTimeline := len(cfg.Timeline.Sequence) > 0 && statusCollection == ""

	if hasTimeline {
		placements, err := playback.Placements(order, cfg, collections)
		if err != nil {
			return fmt.Errorf("resolve timeline: %w", err)
		}
		origins := map[string]map[string]sheet.Origin{}
		for name, coll := range collections {
			if coll.Plan == "" {
				continue
			}
			if origins[name], err = sheet.Origins(coll, coll.Config.Sheet); err != nil {
				return err
			}
		}
		rowOf := make(map[string]rowStatus, len(rows))
		for _, r := range rows {
			rowOf[fmt.Sprintf("%s/%d", r.Collection, r.Index)] = r
		}
		timelineEntries = make([]timelineEntryOutput, 0, len(placements))
		for i, e := range placements {
			out := timelineEntryOutput{
				Sequence:   i + 1,
				Collection: e.Collection,
				Index:      e.RowIndex,
				Locked:     order.Slots[i].Locked,
			}
			if e.SourceFile != "" {
				out.SourceFile = e.SourceFile
				sourcePath := e.SourceFile
				if !filepath.IsAbs(sourcePath) {
					sourcePath = filepath.Join(pp.Root, sourcePath)
				}
				seqIdx := e.SequenceEntryIndex
				out.NeedsExport = cfg.Timeline.Sequence[seqIdx].NeedsExport(pp.Root)
				out.Project = cfg.Timeline.Sequence[seqIdx].Project
				out.SourcePath = sourcePath
				out.SegmentPath = render.InlineSegmentPath(pp.SegmentsDir, seqIdx, sourcePath)

				// Compute inline file hashes for change detection display.
				inlineSeg := render.InlineSegment(cfg, seqIdx, sourcePath, out.SegmentPath)
				out.ComputedHash = state.SegmentInputHash(inlineSeg, tmpl)
				if prior, ok := rs.Segments[state.SegmentKey(inlineSeg)]; ok {
					out.StoredHash = prior.InputHash
				}
			} else {
				r := rowOf[fmt.Sprintf("%s/%d", e.Collection, e.RowIndex)]
				out.SegmentPath, out.SourcePath = cmp.Or(r.RenderedPath, r.SegmentPath), r.SourcePath
				out.CacheStatus, out.RenderStatus = r.CacheStatus, r.RenderStatus
				row := collections[e.Collection].Rows[e.RowIndex-1].ToRow()
				out.Selection = string(cfg.Collections[e.Collection].SelectionValue())
				out.RowID, out.Title, out.Artist, out.Name = row.RowID, r.Title, row.Artist, row.Name
				out.Link, out.StartTime, out.Duration = row.Link, row.StartRaw, row.DurationSeconds
				out.Label = labelForCollectionRow(collections, e.Collection, row.RowID)
				origin := origins[e.Collection][row.RowID]
				out.OffSheet, out.Overridden, out.SheetMoved = origin.OffSheet, len(origin.Overrides) > 0, len(origin.Moved) > 0
			}
			timelineEntries = append(timelineEntries, out)
		}
	}

	payload := struct {
		Project     string                `json:"project"`
		Summaries   []collectionSummary   `json:"summaries"`
		Rows        []rowStatus           `json:"rows"`
		HasTimeline bool                  `json:"has_timeline"`
		LevelVolume bool                  `json:"level_volume"`
		Timeline    []timelineEntryOutput `json:"timeline,omitempty"`
	}{
		Project:     pp.Root,
		Summaries:   summaries,
		Rows:        rows,
		HasTimeline: hasTimeline,
		LevelVolume: cfg.Audio.Loudnorm.EnabledValue(),
		Timeline:    timelineEntries,
	}

	if outputJSON {
		data, err := json.MarshalIndent(payload, "", "  ")
		if err != nil {
			return fmt.Errorf("encode json: %w", err)
		}
		fmt.Fprintln(cmd.OutOrStdout(), string(data))
		return nil
	}

	printStatusResult(pp.Root, checked, summaries, rows, timelineEntries)
	return nil
}

// rowSourcePaths finds the video behind each row, "" for one that is not there.
// The files are looked for together: a busy network share can take seconds to
// answer about each.
func rowSourcePaths(pp paths.ProjectPaths, idx *cache.Index, rows []csvplan.CollectionRow) []string {
	found := make([]string, len(rows))
	var wg sync.WaitGroup
	slots := make(chan struct{}, 32)
	for i, row := range rows {
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			found[i] = rowSourcePath(pp, idx, row.ToRow())
		}()
	}
	wg.Wait()
	return found
}

func rowSourcePath(pp paths.ProjectPaths, idx *cache.Index, r csvplan.Row) string {
	link := strings.TrimSpace(r.Link)
	if strings.HasPrefix(link, "http://") || strings.HasPrefix(link, "https://") || strings.HasPrefix(link, "youtu") {
		if entry, ok, err := job.ResolveEntryForRow(pp, idx, r); err == nil && ok {
			return entry.CachedPath
		}
		return ""
	}
	if link == "" {
		return ""
	}
	if !filepath.IsAbs(link) {
		link = filepath.Join(pp.Root, strings.Trim(link, "'\""))
	}
	if _, err := os.Stat(link); err != nil {
		return ""
	}
	return link
}

func buildRowStatuses(pp paths.ProjectPaths, cfg config.Config, idx *cache.Index, rs *state.RenderState, collections map[string]project.Collection, pos playback.PositionIndex, tmpl string) ([]rowStatus, []collectionSummary) {
	// Sort collection names for deterministic output
	sortedNames := make([]string, 0, len(collections))
	for name := range collections {
		sortedNames = append(sortedNames, name)
	}
	sort.Strings(sortedNames)

	var allRows []rowStatus
	var summaries []collectionSummary

	globalHash := state.GlobalConfigHash(cfg)
	configChanged := globalHash != rs.GlobalConfigHash

	for _, collName := range sortedNames {
		coll := collections[collName]
		summary := collectionSummary{Name: collName, Total: len(coll.Rows), Target: coll.Config.Target}
		fades := project.EffectiveCollectionFades(cfg, coll)

		sourcePaths := rowSourcePaths(pp, idx, coll.Rows)

		for i, collRow := range coll.Rows {
			r := collRow.ToRow()

			cacheStatus, sourcePath := "missing", sourcePaths[i]
			if sourcePath != "" {
				cacheStatus = "cached"
			}

			// Build segment for render status
			collCfg := cfg.Collections[collName]
			fadeIn, fadeOut := config.ResolveFade(collCfg.Fade, collCfg.FadeIn, collCfg.FadeOut)
			clip := project.Clip{
				Sequence: r.Index,
				// The filename template may embed the playback position, so
				// the path computed below is only right with it set.
				PlaybackPosition: pos.Of(collName, r.RowID),
				Final:            pos.Final(collName, r.RowID),
				ClipType:         project.ClipType(collName),
				TypeIndex:        r.Index,
				Row:              r,
				SourceKind:       project.SourceKindPlan,
				DurationSeconds:  r.DurationSeconds,
				FadeInSeconds:    fadeIn,
				FadeOutSeconds:   fadeOut,
			}

			clip.Row.DurationSeconds = clip.DurationSeconds
			if clip.Row.Index <= 0 {
				clip.Row.Index = clip.TypeIndex
			}

			seg := render.Segment{
				Clip:     clip,
				Overlays: collCfg.Overlays,
			}

			outputDir := coll.OutputDir
			if !filepath.IsAbs(outputDir) {
				outputDir = filepath.Join(pp.SegmentsDir, outputDir)
			}
			seg.OutputPath = filepath.Join(outputDir, render.SegmentBaseName(tmpl, seg)+".mp4")

			// Apply any timeline sequence-entry fade override for this row,
			// after the output path is computed — matches the ordering the
			// dashboard uses, so segment filenames stay unaffected by fades.
			if fadeVals, ok := fades[r.Index]; ok {
				seg.Clip.FadeInSeconds = fadeVals[0]
				seg.Clip.FadeOutSeconds = fadeVals[1]
			}

			// Render status
			renderStatus := "missing"
			renderReason := ""
			renderedPath := ""
			currentHash := state.SegmentInputHash(seg, tmpl)
			storedHash := ""
			if prior, exists := rs.Segments[state.SegmentKey(seg)]; exists {
				storedHash = prior.InputHash
				if configChanged {
					renderStatus = "stale"
					renderReason = "config changed"
				} else {
					if currentHash != prior.InputHash {
						renderStatus = "stale"
						renderReason = "input changed"
					} else if _, err := os.Stat(seg.OutputPath); os.IsNotExist(err) {
						if _, err := os.Stat(prior.OutputPath); err == nil {
							renderStatus, renderReason, renderedPath = "rendered", "moved", prior.OutputPath
						} else {
							renderStatus, renderReason = "stale", "output missing"
						}
					} else {
						renderStatus = "rendered"
					}
				}
			}

			// Update summary
			if cacheStatus == "cached" {
				summary.Cached++
			} else {
				summary.CacheMissing++
			}
			switch renderStatus {
			case "rendered":
				summary.Rendered++
			case "stale":
				summary.Stale++
			default:
				summary.Missing++
			}

			title := sanitizeField(r.CustomFields["title"])
			if title == "" {
				title = sanitizeField(r.Title)
			}

			allRows = append(allRows, rowStatus{
				Collection:   collName,
				Index:        r.Index,
				RowID:        r.RowID,
				Duration:     r.DurationSeconds,
				RenderedPath: renderedPath,
				Title:        title,
				CacheStatus:  cacheStatus,
				RenderStatus: renderStatus,
				RenderReason: renderReason,
				SegmentPath:  seg.OutputPath,
				SourcePath:   sourcePath,
				StoredHash:   storedHash,
				ComputedHash: currentHash,
			})
		}

		summaries = append(summaries, summary)
	}

	return allRows, summaries
}

func timelineEntryLabel(e timelineEntryOutput, collections map[string]project.Collection) string {
	if e.SourceFile != "" {
		return filepath.Base(e.SourceFile)
	}
	if c, ok := collections[e.Collection]; ok && e.Index >= 1 && e.Index <= len(c.Rows) {
		row := c.Rows[e.Index-1]
		title := sanitizeField(row.CustomFields["title"])
		artist := sanitizeField(row.CustomFields["artist"])
		if title != "" && artist != "" {
			return title + " — " + artist
		}
		if title != "" {
			return title
		}
		// Fall back to link: use basename for file paths, raw value for URLs
		link := strings.Trim(row.Link, `'"`)
		if link != "" {
			if strings.HasPrefix(link, "/") || strings.HasPrefix(link, "./") {
				return filepath.Base(link)
			}
			return link
		}
	}
	return e.Collection
}

// sanitizeField strips whitespace and embedded tabs/newlines from a CSV field
// value, preventing misaligned output when a field contains the whole row.
func sanitizeField(s string) string {
	s = strings.TrimSpace(s)
	if idx := strings.IndexAny(s, "\t\n\r"); idx >= 0 {
		s = s[:idx]
	}
	return strings.TrimSpace(s)
}

func printStatusResult(projectPath string, collections map[string]project.Collection, summaries []collectionSummary, rows []rowStatus, timeline []timelineEntryOutput) {
	bold := lipgloss.NewStyle().Bold(true).Inline(true)
	faint := lipgloss.NewStyle().Faint(true).Inline(true)
	green := lipgloss.NewStyle().Foreground(lipgloss.Color("2")).Inline(true)
	yellow := lipgloss.NewStyle().Foreground(lipgloss.Color("3")).Inline(true)

	// Sort collection names for consistent color assignment
	sortedNames := make([]string, 0, len(collections))
	for name := range collections {
		sortedNames = append(sortedNames, name)
	}
	sort.Strings(sortedNames)
	collStyles := buildCollectionStyles(sortedNames)

	fmt.Println(bold.Render("Project:") + " " + projectPath)
	fmt.Println()

	// Collection summaries
	if len(summaries) > 0 {
		fmt.Println(bold.Render("Collections:"))
		for _, s := range summaries {
			style := collStyles[s.Name]
			cachePart := fmt.Sprintf("%d cached", s.Cached)
			if s.CacheMissing > 0 {
				cachePart += fmt.Sprintf(", %d missing", s.CacheMissing)
			}

			renderPart := fmt.Sprintf("%d rendered", s.Rendered)
			if s.Stale > 0 {
				renderPart += fmt.Sprintf(", %d stale", s.Stale)
			}
			if s.Missing > 0 {
				renderPart += fmt.Sprintf(", %d missing", s.Missing)
			}

			fmt.Printf("  %s  %d rows   %s   %s\n",
				style.Width(14).Render(s.Name),
				s.Total,
				cachePart,
				renderPart,
			)
		}
		fmt.Println()
	}

	// Per-row table
	if len(rows) > 0 {
		fmt.Printf("  %4s  %-14s %-30s %-10s %s\n",
			bold.Render("#"),
			bold.Render("COLLECTION"),
			bold.Render("TITLE"),
			bold.Render("CACHE"),
			bold.Render("RENDER"),
		)

		for _, r := range rows {
			style := collStyles[r.Collection]
			title := r.Title
			if len(title) > 28 {
				title = title[:25] + "..."
			}

			cacheLabel := faint.Render(r.CacheStatus)
			if r.CacheStatus == "cached" {
				cacheLabel = green.Render("cached")
			}

			renderLabel := faint.Render(r.RenderStatus)
			switch r.RenderStatus {
			case "rendered":
				renderLabel = green.Render("rendered")
			case "stale":
				reason := ""
				if r.RenderReason != "" {
					reason = " (" + r.RenderReason + ")"
				}
				renderLabel = yellow.Render("stale") + faint.Render(reason)
			}

			fmt.Printf("  %4d  %s %-30s %-10s %s\n",
				r.Index,
				style.Width(14).Render(r.Collection),
				title,
				cacheLabel,
				renderLabel,
			)
			if r.StoredHash != "" && r.StoredHash != r.ComputedHash {
				red := lipgloss.NewStyle().Foreground(lipgloss.Color("1")).Inline(true)
				fmt.Printf("        %s stored:   %s\n", faint.Render("│"), red.Render(r.StoredHash))
				fmt.Printf("        %s computed: %s\n", faint.Render("│"), red.Render(r.ComputedHash))
			}
		}
		fmt.Println()
	}

	if len(timeline) == 0 {
		fmt.Println(faint.Render("No timeline configured."))
		return
	}

	fmt.Println(bold.Render("Timeline:") + fmt.Sprintf(" %d entries", len(timeline)))
	fmt.Println()
	fmt.Printf("  %4s  %s\n", bold.Render("#"), bold.Render("Title"))

	red := lipgloss.NewStyle().Foreground(lipgloss.Color("1")).Inline(true)
	for _, e := range timeline {
		label := timelineEntryLabel(e, collections)
		style := collStyles[e.Collection]
		seg := ""
		if e.SourceFile != "" {
			// Inline file: show source file and render status with hash comparison.
			fileExists := false
			if _, err := os.Stat(e.SegmentPath); err == nil {
				fileExists = true
			}
			if !fileExists {
				seg = "  " + red.Render("not rendered")
			} else if e.StoredHash != "" && e.StoredHash == e.ComputedHash {
				seg = "  " + green.Render("✓ rendered")
			} else if e.StoredHash != "" {
				seg = "  " + yellow.Render("stale")
			} else {
				seg = "  " + green.Render("✓ rendered")
			}
		} else if e.SegmentPath != "" {
			seg = "  " + green.Render("✓") + " " + filepath.Base(e.SegmentPath)
		}
		fmt.Printf("  %4d  %s%s\n", e.Sequence, style.Render(label), seg)
		if e.SourceFile != "" && e.StoredHash != "" && e.StoredHash != e.ComputedHash {
			fmt.Printf("        %s stored:   %s\n", faint.Render("│"), red.Render(e.StoredHash))
			fmt.Printf("        %s computed: %s\n", faint.Render("│"), red.Render(e.ComputedHash))
		}
	}
}

func ensureProjectDirs(pp paths.ProjectPaths) error {
	exists, err := paths.DirExists(pp.Root)
	if err != nil {
		return fmt.Errorf("stat project dir: %w", err)
	}
	if !exists {
		return fmt.Errorf("project directory does not exist: %s", pp.Root)
	}

	if err := pp.EnsureMetaDirs(); err != nil {
		return err
	}

	return nil
}
