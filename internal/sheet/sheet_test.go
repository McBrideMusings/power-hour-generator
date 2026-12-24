package sheet

import (
	"context"
	"encoding/csv"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"powerhour/internal/config"
	"powerhour/internal/project"
	"powerhour/pkg/csvplan"
)

var heading = []string{"Title", "Artist", "Start Time", "Link", "Name"}

const yt = "https://www.youtube.com/watch?v="

// bench is a plan on disk and a sheet served beside it.
type bench struct {
	t     *testing.T
	plan  string
	url   string
	sheet [][]string
}

func newBench(t *testing.T, rows ...[]string) *bench {
	b := &bench{t: t, plan: filepath.Join(t.TempDir(), "songs.yaml"), sheet: rows}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/csv")
		out := csv.NewWriter(w)
		_ = out.WriteAll(append([][]string{{"The show"}, {"Please add 6 songs, each with a Title and a Link"}, heading}, b.sheet...))
	}))
	t.Cleanup(srv.Close)
	b.url = srv.URL
	b.write("columns: [id, title, artist, name, start_time, duration, link]\ndefaults: {duration: \"60\", start_time: \"0:00\"}\nrows: []\n")
	return b
}

func (b *bench) write(text string) {
	b.t.Helper()
	if err := os.WriteFile(b.plan, []byte(text), 0o600); err != nil {
		b.t.Fatal(err)
	}
}

func (b *bench) load() (project.Collection, error) {
	res, err := csvplan.LoadCollectionYAML(b.plan, csvplan.CollectionOptions{DefaultDuration: 60})
	return project.Collection{Plan: b.plan, PlanFormat: "yaml", Headers: res.Columns, Defaults: res.Defaults, Rows: res.Rows,
		Config: config.CollectionConfig{Display: "{title}"}}, err
}

// says is the report in short: "add A", "change B link start_time*" (* replaces an edit), "remove C", "waits D", "kept E".
func (b *bench) says(r Report, err error) []string {
	b.t.Helper()
	if err != nil {
		b.t.Fatal(err)
	}
	out := []string{}
	for _, c := range r.Changes {
		s := c.Kind + " " + c.Label
		for _, f := range c.Fields {
			s += " " + f.Column
			if f.Edited {
				s += "*"
			}
		}
		out = append(out, s)
	}
	for _, w := range r.Waiting {
		out = append(out, "waits "+w.Label)
	}
	for _, k := range r.Kept {
		out = append(out, "kept "+k.Label)
	}
	return out
}

func (b *bench) status() []string {
	return b.says(Status(context.Background(), "songs", b.load, b.url))
}
func (b *bench) sync() []string {
	return b.says(Sync(context.Background(), "songs", b.load, b.url, ""))
}

func (b *bench) want(what string, got []string, want ...string) {
	b.t.Helper()
	if !slices.Equal(got, append([]string{}, want...)) {
		b.t.Fatalf("%s: got %q, want %q", what, got, want)
	}
}

// titles is the plan in order: title@start.
func (b *bench) titles() []string {
	b.t.Helper()
	coll, err := b.load()
	if err != nil {
		b.t.Fatal(err)
	}
	out := []string{}
	for _, r := range coll.Rows {
		out = append(out, r.CustomFields["title"]+"@"+r.StartRaw)
	}
	return out
}

func song(title, start, id, name string) []string {
	return []string{title, "Artist of " + title, start, "https://youtu.be/" + id + "?si=x", name}
}

func three(t *testing.T) *bench {
	b := newBench(t, song("A", "1:15", "aaaaaaaaaaa", "Pierce"), song("B", "", "bbbbbbbbbbb", "Eddie"), song("C", "0:20", "ccccccccccc", "Matt"))
	b.want("first look", b.status(), "add A", "add B", "add C")
	b.want("nothing written by a look", b.titles())
	b.sync()
	b.want("filled", b.titles(), "A@1:15", "B@0:00", "C@0:20")
	b.want("then in sync", b.status())
	return b
}

