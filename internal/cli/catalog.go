package cli

import (
	"cmp"
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"powerhour/internal/cache"
	"powerhour/internal/library"
	"powerhour/internal/project"
	"powerhour/internal/sheet"
	"powerhour/pkg/csvplan"
)

type catalogResult struct {
	library.Catalogued
	InShow bool `json:"in_show"`
}

// linkResult is what a pasted link turns out to be.
type linkResult struct {
	Link      string              `json:"link"`
	YouTubeID string              `json:"youtube_id"`
	Title     string              `json:"title"`  // the song's, as suggested
	Artist    string              `json:"artist"` // as suggested
	Video     string              `json:"video"`  // the video's own title
	Channel   string              `json:"channel"`
	Seconds   float64             `json:"seconds"`
	Catalog   *library.Catalogued `json:"catalog"` // the catalog's copy, when it holds one
	InShow    bool                `json:"in_show"`
}

var videoNoise = regexp.MustCompile(`(?i)\s*[\(\[][^\)\]]*(official|video|audio|lyric|visualizer|remaster|4k|hd)[^\)\]]*[\)\]]`)

// songName guesses the artist and title of a video, which names them "Artist - Title (Official Video)".
func songName(info cache.RemoteIDInfo) (artist, title string) {
	if info.Artist != "" && info.Track != "" {
		return info.Artist, info.Track
	}
	name := strings.TrimSpace(videoNoise.ReplaceAllString(info.Title, ""))
	if a, t, ok := strings.Cut(name, " - "); ok {
		return strings.TrimSpace(a), strings.TrimSpace(t)
	}
	return strings.TrimSuffix(cmp.Or(info.Artist, info.Channel, info.Uploader), " - Topic"), name
}

func lookupLink(ctx context.Context, cmd *cobra.Command, collection, link string) (linkResult, error) {
	pp, cfg, coll, err := loadCollection(collection)
	if err != nil {
		return linkResult{}, err
	}
	catalog, err := openCatalog(pp, cfg, collection)
	if err != nil {
		return linkResult{}, err
	}
	out := linkResult{Link: strings.TrimSpace(link), YouTubeID: cache.ExtractYouTubeID(link)}
	if out.YouTubeID != "" {
		out.Link = youTubeLink(out.YouTubeID)
		if out.Catalog, err = catalogByYouTube(ctx, catalog, out.YouTubeID); err != nil {
			return out, err
		}
	} else if !strings.HasPrefix(out.Link, "http://") && !strings.HasPrefix(out.Link, "https://") {
		return out, fmt.Errorf("%q is not a link", link)
	}
	out.InShow = inShow(coll, out.Link)
	if out.Catalog != nil {
		out.Title, out.Artist, out.Video, out.Seconds = out.Catalog.Title, out.Catalog.Artist, out.Catalog.Title, out.Catalog.Seconds
		return out, nil
	}
	svc, err := newCacheServiceWithStatus(ctx, pp, nil, nil, nil)
	if err != nil {
		return out, err
	}
	info, err := svc.QueryRemoteID(ctx, out.Link)
	if err != nil {
		return out, err
	}
	out.Artist, out.Title = songName(info)
	out.Video, out.Channel, out.Seconds = info.Title, cmp.Or(info.Channel, info.Uploader), info.Duration
	return out, nil
}

