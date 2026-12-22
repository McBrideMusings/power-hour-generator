package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/spf13/cobra"

	"powerhour/internal/cache"
	"powerhour/internal/config"
	"powerhour/internal/library"
	"powerhour/internal/logx"
	"powerhour/internal/paths"
	"powerhour/internal/playback"
	"powerhour/internal/project"
	"powerhour/internal/render"
	"powerhour/internal/render/job"
	"powerhour/internal/render/state"
	"powerhour/internal/tools"
)

func newDoctorCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "doctor",
		Short: "Check project health",
		RunE:  runDoctor,
	}
}

type healthCheck struct {
	Name    string `json:"name"`
	Status  string `json:"status"` // "ok", "warning", "error"
	Summary string `json:"summary"`
}

func runDoctor(cmd *cobra.Command, _ []string) error {
	glogf, gcloser := logx.StartCommand("doctor")
	defer gcloser.Close()
	glogf("doctor started")

	pp, err := paths.Resolve(projectDir)
	if err != nil {
		return err
	}
	glogf("project resolved: %s", pp.Root)

	exists, err := paths.DirExists(pp.Root)
	if err != nil {
		return fmt.Errorf("stat project dir: %w", err)
	}
	if !exists {
		return fmt.Errorf("project directory does not exist: %s", pp.Root)
	}

	var checks []healthCheck

	// Tools check
	checks = append(checks, checkTools(cmd))

	// Config check
	cfg, cfgErr := config.Load(pp.ConfigFile)
	checks = append(checks, checkConfig(pp, cfg, cfgErr))

	if cfgErr != nil {
		// Can't proceed with further checks without config
		return writeDoctorResult(cmd, pp.Root, checks)
	}

	pp = paths.ApplyConfig(pp, cfg)
	pp = paths.ApplyLibrary(pp, cfg.LibraryShared(), cfg.LibraryPath())

	if check, ok := checkMtvarr(cmd.Context(), cfg); ok {
		checks = append(checks, check)
	}

	// Sources + Segments checks require collections
	if len(cfg.Collections) > 0 {
		resolver, err := project.NewCollectionResolver(cfg, pp)
		if err == nil {
			collections, loadErr := resolver.LoadCollections()
			if loadErr == nil && len(collections) > 0 {
				checks = append(checks, checkSources(pp, collections))
				checks = append(checks, checkSegments(pp, cfg, resolver, collections))
			}
		}
	}

	// Timeline check
	if len(cfg.Timeline.Sequence) > 0 {
		if len(cfg.Collections) > 0 {
			resolver, err := project.NewCollectionResolver(cfg, pp)
			if err == nil {
				collections, loadErr := resolver.LoadCollections()
				if loadErr == nil {
					checks = append(checks, checkTimeline(cfg, collections))
				}
			}
		}
	}

	for _, c := range checks {
		glogf("check %s: %s — %s", c.Name, c.Status, c.Summary)
	}
	return writeDoctorResult(cmd, pp.Root, checks)
}

