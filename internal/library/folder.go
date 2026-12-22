package library

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// Folder keeps downloads as plain files in one directory.
type Folder struct {
	dir string
}

// NewFolder returns the folder library rooted at dir.
func NewFolder(dir string) *Folder {
	return &Folder{dir: strings.TrimSpace(dir)}
}

func (f *Folder) Name() string  { return "folder" }
func (f *Folder) Managed() bool { return false }

// Describe does nothing: a plain folder keeps no details.
func (f *Folder) Describe(_ context.Context, v Video, _ Details) (Video, error) { return v, nil }

// Find looks for the file under its previous name, which survives the
// directory being moved, then under the name a download of it would get.
func (f *Folder) Find(_ context.Context, req Request) (Video, bool, error) {
	if f.dir == "" {
		return Video{}, false, nil
	}
	if req.PriorPath != "" {
		path := filepath.Join(f.dir, filepath.Base(req.PriorPath))
		if path != req.PriorPath {
			if v, ok := fileVideo(path); ok {
				v.Relocated = true
				return v, true, nil
			}
		}
	}
	base := strings.TrimSpace(req.BaseName)
	if base == "" {
		return Video{}, false, nil
	}
	if v, ok := fileVideo(filepath.Join(f.dir, base)); ok {
		return v, true, nil
	}
	entries, err := os.ReadDir(f.dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Video{}, false, nil
		}
		return Video{}, false, err
	}
	for _, e := range entries {
		// yt-dlp's leftovers (ID.f137.mp4, ID.temp.mp4, ID.webm.part) carry a second extension.
		ext, ok := strings.CutPrefix(e.Name(), base+".")
		if !ok || strings.Contains(ext, ".") {
			continue
		}
		if v, ok := fileVideo(filepath.Join(f.dir, e.Name())); ok {
			return v, true, nil
		}
	}
	return Video{}, false, nil
}

// Candidates is empty: every file here is already named for its video.
func (f *Folder) Candidates(context.Context, Request) ([]Video, error) { return nil, nil }

func (f *Folder) Link(context.Context, string, string) error {
	return errors.New("the folder library has nothing to link")
}

// Add keeps the file where the download put it.
func (f *Folder) Add(_ context.Context, path string, _ Request) (Video, error) {
	info, err := os.Stat(path)
	if err != nil {
		return Video{}, err
	}
	return Video{Path: path, SizeBytes: info.Size()}, nil
}

func fileVideo(path string) (Video, bool) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return Video{}, false
	}
	return Video{Path: path, SizeBytes: info.Size()}, true
}