func TestOnlyWhatChangedInTheSheetIsBroughtOver(t *testing.T) {
	b := three(t)
	coll, _ := b.load()
	ids := []string{coll.Rows[0].RowID, coll.Rows[1].RowID}

	// The plan's own edits and order are not the sheet's to undo.
	coll.Rows[0].CustomFields["start_time"] = "1:20"
	coll.Rows[0], coll.Rows[1] = coll.Rows[1], coll.Rows[0]
	if err := project.WriteCollectionPlan(coll); err != nil {
		t.Fatal(err)
	}
	b.want("an edit here", b.status(), "kept A")

	b.sheet = [][]string{
		song("A", "1:15", "aaaaaaaaaaa", "Pierce"),
		song("B", "0:30", "ddddddddddd", "Eddie"), // another video of the same song
		song("D", "0:05", "eeeeeeeeeee", "Matt"),
	}
	b.want("the sheet's edits", b.status(), "change B start_time link", "add D", "remove C", "kept A")
	b.sync()
	b.want("applied", b.titles(), "B@0:30", "A@1:20", "D@0:05")
	b.want("settled", b.status(), "kept A")
	b.sheet[0][2] = "1:30"
	b.want("both edited one start", b.status(), "change A start_time*")
	coll, _ = b.load()
	if coll.Rows[0].RowID != ids[1] || coll.Rows[1].RowID != ids[0] || coll.Rows[0].Link != yt+"ddddddddddd" {
		t.Fatalf("a changed song lost its place: %+v", coll.Rows[:2])
	}
}

func TestASongTakenOutOfThePlanStaysOut(t *testing.T) {
	b := three(t)
	coll, _ := b.load()
	coll.Rows = coll.Rows[1:]
	if err := project.WriteCollectionPlan(coll); err != nil {
		t.Fatal(err)
	}
	b.want("removed here", b.status(), "kept A")
	b.sheet[0][2] = "2:00"
	b.want("then edited there", b.status(), "kept A")
}

func TestAPlanMadeByHandIsMatchedByItsVideos(t *testing.T) {
	b := newBench(t, song("A", "1:15", "aaaaaaaaaaa", "Pierce"), song("B", "0:40", "bbbbbbbbbbb", "Eddie"))
	b.write("columns: [id, title, artist, name, start_time, link]\nrows:\n" +
		"- {id: aaaaaa, title: A, artist: Artist of A, name: Pierce, start_time: \"1:15\", link: \"" + yt + "aaaaaaaaaaa\"}\n" +
		"- {id: bbbbbb, title: B, artist: Artist of B, name: Eddie, start_time: \"0:30\", link: \"" + yt + "bbbbbbbbbbb\"}\n" +
		"- {id: cccccc, title: Mine, artist: Me, name: Pierce, start_time: \"0:00\", link: \"" + yt + "ccccccccccc\"}\n")
	b.want("no last sync", b.status(), "change B start_time", "kept Mine")
	b.want("a look is no sync", b.status(), "change B start_time", "kept Mine")
	b.sheet[1][2] = "0:30"
	b.want("they agree", b.status(), "kept Mine")
	b.sheet = b.sheet[:1]
	b.want("deleted there after that", b.status(), "remove B", "kept Mine")
	b.sheet = append(b.sheet, song("B", "0:40", "bbbbbbbbbbb", "Eddie"))
	b.want("and put back edited", b.status(), "change B start_time", "kept Mine")
	b.sync()
	b.want("the plan's own song stays", b.titles(), "A@1:15", "B@0:40", "Mine@0:00")
	b.want("settled", b.status(), "kept Mine")
}

