# Bug, Performance, Concurrency & Video-Type Review Guide

**Date:** 2026-12-13  
**Baseline:** `go test -count=1 ./...` in `src/server/` passes (41.0s).  
**Goal:** Eliminate correctness bugs, achieve maximum download throughput and concurrency across single videos and playlists, and support all YouTube video types reliably without regressions.

---

## Status Tracker

| ID | Phase | Severity / Impact | Area | Summary | Status |
| --- | --- | --- | --- | --- | --- |
| `PERF-001` | 1 | Critical | Extractor / Decipher | Fix `decryptNParam` (`"v"` -> `"n"`) & bounds-check `extraFunction` | Done |
| `PERF-002` | 1 | Critical | Transport / Extractor | Reuse pooled HTTP transports (`rangeHTTPClient` + metadata), cache `visitorId`/`playerCache`, fix `X-Youtube-Client-Name`, make `/watch` HTML `PublishDate` optional | Done |
| `PERF-003` | 1 | High | Native Ranges | Fix `200 OK` full-body handling on range requests & make `onSlow` format refresh non-blocking and resettable | Done |
| `PERF-004` | 1 | Medium | URLs / Playlists | Align playlist ID regex (`2..200`), support `/embed/`, `/v/`, and `#fragment` URLs | Done |
| `PERF-005` | 2 | Critical | Adaptive Video | Switch MP4/WebM adaptive video to native-first with lazy browser fallback + shared cooldown, and download video + audio in parallel | Done |
| `PERF-006` | 2 | Critical | Concurrency | Decouple/scale per-host HTTP & semaphore limits, raise `MaxConcurrentDownloads` ceiling (backend + UI), scale playlist worker pool | Done |
| `PERF-007` | 2 | High | Pipeline / Slots | Release video download slots before muxing/tagging, overlap video thumbnail fetch, deduplicate chapter MP3 thumbnails & sequentialize chapter encoders | Done |
| `PERF-008` | 2 | High | Muxing / Disk I/O | Interleave MP4 video/audio packets, preserve audio sample rate, buffer MP4/WebM muxer I/O, eliminate double `fsync` & optimize metadata tagging | Done |
| `PERF-009` | 2 | High | Browser / SABR | Batch SABR checkpoints instead of per-segment `fsync` + SQLite commit, avoid double CDP body fetch, unlock `browserPool.mu` during launch/teardown | Done |
| `PERF-010` | 2 | Medium | SQLite / SSE / Limiter | Enable `PRAGMA synchronous=NORMAL` in WAL, fix playlist progress clobbering (`99%`/`100%`), throttle/optimize SSE progress snapshots, fix `bandwidthLimiter` burst & spurious wake grants | Done |
| `FMT-001` | 3 | High | Vertical / Shorts | Match quality ceiling on short edge (`min(Width, Height)`) / `QualityLabel` so 1080p vertical Shorts aren't downgraded | Done |
| `FMT-002` | 3 | High | AV1-in-MP4 | Support YouTube's primary AV1 `video/mp4` streams (`av01`, itags 394–402, 571, 694–702) in selection, muxing, and browser policy | Done |
| `FMT-003` | 3 | High | Cross-Container / MKV | Support cross-container pairing (H.264/VP9/AV1 + AAC/Opus) via Matroska (`.mkv`) muxing and allow adaptive streams without `InitRange`/`IndexRange` | Done |
| `FMT-004` | 3 | Medium | Audio Formats | Expand audio selection to support Opus (`audio/webm`), HE-AAC (`mp4a.40.5`), and multichannel AAC fallback | Done |
| `FMT-005` | 3 | Medium | 8K & Media Fidelity | Add `4320` (8K) quality ceiling option and preserve media metadata cleanly | Done |
| `FMT-006` | 3 | Medium | HLS / DASH Manifests | Support native HLS (M3U8) and DASH (MPD) manifest downloading for live/DVR/manifest-only videos | Done |

---

## Detailed Findings & Implementation Steps

### Phase 1: Critical Extractor, Decipher & HTTP Transport Fixes

