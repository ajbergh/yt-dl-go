// worker.go selects supported streams, schedules concurrent jobs, processes
// each playlist in order, records progress, and prunes expired job output.
package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"math/rand/v2"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kkdai/youtube/v2"
	"github.com/yapingcat/gomedia/go-mp4"
)

const playlistNote = "Playlist totals cover all entries exposed by YouTube, not independently verified hidden entries."
const playlistSelectionNote = "Only the selected exposed playlist items are queued; original playlist positions are preserved."
const unknownLengthNote = "An unknown-length stream is complete only at clean EOF; its original size cannot be independently verified."
const adaptiveFallbackNote = "The requested adaptive stream could not be completed safely; the optional verified 360p progressive MP4 fallback was downloaded instead."
const adaptiveMP4AudioFallbackNote = "The preferred adaptive AAC audio track could not be captured safely; a compatible fallback AAC track was used instead."
const extractionFallbackNote = "The default YouTube extraction profile was unavailable; a fallback profile was used."
const browserAdaptiveNote = "Adaptive media was streamed through a temporary browser session."
const vp9PreferenceFallbackNote = "VP9 was preferred but unavailable under the selected quality ceiling; the best supported video format was used instead."
const av1PreferenceFallbackNote = "AV1 was preferred but unavailable under the selected quality ceiling; the best supported video format was used instead."

var (
	errMetadata          = errors.New("video metadata is unavailable or invalid")
	errPlaylist          = errors.New("playlist enumeration failed; completeness could not be verified")
	errPlaylistSelection = errors.New("selected playlist items no longer match the inspected playlist")
	errCombined          = errors.New("no compatible combined or adaptive stream fits the requested maximum height")
	errManifest          = errors.New("HLS/DASH manifest or live sources are unsupported")
	errRead              = errors.New("media stream could not be read completely")
	errLength            = errors.New("media stream is empty or does not match its declared size")
	errMux               = errors.New("video and audio streams could not be combined into a complete file")
	errStorage           = errors.New("private media storage could not be safely written or cleaned")
	errLimit             = errors.New("media exceeds the supported file size")
	errItemReservation   = errors.New("selected media exceeded its reserved item size; retry the item")
	errNative            = errors.New("native engine failed unexpectedly; completeness could not be verified")
	errNoAudio           = errors.New("no compatible standalone audio stream is available")
	errAudioConvert      = errors.New("AAC audio could not be decoded and encoded to MP3")
	errItemTimeout       = errors.New("item timed out before its media transfer completed; retry the item")
)

const (
	metadataTimeout     = 2 * time.Minute
	transferIdleTimeout = 60 * time.Second
	minimumItemTimeout  = 15 * time.Minute
	maximumItemTimeout  = 7 * 24 * time.Hour
	defaultTransferRate = 512 * 1024 // bytes per second when no bandwidth limit is configured
	itemTimeoutOverhead = 10 * time.Minute
)

type extractor interface {
	GetVideoContext(context.Context, string) (*youtube.Video, error)
	GetPlaylistContext(context.Context, string) (*youtube.Playlist, error)
	VideoFromPlaylistEntryContext(context.Context, *youtube.PlaylistEntry) (*youtube.Video, error)
	GetStreamContext(context.Context, *youtube.Video, *youtube.Format) (io.ReadCloser, int64, error)
}

type nativeClient = extractor

type streamSelection struct {
	video               *youtube.Format
	audio               *youtube.Format
	progressive         *youtube.Format
	progressiveFallback *youtube.Format
	kind                string
	preferenceFallback  string
}

type itemProgress struct {
	title         string
	downloaded    int64
	total         int64
	speed         int64
	processing    bool
	slotReleased  bool // download slot already handed back for conversion
	waiting       bool // downloaded, queued for a conversion slot
	progressAt    time.Time
	progressBytes int64
	eventAt       time.Time
}

type synchronizedNativeClient struct {
	client nativeClient
	mu     *sync.Mutex
}

func (c synchronizedNativeClient) GetVideoContext(ctx context.Context, raw string) (*youtube.Video, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.client.GetVideoContext(ctx, raw)
}

func (c synchronizedNativeClient) GetPlaylistContext(ctx context.Context, raw string) (*youtube.Playlist, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.client.GetPlaylistContext(ctx, raw)
}

func (c synchronizedNativeClient) VideoFromPlaylistEntryContext(ctx context.Context, entry *youtube.PlaylistEntry) (*youtube.Video, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.client.VideoFromPlaylistEntryContext(ctx, entry)
}

func (c synchronizedNativeClient) GetStreamContext(ctx context.Context, video *youtube.Video, format *youtube.Format) (io.ReadCloser, int64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.client.GetStreamContext(ctx, video, format)
}

