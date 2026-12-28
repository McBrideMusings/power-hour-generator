// Package sheet keeps a collection's plan in step with a tab of a shared
// Google Sheet. It reads the tab, says which rows differ, and writes the
// differences into the plan when asked to.
//
// What the tab held at the last sync is kept beside the plan (`songs.yaml` has
// `songs.sheet.yaml`), so only what changed in the sheet is brought over: a
// start time edited in the plan, or a row taken out of it, stays as it is.
package sheet

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"powerhour/internal/cache"
	"powerhour/internal/project"
	"powerhour/pkg/csvplan"
)

const (
	readTimeout = 20 * time.Second
	maxBytes    = 10 << 20
)

// ErrChanged is returned by Sync when the sheet no longer holds the changes
// the caller was shown.
var ErrChanged = errors.New("the sheet has changed since these changes were listed")

var googleTab = regexp.MustCompile(`^/spreadsheets/d/([\w-]+)`)

// exportURL turns the address of a Google Sheet tab into the one that answers
// with the tab as CSV. Any other address is read as it is.
func exportURL(source string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(source))
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", fmt.Errorf("sheet %q is not an http address", source)
	}
	if u.Hostname() != "docs.google.com" {
		return u.String(), nil
	}
	m := googleTab.FindStringSubmatch(u.Path)
	if m == nil {
		return "", fmt.Errorf("sheet %q is not the address of a Google Sheet", source)
	}
	gid := u.Query().Get("gid")
	if fragment, err := url.ParseQuery(u.Fragment); err == nil && gid == "" {
		gid = fragment.Get("gid")
	}
	if gid == "" {
		// Without one Google answers with whichever tab is first that day.
		return "", fmt.Errorf("sheet %q names no tab: open the tab and copy its address, which ends in gid=", source)
	}
	return "https://docs.google.com/spreadsheets/d/" + m[1] + "/export?format=csv&gid=" + url.QueryEscape(gid), nil
}

// Read fetches the tab's cells.
func Read(ctx context.Context, source string) ([][]string, error) {
	address, err := exportURL(source)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("the sheet could not be reached: %w", err)
	}
	defer resp.Body.Close()
	kind := resp.Header.Get("Content-Type")
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden,
		resp.StatusCode == http.StatusOK && strings.HasPrefix(kind, "text/html"):
		// Google answers a private sheet with its sign-in page.
		return nil, errors.New("the sheet is not shared with everyone who has its link")
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone:
		return nil, errors.New("the sheet was not found: it was deleted, or its link is wrong")
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("the sheet answered HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("the sheet could not be read: %w", err)
	}
	if len(data) > maxBytes {
		return nil, errors.New("the sheet is larger than 10 MB")
	}
	r := csv.NewReader(bytes.NewReader(data))
	r.FieldsPerRecord = -1
	cells, err := r.ReadAll()
	if err != nil {
		return nil, fmt.Errorf("the sheet could not be read: %w", err)
	}
	return cells, nil
}

// Field is one column's change. From is what the plan holds, To what the sheet does.
type Field struct {
	Column string `json:"column"`
	From   string `json:"from"`
	To     string `json:"to"`
	// Edited is set when From was typed in the plan: syncing keeps it, and only records what the sheet now holds.
	Edited bool `json:"edited,omitempty"`
}

// Change is one row that syncing adds, changes or removes.
type Change struct {
	Kind   string            `json:"kind"` // "add", "change" or "remove"
	RowID  string            `json:"row_id,omitempty"`
	Label  string            `json:"label"`
	Fields []Field           `json:"fields,omitempty"`
	Values map[string]string `json:"values,omitempty"` // an added or removed row's columns
}

// Note is a row that differs and that syncing leaves as it is.
type Note struct {
	Label  string `json:"label"`
	Reason string `json:"reason"`
}

