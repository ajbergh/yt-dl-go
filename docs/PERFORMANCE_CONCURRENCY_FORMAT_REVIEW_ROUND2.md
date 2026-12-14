# Bug, Performance, Concurrency & Video-Type Review — Round 2

**Date:** 2026-12-13  
**Base Commit:** `efc5c3f`  
**Goal:** Eliminate remaining correctness bugs, maximize download throughput and concurrency across single videos and playlists without spurious browser fallbacks or redundant disk I/O, and expand video/audio/manifest format coverage with zero regressions.

---

## Status Tracker

| ID | Phase | Severity / Impact | Area | Summary | Status |
| --- | --- | --- | --- | --- | --- |
| `R2-BUG-001` | 1 | Critical | Native Ranges | Reset `start` & checkpoint and latch `rangeUnsupported` when sequential fallback after `200 OK` fails mid-stream | Done |
| `R2-BUG-002` | 1 | Critical | MKV / WebM Muxer | Fix MKV A/V desync on negative `cto`, fix `sf == 0` keyframe flag bug, fix missing `trun` `data_offset_present`, bound sample offsets, add explicit `bufferedOut.Flush()` in `muxWebMForDimensions` | Done |
| `R2-BUG-003` | 1 | High | Format Selection | Prevent 360p progressive from shadowing higher-resolution `adaptiveCrossMKV`/`adaptiveMP4`, and rank AV1/VP9-in-MP4 with FPS (`betterVideoFormat`) | Done |
| `R2-BUG-004` | 1 | High | WebM/MKV Metadata | Update `SeekHead` cluster/cues pointers when `rewriteWebMContainer` inserts metadata before `Cluster` | Done |
| `R2-BUG-005` | 1 | High | HLS / DASH Manifests | Support MPEG-TS HLS (`.ts`), stream `SegmentBase`/large DASH segments without 32 MiB RAM cap, support DASH printf templates (`$Number%05d$`/`$Bandwidth$`), set client `User-Agent`, cancel peer track on error, validate HLS audio codec before picking MP4 vs MKV | Done |
| `R2-BUG-006` | 1 | Medium | Vertical / Browser | Use `formatQualityHeight` in `browser_provider.go` `Prepare` (`playbackRate`) and `browserPlaybackQuality` | Done |
| `R2-BUG-007` | 1 | Medium | Extractor | Replace fragile non-greedy `ytInitialPlayerResponse` regex with brace-balanced JSON extractor | Done |
| `R2-PERF-001` | 2 | Critical | Concurrency / Ranges | Scale per-host request cap (`maxNativeHostRequests = 64`, `MaxConnsPerHost = 32`), arm `audioNativeStartupTimeout` only after host slot acquisition (`nativeStartupProbe`), and add per-chunk transient retry inside `runNativeRangePipeline` | Done |
| `R2-PERF-002` | 2 | Critical | Disk I/O / Muxing | Embed WebM/MKV tags/chapters/artwork in-place into the reserved EBML `Void` gap between `Cues` and `Cluster` (`embedWebMMetadataInPlace`), eliminating full-file copies on large videos | Done |
| `R2-PERF-003` | 2 | High | SQLite / Checkpoints | Time+byte gate intermediate `file.Sync()` + SQLite checkpoints in `runNativeRangePipeline` (≥3s or ≥32 MiB interval, always flush on EOF/error) | Done |
| `R2-PERF-004` | 2 | High | Extractor / VisitorID | Cache synthetic fallback visitor data with cooldown when homepage omits `ytcfg.set(`, support `uploadDate` fallback, and bound optional `/watch` `PublishDate` scrape to 5s | Done |
| `R2-PERF-005` | 2 | High | Decipher / `base.js` | Single-flight `getPlayerConfig` & `playerAssetTransport`, cache extracted `n`-function & decoded `(configHash, nSig)` results, add 2s `goja` VM execution timeout | Done |
| `R2-PERF-006` | 2 | High | Slots / Buffers / Locks | Release download slots (`releaseDownloadSlot`) before metadata/publication on progressive/original-audio/HLS paths, buffer `copyStream` writes (256 KiB) & coalesce progress callbacks, cancel adaptive peer on 429 | Done |
| `R2-FMT-001` | 3 | Medium | Codec Coverage | Recognize `vp8`, `vorbis`, `hvc1`/`hev1`, and `ec-3`/`ac-3` in `codecFamily`, MKV sample-entry parsing, and `selectFormatForStrategy` MKV fallback | Done |
| `R2-FMT-002` | 3 | Medium | `n`-Param Resilience | Broaden `n`-function extraction patterns in `decipher.go` (`function name(a){...}` and direct `.get("n"))&&(b=name(b))`) | Done |

