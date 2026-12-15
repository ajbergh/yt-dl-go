# Native Go download service

This engine is shared by the Wails desktop (`youtube-vault`) and browser/server
(`youtube-downloader`) editions. Desktop uses a native window, a private ephemeral
loopback listener, and an in-memory per-launch bearer delivered through the Wails
binding. `ADDR`, `API_TOKEN`, and origin/host overrides cannot expose that listener
to a network. See the [desktop guide](../../docs/DESKTOP.md).

The listener configuration, browser-opening behavior, and public-client authentication
below describe the browser/server edition unless stated otherwise. Storage,
scheduling, format selection, and media verification apply to both.

Temporary capture tabs apply [targeted player-data filtering](../../docs/UBLOCK_PLAYER_FILTERING.md)
before page scripts run. Publication requires matching source identity, complete
selected tracks, and duration/size checks. Sample-specific successes do not establish
universal delivery reliability. Live tests remain opt-in and require authorized
media; `YTDL_LIVE_MATRIX_STRATEGY=compatibility` exercises H.264/AAC separately from
the default `best` strategy.

This directory contains the local HTTP service compiled into the `youtube-downloader` executable (`youtube-downloader.exe` on Windows). The executable serves both this API and the embedded React UI from one origin; the UI connects automatically and reads/writes its job history and preferences through the service. The server validates requests, manages download jobs, and streams finalized files. It uses `github.com/kkdai/youtube/v2` for metadata and compatible direct streams, `chromedp` for browser-assisted adaptive video delivery, and `gomedia` to remux MP4 tracks. Audio-only jobs can either preserve the source AAC-in-MP4 stream as M4A with no transcoding or decode AAC and encode tagged MP3 entirely in Go; no FFmpeg or other audio executable is required.

This is a YouTube-only, local/single-user downloader. Download only content you own or are authorized to save. It does not import credentials or cookies from your normal browser profile, perform DRM decryption or paywall bypasses, or record live/HLS/DASH streams. Adaptive capture uses a temporary browser session that YouTube may authorize for that run.

## Browser/server run and build

The bundled UI is embedded from `dist/` in this directory. For development, run:

~~~
go mod download
go test ./...
go run .
~~~

To build the Windows executable after refreshing the frontend assets:

~~~
$env:CGO_ENABLED = '0'
go build -buildvcs=false -trimpath -ldflags='-s -w' -o ..\..\dist\youtube-downloader.exe .
~~~

The repository-level packaging scripts build the embedded frontend, validate the native host, and package Windows/Linux/macOS output with checksums. See [../../docs/PACKAGING.md](../../docs/PACKAGING.md).

Use the Go version pinned in `go.mod` (currently 1.27.4). The process listens on `127.0.0.1:8080` by default, serves the SPA at `/`, and asks the operating system to open that address in the default browser. `ADDR` changes the listener and browser URL. If automatic browser launch is blocked, visit the configured address manually. The built-in UI uses the same origin, so it also follows a custom `ADDR`.

## Format selection and adaptive HD / 4K path

`best`, `2160`, `1440`, `1080`, `720`, and `480` are maximum heights. Video jobs also carry `videoStrategy`: `best`, `compatibility`, `vp9`, or `av1`. `compatibility` is strict MP4 and selects only progressive MP4 or adaptive H.264 + AAC MP4. `best` preserves the automatic policy: through 1080p it favors the compatibility-oriented H.264/AAC path when competitive, while higher ceilings can use adaptive VP9 or AV1 WebM video with Opus audio. If no other automatic representation is eligible, adaptive MP4 can also be selected without a progressive fallback; if acquisition fails and no eligible fallback exists, the item fails rather than producing an incomplete file. At equal WebM resolution and frame rate the automatic policy prefers VP9 for broader decoder compatibility. `vp9` and `av1` explicitly prefer that codec within the quality ceiling; when unavailable, the selector falls back to the automatic best-supported representation and adds a disclosure to the job note. Audio-only jobs select a compatible AAC-in-MP4 stream. `audioFormat:"m4a"` preserves that stream directly with no lossy generation; `audioFormat:"mp3"` converts it at the requested bitrate using the in-process Go AAC decoder and MP3 encoder. Other source audio codecs are not currently selected.

For adaptive video, the service uses a process-wide temporary, headless Chrome-compatible session when direct/range delivery is insufficient. Each active item receives an isolated tab; Chrome shuts down after two idle minutes and on service shutdown. The browser obtains its own short-lived authorization while loading YouTube, and the service configures playback toward the requested H.264, VP9, AV1, Opus, or AAC codec family. It waits for media readiness, captures the selected SABR/UMP media fragments through the declared final fragment, and verifies the selected itag and completion boundary. H.264/AAC tracks are remuxed to MP4; VP9/AV1 + Opus tracks are timestamp-interleaved into seekable WebM with the pure-Go `ebml-go` library.