// Report is how the sheet differs from the plan.
type Report struct {
	Collection string   `json:"collection"`
	Source     string   `json:"source"`
	Changes    []Change `json:"changes"`
	// Waiting are the sheet's rows that cannot be synced yet.
	Waiting []Note `json:"waiting"`
	// Kept are the rows that differ because the plan was edited, not the sheet.
	Kept []Note `json:"kept"`
	// Digest stands for exactly these changes; Sync takes it back.
	Digest string `json:"digest"`

	// agreed are the sheet's rows that match a plan row no sync has recorded.
	agreed []map[string]string
}

// base is what the sheet held at the last sync, each row under its plan row's id.
type base struct {
	Source string              `yaml:"source"`
	Rows   []map[string]string `yaml:"rows"`
	// Moved holds, by row id and column, the value the sheet had before it changed under an edit of the plan.
	Moved map[string]map[string]string `yaml:"moved,omitempty"`

	// added holds what each row added here took from the catalog.
	added map[string]map[string]string
}

// BasePath is where the last synced sheet is kept for a plan.
func BasePath(plan string) string {
	return strings.TrimSuffix(plan, filepath.Ext(plan)) + ".sheet.yaml"
}

func loadBase(plan, source string) (base, error) {
	data, err := os.ReadFile(BasePath(plan))
	if errors.Is(err, os.ErrNotExist) {
		return base{}, nil
	}
	if err != nil {
		return base{}, err
	}
	var b base
	if err := yaml.Unmarshal(data, &b); err != nil {
		return base{}, fmt.Errorf("%s: %w", BasePath(plan), err)
	}
	// Another tab's rows say nothing about this one's.
	if b.Source != source {
		return base{}, nil
	}
	return b, nil
}

func saveBase(plan string, b base) error {
	data, err := yaml.Marshal(b)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(plan), ".sheet-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), BasePath(plan))
}

// comparer holds which columns the sheet and the plan share and how two values of one compare.
type comparer struct {
	coll        project.Collection
	link, start string
	columns     []string // the plan's columns the sheet has, in the sheet's order
}

func column(heading string) string {
	return strings.Join(strings.Fields(strings.ToLower(heading)), "_")
}

// rows finds the tab's heading row, the first naming the link and another of
// the plan's columns, and returns every row under it that holds something.
func (c *comparer) rows(cells [][]string) ([]map[string]string, error) {
	for i, heading := range cells {
		at := map[string]int{}
		var found []string
		for j, h := range heading {
			name := column(h)
			if _, dup := at[name]; dup || name == "id" || !slices.Contains(c.coll.Headers, name) {
				continue
			}
			at[name] = j
			found = append(found, name)
		}
		if _, ok := at[c.link]; !ok || len(found) < 2 {
			continue
		}
		c.columns = found
		var rows []map[string]string
		for _, cell := range cells[i+1:] {
			row := map[string]string{}
			for name, j := range at {
				if j < len(cell) {
					if v := strings.Join(strings.Fields(cell[j]), " "); v != "" {
						row[name] = v
					}
				}
			}
			if len(row) > 0 {
				rows = append(rows, row)
			}
		}
		if len(rows) == 0 {
			return nil, errors.New("the sheet has no rows under its headings")
		}
		return rows, nil
	}
	return nil, fmt.Errorf("the sheet has no row of headings with %q in it", c.link)
}

// video names the video a link plays, "" when it is no link to one.
func video(link string) string {
	link = strings.TrimSpace(link)
	if id := cache.ExtractYouTubeID(link); id != "" {
		return "youtube:" + id
	}
	u, err := url.Parse(link)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	if h := u.Hostname(); h == "youtu.be" || h == "youtube.com" || strings.HasSuffix(h, ".youtube.com") {
		return ""
	}
	return link
}

// startOf is a start time's value; blank is the video's beginning.
func startOf(text string) (time.Duration, error) {
	if strings.TrimSpace(text) == "" {
		return 0, nil
	}
	return csvplan.ParseStartTime(text)
}

func (c *comparer) same(name, a, b string) bool {
	switch name {
	case c.link:
		return video(a) == video(b)
	case c.start:
		x, errX := startOf(a)
		y, errY := startOf(b)
		return errX == nil && errY == nil && x == y
	}
	return strings.TrimSpace(a) == strings.TrimSpace(b)
}