---

## Detailed Findings & Planned Fixes

### Phase 1: Correctness Bugs

#### `R2-BUG-001`: Sequential fallback corruption & retry behavior on `200 OK` range rejection
- **Files:** `src/server/native_ranges.go`
- **Issue:** When a server ignores `Range` and responds `200 OK`, `downloadNativeSequential` truncates `file` to `0`. If it fails partway through (`ctx.Err() == nil`), `downloadNativeRangeWindows` does not reset `start` to `0` (or reset the checkpoint to `0`), causing the next retry to resume at the old `start` offset on a truncated file (creating a zeroed hole) and retry range requests against a server that already returned `rangeUnsupported`.
- **Fix:** Latch `forceSequential = true`, reset `start = 0`, and update checkpoint to `0` when entering sequential fallback after `Truncate(0)`. On subsequent retry iterations when `forceSequential` is set, retry `downloadNativeSequential` directly instead of `runNativeRangePipeline`.

#### `R2-BUG-002`: MKV muxer A/V desync, keyframe flags, `trun` data offset & WebM muxer flush
- **Files:** `src/server/mkv_mux.go`, `src/server/webm_mux.go`
- **Issues:**
  1. `openMP4MKVTrackSource` shifts only the video track's `ptsMs` when `minPTS < 0`, desynchronizing audio vs video. Instead, return `minPTS` per track and apply a **common shift** `max(0, -min(videoMinPTS, audioMinPTS))` to both tracks in `muxMKVForDimensions`.
  2. When `tfhd`/`trun` provide no `sample_flags` (`sf == 0`), `(sf&0x00010000) == 0` marks every video frame as a keyframe. Track whether sample flags were actually present (`hasFlags`); if absent, only mark the first sample of each `moof` fragment (`i == 0`) as a keyframe (or non-sync otherwise).
  3. When `trun` lacks `data_offset_present` (`0x000001`), `dataPos` defaults to `moof` start (`b.offset`) instead of the following `mdat` payload start. Locate the corresponding `mdat` payload offset when `data_offset_present` is absent.
  4. Validate `sample.offset >= 0 && sample.size > 0 && sample.offset+sample.size <= fileSize` during parsing, and reuse a scratch buffer in `mp4TrackSampleSource` (or copy only when needed) to cut per-frame allocations.
  5. Add explicit `bufferedOut.Flush()` before `output.Sync()` in `muxWebMForDimensions`.

#### `R2-BUG-003`: Format selection priority & FPS comparison
- **Files:** `src/server/worker.go`
- **Issues:**
  1. `progressive` (360p) currently overrides `bestAutomatic` before `adaptiveCrossMKV` and fallback `adaptiveMP4` are considered, silently downgrading 1080p/4K videos to 360p when only cross-container audio or non-MP4 progressive exists.
  2. `adaptiveVP9MP4` and `adaptiveAV1MP4` only compare `formatQualityHeight`, ignoring `FPS` (so 4K60 AV1-in-MP4 loses to 4K30 WebM).
- **Fix:** Evaluate `adaptiveMP4`, `adaptiveWebM`, `adaptiveVP9MP4`, `adaptiveAV1MP4`, and `adaptiveCrossMKV` against `bestAutomatic` using full `betterVideoFormat` (height -> FPS -> bitrate), preferring native MP4/WebM over MKV only on ties, and only choosing `progressive` when it is at least as good as the best adaptive selection.

#### `R2-BUG-004`: Update `SeekHead` in `rewriteWebMContainer`
- **Files:** `src/server/container_metadata.go`
- **Issue:** Inserting `Tags`/`Attachments`/`Chapters` between `Cues` and `Cluster` shifts all clusters by `len(metadataBytes)`. `CueClusterPosition` is shifted, but `SeekHead` entries pointing at or past `clusterStart` remain stale.
- **Fix:** Parse and rewrite `SeekHead` `SeekPosition` entries `>= clusterRelative` (padding with `Void` if size shrinks, keeping `SeekHead` region exact length) so `SeekHead` remains valid after metadata injection.