func (c synchronizedNativeClient) GetStreamURLContext(ctx context.Context, video *youtube.Video, format *youtube.Format) (string, error) {
	resolver, ok := c.client.(interface {
		GetStreamURLContext(context.Context, *youtube.Video, *youtube.Format) (string, error)
	})
	if !ok {
		return "", errMetadata
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return resolver.GetStreamURLContext(ctx, video, format)
}

// Each production operation receives a fresh YouTube client because the
// upstream client keeps mutable visitor and player caches. Test clients remain
// injectable through server.engine.
func (s *server) operationEngine() nativeClient {
	if _, ok := s.engine.(*youtube.Client); ok {
		engine := newYouTubeExtractor(0)
		engine.mediaAuth = s.cfg.mediaAuth
		return engine
	}
	return synchronizedNativeClient{client: s.engine, mu: &s.engineMu}
}

func newJobContext(parent context.Context, overallTimeout time.Duration) (context.Context, context.CancelFunc) {
	if overallTimeout > 0 {
		return context.WithTimeout(parent, overallTimeout)
	}
	return context.WithCancel(parent)
}

func itemDeadlineError(parent, item context.Context, err error) error {
	if parent.Err() != nil {
		return parent.Err()
	}
	if errors.Is(item.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return errItemTimeout
	}
	return err
}

func formatType(f *youtube.Format) (string, string, bool) {
	kind, params, err := mime.ParseMediaType(f.MimeType)
	if err != nil {
		return "", "", false
	}
	return kind, strings.ToLower(params["codecs"]), true
}

func codecFamily(codecs string) string {
	codecs = strings.ToLower(codecs)
	switch {
	case strings.Contains(codecs, "av01") || strings.Contains(codecs, "av1"):
		return "av1"
	case strings.Contains(codecs, "vp09") || strings.Contains(codecs, "vp9"):
		return "vp9"
	case strings.Contains(codecs, "vp08") || strings.Contains(codecs, "vp8"):
		return "vp8"
	case strings.Contains(codecs, "hvc1") || strings.Contains(codecs, "hev1") || strings.Contains(codecs, "hevc"):
		return "hevc"
	case strings.Contains(codecs, "avc1") || strings.Contains(codecs, "h264"):
		return "h264"
	case strings.Contains(codecs, "opus"):
		return "opus"
	case strings.Contains(codecs, "vorbis"):
		return "vorbis"
	case strings.Contains(codecs, "ec-3"):
		return "eac3"
	case strings.Contains(codecs, "ac-3"):
		return "ac3"
	case strings.Contains(codecs, "mp4a"):
		return "aac"
	default:
		return ""
	}
}

// browserWebMVideoCandidates returns only adaptive representations that can
// safely substitute for the selected WebM video when Chrome chooses a
// different itag. Resolution and codec family must remain identical; the
// browser capture later pins the first candidate's SABR format digest.
func browserWebMVideoCandidates(video *youtube.Video, selected *youtube.Format) []*youtube.Format {
	if video == nil || selected == nil || selected.ItagNo <= 0 {
		return nil
	}
	selectedKind, selectedCodecs, ok := formatType(selected)
	if !ok || selectedKind != "video/webm" || selected.Height <= 0 || selected.Width <= 0 {
		return nil
	}
	family := codecFamily(selectedCodecs)
	if family != "vp9" && family != "av1" {
		return nil
	}
	var candidates []*youtube.Format
	seen := make(map[int]struct{})
	for i := range video.Formats {
		candidate := &video.Formats[i]
		kind, codecs, valid := formatType(candidate)
		if !valid || kind != "video/webm" || candidate.ItagNo <= 0 || candidate.AudioChannels != 0 ||
			candidate.Height != selected.Height || candidate.Width != selected.Width ||
			candidate.InitRange == nil || candidate.IndexRange == nil || codecFamily(codecs) != family {
			continue
		}
		if _, exists := seen[candidate.ItagNo]; exists {
			continue
		}
		seen[candidate.ItagNo] = struct{}{}
		candidates = append(candidates, candidate)
	}
	if _, exists := seen[selected.ItagNo]; !exists {
		candidates = append(candidates, selected)
	}
	return candidates
}

// formatQualityHeight returns the nominal resolution tier (short edge for
// vertical/Shorts video, standard height for landscape) so a 1080x1920 Short
// matches a 1080p quality ceiling instead of being downgraded.
func formatQualityHeight(f *youtube.Format) int {
	if f == nil {
		return 0
	}
	if f.Width > 0 && f.Height > 0 && f.Width < f.Height {
		return f.Width
	}
	return f.Height
}

func isAdaptiveEligible(f *youtube.Format) bool {
	if f == nil {
		return false
	}
	return (f.InitRange != nil && f.IndexRange != nil) || f.URL != "" || f.Cipher != ""
}

func betterVideoFormat(candidate, current *youtube.Format) bool {
	if current == nil {
		return true
	}
	ch, curh := formatQualityHeight(candidate), formatQualityHeight(current)
	return ch > curh ||
		(ch == curh && (candidate.FPS > current.FPS ||
			(candidate.FPS == current.FPS && candidate.Bitrate > current.Bitrate)))
}

func betterWebMVideoFormat(candidate, current *youtube.Format) bool {
	if current == nil {
		return true
	}
	ch, curh := formatQualityHeight(candidate), formatQualityHeight(current)
	if ch != curh {
		return ch > curh
	}
	if candidate.FPS != current.FPS {
		return candidate.FPS > current.FPS
	}
	candidateCodec := ""
	currentCodec := ""
	if _, codecs, ok := formatType(candidate); ok {
		candidateCodec = codecFamily(codecs)
	}
	if _, codecs, ok := formatType(current); ok {
		currentCodec = codecFamily(codecs)
	}
	// At equal resolution/frame rate prefer VP9 over AV1 for broader native
	// decoder compatibility. AV1 remains fully supported when it is the better
	// or only high-resolution WebM representation.
	if candidateCodec != currentCodec {
		if candidateCodec == "vp9" {
			return true
		}
		if currentCodec == "vp9" {
			return false
		}
	}
	return candidate.Bitrate > current.Bitrate
}

func betterAudioFormat(candidate, current *youtube.Format) bool {
	if candidate == nil {
		return false
	}
	if current != nil && audioTrackPreference(candidate) != audioTrackPreference(current) {
		return audioTrackPreference(candidate) > audioTrackPreference(current)
	}
	return current == nil || candidate.Bitrate > current.Bitrate ||
		(candidate.Bitrate == current.Bitrate && candidate.ContentLength > current.ContentLength)
}

func stereoAACFormat(video *youtube.Video) *youtube.Format {
	var selected *youtube.Format
	if video == nil {
		return nil
	}
	for i := range video.Formats {
		candidate := &video.Formats[i]
		kind, codecs, ok := formatType(candidate)
		if ok && kind == "audio/mp4" && codecFamily(codecs) == "aac" && candidate.AudioChannels > 0 && candidate.AudioChannels <= 2 && candidate.ContentLength > 0 && betterAudioFormat(candidate, selected) {
			selected = candidate
		}
	}
	return selected
}

// selectFormat uses the automatic policy for callers without an explicit strategy.
func selectFormat(video *youtube.Video, quality string) (streamSelection, error) {
	return selectFormatForStrategy(video, quality, "best")
}

func validVideoStrategy(strategy string) bool {
	return strategy == "best" || strategy == "compatibility" || strategy == "vp9" || strategy == "av1"
}

// selectFormatForStrategy chooses a stream under the requested maximum height
// while keeping codec/container policy independent from the quality ceiling.
//
// "compatibility" is strict MP4: progressive MP4 or adaptive H.264/AAC MP4.
// "vp9" and "av1" prefer that WebM video codec with Opus audio (or a matching
// progressive WebM) and transparently fall back to the automatic best-quality
// policy when the preferred codec is unavailable. The returned selection marks
// that fallback so the job can disclose it to the user.
func selectFormatForStrategy(video *youtube.Video, quality, strategy string) (streamSelection, error) {
	if video == nil {
		return streamSelection{}, errMetadata
	}
	if strategy == "" {
		strategy = "best"
	}
	if !validVideoStrategy(strategy) {
		return streamSelection{}, errCombined
	}
	maxHeight := 0
	if quality != "best" {
		maxHeight, _ = strconv.Atoi(quality)
	}

	var progressive streamSelection
	var progressiveFallback *youtube.Format
	var compatibilityProgressive streamSelection
	var progressiveVP9 streamSelection
	var progressiveAV1 streamSelection
	for i := range video.Formats {
		f := &video.Formats[i]
		kind, codecs, ok := formatType(f)
		qHeight := formatQualityHeight(f)
		if !ok || (kind != "video/mp4" && kind != "video/webm") || f.AudioChannels <= 0 || f.Height <= 0 || f.Width <= 0 || f.InitRange != nil || f.IndexRange != nil || (maxHeight > 0 && qHeight > maxHeight) {
			continue
		}
		if betterVideoFormat(f, progressive.video) {
			progressive = streamSelection{video: f, kind: kind}
		}
		if kind == "video/mp4" && qHeight <= 360 && betterVideoFormat(f, progressiveFallback) {
			progressiveFallback = f
		}
		if kind == "video/mp4" {
			if codecFamily(codecs) == "h264" && strings.Contains(codecs, "mp4a") && betterVideoFormat(f, compatibilityProgressive.video) {
				compatibilityProgressive = streamSelection{video: f, kind: kind}
			}
		}
		if kind == "video/webm" {
			switch codecFamily(codecs) {
			case "vp9":
				if betterVideoFormat(f, progressiveVP9.video) {
					progressiveVP9 = streamSelection{video: f, kind: kind}
				}
			case "av1":
				if betterVideoFormat(f, progressiveAV1.video) {
					progressiveAV1 = streamSelection{video: f, kind: kind}
				}
			}
		}
	}

	var aacAudio *youtube.Format
	var opusAudio *youtube.Format
	var mp4OpusAudio *youtube.Format
	var otherAudio *youtube.Format
	for i := range video.Formats {
		f := &video.Formats[i]
		kind, codecs, ok := formatType(f)
		if !ok || f.AudioChannels <= 0 || f.Height != 0 || !isAdaptiveEligible(f) {
			continue
		}
		family := codecFamily(codecs)
		switch {
		case kind == "audio/mp4" && family == "aac":
			if betterAudioFormat(f, aacAudio) {
				aacAudio = f
			}
		case kind == "audio/webm" && family == "opus":
			if betterAudioFormat(f, opusAudio) {
				opusAudio = f
			}
		case kind == "audio/mp4" && family == "opus":
			if betterAudioFormat(f, mp4OpusAudio) {
				mp4OpusAudio = f
			}
		case (kind == "audio/mp4" && (family == "eac3" || family == "ac3")) || (kind == "audio/webm" && family == "vorbis"):
			if betterAudioFormat(f, otherAudio) {
				otherAudio = f
			}
		}
	}

	var adaptiveMP4 streamSelection
	// Adaptive MP4 audio fallback must be the verified H.264/AAC progressive
	// format so the muxer always receives AAC metadata for an AAC track.
	progressiveMP4 := compatibilityProgressive.video
	if aacAudio != nil {
		for i := range video.Formats {
			f := &video.Formats[i]
			kind, codecs, ok := formatType(f)
			qHeight := formatQualityHeight(f)
			if !ok || kind != "video/mp4" || codecFamily(codecs) != "h264" || f.AudioChannels != 0 || f.Height <= 0 || f.Width <= 0 || !isAdaptiveEligible(f) || (maxHeight > 0 && qHeight > maxHeight) {
				continue
			}
			if betterVideoFormat(f, adaptiveMP4.video) {
				adaptiveMP4 = streamSelection{video: f, audio: aacAudio, progressive: progressiveMP4, kind: kind}
			}
		}
	}
	if adaptiveMP4.video != nil {
		adaptiveMP4.progressiveFallback = progressiveFallback
	}

	var adaptiveWebM streamSelection
	var adaptiveVP9 streamSelection
	var adaptiveAV1 streamSelection
	if opusAudio != nil {
		for i := range video.Formats {
			f := &video.Formats[i]
			kind, codecs, ok := formatType(f)
			qHeight := formatQualityHeight(f)
			if !ok || kind != "video/webm" || f.AudioChannels != 0 || f.Height <= 0 || f.Width <= 0 || !isAdaptiveEligible(f) || (maxHeight > 0 && qHeight > maxHeight) {
				continue
			}
			family := codecFamily(codecs)
			if family != "vp9" && family != "av1" {
				continue
			}
			if betterWebMVideoFormat(f, adaptiveWebM.video) {
				adaptiveWebM = streamSelection{video: f, audio: opusAudio, progressive: progressiveMP4, kind: kind}
			}
			switch family {
			case "vp9":
				if betterVideoFormat(f, adaptiveVP9.video) {
					adaptiveVP9 = streamSelection{video: f, audio: opusAudio, progressive: progressiveMP4, kind: kind}
				}
			case "av1":
				if betterVideoFormat(f, adaptiveAV1.video) {
					adaptiveAV1 = streamSelection{video: f, audio: opusAudio, progressive: progressiveMP4, kind: kind}
				}
			}
		}
	}

	// Support YouTube's primary AV1-in-MP4 streams (itags 394-402, 571, 694-702),
	// VP9-in-MP4 (HDR), HEVC/VP8, Opus-in-MP4, EAC3/AC3/Vorbis, and cross-container
	// pairs (e.g. MP4 video + Opus audio or WebM video + AAC audio) via pure-Go
	// Matroska (.mkv) remuxing.
	bestAnyAudio := opusAudio
	if bestAnyAudio == nil {
		bestAnyAudio = mp4OpusAudio
	}
	if bestAnyAudio == nil {
		bestAnyAudio = aacAudio
	}
	if bestAnyAudio == nil {
		bestAnyAudio = otherAudio
	}
	var adaptiveAV1MP4 streamSelection
	var adaptiveVP9MP4 streamSelection
	var adaptiveCrossMKV streamSelection
	if bestAnyAudio != nil {
		for i := range video.Formats {
			f := &video.Formats[i]
			kind, codecs, ok := formatType(f)
			qHeight := formatQualityHeight(f)
			if !ok || (kind != "video/mp4" && kind != "video/webm") || f.AudioChannels != 0 || f.Height <= 0 || f.Width <= 0 || !isAdaptiveEligible(f) || (maxHeight > 0 && qHeight > maxHeight) {
				continue
			}
			family := codecFamily(codecs)
			if family != "h264" && family != "vp9" && family != "av1" && family != "hevc" && family != "vp8" {
				continue
			}
			pairAudio := bestAnyAudio
			if kind == "video/mp4" {
				if aacAudio != nil {
					pairAudio = aacAudio
				} else if mp4OpusAudio != nil {
					pairAudio = mp4OpusAudio
				}
			} else if kind == "video/webm" && opusAudio != nil {
				pairAudio = opusAudio
			}
			if kind == "video/mp4" && family == "av1" && betterVideoFormat(f, adaptiveAV1MP4.video) {
				adaptiveAV1MP4 = streamSelection{video: f, audio: pairAudio, progressive: progressiveMP4, kind: "video/x-matroska"}
			}
			if kind == "video/mp4" && family == "vp9" && betterVideoFormat(f, adaptiveVP9MP4.video) {
				adaptiveVP9MP4 = streamSelection{video: f, audio: pairAudio, progressive: progressiveMP4, kind: "video/x-matroska"}
			}
			if betterWebMVideoFormat(f, adaptiveCrossMKV.video) {
				adaptiveCrossMKV = streamSelection{video: f, audio: pairAudio, progressive: progressiveMP4, kind: "video/x-matroska"}
			}
		}
	}
	if adaptiveAV1MP4.video != nil && (adaptiveAV1.video == nil || betterVideoFormat(adaptiveAV1MP4.video, adaptiveAV1.video)) {
		adaptiveAV1 = adaptiveAV1MP4
	}
	if adaptiveVP9MP4.video != nil && (adaptiveVP9.video == nil || betterVideoFormat(adaptiveVP9MP4.video, adaptiveVP9.video)) {
		adaptiveVP9 = adaptiveVP9MP4
	}
	for _, selection := range []*streamSelection{&adaptiveWebM, &adaptiveVP9, &adaptiveAV1, &adaptiveAV1MP4, &adaptiveVP9MP4, &adaptiveCrossMKV} {
		if selection.video != nil {
			selection.progressiveFallback = progressiveFallback
		}
	}

	// Prefer native MP4/WebM over MKV when height and FPS are equal, while still
	// upgrading to higher resolution or FPS across all supported adaptive formats
	// (including AV1/VP9-in-MP4 and cross-container MKV) before falling back to
	// lower-resolution progressive streams.
	betterQualityTier := func(candidate, current *youtube.Format) bool {
		if current == nil {
			return true
		}
		ch, curh := formatQualityHeight(candidate), formatQualityHeight(current)
		return ch > curh || (ch == curh && candidate.FPS > current.FPS)
	}
	var bestAutomatic streamSelection
	if adaptiveMP4.video != nil && (progressiveMP4 != nil || progressive.video == nil) {
		bestAutomatic = adaptiveMP4
	}
	if adaptiveWebM.video != nil && (bestAutomatic.video == nil || betterVideoFormat(adaptiveWebM.video, bestAutomatic.video)) {
		bestAutomatic = adaptiveWebM
	}
	if adaptiveVP9MP4.video != nil && (bestAutomatic.video == nil || betterQualityTier(adaptiveVP9MP4.video, bestAutomatic.video)) {
		bestAutomatic = adaptiveVP9MP4
	}
	if adaptiveAV1MP4.video != nil && (bestAutomatic.video == nil || betterQualityTier(adaptiveAV1MP4.video, bestAutomatic.video)) {
		bestAutomatic = adaptiveAV1MP4
	}
	isDistinctCrossMKV := adaptiveCrossMKV.video != nil &&
		(adaptiveMP4.video == nil || adaptiveCrossMKV.video != adaptiveMP4.video || adaptiveCrossMKV.audio != adaptiveMP4.audio)
	if isDistinctCrossMKV && (bestAutomatic.video == nil || betterQualityTier(adaptiveCrossMKV.video, bestAutomatic.video)) {
		bestAutomatic = adaptiveCrossMKV
	}
	if progressive.video != nil && (bestAutomatic.video == nil || !betterVideoFormat(bestAutomatic.video, progressive.video)) {
		bestAutomatic = progressive
	}
	if bestAutomatic.video == nil && adaptiveMP4.video != nil {
		bestAutomatic = adaptiveMP4
	}
	if bestAutomatic.video == nil && adaptiveCrossMKV.video != nil {
		bestAutomatic = adaptiveCrossMKV
	}
	if bestAutomatic.video == nil {
		if video.HLSManifestURL != "" || video.DASHManifestURL != "" {
			return streamSelection{}, errManifest
		}
		return streamSelection{}, errCombined
	}

	if strategy == "compatibility" {
		compatibility := adaptiveMP4
		if compatibility.video != nil {
			// Strict compatibility may only fall back to a progressive stream
			// that is itself verified as H.264/AAC MP4.
			compatibility.progressive = compatibilityProgressive.video
		}
		if compatibilityProgressive.video != nil && (compatibility.video == nil || !betterVideoFormat(compatibility.video, compatibilityProgressive.video)) {
			compatibility = compatibilityProgressive
		}
		if compatibility.video != nil {
			return compatibility, nil
		}
		if video.HLSManifestURL != "" || video.DASHManifestURL != "" {
			return streamSelection{}, errManifest
		}
		return streamSelection{}, errCombined
	}

	if strategy == "vp9" || strategy == "av1" {
		preferredProgressive := progressiveVP9
		preferredAdaptive := adaptiveVP9
		if strategy == "av1" {
			preferredProgressive = progressiveAV1
			preferredAdaptive = adaptiveAV1
		}
		preferred := preferredAdaptive
		if preferredProgressive.video != nil && (preferred.video == nil || !betterVideoFormat(preferred.video, preferredProgressive.video)) {
			preferred = preferredProgressive
		}
		if preferred.video != nil {
			return preferred, nil
		}
		bestAutomatic.preferenceFallback = strategy
		return bestAutomatic, nil
	}

	return bestAutomatic, nil
}

func selectAudioFormat(video *youtube.Video) (*youtube.Format, string, error) {
	return selectAudioFormatForTarget(video, "m4a")
}

// selectAudioFormatForTarget selects a standalone audio stream compatible with
// the requested output target. MP3 encoding decodes 1–2 channel M4A/AAC, while
// original audio ("m4a") also supports multichannel AAC and Opus passthrough.
func selectAudioFormatForTarget(video *youtube.Video, audioFormat string) (*youtube.Format, string, error) {
	if video == nil {
		return nil, "", errMetadata
	}
	mp3Target := audioFormat == "mp3"
	var preferredAAC, stereoFallbackAAC, fallbackAAC, mp4Opus, fallbackOpus *youtube.Format
	for i := range video.Formats {
		f := &video.Formats[i]
		kind, codecs, ok := formatType(f)
		if !ok || f.AudioChannels < 1 || f.Height != 0 || f.Width != 0 {
			continue
		}
		if kind == "audio/mp4" && codecFamily(codecs) == "aac" {
			if f.AudioChannels <= 2 && (f.AudioSampleRate == "44100" || f.AudioSampleRate == "48000") && strings.Contains(codecs, "mp4a.40.2") {
				if betterAudioFormat(f, preferredAAC) {
					preferredAAC = f
				}
			} else if f.AudioChannels <= 2 {
				if betterAudioFormat(f, stereoFallbackAAC) {
					stereoFallbackAAC = f
				}
			} else if betterAudioFormat(f, fallbackAAC) {
				fallbackAAC = f
			}
		} else if kind == "audio/mp4" && codecFamily(codecs) == "opus" {
			if betterAudioFormat(f, mp4Opus) {
				mp4Opus = f
			}
		} else if kind == "audio/webm" && codecFamily(codecs) == "opus" {
			if betterAudioFormat(f, fallbackOpus) {
				fallbackOpus = f
			}
		}
	}
	if preferredAAC != nil {
		return preferredAAC, "m4a", nil
	}
	if stereoFallbackAAC != nil {
		return stereoFallbackAAC, "m4a", nil
	}
	if mp3Target {
		return nil, "", errNoAudio
	}
	if fallbackAAC != nil {
		return fallbackAAC, "m4a", nil
	}
	if mp4Opus != nil {
		return mp4Opus, "m4a", nil
	}
	if fallbackOpus != nil {
		return fallbackOpus, "webm", nil
	}
	return nil, "", errNoAudio
}

// start launches the bounded download scheduler and periodic retention pruning.
// Persisted QueuePosition selects which queued job starts next. scheduleChanged
// wakes the scheduler when a job is added, resumed, or reordered.
func (s *server) start() {
	s.wg.Add(2)
	go func() {
		defer s.wg.Done()
		for {
			s.mu.Lock()
			if s.ctx.Err() != nil {
				s.mu.Unlock()
				return
			}
			limit := s.settings.MaxConcurrentDownloads
			if limit < 1 {
				limit = 1
			}
			maxActiveJobs := limit + 2*s.conversionLimit()
			if s.activeDownloadJobs < limit && s.activeDownloads < maxActiveJobs {
				if j := s.nextQueuedJobLocked(); j != nil {
					s.activeDownloads++
					s.activeDownloadJobs++
					j.holdsJobSlot = true
					requested := cloneQueueItems(j.Items)
					ctx, cancel := newJobContext(s.ctx, s.cfg.timeout)
					j.Status, j.cancel = "downloading", cancel
					s.persistJobLocked(j)
					s.mu.Unlock()
					s.wg.Add(1)
					go func(job *jobState, jobCtx context.Context, jobCancel context.CancelFunc, requested []queueItem) {
						defer s.wg.Done()
						defer jobCancel()
						s.run(jobCtx, job, requested)
						s.mu.Lock()
						s.activeDownloads--
						if job.holdsJobSlot {
							job.holdsJobSlot = false
							if s.activeDownloadJobs > 0 {
								s.activeDownloadJobs--
							}
						}
						s.notifySchedulerLocked()
						s.mu.Unlock()
					}(j, ctx, cancel, requested)
					continue
				}
			}
			changed := s.scheduleChanged
			s.mu.Unlock()
			select {
			case <-s.ctx.Done():
				return
			case <-changed:
			}
		}
	}()
	go func() {
		defer s.wg.Done()
		tick := time.NewTicker(time.Minute)
		defer tick.Stop()
		for {
			select {
			case <-s.ctx.Done():
				return
			case now := <-tick.C:
				s.prune(now)
			}
		}
	}()
}

// run processes one video or the selected playlist entries exposed by the
// upstream library, reuses validated finalized items, records per-item failures,
// and finalizes job status even if an unexpected panic occurs.
type playlistWorkItem struct {
	entry         *youtube.PlaylistEntry
	playlistIndex int
}

func playlistWorkItems(playlist *youtube.Playlist, requested []queueItem) ([]playlistWorkItem, error) {
	if playlist == nil {
		return nil, errPlaylist
	}
	hasSelection := false
	for _, item := range requested {
		if item.PlaylistIndex > 0 {
			hasSelection = true
			break
		}
	}
	if !hasSelection {
		work := make([]playlistWorkItem, 0, len(playlist.Videos))
		for index, entry := range playlist.Videos {
			work = append(work, playlistWorkItem{entry: entry, playlistIndex: index + 1})
		}
		return work, nil
	}
	work := make([]playlistWorkItem, 0, len(requested))
	seen := make(map[int]struct{}, len(requested))
	for _, item := range requested {
		if item.PlaylistIndex < 1 || item.PlaylistIndex > len(playlist.Videos) || !videoID.MatchString(item.VideoID) {
			return nil, errPlaylistSelection
		}
		if _, exists := seen[item.PlaylistIndex]; exists {
			return nil, errPlaylistSelection
		}
		seen[item.PlaylistIndex] = struct{}{}
		entry := playlist.Videos[item.PlaylistIndex-1]
		if entry == nil || entry.ID != item.VideoID {
			return nil, errPlaylistSelection
		}
		work = append(work, playlistWorkItem{entry: entry, playlistIndex: item.PlaylistIndex})
	}
	if len(work) == 0 {
		return nil, errPlaylistSelection
	}
	return work, nil
}

func (s *server) run(ctx context.Context, j *jobState, requested []queueItem) {
	var fatal error
	engine := s.operationEngine()
	defer func() {
		if recover() != nil {
			fatal = errNative
		}
		s.finish(ctx, j, fatal)
	}()
	retryTargets := make(map[int]struct{})
	for _, item := range requested {
		if item.RetryRequested {
			retryTargets[item.Index] = struct{}{}
		}
	}
	work := []playlistWorkItem{{entry: &youtube.PlaylistEntry{ID: strings.TrimPrefix(j.URL, "https://www.youtube.com/watch?v=")}}}
	if j.Kind == "playlist" {
		playlistCtx, cancelPlaylist := context.WithTimeout(ctx, metadataTimeout)
		playlist, err := engine.GetPlaylistContext(playlistCtx, j.URL)
		cancelPlaylist()
		if playlist == nil {
			fatal = errPlaylist
			return
		}
		selected, selectionErr := playlistWorkItems(playlist, requested)
		if selectionErr != nil {
			fatal = selectionErr
			return
		}
		work = selected
		s.mu.Lock()
		j.playlistItemCount = len(playlist.Videos)
		total := len(work)
		j.TotalCount = &total
		if playlist.Title != "" {
			j.Title = playlist.Title
		}
		if len(work) < len(playlist.Videos) && !strings.Contains(j.Note, playlistSelectionNote) {
			j.Note += " " + playlistSelectionNote
		}
		s.mu.Unlock()
		if err != nil {
			fatal = errPlaylist
		}
	} else {
		total := len(work)
		s.mu.Lock()
		j.TotalCount = &total
		s.mu.Unlock()
	}
	s.setQueueItems(j, work, retryTargets)
	// Validate recorded completed files outside s.mu; disk checks on large
	// playlists must not stall the scheduler or API handlers.
	s.mu.Lock()
	groupSnapshot := map[int][]mediaFile{}
	for index, files := range groupedJobFiles(j) {
		groupSnapshot[index] = cloneMediaFiles(files)
	}
	s.mu.Unlock()
	invalidGroups := make(map[int]struct{})
	for index, files := range groupSnapshot {
		valid := len(files) > 0
		for _, file := range files {
			if !s.validCompletedFile(j, file) {
				valid = false
				break
			}
		}
		if !valid {
			invalidGroups[index] = struct{}{}
		}
	}
	s.mu.Lock()
	for index := range invalidGroups {
		current, snap := itemFiles(j, index), groupSnapshot[index]
		if len(current) != len(snap) {
			continue // Group changed concurrently; leave it to processItem.
		}
		same := true
		for i := range current {
			if current[i].ID != snap[i].ID || current[i].Size != snap[i].Size {
				same = false
				break
			}
		}
		if same {
			delete(j.fileItems, index)
			delete(j.fileGroups, index)
		}
	}
	s.rebuildFilesLocked(j)
	s.refreshAllQueueItemsLocked(j)
	s.mu.Unlock()
	workCtx, stopWork := context.WithCancel(ctx)
	defer stopWork()
	var nextMu, fatalMu sync.Mutex
	nextIndex := 0
	s.mu.Lock()
	configuredConcurrency := max(6, s.settings.MaxConcurrentDownloads)
	s.mu.Unlock()
	initialWorkers := min(configuredConcurrency+2*s.conversionLimit(), len(work))
	spawned := 0
	var workers sync.WaitGroup
	var spawnWorker func()
	spawnWorker = func() {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for {
				s.mu.Lock()
				target := min(max(6, s.settings.MaxConcurrentDownloads)+2*s.conversionLimit(), len(work))
				s.mu.Unlock()
				nextMu.Lock()
				if nextIndex >= len(work) {
					nextMu.Unlock()
					return
				}
				index := nextIndex
				nextIndex++
				// Dynamically add workers while this worker is active (WaitGroup >= 1)
				// if the user increased MaxConcurrentDownloads mid-playlist.
				for spawned < target && nextIndex < len(work) {
					spawned++
					spawnWorker()
				}
				nextMu.Unlock()
				if workCtx.Err() != nil {
					return
				}
				current := index + 1
				if len(retryTargets) > 0 {
					if _, retryThisItem := retryTargets[current]; !retryThisItem {
						continue
					}
				}
				item := work[index]
				outputIndex := item.playlistIndex
				if outputIndex <= 0 {
					outputIndex = current
				}
				entry := item.entry
				title := fmt.Sprintf("Item %d", current)
				if entry != nil && entry.Title != "" {
					title = entry.Title
				}
				if !s.acquireItemSlot(workCtx, j, current, title) {
					return
				}
				err := s.safeProcessItem(workCtx, j, entry, current, outputIndex)
				s.releaseItemSlot(j, current)
				if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					continue
				}
				if workCtx.Err() != nil {
					return
				}
				s.recordFailure(j, current, err)
				if errors.Is(err, errLimit) || errors.Is(err, errStorage) {
					fatalMu.Lock()
					if fatal == nil {
						fatal = err
						stopWork()
					}
					fatalMu.Unlock()
					return
				}
			}
		}()
	}
	nextMu.Lock()
	for range initialWorkers {
		spawned++
		spawnWorker()
	}
	nextMu.Unlock()
	workers.Wait()
}

func floatPointer(value float64) *float64 { return &value }

func estimatedItemBudget(j *jobState, video *youtube.Video, format *youtube.Format, selection streamSelection) int64 {
	var estimated int64
	if j.MediaType == "audio" {
		if format == nil || format.ContentLength <= 0 {
			return 0
		}
		if j.AudioFormat == "m4a" {
			estimated = format.ContentLength
		} else {
			if video == nil || video.Duration <= 0 {
				return 0
			}
			bitrate, _ := strconv.Atoi(strings.TrimSuffix(j.AudioBitrate, "k"))
			if bitrate <= 0 {
				bitrate = 192
			}
			encoded := int64(float64(bitrate*1000) * video.Duration.Seconds() / 8)
			margin := max(int64(64*1024), encoded/20)
			estimated = format.ContentLength + encoded + margin
		}
	} else if selection.audio != nil {
		if selection.video == nil || selection.video.ContentLength <= 0 {
			return 0
		}
		kind, _, _ := formatType(selection.video)
		if kind == "video/webm" || selection.kind == "video/x-matroska" {
			if selection.audio.ContentLength <= 0 {
				return 0
			}
			estimated = selection.video.ContentLength + selection.audio.ContentLength
			// The muxer writes a new WebM/MKV container with clusters, cues, and seek
			// metadata, so its output can be larger than the two source tracks.
			// Reserve bounded headroom instead of rejecting a valid final mux.
			estimated += max(int64(1024*1024), estimated/20)
		} else {
			audioBytes := selection.audio.ContentLength
			if selection.audio.AudioChannels > 2 {
				if stereo := stereoAACFormat(video); stereo != nil {
					audioBytes = max(audioBytes, stereo.ContentLength)
				}
			}
			if selection.progressive != nil && selection.progressive.ContentLength > audioBytes {
				audioBytes = selection.progressive.ContentLength
			}
			if audioBytes <= 0 {
				return 0
			}
			estimated = selection.video.ContentLength + audioBytes
			// Remuxing creates sample tables and other MP4 container data.
			// Source lengths alone are not a safe ceiling for the final file.
			estimated += max(int64(1024*1024), estimated/20)
		}
	} else {
		if format == nil || format.ContentLength <= 0 {
			return 0
		}
		estimated = format.ContentLength
	}
	return estimated
}

