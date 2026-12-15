package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"log"
	"net/url"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kkdai/youtube/v2"
)

const audioNativeStartupTimeout = 20 * time.Second
const audioAuthorizationCooldown = 2 * time.Minute

var errAudioNativeStartup = errors.New("native audio source did not make initial progress")

// Authorization failures are shared across playlist items using the same
// delivery host, client profile and audio format. Entries expire quickly so a
// recovered native route is tried again; neither signed URLs nor credentials
// are retained here.
type audioTransportState struct {
	mu       sync.Mutex
	rejected map[string]time.Time
}

func audioTransportKey(engine nativeClient, format *youtube.Format) string {
	parsed, err := url.Parse(format.URL)
	if err != nil {
		return ""
	}
	return parsed.Host + "\x00" + nativeProfileID(engine) + "\x00" + strconv.Itoa(format.ItagNo)
}

// An anonymous rejection must not suppress a newly authorized download,
// and a rejected grant must not affect another video or a rotated grant.
func (s *server) nativeTransportKey(engine nativeClient, id string, format *youtube.Format) string {
	key := audioTransportKey(engine, format)
	if provider, ok := engine.(interface{ mediaLookup() *mediaResolver }); key != "" && ok && provider.mediaLookup() != nil {
		key += "\x00resolver\x00" + id
	}
	if key == "" || s.cfg.mediaAuth == "" {
		return key
	}
	profile := nativeProfileID(engine)
	if profile == "" {
		profile = "android"
	}
	if grant := s.cfg.mediaAuth.lookup(id, profile); grant != nil {
		sum := sha256.Sum256([]byte(grant.GVSToken))
		return key + "\x00" + id + "\x00" + string(sum[:])
	}
	return key
}

func (state *audioTransportState) prefersBrowser(key string, now time.Time) bool {
	state.mu.Lock()
	defer state.mu.Unlock()
	for candidate, expiry := range state.rejected {
		if !expiry.After(now) {
			delete(state.rejected, candidate)
		}
	}
	return state.rejected[key].After(now)
}

func (state *audioTransportState) record(key string, err error, now time.Time) {
	state.mu.Lock()
	defer state.mu.Unlock()
	if err == nil {
		delete(state.rejected, key)
		return
	}
	if key == "" || !errors.Is(err, errStreamAuthorization) {
		return
	}
	if state.rejected == nil {
		state.rejected = make(map[string]time.Time)
	}
	if len(state.rejected) >= 64 {
		var oldest string
		var earliest time.Time
		for candidate, expiry := range state.rejected {
			if earliest.IsZero() || expiry.Before(earliest) {
				oldest, earliest = candidate, expiry
			}
		}
		delete(state.rejected, oldest)
	}
	state.rejected[key] = now.Add(audioAuthorizationCooldown)
}

type nativeStartupProbe struct {
	mu      sync.Mutex
	cancel  context.CancelCauseFunc
	timer   *time.Timer
	stopped bool
}

func newNativeStartupProbe(parent context.Context) (context.Context, *nativeStartupProbe) {
	probeCtx, cancel := context.WithCancelCause(parent)
	return probeCtx, &nativeStartupProbe{cancel: cancel}
}

func (p *nativeStartupProbe) Arm() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopped || p.timer != nil {
		return
	}
	p.timer = time.AfterFunc(audioNativeStartupTimeout, func() { p.cancel(errAudioNativeStartup) })
}

func (p *nativeStartupProbe) Stop() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stopped = true
	if p.timer != nil {
		p.timer.Stop()
	}
}

func (p *nativeStartupProbe) Close() {
	if p == nil {
		return
	}
	p.Stop()
	p.cancel(nil)
}

func retryAudioWithBrowser(err error) bool {
	if errors.Is(err, errStreamRateLimited) || errors.Is(err, errStorage) || errors.Is(err, errLimit) || errors.Is(err, errItemReservation) {
		return false
	}
	return errors.Is(err, errAudioNativeStartup) || errors.Is(err, errRead) || errors.Is(err, errMetadata)
}

