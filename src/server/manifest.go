// manifest.go downloads VOD HLS (M3U8) and DASH (MPD) streams in pure Go
// using the guarded HTTP transport, shared per-host concurrency slots, and
// global bandwidth limiter. Unbounded live manifests return errManifest.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kkdai/youtube/v2"
)

const (
	maxManifestBytes        = 8 << 20
	maxManifestSegments     = 50000
	maxManifestPendingBytes = 64 << 20
	maxManifestSegmentBytes = 32 << 20
	maxManifestRangeChunks  = 1 << 20
)

type manifestSegment struct {
	url        string
	rangeStart int64
	rangeEnd   int64
	hasRange   bool
	init       bool
}

// manifestBudget tracks one remaining byte allowance shared by concurrent
// video/audio track downloads in the same item.
type manifestBudget struct {
	mu        sync.Mutex
	remaining int64
}

func newManifestBudget(limit int64) *manifestBudget {
	return &manifestBudget{remaining: limit}
}

func (b *manifestBudget) remainingBytes() int64 {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.remaining
}

func (b *manifestBudget) consume(n int64) bool {
	if b == nil {
		return true
	}
	if n <= 0 {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if n > b.remaining {
		return false
	}
	b.remaining -= n
	return true
}

func (b *manifestBudget) release(n int64) {
	if b == nil || n <= 0 {
		return
	}
	b.mu.Lock()
	b.remaining += n
	b.mu.Unlock()
}

// manifestPendingGate bounds the total number of in-flight and queued segment
// bytes retained in memory. Bytes are reserved as a response body is read so
// concurrent fetches cannot exceed the cap before they complete.
type manifestPendingGate struct {
	mu      sync.Mutex
	pending int64
	changed chan struct{}
}

func newManifestPendingGate() *manifestPendingGate {
	return &manifestPendingGate{changed: make(chan struct{})}
}

func (g *manifestPendingGate) notifyLocked() {
	close(g.changed)
	g.changed = make(chan struct{})
}

func (g *manifestPendingGate) reserve(ctx context.Context, n int64, exempt func() bool) error {
	if n <= 0 {
		return nil
	}
	for {
		g.mu.Lock()
		if (exempt != nil && exempt()) || g.pending+n <= maxManifestPendingBytes {
			g.pending += n
			g.mu.Unlock()
			return nil
		}
		changed := g.changed
		g.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (g *manifestPendingGate) release(n int64) {
	if n <= 0 {
		return
	}
	g.mu.Lock()
	g.pending -= n
	if g.pending < 0 {
		g.pending = 0
	}
	g.notifyLocked()
	g.mu.Unlock()
}

type hlsVariant struct {
	uri       string
	width     int
	height    int
	bandwidth int64
	frameRate float64
	codecs    string
	audioID   string
}

func parseManifestFrameRate(raw string) float64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	if numStr, denStr, ok := strings.Cut(raw, "/"); ok {
		num, err1 := strconv.ParseFloat(strings.TrimSpace(numStr), 64)
		den, err2 := strconv.ParseFloat(strings.TrimSpace(denStr), 64)
		if err1 == nil && err2 == nil && num > 0 && den > 0 {
			return num / den
		}
		return 0
	}
	fps, err := strconv.ParseFloat(raw, 64)
	if err != nil || fps <= 0 {
		return 0
	}
	return fps
}

func roundedManifestFPS(fps float64) int {
	if fps <= 0 {
		return 0
	}
	return int(fps + 0.5)
}

type hlsMediaTrack struct {
	init      *manifestSegment
	segments  []manifestSegment
	endList   bool
	encrypted bool
}

func resolveManifestRef(baseRaw, ref string) (string, error) {
	base, err := url.Parse(baseRaw)
	if err != nil {
		return "", err
	}
	rel, err := url.Parse(strings.TrimSpace(ref))
	if err != nil {
		return "", err
	}
	return base.ResolveReference(rel).String(), nil
}

func parseHLSAttributes(line string) map[string]string {
	attrs := make(map[string]string)
	for i := 0; i < len(line); {
		for i < len(line) && (line[i] == ',' || line[i] == ' ' || line[i] == '\t') {
			i++
		}
		eq := strings.IndexByte(line[i:], '=')
		if eq <= 0 {
			break
		}
		key := strings.TrimSpace(line[i : i+eq])
		i += eq + 1
		if i >= len(line) {
			break
		}
		var val string
		if line[i] == '"' {
			i++
			end := strings.IndexByte(line[i:], '"')
			if end < 0 {
				val = line[i:]
				i = len(line)
			} else {
				val = line[i : i+end]
				i += end + 1
			}
		} else {
			end := strings.IndexByte(line[i:], ',')
			if end < 0 {
				val = strings.TrimSpace(line[i:])
				i = len(line)
			} else {
				val = strings.TrimSpace(line[i : i+end])
				i += end + 1
			}
		}
		attrs[key] = val
	}
	return attrs
}

func parseHLSMaster(baseURL string, data []byte) ([]hlsVariant, map[string]string, error) {
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 64*1024), 1<<20)
	var variants []hlsVariant
	audioGroups := make(map[string]string)
	var pending *hlsVariant
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		switch {
		case strings.HasPrefix(line, "#EXT-X-MEDIA:"):
			attrs := parseHLSAttributes(strings.TrimPrefix(line, "#EXT-X-MEDIA:"))
			if attrs["TYPE"] == "AUDIO" && attrs["URI"] != "" && attrs["GROUP-ID"] != "" {
				if resolved, err := resolveManifestRef(baseURL, attrs["URI"]); err == nil {
					if _, exists := audioGroups[attrs["GROUP-ID"]]; !exists || attrs["DEFAULT"] == "YES" {
						audioGroups[attrs["GROUP-ID"]] = resolved
					}
				}
			}
		case strings.HasPrefix(line, "#EXT-X-STREAM-INF:"):
			attrs := parseHLSAttributes(strings.TrimPrefix(line, "#EXT-X-STREAM-INF:"))
			v := &hlsVariant{
				codecs:    attrs["CODECS"],
				audioID:   attrs["AUDIO"],
				frameRate: parseManifestFrameRate(attrs["FRAME-RATE"]),
			}
			if bw, err := strconv.ParseInt(attrs["BANDWIDTH"], 10, 64); err == nil {
				v.bandwidth = bw
			}
			if res := attrs["RESOLUTION"]; res != "" {
				if wStr, hStr, ok := strings.Cut(strings.ToLower(res), "x"); ok {
					v.width, _ = strconv.Atoi(wStr)
					v.height, _ = strconv.Atoi(hStr)
				}
			}
			pending = v
		case strings.HasPrefix(line, "#"):
			continue
		default:
			if pending != nil {
				if resolved, err := resolveManifestRef(baseURL, line); err == nil {
					pending.uri = resolved
					variants = append(variants, *pending)
				}
				pending = nil
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, nil, errManifest
	}
	return variants, audioGroups, nil
}

func parseHLSByteRange(spec string, prevOffset int64) (start, end, nextOffset int64, ok bool) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return 0, 0, prevOffset, false
	}
	lenStr, offStr, hasOff := strings.Cut(spec, "@")
	length, err := strconv.ParseInt(strings.TrimSpace(lenStr), 10, 64)
	if err != nil || length <= 0 {
		return 0, 0, prevOffset, false
	}
	if hasOff {
		offset, err := strconv.ParseInt(strings.TrimSpace(offStr), 10, 64)
		if err != nil || offset < 0 {
			return 0, 0, prevOffset, false
		}
		start = offset
	} else {
		if prevOffset < 0 {
			return 0, 0, prevOffset, false
		}
		start = prevOffset
	}
	if length > math.MaxInt64-start {
		return 0, 0, prevOffset, false
	}
	end = start + length - 1
	if end < start || end == math.MaxInt64 {
		return 0, 0, prevOffset, false
	}
	return start, end, end + 1, true
}

func parseHLSMedia(baseURL string, data []byte) (hlsMediaTrack, error) {
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 64*1024), 1<<20)
	var track hlsMediaTrack
	var pendingRange *struct{ start, end int64 }
	lastRangeEnd := int64(-1)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		switch {
		case line == "#EXT-X-ENDLIST":
			track.endList = true
		case strings.HasPrefix(line, "#EXT-X-KEY:"):
			attrs := parseHLSAttributes(strings.TrimPrefix(line, "#EXT-X-KEY:"))
			method := strings.ToUpper(strings.TrimSpace(attrs["METHOD"]))
			if method != "" && method != "NONE" {
				track.encrypted = true
			}
		case strings.HasPrefix(line, "#EXT-X-MAP:"):
			attrs := parseHLSAttributes(strings.TrimPrefix(line, "#EXT-X-MAP:"))
			if attrs["URI"] != "" {
				if resolved, err := resolveManifestRef(baseURL, attrs["URI"]); err == nil {
					seg := manifestSegment{url: resolved, init: true}
					if br := attrs["BYTERANGE"]; br != "" {
						if start, end, _, ok := parseHLSByteRange(br, 0); ok {
							seg.rangeStart, seg.rangeEnd, seg.hasRange = start, end, true
						}
					}
					track.init = &seg
				}
			}
		case strings.HasPrefix(line, "#EXT-X-BYTERANGE:"):
			spec := strings.TrimPrefix(line, "#EXT-X-BYTERANGE:")
			if start, end, nextOff, ok := parseHLSByteRange(spec, lastRangeEnd); ok {
				pendingRange = &struct{ start, end int64 }{start: start, end: end}
				lastRangeEnd = nextOff
			}
		case strings.HasPrefix(line, "#"):
			continue
		default:
			if resolved, err := resolveManifestRef(baseURL, line); err == nil {
				seg := manifestSegment{url: resolved}
				if pendingRange != nil {
					seg.rangeStart, seg.rangeEnd, seg.hasRange = pendingRange.start, pendingRange.end, true
					pendingRange = nil
				} else {
					lastRangeEnd = -1
				}
				track.segments = append(track.segments, seg)
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return hlsMediaTrack{}, errManifest
	}
	return track, nil
}