func (s *server) acquireItemSlot(ctx context.Context, j *jobState, index int, title string) bool {
	for {
		s.mu.Lock()
		if ctx.Err() != nil {
			s.mu.Unlock()
			return false
		}
		limit := s.settings.MaxConcurrentDownloads
		if limit < 1 {
			limit = 1
		}
		if s.activeItems < limit {
			s.activeItems++
			j.ActiveItemCount++
			if j.processingItems == 0 {
				j.Status = "downloading"
			}
			if j.itemProgress == nil {
				j.itemProgress = make(map[int]*itemProgress)
			}
			j.itemProgress[index] = &itemProgress{title: title, progressAt: time.Now()}
			s.refreshQueueItemLocked(j, index)
			s.refreshProgressLocked(j)
			s.publishJobEventLocked("job-status", j)
			s.mu.Unlock()
			return true
		}
		changed := s.scheduleChanged
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return false
		case <-changed:
		}
	}
}

func (s *server) releaseItemSlot(j *jobState, index int) {
	s.mu.Lock()
	progress := j.itemProgress[index]
	delete(j.itemProgress, index)
	if j.ActiveItemCount > 0 {
		j.ActiveItemCount--
	}
	if s.activeItems > 0 && (progress == nil || !progress.slotReleased) {
		s.activeItems--
	}
	s.refreshQueueItemLocked(j, index)
	s.refreshProgressLocked(j)
	s.publishJobProgressLocked(j, index)
	s.notifySchedulerLocked()
	s.mu.Unlock()
}

func (s *server) setItemMetadata(j *jobState, index int, video *youtube.Video) {
	if video == nil {
		return
	}
	s.mu.Lock()
	if index > 0 && index <= len(j.Items) {
		item := &j.Items[index-1]
		item.VideoID = video.ID
		item.Title = video.Title
		item.Author = video.Author
		item.DurationSeconds = int64(video.Duration.Seconds())
		item.ThumbnailURL = safeThumbnailURL(video.Thumbnails)
	}
	if progress := j.itemProgress[index]; progress != nil {
		progress.title = video.Title
		s.refreshProgressLocked(j)
	}
	s.refreshQueueItemLocked(j, index)
	s.persistJobLocked(j)
	s.mu.Unlock()
}

func (s *server) setProcessing(j *jobState, index int, processing bool) {
	s.mu.Lock()
	if processing {
		j.processingItems++
	} else if j.processingItems > 0 {
		j.processingItems--
	}
	if item := j.itemProgress[index]; item != nil {
		item.processing = processing
	}
	if j.processingItems > 0 {
		j.Status = "processing"
	} else if j.ActiveItemCount > 0 {
		j.Status = "downloading"
	}
	s.refreshQueueItemLocked(j, index)
	s.publishJobEventLocked("job-status", j)
	s.mu.Unlock()
}

func makeQueueItem(index, playlistIndex int, entry *youtube.PlaylistEntry) queueItem {
	item := queueItem{Index: index, PlaylistIndex: playlistIndex, Title: fmt.Sprintf("Item %d", index), Status: "queued"}
	if entry != nil {
		item.VideoID = entry.ID
		if entry.Title != "" {
			item.Title = entry.Title
		}
		item.Author = entry.Author
		item.DurationSeconds = int64(entry.Duration.Seconds())
		item.ThumbnailURL = safeThumbnailURL(entry.Thumbnails)
	}
	return item
}

func (s *server) setQueueItems(j *jobState, work []playlistWorkItem, retryTargets map[int]struct{}) {
	s.mu.Lock()
	// Initial queue setup never reuses previous item state. Avoid reading
	// the old mutable item array during cancellation/initialization; only
	// retries need a detached copy of the previous status and output IDs.
	var previous []queueItem
	if len(retryTargets) > 0 {
		previous = cloneQueueItems(j.Items)
	}
	items := make([]queueItem, len(work))
	for index, selected := range work {
		playlistIndex := 0
		if j.Kind == "playlist" {
			playlistIndex = selected.playlistIndex
		}
		items[index] = makeQueueItem(index+1, playlistIndex, selected.entry)
		_, items[index].RetryRequested = retryTargets[index+1]
		if len(retryTargets) > 0 && !items[index].RetryRequested && index < len(previous) {
			items[index].Status = previous[index].Status
			items[index].Error = previous[index].Error
			items[index].Progress = previous[index].Progress
			items[index].DownloadedBytes = previous[index].DownloadedBytes
			items[index].TotalBytes = previous[index].TotalBytes
			items[index].FileID = previous[index].FileID
			items[index].FileIDs = append([]string(nil), previous[index].FileIDs...)
		}
	}
	j.Items = items
	s.refreshAllQueueItemsLocked(j)
	s.persistJobLocked(j)
	s.mu.Unlock()
}

func (s *server) refreshAllQueueItemsLocked(j *jobState) {
	failures := make(map[int]string, len(j.Failures))
	for _, failure := range j.Failures {
		if _, exists := failures[failure.Index]; !exists {
			failures[failure.Index] = failure.Error
		}
	}
	for index := range j.Items {
		message, failed := failures[index+1]
		s.refreshQueueItemWithFailureLocked(j, index+1, message, failed)
	}
}

func (s *server) refreshQueueItemLocked(j *jobState, index int) {
	message, failed := "", false
	// Failures are kept ordered by item index, so progress ticks resolve the
	// matching failure with a binary search instead of scanning the full list.
	if position := sort.Search(len(j.Failures), func(i int) bool { return j.Failures[i].Index >= index }); position < len(j.Failures) && j.Failures[position].Index == index {
		message, failed = j.Failures[position].Error, true
	}
	s.refreshQueueItemWithFailureLocked(j, index, message, failed)
}

func (s *server) refreshQueueItemWithFailureLocked(j *jobState, index int, failureMessage string, failed bool) {
	if index < 1 || index > len(j.Items) {
		return
	}
	item := &j.Items[index-1]
	item.WaitingToConvert = false
	if files := itemFiles(j, index); len(files) > 0 {
		file := files[0]
		item.Status = "completed"
		item.Progress = floatPointer(100)
		var totalSize int64
		item.FileIDs = make([]string, 0, len(files))
		for _, output := range files {
			totalSize += output.Size
			item.FileIDs = append(item.FileIDs, output.ID)
		}
		item.DownloadedBytes, item.TotalBytes = totalSize, totalSize
		item.SpeedBytesPerSec, item.ETASeconds = 0, 0
		item.FileID = file.ID
		item.Error = ""
		if file.Title != "" && file.ChapterIndex == 0 {
			item.Title = file.Title
		}
		if file.Author != "" {
			item.Author = file.Author
		}
		if file.DurationSeconds > 0 && file.ChapterIndex == 0 {
			item.DurationSeconds = file.DurationSeconds
		}
		if file.ThumbnailURL != "" {
			item.ThumbnailURL = file.ThumbnailURL
		}
		return
	}
	if failed {
		item.Status, item.Error = "failed", failureMessage
		item.SpeedBytesPerSec, item.ETASeconds = 0, 0
		item.FileID, item.FileIDs = "", nil
		return
	}
	if progress := j.itemProgress[index]; progress != nil {
		item.Status = "downloading"
		if progress.processing {
			item.Status = "processing"
		}
		item.WaitingToConvert = progress.processing && progress.waiting
		item.Progress = nil
		if progress.total > 0 {
			value := min(100.0, 100*float64(progress.downloaded)/float64(progress.total))
			item.Progress = &value
		}
		item.DownloadedBytes, item.TotalBytes = progress.downloaded, progress.total
		item.SpeedBytesPerSec = progress.speed
		item.ETASeconds = 0
		if progress.total > progress.downloaded && progress.speed > 0 {
			item.ETASeconds = (progress.total - progress.downloaded) / progress.speed
		}
		item.Error, item.FileID, item.FileIDs = "", "", nil
		return
	}
	item.SpeedBytesPerSec, item.ETASeconds = 0, 0
	retryMode := false
	for _, candidate := range j.Items {
		if candidate.RetryRequested {
			retryMode = true
			break
		}
	}
	if retryMode && !item.RetryRequested && (item.Status == "failed" || item.Status == "cancelled") {
		return
	}
	item.FileID, item.FileIDs = "", nil
	switch {
	case j.pauseRequested || j.Status == "paused":
		item.Status = "paused"
	case j.cancelRequested || j.Status == "cancelled":
		item.Status = "cancelled"
	case j.Status == "partial" && item.Status == "cancelled":
		item.Status, item.Error = "cancelled", ""
	case j.Status == "failed" || (j.Status == "partial" && j.Error != ""):
		item.Status, item.Error = "failed", j.Error
	default:
		item.Status, item.Error = "queued", ""
	}
}

func (s *server) refreshProgressLocked(j *jobState) {
	indices := make([]int, 0, len(j.itemProgress))
	for index := range j.itemProgress {
		indices = append(indices, index)
	}
	sort.Ints(indices)
	var downloaded, total, speed int64
	totalKnown := len(indices) > 0
	titles := make([]string, 0, len(indices))
	for _, index := range indices {
		item := j.itemProgress[index]
		if item.title != "" {
			titles = append(titles, item.title)
		}
		downloaded += item.downloaded
		speed += item.speed
		if item.total > 0 {
			total += item.total
		} else {
			totalKnown = false
		}
	}
	j.ActiveItemCount = len(indices)
	if len(titles) > 0 {
		j.CurrentItem = titles[0]
		if len(titles) > 1 {
			j.CurrentItem += fmt.Sprintf(" + %d more", len(titles)-1)
		}
	}
	j.DownloadedBytes, j.SpeedBytesPerSec = downloaded, speed
	j.TotalBytes, j.ETASeconds = 0, 0
	if totalKnown {
		j.TotalBytes = total
		if total > 0 {
			j.Progress = floatPointer(min(100.0, 100*float64(downloaded)/float64(total)))
		}
		if total > downloaded && speed > 0 {
			j.ETASeconds = (total - downloaded) / speed
		}
	} else if len(indices) > 0 {
		j.Progress = nil
	}
}

func (s *server) updateProgress(j *jobState, index int, downloaded, total int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if j.itemProgress == nil {
		j.itemProgress = make(map[int]*itemProgress)
	}
	item := j.itemProgress[index]
	if item == nil {
		item = &itemProgress{progressAt: time.Now()}
		j.itemProgress[index] = item
	}
	now := time.Now()
	if total > 0 {
		item.total = total
	}
	if downloaded < item.progressBytes {
		item.progressAt, item.progressBytes, item.speed = now, downloaded, 0
	}
	item.downloaded = downloaded
	if elapsed := now.Sub(item.progressAt).Seconds(); elapsed > 0.2 && downloaded >= item.progressBytes {
		item.speed = int64(float64(downloaded-item.progressBytes) / elapsed)
		item.progressAt, item.progressBytes = now, downloaded
	}
	s.refreshQueueItemLocked(j, index)
	s.refreshProgressLocked(j)
	if j.progressEventAt.IsZero() || now.Sub(j.progressEventAt) >= 200*time.Millisecond || (total > 0 && downloaded >= total) {
		item.eventAt = now
		j.progressEventAt = now
		s.publishJobProgressLocked(j, index)
	}
}

func (s *server) processItem(ctx context.Context, j *jobState, entry *youtube.PlaylistEntry, current, outputIndex int) error {
	s.mu.Lock()
	completed := cloneMediaFiles(itemFiles(j, current))
	s.mu.Unlock()
	if len(completed) > 0 {
		valid := true
		for _, file := range completed {
			if !s.validCompletedFile(j, file) {
				valid = false
				break
			}
		}
		if valid {
			s.mu.Lock()
			if progress := j.itemProgress[current]; progress != nil {
				var size int64
				for _, file := range completed {
					size += file.Size
				}
				progress.downloaded, progress.total = size, size
			}
			s.refreshProgressLocked(j)
			s.mu.Unlock()
			return nil
		}
		s.mu.Lock()
		// Only remove the group if it was not replaced while validating.
		currentFiles := itemFiles(j, current)
		unchanged := len(currentFiles) == len(completed)
		if unchanged {
			for i := range currentFiles {
				if currentFiles[i].ID != completed[i].ID || currentFiles[i].Size != completed[i].Size {
					unchanged = false
					break
				}
			}
		}
		if unchanged {
			delete(j.fileItems, current)
			delete(j.fileGroups, current)
			s.rebuildFilesLocked(j)
			s.persistJobLocked(j)
		}
		s.mu.Unlock()
	}
	if entry == nil || !videoID.MatchString(entry.ID) {
		return errMetadata
	}
	engine := s.operationEngine()
	var video *youtube.Video
	var err error
	metadataCtx, cancelMetadata := context.WithTimeout(ctx, metadataTimeout)
	if j.Kind == "video" {
		video, err = engine.GetVideoContext(metadataCtx, j.URL)
	} else {
		video, err = engine.VideoFromPlaylistEntryContext(metadataCtx, entry)
	}
	cancelMetadata()
	if err != nil || video == nil || video.ID != entry.ID {
		if err != nil {
			if deadlineErr := itemDeadlineError(ctx, metadataCtx, err); deadlineErr != err {
				return deadlineErr
			}
		} else if ctx.Err() != nil {
			return ctx.Err()
		} else if errors.Is(metadataCtx.Err(), context.DeadlineExceeded) {
			return errItemTimeout
		}
		return errMetadata
	}
	if extractor, ok := engine.(interface{ FallbackUsed() bool }); ok && extractor.FallbackUsed() {
		s.noteExtractionFallback(j)
	}
	s.setItemMetadata(j, current, video)
	var selection streamSelection
	var format *youtube.Format
	var extension string
	manifestFallback := false
	if j.MediaType == "audio" {
		format, extension, err = selectAudioFormatForTarget(video, j.AudioFormat)
		if errors.Is(err, errNoAudio) && (video.DASHManifestURL != "" || video.HLSManifestURL != "") {
			manifestFallback = true
			err = nil
		}
	} else {
		selection, err = selectFormatForStrategy(video, j.Quality, j.VideoStrategy)
		if err == nil && selection.preferenceFallback != "" {
			s.noteCodecPreferenceFallback(j, selection.preferenceFallback)
		}
		if errors.Is(err, errManifest) && (video.HLSManifestURL != "" || video.DASHManifestURL != "") {
			manifestFallback = true
			err = nil
		}
	}
	if err != nil {
		return err
	}
	splitChapters := j.MediaType == "audio" && !manifestFallback && j.SplitByChapter && j.AudioFormat == "mp3" && len(parseDescriptionChapters(video.Description, video.Duration)) > 1
	if j.MediaType == "audio" && j.SubtitleLanguage == "" && !splitChapters {
		if existing, ok := s.store.findPublishedAudio(j, video.ID); ok {
			if s.reuseLibraryAudio(ctx, j, existing, current) {
				return nil
			}
		}
	}
	requested := estimatedItemBudget(j, video, format, selection)
	// Transfer helpers retain signed file-size bounds, without a job quota.
	budget := int64(math.MaxInt64)
	bandwidthLimit := int64(0)
	if s.bandwidth != nil {
		bandwidthLimit = s.bandwidth.Limit()
	}
	transferCtx, cancelTransfer := itemTransferContext(ctx, video, requested, bandwidthLimit)
	defer cancelTransfer()
	var files []mediaFile
	if j.MediaType == "audio" {
		if manifestFallback {
			var file mediaFile
			file, err = s.transferManifestAudio(transferCtx, j, video, current, outputIndex, budget)
			files = []mediaFile{file}
		} else if splitChapters {
			files, err = s.transferChapterMP3(transferCtx, j, engine, video, format, extension, current, outputIndex, budget)
		} else if j.AudioFormat == "m4a" {
			var file mediaFile
			file, err = s.transferOriginalAudio(transferCtx, j, engine, video, format, current, outputIndex, budget)
			files = []mediaFile{file}
		} else {
			var file mediaFile
			file, err = s.transferAudio(transferCtx, j, engine, video, format, extension, current, outputIndex, budget)
			files = []mediaFile{file}
		}
	} else if manifestFallback {
		var file mediaFile
		file, err = s.transferManifest(transferCtx, j, video, current, outputIndex, budget)
		files = []mediaFile{file}
	} else {
		var file mediaFile
		file, err = s.transfer(transferCtx, j, engine, video, selection, current, outputIndex, budget)
		files = []mediaFile{file}
	}
	if err != nil {
		return itemDeadlineError(ctx, transferCtx, err)
	}
	if len(files) == 0 {
		return errAudioConvert
	}
	// Network transfer is complete for all paths (including progressive video,
	// original audio, and single-file HLS). Free the download slot before
	// metadata tagging, sidecar download, and output publication.
	s.releaseDownloadSlot(j, current)
	committed := false
	defer func() {
		if committed {
			return
		}
		for _, file := range files {
			if file.ManagedAvailable {
				_ = os.Remove(filepath.Join(j.dir, file.Name))
			}
			if file.PublishedAvailable {
				_ = os.Remove(file.OutputPath)
			}
			if file.Subtitle != nil {
				_ = os.Remove(filepath.Join(j.dir, file.Subtitle.Name))
				if file.Subtitle.OutputPath != "" {
					_ = os.Remove(file.Subtitle.OutputPath)
				}
			}
		}
	}()
	formatForName := format
	if j.MediaType != "audio" {
		formatForName = selection.video
	}
	for index := range files {
		file := &files[index]
		if j.MediaType != "audio" {
			applyVideoMetadata(file, video)
			file.Category = j.Category
			file.ManagedAvailable = true
			if !file.ThumbnailLocalAvailable {
				s.captureThumbnail(ctx, j, file)
			}
		} else if !video.PublishDate.IsZero() && file.PublishDate == "" {
			file.PublishDate = video.PublishDate.UTC().Format("2006-01-02")
		}
		if file.SourceItemIndex == 0 {
			file.SourceItemIndex = current
		}
		if supportsContainerMetadata(file.MimeType) {
			taggedSize, embeddedInPlace, tagErr := tryEmbedContainerMetadataInPlace(transferCtx, j, *file, video.ID, budget)
			if tagErr == nil && !embeddedInPlace {
				const largeMetadataRewriteThreshold = 16 << 20
				throttled := file.Size >= largeMetadataRewriteThreshold
				if throttled && !s.acquireConversionSlot(transferCtx) {
					return itemDeadlineError(ctx, transferCtx, transferCtx.Err())
				}
				taggedSize, tagErr = rewriteContainerMetadata(transferCtx, j, *file, video.ID, budget)
				if throttled {
					s.endConversion()
				}
			}
			if tagErr != nil {
				if errors.Is(tagErr, errStorage) || errors.Is(tagErr, context.Canceled) || errors.Is(tagErr, context.DeadlineExceeded) {
					return tagErr
				}
				log.Printf("container metadata was not embedded for %s: %v", file.Name, tagErr)
			} else {
				file.Size = taggedSize
			}
		}
		file.naming.ID = video.ID
		file.naming.UploadDate = file.PublishDate
		file.naming.Index = strconv.Itoa(outputIndex)
		if j.Kind == "playlist" {
			file.naming.Playlist = j.Title
		}
		if file.naming.FPS == "" && formatForName != nil && formatForName.FPS > 0 {
			file.naming.FPS = strconv.Itoa(formatForName.FPS)
		}
		if file.naming.Codec == "" && formatForName != nil {
			file.naming.Codec = namingCodec(formatForName.MimeType)
		}
		if j.MediaType == "audio" && j.AudioFormat == "mp3" {
			file.naming.Codec = "mp3"
		}
		if err := s.publishOutput(j, file); err != nil {
			return errStorage
		}
		if err := os.Remove(filepath.Join(j.dir, file.Name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return errStorage
		}
		file.ManagedAvailable = false
	}
	if j.SubtitleLanguage != "" && len(files) == 1 {
		file := &files[0]
		s.captureSubtitle(ctx, j, file, video, maxCaptionBytes)
		if file.Subtitle != nil && file.Subtitle.ManagedAvailable {
			if err := publishSubtitleOutput(j, file); err != nil {
				file.SubtitleError = "Caption sidecar could not be saved next to the media file"
			}
		}
		if file.Subtitle != nil && file.Subtitle.ManagedAvailable {
			if err := os.Remove(filepath.Join(j.dir, file.Subtitle.Name)); err != nil && !errors.Is(err, os.ErrNotExist) {
				file.SubtitleError = "Caption temporary file could not be removed"
			} else {
				file.Subtitle.ManagedAvailable = false
			}
		}
	} else if j.SubtitleLanguage != "" {
		for index := range files {
			files[index].SubtitleError = "Captions remain unsplit when audio is split by chapter"
		}
	}
	s.mu.Lock()
	setItemFiles(j, current, files)
	s.rebuildFilesLocked(j)
	s.refreshQueueItemLocked(j, current)
	if j.TotalCount == nil || j.CompletedCount >= *j.TotalCount {
		progress := 100.0
		j.Progress = &progress
	} else {
		s.refreshProgressLocked(j)
	}
	s.persistJobLocked(j)
	s.publishJobEventLocked("job-file-finalized", j)
	s.mu.Unlock()
	committed = true
	return nil
}

// reuseLibraryAudio records an already published track for this item instead of
// downloading and encoding it again. The new Library entry shares the published
// file, so no "(2)" copy is created.
func (s *server) reuseLibraryAudio(ctx context.Context, j *jobState, existing mediaFile, current int) bool {
	file := existing
	file.ID = randomID(16)
	file.ManagedAvailable = false
	file.ThumbnailLocalAvailable, file.ThumbnailMimeType = false, ""
	file.Subtitle, file.SubtitleError = nil, ""
	file.SourceItemIndex = current
	if j.Category != "" {
		file.Category = j.Category
	}
	s.captureThumbnail(ctx, j, &file)
	cleanupThumbnail := func() {
		if file.ThumbnailLocalAvailable {
			if path, pathErr := thumbnailPath(j, file); pathErr == nil {
				_ = os.Remove(path)
			}
		}
	}
	// Validate the published file outside s.mu, then re-check under the lock
	// that no concurrent deletion claimed the path before recording the new
	// reference.
	verified, err := openLibraryMedia(j, file)
	if err != nil {
		cleanupThumbnail()
		return false
	}
	_ = verified.Close()
	s.mu.Lock()
	if j.removed || j.deleting || s.jobs[j.ID] != j {
		s.mu.Unlock()
		cleanupThumbnail()
		return false
	}
	paths := []string{file.OutputPath}
	if file.OutputPath == "" && file.OutputRelativePath != "" {
		paths = append(paths, filepath.Join(j.DownloadLocation, filepath.FromSlash(file.OutputRelativePath)))
	}
	for _, path := range paths {
		if s.pathPendingDeletionLocked(path) {
			s.mu.Unlock()
			cleanupThumbnail()
			return false
		}
	}
	setItemFiles(j, current, []mediaFile{file})
	s.rebuildFilesLocked(j)
	s.refreshQueueItemLocked(j, current)
	if j.TotalCount == nil || j.CompletedCount >= *j.TotalCount {
		j.Progress = floatPointer(100)
	} else {
		s.refreshProgressLocked(j)
	}
	s.persistJobLocked(j)
	s.publishJobEventLocked("job-file-finalized", j)
	s.mu.Unlock()
	return true
}

// Capped transfers share a global limiter and can legitimately wait for other
// items. Their request idle deadlines and optional job timeout bound stalls.
func itemTransferContext(ctx context.Context, video *youtube.Video, expectedBytes, bandwidthLimit int64) (context.Context, context.CancelFunc) {
	if bandwidthLimit > 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, itemTransferTimeout(video, expectedBytes, 0))
}

