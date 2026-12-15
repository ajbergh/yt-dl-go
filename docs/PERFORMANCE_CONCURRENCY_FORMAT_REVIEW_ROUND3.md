# Bug, Performance, Concurrency & Video-Type Review — Round 3

**Date:** 2026-12-13  
**Base Commit:** `6318051`  
**Goal:** Eliminate remaining correctness bugs, maximize multi-connection throughput and high-concurrency scaling across single videos, playlists, and manifests, and close remaining video/audio/HDR/fMP4 format gaps with zero regressions.

---

## Status Tracker

| ID | Phase | Severity / Impact | Area | Summary | Status |
| --- | --- | --- | --- | --- | --- |
| `R3-BUG-001` | 1 | Critical | Native Ranges | Resolve refreshed formats via `resolveRangeFormat` in `refreshMatchingFormat` so refreshed URLs are unthrottled and cipher-only formats are supported | Done |
| `R3-BUG-002` | 1 | Critical | MKV Muxer | Track MP4 sample `dtsMs` + `ptsMs`, interleave MKV frames by monotonic `(dts, pts)`, and ensure true duration/timestamp monotonicity for B-frame streams | Done |
| `R3-BUG-003` | 1 | High | Playlist Extractor | Avoid panicking on empty/non-numeric playlist entry `lengthSeconds` and guard `parsePlaylistInfo` continuation loop against repeated tokens | Done |
| `R3-BUG-004` | 1 | High | Downloads / HLS | Allow `.ts` in `download.go` `outputName` allowlist to match `manifest.go` and `output.go` | Done |
| `R3-BUG-005` | 1 | High | WebM/MKV Metadata | Update finite EBML `Segment` size header when `rewriteWebMContainer` inserts metadata bytes | Done |
| `R3-BUG-006` | 1 | High | Extractor / VisitorID | Broaden `ytcfg.set(` matching in `refreshVisitorId` (removing fragile leading-newline requirement while preserving the active profile `User-Agent` contract) | Done |
| `R3-BUG-007` | 1 | Medium | Extractor / Auth | Propagate effective client profile (`EffectiveClientName`) when `videoFromID` switches to `EmbeddedClient` on `ErrLoginRequired` | Done |
| `R3-BUG-008` | 1 | Medium | Ranges / URLs / Naming | Invoke `observer.acquired()` in `downloadNativeSequential`, trim trailing `/` in `canonicalURL`, fix vertical `{resolution}` & extend `namingCodec` (`hevc`, `vp8`, `eac3`, `ac3`, `vorbis`) | Done |
| `R3-PERF-001` | 2 | Critical | Transport / Throughput | Use a dedicated multi-TCP HTTP/1.1 range transport (`nativeRangeHTTPClient`, `MaxConnsPerHost: 64`) for `rangeHTTPClient` so range streams aren't serialized onto a single HTTP/2 TCP cwnd | Done |
| `R3-PERF-002` | 2 | Critical | Dialer / Latency | Add Happy Eyeballs staggered parallel IPv6/IPv4 dialing and short-TTL validated public IP DNS cache in `guardedDialer` | Done |
| `R3-PERF-003` | 2 | High | Bandwidth Limiter | Add lock-free `atomic.Int64` fast-path in `bandwidthLimiter` when unlimited (`limit == 0`) | Done |
| `R3-PERF-004` | 2 | High | Disk I/O / Muxing | Dynamically size WebM/MKV `WithCues` Void reservation to fit artwork + cues in-place, and skip conversion-slot queuing for fast in-place metadata writes | Done |
| `R3-PERF-005` | 2 | High | Progress / UX | Decouple live coalesced progress reporting from 3s/32 MiB `file.Sync()` + SQLite checkpoints in `runNativeRangePipeline` | Done |
| `R3-PERF-006` | 2 | High | Browser / Decipher / GC | Cap concurrent headless Chrome tabs in `browserPool` (default 6, overridable via `BROWSER_TABS`), cache `base.js` SHA-256 + compiled `*goja.Program` in `decipher.go`, and slab-allocate MP4 frames in `mkv_mux.go` | Done |
| `R3-PERF-007` | 2 | Medium | Concurrency / Manifests | Dynamically scale playlist worker pool up to `maxConcurrentDownloadsLimit` mid-playlist, parallelize single-URL DASH `SegmentBase` range downloads, and raise segmented manifest concurrency to 6 within the bounded lookahead window + 64 MiB pending-byte cap | Done |
| `R3-FMT-001` | 3 | High | fMP4 Metadata | Support embedding `udta`/`chpl` container metadata into fragmented MP4 files (`sidx`/`moof` without absolute `base_data_offset`) such as YouTube original `.m4a` and fMP4 HLS | Done |
| `R3-FMT-002` | 3 | High | Browser Codecs | Isolate `video/mp4` vs `video/webm` in `playbackPolicy`, set `av1Preference: "8192"` for MP4 AV1, and add `hevc`, `vorbis`, `eac3`, `ac3` policies | Done |
| `R3-FMT-003` | 3 | Medium | Manifests & HDR | Respect `VideoStrategy` and FPS in DASH/HLS selection, verify `audioPlaylist.init`, support audio-only manifest fallback, and preserve MP4 `colr` (HDR/BT.2020/PQ/HLG) into MKV `Colour` | Done |