func (s *server) downloadAudioSource(ctx context.Context, j *jobState, engine nativeClient, video *youtube.Video, format *youtube.Format, path, partKey string, itemIndex int, budget int64, progress func(int64)) (int64, error) {
	started := time.Now()
	duration, _ := strconv.ParseInt(format.ApproxDurationMs, 10, 64)
	canBrowser := s.browserFactory != nil && !s.bandwidthLimited() && duration > 0
	key := s.nativeTransportKey(engine, video.ID, format)
	var provider browserMediaProvider
	resumeBrowser := false
	resumeNative := false
	if canBrowser && s.store != nil {
		part, err := s.store.loadPart(j.ID, itemIndex, partKey)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, errStorage
		}
		// The capture helper validates identity and bytes before resuming. Select
		// its persisted method first so a restart cannot discard browser progress.
		resumeBrowser = err == nil && part.Method == "browser-sabr" && part.Path == path
		resumeNative = err == nil && part.Method == "native-range" && part.Path == path && part.CompletedBytes > 0
	}
	if canBrowser && (resumeBrowser || (!resumeNative && s.audioTransport.prefersBrowser(key, time.Now()))) {
		provider = s.acquireAdaptiveBrowser(ctx)
		if resumeBrowser && provider == nil {
			if ctx.Err() != nil {
				return 0, ctx.Err()
			}
			return 0, errBrowserUnavailable
		}
	}
	var nativeErr error
	if provider == nil {
		// Bound only startup after a host slot is actually acquired so queuing
		// behind concurrent downloads never trips spurious browser fallbacks.
		nativeCtx := ctx
		var probe *nativeStartupProbe
		var authorizationErr, rateLimitErr error
		if canBrowser {
			nativeCtx, probe = newNativeStartupProbe(ctx)
			defer probe.Close()
		}
		size, _, err := s.downloadAdaptiveRanges(nativeCtx, j, engine, video, format, path, partKey, itemIndex, budget, func(written int64) {
			if written > 0 {
				probe.Stop()
			}
			if progress != nil {
				progress(written)
			}
		}, nil, adaptiveRangePolicy{
			onNativeAcquired: func() { probe.Arm() },
			onNativeBytes:    func(int64) { probe.Stop() },
			onNativeProgress: func(int64) { probe.Stop() },
			onNativeFailure: func(err error) {
				if errors.Is(err, errStreamAuthorization) {
					authorizationErr = err
				}
				if errors.Is(err, errStreamRateLimited) {
					rateLimitErr = err
					// An explicit server delay takes precedence over startup probing.
					probe.Stop()
				}
			},
		})
		probe.Stop()
		if ctx.Err() != nil {
			return size, ctx.Err()
		}
		if errors.Is(context.Cause(nativeCtx), errAudioNativeStartup) {
			if rateLimitErr != nil {
				err = rateLimitErr
			} else {
				err = errAudioNativeStartup
			}
		}
		cacheErr := err
		if err != nil && authorizationErr != nil {
			cacheErr = authorizationErr
		}
		s.audioTransport.record(key, cacheErr, time.Now())
		if err == nil || !canBrowser || !retryAudioWithBrowser(err) {
			if os.Getenv("YTDL_TRACE_PERFORMANCE") != "" {
				log.Printf("audio acquisition transport=native bytes=%d elapsed=%s error=%v", size, time.Since(started).Round(time.Millisecond), err)
			}
			return size, err
		}
		nativeErr = err
		provider = s.acquireAdaptiveBrowser(ctx)
		if provider == nil {
			return size, err
		}
	}
	defer provider.Close()
	// Native MP4 ranges and browser SABR fragments must never be appended to
	// each other. Browser checkpoints, when already selected by the cooldown,
	// still resume through the regular browser checkpoint machinery.
	if nativeErr != nil {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return 0, errStorage
		}
		if err := s.deleteDownloadPart(j, itemIndex, partKey); err != nil {
			return 0, errStorage
		}
	}
	size, browserUsed, err := s.downloadAdaptiveRanges(ctx, j, engine, video, format, path, partKey, itemIndex, budget, progress, provider, adaptiveRangePolicy{nativeFailure: nativeErr})
	if err == nil && !browserUsed {
		s.audioTransport.record(key, nil, time.Now())
	}
	if os.Getenv("YTDL_TRACE_PERFORMANCE") != "" {
		log.Printf("audio acquisition browser=%t bytes=%d elapsed=%s error=%v", browserUsed, size, time.Since(started).Round(time.Millisecond), err)
	}
	return size, err
}

