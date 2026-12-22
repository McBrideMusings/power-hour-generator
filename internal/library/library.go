// Package library is the plug-in point for where a collection's downloaded
// videos live. A collection names its library in powerhour.yaml; the cache
// service asks that library for a video before downloading and hands it every
// new download.
package library

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"

	"powerhour/internal/config"
)

// Request describes the video a plan row wants.
type Request struct {
	VideoID   string  // YouTube video id
	Names     []Name  // every artist/title pair known for it, best first
	PriorPath string  // where it was last seen, when known
	BaseName  string  // filename (without extension) a download of it would get
	Duration  float64 // length in seconds, 0 when unknown
	Details   Details // how the plan categorizes it
}

// Details categorize a video in a library that keeps such fields.
type Details struct {
	Version string // which cut or performance, e.g. "Live"
	Kind    string // the library's own category name, e.g. "official video"
	Year    int    // 0 when unknown
}

// Name is one artist/title pair.
type Name struct {
	Artist string `json:"artist"`
	Title  string `json:"title"`
}

// Video is a file a library holds.
type Video struct {
	Ref string `json:"ref,omitempty"` // the library's own id for it
	Name
	Path      string  `json:"path"`
	SizeBytes int64   `json:"size_bytes,omitempty"`
	Duration  float64 `json:"duration_seconds,omitempty"`
	Relocated bool    `json:"-"` // the same file as Request.PriorPath, at a new path
	New       bool    `json:"-"` // Add just created it, so nobody has categorized it yet
}

// Library stores downloaded videos. Folder and Mtvarr implement it.
type Library interface {
	// Name is the value a collection's `library:` field uses.
	Name() string
	// Managed reports whether the library owns its files, so powerhour must
	// never delete, move or rename one.
	Managed() bool
	// Find returns the video this request names, by identity only.
	Find(ctx context.Context, req Request) (Video, bool, error)
	// Candidates returns videos that carry the same artist and title but no
	// identity. A person decides whether one is the same cut.
	Candidates(ctx context.Context, req Request) ([]Video, error)
	// Link records that the library's video ref is the YouTube video videoID.
	Link(ctx context.Context, ref, videoID string) error
	// Describe fills in the details the library's video lacks, never replacing
	// one it has, and returns the video as it then stands.
	Describe(ctx context.Context, v Video, d Details) (Video, error)
	// Add stores the finished download at path and returns where it now is.
	Add(ctx context.Context, path string, req Request) (Video, error)
}

// Open returns the library a collection uses. folderDir is where the folder
// library keeps downloads.
func Open(cfg config.Config, collection, folderDir string) (Library, error) {
	switch name := cfg.Collections[collection].LibraryName(); name {
	case config.LibraryFolder:
		return NewFolder(folderDir), nil
	case config.LibraryMtvarr:
		lib, err := NewMtvarr(cfg.Library.Mtvarr, os.Getenv(MtvarrKeyEnv))
		if err != nil {
			return nil, fmt.Errorf("collection %q: %w", collection, err)
		}
		return lib, nil
	default:
		return nil, fmt.Errorf("collection %q: unknown library %q", collection, name)
	}
}

// MatchError reports a video that is not in the library by identity, while
// the library holds files of the same artist and title. Downloading would
// risk a duplicate and using one would risk the wrong cut, so it waits for a
// decision.
type MatchError struct {
	Library    string
	VideoID    string
	Duration   float64
	Candidates []Video
}

func (e *MatchError) Error() string {
	c := e.Candidates[0]
	return fmt.Sprintf("%s has %s – %s (%s) and this row's video is %s; run `powerhour library match` to say whether they are the same",
		e.Library, c.Artist, c.Title, FormatLength(c.Duration), FormatLength(e.Duration))
}

// AsMatchError unwraps err to a *MatchError.
func AsMatchError(err error) (*MatchError, bool) {
	var m *MatchError
	ok := errors.As(err, &m)
	return m, ok
}

// FormatLength renders seconds as M:SS, or "unknown length".
func FormatLength(seconds float64) string {
	if seconds <= 0 {
		return "unknown length"
	}
	s := int(seconds + 0.5)
	return fmt.Sprintf("%d:%02d", s/60, s%60)
}

var (
	bracketed = regexp.MustCompile(`\([^)]*\)|\[[^\]]*\]`)
	featuring = regexp.MustCompile(`(?i)\s(feat|ft|featuring)\b.*$`)
	nonWord   = regexp.MustCompile(`[^\p{L}\p{N}]+`)
)

func stripCredits(s string) string {
	return strings.TrimSpace(featuring.ReplaceAllString(bracketed.ReplaceAllString(s, " "), ""))
}

// comparable reduces a name so "Danza Kuduro (Official) ft. Lucenzo" and
// "Danza Kuduro" compare equal.
func comparableName(s string) string {
	s = strings.NewReplacer("'", "", "’", "").Replace(stripCredits(s))
	return strings.TrimSpace(nonWord.ReplaceAllString(strings.ToLower(s), " "))
}

func (n Name) matches(other Name) bool {
	artist, title := comparableName(n.Artist), comparableName(n.Title)
	return artist != "" && title != "" &&
		artist == comparableName(other.Artist) && title == comparableName(other.Title)
}