func (s *server) fetchManifestBytes(ctx context.Context, rawURL string) ([]byte, error) {
	client := s.rangeHTTPClient
	if client == nil {
		client = pooledNativeRangeHTTPClient(0)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, errRead
	}
	req.Header.Set("User-Agent", youtube.WebClient.UserAgent)
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errRead
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errRead
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxManifestBytes+1))
	if err != nil || int64(len(data)) > maxManifestBytes {
		return nil, errRead
	}
	return data, nil
}

func parseContentRange(header string) (start, end, total int64, ok bool) {
	value := strings.Trim(header, " \t")
	if len(value) < len("bytes") || !strings.EqualFold(value[:len("bytes")], "bytes") {
		return 0, 0, 0, false
	}
	if len(value) == len("bytes") || (value[len("bytes")] != ' ' && value[len("bytes")] != '\t') {
		return 0, 0, 0, false
	}
	value = strings.Trim(value[len("bytes"):], " \t")
	rangePart, totalPart, found := strings.Cut(value, "/")
	if !found || strings.Contains(totalPart, "/") {
		return 0, 0, 0, false
	}
	rangePart = strings.Trim(rangePart, " \t")
	totalPart = strings.Trim(totalPart, " \t")
	startPart, endPart, found := strings.Cut(rangePart, "-")
	if !found || strings.Contains(endPart, "-") {
		return 0, 0, 0, false
	}
	startPart = strings.Trim(startPart, " \t")
	endPart = strings.Trim(endPart, " \t")
	if startPart == "" || endPart == "" || totalPart == "" {
		return 0, 0, 0, false
	}
	parsedStart, err := strconv.ParseInt(startPart, 10, 64)
	if err != nil || parsedStart < 0 {
		return 0, 0, 0, false
	}
	parsedEnd, err := strconv.ParseInt(endPart, 10, 64)
	if err != nil || parsedEnd < parsedStart {
		return 0, 0, 0, false
	}
	if totalPart == "*" {
		return parsedStart, parsedEnd, -1, true
	}
	parsedTotal, err := strconv.ParseInt(totalPart, 10, 64)
	if err != nil || parsedTotal < 0 || parsedTotal <= parsedEnd {
		return 0, 0, 0, false
	}
	return parsedStart, parsedEnd, parsedTotal, true
}

// downloadManifestStreamFile downloads a single un-ranged manifest track (such
// as a DASH SegmentBase URL) directly to disk. When the server supports HTTP
// Range requests and the file spans multiple chunks, it pipelines remaining
// chunks in parallel across independent range workers; otherwise it streams
// sequentially from the initial response with bounded memory.
func (s *server) downloadManifestStreamFile(ctx context.Context, client *http.Client, seg manifestSegment, outputPath string, budget int64, progress func(int64)) (int64, error) {
	return s.downloadManifestStreamFileWithBudget(ctx, client, seg, outputPath, newManifestBudget(budget), progress)
}

func (s *server) downloadManifestStreamFileWithBudget(ctx context.Context, client *http.Client, seg manifestSegment, outputPath string, budget *manifestBudget, progress func(int64)) (int64, error) {
	parsed, err := url.Parse(seg.url)
	if err != nil {
		return 0, errRead
	}
	const probeChunkSize = adaptiveRangeChunkSize
	var lastErr error
	for attempt := 0; attempt < adaptiveRangeAttempts; attempt++ {
		if attempt > 0 {
			if err := waitAdaptiveRangeRetry(ctx, attempt); err != nil {
				return 0, err
			}
		}
		written, err := func() (int64, error) {
			release, acquireErr := acquireNativeHost(ctx, parsed.Host)
			if acquireErr != nil {
				return 0, acquireErr
			}
			req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, seg.url, nil)
			if reqErr != nil {
				release()
				return 0, errRead
			}
			req.Header.Set("User-Agent", youtube.WebClient.UserAgent)
			req.Header.Set("Accept-Encoding", "identity")
			available := budget.remainingBytes()
			if available <= 0 {
				release()
				return 0, errLimit
			}
			useRangeProbe := available > videoRangeMinChunkSize
			if useRangeProbe {
				req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", min(probeChunkSize, available)-1))
			}
			resp, doErr := client.Do(req)
			if doErr != nil {
				release()
				if ctx.Err() != nil {
					return 0, ctx.Err()
				}
				return 0, errRead
			}
			// If the server rejects Range (e.g. 416 on tiny/empty or unsupported),
			// fall back to a plain GET.
			if useRangeProbe && resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
				_ = resp.Body.Close()
				req, reqErr = http.NewRequestWithContext(ctx, http.MethodGet, seg.url, nil)
				if reqErr != nil {
					release()
					return 0, errRead
				}
				req.Header.Set("User-Agent", youtube.WebClient.UserAgent)
				req.Header.Set("Accept-Encoding", "identity")
				resp, doErr = client.Do(req)
				if doErr != nil {
					release()
					if ctx.Err() != nil {
						return 0, ctx.Err()
					}
					return 0, errRead
				}
			}
			if resp.StatusCode == http.StatusPartialContent {
				rStart, rEnd, total, validRange := parseContentRange(resp.Header.Get("Content-Range"))
				if !validRange || rStart != 0 || total < 0 {
					_ = resp.Body.Close()
					release()
					return 0, errRead
				}
				if !budget.consume(total) {
					_ = resp.Body.Close()
					release()
					return 0, errLimit
				}
				file, openErr := os.OpenFile(outputPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
				if openErr != nil {
					budget.release(total)
					_ = resp.Body.Close()
					release()
					return 0, errStorage
				}
				firstLen := rEnd - rStart + 1
				reader := s.bandwidthReader(ctx, newIdleDeadlineReader(resp.Body, transferIdleTimeout, func() { _ = resp.Body.Close() }))
				n0, copyErr := copyStream(ctx, file, reader, firstLen, firstLen, func(n int64) {
					if progress != nil {
						progress(n)
					}
				})
				_ = resp.Body.Close()
				release()
				if copyErr != nil || n0 != firstLen {
					budget.release(total)
					_ = file.Close()
					_ = os.Remove(outputPath)
					if copyErr != nil {
						return n0, copyErr
					}
					return n0, errLength
				}
				if firstLen < total {
					if rangeErr := s.downloadManifestRemainingRanges(ctx, client, seg.url, parsed.Host, file, firstLen, total, progress); rangeErr != nil {
						budget.release(total)
						_ = file.Close()
						_ = os.Remove(outputPath)
						return n0, rangeErr
					}
				}
				if syncErr := file.Sync(); syncErr != nil {
					budget.release(total)
					_ = file.Close()
					_ = os.Remove(outputPath)
					return total, errStorage
				}
				if closeErr := file.Close(); closeErr != nil {
					budget.release(total)
					_ = os.Remove(outputPath)
					return total, errStorage
				}
				if progress != nil {
					progress(total)
				}
				return total, nil
			}
			defer resp.Body.Close()
			defer release()
			if resp.StatusCode != http.StatusOK {
				return 0, errRead
			}
			file, openErr := os.OpenFile(outputPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
			if openErr != nil {
				return 0, errStorage
			}
			reader := s.bandwidthReader(ctx, newIdleDeadlineReader(resp.Body, transferIdleTimeout, func() { _ = resp.Body.Close() }))
			expected := resp.ContentLength
			if expected < 0 {
				expected = 0
			}
			n, copyErr := copyStreamWithBudget(ctx, file, reader, budget, expected, func(total int64) {
				if progress != nil {
					progress(total)
				}
			})
			if copyErr != nil {
				_ = file.Close()
				_ = os.Remove(outputPath)
				return n, copyErr
			}
			if syncErr := file.Sync(); syncErr != nil {
				budget.release(n)
				_ = file.Close()
				_ = os.Remove(outputPath)
				return n, errStorage
			}
			if closeErr := file.Close(); closeErr != nil {
				budget.release(n)
				_ = os.Remove(outputPath)
				return n, errStorage
			}
			return n, nil
		}()
		if err == nil {
			return written, nil
		}
		lastErr = err
		if ctx.Err() != nil || errors.Is(err, errLimit) || errors.Is(err, errStorage) {
			return written, err
		}
	}
	return 0, lastErr
}