#### `PERF-001`: Fix `decryptNParam` (`"v"` -> `"n"`) & bounds-check `extraFunction`
- **Files:** `src/server/third_party/youtube/decipher.go`
- **Root Cause:**
  1. `decryptNParam` calls `query.Get("v")` and `query.Set("v", nDecoded)` instead of `"n"`. YouTube throttles URLs whose `n` query parameter is not transformed (~50–100 KB/s), so `unThrottle` wastes a full `base.js` fetch and leaves URLs throttled.
  2. `extraFunction` loops `for brackets := 1; brackets > 0; pos++` without checking `pos < len(config)` or `pos >= 2`, risking out-of-bounds panics on unexpected JS syntax.
- **Implementation Steps:**
  1. Change `query.Get("v")` / `query.Set("v", nDecoded)` to `"n"`.
  2. Guard `extraFunction` with `pos < len(config)` and safe backslash-escape checking (`pos >= 1` / `pos >= 2`), returning a descriptive error instead of panicking.
  3. Add unit tests verifying `decryptNParam` rewrites `"n"` (not `"v"`) and `extraFunction` returns an error rather than panicking on unterminated JS bodies.

#### `PERF-002`: Shared pooled HTTP transports, cached `visitorId` & `playerCache`, profile-accurate headers, and non-fatal watch-page scrape
- **Files:** `src/server/main.go`, `src/server/native.go`, `src/server/network.go`, `src/server/third_party/youtube/client.go`
- **Root Cause:**
  1. `server.rangeHTTPClient` is never initialized in `newServer`, so `downloadNativeRangeWindows` allocates a new `nativeHTTPClient(0)` (new `http.Transport` + connection pool) on every track and never calls `CloseIdleConnections()`.
  2. `withYouTubeProfile` creates a brand-new `youtube.Client` and `nativeHTTPClient` on every metadata call, wiping `visitorId` and `playerCache` every time.
  3. Because `visitorId` is empty, `httpPost` calls `refreshVisitorId()` -> `GET https://www.youtube.com` (full homepage HTML) **without `ctx`** (ignoring cancellation/timeouts) on every single API call.
  4. `httpPost` hardcodes `X-Youtube-Client-Name: 3` (`ANDROID`) even when running `IOS`, `WEB`, or `WEB_EMBEDDED_PLAYER`.
  5. `videoFromID` unconditionally fetches the entire `/watch?v=<id>` HTML page after Innertube succeeds just for `PublishDate`, and fails the whole video if that extra HTML scrape fails.
- **Implementation Steps:**
  1. Initialize a shared `s.rangeHTTPClient` in `newServer` (and a shared metadata `http.Client` per timeout/default in `native.go`) so TCP/TLS/HTTP2 connections are pooled and reused across items and tracks, and close idle connections on server shutdown.
  2. Add a shared, thread-safe, TTL-bounded `visitorId` cache and shared `playerCache` in `third_party/youtube` (passing `ctx` into `refreshVisitorId(ctx)` so cancellation/timeouts are always respected).
  3. Map `X-Youtube-Client-Name` accurately per `ClientInfo.Name` (`WEB=1`, `ANDROID=3`, `IOS=5`, `WEB_EMBEDDED_PLAYER=56`, `ANDROID_VR=28`).
  4. In `videoFromID`, only fetch `/watch?v=<id>` when `v.PublishDate.IsZero()` (best-effort; never fail an already-valid Innertube video if the supplementary watch-page scrape fails).
  5. Add unit tests verifying client-name header mapping, context cancellation in `refreshVisitorId`, non-fatal watch-page `PublishDate` fallback, and shared `rangeHTTPClient` initialization.

#### `PERF-003`: Fix `200 OK` range fallback & non-blocking `onSlow` refresh
- **Files:** `src/server/worker.go`, `src/server/native_ranges.go`
- **Root Cause:**
  1. `validRangeResponse` returns `true` for `200 OK` whenever `start == 0`, even if the server ignored `Range` and returned a full multi-chunk response (`total > chunkSize`). `readNativeRange` then reads `chunkSize+1` bytes, sees `err == nil`, rejects it as `&nativeRangeFailure{}`, tears down the connection, and fails after retries.
  2. `runNativeRangePipeline` invokes `onSlow()` synchronously inside the result consumer goroutine, blocking progress/flushes and stalling workers for up to `metadataTimeout` (2 minutes). `refreshedSlow` also never resets across outer retries.