// A row nobody has finished typing must not stop the others from being followed.
func TestTheRestIsFollowedWhileOneRowWaits(t *testing.T) {
	b := three(t)
	if err := os.Remove(BasePath(b.plan)); err != nil {
		t.Fatal(err)
	}
	half := []string{"D", "Someone", "", "", "Eddie"}
	b.sheet = append(b.sheet, half)
	b.want("never synced", b.status(), "waits D")
	coll, _ := b.load()
	coll.Rows[0].CustomFields["start_time"] = "1:20"
	if err := project.WriteCollectionPlan(coll); err != nil {
		t.Fatal(err)
	}
	b.sheet = [][]string{b.sheet[0], b.sheet[1], half}
	b.want("one edited here, one deleted there", b.status(), "remove C", "waits D", "kept A")
}

func TestARowHalfTypedWaits(t *testing.T) {
	b := three(t)
	b.sheet = append(b.sheet, []string{"D", "Someone", "0:10", "", "Eddie"}, []string{"E", "Someone", "soon", "https://youtu.be/eeeeeeeeeee", "Eddie"}, []string{"", "", "", "", "Matt"})
	b.sheet[0][3] = "looking for a better one"
	b.want("half typed", b.status(), "waits A", "waits D", "waits E")
	b.sync()
	b.want("nothing lost", b.titles(), "A@1:15", "B@0:00", "C@0:20")
	b.sheet[0][3] = "https://youtu.be/fffffffffff"
	b.want("finished", b.status(), "change A link", "waits D", "waits E")
}

func TestSyncRefusesChangesNobodyWasShown(t *testing.T) {
	b := three(t)
	b.sheet[0][2] = "1:16"
	seen, err := Status(context.Background(), "songs", b.load, b.url)
	if err != nil {
		t.Fatal(err)
	}
	b.sheet = b.sheet[:1]
	if _, err := Sync(context.Background(), "songs", b.load, b.url, seen.Digest); !errors.Is(err, ErrChanged) {
		t.Fatalf("err = %v, want ErrChanged", err)
	}
	b.want("nothing written", b.titles(), "A@1:15", "B@0:00", "C@0:20")

	// The same additions keep their digest from one look to the next.
	b.sheet = append(b.sheet, song("D", "", "ddddddddddd", "Eddie"))
	one, _ := Status(context.Background(), "songs", b.load, b.url)
	r, err := Sync(context.Background(), "songs", b.load, b.url, one.Digest)
	if err != nil {
		t.Fatal(err)
	}
	coll, _ := b.load()
	i := slices.IndexFunc(r.Changes, func(c Change) bool { return c.Kind == "add" })
	if r.Changes[i].RowID != coll.Rows[len(coll.Rows)-1].RowID {
		t.Fatalf("the added row's id is %q in the report", r.Changes[i].RowID)
	}
}

func TestAnUnreadableSheetIsAnErrorNotAnEmptyShow(t *testing.T) {
	b := three(t)
	b.sheet = nil
	if _, err := Sync(context.Background(), "songs", b.load, b.url, ""); err == nil {
		t.Fatal("an emptied sheet was synced")
	}
	login := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte("<html>Sign in</html>"))
	}))
	defer login.Close()
	if _, err := Status(context.Background(), "songs", b.load, login.URL); err == nil || !strings.Contains(err.Error(), "not shared") {
		t.Fatalf("err = %v", err)
	}
	b.want("nothing lost", b.titles(), "A@1:15", "B@0:00", "C@0:20")
}

func TestExportURL(t *testing.T) {
	const want = "https://docs.google.com/spreadsheets/d/1Tp-x/export?format=csv&gid=413"
	for _, in := range []string{"https://docs.google.com/spreadsheets/d/1Tp-x/edit?gid=413#gid=413", "https://docs.google.com/spreadsheets/d/1Tp-x/edit#gid=413"} {
		if got, err := exportURL(in); err != nil || got != want {
			t.Errorf("exportURL(%q) = %q, %v", in, got, err)
		}
	}
	for _, in := range []string{"https://docs.google.com/spreadsheets/d/1Tp-x/edit", "https://docs.google.com/document/d/1", "songs.csv", ""} {
		if got, err := exportURL(in); err == nil {
			t.Errorf("exportURL(%q) = %q, want an error", in, got)
		}
	}
}