// copyStreamWithBudget is copyStream with a byte allowance shared across
// parallel tracks. Bytes are reserved as they are written and released if the
// copy fails so a failed track does not consume the sibling's budget.
func copyStreamWithBudget(ctx context.Context, dst io.Writer, src io.Reader, budget *manifestBudget, expected int64, progress func(int64)) (int64, error) {
	buffered := bufio.NewWriterSize(dst, muxIOBufferSize)
	buffer := make([]byte, 64*1024)
	var written int64
	var reported int64
	var lastReportAt time.Time
	emptyReads := 0
	fail := func(err error) (int64, error) {
		budget.release(written)
		return written, err
	}
	for {
		if err := ctx.Err(); err != nil {
			return fail(err)
		}
		n, readErr := src.Read(buffer)
		if err := ctx.Err(); err != nil {
			return fail(err)
		}
		if n < 0 {
			return fail(errRead)
		}
		if expected > 0 && int64(n) > expected-written {
			return fail(errLength)
		}
		if n > 0 {
			if !budget.consume(int64(n)) {
				return fail(errLimit)
			}
			count, writeErr := buffered.Write(buffer[:n])
			if writeErr != nil || count != n {
				budget.release(int64(n))
				return fail(errStorage)
			}
			written += int64(count)
			emptyReads = 0
			if progress != nil && (lastReportAt.IsZero() || written-reported >= 256*1024 || time.Since(lastReportAt) >= 100*time.Millisecond) {
				progress(written)
				reported = written
				lastReportAt = time.Now()
			}
		} else {
			emptyReads++
		}
		if readErr == io.EOF {
			if err := buffered.Flush(); err != nil {
				return fail(errStorage)
			}
			if written == 0 || (expected > 0 && written != expected) {
				return fail(errLength)
			}
			if progress != nil && written != reported {
				progress(written)
			}
			return written, nil
		}
		if readErr != nil || emptyReads >= 100 {
			return fail(errRead)
		}
	}
}

func (s *server) downloadManifestRemainingRanges(ctx context.Context, client *http.Client, rawURL, host string, file *os.File, start, total int64, progress func(int64)) error {
	if start < 0 || total <= start {
		return errLength
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	remaining := total - start
	workers := nativeRangeConcurrency
	if total >= nativeVideoLargeThreshold {
		workers = nativeVideoLargeRangeConcurrency
	}
	chunkSize := adaptiveRangeChunkSize
	if remaining < int64(workers)*videoRangeMinChunkSize {
		chunkSize = max(videoRangeMinChunkSize, (remaining+int64(workers)-1)/int64(workers))
	}
	if chunkSize <= 0 {
		return errLength
	}
	numChunks := remaining / chunkSize
	if remaining%chunkSize != 0 {
		numChunks++
	}
	if numChunks <= 0 || numChunks > maxManifestRangeChunks {
		return errLimit
	}
	if workers > int(numChunks) {
		workers = int(numChunks)
	}
	if workers < 1 {
		return errLength
	}
	var nextChunk atomic.Int64
	var doneBytes atomic.Int64
	doneBytes.Store(start)
	var errOnce sync.Once
	var firstErr error
	recordErr := func(err error) {
		if err != nil {
			errOnce.Do(func() {
				firstErr = err
				cancel()
			})
		}
	}
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				chunkIndex := nextChunk.Add(1) - 1
				if chunkIndex >= numChunks {
					return
				}
				offset := start + chunkIndex*chunkSize
				if offset < start || offset >= total {
					recordErr(errLength)
					return
				}
				end := total - 1
				if candidateEnd := offset + chunkSize - 1; candidateEnd >= offset && candidateEnd < end {
					end = candidateEnd
				}
				expected := end - offset + 1
				if expected <= 0 {
					recordErr(errLength)
					return
				}
				var chunkData []byte
				var chunkErr error
				for attempt := 0; attempt < adaptiveRangeAttempts; attempt++ {
					if attempt > 0 {
						if err := waitAdaptiveRangeRetry(ctx, attempt); err != nil {
							chunkErr = err
							break
						}
					}
					chunkData, chunkErr = func() ([]byte, error) {
						release, acquireErr := acquireNativeHost(ctx, host)
						if acquireErr != nil {
							return nil, acquireErr
						}
						defer release()
						req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
						if reqErr != nil {
							return nil, errRead
						}
						req.Header.Set("User-Agent", youtube.WebClient.UserAgent)
						req.Header.Set("Accept-Encoding", "identity")
						req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, end))
						resp, doErr := client.Do(req)
						if doErr != nil {
							if ctx.Err() != nil {
								return nil, ctx.Err()
							}
							return nil, errRead
						}
						defer resp.Body.Close()
						if resp.StatusCode != http.StatusPartialContent {
							return nil, errRead
						}
						rs, re, rt, ok := parseContentRange(resp.Header.Get("Content-Range"))
						if !ok || rs != offset || re != end || rt != total {
							return nil, errRead
						}
						buf := getNativeRangeBuffer(expected + 1)
						reader := s.bandwidthReader(ctx, newIdleDeadlineReader(resp.Body, transferIdleTimeout, func() { _ = resp.Body.Close() }))
						n, readErr := io.ReadFull(reader, buf)
						if ctx.Err() != nil {
							putNativeRangeBuffer(buf)
							return nil, ctx.Err()
						}
						if readErr != io.ErrUnexpectedEOF || int64(n) != expected {
							putNativeRangeBuffer(buf)
							return nil, errRead
						}
						return buf[:n], nil
					}()
					if chunkErr == nil || ctx.Err() != nil {
						break
					}
				}
				if chunkErr != nil {
					recordErr(chunkErr)
					return
				}
				n, writeErr := file.WriteAt(chunkData, offset)
				putNativeRangeBuffer(chunkData)
				if writeErr != nil || int64(n) != expected {
					recordErr(errStorage)
					return
				}
				current := doneBytes.Add(expected)
				if progress != nil {
					progress(min(current, total))
				}
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	if doneBytes.Load() != total {
		if err := ctx.Err(); err != nil {
			return err
		}
		return errLength
	}
	return nil
}

// downloadManifestSegments fetches ordered segments in parallel using up to
// nativeVideoLargeRangeConcurrency workers with a bounded lookahead window and
// pending-byte backpressure so a slow segment cannot grow in-memory buffers
// without bound.
func (s *server) downloadManifestSegments(ctx context.Context, segments []manifestSegment, outputPath string, budget int64, progress func(int64)) (int64, error) {
	return s.downloadManifestSegmentsWithBudget(ctx, segments, outputPath, newManifestBudget(budget), progress)
}

func (s *server) downloadManifestSegmentsWithBudget(ctx context.Context, segments []manifestSegment, outputPath string, budget *manifestBudget, progress func(int64)) (int64, error) {
	mediaSegments := 0
	for _, segment := range segments {
		if !segment.init {
			mediaSegments++
		}
	}
	if len(segments) == 0 || mediaSegments > maxManifestSegments || len(segments) > maxManifestSegments+1 {
		return 0, errManifest
	}
	client := s.rangeHTTPClient
	if client == nil {
		client = pooledNativeRangeHTTPClient(0)
	}
	if len(segments) == 1 && !segments[0].hasRange {
		return s.downloadManifestStreamFileWithBudget(ctx, client, segments[0], outputPath, budget, progress)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	type segResult struct {
		index int
		data  []byte
		err   error
	}
	workers := min(nativeRangeConcurrency, len(segments))
	if len(segments) >= 16 {
		workers = min(nativeVideoLargeRangeConcurrency, len(segments))
	}
	windowSize := 2 * nativeRangeConcurrency
	if windowSize < workers {
		windowSize = workers
	}
	window := make(chan struct{}, windowSize)
	results := make(chan segResult, windowSize)
	var nextIdx atomic.Int64
	var headIndex atomic.Int64
	pendingGate := newManifestPendingGate()
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case window <- struct{}{}:
				case <-ctx.Done():
					return
				}
				idx := int(nextIdx.Add(1) - 1)
				if idx >= len(segments) {
					<-window
					return
				}
				exempt := func() bool { return int64(idx) <= headIndex.Load() }
				var data []byte
				var segErr error
				for attempt := 0; attempt < adaptiveRangeAttempts; attempt++ {
					if attempt > 0 {
						if err := waitAdaptiveRangeRetry(ctx, attempt); err != nil {
							segErr = err
							break
						}
					}
					data, segErr = s.fetchManifestSegmentTracked(ctx, client, segments[idx], pendingGate, exempt)
					if segErr == nil || ctx.Err() != nil {
						break
					}
				}
				select {
				case results <- segResult{index: idx, data: data, err: segErr}:
				case <-ctx.Done():
					if segErr == nil {
						pendingGate.release(int64(len(data)))
					}
					<-window
					return
				}
				if segErr != nil {
					cancel()
					return
				}
			}
		}()
	}
	go func() { wg.Wait(); close(results) }()

	file, err := os.OpenFile(outputPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		cancel()
		for range results {
			select {
			case <-window:
			default:
			}
		}
		return 0, errStorage
	}
	buffered := bufio.NewWriterSize(file, muxIOBufferSize)
	pending := make(map[int][]byte, windowSize)
	nextWrite := 0
	var written, consumed int64
	var firstErr error
	for res := range results {
		if res.err != nil {
			if firstErr == nil {
				firstErr = res.err
			}
			cancel()
			select {
			case <-window:
			default:
			}
			continue
		}
		if firstErr != nil {
			pendingGate.release(int64(len(res.data)))
			select {
			case <-window:
			default:
			}
			continue
		}
		pending[res.index] = res.data
		for {
			chunk, ok := pending[nextWrite]
			if !ok {
				break
			}
			delete(pending, nextWrite)
			nextWrite++
			headIndex.Store(int64(nextWrite))
			pendingGate.release(int64(len(chunk)))
			<-window
			if !budget.consume(int64(len(chunk))) {
				firstErr = errLimit
				cancel()
				break
			}
			consumed += int64(len(chunk))
			n, writeErr := buffered.Write(chunk)
			if writeErr != nil || n != len(chunk) {
				firstErr = errStorage
				cancel()
				break
			}
			written += int64(n)
			if progress != nil {
				progress(written)
			}
		}
	}
	if firstErr != nil {
		budget.release(consumed)
		_ = file.Close()
		_ = os.Remove(outputPath)
		return written, firstErr
	}
	if err := buffered.Flush(); err != nil {
		budget.release(consumed)
		_ = file.Close()
		_ = os.Remove(outputPath)
		return written, errStorage
	}
	if err := file.Sync(); err != nil {
		budget.release(consumed)
		_ = file.Close()
		_ = os.Remove(outputPath)
		return written, errStorage
	}
	if err := file.Close(); err != nil {
		budget.release(consumed)
		_ = os.Remove(outputPath)
		return written, errStorage
	}
	if nextWrite != len(segments) || written == 0 {
		budget.release(consumed)
		_ = os.Remove(outputPath)
		return written, errLength
	}
	return written, nil
}