---

## Detailed Findings & Planned Fixes

### Phase 1: Correctness Bugs

#### `R3-BUG-001`: Refreshed native URLs skip `n`-param unthrottling and drop cipher-only formats
- **Files:** `src/server/worker.go`
- **Issue:** `refreshMatchingFormat` returns `&video.Formats[i]` directly without calling `resolveRangeFormat`, leaving `n=` throttled and skipping cipher-only formats (`URL == ""`, `Cipher != ""`).
- **Fix:** Match candidates with `URL != "" || Cipher != ""`, resolve through `resolveRangeFormat`, and require a non-empty resolved URL.

#### `R3-BUG-002`: MKV muxer B-frame DTS/PTS ordering
- **Files:** `src/server/mkv_mux.go`, `src/server/webm_mux.go`
- **Issue:** MP4 tracks with B-frames have non-monotonic PTS in decode order, while `muxMKVForDimensions` interleaved by PTS and `mkvcore` assumes monotonic ordering.
- **Fix:** Store `dtsMs` alongside `ptsMs` on MP4 samples, interleave video/audio by monotonic `(dts, pts)`, and ensure clean timestamp handling across GOP boundaries.

#### `R3-BUG-003`: Playlist enumeration panic on missing duration & continuation loop guard
- **Files:** `src/server/third_party/youtube/playlist.go`
- **Issue:** `PlaylistEntry()` panics if `lengthSeconds` is empty/non-numeric (premieres, live/upcoming entries, unavailable placeholders), aborting the entire playlist. `parsePlaylistInfo` also lacks a continuation cycle guard.
- **Fix:** Default invalid/empty durations to `0` and break if a continuation token repeats.

#### `R3-BUG-004`: Allow `.ts` in `download.go` `outputName`
- **Files:** `src/server/download.go`
- **Issue:** `outputName` regex omits `ts`, rejecting MPEG-TS HLS files produced by `manifest.go`.
- **Fix:** Add `ts` to `outputName`.

#### `R3-BUG-005`: Update finite EBML `Segment` size in `rewriteWebMContainer`
- **Files:** `src/server/container_metadata.go`
- **Issue:** Inserting metadata into a finite-size WebM/MKV `Segment` without updating the `Segment` size header truncates the trailing bytes from the Segment.
- **Fix:** Re-encode the finite `Segment` size header with `segmentSize + len(metadataBytes)` (retaining exact segment-relative offsets).

#### `R3-BUG-006`: Broaden `ytcfg.set(` matching in `refreshVisitorId`
- **Files:** `src/server/third_party/youtube/client.go`
- **Issue:** `refreshVisitorId` required a strict leading newline (`\nytcfg.set(`), missing inline `ytcfg.set(` payloads while existing extractor profile tests require keeping the active client profile's `User-Agent`.
- **Fix:** Match `ytcfg.set(` as a fallback when `\nytcfg.set(` is absent while preserving the profile's `User-Agent` contract and 15-minute synthetic visitor cooldown.

#### `R3-BUG-007`: Propagate effective profile on age-restricted `EmbeddedClient` fallback
- **Files:** `src/server/third_party/youtube/video.go`, `src/server/third_party/youtube/client.go`, `src/server/native.go`
- **Issue:** `videoFromID` switches `c.client = &EmbeddedClient` internally on `ErrLoginRequired`, leaving `youtubeExtractor` sending Android UA against embedded-player URLs.
- **Fix:** Record `EffectiveClientName` on `youtube.Video` and update `youtubeExtractor` to the matching profile when set.

#### `R3-BUG-008`: Sequential `acquired` hook, URL trailing slash, vertical `{resolution}`, and `namingCodec`
- **Files:** `src/server/native_ranges.go`, `src/server/server.go`, `src/server/output.go`, `src/server/worker.go`
- **Fix:** Invoke `observer.acquired()` in `downloadNativeSequential`, trim trailing `/` in `canonicalURL`, use nominal height for `{resolution}` on vertical videos (preserving stored `file.Height` where expected), and map `hvc1`/`hev1`/`vp08`/`ec-3`/`ac-3`/`vorbis` in `namingCodec`.

---

### Phase 2: Throughput & Concurrency

#### `R3-PERF-001`: Multi-TCP range HTTP transport
- **Files:** `src/server/network.go`, `src/server/native.go`, `src/server/main.go`, `src/server/server.go`
- **Fix:** Provide `nativeRangeHTTPClient` / `pooledNativeRangeHTTPClient` using HTTP/1.1 (`ForceAttemptHTTP2: false`, `TLSNextProto: empty map`) with `MaxConnsPerHost: 64`, `MaxIdleConnsPerHost: 64`, `MaxIdleConns: 256`, `ReadBufferSize: 256 KiB` so parallel range requests use independent TCP connections and congestion windows while API calls remain on HTTP/2.

