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
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/kkdai/youtube/v2"
)

const (
	maxManifestBytes    = 8 << 20
	maxManifestSegments = 50000
)

type manifestSegment struct {
	url        string
	rangeStart int64
	rangeEnd   int64
	hasRange   bool
}

type hlsVariant struct {
	uri       string
	width     int
	height    int
	bandwidth int64
	codecs    string
	audioID   string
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

func parseHLSMaster(baseURL string, data []byte) ([]hlsVariant, map[string]string) {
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
			v := &hlsVariant{codecs: attrs["CODECS"], audioID: attrs["AUDIO"]}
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
	return variants, audioGroups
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
	end = start + length - 1
	return start, end, end + 1, true
}

func parseHLSMedia(baseURL string, data []byte) hlsMediaTrack {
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
					seg := manifestSegment{url: resolved}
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
	return track
}

func (s *server) fetchManifestBytes(ctx context.Context, rawURL string) ([]byte, error) {
	client := s.rangeHTTPClient
	if client == nil {
		client = pooledNativeHTTPClient(0)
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

// downloadManifestStreamFile streams a single un-ranged manifest track (such as
// a DASH SegmentBase URL) directly to disk with bounded memory instead of
// buffering the whole track in RAM under maxSABRPartBytes.
func (s *server) downloadManifestStreamFile(ctx context.Context, client *http.Client, seg manifestSegment, outputPath string, budget int64, progress func(int64)) (int64, error) {
	parsed, err := url.Parse(seg.url)
	if err != nil {
		return 0, errRead
	}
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
			defer release()
			req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, seg.url, nil)
			if reqErr != nil {
				return 0, errRead
			}
			req.Header.Set("User-Agent", youtube.WebClient.UserAgent)
			req.Header.Set("Accept-Encoding", "identity")
			resp, doErr := client.Do(req)
			if doErr != nil {
				if ctx.Err() != nil {
					return 0, ctx.Err()
				}
				return 0, errRead
			}
			defer resp.Body.Close()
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
			n, copyErr := copyStream(ctx, file, reader, budget, expected, func(total int64) {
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
				_ = file.Close()
				_ = os.Remove(outputPath)
				return n, errStorage
			}
			if closeErr := file.Close(); closeErr != nil {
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

// downloadManifestSegments fetches ordered segments in parallel using up to
// nativeRangeConcurrency workers with a bounded lookahead window so a slow
// segment cannot grow in-memory buffers without bound.
func (s *server) downloadManifestSegments(ctx context.Context, segments []manifestSegment, outputPath string, budget int64, progress func(int64)) (int64, error) {
	if len(segments) == 0 || len(segments) > maxManifestSegments {
		return 0, errManifest
	}
	client := s.rangeHTTPClient
	if client == nil {
		client = pooledNativeHTTPClient(0)
	}
	if len(segments) == 1 && !segments[0].hasRange {
		return s.downloadManifestStreamFile(ctx, client, segments[0], outputPath, budget, progress)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	type segResult struct {
		index int
		data  []byte
		err   error
	}
	workers := min(nativeRangeConcurrency, len(segments))
	windowSize := workers * 2
	window := make(chan struct{}, windowSize)
	results := make(chan segResult, windowSize)
	var nextIdx atomic.Int64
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
				var data []byte
				var segErr error
				for attempt := 0; attempt < adaptiveRangeAttempts; attempt++ {
					if attempt > 0 {
						if err := waitAdaptiveRangeRetry(ctx, attempt); err != nil {
							segErr = err
							break
						}
					}
					data, segErr = s.fetchManifestSegment(ctx, client, segments[idx])
					if segErr == nil || ctx.Err() != nil {
						break
					}
				}
				select {
				case results <- segResult{index: idx, data: data, err: segErr}:
				case <-ctx.Done():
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
	var written int64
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
			<-window
			if int64(len(chunk)) > budget-written {
				firstErr = errLimit
				cancel()
				break
			}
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
		_ = file.Close()
		_ = os.Remove(outputPath)
		return written, firstErr
	}
	if err := buffered.Flush(); err != nil {
		_ = file.Close()
		_ = os.Remove(outputPath)
		return written, errStorage
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		_ = os.Remove(outputPath)
		return written, errStorage
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(outputPath)
		return written, errStorage
	}
	if nextWrite != len(segments) || written == 0 {
		_ = os.Remove(outputPath)
		return written, errLength
	}
	return written, nil
}

func (s *server) fetchManifestSegment(ctx context.Context, client *http.Client, seg manifestSegment) ([]byte, error) {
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
	} else if resp.StatusCode != http.StatusOK {
		return nil, errRead
	}
	reader := s.bandwidthReader(ctx, newIdleDeadlineReader(resp.Body, transferIdleTimeout, func() { _ = resp.Body.Close() }))
	data, err := io.ReadAll(io.LimitReader(reader, maxSABRPartBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errRead
	}
	if len(data) == 0 || len(data) > maxSABRPartBytes {
		return nil, errRead
	}
	if seg.hasRange {
		expected := seg.rangeEnd - seg.rangeStart + 1
		if resp.StatusCode == http.StatusOK {
			if seg.rangeStart >= int64(len(data)) || seg.rangeEnd >= int64(len(data)) {
				return nil, errRead
			}
			data = append([]byte(nil), data[seg.rangeStart:seg.rangeEnd+1]...)
		} else if int64(len(data)) != expected {
			return nil, errRead
		}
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
		var segs []manifestSegment
		if rep.SegmentList.Initialization != nil && rep.SegmentList.Initialization.SourceURL != "" {
			initURL, err := resolveManifestRef(effectiveBase, rep.SegmentList.Initialization.SourceURL)
			if err != nil {
				return nil, err
			}
			segs = append(segs, manifestSegment{url: initURL})
		}
		for _, seg := range rep.SegmentList.SegmentURLs {
			if seg.Media == "" {
				continue
			}
			u, err := resolveManifestRef(effectiveBase, seg.Media)
			if err != nil {
				return nil, err
			}
			segs = append(segs, manifestSegment{url: u})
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
			segs = append(segs, manifestSegment{url: initURL})
		}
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
				if len(segs) >= maxManifestSegments {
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
			segs = append(segs, manifestSegment{url: initURL})
		}
		num := tmpl.StartNumber
		if num <= 0 {
			num = 1
		}
		for i := 0; i < count; i++ {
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

func parseDASHManifest(baseURL string, data []byte, maxHeight int) (videoTrack, audioTrack *dashResolvedTrack, err error) {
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
				candidate := &dashResolvedTrack{
					mimeType: mimeType, codecs: rep.Codecs, width: rep.Width, height: rep.Height,
					bandwidth: rep.Bandwidth, sampleRate: rep.AudioSampleRate,
					audioChannels: dashAudioChannels(set, rep), segments: segs,
				}
				isVideo := strings.HasPrefix(mimeType, "video/") || set.ContentType == "video"
				isAudio := strings.HasPrefix(mimeType, "audio/") || set.ContentType == "audio"
				if isVideo && rep.Width > 0 && rep.Height > 0 {
					qHeight := min(rep.Width, rep.Height)
					if maxHeight > 0 && qHeight > maxHeight {
						continue
					}
					if videoTrack == nil || qHeight > min(videoTrack.width, videoTrack.height) ||
						(qHeight == min(videoTrack.width, videoTrack.height) && rep.Bandwidth > videoTrack.bandwidth) {
						videoTrack = candidate
					}
				} else if isAudio {
					if audioTrack == nil || rep.Bandwidth > audioTrack.bandwidth {
						audioTrack = candidate
					}
				}
			}
		}
	}
	if videoTrack == nil || audioTrack == nil {
		return nil, nil, errManifest
	}
	return videoTrack, audioTrack, nil
}

// transferManifest handles VOD HLS (M3U8) and DASH (MPD) manifest-only videos.
func (s *server) transferManifest(ctx context.Context, j *jobState, video *youtube.Video, queueIndex, outputIndex int, budget int64) (result mediaFile, err error) {
	maxHeight := 0
	if j.Quality != "best" {
		maxHeight, _ = strconv.Atoi(j.Quality)
	}
	if video.DASHManifestURL != "" {
		if file, dashErr := s.transferDASHManifest(ctx, j, video, maxHeight, queueIndex, outputIndex, budget); dashErr == nil {
			return file, nil
		} else if video.HLSManifestURL == "" || ctx.Err() != nil {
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
	vTrack, aTrack, err := parseDASHManifest(video.DASHManifestURL, data, maxHeight)
	if err != nil {
		return result, err
	}
	ext, outMime := "mkv", "video/x-matroska"
	if vTrack.mimeType == "video/mp4" && aTrack.mimeType == "audio/mp4" && codecFamily(vTrack.codecs) == "h264" && codecFamily(aTrack.codecs) == "aac" {
		ext, outMime = "mp4", "video/mp4"
	} else if vTrack.mimeType == "video/webm" && aTrack.mimeType == "audio/webm" {
		ext, outMime = "webm", "video/webm"
	}
	result = mediaFile{
		ID: randomID(16), Name: fmt.Sprintf("%06d-%s.%s", outputIndex, video.ID, ext),
		Height: vTrack.height, MimeType: outMime,
		naming: namingValues{Codec: codecFamily(vTrack.codecs)},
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
	var vBytes, aBytes atomic.Int64
	var vErr, aErr error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, vErr = s.downloadManifestSegments(pairCtx, vTrack.segments, videoPart, budget, func(n int64) {
			vBytes.Store(n)
			s.updateProgress(j, queueIndex, vBytes.Load()+aBytes.Load(), 0)
		})
		if vErr != nil {
			cancelPair()
		}
	}()
	go func() {
		defer wg.Done()
		_, aErr = s.downloadManifestSegments(pairCtx, aTrack.segments, audioPart, budget, func(n int64) {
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
	switch outMime {
	case "video/mp4":
		err = muxMP4(ctx, videoPart, audioPart, outputPart,
			&youtube.Format{Width: vTrack.width, Height: vTrack.height},
			&youtube.Format{AudioChannels: vTrackAudioChannels(aTrack), AudioSampleRate: aTrack.sampleRate})
	case "video/webm":
		err = muxWebMForDimensions(ctx, videoPart, audioPart, outputPart, vTrack.width, vTrack.height)
	default:
		err = muxMKVForDimensions(ctx, videoPart, audioPart, outputPart, vTrack.mimeType, aTrack.mimeType, vTrack.width, vTrack.height)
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

func (s *server) transferHLSManifest(ctx context.Context, j *jobState, video *youtube.Video, maxHeight, queueIndex, outputIndex int, budget int64) (result mediaFile, err error) {
	masterBytes, err := s.fetchManifestBytes(ctx, video.HLSManifestURL)
	if err != nil {
		return result, err
	}
	variants, audioGroups := parseHLSMaster(video.HLSManifestURL, masterBytes)
	var selected hlsVariant
	mediaURL := video.HLSManifestURL
	mediaBytes := masterBytes
	if len(variants) > 0 {
		found := false
		for _, v := range variants {
			qHeight := v.height
			if v.width > 0 && v.height > 0 {
				qHeight = min(v.width, v.height)
			}
			if maxHeight > 0 && qHeight > maxHeight {
				continue
			}
			curHeight := selected.height
			if selected.width > 0 && selected.height > 0 {
				curHeight = min(selected.width, selected.height)
			}
			if !found || qHeight > curHeight || (qHeight == curHeight && v.bandwidth > selected.bandwidth) {
				selected = v
				found = true
			}
		}
		if !found {
			return result, errCombined
		}
		mediaURL = selected.uri
		mediaBytes, err = s.fetchManifestBytes(ctx, mediaURL)
		if err != nil {
			return result, err
		}
	}
	videoPlaylist := parseHLSMedia(mediaURL, mediaBytes)
	if !videoPlaylist.endList || videoPlaylist.encrypted || len(videoPlaylist.segments) == 0 {
		return result, errManifest
	}
	videoSegs := make([]manifestSegment, 0, len(videoPlaylist.segments)+1)
	if videoPlaylist.init != nil {
		videoSegs = append(videoSegs, *videoPlaylist.init)
	}
	videoSegs = append(videoSegs, videoPlaylist.segments...)

	var audioSegs []manifestSegment
	if audioURI := audioGroups[selected.audioID]; audioURI != "" {
		audioBytes, audioErr := s.fetchManifestBytes(ctx, audioURI)
		if audioErr != nil {
			return result, audioErr
		}
		audioPlaylist := parseHLSMedia(audioURI, audioBytes)
		if !audioPlaylist.endList || audioPlaylist.encrypted || len(audioPlaylist.segments) == 0 {
			return result, errManifest
		}
		if audioPlaylist.init != nil {
			audioSegs = append(audioSegs, *audioPlaylist.init)
		}
		audioSegs = append(audioSegs, audioPlaylist.segments...)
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
			naming: namingValues{Codec: codecFamily(selected.codecs)},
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
	if videoPlaylist.init == nil {
		return result, errManifest
	}

	hlsAudioIsAAC := !strings.Contains(strings.ToLower(selected.codecs), "opus") &&
		!strings.Contains(strings.ToLower(selected.codecs), "ec-3") &&
		!strings.Contains(strings.ToLower(selected.codecs), "ac-3")
	ext, outMime := "mkv", "video/x-matroska"
	if codecFamily(selected.codecs) == "h264" && hlsAudioIsAAC {
		ext, outMime = "mp4", "video/mp4"
	}
	result = mediaFile{
		ID: randomID(16), Name: fmt.Sprintf("%06d-%s.%s", outputIndex, video.ID, ext),
		Height: selected.height, MimeType: outMime,
		naming: namingValues{Codec: codecFamily(selected.codecs)},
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
	var vBytes, aBytes atomic.Int64
	var vErr, aErr error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, vErr = s.downloadManifestSegments(pairCtx, videoSegs, videoPart, budget, func(n int64) {
			vBytes.Store(n)
			s.updateProgress(j, queueIndex, vBytes.Load()+aBytes.Load(), 0)
		})
		if vErr != nil {
			cancelPair()
		}
	}()
	go func() {
		defer wg.Done()
		_, aErr = s.downloadManifestSegments(pairCtx, audioSegs, audioPart, budget, func(n int64) {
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
	if outMime == "video/mp4" {
		err = muxMP4(ctx, videoPart, audioPart, outputPart,
			&youtube.Format{Width: selected.width, Height: selected.height},
			&youtube.Format{AudioChannels: 2})
		if err != nil && ctx.Err() == nil {
			// If the HLS audio track turned out to be non-AAC (e.g. Opus/EC-3),
			// fall back cleanly to Matroska (.mkv) remuxing.
			_ = os.Remove(outputPart)
			outMime = "video/x-matroska"
			result.Name = fmt.Sprintf("%06d-%s.mkv", outputIndex, video.ID)
			result.MimeType = outMime
			path = filepath.Join(j.dir, result.Name)
			err = muxMKVForDimensions(ctx, videoPart, audioPart, outputPart, "video/mp4", "audio/mp4", selected.width, selected.height)
		}
	} else {
		err = muxMKVForDimensions(ctx, videoPart, audioPart, outputPart, "video/mp4", "audio/mp4", selected.width, selected.height)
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