type manifestGateReader struct {
	reader   io.Reader
	gate     *manifestPendingGate
	ctx      context.Context
	exempt   func() bool
	reserved int64
}

func (r *manifestGateReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	if n > 0 {
		if reserveErr := r.gate.reserve(r.ctx, int64(n), r.exempt); reserveErr != nil {
			return 0, reserveErr
		}
		r.reserved += int64(n)
	}
	return n, err
}

func (s *server) fetchManifestSegment(ctx context.Context, client *http.Client, seg manifestSegment) ([]byte, error) {
	return s.fetchManifestSegmentTracked(ctx, client, seg, nil, nil)
}

func (s *server) fetchManifestSegmentTracked(ctx context.Context, client *http.Client, seg manifestSegment, gate *manifestPendingGate, exempt func() bool) (data []byte, err error) {
	var tracked *manifestGateReader
	defer func() {
		if err != nil && gate != nil && tracked != nil && tracked.reserved > 0 {
			gate.release(tracked.reserved)
			tracked.reserved = 0
		}
	}()
	parsed, err := url.Parse(seg.url)
	if err != nil {
		return nil, errRead
	}
	release, err := acquireNativeHost(ctx, parsed.Host)
	if err != nil {
		return nil, err
	}
	defer release()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, seg.url, nil)
	if err != nil {
		return nil, errRead
	}
	req.Header.Set("User-Agent", youtube.WebClient.UserAgent)
	if seg.hasRange {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", seg.rangeStart, seg.rangeEnd))
		req.Header.Set("Accept-Encoding", "identity")
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errRead
	}
	defer resp.Body.Close()
	if seg.hasRange {
		if resp.StatusCode != http.StatusPartialContent && resp.StatusCode != http.StatusOK {
			return nil, errRead
		}
		if resp.StatusCode == http.StatusPartialContent {
			start, end, total, ok := parseContentRange(resp.Header.Get("Content-Range"))
			if !ok || start != seg.rangeStart || end != seg.rangeEnd || (total >= 0 && total <= end) {
				return nil, errRead
			}
		}
	} else if resp.StatusCode != http.StatusOK {
		return nil, errRead
	}
	reader := s.bandwidthReader(ctx, newIdleDeadlineReader(resp.Body, transferIdleTimeout, func() { _ = resp.Body.Close() }))
	source := reader
	if gate != nil {
		tracked = &manifestGateReader{reader: reader, gate: gate, ctx: ctx, exempt: exempt}
		source = tracked
	}
	data, err = io.ReadAll(io.LimitReader(source, maxManifestSegmentBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errRead
	}
	if len(data) == 0 || len(data) > maxManifestSegmentBytes {
		return nil, errRead
	}
	if seg.hasRange {
		expected := seg.rangeEnd - seg.rangeStart + 1
		if resp.StatusCode == http.StatusOK {
			if seg.rangeStart >= int64(len(data)) || seg.rangeEnd >= int64(len(data)) {
				return nil, errRead
			}
			trimmed := append([]byte(nil), data[seg.rangeStart:seg.rangeEnd+1]...)
			if gate != nil && tracked.reserved > int64(len(trimmed)) {
				gate.release(tracked.reserved - int64(len(trimmed)))
				tracked.reserved = int64(len(trimmed))
			}
			data = trimmed
		} else if int64(len(data)) != expected {
			return nil, errRead
		}
	}
	if gate != nil && tracked.reserved != int64(len(data)) {
		if tracked.reserved > int64(len(data)) {
			gate.release(tracked.reserved - int64(len(data)))
		} else {
			// Keep the accounting exact if the response was shorter than the read reservation.
			if reserveErr := gate.reserve(ctx, int64(len(data))-tracked.reserved, exempt); reserveErr != nil {
				return nil, reserveErr
			}
		}
		tracked.reserved = int64(len(data))
	}
	return data, nil
}

type dashMPD struct {
	Type                      string       `xml:"type,attr"`
	MediaPresentationDuration string       `xml:"mediaPresentationDuration,attr"`
	BaseURL                   string       `xml:"BaseURL"`
	Periods                   []dashPeriod `xml:"Period"`
}

type dashPeriod struct {
	Duration       string              `xml:"duration,attr"`
	BaseURL        string              `xml:"BaseURL"`
	AdaptationSets []dashAdaptationSet `xml:"AdaptationSet"`
}

type dashAudioChannelConfig struct {
	Value string `xml:"value,attr"`
}

type dashAdaptationSet struct {
	MimeType        string                   `xml:"mimeType,attr"`
	ContentType     string                   `xml:"contentType,attr"`
	FrameRate       string                   `xml:"frameRate,attr"`
	BaseURL         string                   `xml:"BaseURL"`
	AudioChannels   []dashAudioChannelConfig `xml:"AudioChannelConfiguration"`
	SegmentTemplate *dashSegmentTemplate     `xml:"SegmentTemplate"`
	Representations []dashRepresentation     `xml:"Representation"`
}

type dashRepresentation struct {
	ID              string                   `xml:"id,attr"`
	MimeType        string                   `xml:"mimeType,attr"`
	Codecs          string                   `xml:"codecs,attr"`
	Width           int                      `xml:"width,attr"`
	Height          int                      `xml:"height,attr"`
	Bandwidth       int64                    `xml:"bandwidth,attr"`
	FrameRate       string                   `xml:"frameRate,attr"`
	AudioSampleRate string                   `xml:"audioSamplingRate,attr"`
	AudioChannels   []dashAudioChannelConfig `xml:"AudioChannelConfiguration"`
	BaseURL         string                   `xml:"BaseURL"`
	SegmentList     *dashSegmentList         `xml:"SegmentList"`
	SegmentTemplate *dashSegmentTemplate     `xml:"SegmentTemplate"`
}

type dashSegmentList struct {
	Initialization *dashInitialization `xml:"Initialization"`
	SegmentURLs    []dashSegmentURL    `xml:"SegmentURL"`
}

type dashInitialization struct {
	SourceURL string `xml:"sourceURL,attr"`
}

type dashSegmentURL struct {
	Media string `xml:"media,attr"`
}

type dashSegmentTemplate struct {
	Initialization  string               `xml:"initialization,attr"`
	Media           string               `xml:"media,attr"`
	Timescale       int64                `xml:"timescale,attr"`
	Duration        int64                `xml:"duration,attr"`
	StartNumber     int64                `xml:"startNumber,attr"`
	SegmentTimeline *dashSegmentTimeline `xml:"SegmentTimeline"`
}

type dashSegmentTimeline struct {
	Entries []dashTimelineS `xml:"S"`
}

type dashTimelineS struct {
	T int64 `xml:"t,attr"`
	D int64 `xml:"d,attr"`
	R int64 `xml:"r,attr"`
}

type dashResolvedTrack struct {
	mimeType      string
	codecs        string
	width         int
	height        int
	bandwidth     int64
	frameRate     float64
	sampleRate    string
	audioChannels int
	segments      []manifestSegment
}

