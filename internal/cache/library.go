package cache

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"powerhour/internal/library"
	"powerhour/pkg/csvplan"
)

// OwnsFile reports whether powerhour made the entry's file and may delete or
// move it. False for a local original and for a file its library manages.
func (e Entry) OwnsFile() bool {
	return e.SourceType == SourceTypeURL && e.Library == "" && strings.TrimSpace(e.CachedPath) != ""
}

// RemoveOwnedFile deletes the entry's file when powerhour owns it, and
// reports whether it did. Every deletion of an indexed file goes through here.
func RemoveOwnedFile(e Entry) (bool, error) {
	if !e.OwnsFile() {
		return false, nil
	}
	if err := os.Remove(e.CachedPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// Decline records that the library's video ref is not the video videoID.
func (idx *Index) Decline(videoID, ref string) {
	if idx.IsDeclined(videoID, ref) {
		return
	}
	if idx.Declined == nil {
		idx.Declined = map[string][]string{}
	}
	idx.Declined[videoID] = append(idx.Declined[videoID], ref)
}

// IsDeclined reports whether Decline was called for this pair.
func (idx *Index) IsDeclined(videoID, ref string) bool {
	return slices.Contains(idx.Declined[videoID], ref)
}

// libraryFor returns the library holding this source. Only YouTube videos
// have the identity a managed library looks up by; other links use the folder.
func (s *Service) libraryFor(collection string, src sourceInfo) (library.Library, error) {
	folder := library.NewFolder(s.Paths.CacheDir)
	if collection == "" || youTubeIDOf(src) == "" {
		return folder, nil
	}
	return library.Open(s.config, collection, s.Paths.CacheDir)
}

// withVideoID makes a download's name unique to its video whatever the
// template leaves out: the name is how an upload that failed is found again.
func withVideoID(base, id string) string {
	id = SanitizeSegment(id)
	if id == "" || strings.Contains(base, id) {
		return base
	}
	return base + "_" + id
}

func youTubeIDOf(src sourceInfo) string {
	if src.Type == SourceTypeURL && strings.EqualFold(src.Extractor, "youtube") {
		return src.ID
	}
	return ""
}

// planDetails reads the optional version, kind and year columns.
func planDetails(row csvplan.Row) (library.Details, error) {
	field := func(name string) string { return strings.TrimSpace(row.CustomFields[name]) }
	d := library.Details{Version: field("version"), Kind: strings.ToLower(field("kind"))}
	if raw := field("year"); raw != "" {
		year, err := strconv.Atoi(raw)
		if err != nil || year < 1 {
			return library.Details{}, fmt.Errorf("year %q is not a year", raw)
		}
		d.Year = year
	}
	return d, nil
}

func (s *Service) libraryRequest(row csvplan.Row, src sourceInfo, entry, existing Entry) library.Request {
	req := library.Request{
		VideoID:   youTubeIDOf(src),
		PriorPath: existing.CachedPath,
		// The plan comes first: YouTube's artist is often the channel's name.
		Names:    []library.Name{{Artist: row.Artist, Title: row.Title}, {Artist: entry.Artist, Title: entry.Title}},
		Duration: src.Duration,
	}
	if req.Duration == 0 && existing.Probe != nil {
		req.Duration = existing.Probe.DurationSeconds
	}
	if base, err := s.ExpectedFilenameBase(row, entry); err == nil {
		req.BaseName = base
	}
	return req
}

// undecidedMatch returns the candidates nobody has ruled on yet, or nil.
func undecidedMatch(ctx context.Context, idx *Index, lib library.Library, req library.Request) (*library.MatchError, error) {
	found, err := lib.Candidates(ctx, req)
	if err != nil {
		return nil, err
	}
	found = slices.DeleteFunc(found, func(v library.Video) bool { return idx.IsDeclined(req.VideoID, v.Ref) })
	if len(found) == 0 {
		return nil, nil
	}
	return &library.MatchError{Library: lib.Name(), VideoID: req.VideoID, Duration: req.Duration, Candidates: found}, nil
}

// PendingMatch reports the decision a row is waiting on, or nil. It changes
// neither idx nor any file.
func (s *Service) PendingMatch(ctx context.Context, idx *Index, row csvplan.Row, collection string) (*library.MatchError, error) {
	res, err := s.Resolve(ctx, idx.clone(), row, ResolveOptions{Collection: collection, NoDownload: true})
	if m, ok := library.AsMatchError(err); ok {
		return m, nil
	}
	return res.Pending, err
}

// AcceptMatch records in the collection's library that its video ref is the
// YouTube video videoID, then points the row at it.
func (s *Service) AcceptMatch(ctx context.Context, idx *Index, row csvplan.Row, collection, videoID, ref string) (ResolveResult, error) {
	lib, err := library.Open(s.config, collection, s.Paths.CacheDir)
	if err != nil {
		return ResolveResult{}, err
	}
	if err := lib.Link(ctx, ref, videoID); err != nil {
		return ResolveResult{}, err
	}
	return s.Resolve(ctx, idx, row, ResolveOptions{Collection: collection, NoDownload: true})
}

// storeInLibrary hands a finished local file to a managed library.
func (s *Service) storeInLibrary(ctx context.Context, lib library.Library, req library.Request, entry *Entry) error {
	stored, err := lib.Add(ctx, entry.CachedPath, req)
	if err != nil {
		return err
	}
	// On failure the local copy stays, so the next fetch finds the video and
	// describes it then.
	if stored, err = lib.Describe(ctx, stored, req.Details); err != nil {
		return err
	}
	entry.CachedPath = stored.Path
	entry.SizeBytes = stored.SizeBytes
	entry.Library = lib.Name()
	return nil
}

// supersededCopy is a download whose video is now indexed at stored.
type supersededCopy struct {
	local  Entry
	stored string
}

// supersede queues powerhour's own download for removal by the next save, so
// a file is only deleted once the index on disk no longer points at it.
func (s *Service) supersede(idx *Index, local Entry, stored string) {
	rel, err := filepath.Rel(s.Paths.CacheDir, local.CachedPath)
	if err != nil || !filepath.IsLocal(rel) || !local.OwnsFile() || local.CachedPath == stored {
		return
	}
	idx.superseded = append(idx.superseded, supersededCopy{local: local, stored: stored})
}

// ErrLocalCopyKept reports a save that worked but left a local copy behind.
// The kept file wastes space and breaks nothing.
var ErrLocalCopyKept = errors.New("index saved, but a local copy was not removed")

func (idx *Index) removeSuperseded() error {
	var errs []error
	for _, c := range idx.superseded {
		if idx.isLocalOriginal(c.local.CachedPath) {
			continue
		}
		if err := c.remove(); err != nil {
			errs = append(errs, fmt.Errorf("%w (the video is now at %s): %w", ErrLocalCopyKept, c.stored, err))
		}
	}
	idx.superseded = nil
	return errors.Join(errs...)
}

// isLocalOriginal reports whether a row links to path itself, which leaves
// nothing to download the file from again.
func (idx *Index) isLocalOriginal(path string) bool {
	for _, e := range idx.Entries {
		if e.SourceType == SourceTypeLocal && filepath.Clean(e.CachedPath) == filepath.Clean(path) {
			return true
		}
	}
	return false
}

// remove deletes the local copy when the stored one is a second file of the
// same size. The local copy is renamed first: one file reached through two
// mounts can carry different inode numbers, but it vanishes from both.
func (c supersededCopy) remove() error {
	local, err := os.Stat(c.local.CachedPath)
	if err != nil {
		return nil
	}
	stored, err := os.Stat(c.stored)
	if err != nil || os.SameFile(local, stored) || local.Size() != stored.Size() {
		return nil
	}
	aside := c.local
	aside.CachedPath += ".removing"
	if err := os.Rename(c.local.CachedPath, aside.CachedPath); err != nil {
		return err
	}
	f, err := os.Open(c.stored)
	if err != nil {
		return os.Rename(aside.CachedPath, c.local.CachedPath)
	}
	f.Close()
	_, err = RemoveOwnedFile(aside)
	return err
}