// alike reports whether two rows are one song by what is written about it, whatever its link and start.
func (c *comparer) alike(a, b map[string]string) bool {
	some := false
	for _, name := range c.columns {
		if name == c.link || name == c.start {
			continue
		}
		if !strings.EqualFold(a[name], b[name]) {
			return false
		}
		some = some || a[name] != ""
	}
	return some
}

func (c *comparer) label(row map[string]string) string {
	return project.CollectionRowLabel(c.coll.Config, csvplan.CollectionRow{Link: row[c.link], CustomFields: row})
}

// problem says why a row of the sheet cannot be synced yet.
func (c *comparer) problem(row map[string]string) string {
	switch {
	case row[c.link] == "":
		return "It has no link"
	case video(row[c.link]) == "":
		return "Its link is not a video's address"
	case slices.Contains(c.columns, "title") && row["title"] == "":
		return "It has no title"
	}
	if _, err := startOf(row[c.start]); err != nil {
		return fmt.Sprintf("%q is not a start time like 1:15", row[c.start])
	}
	return ""
}

// address is how a sheet's link is written in the plan: a YouTube video's own
// address, without the playlist and tracking a shared link carries.
func address(link string) string {
	if id := cache.ExtractYouTubeID(link); id != "" {
		return "https://www.youtube.com/watch?v=" + id
	}
	return link
}

// pair matches each sheet row to at most one of olds, by the video first and
// then by what is written about it, so a song whose link was swapped is still
// that song. It returns olds' index for each sheet row, -1 for none.
func (c *comparer) pair(rows, olds []map[string]string) []int {
	to, taken := make([]int, len(rows)), make([]bool, len(olds))
	for i := range to {
		to[i] = -1
	}
	for _, match := range []func(a, b map[string]string) bool{
		func(a, b map[string]string) bool {
			v := video(a[c.link])
			return v != "" && v == video(b[c.link]) && c.alike(a, b)
		},
		func(a, b map[string]string) bool { v := video(a[c.link]); return v != "" && v == video(b[c.link]) },
		c.alike,
	} {
		for i, row := range rows {
			if to[i] >= 0 {
				continue
			}
			for j, old := range olds {
				if !taken[j] && match(row, old) {
					to[i], taken[j] = j, true
					break
				}
			}
		}
	}
	return to
}

