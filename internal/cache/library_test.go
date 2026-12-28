package cache

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"powerhour/internal/config"
	"powerhour/internal/library"
	"powerhour/internal/paths"
	"powerhour/pkg/csvplan"
)

const testVideoID = "IwBS6QGsH_4"

// libRunner fakes yt-dlp and ffprobe for one YouTube video.
type libRunner struct {
	downloads int
	gone      bool // the video was removed from YouTube
	noArtist  bool // YouTube names only the channel
	refuse    bool // YouTube asks to confirm we are not a bot
	asked     int
}

func (r *libRunner) Run(_ context.Context, command string, args []string, _ RunOptions) (RunResult, error) {
	if filepath.Base(command) == "ffprobe" {
		return RunResult{Stdout: []byte(`{"format":{"duration":"200.0"},"streams":[]}`)}, nil
	}
	r.asked++
	if r.refuse {
		return RunResult{Stderr: []byte("ERROR: [youtube] x: Sign in to confirm you’re not a bot.")}, fmt.Errorf("exit status 1")
	}
	if r.gone {
		return RunResult{}, fmt.Errorf("video unavailable")
	}
	joined := strings.Join(args, " ")
	if strings.Contains(joined, "--dump-json") && r.noArtist {
		return RunResult{Stdout: []byte(`{"id":"` + testVideoID + `","extractor_key":"Youtube","title":"Miami","uploader":"Ultra Records","duration":200}`)}, nil
	}
	if strings.Contains(joined, "--dump-json") {
		return RunResult{Stdout: []byte(`{"id":"` + testVideoID + `","extractor_key":"Youtube","title":"Miami","artist":"Will Smith","duration":200}`)}, nil
	}
	var out, report string
	for i, a := range args {
		switch a {
		case "--output":
			out = strings.Replace(args[i+1], ".%(ext)s", ".webm", 1)
		case "--print-to-file":
			report = args[i+2]
		}
	}
	r.downloads++
	if err := os.WriteFile(out, []byte("downloaded"), 0o644); err != nil {
		return RunResult{}, err
	}
	return RunResult{}, os.WriteFile(report, []byte(out), 0o644)
}

type fakeVideo struct {
	id      int
	yt      string
	artist  string
	title   string
	relPath string
	version string
	kind    string
	year    int
}

// fakeMtvarr serves the parts of mtvarr's API powerhour uses, over root.
type fakeMtvarr struct {
	t          *testing.T
	root       string
	videos     []*fakeVideo
	uploads    int
	failUpload bool
	failPatch  bool
	down       bool
}

func (f *fakeMtvarr) add(yt, artist, title, rel, content string) *fakeVideo {
	f.t.Helper()
	v := &fakeVideo{id: len(f.videos) + 1, yt: yt, artist: artist, title: title, relPath: rel, kind: "other"}
	f.videos = append(f.videos, v)
	if content != "" {
		path := filepath.Join(f.root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			f.t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			f.t.Fatal(err)
		}
	}
	return v
}

func (v *fakeVideo) json() map[string]any {
	out := map[string]any{"id": v.id, "title": v.title, "youtube_id": nil, "artist": map[string]any{"name": v.artist}, "file": nil, "kind": v.kind, "version": nil, "year": nil}
	if v.version != "" {
		out["version"] = v.version
	}
	if v.year != 0 {
		out["year"] = v.year
	}
	if v.yt != "" {
		out["youtube_id"] = v.yt
	}
	if v.relPath != "" {
		out["file"] = map[string]any{"relative_path": v.relPath, "size": 1, "duration_seconds": 203.0}
	}
	return out
}