- **Implementation Steps:**
  1. Require `validRangeResponse` on `200 OK` to accept only when `start == 0 && end+1 == total` (single-chunk full response); otherwise surface a distinct `rangeUnsupported` signal so callers can cleanly stream sequentially when a server ignores `Range` instead of failing 3 retries.
  2. Run `onSlow` asynchronously in a bounded goroutine (joined before `runNativeRangePipeline` exits, gated by an atomic guard per pipeline run so retries can refresh again if needed).
  3. Add regression tests for `200 OK` on multi-chunk sources and non-blocking `onSlow` refresh.

#### `PERF-004`: Align playlist ID regex & expand accepted YouTube URL forms
- **Files:** `src/server/server.go`, `src/server/third_party/youtube/playlist.go`
- **Root Cause:**
  1. `playlistIDRegex` in `third_party/youtube/playlist.go` only permits 13–42 characters, rejecting valid longer or shorter playlist IDs accepted by `server.go` (`2..200`).
  2. `canonicalURL` rejects `/embed/<id>`, `/v/<id>`, and URLs containing `#fragment` (e.g., `#t=30s`).
- **Implementation Steps:**
  1. Widen `playlistIDRegex` / `playlistInURLRegex` to `[A-Za-z0-9_-]{2,200}`.
  2. Accept `/embed/<id>` and `/v/<id>` in `canonicalURL` and safely ignore harmless URL fragments (while still rejecting malformed/non-YouTube URLs).
  3. Add unit tests for `/embed/`, `/v/`, fragment URLs, and short/long playlist IDs.

---

### Phase 2: Maximum Throughput & Concurrency Pipeline

#### `PERF-005`: Native-first adaptive video with lazy browser fallback + shared cooldown + parallel video/audio download
- **Files:** `src/server/worker.go`, `src/server/audio_transport.go`, `src/server/browser_pair.go`
- **Root Cause:**
  1. `transferAdaptiveMP4` and `transferAdaptiveWebM` eagerly acquire headless Chrome and try browser playback **before** trying fast native HTTP ranges, forcing 4K video into `1x` real-time browser playback.
  2. On the native path, video downloads completely before audio starts.
- **Implementation Steps:**
  1. Generalize `audioTransportState` into a shared `nativeTransportState` (host + profile + itag cooldown for 401/403 authorization rejections, plus fast startup timeout when browser fallback is available).
  2. Update `transferAdaptiveMP4` and `transferAdaptiveWebM` to try native ranges first (unless a `browser-sabr` checkpoint already exists or the host/profile/itag is in authorization cooldown), downloading video and audio tracks **concurrently** in parallel goroutines.
  3. Only acquire the browser provider lazily when native ranges fail with a recoverable transport/auth/startup error, preserving existing dual-track browser capture (`captureAdaptivePair`), resume checkpoints, and `Allow360pFallback` semantics.
  4. Verify all existing adaptive/browser/resume tests pass and add tests proving native-first skips Chrome launch when native succeeds and overlaps video+audio downloads.

#### `PERF-006`: Decouple & scale concurrency limits (per-host, transport, jobs/items, UI)
- **Files:** `src/server/network.go`, `src/server/native_ranges.go`, `src/server/server.go`, `src/server/worker.go`, `src/server/output.go`, `src/pages/settings.tsx`
- **Root Cause:**
  1. `nativeRangeConcurrency = 4` is used as a **process-global** per-host cap (`nativeHosts`) AND `http.Transport.MaxConnsPerHost = 4`, so 1 video saturates all 4 slots and starves all other concurrent jobs/items sharing the same CDN edge host.
  2. `MaxConcurrentDownloads` is capped at `6` in `server.go`, `worker.go` (`min(6, len(work))`), and `settings.tsx`.
  3. Fixed 8 MiB video chunks add tail latency on medium-sized videos.