func itemTransferTimeout(video *youtube.Video, expectedBytes, bandwidthLimit int64) time.Duration {
	rate := int64(defaultTransferRate)
	if bandwidthLimit > 0 {
		rate = bandwidthLimit
	}
	byteSeconds := float64(max(int64(0), expectedBytes)) / float64(rate) * 2
	durationSeconds := 0.0
	if video != nil && video.Duration > 0 {
		durationSeconds = video.Duration.Seconds() * 4
	}
	seconds := max(float64(minimumItemTimeout.Seconds()), byteSeconds+itemTimeoutOverhead.Seconds(), durationSeconds+itemTimeoutOverhead.Seconds())
	if seconds >= maximumItemTimeout.Seconds() {
		return maximumItemTimeout
	}
	return time.Duration(seconds * float64(time.Second))
}

func (s *server) safeProcessItem(ctx context.Context, j *jobState, entry *youtube.PlaylistEntry, current, outputIndex int) (err error) {
	defer func() {
		if recover() != nil {
			err = errNative
		}
	}()
	return s.processItem(ctx, j, entry, current, outputIndex)
}

func (s *server) rebuildFilesLocked(j *jobState) {
	groups := groupedJobFiles(j)
	indices := make([]int, 0, len(groups))
	for index := range groups {
		indices = append(indices, index)
	}
	sort.Ints(indices)
	j.Files = make([]mediaFile, 0, len(indices))
	for _, index := range indices {
		j.Files = append(j.Files, groups[index]...)
	}
	j.CompletedCount = len(indices)
}

func itemFiles(j *jobState, index int) []mediaFile {
	if j == nil {
		return nil
	}
	if group := j.fileGroups[index]; len(group) > 0 {
		return group
	}
	if file, ok := j.fileItems[index]; ok {
		return []mediaFile{file}
	}
	return nil
}

func setItemFiles(j *jobState, index int, files []mediaFile) {
	if j.fileItems == nil {
		j.fileItems = make(map[int]mediaFile)
	}
	if j.fileGroups == nil {
		j.fileGroups = make(map[int][]mediaFile)
	}
	if len(files) == 0 {
		delete(j.fileItems, index)
		delete(j.fileGroups, index)
		return
	}
	for i := len(j.Failures) - 1; i >= 0; i-- {
		if j.Failures[i].Index == index {
			j.Failures = append(j.Failures[:i], j.Failures[i+1:]...)
		}
	}
	j.fileItems[index] = files[0]
	j.fileGroups[index] = append([]mediaFile(nil), files...)
}

func syncStoredFile(j *jobState, file mediaFile) {
	for itemIndex, saved := range j.fileItems {
		if saved.ID == file.ID {
			j.fileItems[itemIndex] = file
		}
	}
	for itemIndex := range j.fileGroups {
		for groupIndex := range j.fileGroups[itemIndex] {
			if j.fileGroups[itemIndex][groupIndex].ID == file.ID {
				j.fileGroups[itemIndex][groupIndex] = file
			}
		}
	}
}

func (s *server) transferAudio(ctx context.Context, j *jobState, engine nativeClient, video *youtube.Video, format *youtube.Format, extension string, queueIndex, outputIndex int, budget int64) (result mediaFile, err error) {
	if budget <= 0 || (format.ContentLength > 0 && format.ContentLength > budget) {
		return result, errLimit
	}
	result = mediaFile{ID: randomID(16), Name: fmt.Sprintf("%06d-%s.mp3", outputIndex, video.ID), MimeType: "audio/mpeg", MediaType: "audio", naming: namingValues{Codec: "mp3"}}
	applyVideoMetadata(&result, video)
	result.Category = j.Category
	result.ManagedAvailable = true
	defer func() {
		if err != nil && result.ThumbnailLocalAvailable {
			if path, pathErr := thumbnailPath(j, result); pathErr == nil {
				_ = os.Remove(path)
			}
			result.ThumbnailLocalAvailable = false
		}
	}()
	finishThumbnail := s.startAudioThumbnail(ctx, j, &result)
	defer func() { finishThumbnail(err) }()
	finalPath := filepath.Join(j.dir, result.Name)
	sourcePath := filepath.Join(j.dir, fmt.Sprintf("%06d-%s.source.%s", outputIndex, video.ID, extension))
	outputPart := finalPath + ".part"
	_ = os.Remove(finalPath)
	_ = os.Remove(outputPart)
	defer func() {
		if removeErr := os.Remove(outputPart); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) && err == nil {
			err = errStorage
		}
		if err != nil && !s.keepPartial(j) {
			if removeErr := os.Remove(sourcePath); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
				err = errors.Join(err, errStorage)
			}
			if checkpointErr := s.deleteDownloadPart(j, queueIndex, "mp3-source"); checkpointErr != nil {
				err = errors.Join(err, errStorage)
			}
		}
	}()
	sourceSize, err := s.downloadSource(ctx, j, engine, video, format, sourcePath, "mp3-source", queueIndex, budget, func(written int64) {
		s.updateProgress(j, queueIndex, written, format.ContentLength)
	})
	if err != nil {
		return result, err
	}
	outputBudget := budget - sourceSize
	if outputBudget <= 0 {
		return result, errLimit
	}
	s.updateProgress(j, queueIndex, sourceSize, estimatedItemBudget(j, video, format, streamSelection{}))
	if ctx.Err() != nil {
		return result, ctx.Err()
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
	s.mu.Lock()
	if j.TotalCount == nil || *j.TotalCount <= 1 {
		j.Progress = floatPointer(99)
	}
	s.persistJobLocked(j)
	s.mu.Unlock()
	source, openErr := os.Open(sourcePath)
	if openErr != nil {
		_ = output.Close()
		return result, errStorage
	}
	finishThumbnail(nil)
	tag, tagErr := buildID3v23Tag(mp3MetadataFor(j, result, video.ID, outputIndex))
	if tagErr != nil {
		tag = nil // Metadata is best-effort; never fail playable audio over tags.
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
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	if _, statErr := os.Lstat(finalPath); !errors.Is(statErr, os.ErrNotExist) {
		return result, errStorage
	}
	if durableRename(outputPart, finalPath) != nil {
		return result, errStorage
	}
	if removeErr := os.Remove(sourcePath); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
		return result, errStorage
	}
	if checkpointErr := s.deleteDownloadPart(j, queueIndex, "mp3-source"); checkpointErr != nil {
		return result, errStorage
	}
	result.Size = outputSize
	s.updateProgress(j, queueIndex, sourceSize+outputSize, sourceSize+outputSize)
	return result, nil
}

func (s *server) transferOriginalAudio(ctx context.Context, j *jobState, engine nativeClient, video *youtube.Video, format *youtube.Format, queueIndex, outputIndex int, budget int64) (result mediaFile, err error) {
	if budget <= 0 || (format.ContentLength > 0 && format.ContentLength > budget) {
		return result, errLimit
	}
	ext := "m4a"
	outMime := "audio/mp4"
	if kind, _, ok := formatType(format); ok && kind == "audio/webm" {
		ext = "webm"
		outMime = "audio/webm"
	}
	result = mediaFile{ID: randomID(16), Name: fmt.Sprintf("%06d-%s.%s", outputIndex, video.ID, ext), MimeType: outMime, MediaType: "audio", naming: formatNamingValues(format)}
	applyVideoMetadata(&result, video)
	result.Category = j.Category
	result.ManagedAvailable = true
	defer func() {
		if err != nil && result.ThumbnailLocalAvailable {
			if path, pathErr := thumbnailPath(j, result); pathErr == nil {
				_ = os.Remove(path)
			}
			result.ThumbnailLocalAvailable = false
		}
	}()

	finishThumbnail := s.startAudioThumbnail(ctx, j, &result)
	defer func() { finishThumbnail(err) }()
	finalPath := filepath.Join(j.dir, result.Name)
	if existing, openErr := openFinal(j.dir, result.Name); openErr == nil {
		info, statErr := existing.Stat()
		_ = existing.Close()
		if statErr == nil && format.ContentLength > 0 && info.Size() == format.ContentLength {
			result.Size = info.Size()
			if err := s.deleteDownloadPart(j, queueIndex, "m4a"); err != nil {
				return result, errStorage
			}
			return result, nil
		}
		_ = os.Remove(filepath.Join(j.dir, result.Name))
	}
	part := finalPath + ".part"
	rangeFormat := s.resolveRangeFormat(ctx, engine, video, format)
	if rangeFormat.ContentLength > 0 && rangeFormat.URL != "" {
		result.Size, err = s.downloadSource(ctx, j, engine, video, rangeFormat, part, "m4a", queueIndex, budget, func(written int64) {
			s.updateProgress(j, queueIndex, written, format.ContentLength)
		})
		if err != nil {
			return result, err
		}
		if err := durableRename(part, finalPath); err != nil {
			return result, errStorage
		}
		if err := s.deleteDownloadPart(j, queueIndex, "m4a"); err != nil {
			return result, errStorage
		}
		return result, nil
	}
	_ = os.Remove(part)
	stream, reported, streamErr := engine.GetStreamContext(ctx, video, format)
	if stream == nil {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		return result, errRead
	}
	var closeOnce sync.Once
	closeStream := func() { closeOnce.Do(func() { _ = stream.Close() }) }
	stopClose := context.AfterFunc(ctx, closeStream)
	defer func() { stopClose(); closeStream() }()
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	if streamErr != nil {
		return result, errRead
	}
	expected := format.ContentLength
	if reported > 0 {
		if expected > 0 && reported != expected {
			return result, errLength
		}
		expected = reported
	}
	if expected > budget {
		return result, errLimit
	}
	if expected <= 0 {
		s.mu.Lock()
		if !strings.Contains(j.Note, unknownLengthNote) {
			j.Note += " " + unknownLengthNote
		}
		s.mu.Unlock()
	}
	output, openErr := os.OpenFile(part, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if openErr != nil {
		return result, errStorage
	}
	finalized := false
	defer func() {
		_ = output.Close()
		if !finalized && !s.keepPartial(j) {
			if removeErr := os.Remove(part); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) && err == nil {
				err = errStorage
			}
		}
	}()
	result.Size, err = copyStream(ctx, output, s.bandwidthReader(ctx, newIdleDeadlineReader(stream, transferIdleTimeout, closeStream)), budget, expected, func(written int64) {
		s.updateProgress(j, queueIndex, written, expected)
	})
	if err != nil {
		return result, err
	}
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	if result.Size <= 0 || (expected > 0 && result.Size != expected) {
		return result, errLength
	}
	if _, statErr := os.Lstat(finalPath); !errors.Is(statErr, os.ErrNotExist) {
		return result, errStorage
	}
	if syncCloseRename(output, part, finalPath) != nil {
		return result, errStorage
	}
	finalized = true
	s.updateProgress(j, queueIndex, result.Size, result.Size)
	return result, nil
}

func (s *server) validCompletedFile(j *jobState, file mediaFile) bool {
	f, err := openCompletedMedia(j, file)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	return err == nil && info.Size() == file.Size
}

func (s *server) keepPartial(j *jobState) bool {
	s.mu.Lock()
	paused, cancelled := j.pauseRequested, j.cancelRequested
	s.mu.Unlock()
	if paused {
		return true
	}
	if s.ctx == nil || s.ctx.Err() == nil {
		return false
	}
	return !cancelled
}

func (s *server) recordFailure(j *jobState, index int, err error) {
	message := "Download interrupted"
	for _, safe := range []error{errMetadata, errPlaylist, errCombined, errManifest, errStreamAuthorization, errStreamExpired, errStreamRateLimited, errRead, errLength, errMux, errStorage, errLimit, errItemReservation, errNative, errNoAudio, errAudioConvert, errItemTimeout} {
		if errors.Is(err, safe) {
			message = safe.Error()
			break
		}
	}
	s.mu.Lock()
	position := sort.Search(len(j.Failures), func(i int) bool { return j.Failures[i].Index > index })
	j.Failures = append(j.Failures, itemFailure{})
	copy(j.Failures[position+1:], j.Failures[position:])
	j.Failures[position] = itemFailure{Index: index, Error: message}
	s.refreshQueueItemLocked(j, index)
	s.persistJobLocked(j)
	s.publishJobEventLocked("job-error", j)
	s.mu.Unlock()
}

func (s *server) finish(ctx context.Context, j *jobState, fatal error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j.cancel, j.done = nil, time.Now()
	j.Status = "failed"
	if len(j.Files) > 0 {
		j.Status = "partial"
	}
	switch {
	case j.persistenceFailed:
		j.Status = "failed"
		if len(j.Files) > 0 {
			j.Status = "partial"
		}
		j.Error = "Could not save job state; download stopped"
	case j.pauseRequested && !j.cancelRequested:
		j.Status, j.Error, j.done = "paused", "Paused. The current playlist item may restart when resumed.", time.Time{}
	case s.ctx.Err() != nil && !j.cancelRequested:
		j.Status, j.Error, j.done = "queued", "Download paused; it will resume when the app restarts", time.Time{}
	case j.cancelRequested:
		j.Status, j.Error = "cancelled", "Download cancelled; only finalized files are available"
		if err := s.persistOperationLocked("delete resumable download state", j.ID, func(store *jobStore) error {
			return store.deletePartsForJob(j.ID)
		}); err != nil {
			s.recordPersistenceFailure("delete resumable download state", j.ID, err)
		} else {
			s.recordPersistenceSuccess()
		}
		// A concurrent delete may have claimed this terminal job while the
		// mutex was released above. Eviction alone does not delete the durable
		// row, so only skip persistence for a genuine removal or pending delete.
		if j.removed || j.jobRemovalPending {
			return
		}
	case ctx.Err() != nil:
		j.Error = "Job timeout reached; remaining entries were not downloaded"
	case fatal != nil:
		j.Error = fatal.Error()
	case len(j.Failures) > 0:
		j.Error = fmt.Sprintf("%d entry/entries failed; first failure at item %d: %s", len(j.Failures), j.Failures[0].Index, j.Failures[0].Error)
	case j.TotalCount == nil || *j.TotalCount != j.CompletedCount || j.CompletedCount == 0:
		j.Error = "No complete output, or not every exposed entry was downloaded"
	default:
		j.Status, j.Error = "completed", ""
	}
	s.refreshAllQueueItemsLocked(j)
	if terminal(j.Status) {
		for index := range j.Items {
			j.Items[index].RetryRequested = false
		}
	}
	s.persistJobLocked(j)
	if j.Error != "" {
		s.publishJobEventLocked("job-error", j)
	}
	s.evictTerminalJobLocked(j)
}

func (s *server) transfer(ctx context.Context, j *jobState, engine nativeClient, video *youtube.Video, selection streamSelection, queueIndex, outputIndex int, budget int64) (mediaFile, error) {
	if selection.audio != nil {
		return s.transferAdaptive(ctx, j, engine, video, selection, queueIndex, outputIndex, budget)
	}
	return s.transferProgressive(ctx, j, engine, video, selection.video, selection.kind, queueIndex, outputIndex, budget)
}