func (s *server) hasCheckpointMethod(j *jobState, itemIndex int, partKey, path, method string) (bool, error) {
	if s.store == nil {
		return false, nil
	}
	part, err := s.store.loadPart(j.ID, itemIndex, partKey)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, errStorage
	}
	if part.Method != method || part.Path != path {
		return false, nil
	}
	if method == "native-range" {
		return part.CompletedBytes > 0, nil
	}
	return true, nil
}

// shouldTryNativeAdaptive reports whether an adaptive video/audio pair should
// attempt fast parallel native HTTP ranges before lazily starting Chrome.
func (s *server) shouldTryNativeAdaptive(j *jobState, itemIndex int, engine nativeClient, id string, videoFormat, audioFormat *youtube.Format, videoPart, audioPart string) (bool, error) {
	if videoFormat == nil || audioFormat == nil || videoFormat.URL == "" || audioFormat.URL == "" ||
		videoFormat.ContentLength <= 0 || audioFormat.ContentLength <= 0 {
		return false, nil
	}
	canBrowser := s.browserFactory != nil && !s.bandwidthLimited()
	if !canBrowser {
		return true, nil
	}
	for _, check := range []struct{ key, path string }{{"video", videoPart}, {"audio", audioPart}} {
		if resumeBrowser, err := s.hasCheckpointMethod(j, itemIndex, check.key, check.path, "browser-sabr"); err != nil {
			return false, err
		} else if resumeBrowser {
			return false, nil
		}
	}
	now := time.Now()
	videoResumeNative, err := s.hasCheckpointMethod(j, itemIndex, "video", videoPart, "native-range")
	if err != nil {
		return false, err
	}
	audioResumeNative, err := s.hasCheckpointMethod(j, itemIndex, "audio", audioPart, "native-range")
	if err != nil {
		return false, err
	}
	if !videoResumeNative && s.audioTransport.prefersBrowser(s.nativeTransportKey(engine, id, videoFormat), now) {
		return false, nil
	}
	if !audioResumeNative && s.audioTransport.prefersBrowser(s.nativeTransportKey(engine, id, audioFormat), now) {
		return false, nil
	}
	return true, nil
}

func (s *server) downloadNativeAdaptiveTrack(ctx context.Context, j *jobState, engine nativeClient, video *youtube.Video, format *youtube.Format, path, partKey string, itemIndex int, budget int64, canBrowser bool, progress func(int64)) (int64, error) {
	key := s.nativeTransportKey(engine, video.ID, format)
	nativeCtx := ctx
	var probe *nativeStartupProbe
	var authorizationErr, rateLimitErr error
	if canBrowser {
		nativeCtx, probe = newNativeStartupProbe(ctx)
		defer probe.Close()
	}
	size, _, err := s.downloadAdaptiveRanges(nativeCtx, j, engine, video, format, path, partKey, itemIndex, budget, func(written int64) {
		if written > 0 {
			probe.Stop()
		}
		if progress != nil {
			progress(written)
		}
	}, nil, adaptiveRangePolicy{
		onNativeAcquired: func() { probe.Arm() },
		onNativeBytes:    func(int64) { probe.Stop() },
		onNativeProgress: func(int64) { probe.Stop() },
		onNativeFailure: func(failure error) {
			if errors.Is(failure, errStreamAuthorization) {
				authorizationErr = failure
			}
			if errors.Is(failure, errStreamRateLimited) {
				rateLimitErr = failure
				probe.Stop()
			}
		},
	})
	probe.Stop()
	if ctx.Err() != nil && err != nil && !errors.Is(err, errStorage) && !errors.Is(err, errStreamRateLimited) {
		return size, ctx.Err()
	}
	if errors.Is(context.Cause(nativeCtx), errAudioNativeStartup) {
		if rateLimitErr != nil {
			err = rateLimitErr
		} else {
			err = errAudioNativeStartup
		}
	}
	cacheErr := err
	if err != nil && authorizationErr != nil {
		cacheErr = authorizationErr
	}
	s.audioTransport.record(key, cacheErr, time.Now())
	return size, err
}

