package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"powerhour/internal/cache"
	"powerhour/internal/config"
	"powerhour/internal/library"
	"powerhour/internal/paths"
	"powerhour/internal/project"
	"powerhour/internal/sheet"
	"powerhour/pkg/csvplan"
)

// loadCollection opens one collection of the project for reading or changing.
func loadCollection(name string) (paths.ProjectPaths, config.Config, project.Collection, error) {
	var coll project.Collection
	pp, err := paths.Resolve(projectDir)
	if err != nil {
		return pp, config.Config{}, coll, err
	}
	cfg, err := config.Load(pp.ConfigFile)
	if err != nil {
		return pp, cfg, coll, err
	}
	pp = paths.ApplyConfig(pp, cfg)
	resolver, err := project.NewCollectionResolver(cfg, pp)
	if err != nil {
		return pp, cfg, coll, err
	}
	collections, err := resolver.LoadCollections()
	if err != nil {
		return pp, cfg, coll, err
	}
	coll, ok := collections[name]
	if !ok {
		return pp, cfg, coll, fmt.Errorf("collection %q not found", name)
	}
	return pp, cfg, coll, nil
}

func rowIndex(coll project.Collection, id string) (int, error) {
	i := slices.IndexFunc(coll.Rows, func(r csvplan.CollectionRow) bool { return r.RowID == id })
	if i < 0 {
		return 0, fmt.Errorf("collection %q has no row with id %q", coll.Name, id)
	}
	return i, nil
}

// setValue writes one column of a row, checking the columns that are read as numbers or times.
// An empty value of an optional column removes it.
func setValue(coll project.Collection, row *csvplan.CollectionRow, column, value string) error {
	opts := project.CollectionOptionsForConfig(coll)
	linkHeader := cmp.Or(opts.LinkHeader, "link")
	startHeader := cmp.Or(opts.StartHeader, "start_time")
	durationHeader := cmp.Or(opts.DurationHeader, "duration")
	value = strings.TrimSpace(value)
	switch column {
	case "id", "":
		return fmt.Errorf("%q cannot be changed", column)
	case linkHeader:
		if value == "" {
			return fmt.Errorf("a row needs a link")
		}
		row.Link = value
	case startHeader:
		value = cmp.Or(value, "0:00")
		at, err := csvplan.ParseStartTime(value)
		if err != nil {
			return err
		}
		row.Start, row.StartRaw = at, value
	case durationHeader:
		if strings.Contains(value, ":") {
			at, err := csvplan.ParseStartTime(value)
			if err != nil {
				return err
			}
			value = csvplan.FormatDuration(at.Seconds())
		}
		seconds, err := csvplan.ParseDuration(value)
		if err != nil {
			return err
		}
		row.DurationSeconds = seconds
		value = csvplan.FormatDuration(seconds)
	case "title":
		if value == "" {
			return fmt.Errorf("a song needs a title")
		}
	case "year":
		if year, err := strconv.Atoi(value); value != "" && (err != nil || year < 1) {
			return fmt.Errorf("year %q is not a year", value)
		}
	}
	if value == "" && slices.Contains(sheet.CatalogColumns, column) {
		delete(row.CustomFields, column)
		return nil
	}
	if row.CustomFields == nil {
		row.CustomFields = map[string]string{}
	}
	row.CustomFields[column] = value
	return nil
}

// openCatalog is the collection's mtvarr catalog.
func openCatalog(pp paths.ProjectPaths, cfg config.Config, collection string) (*library.Mtvarr, error) {
	lib, err := library.Open(cfg, collection, pp.CacheDir)
	if err != nil {
		return nil, err
	}
	m, ok := lib.(*library.Mtvarr)
	if !ok {
		return nil, fmt.Errorf("collection %q does not use the music video catalog", collection)
	}
	return m, nil
}

func catalogByYouTube(ctx context.Context, m *library.Mtvarr, id string) (*library.Catalogued, error) {
	if id == "" {
		return nil, nil
	}
	found, err := m.Browse(ctx, url.Values{"youtube_id": {id}})
	if err != nil {
		return nil, err
	}
	for _, v := range found {
		if v.YouTubeID == id {
			return &v, nil
		}
	}
	return nil, nil
}

func youTubeLink(id string) string { return "https://www.youtube.com/watch?v=" + id }

// sameVideo compares two links as the videos they play.
func sameVideo(a, b string) bool {
	if x := cache.ExtractYouTubeID(a); x != "" {
		return x == cache.ExtractYouTubeID(b)
	}
	return strings.TrimSpace(a) == strings.TrimSpace(b)
}

func inShow(coll project.Collection, link string) bool {
	return slices.ContainsFunc(coll.Rows, func(r csvplan.CollectionRow) bool { return link != "" && sameVideo(r.Link, link) })
}

func writeJSON(w interface{ Write([]byte) (int, error) }, v any) error {
	return json.NewEncoder(w).Encode(v)
}