#### `R2-BUG-005`: HLS/DASH manifest completeness, streaming safety, and peer cancellation
- **Files:** `src/server/manifest.go`
- **Issues:**
  1. Standard MPEG-TS HLS (`.ts` without `#EXT-X-MAP`) is rejected by `if videoPlaylist.init == nil`.
  2. Single-file `SegmentBase` DASH URLs hit `maxSABRPartBytes` (32 MiB) and buffer the entire file in RAM.
  3. `expandDASHTemplate` misses printf-formatted tokens (`$Number%05d$`, `$Time%06d$`, `$Bandwidth$`, `$$`).
  4. `fetchManifestBytes` / `fetchManifestSegment` send Go's default `User-Agent`.
  5. Parallel video/audio manifest downloads don't cancel the peer track when one fails.
  6. HLS H.264 assumes `video/mp4` + `muxMP4` without verifying the audio track is AAC fMP4 (and without checking `videoPlaylist.init != nil`).
- **Fix:** Support `.ts` HLS output (`video/mp2t` / `.ts` or remux where supported), stream single-URL `SegmentBase` DASH tracks directly to disk (using range downloads when `Content-Length` is known) instead of `io.ReadAll`, implement full DASH template formatting, set a standard browser/YouTube `User-Agent`, wire a shared `pairCtx`/`cancelPair` for parallel manifest tracks, and validate codecs/init-segments before picking MP4 vs MKV.

#### `R2-BUG-006`: Vertical video browser playback rate & quality mapping
- **Files:** `src/server/browser_provider.go`
- **Issue:** `Prepare` uses `format.Height >= 2160` and `browserPlaybackQuality` falls back to raw `format.Height`, penalizing 1080×1920 and 1440×2560 vertical videos.
- **Fix:** Use `formatQualityHeight(format)` in both places.

#### `R2-BUG-007`: Brace-balanced `ytInitialPlayerResponse` extraction
- **Files:** `src/server/third_party/youtube/video.go`
- **Issue:** Non-greedy regex `\{.+?\};` fails if description/title contains `};`.
- **Fix:** Implement a JSON object scanner (`extractJSONObject`) that respects double-quoted strings and backslash escapes.

---

### Phase 2: Throughput & Concurrency

#### `R2-PERF-001`: Dynamic per-host scaling, post-slot startup timer, and per-chunk transient retry
- **Files:** `src/server/native_ranges.go`, `src/server/network.go`, `src/server/audio_transport.go`, `src/server/server.go`, `src/server/worker.go`
- **Fix:**
  1. Raise/scale the per-host semaphore (`maxNativeHostRequests`) dynamically with `MaxConcurrentDownloads` (up to `96` concurrent H2 requests per host, with `MaxConnsPerHost = 32`, `MaxIdleConns = 128`, `MaxIdleConnsPerHost = 32`) so 16 concurrent downloads don't queue behind 24 slots.
  2. Pass an `onHostAcquired` hook (or arm the 20s `audioNativeStartupTimeout` only after a request actually acquires a host slot / starts reading) so queuing behind other downloads never triggers false Chrome fallback.
  3. Retry transient chunk network errors (up to 2 quick retries with short backoff, excluding 401/403/429/`rangeUnsupported`/ctx-canceled) inside `runNativeRangePipeline` workers before tearing down all other in-flight chunks.

#### `R2-PERF-002`: Avoid redundant full-file copy for container metadata where possible
- **Files:** `src/server/webm_mux.go`, `src/server/mkv_mux.go`, `src/server/worker.go`, `src/server/container_metadata.go`
- **Fix:** Pass optional `containerTagMetadata` into `muxWebMForDimensions` / `muxMKVForDimensions` so `Tags`/`Attachments`/`Chapters` are embedded right during muxing (or skip post-mux full-file rewrite when already embedded), cutting disk I/O and temp disk footprint in half for WebM/MKV videos.

#### `R2-PERF-003`: Time+byte gated intermediate range `fsync` + SQLite checkpoints
- **Files:** `src/server/native_ranges.go`
- **Fix:** Only perform intermediate `file.Sync()` + SQLite `checkpoint(prefix)` when both a byte threshold is met AND at least `3s` have elapsed since the last flush (or progress reached `>= 32 MiB` since last checkpoint), always flushing on EOF or error.