Chrome, Chromium, or Edge must be installed for this path. Discovery is automatic, or set `CHROME_PATH` to the executable. The temporary profile is not the user's normal profile and is discarded when the pooled process shuts down; the downloader does not import or persist the user's account credentials. This is distinct from the optional Go API bearer token documented below.

Browser playback requests use YouTube's representation quality names, including for cropped films whose actual height differs from the nominal label. Capture can advance playback within the contiguous media prefix already verified and saved for all requested tracks; missing fragments are never skipped. Capture deadlines allow real-time playback as well as the selected byte volume, since the requested accelerated playback rate is not guaranteed. When a preferred multichannel AAC track cannot be acquired natively, adaptive MP4 jobs try an available stereo AAC track before progressive audio and disclose that fallback in the job note.

Transient browser capture failures receive one retry using a fresh tab, including failures after media has started arriving. If autoplay switches to another video before capture finishes, the service restores the requested video at the verified saved prefix, retaining the selected quality. Restoration never runs during an ad and allows at most three attempts without prefix progress, with 15 seconds between attempts. Each attempt and the overall item remain deadline-bounded. If adaptive acquisition still fails, the optional 360p progressive MP4 recovery is used only when explicitly enabled for that job, and its use is disclosed in the job note. Some videos cannot expose an eligible compatible track; their item fails explicitly.

Browser pair capture shares the bounded reservation headroom with audio as well
as video. If browser capture exceeds that reservation, partial capture output is
discarded and verified native ranges can retry the same selected tracks. This
does not increase the configured job limit or implicitly lower the quality.
A reservation error is distinct from the aggregate job-limit error; diagnostic
logs identify browser-pair, browser-track, and mux-output failures.

## Automatic media resolution

Native recovery is enabled by default. No extra software, login, token file or environment variable is needed for this step. If a media URL expires or still returns HTTP 401 or 403 after the normal refresh, the Go client requests fresh signed URLs from a public TV playback session. It uses the matching player version in an isolated, time-limited Goja runtime. The server caches the compiled player in memory and shares the session lookup between the two tracks of a download.

The resolver checks the video ID, itag, MIME type, byte length, modification timestamp and variant before resuming at the verified offset. A new URL can return a temporary 403. The downloader checks the final range before starting parallel requests and can retry at six and eleven seconds after resolution. Cancellation interrupts the wait. Rate limits, storage failures and download limits remain separate errors.

If native delivery fails, eligible downloads automatically use the existing temporary browser session. This requires a supported browser and is unavailable while a bandwidth cap is active. A private video, sign-in requirement, unavailable track or upstream outage can still prevent completion.

With `YTDL_TRACE_PERFORMANCE=1`, the `native resolver` line identifies the delivery client and whether the matched stream carries a separate grant. A signed URL may succeed without one. Use the native-only test below to check both tracks without browser recovery.

## Optional native media authorization

