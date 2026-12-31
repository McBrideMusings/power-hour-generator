---
outline: deep
---

# Configuration

The optional `powerhour.yaml` file controls rendering defaults, overlay profiles, and project behavior. All fields are optional — missing values fall back to built-in defaults.

## Video Settings

```yaml
video:
  width: 1920
  height: 1080
  fps: 30
  codec: libx264
  crf: 20
  preset: medium
```

## Audio Settings

```yaml
audio:
  acodec: aac
  bitrate_kbps: 192
  sample_rate: 48000
  channels: 2
  loudnorm:
    enabled: true
    integrated_lufs: -14
    true_peak_db: -1.5
    lra_db: 11
```

The `loudnorm` section enables EBU R128-style loudness normalization. Adjust targets to match your delivery specs or set `enabled: false` to disable.

## File Settings

```yaml
files:
  plan: powerhour.csv
  cookies: cookies.txt
```

Point at a different CSV/TSV plan or supply a cookies text file for `yt-dlp` during fetches.

## Plan Settings

```yaml
plan:
  default_duration_s: 60
  headers:
    duration: ["length"]
    start_time: ["start"]
```

`default_duration_s` supplies a project-wide fallback (default 60 seconds) when the `duration` column is absent or empty. Per-row values override it.

`headers` maps canonical field names to alternate column names. Each field can list multiple acceptable header strings.

## Clips Settings

```yaml
clips:
  overlay_profile: song-main
  song:
    source:
      plan: powerhour.csv
      default_duration_s: 60
    render:
      fade_in_s: 0.5
      fade_out_s: 0.5
    overlays:
      profile: song-main
```

## Output Templates

```yaml
outputs:
  segment_template: "$INDEX_PAD3_$SAFE_TITLE"
```

See [Templates](/guide/templates) for the full list of available tokens.

## Download Settings

```yaml
downloads:
  filename_template: "$INDEX_$ID"
```

`filename_template` controls how cached source files are named. See [Templates](/guide/templates) for available tokens.

Downloads go to a shared folder at `~/.powerhour/library/`, so projects reuse each other's videos. Set `library.path` to move it, or `library.mode: local` to keep downloads in the project's own `cache/` directory. `powerhour library import` moves a project's existing downloads into the shared folder.

## Libraries

A collection's downloaded videos live in a library. `folder`, the default, is the shared download folder. `mtvarr` is a music video library served by an mtvarr instance.

```yaml
library:
  mtvarr:
    url: http://mtvarr.local:8000
    mount: /Volumes/media/musicvideos
collections:
  songs:
    plan: songs.yaml
    library: mtvarr
  interstitials:
    plan: interstitials.yaml
```

`mount` is where mtvarr's library share is mounted on this machine; powerhour reads the video files from there. The API key comes from the `MTVARR_API_KEY` environment variable and is never read from the config file.

For a YouTube row in an `mtvarr` collection, `fetch` and `render`:

1. Ask mtvarr for the row's YouTube id, and use its file when it has one.
2. Stop at that row when mtvarr has a video with the same artist and title but no YouTube id. A different cut would make `start_time` land in the wrong place, so `powerhour library match` shows both lengths and asks once.
3. Otherwise download the video and upload it to mtvarr, which names and files it. The plan's artist and title are used for the name, and YouTube's when the plan has none. The local copy is removed once mtvarr's file is confirmed on the share and the index is saved.

Three optional plan columns categorize the video in mtvarr: `version` ("Live at Wembley"), `kind` (`official video`, `lyric video`, `official audio`, `live`, `fan-made` or `other`) and `year`. `fetch` fills in what mtvarr lacks and never replaces a value it already has.

To pace a long fetch, put a `yt-dlp.conf` holding `-t sleep` in the project folder and run `fetch` from there. When YouTube refuses the address, asking for a sign-in or saying there were too many requests, `fetch` stops asking it, finishes the rows mtvarr already has, and exits with an error; run it again later to continue, or send downloads out through another address with a proxy.

When an upload fails, or makes no progress for two minutes, the row still renders from the local copy and the next `fetch` tries again. Links that are not YouTube videos stay in the folder.

powerhour never deletes, moves or renames a file in mtvarr's library. `powerhour doctor` checks the address, the key and the mount.

### Sheets

A collection's rows can come from a tab of a Google Sheet that anyone with the link can view. Open the tab, copy its address, and set it on the collection:

```yaml
collections:
  songs:
    plan: songs.yaml
    sheet: https://docs.google.com/spreadsheets/d/<id>/edit?gid=<tab>
```

The tab needs a row of headings that match the plan's columns (`Start Time` is `start_time`), the link among them. Other columns are ignored.

`powerhour sheet status` lists what differs and `powerhour sheet sync` brings it into the plan. Nothing syncs by itself. What the tab held at the last sync, or when a row first matched, is kept beside the plan in `songs.sheet.yaml`, so a sync only brings over what changed in the sheet:

- The plan's order, a start time edited in the plan and a row removed from it stay as they are.
- A song whose link was swapped keeps its place and its lock.
- A row with no link, no title or an unreadable start time waits until it is finished.

## Tool Requirements

```yaml
tools:
  yt-dlp:
    minimum_version: latest
    proxy: socks5://127.0.0.1:9050
```

Set explicit tool version requirements. Use a concrete version string or `latest`. Supply a `proxy` value when `yt-dlp` should route through a specific network proxy. To use one for every project, set it in `~/.powerhour/config.yaml`:

```yaml
downloads:
  proxy: socks5://127.0.0.1:9050
```

## Overlay Profiles

See [Overlays](/guide/overlays) for profile configuration.

## Collections

See [Collections](/guide/collections) for multi-CSV project setup.

## Timeline

```yaml
timeline:
  sequence:
    - collection: songs
      slice: start:30
      interleave:
        collection: interstitials
        every: 1
        placement: between
    - collection: songs
    - file: videos/outro.mp4
      fade_in: 0.5
```

Use `timeline.sequence` to seed the playback order: `powerhour order` materializes it into `playback-order.yaml`, which is what `powerhour finalize` and the timeline TUI actually read. `slice` and `interleave` describe how the order gets built, not the order itself — once materialized, `powerhour order` (swap/lock/shuffle) is what moves rows around.

Collection entries support `slice`, which selects rows relative to that collection's remaining cursor:

- `start:end` — take all remaining rows
- `start:30` — take the next 30 rows
- `31:end` — skip the next 30 remaining rows and take the rest
- `-5:end` — take the last 5 remaining rows
- `0%:50%` — take the first half of the remaining rows
- `50%:100%` — take the second half of the remaining rows

When `slice` is omitted it defaults to `start:end`. Percent bounds round down. A percentage split still covers every row, because each entry counts from where the one before it stopped.

To play one set of interstitials in the first half and another in the second, run `powerhour groups set christmas=50% newyear` ([CLI](/cli#interstitial-groups)). It writes one `repeat` collection per group and one sequence entry for each.

File entries do not support `slice`; use `file` plus optional `fade`, `fade_in`, and `fade_out` settings for standalone media inserts.

A file exported from a video editor can name its editor project with `project`. When the project was saved after the file was written, `status --json` reports `needs_export` for the entry, and `render` and `export` warn that the file has to be exported again.

```yaml
- file: media/show/intro.mp4
  project: intro.fcproj
```

## TUI Dashboard

```yaml
tui:
  auto_rerender: true
```

`tui.auto_rerender` (default `true`) controls whether the dashboard (`powerhour tui`) automatically brings a row's rendered segment back in sync in the background: an inline edit (`start_time`, `duration`, etc.) that leaves a rendered row stale triggers a re-render, and adding a new row triggers a fetch (if needed) followed by a render. A stale row — one whose current data no longer matches what was last rendered — is always shown in a distinct color regardless of this setting; turning it off just stops the automatic fetch/render, leaving you to trigger it manually with `r`.

## Full Example

```yaml
version: 1
video:
  width: 1920
  height: 1080
  fps: 30
  codec: libx264
  crf: 20
  preset: medium
audio:
  acodec: aac
  bitrate_kbps: 192
  sample_rate: 48000
  channels: 2
  loudnorm:
    enabled: true
    integrated_lufs: -14
    true_peak_db: -1.5
    lra_db: 11
outputs:
  segment_template: "$INDEX_PAD3_$SAFE_TITLE"
profiles:
  overlays:
    song-main:
      default_style:
        font_file: ""
        font_size: 42
        font_color: white
        outline_color: black
        outline_width: 2
        line_spacing: 4
      segments:
        - name: intro-title
          template: '{title}'
          style:
            font_size: 64
          position:
            origin: bottom-left
            offset_x: 40
            offset_y: 220
          timing:
            start:
              type: from_start
              offset_s: 0
            end:
              type: from_start
              offset_s: 4
            fade_in_s: 0.5
            fade_out_s: 0.5
clips:
  overlay_profile: song-main
  song:
    source:
      plan: powerhour.csv
      default_duration_s: 60
    render:
      fade_in_s: 0.5
      fade_out_s: 0.5
    overlays:
      profile: song-main
files:
  plan: powerhour.csv
  cookies: cookies.txt
downloads:
  filename_template: "$INDEX_$ID"
timeline:
  sequence:
    - collection: songs
      slice: start:30
      interleave:
        collection: interstitials
        every: 1
        placement: between
    - collection: songs
    - file: videos/outro.mp4
      fade_in: 0.5
plan:
  default_duration_s: 60
tools:
  yt-dlp:
    minimum_version: latest
    proxy: socks5://127.0.0.1:9050
```