// Compare says how the tab's cells differ from the plan, given the last sync.
// The second result is the plan with the changes in it and the third what the
// next comparison starts from.
func compare(coll project.Collection, last base, source string, cells [][]string) (Report, project.Collection, base, error) {
	opts := project.CollectionOptionsForConfig(coll)
	c := &comparer{coll: coll, link: cmp.Or(opts.LinkHeader, "link"), start: cmp.Or(opts.StartHeader, "start_time")}
	report := Report{Source: source, Changes: []Change{}, Waiting: []Note{}, Kept: []Note{}}
	rows, err := c.rows(cells)
	if err != nil {
		return report, coll, last, err
	}

	planned := map[string]int{}
	for i, r := range coll.Rows {
		planned[r.RowID] = i
	}
	pairs := c.pair(rows, last.Rows)
	// A row the sheet was never synced with may be in the plan already, added there by hand.
	owned := map[string]bool{}
	for _, old := range last.Rows {
		owned[old["id"]] = true
	}
	var loose []map[string]string
	for _, r := range coll.Rows {
		if !owned[r.RowID] {
			f := maps.Clone(r.CustomFields)
			f["id"], f[c.link] = r.RowID, r.Link
			loose = append(loose, f)
		}
	}
	var fresh []int
	var freshRows []map[string]string
	for i := range rows {
		if pairs[i] < 0 {
			fresh = append(fresh, i)
			freshRows = append(freshRows, rows[i])
		}
	}
	adopted := map[int]map[string]string{}
	inSheet := map[string]bool{}
	for k, j := range c.pair(freshRows, loose) {
		if j >= 0 {
			adopted[fresh[k]] = loose[j]
			inSheet[loose[j]["id"]] = true
		}
	}
	for _, r := range loose {
		// A row added here is meant to be off the sheet, so it is no difference.
		if !inSheet[r["id"]] && last.added[r["id"]] == nil {
			report.Kept = append(report.Kept, Note{Label: c.label(r), Reason: "It is in the show and not in the sheet"})
		}
	}

	next := base{Source: source, Moved: map[string]map[string]string{}}
	for id, m := range last.Moved {
		next.Moved[id] = maps.Clone(m)
	}
	edited := slices.Clone(coll.Rows)
	for i := range edited {
		edited[i].CustomFields = maps.Clone(edited[i].CustomFields)
	}
	gone := map[string]bool{}
	kept := make([]bool, len(last.Rows))
	var added []csvplan.CollectionRow
	remember := func(id string, row map[string]string) {
		row = maps.Clone(row)
		row["id"] = id
		next.Rows = append(next.Rows, row)
	}
	for i, row := range rows {
		old := adopted[i]
		if old != nil {
			// What the row took from the catalog, so a value typed over it counts as an edit.
			maps.Copy(old, last.added[old["id"]])
		}
		if pairs[i] >= 0 {
			old = last.Rows[pairs[i]]
			kept[pairs[i]] = true
		}
		if why := c.problem(row); why != "" {
			// A row holding only a name is a place kept for a song, not a song.
			if len(row) > 1 || old != nil {
				report.Waiting = append(report.Waiting, Note{Label: c.label(row), Reason: why})
			}
			if pairs[i] >= 0 {
				next.Rows = append(next.Rows, old)
			}
			continue
		}
		if old == nil {
			fields := map[string]string{}
			for _, name := range c.columns {
				if row[name] != "" {
					fields[name] = row[name]
				}
			}
			r := project.BuildCollectionRow(coll, address(row[c.link]))
			for name, v := range fields {
				if name != c.link {
					r.CustomFields[name] = v
				}
			}
			r.StartRaw = r.CustomFields[c.start]
			r.Start, _ = startOf(r.StartRaw)
			r.RowID = csvplan.NewRowID(append(slices.Clone(coll.Rows), added...))
			r.CustomFields["id"] = r.RowID
			added = append(added, r)
			fields[c.link] = address(row[c.link])
			// The id is made up on each comparison, so it is no part of what the change is.
			report.Changes = append(report.Changes, Change{Kind: "add", Label: c.label(row), Values: fields})
			remember(r.RowID, row)
			continue
		}
		id := old["id"]
		remember(id, row)
		at, ok := planned[id]
		if !ok {
			// Taken out of the plan by hand, and it stays out.
			report.Kept = append(report.Kept, Note{Label: c.label(row), Reason: "You removed it from the show"})
			continue
		}
		r := &edited[at]
		blank := project.BuildCollectionRow(coll, "")
		change := Change{Kind: "change", RowID: id, Label: c.label(r.CustomFields)}
		var mine []string
		for _, name := range c.columns {
			has := r.CustomFields[name]
			if name == c.link {
				has = r.Link
			}
			// An empty cell stands for what a new row gets, so that value is nobody's edit.
			to, was := row[name], old[name]
			if name != c.link {
				to, was = cmp.Or(to, blank.CustomFields[name]), cmp.Or(was, blank.CustomFields[name])
			}
			if c.same(name, to, has) {
				delete(next.Moved[id], name)
				continue
			}
			if c.same(name, to, was) {
				mine = append(mine, strings.ReplaceAll(name, "_", " "))
				continue
			}
			if !c.same(name, has, was) {
				if next.Moved[id] == nil {
					next.Moved[id] = map[string]string{}
				}
				next.Moved[id][name] = was
				change.Fields = append(change.Fields, Field{Column: name, From: has, To: to, Edited: true})
				continue
			}
			switch name {
			case c.link:
				to = address(to)
				r.Link = to
			case c.start:
				to = cmp.Or(to, "0:00")
				has = cmp.Or(has, "0:00")
				r.StartRaw = to
				r.Start, _ = startOf(to)
			}
			r.CustomFields[name] = to
			change.Fields = append(change.Fields, Field{Column: name, From: has, To: to})
		}
		if len(change.Fields) > 0 {
			report.Changes = append(report.Changes, change)
		} else if len(mine) > 0 {
			report.Kept = append(report.Kept, Note{Label: change.Label, Reason: "You changed its " + strings.Join(mine, " and ")})
		} else if pairs[i] < 0 {
			report.agreed = append(report.agreed, next.Rows[len(next.Rows)-1])
		}
	}
	for j, old := range last.Rows {
		if kept[j] {
			continue
		}
		if at, ok := planned[old["id"]]; ok {
			r := coll.Rows[at]
			gone[r.RowID] = true
			values := map[string]string{}
			for _, name := range c.columns {
				if r.CustomFields[name] != "" {
					values[name] = r.CustomFields[name]
				}
			}
			report.Changes = append(report.Changes, Change{Kind: "remove", RowID: r.RowID, Label: c.label(r.CustomFields), Values: values})
		}
	}

	edited = slices.DeleteFunc(edited, func(r csvplan.CollectionRow) bool { return gone[r.RowID] })
	synced := coll
	synced.Rows = edited
	synced = project.AppendCollectionRows(synced, added)
	data, err := json.Marshal(report.Changes)
	if err != nil {
		return report, coll, last, err
	}
	sum := sha256.Sum256(data)
	report.Digest = hex.EncodeToString(sum[:8])
	return report, synced, next, nil
}