- **Implementation Steps:**
  1. Separate per-transfer range workers (`nativeRangeConcurrency = 4`, or up to 6 for large video files) from the shared per-host cap (`maxNativeHostRequests = 24`, with HTTP/2 multiplexing and higher `MaxConnsPerHost = 24`, `MaxIdleConns = 64`, `MaxIdleConnsPerHost = 24`).
  2. Add adaptive video chunk sizing: scale video chunk size between 1 MiB and 8 MiB based on `total` size (similar to audio's `256 KiB..1 MiB`) so small/medium videos split cleanly across all range workers with minimal tail latency.
  3. Raise `MaxConcurrentDownloads` ceiling from `6` to `16` (default remains `3` for compatibility) in `server.go`, `worker.go` (size playlist worker pool dynamically from `s.settings.MaxConcurrentDownloads` instead of hardcoded `6`), and `settings.tsx`.
  4. Add concurrency/throughput tests verifying multiple items make simultaneous progress against the same host and adaptive chunk sizing divides medium videos across workers.

#### `PERF-007`: Release video download slots before muxing/tagging & overlap thumbnails & optimize chapter MP3
- **Files:** `src/server/worker.go`, `src/server/conversion_queue.go`, `src/server/audio_chapters.go`
- **Root Cause:**
  1. Video items keep holding their global download slot (`s.activeItems`) throughout MP4/WebM muxing, metadata tagging, thumbnail download, and publication.
  2. Video thumbnails are fetched sequentially after download + muxing complete.
  3. `transferChapterMP3` downloads the same thumbnail once per chapter synchronously and allocates all chapter MP3 encoders in memory simultaneously.
- **Implementation Steps:**
  1. Release the download slot via `beginConversion` / `endConversion` (with `setProcessing(true)`) before video muxing & container metadata rewriting, and add worker-pool headroom for video playlists too so waiting muxes never starve downloads.
  2. Overlap video thumbnail fetching with video download (reusing the `startAudioThumbnail` pattern).
  3. In `transferChapterMP3`, fetch thumbnail bytes once and reuse across chapters (copying local cached file per chapter output), and open/encode each chapter's MP3 encoder lazily on demand as decoded samples enter that chapter (closing and freeing each encoder as soon as its chapter finishes).
  4. Add tests verifying video slot release during muxing and single thumbnail fetch for multi-chapter MP3s.

#### `PERF-008`: Interleaved MP4 muxing, buffered muxer I/O, and optimized container metadata tagging
- **Files:** `src/server/worker.go`, `src/server/webm_mux.go`, `src/server/container_metadata.go`
- **Root Cause:**
  1. `muxMP4` writes all video packets first and all audio packets afterward (non-interleaved), omits `WithAudioSampleRate`, and uses unbuffered `*os.File` I/O.
  2. `muxWebMForDimensions` uses unbuffered `*os.File` I/O.
  3. `replaceManagedFile` calls `temporary.Sync()` twice (`container_metadata.go:112` and `:125`) and `rewriteISOContainer` copies the full file using small default `io.CopyN` buffers and moves `moov` to the end.
- **Implementation Steps:**
  1. Refactor `muxMP4` to read from video and audio MP4 demuxers concurrently/interleaved by DTS/PTS (just like `muxWebMForDimensions`), pass `WithAudioSampleRate` when known, and wrap input/output with large buffers (64–256 KiB buffered readers/writers or a `bufferedWriteSeeker` for MP4 output).
  2. Wrap WebM muxer input/output with buffered readers/writers (preserving seekability for `mkvcore` SeekHead/Cues).
  3. Remove the duplicate `temporary.Sync()` in `replaceManagedFile`, use a 1 MiB copy buffer (`io.CopyBuffer`) for container box copies, and place `moov` at the front (`ftyp` + `moov` + `mdat` with adjusted `stco`/`co64` offsets) for fast-start MP4 playback when rewriting MP4 metadata.
  4. Add tests verifying MP4 packet interleaving, fast-start `moov` placement, valid playback metadata, and preserved WebM mux correctness.

#### `PERF-009`: Optimize SABR checkpointing, CDP response capture, and `browserPool` locking
- **Files:** `src/server/sabr.go`, `src/server/sabr_checkpoint.go`, `src/server/store_sabr.go`, `src/server/browser_network_capture.go`, `src/server/browser_pool.go`
- **Root Cause:**
  1. `sabrCapture.flushReady()` calls `file.Sync()` + a synchronous SQLite transaction on **every single segment**, causing hundreds/thousands of `fsync`s per video under `sabrCaptureSet.mu`.
  2. `streamNetworkSABR` streams up to 128 MiB via `StreamResourceContent` AND then fetches the full body a second time via `GetResponseBody`.
  3. `browserPool.Acquire` holds `p.mu.Lock()` across Chrome launch (up to 60s) and `closeRootLocked` (up to 10s), stalling all other workers.
- **Implementation Steps:**
  1. Batch SABR checkpoint persistence: write all newly flushed segments in one `saveSABRCheckpoint` transaction and throttle intermediate `file.Sync()` + DB commits to every ~4 MiB or ~3s (always persisting on init segment, completion, and response end/error so resume semantics remain intact).
  2. In `completedNetworkBody`, prefer the already-buffered `streamedBody` when length-verified instead of re-fetching the entire body a second time over CDP via `GetResponseBody`, falling back to `GetResponseBody` only when streamed length wasn't verified.
  3. Release `browserPool.mu` around `closeBrowserRoot` and use single-flight launch coordination so non-launch operations and cancellations are not blocked for 60s.
  4. Add regression tests for batched SABR checkpoint restore integrity and single-read network capture.

#### `PERF-010`: SQLite WAL synchronous tuning, playlist progress accuracy, SSE snapshot optimization, and `bandwidthLimiter` fixes
- **Files:** `src/server/store.go`, `src/server/worker.go`, `src/server/events.go`, `src/server/bandwidth.go`
- **Root Cause:**
  1. SQLite runs with default `synchronous=FULL` even in WAL mode (`synchronous=NORMAL` is crash-safe in WAL and dramatically faster under concurrent writes).
  2. `transferAudio`, `processItem`, and `reuseLibraryAudio` overwrite `j.Progress = 99` / `100` directly even when other playlist items are still active.
  3. `updateProgress` calls `snapshot(j)` (deep-cloning all playlist items and files) under `s.mu` every 200ms per active item.
  4. `bandwidthLimiter` caps burst at 64 KiB regardless of configured rate and `tryGrantLocked` grants 1-byte chunks on early wakes while `waitDurationLocked` waits for full burst chunks.
- **Implementation Steps:**
  1. Add `_pragma=synchronous(NORMAL)` to `sqliteDatabaseDSN` (alongside existing `journal_mode(WAL)`).
  2. Only set `j.Progress = 100` when `j.TotalCount != nil && j.CompletedCount >= *j.TotalCount` (or single-item job), and compute playlist progress cleanly via `refreshProgressLocked` instead of clobbering `99%` / `100%` mid-playlist.
  3. Coalesce job-level `job-progress` SSE emissions per job (`j.lastProgressEventAt`, >= 200ms per job rather than per item) so 16 concurrent playlist items emit at most 5 snapshots/sec instead of 80/sec.
  4. Scale `bandwidthLimiter.burstCapacityLocked()` proportionally to rate (50ms of limit, clamped to `[1 KiB, 1 MiB]`) and prevent micro-grants (`min(requested, max(1024, burst/4))`) unless tokens satisfy a meaningful chunk.
  5. Add unit tests for playlist progress monotonicity, SQLite WAL `synchronous=NORMAL`, and high-rate `bandwidthLimiter` throughput/fairness.

---

### Phase 3: Complete Video Type & Format Coverage

#### `FMT-001`: Vertical video & YouTube Shorts short-edge quality matching
- **Files:** `src/server/worker.go`, `src/server/api_extra.go`
- **Root Cause:** Quality ceiling checks compare `f.Height > maxHeight`, rejecting 1080×1920 Shorts when `quality == "1080"`.
- **Implementation Steps:**
  1. Introduce `formatQualityHeight(f *youtube.Format) int` returning `min(f.Width, f.Height)` when both are positive (or nominal height from `QualityLabel` if available, capped cleanly) and use it for ceiling checks and quality ranking (while keeping true `f.Height`/`f.Width` for muxer dimensions).
  2. Add unit tests for 1080×1920 vertical Shorts under `"1080"`, `"720"`, and `"best"` ceilings.

#### `FMT-002`: Support AV1-in-MP4 (`av01`) streams
- **Files:** `src/server/worker.go`, `src/server/browser_provider.go`, `src/server/webm_mux.go`
- **Root Cause:** YouTube serves AV1 primarily in `video/mp4; codecs="av01..."`, which is rejected by `selectFormatForStrategy`, `muxMP4`, and `playbackPolicy`.
- **Implementation Steps:**
  1. Allow `video/mp4` with `codecFamily == "av1"` in `selectFormatForStrategy` (for both `"best"` and `"av1"` strategies; `"compatibility"` remains strict H.264/AAC MP4).
  2. Support muxing `video/mp4` AV1 + AAC (or Opus) cleanly—either via MP4 sample/track passthrough (preserving `av01`/`av1C` box atoms in an MP4/fMP4-capable muxer) or Matroska `.mkv` fallback (`V_AV1` + `A_AAC`/`A_OPUS`), ensuring full playability.
  3. Update `playbackPolicy` in `browser_provider.go` to support `kind == "video/mp4" && family == "av1"`.
  4. Add unit tests for AV1-in-MP4 selection, muxing, and browser codec policy.

#### `FMT-003`: Cross-container pairing & Matroska (`.mkv`) muxing + flexible adaptive format matching
- **Files:** `src/server/worker.go`, `src/server/webm_mux.go`, `src/server/download.go`, `src/server/output.go`, `src/server/container_metadata.go`
- **Root Cause:** Videos whose best video+audio pair spans containers (e.g., H.264/AV1 MP4 + Opus WebM, or VP9 WebM + AAC MP4) fail with `errCombined`. Adaptive formats missing `InitRange`/`IndexRange` are also skipped.
- **Implementation Steps:**
  1. Relax the `InitRange`/`IndexRange` requirement in `selectFormatForStrategy` when an adaptive stream has valid `Height`/`Width`/`MimeType` and either `URL` or `Cipher` (still preferring streams with ranges when equal).
  2. Add a Matroska (`.mkv`, `video/x-matroska`) muxer using `ebml-go/mkvcore` capable of muxing H.264/VP9/AV1 video from MP4 or WebM with AAC/Opus audio from MP4 or WebM when same-container pairing is unavailable.
  3. Allow `.mkv` in `outputName`, `finalizeLibraryOutput`, and container metadata support.
  4. Add unit tests for cross-container selection and `.mkv` muxing output validation.

#### `FMT-004`: Expanded standalone audio format support (Opus, HE-AAC, multichannel fallback)
- **Files:** `src/server/worker.go`, `src/server/server.go`, `src/server/audio.go`
- **Root Cause:** `selectAudioFormat` rejects everything except stereo 44.1/48 kHz `mp4a.40.2`, failing on Opus-only or HE-AAC-only videos.
- **Implementation Steps:**
  1. Keep AAC-LC (`mp4a.40.2`, 44.1/48 kHz, 1–2ch) as the top preference for MP3 conversion and `.m4a` output, but fall back cleanly to HE-AAC (`mp4a.40.5`) or stereo/multichannel `audio/mp4` AAC when AAC-LC is absent, and support `audio/webm` (`opus`) for original-audio passthrough (`.webm`) when no `audio/mp4` stream exists.
  2. Add unit tests verifying fallback priority across AAC-LC, HE-AAC, and Opus-only videos.

#### `FMT-005`: 8K (`4320p`) quality ceiling & metadata fidelity
- **Files:** `src/server/server.go`, `src/server/api_extra.go`, `src/lib/downloader.ts`, `src/components/downloader/view-model.tsx`, `src/pages/settings.tsx`
- **Root Cause:** Quality ceiling options stop at `2160`.
- **Implementation Steps:**
  1. Add `"4320"` (`Up to 4320p (8K)`) to backend quality validation, `/api/inspect` quality probing, and frontend quality selectors.
  2. Add tests verifying `4320` selection and inspection.

#### `FMT-006`: Native HLS (M3U8) and DASH (MPD) manifest support
- **Files:** `src/server/manifest.go` (new), `src/server/worker.go`, `src/server/native_ranges.go`
- **Root Cause:** `selectFormatForStrategy` immediately fails with `errManifest` whenever only `HLSManifestURL` or `DASHManifestURL` is available.
- **Implementation Steps:**
  1. Implement a pure-Go HLS (master + media M3U8 playlist) and DASH (MPD) parser using the existing guarded HTTP client (`nativeHTTPClient`) with strict SSRF/outbound checks (`checkOutboundURL`).
  2. Download media segments concurrently (bounded by the shared per-host concurrency pool and global `bandwidthLimiter`) into verified track files and feed them into the existing MP4/WebM/MKV muxers.
  3. Bound live/unbounded streams safely (rejecting infinite live streams unless bounded or cleanly supporting VOD/post-live event manifests with deterministic EOF).
  4. Add unit tests using local `httptest` HLS/DASH manifest fixtures verifying end-to-end download + muxing.

---

## Progress Log

- **2026-12-13:** Created review and implementation guide; baseline `go test -count=1 ./...` verified passing (`41.0s`).
- **2026-12-13 (Phase 1):** Completed `PERF-001`–`PERF-004` (`decipher.go`, `client.go`, `player_cache.go`, `playlist.go`, `main.go`, `native.go`, `native_ranges.go`, `worker.go`, `server.go`) + added regression tests (`third_party/youtube/perf_fixes_test.go`, `perf_fixes_test.go`). Verified: `go test -count=1 ./...` passes in both modules.
- **2026-12-13 (Phase 2A):** Completed `PERF-005`–`PERF-006` (`network.go`, `native_ranges.go`, `audio_transport.go`, `worker.go`, `server.go`, `src/pages/settings.tsx`, `browser_retry_test.go`, `perf_fixes_test.go`). Adaptive MP4/WebM now tries parallel native ranges first with lazy Chrome fallback & shared auth cooldown; per-host concurrency scaled to 24 and `MaxConcurrentDownloads` ceiling raised to 16. Verified: `go test -count=1 ./...` passes (`39.7s`).
- **2026-12-13 (Phase 2B):** Completed `PERF-007`–`PERF-010` (`worker.go`, `webm_mux.go`, `container_metadata.go`, `thumbnail.go`, `conversion_queue.go`, `audio_chapters.go`, `sabr.go`, `sabr_checkpoint.go`, `store_sabr.go`, `browser_network_capture.go`, `browser_pool.go`, `store.go`, `bandwidth.go`, `server.go`, `perf_fixes_test.go`). Verified: `go test -count=1 ./...` passes (`33.1s`).
- **2026-12-13 (Phase 3 & Final Validation):** Completed `FMT-001`–`FMT-006` (`mkv_mux.go`, `manifest.go`, `worker.go`, `download.go`, `output.go`, `container_metadata.go`, `browser_provider.go`, `server.go`, `bulk_actions.go`, `api_extra.go`, `native_ranges.go`, `native_test.go`, `server_test.go`, `perf_fixes_test.go`, `src/lib/downloader.ts`, `src/components/downloader/view-model.tsx`). Also fixed a multi-worker `200 OK` range-unsupported race in `native_ranges.go`. Verified:
  - `src/server/third_party/youtube`: `go vet ./...` and `go test -count=1 ./...` pass (`0.19s`).
  - `src/server`: `go vet ./...`, `go build .`, `go build -tags desktop .`, `go test -count=1 ./...` (`35.2s`), and 5× stress repeat on concurrency/MKV/manifest/SABR tests pass. (`go test -race` requires gcc/cgo which is not installed in this environment.)
  - Frontend: `npm run check` (`tsc --noEmit`, `vite` production `build:check`, `eslint .` 0 errors, `node --test scripts/review-findings.test.mjs` 6/6) passes.