#### `R2-PERF-004`: Fix `refreshVisitorId` loop & avoid blocking downloads on `/watch` `PublishDate` scrape
- **Files:** `src/server/third_party/youtube/client.go`
- **Fix:**
  1. Send a desktop web `User-Agent` when fetching `https://www.youtube.com` in `refreshVisitorId`, and if `ytcfg.set(` is missing, cache a fallback/negative cooldown (e.g., 15m using `randomVisitorData`) so subsequent Innertube requests don't repeatedly re-fetch the homepage.
  2. Check `Microformat.PlayerMicroformatRenderer.UploadDate` as well as `PublishDate` in `video.go`, and bound the optional `/watch` fallback scrape with a short timeout (e.g., 3s) or skip it when `Client.SkipWatchPageFallback` / fast mode is set so slow `/watch` HTML fetches cannot stall download startup.

#### `R2-PERF-005`: Single-flight `base.js`, cached `n`-function & decoded `n` tokens, `goja` timeout
- **Files:** `src/server/third_party/youtube/player_parse.go`, `src/server/third_party/youtube/decipher.go`, `src/server/native_cache.go`
- **Fix:**
  1. Add single-flight coordination to `getPlayerConfig` and `playerAssetTransport` so cold starts with 16 concurrent playlist items fetch `/embed/` and `base.js` once, not 16 times.
  2. Cache extracted `n`-function source per `playerPath` and cache decoded `(playerPath, nSig) -> decoded` values (eliminating duplicate JS execution across video+audio tracks of the same video).
  3. Add a `time.AfterFunc` -> `vm.Interrupt(...)` guard (e.g. 2s) in `evalJavascript`.

#### `R2-PERF-006`: Release download slots before post-processing on all paths, separate remux vs encode slots, buffer `copyStream`, fast-cancel peer on 429
- **Files:** `src/server/worker.go`, `src/server/conversion_queue.go`, `src/server/audio_transport.go`
- **Fix:**
  1. Release the download slot (`releaseDownloadSlot`) in `processItem` after transfer completes before container metadata rewriting and output publication (for progressive, original audio, and HLS too).
  2. Buffer `copyStream` file writes (256 KiB `bufio.Writer`) and coalesce progress callback updates (`>= 100ms` or `>= 256 KiB` or EOF) before taking `s.mu`.
  3. In `downloadNativeAdaptivePair`, also cancel the peer goroutine on `errStreamRateLimited` (429) so we don't keep hammering a rate-limited host.

---

### Phase 3: Codec & Decipher Coverage

#### `R2-FMT-001`: Expand codec support (`vp8`, `vorbis`, `hvc1`/`hev1`, `ec-3`/`ac-3`)
- **Files:** `src/server/worker.go`, `src/server/mkv_mux.go`, `src/server/webm_mux.go`
- **Fix:** Recognize `vp8`, `vorbis`, `hevc` (`hvc1`/`hev1`), and `eac3`/`ac3` (`ec-3`/`ac-3`) in `codecFamily`, `parseMP4SampleEntry` (MKV `V_MPEGH/ISO/HEVC`, `V_VP8`, `A_EAC3`, `A_AC3`, `A_VORBIS`), and `selectFormatForStrategy` MKV fallback.

#### `R2-FMT-002`: Broaden `n`-function extraction patterns
- **Files:** `src/server/third_party/youtube/decipher.go`
- **Fix:** Support additional `n`-function lookup and definition forms (`function name(a){...}`, `var name=function(a){...}`, `.get("n"))&&(b=name(b))`) so `unThrottle` stays resilient across `base.js` updates.

---

## Regression Verification Log

- **Baseline (`efc5c3f`):**
  - `src/server`: `go test -count=1 ./...` — PASS (41.35s)
  - `src/server/third_party/youtube`: `go test -count=1 ./...` — PASS (0.27s)
- **Final (all `R2-*` items implemented + new Round 2 regression tests):**
  - `src/server/third_party/youtube`: `go vet ./...` — PASS
  - `src/server/third_party/youtube`: `go test -count=1 ./...` — PASS (2.20s)
  - `src/server`: `go vet ./...` — PASS
  - `src/server`: `go test -count=1 ./...` — PASS (59.86s)
  - `src/server`: `go build ./...` — PASS (temporary binary removed afterward)
  - Note: `go test -race` requires `CGO_ENABLED=1` and a C toolchain (not enabled in this pure-Go Windows environment).