// parseISODurationSeconds parses ISO 8601 durations such as PT1H2M3.5S.
func parseISODurationSeconds(raw string) float64 {
	raw = strings.TrimSpace(raw)
	if !strings.HasPrefix(raw, "PT") {
		return 0
	}
	s := raw[2:]
	var total float64
	for len(s) > 0 {
		i := 0
		for i < len(s) && ((s[i] >= '0' && s[i] <= '9') || s[i] == '.') {
			i++
		}
		if i == 0 || i >= len(s) {
			break
		}
		val, err := strconv.ParseFloat(s[:i], 64)
		if err != nil || val < 0 {
			return 0
		}
		switch s[i] {
		case 'H':
			total += val * 3600
		case 'M':
			total += val * 60
		case 'S':
			total += val
		default:
			return 0
		}
		s = s[i+1:]
	}
	return total
}

func formatDASHInt(value int64, formatTag string) string {
	if formatTag == "" {
		return strconv.FormatInt(value, 10)
	}
	// ISO/IEC 23009-1 allows %0[width][d|x|X|u] (e.g. %05d).
	if len(formatTag) < 2 || formatTag[0] != '%' {
		return strconv.FormatInt(value, 10)
	}
	verb := formatTag[len(formatTag)-1]
	widthSpec := formatTag[1 : len(formatTag)-1]
	zeroPad := false
	if strings.HasPrefix(widthSpec, "0") {
		zeroPad = true
		widthSpec = widthSpec[1:]
	}
	width := 0
	if widthSpec != "" {
		parsed, err := strconv.Atoi(widthSpec)
		if err != nil || parsed < 0 || parsed > 32 {
			return strconv.FormatInt(value, 10)
		}
		width = parsed
	}
	var goVerb string
	switch verb {
	case 'd', 'u':
		goVerb = "d"
	case 'x':
		goVerb = "x"
	case 'X':
		goVerb = "X"
	default:
		return strconv.FormatInt(value, 10)
	}
	if width > 0 {
		if zeroPad {
			return fmt.Sprintf("%0*"+goVerb, width, value)
		}
		return fmt.Sprintf("%*"+goVerb, width, value)
	}
	return fmt.Sprintf("%"+goVerb, value)
}

func expandDASHTemplate(template, repID string, bandwidth, number, timestamp int64) string {
	if !strings.Contains(template, "$") {
		return template
	}
	var out strings.Builder
	out.Grow(len(template) + 16)
	for i := 0; i < len(template); {
		dollar := strings.IndexByte(template[i:], '$')
		if dollar < 0 {
			out.WriteString(template[i:])
			break
		}
		out.WriteString(template[i : i+dollar])
		i += dollar + 1
		end := strings.IndexByte(template[i:], '$')
		if end < 0 {
			out.WriteByte('$')
			out.WriteString(template[i:])
			break
		}
		token := template[i : i+end]
		i += end + 1
		if token == "" {
			out.WriteByte('$')
			continue
		}
		name, formatTag := token, ""
		if pct := strings.IndexByte(token, '%'); pct > 0 {
			name = token[:pct]
			formatTag = token[pct:]
		}
		switch name {
		case "RepresentationID":
			out.WriteString(repID)
		case "Number":
			out.WriteString(formatDASHInt(number, formatTag))
		case "Time":
			out.WriteString(formatDASHInt(timestamp, formatTag))
		case "Bandwidth":
			out.WriteString(formatDASHInt(bandwidth, formatTag))
		default:
			out.WriteByte('$')
			out.WriteString(token)
			out.WriteByte('$')
		}
	}
	return out.String()
}

func resolveDASHTrackSegments(baseURL string, set dashAdaptationSet, rep dashRepresentation, durationSeconds float64) ([]manifestSegment, error) {
	effectiveBase := baseURL
	for _, segmentBase := range []string{set.BaseURL, rep.BaseURL} {
		if strings.TrimSpace(segmentBase) != "" {
			next, err := resolveManifestRef(effectiveBase, segmentBase)
			if err != nil {
				return nil, err
			}
			effectiveBase = next
		}
	}
	if rep.SegmentList != nil && len(rep.SegmentList.SegmentURLs) > 0 {
		if len(rep.SegmentList.SegmentURLs) > maxManifestSegments {
			return nil, errManifest
		}
		var segs []manifestSegment
		if rep.SegmentList.Initialization != nil && rep.SegmentList.Initialization.SourceURL != "" {
			initURL, err := resolveManifestRef(effectiveBase, rep.SegmentList.Initialization.SourceURL)
			if err != nil {
				return nil, err
			}
			segs = append(segs, manifestSegment{url: initURL, init: true})
		}
		mediaCount := 0
		for _, seg := range rep.SegmentList.SegmentURLs {
			if seg.Media == "" {
				continue
			}
			if mediaCount >= maxManifestSegments {
				return nil, errManifest
			}
			u, err := resolveManifestRef(effectiveBase, seg.Media)
			if err != nil {
				return nil, err
			}
			segs = append(segs, manifestSegment{url: u})
			mediaCount++
		}
		return segs, nil
	}
	tmpl := rep.SegmentTemplate
	if tmpl == nil {
		tmpl = set.SegmentTemplate
	}
	if tmpl != nil && tmpl.Media != "" && tmpl.SegmentTimeline != nil && len(tmpl.SegmentTimeline.Entries) > 0 {
		var segs []manifestSegment
		if tmpl.Initialization != "" {
			initRef := expandDASHTemplate(tmpl.Initialization, rep.ID, rep.Bandwidth, tmpl.StartNumber, 0)
			initURL, err := resolveManifestRef(effectiveBase, initRef)
			if err != nil {
				return nil, err
			}
			segs = append(segs, manifestSegment{url: initURL, init: true})
		}
		initCount := len(segs)
		num := tmpl.StartNumber
		if num <= 0 {
			num = 1
		}
		var curTime int64
		for _, entry := range tmpl.SegmentTimeline.Entries {
			if entry.T > 0 {
				curTime = entry.T
			}
			repeats := entry.R
			if repeats < 0 || repeats > maxManifestSegments {
				return nil, errManifest
			}
			for r := int64(0); r <= repeats; r++ {
				if len(segs)-initCount >= maxManifestSegments {
					return nil, errManifest
				}
				ref := expandDASHTemplate(tmpl.Media, rep.ID, rep.Bandwidth, num, curTime)
				u, err := resolveManifestRef(effectiveBase, ref)
				if err != nil {
					return nil, err
				}
				segs = append(segs, manifestSegment{url: u})
				num++
				curTime += entry.D
			}
		}
		return segs, nil
	}
	if tmpl != nil && tmpl.Media != "" && tmpl.Duration > 0 && durationSeconds > 0 {
		timescale := tmpl.Timescale
		if timescale <= 0 {
			timescale = 1
		}
		segDurationSec := float64(tmpl.Duration) / float64(timescale)
		if segDurationSec <= 0 {
			return nil, errManifest
		}
		count := int(durationSeconds/segDurationSec + 0.999999)
		if count <= 0 || count > maxManifestSegments {
			return nil, errManifest
		}
		var segs []manifestSegment
		if tmpl.Initialization != "" {
			initRef := expandDASHTemplate(tmpl.Initialization, rep.ID, rep.Bandwidth, tmpl.StartNumber, 0)
			initURL, err := resolveManifestRef(effectiveBase, initRef)
			if err != nil {
				return nil, err
			}
			segs = append(segs, manifestSegment{url: initURL, init: true})
		}
		initCount := len(segs)
		num := tmpl.StartNumber
		if num <= 0 {
			num = 1
		}
		for i := 0; i < count; i++ {
			if len(segs)-initCount >= maxManifestSegments {
				return nil, errManifest
			}
			ref := expandDASHTemplate(tmpl.Media, rep.ID, rep.Bandwidth, num+int64(i), int64(i)*tmpl.Duration)
			u, err := resolveManifestRef(effectiveBase, ref)
			if err != nil {
				return nil, err
			}
			segs = append(segs, manifestSegment{url: u})
		}
		return segs, nil
	}
	if strings.TrimSpace(rep.BaseURL) != "" {
		return []manifestSegment{{url: effectiveBase}}, nil
	}
	return nil, errManifest
}

func vTrackAudioChannels(track *dashResolvedTrack) int {
	if track != nil && track.audioChannels > 0 {
		return track.audioChannels
	}
	return 2
}

func dashAudioChannels(set dashAdaptationSet, rep dashRepresentation) int {
	for _, cfg := range append(rep.AudioChannels, set.AudioChannels...) {
		if ch, err := strconv.Atoi(strings.TrimSpace(cfg.Value)); err == nil && ch > 0 {
			return ch
		}
	}
	return 2
}

func betterDASHVideo(candidate, current *dashResolvedTrack) bool {
	if current == nil {
		return true
	}
	ch, curh := min(candidate.width, candidate.height), min(current.width, current.height)
	if ch != curh {
		return ch > curh
	}
	cfps, curfps := roundedManifestFPS(candidate.frameRate), roundedManifestFPS(current.frameRate)
	if cfps != curfps {
		return cfps > curfps
	}
	return candidate.bandwidth > current.bandwidth
}

func parseDASHManifest(baseURL string, data []byte, maxHeight int) (videoTrack, audioTrack *dashResolvedTrack, err error) {
	return parseDASHManifestForStrategy(baseURL, data, maxHeight, "best")
}

