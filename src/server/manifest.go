// manifest.go downloads VOD HLS (M3U8) and DASH (MPD) streams in pure Go
// using the guarded HTTP transport, shared per-host concurrency slots, and
// global bandwidth limiter. Unbounded live manifests return errManifest.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/xml"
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

type hlsVariant struct {
	uri       string
	width     int
	height    int
	bandwidth int64
	codecs    string
	audioID   string
}

type hlsMediaTrack struct {
	initURI  string
	segments []string
	endList  bool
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

func parseHLSMedia(baseURL string, data []byte) hlsMediaTrack {
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 64*1024), 1<<20)
	var track hlsMediaTrack
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		switch {
		case line == "#EXT-X-ENDLIST":
			track.endList = true
		case strings.HasPrefix(line, "#EXT-X-MAP:"):
			attrs := parseHLSAttributes(strings.TrimPrefix(line, "#EXT-X-MAP:"))
			if attrs["URI"] != "" {
				if resolved, err := resolveManifestRef(baseURL, attrs["URI"]); err == nil {
					track.initURI = resolved
				}
			}
		case strings.HasPrefix(line, "#"):
			continue
		default:
			if resolved, err := resolveManifestRef(baseURL, line); err == nil {
				track.segments = append(track.segments, resolved)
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

// downloadManifestSegments fetches ordered segment URLs in parallel using up to
// nativeRangeConcurrency workers and writes them contiguously into outputPath.
func (s *server) downloadManifestSegments(ctx context.Context, urls []string, outputPath string, budget int64, progress func(int64)) (int64, error) {
	if len(urls) == 0 || len(urls) > maxManifestSegments {
		return 0, errManifest
	}
	client := s.rangeHTTPClient
	if client == nil {
		client = pooledNativeHTTPClient(0)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	type segResult struct {
		index int
		data  []byte
		err   error
	}
	workers := min(nativeRangeConcurrency, len(urls))
	results := make(chan segResult, workers*2)
	var nextIdx atomic.Int64
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				idx := int(nextIdx.Add(1) - 1)
				if idx >= len(urls) {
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
					data, segErr = s.fetchManifestSegment(ctx, client, urls[idx])
					if segErr == nil || ctx.Err() != nil {
						break
					}
				}
				results <- segResult{index: idx, data: data, err: segErr}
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
		}
		return 0, errStorage
	}
	buffered := bufio.NewWriterSize(file, muxIOBufferSize)
	pending := make(map[int][]byte, workers*2)
	nextWrite := 0
	var written int64
	var firstErr error
	for res := range results {
		if res.err != nil {
			if firstErr == nil {
				firstErr = res.err
			}
			cancel()
			continue
		}
		if firstErr != nil {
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
	if nextWrite != len(urls) || written == 0 {
		_ = os.Remove(outputPath)
		return written, errLength
	}
	return written, nil
}

func (s *server) fetchManifestSegment(ctx context.Context, client *http.Client, rawURL string) ([]byte, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil, errRead
	}
	release, err := acquireNativeHost(ctx, parsed.Host)
	if err != nil {
		return nil, err
	}
	defer release()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, errRead
	}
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
	reader := s.bandwidthReader(ctx, idleDeadlineReader{reader: resp.Body, timeout: transferIdleTimeout, onIdle: func() { _ = resp.Body.Close() }})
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
	return data, nil
}

type dashMPD struct {
	Type    string       `xml:"type,attr"`
	BaseURL string       `xml:"BaseURL"`
	Periods []dashPeriod `xml:"Period"`
}

type dashPeriod struct {
	BaseURL        string              `xml:"BaseURL"`
	AdaptationSets []dashAdaptationSet `xml:"AdaptationSet"`
}

type dashAdaptationSet struct {
	MimeType        string               `xml:"mimeType,attr"`
	ContentType     string               `xml:"contentType,attr"`
	BaseURL         string               `xml:"BaseURL"`
	SegmentTemplate *dashSegmentTemplate `xml:"SegmentTemplate"`
	Representations []dashRepresentation `xml:"Representation"`
}

type dashRepresentation struct {
	ID              string               `xml:"id,attr"`
	MimeType        string               `xml:"mimeType,attr"`
	Codecs          string               `xml:"codecs,attr"`
	Width           int                  `xml:"width,attr"`
	Height          int                  `xml:"height,attr"`
	Bandwidth       int64                `xml:"bandwidth,attr"`
	AudioSampleRate string               `xml:"audioSamplingRate,attr"`
	BaseURL         string               `xml:"BaseURL"`
	SegmentList     *dashSegmentList     `xml:"SegmentList"`
	SegmentTemplate *dashSegmentTemplate `xml:"SegmentTemplate"`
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
	mimeType   string
	codecs     string
	width      int
	height     int
	bandwidth  int64
	sampleRate string
	urls       []string
}

func expandDASHTemplate(template, repID string, number, timestamp int64) string {
	out := strings.ReplaceAll(template, "$RepresentationID$", repID)
	out = strings.ReplaceAll(out, "$Number$", strconv.FormatInt(number, 10))
	out = strings.ReplaceAll(out, "$Time$", strconv.FormatInt(timestamp, 10))
	return out
}

func resolveDASHTrackURLs(baseURL string, set dashAdaptationSet, rep dashRepresentation) ([]string, error) {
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
		var urls []string
		if rep.SegmentList.Initialization != nil && rep.SegmentList.Initialization.SourceURL != "" {
			initURL, err := resolveManifestRef(effectiveBase, rep.SegmentList.Initialization.SourceURL)
			if err != nil {
				return nil, err
			}
			urls = append(urls, initURL)
		}
		for _, seg := range rep.SegmentList.SegmentURLs {
			if seg.Media == "" {
				continue
			}
			u, err := resolveManifestRef(effectiveBase, seg.Media)
			if err != nil {
				return nil, err
			}
			urls = append(urls, u)
		}
		return urls, nil
	}
	tmpl := rep.SegmentTemplate
	if tmpl == nil {
		tmpl = set.SegmentTemplate
	}
	if tmpl != nil && tmpl.Media != "" && tmpl.SegmentTimeline != nil && len(tmpl.SegmentTimeline.Entries) > 0 {
		var urls []string
		if tmpl.Initialization != "" {
			initRef := expandDASHTemplate(tmpl.Initialization, rep.ID, tmpl.StartNumber, 0)
			initURL, err := resolveManifestRef(effectiveBase, initRef)
			if err != nil {
				return nil, err
			}
			urls = append(urls, initURL)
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
				if len(urls) >= maxManifestSegments {
					return nil, errManifest
				}
				ref := expandDASHTemplate(tmpl.Media, rep.ID, num, curTime)
				u, err := resolveManifestRef(effectiveBase, ref)
				if err != nil {
					return nil, err
				}
				urls = append(urls, u)
				num++
				curTime += entry.D
			}
		}
		return urls, nil
	}
	if strings.TrimSpace(rep.BaseURL) != "" {
		return []string{effectiveBase}, nil
	}
	return nil, errManifest
}

