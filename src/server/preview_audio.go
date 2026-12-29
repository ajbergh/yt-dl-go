package main

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/textproto"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	mp3pcm "github.com/tphakala/go-mp3/pcm"
)

const (
	mp3PreviewCacheMaxEntries      = 4
	mp3PreviewCacheMaxBytes        = int64(1 << 30)
	mp3PreviewCacheStaleAge        = 10 * time.Minute
	mp3PreviewMaxConcurrentDecodes = 2
	mp3PreviewMaxSpoolBytes        = int64(512 << 20)
	mp3PreviewCacheCleanupInterval = time.Minute
)

var mp3PreviewDecodeSlots = make(chan struct{}, mp3PreviewMaxConcurrentDecodes)

func acquireMP3PreviewDecodeSlot(ctx context.Context) error {
	select {
	case mp3PreviewDecodeSlots <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func releaseMP3PreviewDecodeSlot() {
	<-mp3PreviewDecodeSlots
}

type previewContextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r previewContextReader) Read(data []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(data)
}

// Decode with the Go decoder, rather than Chromium's MP3 decoder: some
// reservoir-backed joint-stereo transitions otherwise become silent gaps.
// Spool PCM to a private temporary WAV so memory remains bounded and its
// declared length and HTTP byte ranges describe the complete decoded stream.
func prepareMP3Preview(ctx context.Context, root string, source io.Reader) (result *os.File, err error) {
	decoder, err := mp3pcm.NewDecoder(previewContextReader{ctx, source})
	if err != nil {
		return nil, err
	}
	info := decoder.Info()
	if info.SampleRate <= 0 || info.SampleRate > 192000 || info.Channels < 1 || info.Channels > 2 {
		return nil, errors.New("unsupported audio preview format")
	}
	output, err := os.CreateTemp(root, ".audio-preview-*.wav")
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = output.Close()
			_ = os.Remove(output.Name())
		}
	}()
	if _, err = output.Write(make([]byte, 44)); err != nil {
		return nil, err
	}
	// RIFF/WAV has 32-bit size fields; this is a container bound, not a job quota.
	// A bounded per-preview spool also caps aggregate decode disk usage.
	const maxPCMBytes = mp3PreviewMaxSpoolBytes
	count, err := io.Copy(output, previewContextReader{ctx, io.LimitReader(decoder, maxPCMBytes+1)})
	if err != nil {
		return nil, err
	}
	if count == 0 || count > maxPCMBytes || count%int64(info.Channels*2) != 0 {
		return nil, errors.New("audio preview is empty, incomplete, or too long for WAV")
	}
	header := make([]byte, 44)
	copy(header[0:4], "RIFF")
	binary.LittleEndian.PutUint32(header[4:8], uint32(count+36))
	copy(header[8:16], "WAVEfmt ")
	binary.LittleEndian.PutUint32(header[16:20], 16)
	binary.LittleEndian.PutUint16(header[20:22], 1) // interleaved signed 16-bit PCM
	binary.LittleEndian.PutUint16(header[22:24], uint16(info.Channels))
	binary.LittleEndian.PutUint32(header[24:28], uint32(info.SampleRate))
	binary.LittleEndian.PutUint32(header[28:32], uint32(info.SampleRate*info.Channels*2))
	binary.LittleEndian.PutUint16(header[32:34], uint16(info.Channels*2))
	binary.LittleEndian.PutUint16(header[34:36], 16)
	copy(header[36:40], "data")
	binary.LittleEndian.PutUint32(header[40:44], uint32(count))
	if _, err = output.WriteAt(header, 0); err != nil {
		return nil, err
	}
	if _, err = output.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	return output, nil
}

type mp3PreviewEntry struct {
	root      string
	key       string
	path      string
	size      int64
	lastUsed  time.Time
	refs      int
	cacheable bool
	counted   bool
	removed   bool
}

type mp3PreviewFlight struct {
	key       string
	done      chan struct{}
	completed bool
	waiters   int
	cancel    context.CancelFunc
	entry     *mp3PreviewEntry
	err       error
}