If you already have a valid Google Video Server (GVS) [Proof of Origin token](https://github.com/yt-dlp/yt-dlp/wiki/PO-Token-Guide), set `YTDL_MEDIA_AUTH_FILE` to the absolute path of a private local JSON file before starting the server. Manual grants apply to the original native requests. Automatic resolution works without this file.

The following example contains a dummy token. Use one entry per video and extractor profile. Supply the raw base64url token and an RFC 3339 expiry no later than the actual expiration. Profiles are `android` (initial default), `ios`, `embedded` and `web`. A grant must work with the active client and session. Providing a grant does not force a profile change or guarantee that YouTube will accept the request.

~~~json
[
  {
    "videoId": "abcdefghijk",
    "client": "android",
    "expiresAt": "2030-01-01T00:00:00Z",
    "gvsToken": "dGVzdC1vbmx5"
  }
]
~~~

Keep the file outside the repository and download directory. Use a regular file of at most 1 MiB with owner-only permissions (0600 on Unix or a private user ACL on Windows). An invalid configured file prevents startup. Replace the file atomically to rotate tokens. Native attempts reread it, including after a 403 refresh. Unreadable, expired or unmatched grants leave the normal download and fallback behavior in place.

Only matching HTTPS Google Video playback requests receive the extra `pot` parameter. The downloader leaves existing tokens intact and keeps the configured token out of stored formats, resume records and browser capture.

To check both native tracks independently at a 1080p ceiling, run the following in PowerShell from this directory. The test uses temporary storage, skips browser fallback and fails if either track is rejected or incomplete. Leave `YTDL_MEDIA_AUTH_FILE` unset for a baseline.

~~~powershell
$env:YTDL_LIVE_NATIVE_URL = 'https://www.youtube.com/watch?v=HOfdboHvshg'
go test -run '^TestLiveNativeTracks$' -count=1 -v .
~~~

## Live resolution regression test

The opt-in live matrix downloads each supplied authorized video at every supported quality ceiling (`480`, `720`, `1080`, `1440`, `2160`, and `best`). Choose samples with different durations; additional comma-separated sample URLs are supported. Each ceiling selects the best eligible source at or below that height; a source with a lower maximum resolution is still tested. A download that falls back below its selected source resolution fails the test.

Run from this directory in PowerShell:

~~~powershell
$env:YTDL_LIVE_MATRIX_URLS = 'https://www.youtube.com/watch?v=HOfdboHvshg,https://www.youtube.com/watch?v=aqz-KE-bpKQ,https://www.youtube.com/watch?v=eRsGyueVLvQ'
go test -run '^TestLiveResolutionMatrix$' -count=1 -v -timeout 6h
~~~

These Blender samples cover a 52-second trailer, approximately 10-minute film, and approximately 15-minute film. The test uses temporary isolated storage, deletes each successful download after validation, and leaves the user's output directory untouched. It checks finalized sizes, reads actual container dimensions, requires audio and video tracks, and reads both tracks through their expected duration (with three seconds of endpoint tolerance). It does not decode every frame. Chrome-compatible browser installation and unrestricted YouTube access are required; upstream availability and delivery restrictions can fail a run independently of local regressions.

The matrix logs elapsed job time, finalized bytes, and output MiB/s for each sample and ceiling. Job time includes metadata, acquisition, muxing, and finalization; container validation runs afterward. Set `YTDL_TRACE_PERFORMANCE=1` for browser capture phase timings. Compare identical samples and strategies before and after a change; upstream delivery and browser startup can vary between runs. Sample subtests run concurrently, so their rates also reflect shared network/CPU use. Use one URL at a time to isolate single-job performance.

For a repeatable native-transfer measurement without YouTube variability, run `go test -run '^$' -bench '^BenchmarkNativeRangeDownload$' -benchmem -benchtime=5x -count=3`. This fixture transfers about 32 MiB with 20 ms of latency per request and includes file writes and syncs. It measures the range path, not browser delivery. Native windows use up to four 8 MiB ranges, bounded by four active requests per host across jobs. Each chunk uses a preallocated buffer with one extra byte to detect oversized responses. A window is checkpointed only after all its contiguous bytes have been written and synced; interruptions can re-download up to one window. Browser capture checks newly verified media every 500 ms while keeping idle player checks at two seconds, retaining the same safe seek boundary for both tracks.

## Caption sidecars

Inspection exposes the validated caption tracks reported by YouTube. A job may opt into one `subtitleLanguage` and choose `subtitleFormat` as `vtt` or `srt` (VTT is the default once a language is selected). Manual tracks are preferred over auto-generated ASR for the same language.

Caption retrieval stays inside the native Go service: only HTTPS YouTube `/api/timedtext` URLs are accepted, redirects are rejected, responses are capped at 5 MiB, and SRT conversion is performed in process. Caption URLs are never persisted. A caption failure is nonfatal to the media item; the finalized file receives `subtitleError` so the UI can disclose the sidecar-specific problem without converting a successful media download into a failed job.

Managed sidecars use the finalized media basename plus `.<language>.vtt` or `.<language>.srt`. Published sidecars use the resolved published media basename and live in the same output folder. Whole-job ZIP tickets include available managed sidecars. Playlist inspection samples an accessible entry to present language choices, while the worker resolves that selected language independently for every selected playlist item.

## Configuration

| Variable | Default | Validation / effect |
| --- | --- | --- |
| `ADDR` | `127.0.0.1:8080` | Valid `host:port`; non-loopback requires a token and explicit hosts |
| `DATA_DIR` | `%LOCALAPPDATA%\yt-dl-go`, `~/Library/Application Support/yt-dl-go`, or `$XDG_DATA_HOME/yt-dl-go` (fallback `~/.local/share/yt-dl-go`) | Private real directory; each job receives a random subdirectory. An explicit `DATA_DIR` remains the override. |
| `API_TOKEN` | unset | Bearer token for protected API routes; non-loopback bindings require at least 32 non-whitespace characters. The bundled UI does not send a token, so leave unset when using it. |
| `ALLOWED_ORIGINS` | own loopback listener origin; Vite origins with `-tags=dev` | Exact comma-separated HTTP(S) origins; no wildcards or trailing slash. Release builds require an explicit setting for cross-origin access. |
| `ALLOWED_HOSTS` | loopback authorities at listener port | Additional exact `host[:port]` authorities |
| `MAX_JOBS` | `32` | 1 through 1000 queued, downloading, processing, and paused jobs; finished Library records do not count |
| `JOB_TIMEOUT` | `none` | Optional overall job deadline; accepts `none`, `0`, or a duration of at least one second. Items have separate size- and duration-aware deadlines, and network reads fail after 60 seconds without data. |
| `RETENTION` | `never` | Keep finished Library records by default. An explicit duration of at least five minutes expires only records whose finalized files have verified published copies; empty failed/cancelled jobs are cleaned after 24h by default. |
| `CHROME_PATH` | unset | Chrome/Chromium/Edge executable for adaptive capture |
| `YTDL_MEDIA_AUTH_FILE` | unset | Absolute path to private native GVS grants (see above) |
| `NO_BROWSER` | unset | Legacy/automation switch; `1` suppresses automatic OS browser launch |

Runtime arguments `--background` and `--no-browser` are supported aliases that suppress automatic browser launch while keeping the HTTP service/workers in the foreground process. The service logs the UI URL so it can be opened manually later. Unknown runtime arguments are rejected instead of being silently ignored. `NO_BROWSER=1` remains supported for CI and existing automation. If the legacy `./downloads/state.db` is found and the destination is empty, startup offers a copy migration. Close any running downloader, then run `youtube-downloader --migrate-legacy-data` (with `DATA_DIR` set if a custom destination is intended). The command copies the database and managed data, rebases managed job and resumable-part paths, and leaves the original untouched. An empty destination database is saved beside the destination before the copy is installed.

The scheduler defaults to three concurrent media items and allows a persisted `maxConcurrentDownloads` preference from 1 to 6. Queued jobs carry a persisted `queuePosition`; a change signal wakes the scheduler, which always selects the lowest-position queued job next. Reordering never interrupts or changes already-active jobs. A persisted `bandwidthLimitBytesPerSec` preference applies one global inbound-media cap across active Go-managed transfers; `0` is unlimited. Limited reads use FIFO grants so concurrent transfers share the cap rather than allowing one stream to monopolize tokens. Because browser-assisted adaptive capture occurs outside the Go read loop, that fast path is bypassed while a bandwidth cap is active and the Go range downloader is used instead. Playlist entries use the same shared limit as separate jobs, so one playlist can download multiple entries at once. Explicit queued-item order is preserved for playlist execution, while original playlist positions remain attached to each item for filenames and metadata. Progress reports the combined active transfers. Each native stream can use up to four transfer routines. It writes exclusive temporary files, checks byte limits and declared stream sizes, then atomically finalizes files only after successful completion. Job configuration, history, finalized-file metadata, user preferences, and resumable item state are stored in the pure-Go SQLite database at `DATA_DIR/state.db`; bearer tokens and signed media URLs are never stored. Queue entries are normalized into `queue_items` rows and migrated from the earlier JSON representation at startup. Job snapshots update only changed queue, file, and failure rows in one transaction. A single persistence writer preserves mutation order and performs these database writes without holding the global job-state mutex. A restart re-queues interrupted jobs, leaves explicitly paused jobs paused, skips validated finalized playlist items, and resumes completed adaptive byte ranges when the source still permits them. Service shutdown drains the persistence writer after HTTP handlers and workers stop, then preserves a safe adaptive source part. Explicit user cancellation removes partial output but keeps files finalized earlier in the same job.

The MP3 encoder emits constant-bitrate audio with native ID3v2.3 metadata written before the encoded frames. Tags include available title, artist/channel, playlist album and track position, publish date, canonical source URL, and locally captured cover artwork when it is JPEG/PNG/WebP and no larger than 1 MiB. Tagging is best-effort and never makes otherwise valid audio fail. Encoding quality and compression efficiency differ from LAME; available bitrates are 128, 192, 256, and 320 kb/s. The API health response reports `mp3AudioSupported` and `pureGoAudioConversion` when this built-in path is available.

Inline MP3 preview tickets return `audio/wav`: the Go MP3 decoder prepares a temporary 16-bit PCM/WAV file to avoid silent gaps in Chromium decoding of reservoir-backed stereo-mode transitions. Its sample rate and channels are preserved, WAV byte ranges are supported, and the temporary file is removed after the response (also on failure/cancellation). This applies to existing Library MP3s; ordinary download tickets return the original MP3 bytes. No external audio executable is required.

Ticket links last five minutes. Individual-file transfers support one byte range; ZIP downloads stream finalized files without building a duplicate archive in memory. Completed Library records remain by default. With an explicit `RETENTION` duration, a record and its private managed files can expire only when all finalized media and caption sidecars still have verified published copies; active transfers and unexpired tickets also hold the record. Failed or cancelled jobs without finalized files are cleaned after 24 hours by default (or after the explicit duration).

## Library storage and upgrades

`downloadLocation` is the Library's single finalized-media location. New jobs
stage transfers, muxing, and artwork under `<downloadLocation>/.yt-dl-go/<jobID>`
and finalize media into the selected naming/subfolder layout. `DATA_DIR` retains
SQLite preferences, history, and resumable state; it is not a second media Library.
Each job records its download folder, so later setting changes do not move
existing files or redirect their playback/deletion paths.

Before accepting requests, startup reconciles tracked Library items with disk.
A missing media file removes its Library item and records an exclusion so later
history saves cannot restore it. Surviving playlist files remain. A missing
caption clears that sidecar; imported metadata-only records remain. An
unavailable Library root, permission error, changed-size file, or invalid path
preserves metadata rather than being treated as a deletion. Playback separately
validates the tracked regular file and expected size.

On upgrade, a valid folder copy takes precedence over an old private duplicate.
Legacy app-only media is copied into its recorded download folder; obsolete
private media is removed only after the new paths have been saved. Failed saves
roll back new migration outputs. Missing/invalid optional captions do not block
startup. Back up both `DATA_DIR` and the download folder with the app closed
before upgrading or rolling back.

## API

Control-plane API responses and errors return JSON. `GET /api/downloads/{ticket}` instead streams a file or ZIP. When `API_TOKEN` is configured, send `Authorization: Bearer TOKEN` except for `GET /api/health`, approved CORS preflight requests, and ticket download links. API JSON bodies must be one object no larger than 4096 bytes and cannot include unknown fields. The browser/server UI has no token-entry flow; if `API_TOKEN` is configured, use a token-capable external client. Desktop instead receives a private per-launch bearer through its Wails binding.

`GET /api/events` is a long-lived `text/event-stream` endpoint and remains bearer-protected like the rest of the control plane. It sends an initial `snapshot` containing the current jobs and settings, then emits `job-created`, throttled `job-progress`, `job-status`, `job-file-finalized`, `job-error`, `job-deleted`, and `settings-changed` events. Heartbeat comments keep idle connections alive. Slow clients use a bounded event buffer; the bundled UI also performs a 30-second full-job reconciliation so a dropped event cannot permanently desynchronize state. The frontend consumes SSE through authenticated `fetch` rather than native `EventSource`, preserving bearer-header support for external/tokenized use. SSE requests are exempt from the normal short response write deadline so a healthy stream can remain connected indefinitely.

| Endpoint | Purpose |
| --- | --- |
| `GET /api/health` | Reports native-engine readiness, configured YouTube extraction profiles, and capabilities. The extractor probe validates local profile configuration; it does not contact YouTube. |
| `POST /api/inspect` | Inspects a video or playlist and returns metadata, supported quality ceilings, and available/sample caption tracks |
| `GET /api/settings` | Reads persisted UI preferences |
| `PUT /api/settings` | Saves validated preferences to SQLite |
| `POST /api/folders/select` | Opens the local OS folder picker and returns the selected absolute folder; `{}` body |
| `POST /api/jobs` | Creates a download job; returns `202` and the job |
| `POST /api/jobs/bulk` | Applies pause/resume/cancel/delete to 1–100 unique `jobIds`; returns `jobs`, `deletedIds`, and per-ID `failures`. Successful IDs are committed independently; Library media is preserved on delete. |
| `POST /api/jobs/{id}/retry-failed` | Re-queues eligible failed/cancelled playlist items together while preserving successful files |
| `PUT /api/jobs/{id}/configuration` | Edits quality, video strategy, audio format/bitrate, and category for queued or paused jobs; finalized media is preserved |
| `GET /api/jobs` | Lists jobs, newest first |
| `GET /api/library` | Lists finalized Library records from durable per-file storage, newest first; optional pagination and search/filter parameters are described below |
| `GET /api/events` | Authenticated Server-Sent Events stream with an initial snapshot and live job/settings updates |
| `GET /api/jobs/{id}` | Returns one job |

| Endpoint | Purpose |
| --- | --- |
| `POST /api/jobs/{id}/pause` | Pauses a queued or active job |
| `POST /api/jobs/{id}/resume` | Resumes a paused job |
| `POST /api/jobs/{id}/cancel` | Cancels a queued or active job |
| `POST /api/jobs/{id}/retry` | Creates a fresh job from a failed, partial, or cancelled job |
| `POST /api/jobs/{id}/retry-item` | Re-queues exactly one failed/cancelled playlist item using `{"index":N}` while preserving successful sibling files |
| `PUT /api/queue/order` | Reorders all currently queued jobs atomically using `{"jobIds":[...]}` |
| `POST /api/jobs/{id}/next` | Moves one queued job to the front of the queued-job order |
| `PUT /api/jobs/{id}/items` | Reorders a queued playlist using original `playlistIndexes` |
| `DELETE /api/jobs/{id}` | Removes a stopped job and its Library metadata/working files while preserving media in the download folder |
| `DELETE /api/jobs/{id}/history` | Removes stopped Queue history while preserving Library items and disk files |
| `DELETE /api/jobs/{id}/library-items/{fileId}` | Removes one Library item and its working files/artwork; preserves job history, sibling items, and media in the download folder |
| `DELETE /api/jobs/{id}/all` | Deletes tracked Library media, caption sidecars, working files, and history; backs the Library Delete files action |
| `POST /api/jobs/{id}/filesystem` | Performs a path-validated `copy-path`, `reveal`, or `open-folder` action for one tracked Library file |
| `POST /api/jobs/{id}/ticket` | Creates a five-minute link for a job ZIP or one file |
| `GET /api/jobs/{id}/thumbnail?fileId=FILE_ID` | Serves captured local thumbnail artwork for one finalized file through authenticated API access |
| `GET /api/downloads/{ticket}` | Streams the ticket's archive or file |

Job creation accepts optional `startPaused: true` to save a paused job without starting it. The default is immediate queueing. Media-setting changes invalidate unfinished resumable output; completed playlist siblings keep their original settings and files.

`GET /api/library` without query parameters preserves the `{ "jobs": [...] }` response. Add `limit` (1–100, default 50) to opt into cursor pagination. The paged response contains `jobs`, `totalJobs`, optional `nextCursor`, global `categories` and `channels` facets, and global Library storage `stats`. Pass the returned cursor as `cursor` to fetch the next page. Optional `q`, `type` (`video` or `audio`), `category`, and `channel` parameters filter results on the server; reset the cursor when changing filters. Pages contain whole source-job groups, including every finalized file for selected jobs.

Create a video job with:

~~~json
{
  "url": "https://www.youtube.com/watch?v=VIDEO_ID",
  "quality": "1080",
  "rightsConfirmed": true
}
~~~

For audio-only output, include `"mediaType":"audio"` and optionally set `"audioFormat":"mp3"` (the backward-compatible default) or `"audioFormat":"m4a"`. MP3 jobs may choose a bitrate, for example `"audioBitrate":"256k"`; M4A jobs preserve the selected AAC source stream and ignore MP3 bitrate. A job may also include `"category":"Music"`; the value must match one of the configured `userCategories`. If `category` is omitted, the current `defaultCategory` is captured for backward compatibility. The service reports built-in pure-Go MP3 capability through `GET /api/health`.

To request a caption sidecar, include a language code returned by inspection, for example `"subtitleLanguage":"en"`, and optionally `"subtitleFormat":"srt"`. Supported formats are `vtt` and `srt`; VTT is used when a language is supplied without an explicit format. `subtitleFormat` is rejected when no language is selected.

Valid qualities are `best`, `2160`, `1440`, `1080`, `720`, and `480`. `mediaType` is optional and defaults to `video`; set it to `audio` for audio-only output. For audio jobs, `audioFormat` defaults to `mp3` and accepts `mp3` or `m4a`. MP3 `audioBitrate` defaults to `192k`; accepted values are `128k`, `192k`, `256k`, and `320k`. M4A output uses the source AAC bitrate without transcoding. `category` is optional; when supplied it must match an active configured user category and is captured with the job for output naming and category-based folder routing. The URL must be an HTTPS YouTube or `youtu.be` video, shorts, live, or playlist URL with valid IDs. A watch URL containing `list=` is treated as a playlist. Playlist inspection returns the full exposed `entries` array with one-based original indexes. A playlist job may omit `items` to process every exposed entry, or provide a selected subset where each item includes its original `index` and 11-character video `id`. The worker re-fetches playlist metadata and rejects stale or mismatched selections before downloading. Selected items default to original playlist order. Before a job starts, users may explicitly reorder queued playlist items; queue indexes are reassigned contiguously for progress/resume while managed filenames and MP3 track numbers still retain each item's original playlist index. Inaccessible or hidden entries cannot be independently counted and are disclosed in the job note.

Inspect a link with `POST /api/inspect` and `{"url":"https://www.youtube.com/watch?v=VIDEO_ID"}`. Video inspection returns title, channel, duration, safe thumbnail URL, publish date, supported quality ceilings, whether a standalone audio stream is available, and validated caption-track metadata. Playlist inspection returns its exposed item count and up to ten preview entries, and samples up to five accessible entries until it finds caption tracks for the selection UI; it does not expose signed media or caption URLs. Preferences support `defaultQuality` (`best`, `2160`, `1440`, `1080`, `720`, or `480`), `defaultVideoStrategy` (`best`, `compatibility`, `vp9`, or `av1`), `maxConcurrentDownloads` (1–6), `bandwidthLimitBytesPerSec` (`0` for unlimited, otherwise up to 1 GiB/s), an absolute `downloadLocation`, a `namingPattern` with `{channel}`, `{title}`, `{resolution}`, `{category}`, `{id}`, `{upload_date}`, `{playlist}`, `{index}`, `{ext}`, `{fps}`, and `{codec}` tokens, `subfolderSorting` (`channel`, `category`, or `flat`), a `defaultCategory`, and up to 50 `userCategories`. Output file and folder modes are stored as four-digit octal strings (`0600` and `0700` by default); these POSIX permission bits are applied on Linux/macOS and do not control Windows ACLs. Settings are stored in SQLite. Each job captures its selected `videoStrategy` plus output preferences when queued, and whole-job retries preserve that strategy. Storage policies and the `storageMode` settings/response field have been removed; old database columns remain for upgrade compatibility. Retention preserves the sole Library media copy. Explicit `DELETE /api/jobs/{id}/all` is required to delete it. Finalized jobs also make a best-effort capture of validated YouTube thumbnail artwork (JPEG, PNG, or WebP, maximum 5 MiB) through the guarded HTTPS client. Artwork capture failure does not fail the media job, and the original approved remote thumbnail URL remains fallback metadata.

Pause and resume use `POST` with `{}`. A paused active job keeps finalized files; an interrupted progressive item may restart on resume, while supported adaptive byte ranges can resume. Retry requires `{"rightsConfirmed":true}` and creates a new job so the original result and error history remain inspectable. For stopped playlist jobs, `POST /api/jobs/{id}/retry-item` accepts `{"index":N}` only for a failed or cancelled queue row. It reuses the same job, preserves valid finalized siblings and their file IDs, persists the retry marker in `queue_items`, retries only the targeted row, and can survive a restart without expanding into a full-playlist retry. `DELETE /api/jobs/{id}/history` removes only Queue history; Library metadata, disk files, and unexpired tickets remain usable. Retry and other queue-history actions are unavailable after history removal.

`DELETE /api/jobs/{id}/library-items/{fileId}` removes one Library item and its job-owned working files/artwork while preserving disk media, history, and siblings. An exclusion prevents later history saves from recreating that item. `DELETE /api/jobs/{id}` removes a stopped job and Library metadata but keeps disk media. Both metadata-removal APIs remain available to API clients; the Library screen exposes only the destructive `DELETE /api/jobs/{id}/all` action. The former `/managed` and `/published` deletion endpoints are removed. Destructive operations reject active transfers.

A job includes `id`, `url`, `kind`, `quality`, `mediaType` (`video` or `audio`), `audioFormat`, `audioBitrate`, optional `subtitleLanguage`/`subtitleFormat`, `category`, `status`, `title`, `progress`, byte counts, transfer speed, ETA, `currentItem`, `activeItemCount`, playlist counts, `files`, `error`, `createdAt`, `note`, and `failures`. For parallel transfers, progress and byte counts aggregate the active items; `currentItem` shows an active title and how many more are running. Audio jobs produce tagged `.mp3` files or original-AAC `.m4a` files according to `audioFormat`. File objects include `id`, `name`, `size`, `height`, and `mimeType`, plus available title, author, duration, remote thumbnail fallback, publish-date metadata, `managedAvailable`, and `publishedAvailable`. The availability names remain for compatibility: new finalized files have `managedAvailable: false`, while `publishedAvailable` records availability of the sole download-folder file. When requested, `subtitle` describes the finalized sidecar (language, label, format, size, recorded availability and relative output path); `subtitleError` reports a nonfatal caption-specific failure. When durable artwork was captured, `thumbnailLocalAvailable` and `thumbnailMimeType` describe the local artwork cache; clients should fetch it through the authenticated thumbnail endpoint rather than using a filesystem path. Per-item `failures` use one-based indexes.

Create a ticket with `{}` for a ZIP or `{"fileId":"FILE_ID"}` for a single finalized file. Add `"inline":true` only with a `fileId` to create a 30-minute preview ticket; ordinary download tickets expire after five minutes. The response is `{"path":"/api/downloads/TICKET"}`. Open that path relative to the service origin without adding the bearer token to the URL. Single-file tickets support one HTTP byte range; inline tickets use `Content-Disposition: inline` so browser media controls can seek without loading the whole file into JavaScript memory.

For local filesystem actions, post `{"fileId":"FILE_ID","action":"reveal"}` (or `open-folder` / `copy-path`) to `/api/jobs/{id}/filesystem`. The server resolves the path exclusively from persisted file metadata, re-validates that it remains beneath the job’s configured output location, verifies the file still exists with the expected size, and never accepts an arbitrary client-supplied path. `POST /api/folders/select` invokes the native interactive folder chooser on Windows and macOS; Linux uses `zenity` when installed. A cancelled picker returns `204`. Reveal uses Explorer file selection on Windows and `open -R` on macOS. Linux Reveal uses the freedesktop FileManager1 ShowItems method to select the file, falling back to xdg-open on its containing folder if the service is unavailable.

## Version and update API

`GET /api/health` includes `version`, `commit`, and `buildDate`. Ordinary local/branch builds report `dev`, `unknown`, and `unknown`; tagged release builds inject immutable values through the package build scripts.

Authenticated `GET /api/update` returns the current version, the latest stable GitHub Release when available, whether an update exists, the validated release URL, and `automaticUpdate:false`. Development builds do not contact GitHub and return `developmentBuild:true`. Release checks use a six-second timeout, reject redirects, bound the response body to 64 KiB, require semantic-version tags, reject drafts/prereleases, and accept release links only under `https://github.com/ajbergh/yt-dl-go/releases/`.

The endpoint never downloads an executable and never applies an update.

## Operational guidance

Keep the listener on loopback where possible. The default bundled UI is intended for this local, tokenless mode. A network-visible deployment needs TLS, a long random token, exact origin and host allowlists, firewall/rate controls, and disk quotas; use an external API client that can send the bearer token because the bundled UI has no token field. Do not treat it as a public download service or run it under an account that exposes unrelated private files.

The native client permits public HTTPS media access and validates destination addresses and redirects before dialing. That is an application safeguard, not a replacement for operating-system or network egress policy.

## Tests

~~~
go test ./...
go vet ./...
~~~

The unit suite uses fake metadata and streams to cover format selection, download completion, limits, cancellation, playlist selection/reordering, single-item retry, restart persistence, caption inspection/conversion/publishing/archives, API validation, authenticated SSE framing/lifetime/event delivery, tickets, ranges, retention, and browser-assisted fallback logic.

When FFmpeg is available, `TestMP3PreviewPreservesAudioSignal` also converts non-silent stereo sources at 44.1 and 48 kHz and independently decodes the MP3, checking channel fidelity and rejecting metadata parser errors. This optional test skips if FFmpeg is absent; the app does not require it.

The live test is opt-in, downloads real media, and requires working internet access plus a Chrome-compatible browser for the adaptive-HD case. Replace the sample URL with an accessible video you are authorized to download:

~~~
$env:YTDL_LIVE_DOWNLOAD_URL = 'https://youtu.be/y0KRrtfy2pY?si=ERBKJkjkY-SoPC4I'
$env:YTDL_LIVE_MIN_HEIGHT = '1080'
go test -run TestLiveDownload -count=1 -v
~~~

Live behavior depends on YouTube's current service and can change; a successful run does not guarantee future availability or a particular resolution.

See [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md) before distributing a build. AAC decoding uses an LGPL-2.1-or-later Go module; include its license and satisfy the applicable source and relinking terms when distributing binaries.

### Destination disk space

Downloads have no per-job byte cap. The retired `MAX_JOB_BYTES` environment variable and saved `max_job_bytes` values are ignored. The old database column is retained for upgrade compatibility; `maxJobBytes` is no longer part of the settings API.

`GET /api/storage` returns advisory warnings for the configured download folder and captured destinations of queued, active, and paused jobs. The UI checks immediately on connection/folder changes and every 10 seconds, and shows a warning when available space is strictly below 5% of total disk capacity. Warnings clear when space recovers and never pause or reject downloads. Windows uses `GetDiskFreeSpaceEx`; macOS and Linux use `statfs`, counting space available to the current process. New folders use their nearest existing ancestor. Disk-stat failures do not block downloads; actual write failures still fail the affected job.