func newCatalogCmd() *cobra.Command {
	var collection, link, file, title, artist, start string
	var video int
	cmd := &cobra.Command{Use: "catalog", Short: "Search the music video catalog, and add its videos or a link to a collection"}
	cmd.PersistentFlags().StringVar(&collection, "collection", "songs", "Collection name")

	search := &cobra.Command{
		Use: "search <text>", Short: "List catalog videos matching the text", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			pp, cfg, coll, err := loadCollection(collection)
			if err != nil {
				return err
			}
			catalog, err := openCatalog(pp, cfg, collection)
			if err != nil {
				return err
			}
			found, err := catalog.Search(cmd.Context(), args[0], 30)
			if err != nil {
				return err
			}
			out := []catalogResult{}
			for _, v := range found {
				held := v.Path
				if v.YouTubeID != "" {
					held = youTubeLink(v.YouTubeID)
				}
				out = append(out, catalogResult{v, inShow(coll, held)})
			}
			if outputJSON {
				return writeJSON(cmd.OutOrStdout(), out)
			}
			for _, v := range out {
				fmt.Fprintf(cmd.OutOrStdout(), "%d\t%s – %s\n", v.ID, v.Artist, v.Title)
			}
			return nil
		},
	}

	lookup := &cobra.Command{
		Use: "lookup <link>", Short: "Say what a link plays and whether the catalog holds it; adds nothing", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			out, err := lookupLink(cmd.Context(), cmd, collection, args[0])
			if err != nil {
				return err
			}
			if outputJSON {
				return writeJSON(cmd.OutOrStdout(), out)
			}
			held := "not in the catalog"
			if out.Catalog != nil {
				held = "in the catalog"
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s – %s, %s\n", out.Artist, out.Title, held)
			return nil
		},
	}

	add := &cobra.Command{
		Use:   "add (--link <url> | --video <id> | --file <path>)",
		Short: "Add one song to a collection; `fetch` then downloads it if the catalog lacks it",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			pp, cfg, coll, err := loadCollection(collection)
			if err != nil {
				return err
			}
			// What the catalog or the video says, which a given name is an edit of.
			held := map[string]string{}
			var target string
			switch {
			case video > 0:
				catalog, err := openCatalog(pp, cfg, collection)
				if err != nil {
					return err
				}
				found, err := catalog.Video(cmd.Context(), video)
				if err != nil {
					return err
				}
				target = found.Path
				if found.YouTubeID != "" {
					target = youTubeLink(found.YouTubeID)
				}
				held["title"], held["artist"] = found.Title, found.Artist
			case link != "":
				found, err := lookupLink(cmd.Context(), cmd, collection, link)
				if err != nil {
					return err
				}
				target = found.Link
				held["title"], held["artist"] = found.Title, found.Artist
				// A new download makes its catalog entry under the names confirmed here.
				if found.Catalog == nil {
					held["title"], held["artist"] = cmp.Or(title, found.Title), cmp.Or(artist, found.Artist)
				}
			case file != "":
				if target, err = filepath.Abs(file); err != nil {
					return err
				}
				held["title"] = strings.TrimSuffix(filepath.Base(file), filepath.Ext(file))
			default:
				return fmt.Errorf("give one of --link, --video or --file")
			}
			if inShow(coll, target) {
				return fmt.Errorf("that video is already in the show")
			}
			row := project.BuildCollectionRow(coll, target)
			// Every column is recorded, so that a value typed later is known from one the row started with.
			for _, column := range coll.Headers {
				if _, ok := held[column]; !ok && column != "id" && !slices.Contains(sheet.CatalogColumns, column) {
					held[column] = row.CustomFields[column]
				}
			}
			held[cmp.Or(project.CollectionOptionsForConfig(coll).LinkHeader, "link")] = target
			row.RowID = csvplan.NewRowID(coll.Rows)
			row.CustomFields["id"] = row.RowID
			values := map[string]string{"title": cmp.Or(title, held["title"]), "artist": cmp.Or(artist, held["artist"])}
			if start != "" {
				values[cmp.Or(project.CollectionOptionsForConfig(coll).StartHeader, "start_time")] = start
			}
			for _, column := range []string{"title", "artist", "start_time"} {
				if v, ok := values[column]; ok && (v != "" || column == "title") {
					if err := setValue(coll, &row, column, v); err != nil {
						return err
					}
				}
			}
			if err := sheet.SaveAdded(coll.Plan, row.RowID, held); err != nil {
				return err
			}
			if err := project.WriteCollectionPlan(project.AppendCollectionRows(coll, []csvplan.CollectionRow{row})); err != nil {
				return err
			}
			if outputJSON {
				return writeJSON(cmd.OutOrStdout(), map[string]string{"collection": collection, "row_id": row.RowID, "title": row.CustomFields["title"]})
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Added %s to %s as %s\n", row.CustomFields["title"], collection, row.RowID)
			return nil
		},
	}
	add.Flags().StringVar(&link, "link", "", "Video address")
	add.Flags().IntVar(&video, "video", 0, "Catalog video id, from `catalog search`")
	add.Flags().StringVar(&file, "file", "", "A video file of your own")
	add.Flags().StringVar(&title, "title", "", "Title, when not the video's")
	add.Flags().StringVar(&artist, "artist", "", "Artist, when not the video's")
	add.Flags().StringVar(&start, "start", "", "Start time, for example 1:15")
	add.MarkFlagsMutuallyExclusive("link", "video", "file")

	cmd.AddCommand(search, lookup, add)
	return cmd
}

// rowDetails is everything known about one row, for a person to read and edit.
type rowDetails struct {
	Collection string            `json:"collection"`
	RowID      string            `json:"row_id"`
	Columns    []string          `json:"columns"`
	Values     map[string]string `json:"values"`
	sheet.Origin
	Video      *library.Catalogued `json:"video"`
	VideoError string              `json:"video_error,omitempty"`
}

func newDetailsCmd() *cobra.Command {
	var collection string
	cmd := &cobra.Command{
		Use: "details <row-id>", Short: "Show every value of one row, where each came from and its catalog video", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			pp, cfg, coll, err := loadCollection(collection)
			if err != nil {
				return err
			}
			i, err := rowIndex(coll, args[0])
			if err != nil {
				return err
			}
			row := coll.Rows[i]
			origins, err := sheet.Origins(coll, coll.Config.Sheet)
			if err != nil {
				return err
			}
			out := rowDetails{Collection: collection, RowID: row.RowID, Values: map[string]string{}, Origin: origins[row.RowID]}
			linkHeader := cmp.Or(project.CollectionOptionsForConfig(coll).LinkHeader, "link")
			for _, name := range append(slices.Clone(coll.Headers), linkHeader) {
				if name != "id" && !slices.Contains(out.Columns, name) {
					out.Columns = append(out.Columns, name)
				}
			}
			if coll.Config.LibraryName() == "mtvarr" {
				for _, name := range append([]string{"title", "artist", "name", "start_time", "duration"}, sheet.CatalogColumns...) {
					if !slices.Contains(out.Columns, name) {
						out.Columns = append(out.Columns, name)
					}
				}
				// The row's own values are shown even while the catalog does not answer.
				catalog, err := openCatalog(pp, cfg, collection)
				if err == nil {
					out.Video, err = catalogByYouTube(cmd.Context(), catalog, cache.ExtractYouTubeID(row.Link))
				}
				if err != nil {
					out.VideoError = err.Error()
				}
			}
			for _, name := range out.Columns {
				out.Values[name] = sheet.Value(coll, row, name)
			}
			if outputJSON {
				return writeJSON(cmd.OutOrStdout(), out)
			}
			for _, name := range out.Columns {
				fmt.Fprintf(cmd.OutOrStdout(), "%-12s %s\n", name, out.Values[name])
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&collection, "collection", "songs", "Collection name")
	return cmd
}
