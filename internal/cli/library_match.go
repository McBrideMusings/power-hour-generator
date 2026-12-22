package cli

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"

	xterm "github.com/charmbracelet/x/term"
	"github.com/spf13/cobra"

	"powerhour/internal/cache"
	"powerhour/internal/config"
	"powerhour/internal/library"
	"powerhour/internal/logx"
	"powerhour/internal/paths"
	"powerhour/internal/project"
	"powerhour/internal/tui"
	"powerhour/pkg/csvplan"
)

var (
	matchCollection string
	matchIndexArg   []string
	matchAccept     []string
	matchDecline    []string
)

func newLibraryMatchCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "match",
		Short: "Decide whether library videos are the ones your rows link to",
		Long: `Lists rows whose YouTube video is not in the collection's library while the
library holds a video of the same artist and title, with both lengths.

Yes records the YouTube id on the library's video, so every later lookup finds
it. No remembers that they differ, and the next fetch downloads the row's video.

Scripts pass each decision as <youtube-id>=<library-id>, both shown by --json.`,
		RunE: runLibraryMatch,
	}
	cmd.Flags().StringVar(&matchCollection, "collection", "", "Only this collection")
	cmd.Flags().StringSliceVar(&matchIndexArg, "index", nil, "Only these plan rows (n or n-m)")
	cmd.Flags().StringArrayVar(&matchAccept, "accept", nil, "Same video: <youtube-id>=<library-id>")
	cmd.Flags().StringArrayVar(&matchDecline, "decline", nil, "Different video: <youtube-id>=<library-id>")
	return cmd
}

type matchCandidate struct {
	LibraryID string  `json:"library_id"`
	Artist    string  `json:"artist"`
	Title     string  `json:"title"`
	Duration  float64 `json:"duration_seconds,omitempty"`
	Path      string  `json:"path"`
	Decision  string  `json:"decision,omitempty"` // accepted or declined
}

type matchRow struct {
	Collection string           `json:"collection"`
	Index      int              `json:"index"`
	Label      string           `json:"label"`
	Library    string           `json:"library"`
	YouTubeID  string           `json:"youtube_id"`
	Duration   float64          `json:"duration_seconds,omitempty"`
	Candidates []matchCandidate `json:"candidates"`
	Error      string           `json:"error,omitempty"`

	row csvplan.Row
}

