package library

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"powerhour/internal/config"
)

func TestUploadThatStallsFails(t *testing.T) {
	release := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-release
	}))
	defer ts.Close()
	defer close(release)

	dir := t.TempDir()
	path := filepath.Join(dir, "a.mp4")
	if err := os.WriteFile(path, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	m, err := NewMtvarr(&config.MtvarrConfig{URL: ts.URL, Mount: dir}, "key")
	if err != nil {
		t.Fatal(err)
	}
	m.stall = 50 * time.Millisecond
	_, err = m.Add(context.Background(), path, Request{VideoID: "IwBS6QGsH_4", Names: []Name{{Artist: "A", Title: "B"}}})
	if err == nil || !strings.Contains(err.Error(), "no progress") {
		t.Fatalf("err = %v", err)
	}
}