#### `R3-PERF-002`: Happy Eyeballs dialer & short-TTL validated DNS cache
- **Files:** `src/server/network.go`
- **Fix:** Interleave IPv6/IPv4 addresses and dial with 250ms staggered parallelism (RFC 8305), backed by a short-TTL (30s) validated public IP cache for the default resolver.

#### `R3-PERF-003`: Lock-free unlimited `bandwidthLimiter` fast-path
- **Files:** `src/server/bandwidth.go`
- **Fix:** Mirror `limit` in an `atomic.Int64` and bypass `l.mu` completely when `limit <= 0`.

#### `R3-PERF-004`: Dynamic WebM/MKV Void reservation & zero-queue in-place metadata
- **Files:** `src/server/webm_mux.go`, `src/server/mkv_mux.go`, `src/server/worker.go`, `src/server/container_metadata.go`
- **Fix:** Wait for concurrent thumbnail fetch before muxing WebM/MKV, dynamically size `WithCues(...)` to hold cues + metadata/artwork, and perform fast in-place WebM/MKV metadata embedding without acquiring a conversion slot.

#### `R3-PERF-005`: Decouple live progress updates from durable checkpoints
- **Files:** `src/server/native_ranges.go`, `src/server/worker.go`
- **Fix:** Emit coalesced live downloaded-byte progress (~200ms) separately from 3s/32 MiB `file.Sync()` + SQLite checkpoints so progress, speed, and ETA stay smooth on large downloads.

#### `R3-PERF-006`: Chrome tab cap, compiled `goja.Program` + cached `base.js` digest, MKV frame slab allocator
- **Files:** `src/server/browser_pool.go`, `src/server/third_party/youtube/decipher.go`, `src/server/third_party/youtube/player_cache.go`, `src/server/mkv_mux.go`
- **Fix:** Bound concurrent Chrome tabs (default 4, overridable via `BROWSER_TABS`), cache `base.js` SHA-256 digest and compiled `*goja.Program`, and allocate MP4 frames from 4 MiB slabs in `mp4TrackSampleSource`.

#### `R3-PERF-007`: Dynamic playlist worker ceiling & parallel DASH `SegmentBase` / manifest downloads
- **Files:** `src/server/worker.go`, `src/server/manifest.go`
- **Fix:** Size playlist worker pool to `min(maxConcurrentDownloadsLimit + 2*conversionLimit(), len(work))` (gated dynamically by `acquireItemSlot`), add multi-connection range pipelining to `downloadManifestStreamFile` when the server supports `206 Partial Content`, and scale `downloadManifestSegments` to 6 workers with 64 MiB pending-byte backpressure.

---

### Phase 3: Format Coverage

#### `R3-FMT-001`: Fragmented MP4 (`sidx`/`moof`/`mfra`) metadata embedding
- **Files:** `src/server/container_metadata.go`
- **Fix:** Support embedding `udta`/`chpl` into `moov` on fragmented MP4 files (updating `moov`, shifting `tfra` / `base_data_offset` when present, and streaming the remaining boxes cleanly) so YouTube original `.m4a` and fMP4 HLS files preserve tags, artwork, and chapters.

#### `R3-FMT-002`: Browser `playbackPolicy` container isolation & codec expansion
- **Files:** `src/server/browser_provider.go`
- **Fix:** Exclude `video/webm` for MP4 AV1/VP9 (and `video/mp4` for WebM VP9/AV1), set `av1Preference: "8192"` for AV1, and add policies for `vp8`, `hevc`, `vorbis`, `eac3`, and `ac3`.

#### `R3-FMT-003`: Manifest strategy/FPS/audio-only fallback & HDR `Colour` tags in MKV
- **Files:** `src/server/manifest.go`, `src/server/worker.go`, `src/server/mkv_mux.go`
- **Fix:** Parse FPS and apply `VideoStrategy` in DASH/HLS selection, validate `audioPlaylist.init`, support audio-only manifest fallback (`.m4a`/`.webm` and `.mp3` conversion), and parse MP4 `colr` (`nclx`) into Matroska `Video.Colour`.

---

## Regression Verification Log

- **Baseline (`6318051`):**
  - `src/server/third_party/youtube`: `go test -count=1 ./...` — PASS (2.24s)
  - `src/server`: `go test -count=1 ./...` — PASS (61.33s)
- **Final (all `R3-*` items implemented + Round 3 regression tests):**
  - `src/server/third_party/youtube`: `go vet ./...` — PASS
  - `src/server/third_party/youtube`: `go test -count=1 -timeout 60s ./...` — PASS (2.20s)
  - `src/server`: `go vet ./...` — PASS
  - `src/server`: `go test -count=1 -timeout 180s ./...` — PASS (58.82s)
  - `src/server`: `go build -o NUL .` — PASS