type mp3PreviewCacheState struct {
	mu          sync.Mutex
	entries     map[string]*mp3PreviewEntry
	flights     map[string]*mp3PreviewFlight
	totalBytes  int64
	lastCleanup map[string]time.Time
}

func (c *mp3PreviewCacheState) ensureInitializedLocked() {
	if c.entries == nil {
		c.entries = make(map[string]*mp3PreviewEntry)
	}
	if c.flights == nil {
		c.flights = make(map[string]*mp3PreviewFlight)
	}
	if c.lastCleanup == nil {
		c.lastCleanup = make(map[string]time.Time)
	}
}

var mp3PreviewCache = &mp3PreviewCacheState{
	entries: make(map[string]*mp3PreviewEntry),
	flights: make(map[string]*mp3PreviewFlight),
}

type previewRangeSpec struct {
	start, end int64
	suffix     int64
	hasRange   bool
}

// parsePreviewRange mirrors net/http ServeContent's trimming and empty comma
// segment handling while supporting one byte range at a time.
func parsePreviewRange(value string) (previewRangeSpec, bool) {
	if value == "" {
		return previewRangeSpec{}, true
	}
	if !strings.HasPrefix(value, "bytes=") {
		return previewRangeSpec{}, false
	}
	var parsed *previewRangeSpec
	for _, segment := range strings.Split(strings.TrimPrefix(value, "bytes="), ",") {
		segment = textproto.TrimString(segment)
		if segment == "" {
			continue
		}
		if parsed != nil {
			return previewRangeSpec{}, false
		}
		startPart, endPart, ok := strings.Cut(segment, "-")
		if !ok {
			return previewRangeSpec{}, false
		}
		startPart = textproto.TrimString(startPart)
		endPart = textproto.TrimString(endPart)
		spec := previewRangeSpec{hasRange: true, end: -1}
		if startPart == "" {
			suffix, err := strconv.ParseInt(endPart, 10, 64)
			if err != nil || suffix <= 0 {
				return previewRangeSpec{}, false
			}
			spec.suffix = suffix
		} else {
			start, err := strconv.ParseInt(startPart, 10, 64)
			if err != nil || start < 0 {
				return previewRangeSpec{}, false
			}
			spec.start = start
			if endPart != "" {
				end, err := strconv.ParseInt(endPart, 10, 64)
				if err != nil || end < start {
					return previewRangeSpec{}, false
				}
				spec.end = end
			}
		}
		parsed = &spec
	}
	if parsed == nil {
		return previewRangeSpec{}, false
	}
	return *parsed, true
}

// validRangeSyntax rejects malformed, multi, or reversed ranges before any
// expensive audio decode. Bounds checks still require the decoded WAV size.
func validRangeSyntax(value string) bool {
	_, ok := parsePreviewRange(value)
	return ok
}

func validPreviewRange(value string, size int64) bool {
	spec, ok := parsePreviewRange(value)
	if !ok {
		return false
	}
	if !spec.hasRange {
		return true
	}
	if size <= 0 {
		return false
	}
	if spec.suffix > 0 {
		return true
	}
	if spec.start < 0 || spec.start >= size {
		return false
	}
	return spec.end < 0 || spec.end >= spec.start
}