func checkTools(cmd *cobra.Command) healthCheck {
	statuses, err := tools.Detect(cmd.Context())
	if err != nil {
		return healthCheck{Name: "Tools", Status: "error", Summary: err.Error()}
	}

	var satisfied, total int
	var toolInfo []string
	for _, st := range statuses {
		total++
		if st.Satisfied {
			satisfied++
			label := st.Tool
			if st.Version != "" {
				label += " " + st.Version
			}
			toolInfo = append(toolInfo, label)
		}
	}

	// Check ffmpeg filters if ffmpeg was found
	var missingFilters []string
	for _, st := range statuses {
		if st.Tool == "ffmpeg" && st.Satisfied {
			ffmpegPath := st.Path
			if ffmpegPath == "" {
				ffmpegPath = st.Paths["ffmpeg"]
			}
			if ffmpegPath != "" {
				_, missingFilters = tools.ProbeFilters(cmd.Context(), ffmpegPath, tools.RequiredFFmpegFilters)
			}
			break
		}
	}

	if satisfied == total && len(missingFilters) == 0 {
		return healthCheck{Name: "Tools", Status: "ok", Summary: joinComma(toolInfo)}
	}
	if satisfied < total {
		return healthCheck{
			Name:    "Tools",
			Status:  "error",
			Summary: fmt.Sprintf("%d of %d tools satisfied", satisfied, total),
		}
	}

	summary := fmt.Sprintf("%s (missing filters: %s)", joinComma(toolInfo), joinComma(missingFilters))
	var ffmpegMethod string
	for _, st := range statuses {
		if st.Tool == "ffmpeg" {
			ffmpegMethod = st.InstallMethod
			break
		}
	}
	suggestions := tools.FilterRemediation(missingFilters, ffmpegMethod)
	if len(suggestions) > 0 {
		summary += "\n  Suggested fix: " + joinComma(suggestions)
	}
	return healthCheck{
		Name:    "Tools",
		Status:  "warning",
		Summary: summary,
	}
}

func checkConfig(pp paths.ProjectPaths, cfg config.Config, cfgErr error) healthCheck {
	if cfgErr != nil {
		return healthCheck{Name: "Config", Status: "error", Summary: cfgErr.Error()}
	}

	validations := cfg.ValidateStrict(pp.Root, render.ValidSegmentTokens())
	var warnings, errors int
	for _, v := range validations {
		switch v.Level {
		case "warning":
			warnings++
		case "error":
			errors++
		}
	}

	nCollections := len(cfg.Collections)
	summary := fmt.Sprintf("%d collections", nCollections)

	if errors > 0 {
		return healthCheck{Name: "Config", Status: "error", Summary: fmt.Sprintf("%s; %d errors", summary, errors)}
	}
	if warnings > 0 {
		return healthCheck{Name: "Config", Status: "warning", Summary: fmt.Sprintf("%s; %d warnings", summary, warnings)}
	}
	return healthCheck{Name: "Config", Status: "ok", Summary: summary}
}

// checkMtvarr reports on the mtvarr library when a collection uses it.
func checkMtvarr(ctx context.Context, cfg config.Config) (healthCheck, bool) {
	used := false
	for _, coll := range cfg.Collections {
		used = used || coll.LibraryName() == config.LibraryMtvarr
	}
	if !used {
		return healthCheck{}, false
	}
	lib, err := library.NewMtvarr(cfg.Library.Mtvarr, os.Getenv(library.MtvarrKeyEnv))
	if err == nil {
		err = lib.Check(ctx)
	}
	if err != nil {
		return healthCheck{Name: "Library", Status: "error", Summary: err.Error()}, true
	}
	return healthCheck{Name: "Library", Status: "ok", Summary: "mtvarr answers and its share is mounted"}, true
}

func checkSources(pp paths.ProjectPaths, collections map[string]project.Collection) healthCheck {
	idx, err := cache.Load(pp)
	if err != nil {
		return healthCheck{Name: "Sources", Status: "warning", Summary: "could not load cache index"}
	}

	var total, cached int
	for _, coll := range collections {
		for _, row := range coll.Rows {
			total++
			r := row.ToRow()
			_, ok, err := job.ResolveEntryForRow(pp, idx, r)
			if err == nil && ok {
				cached++
			}
		}
	}

	if cached == total {
		return healthCheck{Name: "Sources", Status: "ok", Summary: fmt.Sprintf("%d of %d rows cached", cached, total)}
	}
	missing := total - cached
	return healthCheck{
		Name:    "Sources",
		Status:  "warning",
		Summary: fmt.Sprintf("%d of %d rows missing cached source", missing, total),
	}
}