func formatNamingValues(format *youtube.Format) namingValues {
	if format == nil {
		return namingValues{}
	}
	values := namingValues{Codec: namingCodec(format.MimeType)}
	if format.FPS > 0 {
		values.FPS = strconv.Itoa(format.FPS)
	}
	if qHeight := formatQualityHeight(format); qHeight > 0 {
		values.Resolution = fmt.Sprintf("%dp", qHeight)
	}
	return values
}

func (s *server) transferProgressive(ctx context.Context, j *jobState, engine nativeClient, video *youtube.Video, format *youtube.Format, kind string, queueIndex, outputIndex int, budget int64) (result mediaFile, err error) {
	if budget <= 0 || format.ContentLength > budget {
		return result, errLimit
	}
	result = mediaFile{ID: randomID(16), Name: fmt.Sprintf("%06d-%s.%s", outputIndex, video.ID, strings.TrimPrefix(kind, "video/")), Height: format.Height, MimeType: kind, naming: formatNamingValues(format)}
	applyVideoMetadata(&result, video)
	defer func() {
		if err != nil && result.ThumbnailLocalAvailable {
			if thumbPath, pathErr := thumbnailPath(j, result); pathErr == nil {
				_ = os.Remove(thumbPath)
			}
			result.ThumbnailLocalAvailable = false
		}
	}()
	finishThumbnail := s.startAudioThumbnail(ctx, j, &result)
	defer func() { finishThumbnail(err) }()
	path := filepath.Join(j.dir, result.Name)
	part := path + ".part"
	rangeFormat := s.resolveRangeFormat(ctx, engine, video, format)
	if rangeFormat.ContentLength > 0 && rangeFormat.URL != "" {
		if existing, openErr := openFinal(j.dir, result.Name); openErr == nil {
			info, statErr := existing.Stat()
			_ = existing.Close()
			if statErr == nil && info.Size() == rangeFormat.ContentLength {
				result.Size = info.Size()
				if err := s.deleteDownloadPart(j, queueIndex, "progressive"); err != nil {
					return result, errStorage
				}
				return result, nil
			}
		}
		if removeErr := os.Remove(path); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			return result, errStorage
		}
		result.Size, err = s.downloadSource(ctx, j, engine, video, rangeFormat, part, "progressive", queueIndex, budget, func(written int64) {
			s.updateProgress(j, queueIndex, written, rangeFormat.ContentLength)
		})
		if err != nil {
			return result, err
		}
		if err := durableRename(part, path); err != nil {
			return result, errStorage
		}
		if err := s.deleteDownloadPart(j, queueIndex, "progressive"); err != nil {
			return result, errStorage
		}
		return result, nil
	}
	stream, reported, streamErr := engine.GetStreamContext(ctx, video, format)
	if stream == nil {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		return result, errRead
	}
	var once sync.Once
	var closeErr error
	closeStream := func() {
		once.Do(func() {
			defer func() {
				if recover() != nil {
					closeErr = errNative
				}
			}()
			closeErr = stream.Close()
		})
	}
	stopClose := context.AfterFunc(ctx, closeStream)
	defer func() { stopClose(); closeStream() }()
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	if streamErr != nil {
		return result, errRead
	}
	expected := format.ContentLength
	if reported > 0 {
		if expected > 0 && reported != expected {
			return result, errLength
		}
		expected = reported
	}
	if expected > budget {
		return result, errLimit
	}
	if expected <= 0 {
		s.mu.Lock()
		if !strings.Contains(j.Note, unknownLengthNote) {
			j.Note += " " + unknownLengthNote
		}
		s.mu.Unlock()
	}
	if existing, openErr := openFinal(j.dir, result.Name); openErr == nil {
		info, statErr := existing.Stat()
		_ = existing.Close()
		if statErr == nil && expected > 0 && info.Size() == expected {
			result.Size = info.Size()
			return result, nil
		}
	}
	if removeErr := os.Remove(path); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
		return result, errStorage
	}
	_ = os.Remove(part)
	f, err := os.OpenFile(part, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return result, errStorage
	}
	finalized := false
	defer func() {
		_ = f.Close()
		if !finalized && !s.keepPartial(j) {
			if removeErr := os.Remove(part); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
				err = errStorage
			}
		}
	}()
	result.Size, err = copyStream(ctx, f, s.bandwidthReader(ctx, newIdleDeadlineReader(stream, transferIdleTimeout, closeStream)), budget, expected, func(written int64) {
		s.updateProgress(j, queueIndex, written, expected)
	})
	closeStream()
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	if err != nil {
		return result, err
	}
	if closeErr != nil {
		return result, errRead
	}
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	if _, e := os.Lstat(path); !errors.Is(e, os.ErrNotExist) {
		return result, errStorage
	}
	if syncCloseRename(f, part, path) != nil {
		return result, errStorage
	}
	finalized = true
	return result, nil
}

func (s *server) transferAdaptive(ctx context.Context, j *jobState, engine nativeClient, video *youtube.Video, selection streamSelection, queueIndex, outputIndex int, budget int64) (mediaFile, error) {
	if selection.kind == "video/x-matroska" {
		return s.transferAdaptiveMKV(ctx, j, engine, video, selection, queueIndex, outputIndex, budget)
	}
	kind, _, ok := formatType(selection.video)
	if ok && kind == "video/webm" {
		return s.transferAdaptiveWebM(ctx, j, engine, video, selection, queueIndex, outputIndex, budget)
	}
	return s.transferAdaptiveMP4(ctx, j, engine, video, selection, queueIndex, outputIndex, budget)
}

func (s *server) transferAdaptiveMKV(ctx context.Context, j *jobState, engine nativeClient, video *youtube.Video, selection streamSelection, queueIndex, outputIndex int, budget int64) (result mediaFile, err error) {
	if selection.video == nil || selection.audio == nil || budget <= 0 {
		return result, errLimit
	}
	result = mediaFile{
		ID: randomID(16), Name: fmt.Sprintf("%06d-%s.mkv", outputIndex, video.ID),
		Height: selection.video.Height, MimeType: "video/x-matroska", naming: formatNamingValues(selection.video),
	}
	applyVideoMetadata(&result, video)
	defer func() {
		if err != nil && result.ThumbnailLocalAvailable {
			if thumbPath, pathErr := thumbnailPath(j, result); pathErr == nil {
				_ = os.Remove(thumbPath)
			}
			result.ThumbnailLocalAvailable = false
		}
	}()
	finishThumbnail := s.startAudioThumbnail(ctx, j, &result)
	defer func() { finishThumbnail(err) }()
	path := filepath.Join(j.dir, result.Name)
	_ = os.Remove(path)
	videoPart := path + ".video.part"
	audioPart := path + ".audio.part"
	outputPart := path + ".part"
	finalized := false
	defer func() {
		if removeErr := os.Remove(outputPart); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) && err == nil {
			err = errStorage
		}
		if !s.keepPartial(j) {
			for _, temporary := range []string{videoPart, audioPart} {
				if removeErr := os.Remove(temporary); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) && err == nil {
					err = errStorage
				}
			}
			for _, key := range []string{"video", "audio"} {
				if deleteErr := s.deleteDownloadPart(j, queueIndex, key); deleteErr != nil && err == nil {
					err = errStorage
				}
			}
		}
		if !finalized {
			_ = os.Remove(path)
		}
	}()

	selection.video = s.resolveRangeFormat(ctx, engine, video, selection.video)
	selection.audio = s.resolveRangeFormat(ctx, engine, video, selection.audio)
	videoKind, _, _ := formatType(selection.video)
	audioKind, _, _ := formatType(selection.audio)

	totalExpected := selection.video.ContentLength + selection.audio.ContentLength
	progressTotal := int64(float64(totalExpected) * 100 / 90)
	var downloaded int64
	progress := func(current int64) {
		if totalExpected <= 0 {
			return
		}
		s.updateProgress(j, queueIndex, downloaded+current, progressTotal)
	}
	fallback := func(cause error) (mediaFile, error) {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		if !adaptiveFallbackAllowed(j, selection) {
			return result, cause
		}
		s.noteAdaptiveFallback(j)
		return s.transferProgressive(ctx, j, engine, video, selection.progressiveFallback, "video/mp4", queueIndex, outputIndex, budget)
	}

	var videoSize, audioSize int64
	var videoBrowserUsed, audioBrowserUsed bool
	videoDone, audioDone := false, false
	canBrowser := s.browserFactory != nil && !s.bandwidthLimited()
	tryNative, checkErr := s.shouldTryNativeAdaptive(j, queueIndex, engine, video.ID, selection.video, selection.audio, videoPart, audioPart)
	if checkErr != nil {
		return result, checkErr
	}
	var nativeVideoErr, nativeAudioErr error
	if tryNative {
		vSize, aSize, vErr, aErr := s.downloadNativeAdaptivePair(ctx, j, engine, video, selection.video, selection.audio, videoPart, audioPart, queueIndex, budget, canBrowser, func(v, a int64) {
			if totalExpected > 0 {
				s.updateProgress(j, queueIndex, v+a, progressTotal)
			}
		})
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		if errors.Is(vErr, errStorage) || errors.Is(aErr, errStorage) {
			return result, errStorage
		}
		if vErr == nil {
			videoSize, videoDone = vSize, true
			downloaded = videoSize
		} else {
			nativeVideoErr = vErr
		}
		if aErr == nil {
			audioSize, audioDone = aSize, true
		} else {
			nativeAudioErr = aErr
		}
		if !videoDone && (!canBrowser || !retryAudioWithBrowser(vErr)) {
			if errors.Is(vErr, errRead) {
				return fallback(vErr)
			}
			return result, vErr
		}
		if videoDone && !audioDone && (!canBrowser || !retryAudioWithBrowser(aErr)) {
			if errors.Is(aErr, errRead) {
				return fallback(aErr)
			}
			return result, aErr
		}
		if !videoDone && canBrowser && retryAudioWithBrowser(vErr) {
			_ = os.Remove(videoPart)
			if err := s.deleteDownloadPart(j, queueIndex, "video"); err != nil {
				return result, errStorage
			}
		}
		if !audioDone && canBrowser && retryAudioWithBrowser(aErr) {
			_ = os.Remove(audioPart)
			if err := s.deleteDownloadPart(j, queueIndex, "audio"); err != nil {
				return result, errStorage
			}
		}
	}

	if !videoDone || !audioDone {
		browserProvider := s.acquireAdaptiveBrowser(ctx)
		if browserProvider != nil {
			defer browserProvider.Close()
		}
		dualUsed := false
		_, dualAttempted := browserProvider.(browserDualTrackProvider)
		if !videoDone && !audioDone && browserProvider != nil {
			videoSize, audioSize, dualUsed, err = s.captureAdaptivePair(ctx, j, engine, video, selection, videoPart, audioPart, queueIndex, budget, func(v, a int64) { s.updateProgress(j, queueIndex, v+a, progressTotal) }, browserProvider)
			if ctx.Err() != nil {
				return result, ctx.Err()
			}
			if errors.Is(err, errStorage) {
				return result, err
			}
			if errors.Is(err, errItemReservation) && browserProvider != nil {
				_ = browserProvider.Close()
				browserProvider = nil
			}
			if dualUsed {
				videoDone, audioDone = true, true
				videoBrowserUsed, audioBrowserUsed = true, true
			}
		}
		if !videoDone || !audioDone {
			rangeBrowserProvider := browserProvider
			if dualAttempted && !videoDone && !audioDone {
				rangeBrowserProvider = nil
			}
			if !videoDone {
				var policy []adaptiveRangePolicy
				if nativeVideoErr != nil {
					policy = []adaptiveRangePolicy{{nativeFailure: nativeVideoErr}}
				}
				videoSize, videoBrowserUsed, err = s.downloadAdaptiveRanges(ctx, j, engine, video, selection.video, videoPart, "video", queueIndex, budget, progress, rangeBrowserProvider, policy...)
				if err != nil {
					if errors.Is(err, errRead) {
						return fallback(err)
					}
					return result, err
				}
				downloaded = videoSize
			}
			if budget-videoSize <= 0 {
				return result, errLimit
			}
			if !audioDone {
				var policy []adaptiveRangePolicy
				if nativeAudioErr != nil {
					policy = []adaptiveRangePolicy{{nativeFailure: nativeAudioErr}}
				}
				audioSize, audioBrowserUsed, err = s.downloadAdaptiveRanges(ctx, j, engine, video, selection.audio, audioPart, "audio", queueIndex, budget-videoSize, progress, rangeBrowserProvider, policy...)
				if err != nil {
					if errors.Is(err, errRead) {
						return fallback(err)
					}
					return result, err
				}
			}
		}
	}
	if videoBrowserUsed || audioBrowserUsed {
		s.noteBrowserAdaptive(j)
	}
	downloaded = videoSize + audioSize
	s.setProcessing(j, queueIndex, true)
	defer s.setProcessing(j, queueIndex, false)
	if !s.beginConversion(ctx, j, queueIndex) {
		return result, ctx.Err()
	}
	defer s.endConversion()
	finishThumbnail(nil)
	cuesReserve := webMMetadataCuesReserve(j, result, video.ID)
	if err := muxMKVForDimensionsWithReserve(ctx, videoPart, audioPart, outputPart, videoKind, audioKind, selection.video.Width, selection.video.Height, cuesReserve); err != nil {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		return fallback(err)
	}
	info, err := os.Stat(outputPart)
	if err != nil || info.Size() <= 0 {
		return result, errLength
	}
	if info.Size() > budget {
		return result, errItemReservation
	}
	if totalExpected > 0 {
		s.updateProgress(j, queueIndex, progressTotal, progressTotal)
	}
	if durableRename(outputPart, path) != nil {
		return result, errStorage
	}
	if err := s.deleteDownloadPart(j, queueIndex, "video"); err != nil {
		return result, errStorage
	}
	if err := s.deleteDownloadPart(j, queueIndex, "audio"); err != nil {
		return result, errStorage
	}
	result.Size = info.Size()
	finalized = true
	return result, nil
}

func (s *server) noteAdaptiveFallback(j *jobState) {
	s.mu.Lock()
	if !strings.Contains(j.Note, adaptiveFallbackNote) {
		j.Note += " " + adaptiveFallbackNote
	}
	s.mu.Unlock()
}

func (s *server) noteAdaptiveMP4AudioFallback(j *jobState) {
	s.mu.Lock()
	if !strings.Contains(j.Note, adaptiveMP4AudioFallbackNote) {
		j.Note += " " + adaptiveMP4AudioFallbackNote
	}
	s.mu.Unlock()
}

func (s *server) noteExtractionFallback(j *jobState) {
	s.mu.Lock()
	if !strings.Contains(j.Note, extractionFallbackNote) {
		j.Note += " " + extractionFallbackNote
	}
	s.mu.Unlock()
}

func (s *server) noteBrowserAdaptive(j *jobState) {
	s.mu.Lock()
	if !strings.Contains(j.Note, browserAdaptiveNote) {
		j.Note += " " + browserAdaptiveNote
	}
	s.mu.Unlock()
}

func (s *server) noteCodecPreferenceFallback(j *jobState, strategy string) {
	note := ""
	switch strategy {
	case "vp9":
		note = vp9PreferenceFallbackNote
	case "av1":
		note = av1PreferenceFallbackNote
	default:
		return
	}
	s.mu.Lock()
	if !strings.Contains(j.Note, note) {
		j.Note += " " + note
	}
	s.mu.Unlock()
}

func downloadAdaptiveMP4Audio(preferred, progressive *youtube.Format, download func(*youtube.Format) error, alternates ...*youtube.Format) (used *youtube.Format, usedFallback bool, err error) {
	if preferred == nil || download == nil {
		return nil, false, errNoAudio
	}
	if preferred.ContentLength <= 0 {
		if progressive == nil || progressive.ContentLength <= 0 {
			return nil, false, errLength
		}
		if err := download(progressive); err != nil {
			return nil, false, err
		}
		return progressive, true, nil
	}
	if err := download(preferred); err == nil {
		return preferred, false, nil
	} else if !errors.Is(err, errRead) {
		return nil, false, err
	}
	for _, alternate := range alternates {
		if alternate == nil || alternate.ContentLength <= 0 || alternate.ItagNo == preferred.ItagNo {
			continue
		}
		if err := download(alternate); err == nil {
			return alternate, true, nil
		} else if !errors.Is(err, errRead) {
			return nil, false, err
		}
	}
	if progressive == nil || progressive.ContentLength <= 0 || progressive.ItagNo == preferred.ItagNo {
		return nil, false, errRead
	}
	if err := download(progressive); err != nil {
		return nil, false, err
	}
	return progressive, true, nil
}

func (s *server) acquireAdaptiveBrowser(ctx context.Context) browserMediaProvider {
	if s.browserFactory == nil || s.bandwidthLimited() {
		return nil
	}
	for attempt := 0; attempt < 2; attempt++ {
		if ctx.Err() != nil {
			return nil
		}
		if attempt > 0 && waitAdaptiveRangeRetry(ctx, attempt) != nil {
			return nil
		}
		provider, err := s.browserFactory(ctx)
		if err == nil && provider != nil {
			return provider
		}
		if provider != nil {
			_ = provider.Close()
		}
		log.Printf("browser acquisition failed attempt=%d error=%v", attempt+1, err)
	}
	return nil
}