func parseMatchDecisions(accept, decline []string) (map[[2]string]bool, error) {
	out := map[[2]string]bool{}
	add := func(raw string, same bool) error {
		id, ref, ok := strings.Cut(strings.TrimSpace(raw), "=")
		if !ok || !cache.LooksLikeYouTubeID(id) || ref == "" {
			return fmt.Errorf("decision %q must be <youtube-id>=<library-id>", raw)
		}
		if prior, dup := out[[2]string{id, ref}]; dup && prior != same {
			return fmt.Errorf("%q is both accepted and declined", raw)
		}
		out[[2]string{id, ref}] = same
		return nil
	}
	for _, raw := range accept {
		if err := add(raw, true); err != nil {
			return nil, err
		}
	}
	for _, raw := range decline {
		if err := add(raw, false); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func runLibraryMatch(cmd *cobra.Command, _ []string) error {
	glogf, gcloser := logx.StartCommand("library-match")
	defer gcloser.Close()

	decisions, err := parseMatchDecisions(matchAccept, matchDecline)
	if err != nil {
		return err
	}

	ctx := cmd.Context()
	status := tui.NewStatusWriter(cmd.ErrOrStderr())
	defer status.Stop()
	status.Update("Loading project...")
	pp, err := paths.Resolve(projectDir)
	if err != nil {
		return err
	}
	cfg, err := config.Load(pp.ConfigFile)
	if err != nil {
		return err
	}
	pp = paths.ApplyConfig(pp, cfg)
	pp = paths.ApplyLibrary(pp, cfg.LibraryShared(), cfg.LibraryPath())

	rows, err := matchableRows(pp, cfg)
	if err != nil {
		return err
	}
	if len(decisions) > 0 {
		wanted := map[string]bool{}
		for d := range decisions {
			wanted[d[0]] = true
		}
		rows = slices.DeleteFunc(rows, func(r project.CollectionPlanRow) bool {
			return !wanted[cache.ExtractYouTubeID(r.Row.Link)]
		})
	}

	svc, err := newCacheServiceWithStatus(ctx, pp, nil, nil, status.Update)
	if err != nil {
		return err
	}
	pp = svc.Paths
	idx, err := cache.Load(pp)
	if err != nil {
		return err
	}

	var pending []matchRow
	failures := 0
	for i, r := range rows {
		status.Update(fmt.Sprintf("Checking %s %03d (%d of %d)...", r.CollectionName, r.Row.Index, i+1, len(rows)))
		m, err := svc.PendingMatch(ctx, idx, r.Row, r.CollectionName)
		if m == nil && err == nil {
			continue
		}
		mr := matchRow{Collection: r.CollectionName, Index: r.Row.Index, Label: strings.Trim(r.Row.Artist+" – "+r.Row.Title, " –"), row: r.Row, Candidates: []matchCandidate{}}
		if err != nil {
			failures++
			mr.Error = err.Error()
		} else {
			mr.Library, mr.YouTubeID, mr.Duration = m.Library, m.VideoID, m.Duration
			for _, c := range m.Candidates {
				mr.Candidates = append(mr.Candidates, matchCandidate{LibraryID: c.Ref, Artist: c.Artist, Title: c.Title, Duration: c.Duration, Path: c.Path})
			}
		}
		pending = append(pending, mr)
	}
	status.Stop()
	glogf("library match: %d rows checked, %d pending", len(rows), len(pending))

	ask := func(matchRow, matchCandidate) (same, answered bool, err error) { return false, false, nil }
	switch {
	case len(decisions) > 0:
		ask = func(r matchRow, c matchCandidate) (bool, bool, error) {
			key := [2]string{r.YouTubeID, c.LibraryID}
			same, ok := decisions[key]
			delete(decisions, key)
			return same, ok, nil
		}
	case !outputJSON && xterm.IsTerminal(os.Stdin.Fd()):
		in := bufio.NewReader(cmd.InOrStdin())
		ask = func(r matchRow, c matchCandidate) (bool, bool, error) {
			return askMatch(cmd.OutOrStdout(), in, r, c)
		}
	}

	for i := range pending {
		r := &pending[i]
		for j := range r.Candidates {
			c := &r.Candidates[j]
			same, answered, err := ask(*r, *c)
			if err != nil {
				return err
			}
			if !answered {
				continue
			}
			if !same {
				idx.Decline(r.YouTubeID, c.LibraryID)
				c.Decision = "declined"
				if err := cache.Save(pp, idx); errors.Is(err, cache.ErrLocalCopyKept) {
					fmt.Fprintf(cmd.ErrOrStderr(), "warning: %v\n", err)
				} else if err != nil {
					return err
				}
				continue
			}
			if _, err := svc.AcceptMatch(ctx, idx, r.row, r.Collection, r.YouTubeID, c.LibraryID); err != nil {
				failures++
				r.Error = err.Error()
				break
			}
			c.Decision = "accepted"
			if err := cache.Save(pp, idx); errors.Is(err, cache.ErrLocalCopyKept) {
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: %v\n", err)
			} else if err != nil {
				return err
			}
			break // one library video per YouTube id
		}
	}

	if err := writeMatches(cmd.OutOrStdout(), pending); err != nil {
		return err
	}
	for d := range decisions {
		return fmt.Errorf("%s=%s is not waiting on a decision", d[0], d[1])
	}
	if failures > 0 {
		return fmt.Errorf("%d rows could not be checked or matched", failures)
	}
	return nil
}

func matchableRows(pp paths.ProjectPaths, cfg config.Config) ([]project.CollectionPlanRow, error) {
	if matchCollection != "" {
		if _, ok := cfg.Collections[matchCollection]; !ok {
			return nil, fmt.Errorf("collection %q not found in configuration", matchCollection)
		}
	}
	resolver, err := project.NewCollectionResolver(cfg, pp)
	if err != nil {
		return nil, err
	}
	collections, err := resolver.LoadCollections()
	if err != nil {
		return nil, err
	}
	for name := range collections {
		if (matchCollection != "" && name != matchCollection) || cfg.Collections[name].LibraryName() == config.LibraryFolder {
			delete(collections, name)
		}
	}
	rows := slices.DeleteFunc(project.FlattenCollections(collections), func(r project.CollectionPlanRow) bool { return !isRemoteLink(r.Row.Link) })
	if len(matchIndexArg) > 0 {
		return filterCollectionRowsByIndexArgs(rows, matchIndexArg)
	}
	return rows, nil
}

func askMatch(out io.Writer, in *bufio.Reader, r matchRow, c matchCandidate) (same, answered bool, err error) {
	fmt.Fprintf(out, "\n%s %03d  %s\n", r.Collection, r.Index, r.Label)
	fmt.Fprintf(out, "  your link    %-8s  https://www.youtube.com/watch?v=%s\n", library.FormatLength(r.Duration), r.YouTubeID)
	fmt.Fprintf(out, "  in %-8s  %-8s  %s\n", r.Library, library.FormatLength(c.Duration), c.Path)
	for {
		fmt.Fprint(out, "Same video? [y]es / [n]o / [s]kip: ")
		line, readErr := in.ReadString('\n')
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "y", "yes":
			return true, true, nil
		case "n", "no":
			return false, true, nil
		case "s", "skip":
			return false, false, nil
		}
		if readErr != nil {
			return false, false, nil
		}
	}
}

func writeMatches(out io.Writer, rows []matchRow) error {
	if outputJSON {
		if rows == nil {
			rows = []matchRow{}
		}
		return json.NewEncoder(out).Encode(rows)
	}
	if len(rows) == 0 {
		fmt.Fprintln(out, "No matches to decide.")
		return nil
	}
	for _, r := range rows {
		head := fmt.Sprintf("%s %03d  %s", r.Collection, r.Index, r.Label)
		if r.Error != "" {
			fmt.Fprintf(out, "%s: %s\n", head, r.Error)
		}
		for _, c := range r.Candidates {
			decision := c.Decision
			if decision == "" {
				decision = "undecided"
			}
			fmt.Fprintf(out, "%s: %s (yours %s, %s %s has %s)\n", head, decision,
				library.FormatLength(r.Duration), r.Library, strconv.Quote(c.LibraryID), library.FormatLength(c.Duration))
		}
	}
	return nil
}