func parseDASHManifestForStrategy(baseURL string, data []byte, maxHeight int, strategy string) (videoTrack, audioTrack *dashResolvedTrack, err error) {
	if strategy == "" {
		strategy = "best"
	}
	var mpd dashMPD
	if err := xml.Unmarshal(data, &mpd); err != nil {
		return nil, nil, errManifest
	}
	if strings.EqualFold(mpd.Type, "dynamic") {
		return nil, nil, errManifest
	}
	mpdDuration := parseISODurationSeconds(mpd.MediaPresentationDuration)
	mpdBase := baseURL
	if strings.TrimSpace(mpd.BaseURL) != "" {
		if resolved, rErr := resolveManifestRef(mpdBase, mpd.BaseURL); rErr == nil {
			mpdBase = resolved
		}
	}
	var preferredVideo *dashResolvedTrack
	var compatVideo, compatAudio *dashResolvedTrack
	for _, period := range mpd.Periods {
		periodDuration := parseISODurationSeconds(period.Duration)
		if periodDuration <= 0 {
			periodDuration = mpdDuration
		}
		periodBase := mpdBase
		if strings.TrimSpace(period.BaseURL) != "" {
			if resolved, rErr := resolveManifestRef(periodBase, period.BaseURL); rErr == nil {
				periodBase = resolved
			}
		}
		for _, set := range period.AdaptationSets {
			for _, rep := range set.Representations {
				mimeType := rep.MimeType
				if mimeType == "" {
					mimeType = set.MimeType
				}
				segs, uErr := resolveDASHTrackSegments(periodBase, set, rep, periodDuration)
				if uErr != nil || len(segs) == 0 {
					continue
				}
				fpsRaw := rep.FrameRate
				if fpsRaw == "" {
					fpsRaw = set.FrameRate
				}
				candidate := &dashResolvedTrack{
					mimeType: mimeType, codecs: rep.Codecs, width: rep.Width, height: rep.Height,
					bandwidth: rep.Bandwidth, frameRate: parseManifestFrameRate(fpsRaw),
					sampleRate: rep.AudioSampleRate, audioChannels: dashAudioChannels(set, rep), segments: segs,
				}
				isVideo := strings.HasPrefix(mimeType, "video/") || set.ContentType == "video"
				isAudio := strings.HasPrefix(mimeType, "audio/") || set.ContentType == "audio"
				if isVideo && rep.Width > 0 && rep.Height > 0 {
					qHeight := min(rep.Width, rep.Height)
					if maxHeight > 0 && qHeight > maxHeight {
						continue
					}
					if betterDASHVideo(candidate, videoTrack) {
						videoTrack = candidate
					}
					family := codecFamily(candidate.codecs)
					if mimeType == "video/mp4" && family == "h264" && betterDASHVideo(candidate, compatVideo) {
						compatVideo = candidate
					}
					if (strategy == "vp9" && family == "vp9") || (strategy == "av1" && family == "av1") {
						if betterDASHVideo(candidate, preferredVideo) {
							preferredVideo = candidate
						}
					}
				} else if isAudio {
					if audioTrack == nil || rep.Bandwidth > audioTrack.bandwidth {
						audioTrack = candidate
					}
					if mimeType == "audio/mp4" && codecFamily(candidate.codecs) == "aac" &&
						(compatAudio == nil || rep.Bandwidth > compatAudio.bandwidth) {
						compatAudio = candidate
					}
				}
			}
		}
	}
	if strategy == "compatibility" {
		if compatVideo == nil || compatAudio == nil {
			return nil, nil, errCombined
		}
		return compatVideo, compatAudio, nil
	}
	if preferredVideo != nil {
		videoTrack = preferredVideo
	}
	if videoTrack == nil || audioTrack == nil {
		return nil, nil, errManifest
	}
	return videoTrack, audioTrack, nil
}

func parseDASHManifestAudioOnly(baseURL string, data []byte, mp3Target bool) (*dashResolvedTrack, error) {
	var mpd dashMPD
	if err := xml.Unmarshal(data, &mpd); err != nil {
		return nil, errManifest
	}
	if strings.EqualFold(mpd.Type, "dynamic") {
		return nil, errManifest
	}
	mpdDuration := parseISODurationSeconds(mpd.MediaPresentationDuration)
	mpdBase := baseURL
	if strings.TrimSpace(mpd.BaseURL) != "" {
		if resolved, rErr := resolveManifestRef(mpdBase, mpd.BaseURL); rErr == nil {
			mpdBase = resolved
		}
	}
	var stereoAAC, anyAAC, anyAudio *dashResolvedTrack
	for _, period := range mpd.Periods {
		periodDuration := parseISODurationSeconds(period.Duration)
		if periodDuration <= 0 {
			periodDuration = mpdDuration
		}
		periodBase := mpdBase
		if strings.TrimSpace(period.BaseURL) != "" {
			if resolved, rErr := resolveManifestRef(periodBase, period.BaseURL); rErr == nil {
				periodBase = resolved
			}
		}
		for _, set := range period.AdaptationSets {
			for _, rep := range set.Representations {
				mimeType := rep.MimeType
				if mimeType == "" {
					mimeType = set.MimeType
				}
				if !strings.HasPrefix(mimeType, "audio/") && set.ContentType != "audio" {
					continue
				}
				segs, uErr := resolveDASHTrackSegments(periodBase, set, rep, periodDuration)
				if uErr != nil || len(segs) == 0 {
					continue
				}
				candidate := &dashResolvedTrack{
					mimeType: mimeType, codecs: rep.Codecs, bandwidth: rep.Bandwidth,
					sampleRate: rep.AudioSampleRate, audioChannels: dashAudioChannels(set, rep), segments: segs,
				}
				family := codecFamily(candidate.codecs)
				if mimeType == "audio/mp4" && family == "aac" {
					if candidate.audioChannels <= 2 && (stereoAAC == nil || candidate.bandwidth > stereoAAC.bandwidth) {
						stereoAAC = candidate
					}
					if anyAAC == nil || candidate.bandwidth > anyAAC.bandwidth {
						anyAAC = candidate
					}
				}
				if anyAudio == nil || candidate.bandwidth > anyAudio.bandwidth {
					anyAudio = candidate
				}
			}
		}
	}
	if stereoAAC != nil {
		return stereoAAC, nil
	}
	if mp3Target {
		return nil, errNoAudio
	}
	if anyAAC != nil {
		return anyAAC, nil
	}
	if anyAudio != nil {
		return anyAudio, nil
	}
	return nil, errNoAudio
}

