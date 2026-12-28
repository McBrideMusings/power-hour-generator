package sheet

import (
	"testing"

	"powerhour/internal/project"
	"powerhour/pkg/csvplan"
)

func TestARowAddedHereIsNoDifference(t *testing.T) {
	coll := project.Collection{Name: "songs", Headers: []string{"title", "link"}, Rows: []csvplan.CollectionRow{
		{RowID: "a", Link: "https://youtu.be/aaaaaaaaaaa", CustomFields: map[string]string{"id": "a", "title": "Mine"}},
	}}
	last := base{added: map[string]map[string]string{"a": {"title": "Mine"}}}
	report, _, _, err := compare(coll, last, "https://docs.google.com/spreadsheets/d/x", [][]string{{"title", "link"}, {"Theirs", "https://youtu.be/bbbbbbbbbbb"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Kept) != 0 {
		t.Fatalf("kept = %v, want none", report.Kept)
	}
}

func TestSyncKeepsAnEditAndSaysTheSheetMoved(t *testing.T) {
	cells := [][]string{{"title", "artist", "start_time", "link"}, {"Hollis", "RUN DMC", "0:51", "https://youtu.be/OR07r0ZMFb8"}}
	coll := project.Collection{Plan: t.TempDir() + "/songs.yaml", Headers: []string{"id", "title", "artist", "start_time", "link"}, PlanFormat: "yaml"}
	_, synced, last, err := compare(coll, base{}, "s", cells)
	if err != nil {
		t.Fatal(err)
	}
	synced.Rows[0].CustomFields["start_time"] = "1:04"
	cells[1][2] = "0:58"
	report, after, next, err := compare(synced, last, "s", cells)
	if err != nil {
		t.Fatal(err)
	}
	id := after.Rows[0].RowID
	if after.Rows[0].CustomFields["start_time"] != "1:04" {
		t.Fatalf("the edit was replaced: %v", after.Rows[0].CustomFields)
	}
	if len(report.Changes) != 1 || !report.Changes[0].Fields[0].Edited || next.Moved[id]["start_time"] != "0:51" {
		t.Fatalf("report %+v moved %v", report.Changes, next.Moved)
	}
	if err := saveBase(after.Plan, next); err != nil {
		t.Fatal(err)
	}
	got, err := Origins(after, "s")
	if err != nil {
		t.Fatal(err)
	}
	o := got[id]
	if len(o.Overrides) != 1 || o.Source["start_time"] != "0:58" || o.Moved["start_time"] != "0:51" || o.OffSheet {
		t.Fatalf("origin %+v", o)
	}
	if err := Keep(after, "s", id, "start_time"); err != nil {
		t.Fatal(err)
	}
	if got, _ = Origins(after, "s"); len(got[id].Moved) != 0 || len(got[id].Overrides) != 1 {
		t.Fatalf("after keep %+v", got[id])
	}
}

func TestAnEmptyCellIsTheValueANewRowGets(t *testing.T) {
	coll := project.Collection{Name: "songs", Headers: []string{"title", "link", "duration"}, Rows: []csvplan.CollectionRow{
		{RowID: "a", Link: "https://youtu.be/aaaaaaaaaaa", CustomFields: map[string]string{"id": "a", "title": "A", "duration": "60"}},
	}}
	last := base{Rows: []map[string]string{{"id": "a", "title": "A", "link": "https://youtu.be/aaaaaaaaaaa"}}}
	sheet := [][]string{{"title", "link", "duration"}, {"A", "https://youtu.be/aaaaaaaaaaa", "30"}}
	report, synced, _, err := compare(coll, last, "https://docs.google.com/spreadsheets/d/x", sheet)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Changes) != 1 || report.Changes[0].Fields[0].Edited || synced.Rows[0].CustomFields["duration"] != "30" {
		t.Fatalf("changes = %+v, duration = %q; want the sheet's 30 applied", report.Changes, synced.Rows[0].CustomFields["duration"])
	}
}