// downloadNativeAdaptivePair downloads adaptive video and audio tracks
// concurrently over native HTTP ranges before resorting to headless Chrome.
func (s *server) downloadNativeAdaptivePair(ctx context.Context, j *jobState, engine nativeClient, video *youtube.Video, videoFormat, audioFormat *youtube.Format, videoPart, audioPart string, itemIndex int, budget int64, canBrowser bool, progress func(int64, int64)) (videoSize, audioSize int64, videoErr, audioErr error) {
	if videoFormat.ContentLength <= 0 || audioFormat.ContentLength <= 0 {
		return 0, 0, errLength, errLength
	}
	if videoFormat.ContentLength > budget || audioFormat.ContentLength > budget-videoFormat.ContentLength {
		return 0, 0, errItemReservation, errItemReservation
	}
	pairCtx, cancelPair := context.WithCancelCause(ctx)
	defer cancelPair(nil)
	var videoBytes, audioBytes atomic.Int64
	report := func() {
		if progress != nil {
			progress(videoBytes.Load(), audioBytes.Load())
		}
	}
	shouldCancelPeer := func(err error) bool {
		return errors.Is(err, errStreamRateLimited) || errors.Is(err, errStorage) || errors.Is(err, errLimit) || errors.Is(err, errItemReservation) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
	}
	// When Chrome can substitute a different WebM representation, speculative
	// ranges cannot be spliced into it. Only gate fresh, large stereo pairs.
	// MP4 has separate native AAC fallbacks and benefits from finishing video.
	var audioStarted chan struct{}
	if canBrowser && videoFormat.ContentLength >= nativeVideoLargeThreshold && audioFormat.AudioChannels <= 2 {
		if kind, _, _ := formatType(videoFormat); kind == "video/webm" {
			_, vErr := os.Lstat(videoPart)
			_, aErr := os.Lstat(audioPart)
			if errors.Is(vErr, os.ErrNotExist) && errors.Is(aErr, os.ErrNotExist) {
				audioStarted = make(chan struct{})
			}
		}
	}
	audioDone := make(chan struct{})
	go func() {
		defer close(audioDone)
		var started sync.Once
		audioSize, audioErr = s.downloadNativeAdaptiveTrack(pairCtx, j, engine, video, audioFormat, audioPart, "audio", itemIndex, audioFormat.ContentLength, canBrowser, func(n int64) {
			if audioStarted != nil && n > 0 {
				started.Do(func() { close(audioStarted) })
			}
			audioBytes.Store(n)
			report()
		})
		// After the timeout, let a mostly downloaded video finish so it
		// can still be muxed with a separately captured audio track.
		earlyRejection := audioStarted != nil && audioBytes.Load() == 0 &&
			retryAudioWithBrowser(audioErr) && videoBytes.Load() < videoFormat.ContentLength/2
		if audioErr != nil && (shouldCancelPeer(audioErr) || earlyRejection) {
			cancelPair(audioErr)
		}
	}()
	if audioStarted != nil {
		// The first live byte releases the video immediately. Bound the wait
		// even if the audio host is saturated or stalls before sending headers.
		select {
		case <-audioStarted:
		case <-audioDone:
		case <-time.After(2 * time.Second):
		case <-pairCtx.Done():
		}
		if pairCtx.Err() != nil {
			<-audioDone
			if os.Getenv("YTDL_TRACE_PERFORMANCE") != "" && ctx.Err() == nil {
				log.Printf("native video deferred itag=%d audio_itag=%d", videoFormat.ItagNo, audioFormat.ItagNo)
			}
			return 0, audioSize, context.Cause(pairCtx), audioErr
		}
	}
	videoSize, videoErr = s.downloadNativeAdaptiveTrack(pairCtx, j, engine, video, videoFormat, videoPart, "video", itemIndex, videoFormat.ContentLength, canBrowser, func(n int64) {
		videoBytes.Store(n)
		report()
	})
	if videoErr != nil && shouldCancelPeer(videoErr) {
		cancelPair(videoErr)
	}
	<-audioDone
	// Internal peer cancellation must preserve the cause for browser fallback.
	// Never turn a caller cancellation or a storage failure into a retry.
	if ctx.Err() == nil && errors.Is(videoErr, context.Canceled) && !errors.Is(videoErr, errStorage) {
		videoErr = context.Cause(pairCtx)
	}
	return videoSize, audioSize, videoErr, audioErr
}