// transferManifestAudio downloads standalone audio from a VOD DASH or HLS
// manifest when direct audio formats are absent, converting to MP3 if requested.
func (s *server) transferManifestAudio(ctx context.Context, j *jobState, video *youtube.Video, queueIndex, outputIndex int, budget int64) (result mediaFile, err error) {
	mp3Target := j.AudioFormat == "mp3"
	var audioSegs []manifestSegment
	var outMime, ext, codecName string

	var dashErr, hlsErr error
	if video.DASHManifestURL != "" {
		data, fetchErr := s.fetchManifestBytes(ctx, video.DASHManifestURL)
		if fetchErr != nil {
			dashErr = fetchErr
		} else if track, parseErr := parseDASHManifestAudioOnly(video.DASHManifestURL, data, mp3Target); parseErr != nil {
			dashErr = parseErr
		} else {
			audioSegs = track.segments
			codecName = codecFamily(track.codecs)
			if track.mimeType == "audio/webm" {
				ext, outMime = "webm", "audio/webm"
			} else {
				ext, outMime = "m4a", "audio/mp4"
			}
		}
	}
	if len(audioSegs) == 0 && video.HLSManifestURL != "" && (dashErr == nil || manifestFallbackAllowed(ctx, dashErr)) {
		if masterBytes, fetchErr := s.fetchManifestBytes(ctx, video.HLSManifestURL); fetchErr != nil {
			hlsErr = fetchErr
		} else if _, audioGroups, parseErr := parseHLSMaster(video.HLSManifestURL, masterBytes); parseErr != nil {
			hlsErr = parseErr
		} else {
			for _, audioURI := range audioGroups {
				audioBytes, audioErr := s.fetchManifestBytes(ctx, audioURI)
				if audioErr != nil {
					hlsErr = audioErr
					continue
				}
				playlist, playlistErr := parseHLSMedia(audioURI, audioBytes)
				if playlistErr != nil {
					hlsErr = playlistErr
					continue
				}
				if !playlist.endList || playlist.encrypted || len(playlist.segments) == 0 || playlist.init == nil {
					continue
				}
				audioSegs = append(audioSegs, *playlist.init)
				audioSegs = append(audioSegs, playlist.segments...)
				ext, outMime, codecName = "m4a", "audio/mp4", "aac"
				break
			}
		}
	}
	if len(audioSegs) == 0 {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		if dashErr != nil {
			return result, dashErr
		}
		if hlsErr != nil {
			return result, hlsErr
		}
		return result, errNoAudio
	}

	if !mp3Target {
		result = mediaFile{
			ID: randomID(16), Name: fmt.Sprintf("%06d-%s.%s", outputIndex, video.ID, ext),
			MimeType: outMime, MediaType: "audio", naming: namingValues{Codec: codecName},
		}
		applyVideoMetadata(&result, video)
		result.Category = j.Category
		result.ManagedAvailable = true
		finishThumbnail := s.startAudioThumbnail(ctx, j, &result)
		defer func() { finishThumbnail(err) }()
		path := filepath.Join(j.dir, result.Name)
		part := path + ".part"
		defer func() { _ = os.Remove(part) }()
		size, dlErr := s.downloadManifestSegments(ctx, audioSegs, part, budget, func(n int64) {
			s.updateProgress(j, queueIndex, n, 0)
		})
		if dlErr != nil {
			return result, dlErr
		}
		if durableRename(part, path) != nil {
			return result, errStorage
		}
		result.Size = size
		return result, nil
	}

	if outMime != "audio/mp4" {
		return result, errNoAudio
	}
	result = mediaFile{
		ID: randomID(16), Name: fmt.Sprintf("%06d-%s.mp3", outputIndex, video.ID),
		MimeType: "audio/mpeg", MediaType: "audio", naming: namingValues{Codec: "mp3"},
	}
	applyVideoMetadata(&result, video)
	result.Category = j.Category
	result.ManagedAvailable = true
	finishThumbnail := s.startAudioThumbnail(ctx, j, &result)
	defer func() { finishThumbnail(err) }()
	finalPath := filepath.Join(j.dir, result.Name)
	sourcePath := filepath.Join(j.dir, fmt.Sprintf("%06d-%s.source.m4a", outputIndex, video.ID))
	outputPart := finalPath + ".part"
	defer func() {
		_ = os.Remove(sourcePath)
		_ = os.Remove(outputPart)
	}()
	sourceSize, dlErr := s.downloadManifestSegments(ctx, audioSegs, sourcePath, budget, func(n int64) {
		s.updateProgress(j, queueIndex, n, 0)
	})
	if dlErr != nil {
		return result, dlErr
	}
	outputBudget := budget - sourceSize
	if outputBudget <= 0 {
		return result, errLimit
	}
	s.setProcessing(j, queueIndex, true)
	defer s.setProcessing(j, queueIndex, false)
	if !s.beginConversion(ctx, j, queueIndex) {
		return result, ctx.Err()
	}
	defer s.endConversion()
	output, openErr := os.OpenFile(outputPart, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if openErr != nil {
		return result, errStorage
	}
	source, openErr := os.Open(sourcePath)
	if openErr != nil {
		_ = output.Close()
		return result, errStorage
	}
	finishThumbnail(nil)
	tag, tagErr := buildID3v23Tag(mp3MetadataFor(j, result, video.ID, outputIndex))
	if tagErr != nil {
		tag = nil
	}
	outputSize, convertErr := convertAACToMP3Tagged(ctx, source, output, j.AudioBitrate, outputBudget, tag, func(written int64) {
		s.updateProgress(j, queueIndex, sourceSize+written, 0)
	})
	sourceCloseErr := source.Close()
	outputSyncErr := output.Sync()
	outputCloseErr := output.Close()
	if convertErr != nil {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		return result, convertErr
	}
	if sourceCloseErr != nil || outputSyncErr != nil || outputCloseErr != nil {
		return result, errStorage
	}
	if outputSize <= 0 {
		return result, errLength
	}
	if durableRename(outputPart, finalPath) != nil {
		return result, errStorage
	}
	result.Size = outputSize
	return result, nil
}

// manifestFallbackAllowed reports whether a DASH failure is a format or
// delivery problem that another manifest protocol may solve. Storage, quota,
// length, and cancellation failures must be returned without retrying.
func manifestFallbackAllowed(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, errStorage) || errors.Is(err, errLimit) ||
		errors.Is(err, errLength) || errors.Is(err, errItemReservation) {
		return false
	}
	return true
}

// transferManifest handles VOD HLS (M3U8) and DASH (MPD) manifest-only videos.
func (s *server) transferManifest(ctx context.Context, j *jobState, video *youtube.Video, queueIndex, outputIndex int, budget int64) (result mediaFile, err error) {
	maxHeight := 0
	if j.Quality != "best" {
		maxHeight, _ = strconv.Atoi(j.Quality)
	}
	if video.DASHManifestURL != "" {
		file, dashErr := s.transferDASHManifest(ctx, j, video, maxHeight, queueIndex, outputIndex, budget)
		if dashErr == nil {
			return file, nil
		}
		if video.HLSManifestURL == "" || !manifestFallbackAllowed(ctx, dashErr) {
			return result, dashErr
		}
	}
	if video.HLSManifestURL != "" {
		return s.transferHLSManifest(ctx, j, video, maxHeight, queueIndex, outputIndex, budget)
	}
	return result, errManifest
}

func (s *server) transferDASHManifest(ctx context.Context, j *jobState, video *youtube.Video, maxHeight, queueIndex, outputIndex int, budget int64) (result mediaFile, err error) {
	data, err := s.fetchManifestBytes(ctx, video.DASHManifestURL)
	if err != nil {
		return result, err
	}
	vTrack, aTrack, err := parseDASHManifestForStrategy(video.DASHManifestURL, data, maxHeight, j.VideoStrategy)
	if err != nil {
		return result, err
	}
	ext, outMime := "mkv", "video/x-matroska"
	if vTrack.mimeType == "video/mp4" && aTrack.mimeType == "audio/mp4" && codecFamily(vTrack.codecs) == "h264" && codecFamily(aTrack.codecs) == "aac" {
		ext, outMime = "mp4", "video/mp4"
	} else if vTrack.mimeType == "video/webm" && aTrack.mimeType == "audio/webm" {
		ext, outMime = "webm", "video/webm"
	}
	naming := namingValues{Codec: codecFamily(vTrack.codecs)}
	if fps := roundedManifestFPS(vTrack.frameRate); fps > 0 {
		naming.FPS = strconv.Itoa(fps)
	}
	if qh := min(vTrack.width, vTrack.height); qh > 0 {
		naming.Resolution = fmt.Sprintf("%dp", qh)
	}
	result = mediaFile{
		ID: randomID(16), Name: fmt.Sprintf("%06d-%s.%s", outputIndex, video.ID, ext),
		Height: vTrack.height, MimeType: outMime,
		naming: naming,
	}
	applyVideoMetadata(&result, video)
	finishThumbnail := s.startAudioThumbnail(ctx, j, &result)
	defer func() { finishThumbnail(err) }()
	path := filepath.Join(j.dir, result.Name)
	videoPart := path + ".video.part"
	audioPart := path + ".audio.part"
	outputPart := path + ".part"
	defer func() {
		_ = os.Remove(videoPart)
		_ = os.Remove(audioPart)
		_ = os.Remove(outputPart)
	}()

	pairCtx, cancelPair := context.WithCancel(ctx)
	defer cancelPair()
	sharedBudget := newManifestBudget(budget)
	var vBytes, aBytes atomic.Int64
	var vErr, aErr error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, vErr = s.downloadManifestSegmentsWithBudget(pairCtx, vTrack.segments, videoPart, sharedBudget, func(n int64) {
			vBytes.Store(n)
			s.updateProgress(j, queueIndex, vBytes.Load()+aBytes.Load(), 0)
		})
		if vErr != nil {
			cancelPair()
		}
	}()
	go func() {
		defer wg.Done()
		_, aErr = s.downloadManifestSegmentsWithBudget(pairCtx, aTrack.segments, audioPart, sharedBudget, func(n int64) {
			aBytes.Store(n)
			s.updateProgress(j, queueIndex, vBytes.Load()+aBytes.Load(), 0)
		})
		if aErr != nil {
			cancelPair()
		}
	}()
	wg.Wait()
	if vErr != nil {
		return result, vErr
	}
	if aErr != nil {
		return result, aErr
	}
	s.setProcessing(j, queueIndex, true)
	defer s.setProcessing(j, queueIndex, false)
	if !s.beginConversion(ctx, j, queueIndex) {
		return result, ctx.Err()
	}
	defer s.endConversion()
	finishThumbnail(nil)
	cuesReserve := webMMetadataCuesReserve(j, result, video.ID)
	switch outMime {
	case "video/mp4":
		err = muxMP4(ctx, videoPart, audioPart, outputPart,
			&youtube.Format{Width: vTrack.width, Height: vTrack.height},
			&youtube.Format{AudioChannels: vTrackAudioChannels(aTrack), AudioSampleRate: aTrack.sampleRate})
	case "video/webm":
		err = muxWebMForDimensionsWithReserve(ctx, videoPart, audioPart, outputPart, vTrack.width, vTrack.height, cuesReserve)
	default:
		err = muxMKVForDimensionsWithReserve(ctx, videoPart, audioPart, outputPart, vTrack.mimeType, aTrack.mimeType, vTrack.width, vTrack.height, cuesReserve)
	}
	if err != nil {
		return result, errMux
	}
	info, statErr := os.Stat(outputPart)
	if statErr != nil || info.Size() <= 0 {
		return result, errLength
	}
	if durableRename(outputPart, path) != nil {
		return result, errStorage
	}
	result.Size = info.Size()
	return result, nil
}