func previewSourceIdentity(root string, source io.Reader) (key, path string, ok bool) {
	file, ok := source.(*os.File)
	if !ok || file == nil {
		return "", "", false
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 {
		return "", "", false
	}
	path = file.Name()
	if path == "" {
		return "", "", false
	}
	if absolute, err := filepath.Abs(path); err == nil {
		path = absolute
	}
	key = root + "\x00" + path + "\x00" + strconv.FormatInt(info.Size(), 10) + "\x00" + strconv.FormatInt(info.ModTime().UnixNano(), 10)
	return key, path, true
}

func (c *mp3PreviewCacheState) evictLocked(required int64) {
	for len(c.entries) >= mp3PreviewCacheMaxEntries || c.totalBytes+required > mp3PreviewCacheMaxBytes {
		var victim *mp3PreviewEntry
		for _, entry := range c.entries {
			if !entry.cacheable || entry.removed || entry.refs > 0 {
				continue
			}
			if victim == nil || entry.lastUsed.Before(victim.lastUsed) {
				victim = entry
			}
		}
		if victim == nil {
			return
		}
		delete(c.entries, victim.key)
		victim.removed = true
		if victim.counted {
			c.totalBytes -= victim.size
			victim.counted = false
		}
		_ = os.Remove(victim.path)
	}
}

func (c *mp3PreviewCacheState) collectStaleLocked(root string, now time.Time) (removed []string, active map[string]struct{}, scan bool) {
	active = make(map[string]struct{})
	for key, entry := range c.entries {
		active[entry.path] = struct{}{}
		if entry.root != root || entry.refs > 0 {
			continue
		}
		if now.Sub(entry.lastUsed) < mp3PreviewCacheStaleAge {
			continue
		}
		delete(c.entries, key)
		entry.removed = true
		if entry.counted {
			c.totalBytes -= entry.size
			entry.counted = false
		}
		removed = append(removed, entry.path)
	}
	last, seen := c.lastCleanup[root]
	if !seen || now.Sub(last) >= mp3PreviewCacheCleanupInterval {
		c.lastCleanup[root] = now
		scan = true
	}
	return removed, active, scan
}

func (c *mp3PreviewCacheState) cleanupStaleOutsideLock(root string, now time.Time) {
	c.mu.Lock()
	c.ensureInitializedLocked()
	removed, active, scan := c.collectStaleLocked(root, now)
	c.mu.Unlock()
	for _, path := range removed {
		_ = os.Remove(path)
	}
	if scan {
		removeStalePreviewFiles(root, active, mp3PreviewCacheStaleAge, now)
	}
}

func removeStalePreviewFiles(root string, active map[string]struct{}, maxAge time.Duration, now time.Time) {
	items, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, item := range items {
		if item.IsDir() || !strings.HasPrefix(item.Name(), ".audio-preview-") {
			continue
		}
		path := filepath.Join(root, item.Name())
		if _, ok := active[path]; ok {
			continue
		}
		info, err := item.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if maxAge > 0 && now.Sub(info.ModTime()) < maxAge {
			continue
		}
		_ = os.Remove(path)
	}
}

// cleanupStaleMP3Previews removes leftover preview spools. maxAge <= 0 removes
// every matching file (startup after a restart); a positive age keeps recently
// used files for the periodic cleanup path.
func cleanupStaleMP3Previews(root string, maxAge time.Duration) {
	now := time.Now()
	c := mp3PreviewCache
	active := make(map[string]struct{})
	c.mu.Lock()
	c.ensureInitializedLocked()
	var removed []string
	for key, entry := range c.entries {
		if entry.root != root {
			continue
		}
		if entry.refs > 0 || (maxAge > 0 && now.Sub(entry.lastUsed) < maxAge) {
			active[entry.path] = struct{}{}
			continue
		}
		delete(c.entries, key)
		entry.removed = true
		if entry.counted {
			c.totalBytes -= entry.size
			entry.counted = false
		}
		removed = append(removed, entry.path)
	}
	c.mu.Unlock()
	for _, path := range removed {
		_ = os.Remove(path)
	}
	removeStalePreviewFiles(root, active, maxAge, now)
}

func (c *mp3PreviewCacheState) acquire(ctx context.Context, root, key, sourcePath string) (*mp3PreviewEntry, func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	now := time.Now()
	c.cleanupStaleOutsideLock(root, now)
	c.mu.Lock()
	c.ensureInitializedLocked()
	if entry := c.entries[key]; entry != nil && !entry.removed {
		if info, err := os.Stat(entry.path); err == nil && info.Mode().IsRegular() && info.Size() == entry.size {
			entry.lastUsed = now
			entry.refs++
			c.mu.Unlock()
			return entry, releaseMP3Preview(c, entry), nil
		}
		if entry.refs == 0 {
			delete(c.entries, key)
			entry.removed = true
			if entry.counted {
				c.totalBytes -= entry.size
				entry.counted = false
			}
			_ = os.Remove(entry.path)
		}
	}
	if flight := c.flights[key]; flight != nil {
		flight.waiters++
		c.mu.Unlock()
		return waitMP3PreviewFlight(ctx, c, flight)
	}
	decodeCtx, cancel := context.WithCancel(context.Background())
	flight := &mp3PreviewFlight{key: key, done: make(chan struct{}), waiters: 1, cancel: cancel}
	c.flights[key] = flight
	c.mu.Unlock()
	go runMP3PreviewDecode(c, flight, decodeCtx, root, key, sourcePath)
	return waitMP3PreviewFlight(ctx, c, flight)
}

func waitMP3PreviewFlight(ctx context.Context, c *mp3PreviewCacheState, flight *mp3PreviewFlight) (*mp3PreviewEntry, func(), error) {
	select {
	case <-flight.done:
	case <-ctx.Done():
		c.mu.Lock()
		if !flight.completed {
			flight.waiters--
			if flight.waiters <= 0 {
				cancel := flight.cancel
				flight.cancel = nil
				if c.flights[flight.key] == flight {
					delete(c.flights, flight.key)
				}
				c.mu.Unlock()
				if cancel != nil {
					cancel()
				}
				return nil, nil, ctx.Err()
			}
			c.mu.Unlock()
			return nil, nil, ctx.Err()
		}
		c.mu.Unlock()
	}
	c.mu.Lock()
	completed := flight.completed
	entry, err := flight.entry, flight.err
	c.mu.Unlock()
	if !completed {
		return nil, nil, errors.New("audio preview could not be prepared")
	}
	if err != nil {
		return nil, nil, err
	}
	if entry == nil {
		return nil, nil, errors.New("audio preview could not be prepared")
	}
	return entry, releaseMP3Preview(c, entry), nil
}

func finishMP3PreviewFlight(c *mp3PreviewCacheState, flight *mp3PreviewFlight, entry *mp3PreviewEntry, err error) {
	c.mu.Lock()
	if c.flights[flight.key] == flight {
		delete(c.flights, flight.key)
	}
	flight.completed = true
	flight.entry = entry
	flight.err = err
	cancel := flight.cancel
	flight.cancel = nil
	close(flight.done)
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func runMP3PreviewDecode(c *mp3PreviewCacheState, flight *mp3PreviewFlight, decodeCtx context.Context, root, key, sourcePath string) {
	source, err := os.Open(sourcePath)
	if err != nil {
		finishMP3PreviewFlight(c, flight, nil, err)
		return
	}
	if err := acquireMP3PreviewDecodeSlot(decodeCtx); err != nil {
		_ = source.Close()
		finishMP3PreviewFlight(c, flight, nil, err)
		return
	}
	output, err := prepareMP3Preview(decodeCtx, root, source)
	releaseMP3PreviewDecodeSlot()
	_ = source.Close()
	if err != nil {
		finishMP3PreviewFlight(c, flight, nil, err)
		return
	}
	outputPath := output.Name()
	info, statErr := output.Stat()
	closeErr := output.Close()
	if statErr != nil || closeErr != nil || info.Size() <= 0 {
		_ = os.Remove(outputPath)
		finishMP3PreviewFlight(c, flight, nil, errors.New("audio preview could not be prepared"))
		return
	}
	if decodeCtx.Err() != nil {
		_ = os.Remove(outputPath)
		finishMP3PreviewFlight(c, flight, nil, decodeCtx.Err())
		return
	}
	now := time.Now()
	c.mu.Lock()
	if flight.waiters <= 0 || decodeCtx.Err() != nil {
		c.mu.Unlock()
		_ = os.Remove(outputPath)
		finishMP3PreviewFlight(c, flight, nil, context.Canceled)
		return
	}
	cacheable := info.Size() <= mp3PreviewCacheMaxBytes
	if cacheable {
		c.evictLocked(info.Size())
		if len(c.entries) >= mp3PreviewCacheMaxEntries || c.totalBytes+info.Size() > mp3PreviewCacheMaxBytes {
			cacheable = false
		}
	}
	var removedPath string
	if old := c.entries[key]; old != nil {
		delete(c.entries, key)
		old.removed = true
		if old.counted {
			c.totalBytes -= old.size
			old.counted = false
		}
		if old.refs == 0 {
			removedPath = old.path
		}
	}
	entry := &mp3PreviewEntry{
		root: root, key: key, path: outputPath, size: info.Size(), lastUsed: now,
		refs: flight.waiters, cacheable: cacheable, counted: cacheable,
	}
	if cacheable {
		c.totalBytes += entry.size
	}
	c.entries[key] = entry
	if c.flights[key] == flight {
		delete(c.flights, key)
	}
	flight.completed = true
	flight.entry = entry
	flight.err = nil
	cancel := flight.cancel
	flight.cancel = nil
	close(flight.done)
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if removedPath != "" {
		_ = os.Remove(removedPath)
	}
}

func releaseMP3Preview(c *mp3PreviewCacheState, entry *mp3PreviewEntry) func() {
	return func() {
		var removePath string
		c.mu.Lock()
		if entry.refs > 0 {
			entry.refs--
		}
		if entry.refs == 0 && (entry.removed || !entry.cacheable) {
			if c.entries[entry.key] == entry {
				delete(c.entries, entry.key)
			}
			if entry.counted {
				c.totalBytes -= entry.size
				entry.counted = false
			}
			entry.removed = true
			removePath = entry.path
		}
		c.mu.Unlock()
		if removePath != "" {
			_ = os.Remove(removePath)
		}
	}
}

func (s *server) serveUncachedMP3Preview(w http.ResponseWriter, r *http.Request, source io.Reader, name string) {
	if err := acquireMP3PreviewDecodeSlot(r.Context()); err != nil {
		return
	}
	preview, err := prepareMP3Preview(r.Context(), s.cfg.root, source)
	releaseMP3PreviewDecodeSlot()
	if err != nil {
		if r.Context().Err() == nil {
			fail(w, http.StatusUnprocessableEntity, "Audio preview could not be decoded. The saved MP3 is still available.")
		}
		return
	}
	defer func() { _ = preview.Close(); _ = os.Remove(preview.Name()) }()
	info, err := preview.Stat()
	if err != nil {
		fail(w, 500, "Audio preview could not be read")
		return
	}
	if !validPreviewRange(r.Header.Get("Range"), info.Size()) {
		w.Header().Set("Content-Range", "bytes */"+strconv.FormatInt(info.Size(), 10))
		fail(w, http.StatusRequestedRangeNotSatisfiable, "Only one valid byte range is supported")
		return
	}
	name = strings.TrimSuffix(name, filepath.Ext(name)) + ".wav"
	w.Header().Set("Content-Type", "audio/wav")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("inline", map[string]string{"filename": name}))
	http.ServeContent(w, r, name, time.Time{}, preview)
}

func (s *server) serveMP3Preview(w http.ResponseWriter, r *http.Request, source io.Reader, name string) {
	rangeHeader := r.Header.Get("Range")
	if !validRangeSyntax(rangeHeader) {
		w.Header().Set("Content-Range", "bytes */*")
		fail(w, http.StatusRequestedRangeNotSatisfiable, "Only one valid byte range is supported")
		return
	}
	key, sourcePath, ok := previewSourceIdentity(s.cfg.root, source)
	if !ok {
		s.serveUncachedMP3Preview(w, r, source, name)
		return
	}
	entry, release, err := mp3PreviewCache.acquire(r.Context(), s.cfg.root, key, sourcePath)
	if err != nil {
		if r.Context().Err() == nil {
			fail(w, http.StatusUnprocessableEntity, "Audio preview could not be decoded. The saved MP3 is still available.")
		}
		return
	}
	defer release()
	if !validPreviewRange(rangeHeader, entry.size) {
		w.Header().Set("Content-Range", "bytes */"+strconv.FormatInt(entry.size, 10))
		fail(w, http.StatusRequestedRangeNotSatisfiable, "Only one valid byte range is supported")
		return
	}
	preview, err := os.Open(entry.path)
	if err != nil {
		fail(w, 500, "Audio preview could not be read")
		return
	}
	defer preview.Close()
	name = strings.TrimSuffix(name, filepath.Ext(name)) + ".wav"
	w.Header().Set("Content-Type", "audio/wav")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("inline", map[string]string{"filename": name}))
	http.ServeContent(w, r, name, time.Time{}, preview)
}