// Each capture has its own media deadline and the caller's item deadline bounds
// the whole recovery. Late transport failures deserve the same single fresh-tab
// retry as startup failures; native range URLs may be unavailable as well.
func retryBrowserCapture(ctx context.Context, provider browserMediaProvider, capture func(browserMediaProvider) error, verifiedProgress ...func() int64) error {
	attemptLimit := 2
	var progress func() int64
	if len(verifiedProgress) > 0 && verifiedProgress[0] != nil {
		progress = verifiedProgress[0]
		attemptLimit = 8
	}
	var previous int64
	if progress != nil {
		previous = progress()
	}
	stalledAttempts := 0
	for attempt := 0; attempt < attemptLimit; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		current := provider
		if attempt > 0 {
			if retry, ok := provider.(browserRetryProvider); ok {
				fresh, err := retry.Reopen(ctx)
				if fresh != nil {
					defer fresh.Close()
				}
				if err != nil || fresh == nil {
					return errBrowserUnavailable
				}
				current = fresh
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err := capture(current)
		if err == nil || (!errors.Is(err, errBrowserUnavailable) && !errors.Is(err, errSABRReadyLimit)) {
			return err
		}
		if progress != nil {
			current := progress()
			if current > previous {
				previous = current
				stalledAttempts = 0
			} else {
				stalledAttempts++
			}
			if stalledAttempts >= 2 {
				return errBrowserUnavailable
			}
		}
		if _, canReopen := provider.(browserRetryProvider); canReopen {
			// Detached capture handlers do not stop playback. Release the failed
			// tab before opening another, so it cannot compete for media/session
			// resources while the next attempt reuses its verified checkpoint.
			_ = current.Close()
		}
	}
	return errBrowserUnavailable
}

func (s *server) transferAdaptiveMP4(ctx context.Context, j *jobState, engine nativeClient, video *youtube.Video, selection streamSelection, queueIndex, outputIndex int, budget int64) (result mediaFile, err error) {
	if selection.video == nil || selection.audio == nil || budget <= 0 {
		return result, errLimit
	}
	result = mediaFile{
		ID: randomID(16), Name: fmt.Sprintf("%06d-%s.mp4", outputIndex, video.ID),
		Height: selection.video.Height, MimeType: "video/mp4", naming: formatNamingValues(selection.video),
	}
	applyVideoMetadata(&result, video)
	defer func() {
		if err != nil && result.ThumbnailLocalAvailable {
			if thumbPath, pathErr := thumbnailPath(j, result); pathErr == nil {
				_ = os.Remove(thumbPath)
			}
			result.ThumbnailLocalAvailable = false
		}
	}()
	finishThumbnail := s.startAudioThumbnail(ctx, j, &result)
	defer func() { finishThumbnail(err) }()
	path := filepath.Join(j.dir, result.Name)
	_ = os.Remove(path)
	videoPart := path + ".video.part"
	audioPart := path + ".audio.part"
	outputPart := path + ".part"
	finalized := false
	defer func() {
		for _, temporary := range []string{outputPart} {
			if removeErr := os.Remove(temporary); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) && err == nil {
				err = errStorage
			}
		}
		if !s.keepPartial(j) {
			if removeErr := os.Remove(audioPart); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) && err == nil {
				err = errStorage
			}
			if removeErr := os.Remove(videoPart); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) && err == nil {
				err = errStorage
			}
			for _, key := range []string{"video", "audio"} {
				if deleteErr := s.deleteDownloadPart(j, queueIndex, key); deleteErr != nil && err == nil {
					err = errStorage
				}
			}
		}
		if !finalized {
			_ = os.Remove(path)
		}
	}()
	selection.video = s.resolveRangeFormat(ctx, engine, video, selection.video)
	selection.audio = s.resolveRangeFormat(ctx, engine, video, selection.audio)
	if selection.progressive != nil {
		selection.progressive = s.resolveRangeFormat(ctx, engine, video, selection.progressive)
	}

	audioExpected := selection.audio.ContentLength
	if selection.progressive != nil && selection.progressive.ContentLength > audioExpected {
		audioExpected = selection.progressive.ContentLength
	}
	totalExpected := selection.video.ContentLength + audioExpected
	progressTotal := int64(float64(totalExpected) * 100 / 90)
	var downloaded int64
	progress := func(current int64) {
		if totalExpected <= 0 {
			return
		}
		s.updateProgress(j, queueIndex, downloaded+current, progressTotal)
	}
	var videoSize, audioSize int64
	var browserUsed, audioBrowserUsed bool
	actualAudio := selection.audio
	dualUsed := false
	videoDone := false
	audioDone := false
	var stereoAAC *youtube.Format
	if selection.audio.AudioChannels > 2 {
		stereoAAC = s.resolveRangeFormat(ctx, engine, video, stereoAACFormat(video))
	}
	canBrowser := s.browserFactory != nil && !s.bandwidthLimited()
	tryNative, checkErr := s.shouldTryNativeAdaptive(j, queueIndex, engine, video.ID, selection.video, selection.audio, videoPart, audioPart)
	if checkErr != nil {
		return result, checkErr
	}
	var nativeVideoErr, nativeAudioErr error
	if tryNative {
		vSize, aSize, vErr, aErr := s.downloadNativeAdaptivePair(ctx, j, engine, video, selection.video, selection.audio, videoPart, audioPart, queueIndex, budget, canBrowser, func(v, a int64) {
			if totalExpected > 0 {
				s.updateProgress(j, queueIndex, v+a, progressTotal)
			}
		})
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		if errors.Is(vErr, errStorage) || errors.Is(aErr, errStorage) {
			return result, errStorage
		}
		if vErr == nil {
			videoSize, videoDone = vSize, true
			downloaded = videoSize
		} else {
			nativeVideoErr = vErr
		}
		if aErr == nil {
			audioSize, audioDone = aSize, true
		} else {
			nativeAudioErr = aErr
		}
		if !videoDone && (!canBrowser || !retryAudioWithBrowser(vErr)) {
			if errors.Is(vErr, errRead) && adaptiveFallbackAllowed(j, selection) {
				s.noteAdaptiveFallback(j)
				fallback, fallbackErr := s.transferProgressive(ctx, j, engine, video, selection.progressiveFallback, "video/mp4", queueIndex, outputIndex, budget)
				if fallbackErr == nil {
					finalized = true
				}
				return fallback, fallbackErr
			}
			return result, vErr
		}
		if videoDone && !audioDone && (!canBrowser || !retryAudioWithBrowser(aErr)) {
			// Still allow fallback to stereo/progressive AAC natively on read errors.
			if !errors.Is(aErr, errRead) {
				return result, aErr
			}
		}
		// Never mix a partial native range file with browser SABR fragments.
		if !videoDone && canBrowser && retryAudioWithBrowser(vErr) {
			_ = os.Remove(videoPart)
			if err := s.deleteDownloadPart(j, queueIndex, "video"); err != nil {
				return result, errStorage
			}
		}
		if !audioDone && canBrowser && retryAudioWithBrowser(aErr) {
			_ = os.Remove(audioPart)
			if err := s.deleteDownloadPart(j, queueIndex, "audio"); err != nil {
				return result, errStorage
			}
		}
	}

	var browserProvider browserMediaProvider
	acquireBrowser := func() browserMediaProvider {
		if browserProvider == nil && canBrowser {
			browserProvider = s.acquireAdaptiveBrowser(ctx)
		}
		return browserProvider
	}
	defer func() {
		if browserProvider != nil {
			_ = browserProvider.Close()
		}
	}()

	if !videoDone || !audioDone {
		pairSelection := selection
		dualAttempted := false
		if !videoDone && !audioDone {
			provider := acquireBrowser()
			_, dualAttempted = provider.(browserDualTrackProvider)
			if selection.audio.AudioChannels > 2 && stereoAAC != nil && provider != nil && selection.video.ContentLength > 0 && budget-selection.video.ContentLength > 0 {
				if nativeAudioErr != nil {
					pairSelection.audio = stereoAAC
				} else {
					// Browser playback negotiates stereo, so the multichannel preferred track
					// can only arrive over native ranges. Probe it first: a rejection is cheap,
					// and the verified stereo alternate can then be captured together with the
					// video in one browser pass instead of a second serial pass.
					size, _, probeErr := s.downloadAdaptiveRanges(ctx, j, engine, video, selection.audio, audioPart, "audio", queueIndex, budget-selection.video.ContentLength, progress, nil)
					switch {
					case probeErr == nil:
						audioSize, audioDone = size, true
					case ctx.Err() != nil:
						return result, ctx.Err()
					case errors.Is(probeErr, errRead):
						if _, statErr := os.Stat(audioPart); errors.Is(statErr, os.ErrNotExist) {
							pairSelection.audio = stereoAAC
						}
					default:
						return result, probeErr
					}
				}
			}
			if !audioDone && pairSelection.audio.AudioChannels > 0 && pairSelection.audio.AudioChannels <= 2 && provider != nil {
				videoSize, audioSize, dualUsed, err = s.captureAdaptivePair(ctx, j, engine, video, pairSelection, videoPart, audioPart, queueIndex, budget, func(v, a int64) { s.updateProgress(j, queueIndex, v+a, progressTotal) }, provider)
				if ctx.Err() != nil {
					return result, ctx.Err()
				}
				if errors.Is(err, errStorage) {
					return result, err
				}
				if errors.Is(err, errItemReservation) {
					log.Printf("browser pair exceeded its item reservation; trying verified native ranges job_id=%s item=%d", j.ID, queueIndex)
					_ = browserProvider.Close()
					browserProvider = nil
				}
			}
		}
		if dualUsed {
			videoDone, audioDone = true, true
			downloaded = videoSize
			s.noteBrowserAdaptive(j)
			if pairSelection.audio != selection.audio {
				actualAudio = pairSelection.audio
				s.noteAdaptiveMP4AudioFallback(j)
			}
		} else {
			rangeBrowserProvider := browserProvider
			if dualAttempted && !videoDone && !audioDone {
				rangeBrowserProvider = nil
			}
			if !videoDone {
				provider := rangeBrowserProvider
				if !dualAttempted && provider == nil && nativeVideoErr != nil && retryAudioWithBrowser(nativeVideoErr) {
					provider = acquireBrowser()
				}
				var policy []adaptiveRangePolicy
				if nativeVideoErr != nil {
					policy = []adaptiveRangePolicy{{nativeFailure: nativeVideoErr}}
				}
				videoSize, browserUsed, err = s.downloadAdaptiveRanges(ctx, j, engine, video, selection.video, videoPart, "video", queueIndex, budget, progress, provider, policy...)
				if err != nil {
					if ctx.Err() == nil && errors.Is(err, errRead) && adaptiveFallbackAllowed(j, selection) {
						s.noteAdaptiveFallback(j)
						fallback, fallbackErr := s.transferProgressive(ctx, j, engine, video, selection.progressiveFallback, "video/mp4", queueIndex, outputIndex, budget)
						if fallbackErr == nil {
							finalized = true
						}
						return fallback, fallbackErr
					}
					return result, err
				}
				if browserUsed {
					s.noteBrowserAdaptive(j)
				}
				downloaded = videoSize
			}
			if budget-videoSize <= 0 {
				return result, errLimit
			}
			if !audioDone {
				var usedFallback bool
				actualAudio, usedFallback, err = downloadAdaptiveMP4Audio(selection.audio, selection.progressive, func(format *youtube.Format) error {
					audioProvider := rangeBrowserProvider
					if format.AudioChannels > 2 {
						audioProvider = nil
					} else if !dualAttempted && audioProvider == nil && format.ItagNo == selection.audio.ItagNo && nativeAudioErr != nil && retryAudioWithBrowser(nativeAudioErr) {
						audioProvider = acquireBrowser()
					}
					var policy []adaptiveRangePolicy
					if format.ItagNo == selection.audio.ItagNo && nativeAudioErr != nil {
						policy = []adaptiveRangePolicy{{nativeFailure: nativeAudioErr}}
					}
					size, usedBrowser, downloadErr := s.downloadAdaptiveRanges(ctx, j, engine, video, format, audioPart, "audio", queueIndex, budget-videoSize, progress, audioProvider, policy...)
					if downloadErr == nil {
						audioSize, audioBrowserUsed = size, usedBrowser
					}
					return downloadErr
				}, stereoAAC)
				if err != nil {
					return result, err
				}
				if usedFallback {
					s.noteAdaptiveMP4AudioFallback(j)
				}
				if audioBrowserUsed {
					s.noteBrowserAdaptive(j)
				}
			}
		}
	}
	downloaded += audioSize
	s.setProcessing(j, queueIndex, true)
	defer s.setProcessing(j, queueIndex, false)
	if !s.beginConversion(ctx, j, queueIndex) {
		return result, ctx.Err()
	}
	defer s.endConversion()
	if err := muxMP4(ctx, videoPart, audioPart, outputPart, selection.video, actualAudio); err != nil {
		if errors.Is(err, errStorage) {
			s.recordPersistenceFailure("finalize MP4 output", j.ID, err)
		}
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		return result, errMux
	}
	info, err := os.Stat(outputPart)
	if err != nil || info.Size() <= 0 {
		return result, errLength
	}
	if info.Size() > budget {
		log.Printf("MP4 mux exceeds item reservation: output_bytes=%d budget=%d video_bytes=%d audio_bytes=%d", info.Size(), budget, videoSize, audioSize)
		return result, errItemReservation
	}
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	if totalExpected > 0 {
		s.updateProgress(j, queueIndex, progressTotal, progressTotal)
	}
	if durableRename(outputPart, path) != nil {
		return result, errStorage
	}
	if err := s.deleteDownloadPart(j, queueIndex, "video"); err != nil {
		return result, errStorage
	}
	if err := s.deleteDownloadPart(j, queueIndex, "audio"); err != nil {
		return result, errStorage
	}
	result.Size = info.Size()
	finalized = true
	return result, nil
}

func (s *server) transferAdaptiveWebM(ctx context.Context, j *jobState, engine nativeClient, video *youtube.Video, selection streamSelection, queueIndex, outputIndex int, budget int64) (result mediaFile, err error) {
	if selection.video == nil || selection.audio == nil || budget <= 0 {
		return result, errLimit
	}
	result = mediaFile{
		ID: randomID(16), Name: fmt.Sprintf("%06d-%s.webm", outputIndex, video.ID),
		Height: selection.video.Height, MimeType: "video/webm", naming: formatNamingValues(selection.video),
	}
	applyVideoMetadata(&result, video)
	defer func() {
		if err != nil && result.ThumbnailLocalAvailable {
			if thumbPath, pathErr := thumbnailPath(j, result); pathErr == nil {
				_ = os.Remove(thumbPath)
			}
			result.ThumbnailLocalAvailable = false
		}
	}()
	finishThumbnail := s.startAudioThumbnail(ctx, j, &result)
	defer func() { finishThumbnail(err) }()
	path := filepath.Join(j.dir, result.Name)
	_ = os.Remove(path)
	videoPart := path + ".video.part"
	audioPart := path + ".audio.part"
	outputPart := path + ".part"
	transferStarted := time.Now()
	var capturePhase, muxPhase time.Duration
	defer func() {
		if os.Getenv("YTDL_TRACE_PERFORMANCE") != "" {
			log.Printf("download metrics mode=webm-transfer elapsed=%s capture=%s mux=%s output_bytes=%d err=%v", time.Since(transferStarted).Round(time.Millisecond), capturePhase.Round(time.Millisecond), muxPhase.Round(time.Millisecond), result.Size, err)
		}
	}()
	finalized := false
	defer func() {
		if removeErr := os.Remove(outputPart); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) && err == nil {
			err = errStorage
		}
		if !s.keepPartial(j) {
			for _, temporary := range []string{videoPart, audioPart} {
				if removeErr := os.Remove(temporary); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) && err == nil {
					err = errStorage
				}
			}
			for _, key := range []string{"video", "audio"} {
				if deleteErr := s.deleteDownloadPart(j, queueIndex, key); deleteErr != nil && err == nil {
					err = errStorage
				}
			}
		}
		if !finalized {
			_ = os.Remove(path)
		}
	}()

	selection.video = s.resolveRangeFormat(ctx, engine, video, selection.video)
	selection.audio = s.resolveRangeFormat(ctx, engine, video, selection.audio)

	totalExpected := selection.video.ContentLength + selection.audio.ContentLength
	progressTotal := int64(float64(totalExpected) * 100 / 90)
	var downloaded int64
	progress := func(current int64) {
		if totalExpected <= 0 {
			return
		}
		s.updateProgress(j, queueIndex, downloaded+current, progressTotal)
	}

	fallback := func(cause error) (mediaFile, error) {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		if !adaptiveFallbackAllowed(j, selection) {
			return result, cause
		}
		s.noteAdaptiveFallback(j)
		return s.transferProgressive(ctx, j, engine, video, selection.progressiveFallback, "video/mp4", queueIndex, outputIndex, budget)
	}

	var videoSize, audioSize int64
	var videoBrowserUsed, audioBrowserUsed bool
	dualUsed := false
	videoDone := false
	audioDone := false
	canBrowser := s.browserFactory != nil && !s.bandwidthLimited()
	tryNative, checkErr := s.shouldTryNativeAdaptive(j, queueIndex, engine, video.ID, selection.video, selection.audio, videoPart, audioPart)
	if checkErr != nil {
		return result, checkErr
	}
	var nativeVideoErr, nativeAudioErr error
	if tryNative {
		captureStarted := time.Now()
		vSize, aSize, vErr, aErr := s.downloadNativeAdaptivePair(ctx, j, engine, video, selection.video, selection.audio, videoPart, audioPart, queueIndex, budget, canBrowser, func(v, a int64) {
			if totalExpected > 0 {
				s.updateProgress(j, queueIndex, v+a, progressTotal)
			}
		})
		capturePhase += time.Since(captureStarted)
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		if errors.Is(vErr, errStorage) || errors.Is(aErr, errStorage) {
			return result, errStorage
		}
		if vErr == nil {
			videoSize, videoDone = vSize, true
			downloaded = videoSize
		} else {
			nativeVideoErr = vErr
		}
		if aErr == nil {
			audioSize, audioDone = aSize, true
		} else {
			nativeAudioErr = aErr
		}
		if !videoDone && (!canBrowser || !retryAudioWithBrowser(vErr)) {
			if errors.Is(vErr, errRead) {
				return fallback(vErr)
			}
			return result, vErr
		}
		if videoDone && !audioDone && (!canBrowser || !retryAudioWithBrowser(aErr)) {
			if errors.Is(aErr, errRead) {
				return fallback(aErr)
			}
			return result, aErr
		}
		if !videoDone && canBrowser && retryAudioWithBrowser(vErr) {
			_ = os.Remove(videoPart)
			if err := s.deleteDownloadPart(j, queueIndex, "video"); err != nil {
				return result, errStorage
			}
		}
		if !audioDone && canBrowser && retryAudioWithBrowser(aErr) {
			_ = os.Remove(audioPart)
			if err := s.deleteDownloadPart(j, queueIndex, "audio"); err != nil {
				return result, errStorage
			}
		}
	}

	var browserProvider browserMediaProvider
	if !videoDone || !audioDone {
		browserProvider = s.acquireAdaptiveBrowser(ctx)
		if browserProvider != nil {
			defer browserProvider.Close()
		}
		_, dualAttempted := browserProvider.(browserDualTrackProvider)
		if !videoDone && !audioDone && browserProvider != nil {
			captureStarted := time.Now()
			videoSize, audioSize, dualUsed, err = s.captureAdaptivePair(ctx, j, engine, video, selection, videoPart, audioPart, queueIndex, budget, func(v, a int64) { s.updateProgress(j, queueIndex, v+a, progressTotal) }, browserProvider)
			capturePhase += time.Since(captureStarted)
			if ctx.Err() != nil {
				return result, ctx.Err()
			}
			if errors.Is(err, errStorage) {
				return result, err
			}
			if errors.Is(err, errItemReservation) && browserProvider != nil {
				log.Printf("browser pair exceeded its item reservation; trying verified native ranges job_id=%s item=%d", j.ID, queueIndex)
				_ = browserProvider.Close()
				browserProvider = nil
			}
			if dualUsed {
				videoDone, audioDone = true, true
				videoBrowserUsed, audioBrowserUsed = true, true
			}
		}
		if !videoDone || !audioDone {
			rangeBrowserProvider := browserProvider
			if dualAttempted && !videoDone && !audioDone {
				// A dual browser capture has already spent its bounded playback attempt.
				// Retry through native ranges now instead of replaying the same browser
				// session serially for video and audio.
				rangeBrowserProvider = nil
			}
			// Without a browser or a remaining audio source, downloading another
			// video representation cannot produce a playable WebM pair.
			if !audioDone && rangeBrowserProvider == nil && nativeAudioErr != nil {
				if errors.Is(nativeAudioErr, errRead) {
					return fallback(nativeAudioErr)
				}
				return result, nativeAudioErr
			}
			if !videoDone {
				captureStarted := time.Now()
				videoFormats := []*youtube.Format{selection.video}
				for _, candidate := range browserWebMVideoCandidates(video, selection.video) {
					if candidate != nil && candidate.ItagNo != selection.video.ItagNo {
						videoFormats = append(videoFormats, s.resolveRangeFormat(ctx, engine, video, candidate))
					}
				}
				for formatIndex, videoFormat := range videoFormats {
					if formatIndex > 0 {
						// A partial representation cannot be resumed as another itag.
						_ = os.Remove(videoPart)
						if checkpointErr := s.deleteDownloadPart(j, queueIndex, "video"); checkpointErr != nil {
							return result, errStorage
						}
					}
					var policy []adaptiveRangePolicy
					if formatIndex == 0 && nativeVideoErr != nil {
						policy = []adaptiveRangePolicy{{nativeFailure: nativeVideoErr}}
					}
					videoSize, videoBrowserUsed, err = s.downloadAdaptiveRanges(ctx, j, engine, video, videoFormat, videoPart, "video", queueIndex, budget, progress, rangeBrowserProvider, policy...)
					if err == nil {
						videoDone = true
						break
					}
					if ctx.Err() != nil {
						return result, ctx.Err()
					}
				}
				capturePhase += time.Since(captureStarted)
				if err != nil {
					if errors.Is(err, errRead) {
						return fallback(err)
					}
					return result, err
				}
				downloaded = videoSize
			}
			if budget-videoSize <= 0 {
				return result, errLimit
			}
			if !audioDone {
				captureStarted := time.Now()
				var policy []adaptiveRangePolicy
				if nativeAudioErr != nil {
					policy = []adaptiveRangePolicy{{nativeFailure: nativeAudioErr}}
				}
				audioSize, audioBrowserUsed, err = s.downloadAdaptiveRanges(ctx, j, engine, video, selection.audio, audioPart, "audio", queueIndex, budget-videoSize, progress, rangeBrowserProvider, policy...)
				capturePhase += time.Since(captureStarted)
				if err != nil {
					if errors.Is(err, errRead) {
						return fallback(err)
					}
					return result, err
				}
			}
		}
	}
	if videoBrowserUsed || audioBrowserUsed {
		s.noteBrowserAdaptive(j)
	}
	downloaded = videoSize + audioSize
	s.setProcessing(j, queueIndex, true)
	defer s.setProcessing(j, queueIndex, false)
	if !s.beginConversion(ctx, j, queueIndex) {
		return result, ctx.Err()
	}
	defer s.endConversion()
	finishThumbnail(nil)
	cuesReserve := webMMetadataCuesReserve(j, result, video.ID)
	muxStarted := time.Now()
	if err := muxWebMForDimensionsWithReserve(ctx, videoPart, audioPart, outputPart, selection.video.Width, selection.video.Height, cuesReserve); err != nil {
		muxPhase += time.Since(muxStarted)
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		return fallback(err)
	}
	muxPhase += time.Since(muxStarted)
	info, err := os.Stat(outputPart)
	if err != nil || info.Size() <= 0 {
		return result, errLength
	}
	if info.Size() > budget {
		log.Printf("WebM mux exceeds item reservation: output_bytes=%d reservation_bytes=%d video_bytes=%d audio_bytes=%d", info.Size(), budget, videoSize, audioSize)
		return result, errItemReservation
	}
	if totalExpected > 0 {
		s.updateProgress(j, queueIndex, progressTotal, progressTotal)
	}
	if durableRename(outputPart, path) != nil {
		return result, errStorage
	}
	if err := s.deleteDownloadPart(j, queueIndex, "video"); err != nil {
		return result, errStorage
	}
	if err := s.deleteDownloadPart(j, queueIndex, "audio"); err != nil {
		return result, errStorage
	}
	result.Size = info.Size()
	finalized = true
	return result, nil
}

