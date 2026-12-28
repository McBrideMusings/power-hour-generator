package library

import (
	"context"
	"fmt"
	"net/url"
	"path/filepath"
	"strconv"
)

// Catalogued is one video of the mtvarr catalog as a person browses it.
type Catalogued struct {
	ID        int     `json:"id"`
	YouTubeID string  `json:"youtube_id"`
	Title     string  `json:"title"`
	Artist    string  `json:"artist"`
	Album     string  `json:"album"`
	Kind      string  `json:"kind"`
	Version   string  `json:"version"`
	Year      int     `json:"year"`
	Seconds   float64 `json:"seconds"`
	Width     int     `json:"width"`
	Height    int     `json:"height"`
	Path      string  `json:"path"` // on this machine, "" when the catalog holds no file
}

type mtvarrBrowsed struct {
	ID        int     `json:"id"`
	Title     string  `json:"title"`
	YouTubeID *string `json:"youtube_id"`
	Version   *string `json:"version"`
	Kind      string  `json:"kind"`
	Year      *int    `json:"year"`
	Artist    struct {
		Name string `json:"name"`
	} `json:"artist"`
	Song struct {
		Album *string `json:"album"`
	} `json:"song"`
	File *struct {
		RelativePath string   `json:"relative_path"`
		Duration     *float64 `json:"duration_seconds"`
		Width        *int     `json:"width"`
		Height       *int     `json:"height"`
	} `json:"file"`
}

func (m *Mtvarr) catalogued(v mtvarrBrowsed) Catalogued {
	c := Catalogued{ID: v.ID, Title: v.Title, Artist: v.Artist.Name, Kind: v.Kind}
	if v.YouTubeID != nil {
		c.YouTubeID = *v.YouTubeID
	}
	if v.Version != nil {
		c.Version = *v.Version
	}
	if v.Year != nil {
		c.Year = *v.Year
	}
	if v.Song.Album != nil {
		c.Album = *v.Song.Album
	}
	if v.File != nil {
		if v.File.Duration != nil {
			c.Seconds = *v.File.Duration
		}
		if rel := filepath.FromSlash(v.File.RelativePath); filepath.IsLocal(rel) {
			c.Path = filepath.Join(m.mount, rel)
		}
		if v.File.Width != nil && v.File.Height != nil {
			c.Width, c.Height = *v.File.Width, *v.File.Height
		}
	}
	return c
}

// Browse lists catalog videos with a file. query is one of mtvarr's filters,
// for example q or youtube_id. It only reads.
func (m *Mtvarr) Browse(ctx context.Context, query url.Values) ([]Catalogued, error) {
	query.Set("has_file", "true")
	var found []mtvarrBrowsed
	if err := m.get(ctx, "videos", query, &found); err != nil {
		return nil, err
	}
	out := make([]Catalogued, 0, len(found))
	for _, v := range found {
		out = append(out, m.catalogued(v))
	}
	return out, nil
}

// Search lists up to limit videos mtvarr's own search finds.
func (m *Mtvarr) Search(ctx context.Context, text string, limit int) ([]Catalogued, error) {
	return m.Browse(ctx, url.Values{"q": {text}, "limit": {strconv.Itoa(limit)}})
}

// Video is the catalog's video with this id.
func (m *Mtvarr) Video(ctx context.Context, id int) (Catalogued, error) {
	var one mtvarrBrowsed
	if err := m.get(ctx, "videos/"+strconv.Itoa(id), url.Values{}, &one); err != nil {
		return Catalogued{}, err
	}
	out := m.catalogued(one)
	if out.Path == "" {
		return out, fmt.Errorf("catalog video %d has no file", id)
	}
	return out, nil
}