func betterHLSVariant(candidate, current hlsVariant) bool {
	qHeight := candidate.height
	if candidate.width > 0 && candidate.height > 0 {
		qHeight = min(candidate.width, candidate.height)
	}
	curHeight := current.height
	if current.width > 0 && current.height > 0 {
		curHeight = min(current.width, current.height)
	}
	if qHeight != curHeight {
		return qHeight > curHeight
	}
	cfps, curfps := roundedManifestFPS(candidate.frameRate), roundedManifestFPS(current.frameRate)
	if cfps != curfps {
		return cfps > curfps
	}
	return candidate.bandwidth > current.bandwidth
}

func (s *server) transferHLSManifest(ctx context.Context, j *jobState, video *youtube.Video, maxHeight, queueIndex, outputIndex int, budget int64) (result mediaFile, err error) {
	masterBytes, err := s.fetchManifestBytes(ctx, video.HLSManifestURL)
	if err != nil {
		return result, err
	}
	variants, audioGroups, err := parseHLSMaster(video.HLSManifestURL, masterBytes)
	if err != nil {
		return result, err
	}
	var selected hlsVariant
	mediaURL := video.HLSManifestURL
	mediaBytes := masterBytes
	strategy := j.VideoStrategy
	if strategy == "" {
		strategy = "best"
	}
	if len(variants) > 0 {
		var bestAny, bestPreferred hlsVariant
		foundAny, foundPreferred := false, false
		for _, v := range variants {
			qHeight := v.height
			if v.width > 0 && v.height > 0 {
				qHeight = min(v.width, v.height)
			}
			if maxHeight > 0 && qHeight > maxHeight {
				continue
			}
			family := codecFamily(v.codecs)
			if strategy == "compatibility" {
				if v.codecs != "" && family != "h264" {
					continue
				}
			}
			if !foundAny || betterHLSVariant(v, bestAny) {
				bestAny = v
				foundAny = true
			}
			if (strategy == "vp9" && family == "vp9") || (strategy == "av1" && family == "av1") {
				if !foundPreferred || betterHLSVariant(v, bestPreferred) {
					bestPreferred = v
					foundPreferred = true
				}
			}
		}
		if foundPreferred {
			selected = bestPreferred
		} else if foundAny {
			selected = bestAny
		} else {
			return result, errCombined
		}
		mediaURL = selected.uri
		mediaBytes, err = s.fetchManifestBytes(ctx, mediaURL)
		if err != nil {
			return result, err
		}
	}
	videoPlaylist, err := parseHLSMedia(mediaURL, mediaBytes)
	if err != nil {
		return result, err
	}
	if !videoPlaylist.endList || videoPlaylist.encrypted || len(videoPlaylist.segments) == 0 {
		return result, errManifest
	}
	videoSegs := make([]manifestSegment, 0, len(videoPlaylist.segments)+1)
	if videoPlaylist.init != nil {
		videoSegs = append(videoSegs, *videoPlaylist.init)
	}
	videoSegs = append(videoSegs, videoPlaylist.segments...)

	var audioSegs []manifestSegment
	var audioHasInit bool
	if audioURI := audioGroups[selected.audioID]; audioURI != "" {
		audioBytes, audioErr := s.fetchManifestBytes(ctx, audioURI)
		if audioErr != nil {
			return result, audioErr
		}
		audioPlaylist, err := parseHLSMedia(audioURI, audioBytes)
		if err != nil {
			return result, err
		}
		if !audioPlaylist.endList || audioPlaylist.encrypted || len(audioPlaylist.segments) == 0 {
			return result, errManifest
		}
		if audioPlaylist.init != nil {
			audioHasInit = true
			audioSegs = append(audioSegs, *audioPlaylist.init)
		}
		audioSegs = append(audioSegs, audioPlaylist.segments...)
	}

	hlsNaming := namingValues{Codec: codecFamily(selected.codecs)}
	if fps := roundedManifestFPS(selected.frameRate); fps > 0 {
		hlsNaming.FPS = strconv.Itoa(fps)
	}
	if selected.width > 0 && selected.height > 0 {
		hlsNaming.Resolution = fmt.Sprintf("%dp", min(selected.width, selected.height))
	}

	if len(audioSegs) == 0 {
		// Single muxed HLS stream: fMP4 when #EXT-X-MAP is present, or standard
		// MPEG-TS (.ts) otherwise.
		ext, outMime := "mp4", "video/mp4"
		if videoPlaylist.init == nil {
			ext, outMime = "ts", "video/mp2t"
		}
		result = mediaFile{
			ID: randomID(16), Name: fmt.Sprintf("%06d-%s.%s", outputIndex, video.ID, ext),
			Height: selected.height, MimeType: outMime,
			naming: hlsNaming,
		}
		applyVideoMetadata(&result, video)
		finishThumbnail := s.startAudioThumbnail(ctx, j, &result)
		defer func() { finishThumbnail(err) }()
		path := filepath.Join(j.dir, result.Name)
		part := path + ".part"
		defer func() { _ = os.Remove(part) }()
		size, dlErr := s.downloadManifestSegments(ctx, videoSegs, part, budget, func(n int64) {
			s.updateProgress(j, queueIndex, n, 0)
		})
		if dlErr != nil {
			return result, dlErr
		}
		if durableRename(part, path) != nil {
			return result, errStorage
		}
		result.Size = size
		return result, nil
	}
	if videoPlaylist.init == nil || !audioHasInit {
		return result, errManifest
	}

	hlsAudioIsAAC := !strings.Contains(strings.ToLower(selected.codecs), "opus") &&
		!strings.Contains(strings.ToLower(selected.codecs), "ec-3") &&
		!strings.Contains(strings.ToLower(selected.codecs), "ac-3")
	ext, outMime := "mkv", "video/x-matroska"
	if codecFamily(selected.codecs) == "h264" && hlsAudioIsAAC {
		ext, outMime = "mp4", "video/mp4"
	} else if strategy == "compatibility" {
		return result, errCombined
	}
	result = mediaFile{
		ID: randomID(16), Name: fmt.Sprintf("%06d-%s.%s", outputIndex, video.ID, ext),
		Height: selected.height, MimeType: outMime,
		naming: hlsNaming,
	}
	applyVideoMetadata(&result, video)
	finishThumbnail := s.startAudioThumbnail(ctx, j, &result)
	defer func() { finishThumbnail(err) }()
	path := filepath.Join(j.dir, result.Name)
	videoPart := path + ".video.part"
	audioPart := path + ".audio.part"
	outputPart := path + ".part"
	defer func() {
		_ = os.Remove(videoPart)
		_ = os.Remove(audioPart)
		_ = os.Remove(outputPart)
	}()

	pairCtx, cancelPair := context.WithCancel(ctx)
	defer cancelPair()
	sharedBudget := newManifestBudget(budget)
	var vBytes, aBytes atomic.Int64
	var vErr, aErr error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, vErr = s.downloadManifestSegmentsWithBudget(pairCtx, videoSegs, videoPart, sharedBudget, func(n int64) {
			vBytes.Store(n)
			s.updateProgress(j, queueIndex, vBytes.Load()+aBytes.Load(), 0)
		})
		if vErr != nil {
			cancelPair()
		}
	}()
	go func() {
		defer wg.Done()
		_, aErr = s.downloadManifestSegmentsWithBudget(pairCtx, audioSegs, audioPart, sharedBudget, func(n int64) {
			aBytes.Store(n)
			s.updateProgress(j, queueIndex, vBytes.Load()+aBytes.Load(), 0)
		})
		if aErr != nil {
			cancelPair()
		}
	}()
	wg.Wait()
	if vErr != nil {
		return result, vErr
	}
	if aErr != nil {
		return result, aErr
	}
	s.setProcessing(j, queueIndex, true)
	defer s.setProcessing(j, queueIndex, false)
	if !s.beginConversion(ctx, j, queueIndex) {
		return result, ctx.Err()
	}
	defer s.endConversion()
	finishThumbnail(nil)
	cuesReserve := webMMetadataCuesReserve(j, result, video.ID)
	if outMime == "video/mp4" {
		err = muxMP4(ctx, videoPart, audioPart, outputPart,
			&youtube.Format{Width: selected.width, Height: selected.height},
			&youtube.Format{AudioChannels: 2})
		if err != nil && ctx.Err() == nil && strategy != "compatibility" {
			// If the HLS audio track turned out to be non-AAC (e.g. Opus/EC-3),
			// fall back cleanly to Matroska (.mkv) remuxing.
			_ = os.Remove(outputPart)
			outMime = "video/x-matroska"
			result.Name = fmt.Sprintf("%06d-%s.mkv", outputIndex, video.ID)
			result.MimeType = outMime
			path = filepath.Join(j.dir, result.Name)
			err = muxMKVForDimensionsWithReserve(ctx, videoPart, audioPart, outputPart, "video/mp4", "audio/mp4", selected.width, selected.height, cuesReserve)
		}
	} else {
		err = muxMKVForDimensionsWithReserve(ctx, videoPart, audioPart, outputPart, "video/mp4", "audio/mp4", selected.width, selected.height, cuesReserve)
	}
	if err != nil {
		return result, errMux
	}
	info, statErr := os.Stat(outputPart)
	if statErr != nil || info.Size() <= 0 {
		return result, errLength
	}
	if durableRename(outputPart, path) != nil {
		return result, errStorage
	}
	result.Size = info.Size()
	return result, nil
}