func adaptiveFallbackAllowed(j *jobState, selection streamSelection) bool {
	return j != nil && j.Allow360pFallback && selection.progressiveFallback != nil
}

const (
	adaptiveRangeChunkSize int64 = 8 * 1024 * 1024
	adaptiveRangeAttempts        = 3
)

func adaptiveRangeRetryDelay(retry int) time.Duration {
	if retry < 1 {
		return 0
	}
	base := 250 * time.Millisecond * time.Duration(1<<min(retry-1, 4))
	return base + time.Duration(rand.Int64N(int64(base)))
}

func validRangeResponse(response *http.Response, start, end, total int64) bool {
	if response.StatusCode == http.StatusOK {
		// Some servers ignore Range and return the entire source. Accept that
		// directly in the range worker only when the single chunk covers the
		// whole file; multi-chunk 200 OK responses fall back to sequential streaming.
		return start == 0 && (total <= 0 || end+1 == total)
	}
	if response.StatusCode != http.StatusPartialContent {
		return false
	}
	var actualStart, actualEnd, actualTotal int64
	if _, err := fmt.Sscanf(response.Header.Get("Content-Range"), "bytes %d-%d/%d", &actualStart, &actualEnd, &actualTotal); err != nil {
		return false
	}
	return actualStart == start && actualEnd == end && actualTotal == total
}

func waitAdaptiveRangeRetry(ctx context.Context, retry int) error {
	delay := adaptiveRangeRetryDelay(retry)
	if delay <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func nativeProfileID(engine nativeClient) string {
	if provider, ok := engine.(interface{ RequestProfile() youtubeClientProfile }); ok {
		return provider.RequestProfile().id
	}
	return ""
}

func downloadSourceFingerprint(videoID string, format *youtube.Format, profileIDs ...string) string {
	profileID := ""
	if len(profileIDs) > 0 {
		profileID = profileIDs[0]
	}
	identity := fmt.Sprintf("%s\x00%d\x00%s\x00%s\x00%d\x00%d\x00%d\x00%d\x00%s\x00%d\x00%s\x00%s\x00%d\x00%s\x00%s",
		videoID, format.ItagNo, format.MimeType, format.Quality, format.ContentLength,
		format.Width, format.Height, format.FPS, format.LastModified, format.Bitrate, format.AudioQuality,
		format.AudioSampleRate, format.AudioChannels, format.ProjectionType, profileID)
	identity += "\x00" + formatVariantKey(format)
	digest := sha256.Sum256([]byte(identity))
	return hex.EncodeToString(digest[:])
}

const nativeCheckpointDigestPrefix = "native-sha256:"

// Native checkpoints reuse the existing download_parts metadata column to keep
// the database schema and older checkpoint rows compatible.
func (s *jobStore) saveNativePart(jobID string, itemIndex int, partKey string, part downloadPart, metadata string) error {
	if s == nil {
		return nil
	}
	_, err := s.db.Exec(`INSERT INTO download_parts(job_id,item_index,part_key,path,completed_bytes,expected_bytes,itag,source_fingerprint,method,updated_at,sabr_snapshot)
		VALUES(?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(job_id,item_index,part_key) DO UPDATE SET path=excluded.path,
		completed_bytes=excluded.completed_bytes,expected_bytes=excluded.expected_bytes,itag=excluded.itag,
		source_fingerprint=excluded.source_fingerprint,method=excluded.method,updated_at=excluded.updated_at,sabr_snapshot=excluded.sabr_snapshot`,
		jobID, itemIndex, partKey, part.Path, part.CompletedBytes, part.ExpectedBytes, part.Itag, part.SourceFingerprint, part.Method, time.Now().UnixNano(), metadata)
	return err
}

func (s *jobStore) loadNativePart(jobID string, itemIndex int, partKey string) (downloadPart, string, error) {
	var part downloadPart
	var metadata string
	err := s.db.QueryRow(`SELECT path,completed_bytes,expected_bytes,itag,source_fingerprint,method,sabr_snapshot
		FROM download_parts WHERE job_id=? AND item_index=? AND part_key=?`, jobID, itemIndex, partKey).Scan(
		&part.Path, &part.CompletedBytes, &part.ExpectedBytes, &part.Itag, &part.SourceFingerprint, &part.Method, &metadata)
	return part, metadata, err
}

func hashFilePrefix(path string, length int64) ([sha256.Size]byte, error) {
	digest := sha256.Sum256(nil)
	if length == 0 {
		return digest, nil
	}
	file, err := os.Open(path)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.CopyN(hash, file, length); err != nil {
		return [sha256.Size]byte{}, err
	}
	var result [sha256.Size]byte
	copy(result[:], hash.Sum(nil))
	return result, nil
}

func verifyNativePrefixDigest(path string, checkpoint downloadPart, metadata string) bool {
	if checkpoint.CompletedBytes == 0 {
		return true
	}
	encoded, ok := strings.CutPrefix(metadata, nativeCheckpointDigestPrefix)
	if !ok || len(encoded) != sha256.Size*2 {
		return false
	}
	decoded, err := hex.DecodeString(encoded)
	if err != nil || len(decoded) != sha256.Size {
		return false
	}
	var expected [sha256.Size]byte
	copy(expected[:], decoded)
	actual, err := hashFilePrefix(path, checkpoint.CompletedBytes)
	return err == nil && actual == expected
}

func (s *server) saveNativeDownloadPart(j *jobState, videoID string, itemIndex int, partKey, path string, format *youtube.Format, completed int64, digest [sha256.Size]byte, profileIDs ...string) error {
	if s.store == nil {
		return nil
	}
	part := downloadPart{
		Path: path, CompletedBytes: completed, ExpectedBytes: format.ContentLength,
		Itag: format.ItagNo, SourceFingerprint: downloadSourceFingerprint(videoID, format, profileIDs...), Method: "native-range",
	}
	metadata := nativeCheckpointDigestPrefix + hex.EncodeToString(digest[:])
	err := s.store.saveNativePart(j.ID, itemIndex, partKey, part, metadata)
	if err == nil {
		s.recordPersistenceSuccess()
	}
	return err
}

func (s *server) saveDownloadPart(j *jobState, videoID string, itemIndex int, partKey, path, method string, format *youtube.Format, completed int64, profileIDs ...string) error {
	if s.store == nil {
		return nil
	}
	if method == "native-range" {
		digest, err := hashFilePrefix(path, completed)
		if err != nil {
			return errStorage
		}
		return s.saveNativeDownloadPart(j, videoID, itemIndex, partKey, path, format, completed, digest, profileIDs...)
	}
	err := s.store.savePart(j.ID, itemIndex, partKey, downloadPart{
		Path: path, CompletedBytes: completed, ExpectedBytes: format.ContentLength,
		Itag: format.ItagNo, SourceFingerprint: downloadSourceFingerprint(videoID, format, profileIDs...), Method: method,
	})
	if err == nil {
		s.recordPersistenceSuccess()
	}
	return err
}

func (s *server) deleteDownloadPart(j *jobState, itemIndex int, partKey string) error {
	if s.store == nil {
		return nil
	}
	err := s.store.deletePart(j.ID, itemIndex, partKey)
	if err == nil {
		s.recordPersistenceSuccess()
	}
	return err
}

type adaptiveRangePolicy struct {
	// A previous native attempt already exhausted its recovery. Do not replay it
	// after browser recovery fails, or spend bandwidth downloading it twice.
	nativeFailure    error
	onNativeFailure  func(error)
	onNativeProgress func(int64)
	onNativeBytes    func(int64)
	onNativeAcquired func()
}

func (s *server) downloadAdaptiveRanges(ctx context.Context, j *jobState, engine nativeClient, video *youtube.Video, format *youtube.Format, path, partKey string, itemIndex int, budget int64, progress func(int64), browserProvider browserMediaProvider, policies ...adaptiveRangePolicy) (result int64, browserUsed bool, err error) {
	if os.Getenv("YTDL_TRACE_PERFORMANCE") != "" {
		log.Printf("adaptive range begin itag=%d expected_bytes=%d", format.ItagNo, format.ContentLength)
	}
	if format.ContentLength <= 0 {
		return 0, false, errLength
	}
	if budget <= 0 || format.ContentLength > budget {
		log.Printf("adaptive item reservation exceeded: itag=%d source_bytes=%d reservation_bytes=%d", format.ItagNo, format.ContentLength, budget)
		return 0, false, errItemReservation
	}
	if progress == nil {
		progress = func(int64) {}
	}
	start := int64(0)
	profileID := nativeProfileID(engine)
	fingerprint := downloadSourceFingerprint(video.ID, format, profileID)
	info, statErr := os.Lstat(path)
	if statErr == nil {
		valid := false
		if s.store != nil {
			checkpoint, metadata, checkpointErr := s.store.loadNativePart(j.ID, itemIndex, partKey)
			if checkpointErr == nil && checkpoint.Method == "native-range" && checkpoint.Path == path &&
				checkpoint.Itag == format.ItagNo && checkpoint.ExpectedBytes == format.ContentLength &&
				checkpoint.SourceFingerprint == fingerprint && checkpoint.CompletedBytes >= 0 &&
				checkpoint.CompletedBytes <= format.ContentLength && info.Mode().IsRegular() &&
				info.Size() >= checkpoint.CompletedBytes && info.Size() <= format.ContentLength &&
				verifyNativePrefixDigest(path, checkpoint, metadata) {
				file, openErr := os.OpenFile(path, os.O_WRONLY, 0600)
				if openErr == nil {
					truncateErr := file.Truncate(checkpoint.CompletedBytes)
					closeErr := file.Close()
					if truncateErr == nil && closeErr == nil {
						start = checkpoint.CompletedBytes
						valid = true
					}
				}
			} else if checkpointErr == nil && checkpoint.Method == "browser-sabr" && checkpoint.Path == path && checkpoint.SourceFingerprint == fingerprint && checkpoint.ExpectedBytes == format.ContentLength && info.Mode().IsRegular() && info.Size() >= checkpoint.CompletedBytes {
				_, supports := browserProvider.(browserCheckpointProvider)
				valid = supports
			} else if checkpointErr != nil && !errors.Is(checkpointErr, sql.ErrNoRows) {
				return 0, false, errStorage
			}
		}
		if !valid {
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return 0, false, errStorage
			}
			if err := s.deleteDownloadPart(j, itemIndex, partKey); err != nil {
				return 0, false, errStorage
			}
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return 0, false, errStorage
	} else if err := s.deleteDownloadPart(j, itemIndex, partKey); err != nil {
		return 0, false, errStorage
	}
	if browserProvider != nil && start == 0 {
		const browserCaptureAttempts = 2
		captureProvider := browserProvider
		for attempt := 0; attempt < browserCaptureAttempts; attempt++ {
			if ctx.Err() != nil {
				return 0, false, ctx.Err()
			}
			if attempt > 0 {
				// A failed tab caches setup errors and in-flight capture state.
				// Retry with a new lease, rather than replaying that broken tab.
				if retryProvider, ok := browserProvider.(browserRetryProvider); ok {
					if fresh, reopenErr := retryProvider.Reopen(ctx); reopenErr == nil && fresh != nil {
						defer fresh.Close()
						captureProvider = fresh
					}
				}
			}
			checkpointed := s.bindBrowserCheckpoints(captureProvider, j, video.ID, profileID, itemIndex, map[string]string{path: partKey})
			if !checkpointed {
				if err := s.saveDownloadPart(j, video.ID, itemIndex, partKey, path, "browser-sabr", format, 0, profileID); err != nil {
					s.recordPersistenceFailure("save browser download checkpoint", j.ID, err)
					return 0, false, errStorage
				}
			}
			captured, captureErr := captureProvider.CaptureTrack(ctx, video.ID, format, path, budget, progress)
			if os.Getenv("YTDL_TRACE_PERFORMANCE") != "" && captureErr != nil {
				log.Printf("browser track failed itag=%d attempt=%d error=%v", format.ItagNo, attempt+1, captureErr)
			}
			if captureErr == nil && captured == format.ContentLength && captured <= budget {
				if info, statErr := os.Stat(path); statErr == nil && info.Size() == captured {
					if !checkpointed {
						if err := s.deleteDownloadPart(j, itemIndex, partKey); err != nil {
							return 0, false, errStorage
						}
					}
					return captured, true, nil
				}
			}
			preserve := checkpointed && ((attempt+1 < browserCaptureAttempts && ctx.Err() == nil && errors.Is(captureErr, errBrowserUnavailable)) || (ctx.Err() != nil && s.keepPartial(j)))
			if !preserve {
				_ = os.Remove(path)
				if err := s.deleteDownloadPart(j, itemIndex, partKey); err != nil {
					return 0, false, errStorage
				}
			}
			if ctx.Err() != nil {
				return 0, false, ctx.Err()
			}
			if errors.Is(captureErr, errStorage) {
				return 0, false, captureErr
			}
			if errors.Is(captureErr, errItemReservation) {
				log.Printf("browser track exceeded its item reservation; trying verified native ranges job_id=%s item=%d itag=%d", j.ID, itemIndex, format.ItagNo)
				_ = captureProvider.Close()
				break
			}
			if _, canReopen := browserProvider.(browserRetryProvider); canReopen {
				_ = captureProvider.Close()
			}
		}
	}
	if len(policies) > 0 && policies[0].nativeFailure != nil {
		return 0, false, policies[0].nativeFailure
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return 0, false, errStorage
	}
	committed := false
	closed := false
	defer func() {
		if !closed {
			if closeErr := f.Close(); closeErr != nil {
				s.recordPersistenceFailure("close adaptive download part", j.ID, closeErr)
				if err == nil {
					err = errStorage
				}
			} else {
				s.recordPersistenceSuccess()
			}
		}
		if !committed && !s.keepPartial(j) {
			if removeErr := os.Remove(path); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
				err = errors.Join(err, errStorage)
			}
			if checkpointErr := s.deleteDownloadPart(j, itemIndex, partKey); checkpointErr != nil {
				s.recordPersistenceFailure("delete download checkpoint", j.ID, checkpointErr)
				err = errors.Join(err, errStorage)
			}
		}
	}()
	hasher := sha256.New()
	hashedOffset := int64(0)
	if start > 0 {
		if _, err := io.CopyN(hasher, io.NewSectionReader(f, 0, start), start); err != nil {
			return result, browserUsed, errStorage
		}
		hashedOffset = start
		progress(start)
	}
	prefixDigest := func(offset int64) ([sha256.Size]byte, error) {
		var digest [sha256.Size]byte
		if offset < hashedOffset {
			hasher.Reset()
			hashedOffset = 0
		}
		if offset > hashedOffset {
			if _, err := io.CopyN(hasher, io.NewSectionReader(f, hashedOffset, offset-hashedOffset), offset-hashedOffset); err != nil {
				return digest, err
			}
			hashedOffset = offset
		}
		copy(digest[:], hasher.Sum(nil))
		return digest, nil
	}
	startDigest, err := prefixDigest(start)
	if err != nil {
		return result, browserUsed, errStorage
	}
	if err := s.saveNativeDownloadPart(j, video.ID, itemIndex, partKey, path, format, start, startDigest, profileID); err != nil {
		return result, browserUsed, errStorage
	}
	var observer nativeRangeObserver
	if len(policies) > 0 {
		observer = nativeRangeObserver{failure: policies[0].onNativeFailure, progress: policies[0].onNativeProgress, bytesProgress: policies[0].onNativeBytes, acquired: policies[0].onNativeAcquired}
	}
	observer.liveProgress = progress
	result, err = s.downloadNativeRangeWindows(ctx, engine, video.ID, format, f, start, profileID, func(offset int64) error {
		digest, digestErr := prefixDigest(offset)
		if digestErr != nil {
			return errStorage
		}
		if checkpointErr := s.saveNativeDownloadPart(j, video.ID, itemIndex, partKey, path, format, offset, digest, profileID); checkpointErr != nil {
			return errStorage
		}
		progress(offset)
		return nil
	}, observer)
	if err != nil {
		return result, browserUsed, err
	}
	if err := f.Sync(); err != nil {
		s.recordPersistenceFailure("sync adaptive download part", j.ID, err)
		return result, browserUsed, errStorage
	}
	if err := f.Close(); err != nil {
		closed = true
		s.recordPersistenceFailure("close adaptive download part", j.ID, err)
		return result, browserUsed, errStorage
	}
	closed = true
	s.recordPersistenceSuccess()
	committed = true
	return result, browserUsed, nil
}