func (f *fakeMtvarr) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	fail := func(code int, msg string) {
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]string{"detail": msg})
	}
	switch {
	case f.down:
		fail(503, "down")
	case r.Header.Get("X-Api-Key") != "key":
		fail(401, "bad key")
	case r.Method == http.MethodGet && r.URL.Path == "/videos":
		q := r.URL.Query()
		list := []map[string]any{}
		for _, v := range f.videos {
			if (q.Has("youtube_id") && v.yt == q.Get("youtube_id")) || (!q.Has("youtube_id") && v.relPath != "") {
				list = append(list, v.json())
			}
		}
		_ = json.NewEncoder(w).Encode(list)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/videos/"):
		for _, v := range f.videos {
			if fmt.Sprintf("/videos/%d", v.id) == r.URL.Path {
				_ = json.NewEncoder(w).Encode(v.json())
				return
			}
		}
		fail(404, "no video")
	case r.Method == http.MethodPatch && f.failPatch:
		fail(503, "library is read-only")
	case r.Method == http.MethodPatch:
		var body struct {
			YT      string `json:"youtube_id"`
			Version string `json:"version"`
			Kind    string `json:"kind"`
			Year    int    `json:"year"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		for _, v := range f.videos {
			if fmt.Sprintf("/videos/%d", v.id) == r.URL.Path {
				v.yt = cmp.Or(body.YT, v.yt)
				v.version = cmp.Or(body.Version, v.version)
				v.kind = cmp.Or(body.Kind, v.kind)
				if body.Year != 0 { // mtvarr puts the year in the file's name
					v.year = body.Year
					renamed := fmt.Sprintf("%s.%d.webm", strings.TrimSuffix(v.relPath, ".webm"), body.Year)
					if err := os.Rename(filepath.Join(f.root, v.relPath), filepath.Join(f.root, renamed)); err != nil {
						f.t.Error(err)
					}
					v.relPath = renamed
				}
				_ = json.NewEncoder(w).Encode(v.json())
				return
			}
		}
		fail(404, "no video")
	case r.Method == http.MethodPost && r.URL.Path == "/videos/upload":
		f.uploads++
		if f.failUpload {
			fail(503, "library is read-only")
			return
		}
		body, _ := io.ReadAll(r.Body)
		q := r.URL.Query()
		v := f.add(q.Get("youtube_id"), q.Get("artist"), q.Get("title"), q.Get("artist")+"/"+q.Get("title")+"."+q.Get("ext"), string(body))
		v.version = q.Get("version")
		if v.version == "Audio" { // mtvarr guesses the kind from the name
			v.kind = "official audio"
		}
		w.WriteHeader(201)
		_ = json.NewEncoder(w).Encode(v.json())
	default:
		fail(404, r.Method+" "+r.URL.Path)
	}
}

type libFixture struct {
	svc    *Service
	idx    *Index
	runner *libRunner
	server *fakeMtvarr
	row    csvplan.Row
}

func newLibFixture(t *testing.T) *libFixture {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv(library.MtvarrKeyEnv, "key")
	server := &fakeMtvarr{t: t, root: t.TempDir()}
	ts := httptest.NewServer(server)
	t.Cleanup(ts.Close)
	root := t.TempDir()
	pp := paths.ProjectPaths{Root: root, CacheDir: filepath.Join(root, "cache"), LogsDir: filepath.Join(root, "logs"), IndexFile: filepath.Join(root, "index.json")}
	runner := &libRunner{}
	return &libFixture{
		svc: &Service{Paths: pp, Logger: noopLogger{}, Runner: runner, ytDLP: "yt-dlp", ffprobe: "ffprobe", config: config.Config{
			Library:     config.LibraryConfig{Mtvarr: &config.MtvarrConfig{URL: ts.URL, Mount: server.root}},
			Collections: map[string]config.CollectionConfig{"songs": {Library: "mtvarr"}, "memes": {}},
		}},
		idx: newIndex(), runner: runner, server: server,
		row: csvplan.Row{Index: 1, Title: "Miami", Artist: "Will Smith", Link: "https://www.youtube.com/watch?v=" + testVideoID},
	}
}

func (f *libFixture) resolve(t *testing.T, opts ResolveOptions) ResolveResult {
	t.Helper()
	res, err := f.svc.Resolve(context.Background(), f.idx, f.row, opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := Save(f.svc.Paths, f.idx); err != nil {
		t.Fatal(err)
	}
	return res
}

func (f *libFixture) want(t *testing.T, downloads, uploads int) {
	t.Helper()
	if f.runner.downloads != downloads || f.server.uploads != uploads {
		t.Fatalf("downloads, uploads = %d, %d; want %d, %d", f.runner.downloads, f.server.uploads, downloads, uploads)
	}
}

var songs = ResolveOptions{Collection: "songs"}

func TestLibraryHitUsesTheMountedFileEvenWhenGoneFromYouTube(t *testing.T) {
	f := newLibFixture(t)
	f.server.add(testVideoID, "Will Smith", "Miami", "Will Smith/Miami.mkv", "theirs")
	f.runner.gone = true
	res := f.resolve(t, songs)
	if want := filepath.Join(f.server.root, "Will Smith/Miami.mkv"); res.Entry.CachedPath != want || res.Entry.Library != "mtvarr" {
		t.Fatalf("entry = %q in %q, want %q in mtvarr", res.Entry.CachedPath, res.Entry.Library, want)
	}
	f.want(t, 0, 0)

	// Force must not download over a file mtvarr owns.
	f.resolve(t, ResolveOptions{Collection: "songs", Force: true})
	f.want(t, 0, 0)

	// mtvarr renamed its file: the next resolve follows it.
	v := f.server.videos[0]
	if err := os.Rename(filepath.Join(f.server.root, v.relPath), filepath.Join(f.server.root, "renamed.mkv")); err != nil {
		t.Fatal(err)
	}
	v.relPath = "renamed.mkv"
	if res = f.resolve(t, songs); filepath.Base(res.Entry.CachedPath) != "renamed.mkv" {
		t.Fatalf("path = %q after a rename", res.Entry.CachedPath)
	}

	if removed, err := RemoveOwnedFile(res.Entry); removed || err != nil {
		t.Fatalf("RemoveOwnedFile = %v, %v", removed, err)
	}
	if !fileExists(res.Entry.CachedPath) {
		t.Fatal("deleted a file mtvarr owns")
	}
}

func TestLibraryMissDownloadsUploadsAndDropsTheLocalCopy(t *testing.T) {
	f := newLibFixture(t)
	res := f.resolve(t, songs)
	f.want(t, 1, 1)
	if res.Status != ResolveStatusDownloaded || res.Warning != "" || !strings.HasPrefix(res.Entry.CachedPath, f.server.root) {
		t.Fatalf("result = %+v", res)
	}
	if left, _ := os.ReadDir(f.svc.Paths.CacheDir); len(left) != 0 {
		t.Fatalf("local copy left behind: %v", left)
	}
	if res = f.resolve(t, songs); res.Status != ResolveStatusCached {
		t.Fatalf("second resolve = %s", res.Status)
	}
	f.want(t, 1, 1)
}

func TestFailedUploadKeepsTheDownloadAndRetries(t *testing.T) {
	f := newLibFixture(t)
	f.server.failUpload = true
	res := f.resolve(t, songs)
	if res.Warning == "" || !fileExists(res.Entry.CachedPath) || res.Entry.Library != "" {
		t.Fatalf("want a usable local copy and a warning, got %+v", res)
	}
	f.server.failUpload = false
	res = f.resolve(t, songs)
	f.want(t, 1, 2)
	if res.Entry.Library != "mtvarr" || res.Warning != "" {
		t.Fatalf("retry did not store it: %+v", res)
	}
}

func TestLibraryDown(t *testing.T) {
	f := newLibFixture(t)
	f.server.down = true
	if _, err := f.svc.Resolve(context.Background(), f.idx, f.row, songs); err == nil {
		t.Fatal("want an error with nothing local")
	}
	f.want(t, 0, 0)
	f.resolve(t, ResolveOptions{Collection: "memes"})
	if res := f.resolve(t, songs); res.Warning == "" || !fileExists(res.Entry.CachedPath) {
		t.Fatalf("want the local copy and a warning, got %+v", res)
	}
}

func TestUnmountedShareIsAnErrorNotADownload(t *testing.T) {
	f := newLibFixture(t)
	f.server.add(testVideoID, "Will Smith", "Miami", "Will Smith/Miami.mkv", "")
	_, err := f.svc.Resolve(context.Background(), f.idx, f.row, songs)
	if err == nil || !strings.Contains(err.Error(), "mounted") {
		t.Fatalf("err = %v", err)
	}
	f.want(t, 0, 0)
}

func TestPathOutsideTheLibraryIsRefused(t *testing.T) {
	f := newLibFixture(t)
	f.server.add(testVideoID, "Will Smith", "Miami", "../../etc/passwd", "")
	if _, err := f.svc.Resolve(context.Background(), f.idx, f.row, songs); err == nil || !strings.Contains(err.Error(), "outside its library") {
		t.Fatalf("err = %v", err)
	}
}

func TestSameNameWaitsForADecision(t *testing.T) {
	for _, same := range []bool{true, false} {
		t.Run(fmt.Sprintf("same=%v", same), func(t *testing.T) {
			f := newLibFixture(t)
			f.server.add("", "Will Smith", "Miami (Official Video)", "Will Smith/Miami.mkv", "theirs")
			f.server.add("", "Will Smith", "Wild Wild West", "Will Smith/West.mkv", "other")
			_, err := f.svc.Resolve(context.Background(), f.idx, f.row, songs)
			match, ok := library.AsMatchError(err)
			if !ok || len(match.Candidates) != 1 || match.Duration != 200 || match.Candidates[0].Duration != 203 {
				t.Fatalf("err = %v, match = %+v", err, match)
			}
			f.want(t, 0, 0)

			ref := match.Candidates[0].Ref
			if same {
				res, err := f.svc.AcceptMatch(context.Background(), f.idx, f.row, "songs", testVideoID, ref)
				if err != nil || res.Entry.Library != "mtvarr" {
					t.Fatalf("accept = %+v, %v", res, err)
				}
				f.want(t, 0, 0)
				return
			}
			f.idx.Decline(testVideoID, ref)
			if pending, err := f.svc.PendingMatch(context.Background(), f.idx, f.row, "songs"); pending != nil || err != nil {
				t.Fatalf("still pending: %+v, %v", pending, err)
			}
			f.resolve(t, songs)
			f.want(t, 1, 1)
		})
	}
}

func TestFolderCollectionNeverContactsMtvarr(t *testing.T) {
	f := newLibFixture(t)
	f.server.add(testVideoID, "Will Smith", "Miami", "Will Smith/Miami.mkv", "theirs")
	res := f.resolve(t, ResolveOptions{Collection: "memes"})
	f.want(t, 1, 0)
	if res.Entry.Library != "" || !res.Entry.OwnsFile() {
		t.Fatalf("entry = %+v", res.Entry)
	}
}

func TestRemoveOwnedFileKeepsALocalOriginal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "movie.mkv")
	if err := os.WriteFile(path, []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	if removed, err := RemoveOwnedFile(Entry{SourceType: SourceTypeLocal, CachedPath: path}); removed || err != nil || !fileExists(path) {
		t.Fatalf("removed = %v, err = %v", removed, err)
	}
}

func TestLocalCopyIsKeptUntilTheIndexIsSaved(t *testing.T) {
	f := newLibFixture(t)
	local := f.resolve(t, ResolveOptions{Collection: "memes"}).Entry.CachedPath
	f.server.add(testVideoID, "Will Smith", "Miami", "Will Smith/Miami.webm", "downloaded")

	if _, err := f.svc.PendingMatch(context.Background(), f.idx, f.row, "songs"); err != nil {
		t.Fatal(err)
	}
	if err := Save(f.svc.Paths, f.idx); err != nil {
		t.Fatal(err)
	}
	if e := f.idx.Entries["youtube:"+testVideoID]; e.CachedPath != local || !fileExists(local) {
		t.Fatalf("a lookup changed the index or the file: %q", e.CachedPath)
	}

	if _, err := f.svc.Resolve(context.Background(), f.idx, f.row, songs); err != nil {
		t.Fatal(err)
	}
	if !fileExists(local) {
		t.Fatal("local copy deleted while the saved index still points at it")
	}
	if err := Save(f.svc.Paths, f.idx); err != nil {
		t.Fatal(err)
	}
	if fileExists(local) {
		t.Fatal("local copy left behind after the save")
	}
}

func TestOneFileSeenThroughTwoPathsIsNotDeleted(t *testing.T) {
	f := newLibFixture(t)
	local := f.resolve(t, ResolveOptions{Collection: "memes"}).Entry.CachedPath
	if err := os.Symlink(f.svc.Paths.CacheDir, filepath.Join(f.server.root, "staging")); err != nil {
		t.Fatal(err)
	}
	f.server.add(testVideoID, "Will Smith", "Miami", "staging/"+filepath.Base(local), "")
	if res := f.resolve(t, songs); !fileExists(res.Entry.CachedPath) || !fileExists(local) {
		t.Fatal("the only copy was deleted")
	}
}

func TestUploadUsesThePlansArtist(t *testing.T) {
	f := newLibFixture(t)
	f.runner.noArtist = true
	f.resolve(t, ResolveOptions{Collection: "memes"})
	f.resolve(t, songs)
	if got := f.server.videos[0].artist; got != "Will Smith" {
		t.Fatalf("filed under %q", got)
	}
}

func TestKnownLinkKeepsTheStoredArtist(t *testing.T) {
	f := newLibFixture(t)
	f.runner.noArtist = true
	f.resolve(t, ResolveOptions{Collection: "memes"})
	id := "youtube:" + testVideoID
	e := f.idx.Entries[id]
	e.Artist = "Will Smith"
	f.idx.SetEntry(e)
	f.resolve(t, ResolveOptions{Collection: "memes"})
	if got := f.idx.Entries[id].Artist; got != "Will Smith" {
		t.Fatalf("artist became %q", got)
	}
}

func TestNoDownloadKeepsTheSameNameCheck(t *testing.T) {
	f := newLibFixture(t)
	f.row.Artist, f.row.Title = "", ""
	f.resolve(t, ResolveOptions{Collection: "songs", NoDownload: true})
	f.server.add("", "Will Smith", "Miami", "Will Smith/Miami.mkv", "theirs")
	_, err := f.svc.Resolve(context.Background(), f.idx, f.row, songs)
	if _, ok := library.AsMatchError(err); !ok {
		t.Fatalf("err = %v, want a pending match", err)
	}
	f.want(t, 0, 0)
}

func TestSameNameIgnoresPunctuation(t *testing.T) {
	f := newLibFixture(t)
	f.row.Artist, f.row.Title = "Guns N Roses", "Dont Cry"
	f.server.add("", "Guns N' Roses", "Don't Cry", "gnr.mkv", "theirs")
	_, err := f.svc.Resolve(context.Background(), f.idx, f.row, songs)
	if _, ok := library.AsMatchError(err); !ok {
		t.Fatalf("err = %v, want a pending match", err)
	}
}

func TestLocalCopyAnotherRowLinksToIsKept(t *testing.T) {
	f := newLibFixture(t)
	local := f.resolve(t, ResolveOptions{Collection: "memes"}).Entry.CachedPath
	if _, err := f.svc.Resolve(context.Background(), f.idx, csvplan.Row{Index: 2, Title: "Clip", Link: local}, ResolveOptions{Collection: "memes"}); err != nil {
		t.Fatal(err)
	}
	if res := f.resolve(t, songs); res.Entry.Library != "mtvarr" {
		t.Fatalf("not stored: %+v", res)
	}
	if !fileExists(local) {
		t.Fatal("deleted a file another row links to")
	}
}

func TestInterruptedDownloadIsNotUploaded(t *testing.T) {
	for _, name := range []string{".f137.mp4", ".temp.mp4", ".webm.part"} {
		t.Run(name, func(t *testing.T) {
			f := newLibFixture(t)
			if err := os.MkdirAll(f.svc.Paths.CacheDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(f.svc.Paths.CacheDir, testVideoID+name), []byte("half"), 0o644); err != nil {
				t.Fatal(err)
			}
			res := f.resolve(t, songs)
			f.want(t, 1, 1)
			if got, err := os.ReadFile(res.Entry.CachedPath); err != nil || string(got) != "downloaded" {
				t.Fatalf("stored %q, %v", got, err)
			}
		})
	}
}

func TestNamesWithoutAnIDStillTellVideosApart(t *testing.T) {
	f := newLibFixture(t)
	f.svc.filenameTemplate = "$TITLE"
	if err := os.MkdirAll(f.svc.Paths.CacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(f.svc.Paths.CacheDir, SanitizeSegment(f.row.Title)+".webm")
	if err := os.WriteFile(other, []byte("another video"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.server.failUpload = true
	f.resolve(t, songs)
	f.want(t, 1, 1)
	if got, _ := os.ReadFile(other); string(got) != "another video" {
		t.Fatalf("the other video's file now holds %q", got)
	}
	f.server.failUpload = false
	f.idx = newIndex() // the retry finds the download by name
	f.resolve(t, songs)
	f.want(t, 1, 2)
}

func TestAKeptLocalCopyIsNotASaveFailure(t *testing.T) {
	f := newLibFixture(t)
	local := f.resolve(t, ResolveOptions{Collection: "memes"}).Entry.CachedPath
	if _, err := f.svc.Resolve(context.Background(), f.idx, f.row, songs); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(f.svc.Paths.CacheDir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(f.svc.Paths.CacheDir, 0o755) })
	if err := Save(f.svc.Paths, f.idx); !errors.Is(err, ErrLocalCopyKept) || !fileExists(local) {
		t.Fatalf("err = %v", err)
	}
	saved, err := Load(f.svc.Paths)
	if err != nil || saved.Entries["youtube:"+testVideoID].Library != "mtvarr" {
		t.Fatalf("index not saved: %v", err)
	}
}

func TestUploadCarriesThePlansDetails(t *testing.T) {
	f := newLibFixture(t)
	f.row.CustomFields = map[string]string{"version": "Live", "kind": "Live", "year": "1998"}
	res := f.resolve(t, songs)
	v := f.server.videos[0]
	if v.version != "Live" || v.kind != "live" || v.year != 1998 {
		t.Fatalf("categorized as %q, %q, %d", v.version, v.kind, v.year)
	}
	if res.Warning != "" || !strings.Contains(res.Entry.CachedPath, "1998") {
		t.Fatalf("the index does not follow the renamed file: %+v", res)
	}
}

// The catalog is the source of truth: a plan's values never change a video it already holds.
func TestAVideoTheCatalogHeldIsNeverChanged(t *testing.T) {
	f := newLibFixture(t)
	f.row.CustomFields = map[string]string{"version": "Live", "kind": "Live", "year": "1998"}
	f.server.failPatch = true
	if res := f.resolve(t, songs); res.Warning == "" {
		t.Fatalf("an upload that could not be categorized says nothing: %+v", res)
	}
	f.server.failPatch = false
	f.resolve(t, songs)
	if v := f.server.videos[0]; v.year != 0 || v.kind == "live" {
		t.Fatalf("a held video was changed: %q, %d", v.kind, v.year)
	}
}

func TestThePlansKindReplacesMtvarrsGuess(t *testing.T) {
	f := newLibFixture(t)
	f.row.CustomFields = map[string]string{"version": "Audio", "kind": "fan-made"}
	f.resolve(t, songs)
	if v := f.server.videos[0]; v.kind != "fan-made" {
		t.Fatalf("kind = %q", v.kind)
	}
}

func TestDetailsAlreadyInMtvarrWin(t *testing.T) {
	f := newLibFixture(t)
	v := f.server.add(testVideoID, "Will Smith", "Miami", "a.webm", "held")
	v.version, v.kind, v.year = "Remaster", "official video", 1997
	f.row.CustomFields = map[string]string{"version": "Live", "kind": "live", "year": "1998"}
	f.resolve(t, songs)
	if v.version != "Remaster" || v.kind != "official video" || v.year != 1997 {
		t.Fatalf("overwritten: %q, %q, %d", v.version, v.kind, v.year)
	}
}

func TestLookupWithoutDownloadDescribesNothing(t *testing.T) {
	f := newLibFixture(t)
	v := f.server.add(testVideoID, "Will Smith", "Miami", "a.webm", "held")
	f.row.CustomFields = map[string]string{"kind": "live"}
	f.resolve(t, ResolveOptions{Collection: "songs", NoDownload: true})
	if v.kind != "other" {
		t.Fatalf("a read changed the kind to %q", v.kind)
	}
}

func TestBadYearStopsTheRow(t *testing.T) {
	f := newLibFixture(t)
	f.row.CustomFields = map[string]string{"year": "late 90s"}
	if _, err := f.svc.Resolve(context.Background(), f.idx, f.row, songs); err == nil || !strings.Contains(err.Error(), "late 90s") {
		t.Fatalf("err = %v", err)
	}
	f.want(t, 0, 0)
}

func TestARefusalStopsAskingYouTube(t *testing.T) {
	f := newLibFixture(t)
	f.runner.refuse = true
	for _, id := range []string{testVideoID, "aaaaaaaaaaa", "bbbbbbbbbbb"} {
		f.row.Link = "https://www.youtube.com/watch?v=" + id
		if _, err := f.svc.Resolve(context.Background(), f.idx, f.row, songs); !errors.Is(err, ErrRefused) {
			t.Fatalf("err = %v", err)
		}
	}
	if f.runner.asked != 1 {
		t.Fatalf("asked YouTube %d times after a refusal", f.runner.asked)
	}
	// A video the library holds needs nothing from YouTube.
	f.server.add("ccccccccccc", "Will Smith", "Miami", "a.webm", "held")
	f.row.Link = "https://www.youtube.com/watch?v=ccccccccccc"
	if res := f.resolve(t, songs); res.Entry.Library != "mtvarr" {
		t.Fatalf("library video not used: %+v", res)
	}
}
