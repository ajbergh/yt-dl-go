# Changelog

This file summarizes notable user-facing changes. Version **v0.1.0** was publicly released on **2026-10-10**.

## [Unreleased]

## [0.4.2] — 2026-12-15

### Changed

- Native video and audio downloads can refresh expired media URLs through YouTube's TV playback session and retry the transfer. Browser-assisted capture remains available when native delivery cannot complete.

### Distribution

- Build and test the macOS desktop app and installer for Apple Silicon. macOS 13.3 or later is required. The app is ad-hoc signed and the PKG installer is unsigned. Neither package is notarized, so Gatekeeper may block installation or first launch. Windows packages are unsigned.

## [0.4.1]

### Fixed

- Build native Apple Silicon desktop packages and verify the architecture of the packaged executable. Discover Microsoft Edge in system and per-user Applications folders on macOS.
- Preserve Vault metadata when the download folder is unavailable, improve search and file availability, and keep portable exports within import limits.
- Keep completed downloads visible in the Queue, scope bulk actions to visible selections, and preserve unsaved Settings edits after reconnecting.
- Improve interrupted download recovery, audio startup and chapter conversion, and speed and ETA reporting after progress resets.

### Security

- Require startup configuration to select a browser executable when API authentication is disabled.

### Distribution

- The macOS desktop app and installer require macOS 13.3 or later. The app is ad-hoc signed and the PKG installer is unsigned. Neither package is notarized, so Gatekeeper may block installation or first launch. Windows packages are unsigned.

## [0.4.0] — 2026-11-09

### Added

- Media-first Vault browsing with grid/list views, per-file details, server-side search/filtering/sorting, and 50-file pagination. Favorites and collections persist in SQLite and travel with metadata exports/imports.
- Right-click commands for Queue downloads, work-order rows, inspected download options, Vault media/collections, and Settings. Menus support keyboard navigation and preserve native text-editing menus and existing confirmations.
- Advisory low-disk-space warnings below 5% available capacity, without pausing or rejecting downloads.
- File-scoped Vault removal and permanent deletion, distinct from deleting every file belonging to a download. Multi-selection supports bulk organization and index removal while preserving unrelated files.

### Changed

- Audio downloads reuse matching tracks within the selected Vault folder and queue MP3 conversion separately from downloading. Finished playlist tracks appear in the Vault immediately and can be previewed or revealed while the remaining items download.
- Faster native downloads: range requests now run as a continuous pipeline instead of waiting on the slowest request in each 32 MiB window, range buffers are reused, and the HTTP client keeps all parallel connections warm. A failed range keeps already-downloaded contiguous progress. Offline benchmark throughput improved about 50%.
- MP4 downloads whose preferred audio is multichannel AAC now probe that track first and, if it is rejected, capture the video and stereo fallback audio together in one browser pass instead of two serial passes (about 40% faster on affected videos).
- Downloads no longer have a per-job byte cap. The retired `MAX_JOB_BYTES` and saved `max_job_bytes` values are ignored; `maxJobBytes` is removed from the settings API, with legacy database columns retained for upgrades.
- MP3 previews are decoded to temporary WAV audio by the service and buffered locally before playback. Closing a preview cancels pending transfers and releases its local buffer; videos and M4A retain streamed playback.
- Use Vault terminology consistently and keep Windows development data under the per-user application-data directory.

### Fixed

- Vault Browse counts now describe the whole library and remain stable across section navigation, filtering, search, and pagination. Favorite totals refresh after saved organization changes.
- MP3 preview playback avoids silent gaps caused by Chromium's MP3 decoder.

### Distribution notes

- Windows packages are not Authenticode-signed. macOS packages use ad-hoc signing for execution and are not Developer ID-signed or notarized. SHA-256 checksums and GitHub build provenance remain the release-integrity baseline.
- Manual macOS/Linux acceptance and credentialed signing verification remain pending. Automated build, installer, persistence, and smoke checks cover all six desktop targets. Automatic self-update remains disabled.

## [0.3.0] — 2026-11-06

### Added

- Native File → Exit and Help → About menus, with version and build details.
- Native desktop confirmation dialogs titled YouTube Vault, with No selected by default; browser builds retain browser confirmations.

### Changed

- The selected download folder is the Library's single media location. Playback and previews read directly from disk; storage-policy settings and automatic duplicate media copies are removed.
- Library cards now offer Reveal, Copy path, Preview, and one Delete files action. Redundant Folder, Save/ZIP, and Remove controls are removed.
- The generic format explanation is no longer displayed on queued or active downloads, including saved jobs from older versions.

### Fixed