func checkSegments(pp paths.ProjectPaths, cfg config.Config, resolver *project.CollectionResolver, collections map[string]project.Collection) healthCheck {
	rs, err := state.Load(pp.RenderStateFile)
	if err != nil {
		return healthCheck{Name: "Segments", Status: "warning", Summary: "could not load render state"}
	}

	clips, err := resolver.BuildCollectionClips(collections)
	if err == nil {
		clips, err = playback.AnnotateClipsFromProject(pp.Root, cfg, collections, clips)
	}
	if err != nil {
		return healthCheck{Name: "Segments", Status: "error", Summary: err.Error()}
	}

	tmpl := cfg.SegmentFilenameTemplate()
	var segments []render.Segment
	for _, collClip := range clips {
		clip := collClip.Clip
		clip.Row.DurationSeconds = clip.DurationSeconds
		if clip.Row.Index <= 0 {
			clip.Row.Index = clip.TypeIndex
			if clip.Row.Index <= 0 {
				clip.Row.Index = clip.Sequence
			}
		}

		seg := render.Segment{
			Clip:     clip,
			Overlays: collClip.Overlays,
		}

		outputDir := collClip.OutputDir
		if !filepath.IsAbs(outputDir) {
			outputDir = filepath.Join(pp.SegmentsDir, outputDir)
		}
		seg.OutputPath = filepath.Join(outputDir, render.SegmentBaseName(tmpl, seg)+".mp4")
		segments = append(segments, seg)
	}

	actions := state.DetectChanges(rs, segments, cfg, tmpl, false)
	var rendered, staleCount, missingCount int
	for _, a := range actions {
		// A renamed segment is rendered — its file exists, just under the
		// name the previous order gave it.
		if a.Action == state.ActionSkip || a.Action == state.ActionRename {
			rendered++
		} else {
			switch a.Reason {
			case state.ReasonNew, state.ReasonOutputMissing:
				missingCount++
			default:
				staleCount++
			}
		}
	}

	total := len(actions)
	if rendered == total {
		return healthCheck{Name: "Segments", Status: "ok", Summary: fmt.Sprintf("%d segments rendered", rendered)}
	}

	parts := []string{}
	if staleCount > 0 {
		parts = append(parts, fmt.Sprintf("%d stale", staleCount))
	}
	if missingCount > 0 {
		parts = append(parts, fmt.Sprintf("%d missing", missingCount))
	}
	return healthCheck{
		Name:    "Segments",
		Status:  "warning",
		Summary: joinComma(parts),
	}
}

func checkTimeline(cfg config.Config, collections map[string]project.Collection) healthCheck {
	entries, err := project.ResolveTimeline(cfg.Timeline, collections)
	if err != nil {
		return healthCheck{Name: "Timeline", Status: "error", Summary: err.Error()}
	}
	return healthCheck{Name: "Timeline", Status: "ok", Summary: fmt.Sprintf("%d entries", len(entries))}
}

func writeDoctorResult(cmd *cobra.Command, projectRoot string, checks []healthCheck) error {
	if outputJSON {
		data, err := json.MarshalIndent(checks, "", "  ")
		if err != nil {
			return err
		}
		fmt.Fprintln(cmd.OutOrStdout(), string(data))
		return nil
	}

	bold := lipgloss.NewStyle().Bold(true).Inline(true)
	green := lipgloss.NewStyle().Foreground(lipgloss.Color("2")).Inline(true)
	yellow := lipgloss.NewStyle().Foreground(lipgloss.Color("3")).Inline(true)
	red := lipgloss.NewStyle().Foreground(lipgloss.Color("1")).Inline(true)

	out := cmd.OutOrStdout()
	fmt.Fprintln(out, bold.Render("PROJECT HEALTH:")+" "+projectRoot)

	for _, c := range checks {
		var statusStr string
		switch c.Status {
		case "ok":
			statusStr = green.Render("OK")
		case "warning":
			statusStr = yellow.Render("WARN")
		case "error":
			statusStr = red.Render("ERROR")
		}
		fmt.Fprintf(out, "  %-12s %s    %s\n", c.Name+":", statusStr, c.Summary)
	}

	return nil
}

func joinComma(items []string) string {
	return strings.Join(items, ", ")
}
