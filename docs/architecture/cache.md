# Cache System

The cache system in `internal/cache/` manages downloading and indexing source media files.

## Global vs Local Cache

By default, media is cached in a shared library at `~/.powerhour/library/sources/` with an index at `~/.powerhour/library/index.json`. This enables cross-project deduplication — if two projects reference the same YouTube video, it's only downloaded once.

The library root can be overridden via:
1. `POWERHOUR_LIBRARY` environment variable (highest priority)
2. `library.path` in `powerhour.yaml`
3. Default: `~/.powerhour/library/`

Set `library: { mode: local }` in `powerhour.yaml` to use a project-local cache at `<project>/cache/` with an index at `<project>/.powerhour/index.json`.

The switching happens via `paths.ApplyLibrary()`, which swaps `CacheDir` and `IndexFile` on the `ProjectPaths` struct. All downstream code (fetch, render, validate) is cache-location-agnostic — it operates on whichever paths are resolved.

`powerhour library import --project <dir>` moves files from a project's local cache into the shared library.

## Index

The index file tracks the relationship between plan rows and cached files:

- Source identifier (URL or local path)
- Cached file path
- ffprobe metadata (format, duration, streams)
- Download/copy status

`LoadFromPath()` and `SaveToPath()` provide generic path-based access. `Load(pp)` and `Save(pp, idx)` are convenience wrappers that use `pp.IndexFile`.

## Source Resolution

The cache service resolves sources in two ways:

- **URL sources** — downloaded via `yt-dlp` into the active cache directory
- **Local file sources** — copied (or referenced) into the active cache directory

A YouTube row in a collection with `library: mtvarr` goes through that library. `internal/library` defines the `Library` interface (`Find`, `Candidates`, `Link`, `Describe`, `Add`) and its two implementations, `Folder` and `Mtvarr`. `Service.Resolve` picks one from `ResolveOptions.Collection` and works through these in order: the indexed file, `Find`, an undecided same-name candidate (returned as `library.MatchError`), a leftover download, a new download, then `Add`. `Describe` follows `Find` and `Add`, filling in the plan's `version`, `kind` and `year` where the library has none; with `NoDownload` it is skipped, so lookups change nothing.

`Entry.Library` names the library managing a file and is empty when powerhour owns it. Every deletion of an indexed file goes through `cache.RemoveOwnedFile`, which leaves managed files and local originals alone. See [Libraries](/guide/configuration#libraries).

Source identification uses the link field from the CSV. For URLs, `yt-dlp` extracts a media identifier; for local files, the absolute path serves as the key.

### Local File Missing Handling

When a local file reference doesn't exist on disk, the cache returns `ResolveStatusMissing` instead of a hard error. This is intentional — local files aren't "fetched" so a missing file is a warning, not a fetch failure. The `LocalSourceMissingError` type in `service.go` enables this distinction.

## Service Construction

`NewService()` and `NewServiceWithStatus()` initialize the cache service. The status-aware variant accepts a `tools.StatusFunc` callback so tool detection progress can be reported to the TUI:

```go
svc, err := cache.NewServiceWithStatus(ctx, pp, logger, nil, status.Update)
```

Internally, this calls `tools.EnsureAll()` to verify all required tools in a single pass.

## Runner Abstraction

`runner.go` provides an abstraction over command execution, enabling:

- Real execution of `yt-dlp` and `ffprobe` in production
- Mock command runners in tests

This pattern allows cache tests to run without requiring external tools.

## Testability

The `newCacheService` variable in `fetch.go` is typed as the `NewService` signature for test injection. `newCacheServiceWithStatus` provides the status-callback variant.

## Exported Helpers

Several cache functions are exported for use by the CLI layer (e.g., `cache add`):

| Function | Description |
|----------|-------------|
| `ExtractYouTubeID(raw)` | Parse YouTube video ID from various URL formats |
| `CanonicalRemoteIdentifier(link, extractor, id)` | Build `extractor:id` or `urlhash:...` identifier |
| `HashIdentifier(id)` | SHA-256 hash of an identifier string |
| `SanitizeSegment(value)` | Sanitize a string for use in filenames |
| `TryLinkOrCopy(src, dest)` | Hard-link with copy fallback |
| `CopyFile(src, dest)` | Atomic file copy via temp file |
| `Service.QueryRemoteID(ctx, link)` | Query yt-dlp for video metadata without downloading |
| `Service.ProbeFile(ctx, path)` | Run ffprobe on an arbitrary file path |

## Cache Operations

| Operation | Description |
|-----------|-------------|
| **Fetch** | Download or copy source, update index |
| **Manual add** | Register a pre-downloaded file with its URL (`cache add`) |
| **Re-probe** | Run ffprobe on existing cached file, update metadata |
| **Match** | Check if source is already cached |
| **Validate** | Audit filenames against the active template |