- Startup reconciles deleted media without restoring it from obsolete copies; unavailable Library folders preserve their metadata.
- Legacy app-only files migrate into their recorded download folder. Missing captions do not block startup, and a failed migration save rolls back newly created outputs.
- Restarted jobs reuse finalized Library files instead of downloading them again.
- Windows Reveal passes the selection switch and file path separately. Linux tries file selection through FileManager1 and falls back to the containing folder when unavailable.
- Browser audio capture receives a share of the reserved headroom. Browser reservation overruns fall back to verified native ranges without relaxing the job limit or changing the selected quality.

## [0.2.0] — 2026-11-05

### Added
- Wails v2 desktop windows for Windows, macOS, and Linux, with native dialogs, single-instance handling, private per-launch authentication, and shutdown.
- AMD64/ARM64 portable desktop packages and Windows setup EXE, macOS PKG, and Linux DEB installers, with installation/removal and data-preservation CI.
- Shared crimson cloud-download icons across the app, executable/setup, macOS bundle, Linux launcher, and browser assets.
- Protected macOS app and PKG signing/notarization support; credentialed verification remains pending.
- Bulk queue pause, resume, cancel, and delete, with per-job failure reporting.
- Retry all failed playlist items while retaining successful files.
- Edit queued or paused download settings and add new downloads as paused.

### Changed
- Desktop-first README with Windows Wails screenshots, updated core guides, and consolidated planning/investigation documentation.
- Normal desktop copy uses application terminology instead of storage/service implementation details.

### Fixed
- Preserve failed selections after partial deletion, protect active file transfers, and clear obsolete resumable output when changing media settings.
- Coordinate dependency and CodeQL updates, refresh license notices, and keep generated frontend bundles and build caches out of Git.

### Distribution notes
- Windows packages are not Authenticode-signed. macOS packages do not have Developer ID distribution signatures or notarization; desktop apps use ad-hoc signing for execution.
- Automated native build, installer, persistence, and smoke checks cover all six desktop targets. Final manual macOS/Linux acceptance and credentialed signing verification remain pending.
- Verify package SHA-256 checksums and GitHub build provenance before installation. Automatic self-update remains disabled.

## [0.1.0] — 2026-10-10

### Added
- One local-first, CGO-free Go executable that serves an embedded React interface on Windows, macOS, and Linux.
- Single-video and playlist inspection with configurable resolution ceilings, codec preferences (compatibility MP4, VP9, AV1), selectable categories, and batch defaults.
- Pure-Go MP3 output, source AAC/M4A extraction when available, container/ID3 metadata, local thumbnails, optional subtitle sidecars, chapter metadata, and opt-in MP3 chapter splitting.
- Persistent, restart-recoverable download queues with pause/resume, failed-item retry, controlled concurrency, bandwidth limits, and clear fallback notes when a selected format cannot be obtained.
- A durable SQLite-backed Library with search, filters, pagination, local previews, selective file operations, and Library export/import.
- Multiple storage policies for app-managed and published media, user-configurable output naming, native folder selection, and reveal/open actions.
- Advisory update discovery from published GitHub Releases and embedded `--version` build identity.
- Cross-platform CI packages, pinned dependency checks, CodeQL, vulnerability/race checks, release checksums, and GitHub build provenance attestations.

### Changed
- Finished Library items outlive transient jobs; queue capacity and retention no longer silently delete the only user-owned media copy.
- Per-user application data directories replace legacy working-directory storage by default; explicit migration remains available through `--migrate-legacy-data`.
- Desktop-relevant runtime limits are configurable from Settings, with environment-variable override precedence and effective-source visibility.
- Download completion and ticket issuance retain terminal job state while its persistence write remains pending.

### Security
- Local loopback API binding by default, with bearer tokens and exact allowed origins/hosts required for non-loopback deployments.
- Content Security Policy, framing protection, scoped short-lived file tickets, private app data, validated output paths, and controlled media URL handling.
- License notices, LGPL decoder source, and relinking instructions in build and release artifacts.

### Current limitations
- Only download content you own or are permitted to save. YouTube delivery changes can affect format availability; no requested resolution is guaranteed.
- Browser-assisted adaptive capture requires a compatible locally installed Chromium-based browser and does not import normal browser cookies or private account credentials.
- The bundled UI does not send `API_TOKEN`, so token-protected API deployments need a separate authenticated client.
- Initial public Windows and macOS packages are unsigned and not notarized. Check their SHA-256 hashes; independent GitHub attestation API verification was unavailable at publication.
- Automatic self-update remains disabled pending native signing, final-artifact verification, atomic replacement, and rollback support.

The v0.1.0 release contains six OS/architecture archives, a source archive, and checksum files. See the public GitHub Release for download links and disclosures.