func parseDASHManifest(baseURL string, data []byte, maxHeight int) (videoTrack, audioTrack *dashResolvedTrack, err error) {
	var mpd dashMPD
	if err := xml.Unmarshal(data, &mpd); err != nil {
		return nil, nil, errManifest
	}
	if strings.EqualFold(mpd.Type, "dynamic") {
		return nil, nil, errManifest
	}
	mpdBase := baseURL
	if strings.TrimSpace(mpd.BaseURL) != "" {
		if resolved, rErr := resolveManifestRef(mpdBase, mpd.BaseURL); rErr == nil {
			mpdBase = resolved
		}
	}
	for _, period := range mpd.Periods {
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
				urls, uErr := resolveDASHTrackURLs(periodBase, set, rep)
				if uErr != nil || len(urls) == 0 {
					continue
				}
				candidate := &dashResolvedTrack{
					mimeType: mimeType, codecs: rep.Codecs, width: rep.Width, height: rep.Height,
					bandwidth: rep.Bandwidth, sampleRate: rep.AudioSampleRate, urls: urls,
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

	var vBytes, aBytes atomic.Int64
	var vErr, aErr error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, vErr = s.downloadManifestSegments(ctx, vTrack.urls, videoPart, budget, func(n int64) {
			vBytes.Store(n)
			s.updateProgress(j, queueIndex, vBytes.Load()+aBytes.Load(), 0)
		})
	}()
	go func() {
		defer wg.Done()
		_, aErr = s.downloadManifestSegments(ctx, aTrack.urls, audioPart, budget, func(n int64) {
			aBytes.Store(n)
			s.updateProgress(j, queueIndex, vBytes.Load()+aBytes.Load(), 0)
		})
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
			&youtube.Format{AudioChannels: 2, AudioSampleRate: aTrack.sampleRate})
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
	if !videoPlaylist.endList || len(videoPlaylist.segments) == 0 {
		return result, errManifest
	}
	videoURLs := make([]string, 0, len(videoPlaylist.segments)+1)
	if videoPlaylist.initURI != "" {
		videoURLs = append(videoURLs, videoPlaylist.initURI)
	}
	videoURLs = append(videoURLs, videoPlaylist.segments...)

	var audioURLs []string
	if audioURI := audioGroups[selected.audioID]; audioURI != "" {
		audioBytes, audioErr := s.fetchManifestBytes(ctx, audioURI)
		if audioErr != nil {
			return result, audioErr
		}
		audioPlaylist := parseHLSMedia(audioURI, audioBytes)
		if !audioPlaylist.endList || len(audioPlaylist.segments) == 0 {
			return result, errManifest
		}
		if audioPlaylist.initURI != "" {
			audioURLs = append(audioURLs, audioPlaylist.initURI)
		}
		audioURLs = append(audioURLs, audioPlaylist.segments...)
	}

	if len(audioURLs) == 0 {
		// Single muxed fMP4 HLS stream.
		if videoPlaylist.initURI == "" {
			return result, errManifest
		}
		result = mediaFile{
			ID: randomID(16), Name: fmt.Sprintf("%06d-%s.mp4", outputIndex, video.ID),
			Height: selected.height, MimeType: "video/mp4",
			naming: namingValues{Codec: codecFamily(selected.codecs)},
		}
		applyVideoMetadata(&result, video)
		finishThumbnail := s.startAudioThumbnail(ctx, j, &result)
		defer func() { finishThumbnail(err) }()
		path := filepath.Join(j.dir, result.Name)
		part := path + ".part"
		defer func() { _ = os.Remove(part) }()
		size, dlErr := s.downloadManifestSegments(ctx, videoURLs, part, budget, func(n int64) {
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

	ext, outMime := "mkv", "video/x-matroska"
	if codecFamily(selected.codecs) == "h264" {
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

	var vBytes, aBytes atomic.Int64
	var vErr, aErr error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, vErr = s.downloadManifestSegments(ctx, videoURLs, videoPart, budget, func(n int64) {
			vBytes.Store(n)
			s.updateProgress(j, queueIndex, vBytes.Load()+aBytes.Load(), 0)
		})
	}()
	go func() {
		defer wg.Done()
		_, aErr = s.downloadManifestSegments(ctx, audioURLs, audioPart, budget, func(n int64) {
			aBytes.Store(n)
			s.updateProgress(j, queueIndex, vBytes.Load()+aBytes.Load(), 0)
		})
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