func (s *server) refreshMatchingFormat(ctx context.Context, engine nativeClient, videoID string, selected *youtube.Format, profileID string) (*youtube.Format, error) {
	ctx, cancel := context.WithTimeout(ctx, metadataTimeout)
	defer cancel()
	var video *youtube.Video
	var err error
	if refresh, ok := engine.(interface {
		RefreshVideoContext(context.Context, string) (*youtube.Video, error)
	}); ok {
		video, err = refresh.RefreshVideoContext(ctx, "https://www.youtube.com/watch?v="+videoID)
	} else {
		video, err = engine.GetVideoContext(ctx, "https://www.youtube.com/watch?v="+videoID)
	}
	if err != nil || video == nil || video.ID != videoID || selected == nil {
		return nil, errMetadata
	}
	for i := range video.Formats {
		candidate := &video.Formats[i]
		if candidate.ItagNo == selected.ItagNo && (candidate.URL != "" || candidate.Cipher != "") && downloadSourceFingerprint(videoID, candidate, profileID) == downloadSourceFingerprint(videoID, selected, profileID) {
			resolved := s.resolveRangeFormat(ctx, engine, video, candidate)
			if resolved != nil && resolved.URL != "" {
				return resolved, nil
			}
		}
	}
	return nil, errMetadata
}

func (s *server) downloadSource(ctx context.Context, j *jobState, engine nativeClient, video *youtube.Video, format *youtube.Format, path, partKey string, itemIndex int, budget int64, progress func(int64)) (result int64, err error) {
	if budget <= 0 || format.ContentLength > budget {
		return 0, errLimit
	}
	rangeFormat := s.resolveRangeFormat(ctx, engine, video, format)
	if rangeFormat.ContentLength > 0 && rangeFormat.URL != "" {
		if kind, _, ok := formatType(rangeFormat); ok && strings.HasPrefix(kind, "audio/") {
			return s.downloadAudioSource(ctx, j, engine, video, rangeFormat, path, partKey, itemIndex, budget, progress)
		}
		result, _, err = s.downloadAdaptiveRanges(ctx, j, engine, video, rangeFormat, path, partKey, itemIndex, budget, progress, nil)
		return result, err
	}
	if removeErr := os.Remove(path); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
		return 0, errStorage
	}
	if err := s.deleteDownloadPart(j, itemIndex, partKey); err != nil {
		return 0, errStorage
	}
	stream, reported, streamErr := engine.GetStreamContext(ctx, video, format)
	if stream == nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		return 0, errRead
	}
	var once sync.Once
	var closeErr error
	closeStream := func() {
		once.Do(func() {
			defer func() {
				if recover() != nil {
					closeErr = errNative
				}
			}()
			closeErr = stream.Close()
		})
	}
	stopClose := context.AfterFunc(ctx, closeStream)
	defer func() { stopClose(); closeStream() }()
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	if streamErr != nil {
		return 0, errRead
	}
	expected := format.ContentLength
	if reported > 0 {
		if expected > 0 && reported != expected {
			return 0, errLength
		}
		expected = reported
	}
	if expected > budget {
		return 0, errLimit
	}
	if expected <= 0 {
		s.mu.Lock()
		if !strings.Contains(j.Note, unknownLengthNote) {
			j.Note += " " + unknownLengthNote
		}
		s.mu.Unlock()
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return 0, errStorage
	}
	committed := false
	defer func() {
		_ = f.Close()
		if !committed {
			_ = os.Remove(path)
		}
	}()
	if progress == nil {
		progress = func(int64) {}
	}
	result, err = copyStream(ctx, f, s.bandwidthReader(ctx, newIdleDeadlineReader(stream, transferIdleTimeout, closeStream)), budget, expected, progress)
	closeStream()
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	if err != nil {
		return result, err
	}
	if closeErr != nil {
		return result, errRead
	}
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	if err := f.Sync(); err != nil {
		return result, errStorage
	}
	if err := f.Close(); err != nil {
		return result, errStorage
	}
	committed = true
	return result, nil
}

func urlHasNParam(raw string) bool {
	if raw == "" || !strings.Contains(raw, "n=") {
		return false
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return parsed.Query().Get("n") != ""
}

func (s *server) resolveRangeFormat(ctx context.Context, engine nativeClient, video *youtube.Video, format *youtube.Format) *youtube.Format {
	if format == nil {
		return format
	}
	needsUnthrottle := format.URL != "" && urlHasNParam(format.URL)
	if format.URL != "" && !needsUnthrottle {
		return format
	}
	if needsUnthrottle {
		s.unthrottleMu.Lock()
		if _, alreadyDecoded := s.unthrottledResults[format.URL]; alreadyDecoded {
			s.unthrottleMu.Unlock()
			return format
		}
		if cached, ok := s.unthrottledCache[format.URL]; ok {
			s.unthrottleMu.Unlock()
			resolved := *format
			resolved.URL = cached
			return &resolved
		}
		s.unthrottleMu.Unlock()
	}
	resolver, ok := engine.(interface {
		GetStreamURLContext(context.Context, *youtube.Video, *youtube.Format) (string, error)
	})
	if !ok {
		return format
	}
	streamURL, err := resolver.GetStreamURLContext(ctx, video, format)
	if err != nil || streamURL == "" {
		return format
	}
	if needsUnthrottle {
		s.unthrottleMu.Lock()
		if s.unthrottledCache == nil {
			s.unthrottledCache = make(map[string]string)
			s.unthrottledResults = make(map[string]struct{})
		}
		if len(s.unthrottledCache) >= 256 {
			s.unthrottledCache = make(map[string]string)
			s.unthrottledResults = make(map[string]struct{})
		}
		s.unthrottledCache[format.URL] = streamURL
		s.unthrottledResults[streamURL] = struct{}{}
		s.unthrottleMu.Unlock()
	}
	resolved := *format
	resolved.URL = streamURL
	return &resolved
}

func muxMP4(ctx context.Context, videoPath, audioPath, outputPath string, videoFormat, audioFormat *youtube.Format) (muxErr error) {
	out, err := os.OpenFile(outputPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return fmt.Errorf("%w: create MP4 output: %v", errStorage, err)
	}
	closed := false
	defer func() {
		if !closed {
			if closeErr := out.Close(); closeErr != nil {
				muxErr = errors.Join(muxErr, fmt.Errorf("%w: close MP4 output: %v", errStorage, closeErr))
			}
		}
	}()
	bufferedOut := newBufferedWriteSeeker(out, muxIOBufferSize)
	muxer, err := mp4.CreateMp4Muxer(bufferedOut)
	if err != nil {
		return err
	}
	videoTrack := muxer.AddVideoTrack(mp4.MP4_CODEC_H264, mp4.WithVideoWidth(uint32(videoFormat.Width)), mp4.WithVideoHeight(uint32(videoFormat.Height)))
	audioOpts := []mp4.TrackOption{mp4.WithAudioChannelCount(uint8(audioFormat.AudioChannels))}
	if sampleRate, parseErr := strconv.Atoi(audioFormat.AudioSampleRate); parseErr == nil && sampleRate > 0 {
		audioOpts = append(audioOpts, mp4.WithAudioSampleRate(uint32(sampleRate)))
	}
	audioTrack := muxer.AddAudioTrack(mp4.MP4_CODEC_AAC, audioOpts...)

	videoFile, err := os.Open(videoPath)
	if err != nil {
		return err
	}
	defer videoFile.Close()
	audioFile, err := os.Open(audioPath)
	if err != nil {
		return err
	}
	defer audioFile.Close()

	videoDemuxer := mp4.CreateMp4Demuxer(newBufferedReadSeeker(videoFile, muxIOBufferSize))
	if _, err := videoDemuxer.ReadHead(); err != nil {
		return err
	}
	audioDemuxer := mp4.CreateMp4Demuxer(newBufferedReadSeeker(audioFile, muxIOBufferSize))
	if _, err := audioDemuxer.ReadHead(); err != nil {
		return err
	}

	nextPacket := func(demuxer *mp4.MovDemuxer, codec mp4.MP4_CODEC_TYPE) (*mp4.AVPacket, error) {
		for {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			packet, err := demuxer.ReadPacket()
			if err == io.EOF {
				return nil, nil
			}
			if err != nil {
				return nil, err
			}
			if packet == nil || packet.Cid != codec || len(packet.Data) == 0 {
				continue
			}
			return packet, nil
		}
	}

	videoPkt, err := nextPacket(videoDemuxer, mp4.MP4_CODEC_H264)
	if err != nil {
		return err
	}
	audioPkt, err := nextPacket(audioDemuxer, mp4.MP4_CODEC_AAC)
	if err != nil {
		return err
	}
	var wroteVideo, wroteAudio bool
	for videoPkt != nil || audioPkt != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		writeVideo := audioPkt == nil || (videoPkt != nil && videoPkt.Dts <= audioPkt.Dts)
		if writeVideo {
			if err := muxer.Write(videoTrack, videoPkt.Data, videoPkt.Pts, videoPkt.Dts); err != nil {
				return err
			}
			wroteVideo = true
			videoPkt, err = nextPacket(videoDemuxer, mp4.MP4_CODEC_H264)
		} else {
			if err := muxer.Write(audioTrack, audioPkt.Data, audioPkt.Pts, audioPkt.Dts); err != nil {
				return err
			}
			wroteAudio = true
			audioPkt, err = nextPacket(audioDemuxer, mp4.MP4_CODEC_AAC)
		}
		if err != nil {
			return err
		}
	}
	if !wroteVideo || !wroteAudio {
		return errMux
	}
	if err := muxer.WriteTrailer(); err != nil {
		return err
	}
	if err := bufferedOut.Flush(); err != nil {
		return fmt.Errorf("%w: flush MP4 output: %v", errStorage, err)
	}
	if err := out.Sync(); err != nil {
		return fmt.Errorf("%w: sync MP4 output: %v", errStorage, err)
	}
	if err := out.Close(); err != nil {
		closed = true
		return fmt.Errorf("%w: close MP4 output: %v", errStorage, err)
	}
	closed = true
	return nil
}

type idleDeadlineState struct {
	mu       sync.Mutex
	timer    *time.Timer
	armed    bool
	fired    bool
	deadline time.Time
}

type idleDeadlineReader struct {
	reader  io.Reader
	timeout time.Duration
	onIdle  func()
	state   *idleDeadlineState
}

func newIdleDeadlineReader(reader io.Reader, timeout time.Duration, onIdle func()) idleDeadlineReader {
	return idleDeadlineReader{reader: reader, timeout: timeout, onIdle: onIdle, state: &idleDeadlineState{}}
}

func (r idleDeadlineReader) Read(buffer []byte) (int, error) {
	if r.timeout <= 0 || r.onIdle == nil {
		return r.reader.Read(buffer)
	}
	if r.state == nil {
		var timedOut atomic.Bool
		timerDone := make(chan struct{})
		timer := time.AfterFunc(r.timeout, func() {
			timedOut.Store(true)
			func() {
				defer func() { _ = recover() }()
				r.onIdle()
			}()
			close(timerDone)
		})
		n, err := r.reader.Read(buffer)
		if !timer.Stop() {
			<-timerDone
			if timedOut.Load() {
				return n, errRead
			}
		}
		return n, err
	}
	state := r.state
	state.mu.Lock()
	state.armed = true
	state.deadline = time.Now().Add(r.timeout)
	if state.timer == nil {
		onIdle := r.onIdle
		state.timer = time.AfterFunc(r.timeout, func() {
			state.mu.Lock()
			if !state.armed || time.Now().Before(state.deadline) {
				state.mu.Unlock()
				return
			}
			state.armed = false
			state.fired = true
			state.mu.Unlock()
			func() {
				defer func() { _ = recover() }()
				onIdle()
			}()
		})
	} else {
		state.timer.Reset(r.timeout)
	}
	state.mu.Unlock()
	n, err := r.reader.Read(buffer)
	state.mu.Lock()
	state.armed = false
	state.timer.Stop()
	timedOut := state.fired
	state.mu.Unlock()
	if timedOut {
		return n, errRead
	}
	return n, err
}

func copyStream(ctx context.Context, dst io.Writer, src io.Reader, budget, expected int64, progress func(int64)) (int64, error) {
	buffered := bufio.NewWriterSize(dst, muxIOBufferSize)
	buffer := make([]byte, 64*1024)
	var written int64
	var lastReported int64
	var lastReportAt time.Time
	emptyReads := 0
	flush := func() error {
		if err := buffered.Flush(); err != nil {
			return errStorage
		}
		return nil
	}
	for {
		if err := ctx.Err(); err != nil {
			return written, err
		}
		readSize := int64(len(buffer))
		if budget-written < readSize {
			readSize = budget - written + 1
		}
		n, readErr := src.Read(buffer[:int(readSize)])
		if err := ctx.Err(); err != nil {
			return written, err
		}
		if n < 0 || n > int(readSize) {
			return written, errRead
		}
		if int64(n) > budget-written {
			return written, errLimit
		}
		if expected > 0 && int64(n) > expected-written {
			return written, errLength
		}
		if n > 0 {
			count, writeErr := buffered.Write(buffer[:n])
			written += int64(count)
			if writeErr != nil || count != n {
				return written, errStorage
			}
			emptyReads = 0
			if progress != nil && (lastReportAt.IsZero() || written-lastReported >= 256*1024 || time.Since(lastReportAt) >= 100*time.Millisecond) {
				progress(written)
				lastReported = written
				lastReportAt = time.Now()
			}
		} else {
			emptyReads++
		}
		if readErr == io.EOF {
			if err := flush(); err != nil {
				return written, err
			}
			if written == 0 || (expected > 0 && written != expected) {
				return written, errLength
			}
			if progress != nil && written != lastReported {
				progress(written)
			}
			return written, ctx.Err()
		}
		if readErr != nil || emptyReads >= 100 {
			return written, errRead
		}
	}
}

const failedScratchRetention = 24 * time.Hour

// retentionAge distinguishes Library records from failed or cancelled jobs
// that never finalized a file. A zero configured retention keeps Library
// records indefinitely while still cleaning empty scratch jobs after a day.
func (s *server) retentionAge(j *jobState) (time.Duration, bool) {
	if j == nil || !terminal(j.Status) {
		return 0, false
	}
	if len(j.Files) == 0 && (j.Status == "failed" || j.Status == "cancelled") {
		if s.cfg.retain > 0 {
			return s.cfg.retain, true
		}
		return failedScratchRetention, true
	}
	if s.cfg.retain <= 0 || !publishedCopiesIntact(j) {
		return 0, false
	}
	return s.cfg.retain, true
}

// publishedCopiesIntact checks the actual destination before background
// cleanup removes any managed media or finalized caption sidecars.
func publishedCopiesIntact(j *jobState) bool {
	if len(j.Files) == 0 {
		return false
	}
	for _, file := range j.Files {
		if !file.PublishedAvailable || validateOutputCopy(j, file) != nil {
			return false
		}
		info, err := os.Lstat(file.OutputPath)
		if err != nil || !info.Mode().IsRegular() || info.Size() != file.Size {
			return false
		}
		if file.Subtitle != nil {
			subtitle := file.Subtitle
			if subtitle.ManagedAvailable && !subtitle.PublishedAvailable {
				return false
			}
			if subtitle.PublishedAvailable {
				if validateSubtitleOutputCopy(j, *subtitle) != nil {
					return false
				}
				subtitleInfo, err := os.Lstat(subtitle.OutputPath)
				if err != nil || !subtitleInfo.Mode().IsRegular() || subtitleInfo.Size() != subtitle.Size {
					return false
				}
			}
		}
	}
	return true
}

func (s *server) prune(now time.Time) {
	ids, err := s.store.loadRetentionCandidateIDs(now, s.cfg.retain)
	if err != nil {
		log.Printf("retention failure operation=load candidates: %v", err)
		return
	}
	s.mu.Lock()
	for id, t := range s.tickets {
		if !now.Before(t.expires) {
			delete(s.tickets, id)
		}
	}
	s.mu.Unlock()

	for _, id := range ids {
		if s.ctx.Err() != nil {
			return
		}
		// Hydrate without holding s.mu so SQLite does not block workers.
		j, hydrated, err := s.hydrateTerminalJob(id)
		if err != nil {
			log.Printf("retention failure operation=load job job=%s: %v", id, err)
			continue
		}
		// A resident job (hydrated=false) is left to its own lifecycle.
		if j == nil || !hydrated {
			continue
		}
		s.mu.Lock()
		if s.jobs[id] != j || j.removed || j.readers > 0 || j.deleting {
			s.evictTerminalJobLocked(j)
			s.mu.Unlock()
			continue
		}
		held := false
		for _, ticket := range s.tickets {
			if ticket.jobID == id && now.Before(ticket.expires) {
				held = true
				break
			}
		}
		if held {
			s.evictTerminalJobLocked(j)
			s.mu.Unlock()
			continue
		}
		// Snapshot retention inputs and mark the job busy before releasing the
		// lock for filesystem validation and removal.
		probe := cloneJobStateForPersistence(j)
		done := j.done
		j.deleting = true
		s.mu.Unlock()
		age, eligible := s.retentionAge(probe)
		if !eligible || done.IsZero() || now.Sub(done) < age {
			s.mu.Lock()
			if s.jobs[id] == j {
				j.deleting = false
				s.evictTerminalJobLocked(j)
			}
			s.mu.Unlock()
			continue
		}
		// Retention expires app-managed history and private media only.
		// Published output belongs to the user and must survive pruning.
		dir := j.dir
		fsErr := s.removeAll(dir)
		s.mu.Lock()
		if s.jobs[id] != j || j.removed {
			j.deleting = false
			if s.jobs[id] == j {
				s.evictTerminalJobLocked(j)
			}
			s.mu.Unlock()
			log.Printf("retention failure operation=remove managed copies job=%s: job changed during removal", id)
			continue
		}
		if fsErr != nil {
			j.deleting = false
			s.evictTerminalJobLocked(j)
			s.mu.Unlock()
			log.Printf("retention failure operation=remove managed copies job=%s: %v", id, fsErr)
			continue
		}
		markManagedCopiesRemoved(j)
		librarySnapshot := cloneJobStateForPersistence(j)
		err = s.persistOperationLocked("retention preserve Library item", id, func(store *jobStore) error {
			return store.saveLibraryJob(librarySnapshot)
		})
		if err == nil {
			err = s.persistOperationLocked("retention delete history", id, func(store *jobStore) error {
				return store.deleteJobHistory(id)
			})
		}
		if err != nil {
			s.recordPersistenceFailure("retention preserve Library item", id, err)
			j.deleting = false
			if saveErr := s.persistJobLocked(j); saveErr != nil {
				log.Printf("retention failure operation=save job job=%s: %v", id, saveErr)
			}
			s.evictTerminalJobLocked(j)
		} else {
			s.recordPersistenceSuccess()
			s.forgetJobLocked(j)
		}
		s.mu.Unlock()
	}
}