// Status reads the collection's sheet and says how it differs from the plan,
// which it never changes. It keeps what the sheet held for each row that agrees
// with the plan, as a sync would: without that, a row later deleted in the sheet
// goes unnoticed, and one later edited in the plan looks like the sheet's change.
func Status(ctx context.Context, name string, load func() (project.Collection, error), source string) (Report, error) {
	report, coll, _, err := prepare(ctx, name, load, source)
	if err != nil || len(report.agreed) == 0 {
		return report, err
	}
	last, err := loadBase(coll.Plan, source)
	if err != nil {
		return report, err
	}
	return report, saveBase(coll.Plan, base{Source: source, Rows: append(last.Rows, report.agreed...), Moved: last.Moved})
}

func prepare(ctx context.Context, name string, load func() (project.Collection, error), source string) (Report, project.Collection, base, error) {
	cells, err := Read(ctx, source)
	if err != nil {
		return Report{}, project.Collection{}, base{}, err
	}
	// Read after the sheet, so an edit made while it was being fetched is not lost.
	coll, err := load()
	if err != nil {
		return Report{}, coll, base{}, err
	}
	last, err := loadBase(coll.Plan, source)
	if err != nil {
		return Report{}, coll, base{}, err
	}
	if last.added, err = loadAdded(coll.Plan); err != nil {
		return Report{}, coll, base{}, err
	}
	report, synced, next, err := compare(coll, last, source, cells)
	report.Collection = name
	return report, synced, next, err
}

// Sync writes the sheet's changes into the plan and returns them with the ids
// of the rows it added. With expect set, it writes only when the changes are
// still the ones that digest stands for.
func Sync(ctx context.Context, name string, load func() (project.Collection, error), source, expect string) (Report, error) {
	report, synced, next, err := prepare(ctx, name, load, source)
	if err != nil {
		return report, err
	}
	if expect != "" && expect != report.Digest {
		return report, ErrChanged
	}
	if len(report.Changes) > 0 {
		if err := project.WriteCollectionPlan(synced); err != nil {
			return report, err
		}
	}
	// Written second: with the plan alone written, the next comparison finds the same rows in it.
	if err := saveBase(synced.Plan, next); err != nil {
		return report, err
	}
	n := len(synced.Rows)
	for i := len(report.Changes) - 1; i >= 0; i-- {
		if report.Changes[i].Kind == "add" {
			n--
			report.Changes[i].RowID = synced.Rows[n].RowID
		}
	}
	return report, nil
}
