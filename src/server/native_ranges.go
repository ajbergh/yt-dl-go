package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kkdai/youtube/v2"
)

var (
	errStreamAuthorization = errors.New("media authorization was rejected; retry with a refreshed session")
	errStreamExpired       = errors.New("media source expired before transfer completed")
	errStreamRateLimited   = errors.New("media server rate limited the transfer; retry later")
)

type nativeRangeFailure struct {
	status           int
	delay            time.Duration
	expired          bool
	rangeUnsupported bool
}

func (failure *nativeRangeFailure) Error() string {
	switch {
	case failure.status == 429:
		return errStreamRateLimited.Error()
	case failure.expired:
		return errStreamExpired.Error()
	case failure.status == 401 || failure.status == 403:
		return errStreamAuthorization.Error()
	}
	return errRead.Error()
}
func (failure *nativeRangeFailure) Unwrap() []error {
	causes := []error{errRead}
	switch {
	case failure.status == 429:
		causes = append(causes, errStreamRateLimited)
	case failure.expired:
		causes = append(causes, errStreamExpired)
	case failure.status == 401 || failure.status == 403:
		causes = append(causes, errStreamAuthorization)
	}
	return causes
}
func retryAfterDelay(value string, now time.Time) time.Duration {
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil && seconds >= 0 {
		if seconds > 3600 {
			return time.Hour
		}
		return time.Duration(seconds) * time.Second
	}
	if date, err := http.ParseTime(value); err == nil && date.After(now) {
		return date.Sub(now)
	}
	return 0
}
func sourceURLExpired(raw string, now time.Time) bool {
	parsed, err := url.Parse(raw)
	if err != nil {
		return false
	}
	seconds, err := strconv.ParseInt(parsed.Query().Get("expire"), 10, 64)
	return err == nil && !time.Unix(seconds, 0).After(now)
}

type nativeHostSlot struct {
	users int
	slots chan struct{}
}

// Per-transfer range worker count and shared per-host cap across concurrent
// jobs. Separating the host cap from per-stream concurrency lets multiple
// items and parallel video+audio tracks share a CDN host without starving each
// other while still bounding total in-flight sockets.
const nativeRangeConcurrency = 4
const nativeVideoLargeRangeConcurrency = 6
const nativeVideoLargeThreshold int64 = 64 * 1024 * 1024
const maxNativeHostRequests = 64
const maxNativeTransportConnsPerHost = 32
const nativeChunkTransientRetries = 2
const nativeCheckpointMinInterval = 3 * time.Second
const nativeCheckpointMaxIntervalBytes int64 = 32 * 1024 * 1024

const audioRangeMaxChunkSize int64 = 1024 * 1024
const videoRangeMinChunkSize int64 = 1024 * 1024

func nativeRangeWorkerCount(format *youtube.Format, total int64) int {
	if format != nil && total >= nativeVideoLargeThreshold {
		if kind, _, ok := formatType(format); ok && strings.HasPrefix(kind, "video/") {
			return nativeVideoLargeRangeConcurrency
		}
	}
	return nativeRangeConcurrency
}

func nativeRangeChunkSize(format *youtube.Format, total, start int64, limited bool) int64 {
	if format == nil {
		return adaptiveRangeChunkSize
	}
	kind, _, ok := formatType(format)
	if !ok {
		return adaptiveRangeChunkSize
	}
	const alignment int64 = 64 * 1024
	if strings.HasPrefix(kind, "audio/") {
		// Avoid extra request setup for very small sources. For ordinary tracks,
		// aim for four initial requests without producing tiny ranges on long ones.
		if total > 0 && total <= 512*1024 {
			return total
		}
		size := max(int64(256*1024), min(audioRangeMaxChunkSize, (total-1)/nativeRangeConcurrency+1))
		return ((size + alignment - 1) / alignment) * alignment
	}
	if strings.HasPrefix(kind, "video/") && total > start {
		remaining := total - start
		// With a shared bandwidth cap, preserve the original request count.
		if limited {
			remaining = min(total, int64(nativeRangeWorkerCount(format, total))*adaptiveRangeChunkSize)
		}
		if remaining <= videoRangeMinChunkSize {
			return remaining
		}
		// Spread the remaining bytes evenly across the fewest rounds of
		// requests that fit the chunk cap. Workers still claim work continuously.
		workers := int64(nativeRangeWorkerCount(format, total))
		rounds := int64(1)
		if !limited {
			rounds += (remaining - 1) / (workers * adaptiveRangeChunkSize)
		}
		size := max(videoRangeMinChunkSize, (remaining-1)/(rounds*workers)+1)
		return min(adaptiveRangeChunkSize, ((size+alignment-1)/alignment)*alignment)
	}
	return adaptiveRangeChunkSize
}

var nativeHosts = struct {
	sync.Mutex
	entries map[string]*nativeHostSlot
}{entries: make(map[string]*nativeHostSlot)}

func acquireNativeHost(ctx context.Context, host string) (func(), error) {
	nativeHosts.Lock()
	slot := nativeHosts.entries[host]
	if slot == nil {
		slot = &nativeHostSlot{slots: make(chan struct{}, maxNativeHostRequests)}
		nativeHosts.entries[host] = slot
	}
	slot.users++
	nativeHosts.Unlock()
	put := func() {
		nativeHosts.Lock()
		slot.users--
		if slot.users == 0 {
			delete(nativeHosts.entries, host)
		}
		nativeHosts.Unlock()
	}
	select {
	case slot.slots <- struct{}{}:
		return func() { <-slot.slots; put() }, nil
	case <-ctx.Done():
		put()
		return nil, ctx.Err()
	}
}

type nativeRangeChunk struct {
	start, end int64
	data       []byte
	elapsed    time.Duration
}

// Keep small/audio and video buffers separate so an audio worker never retains
// an 8 MiB allocation from a previous video transfer.
var nativeRangeBuffers, nativeAudioRangeBuffers sync.Pool

func getNativeRangeBuffer(size int64) []byte {
	pool, capacity := &nativeRangeBuffers, adaptiveRangeChunkSize+1
	if size <= audioRangeMaxChunkSize+1 {
		pool, capacity = &nativeAudioRangeBuffers, audioRangeMaxChunkSize+1
	}
	if pooled, ok := pool.Get().(*[]byte); ok && int64(cap(*pooled)) >= size {
		return (*pooled)[:size]
	}
	return make([]byte, size, max(size, capacity))
}

func putNativeRangeBuffer(buffer []byte) {
	switch int64(cap(buffer)) {
	case adaptiveRangeChunkSize + 1:
		buffer = buffer[:0]
		nativeRangeBuffers.Put(&buffer)
	case audioRangeMaxChunkSize + 1:
		buffer = buffer[:0]
		nativeAudioRangeBuffers.Put(&buffer)
	}
}

func (s *server) readNativeRange(ctx context.Context, client *http.Client, profile youtubeClientProfile, format *youtube.Format, chunk *nativeRangeChunk, progress ...func(int64)) error {
	return s.readNativeRangeWithAcquired(ctx, client, profile, format, chunk, nil, progress...)
}

func (s *server) readNativeRangeWithAcquired(ctx context.Context, client *http.Client, profile youtubeClientProfile, format *youtube.Format, chunk *nativeRangeChunk, onAcquired func(), progress ...func(int64)) error {
	parsed, err := url.Parse(format.URL)
	if err != nil {
		return errRead
	}
	query := parsed.Query()
	query.Del("range")
	parsed.RawQuery = query.Encode()
	release, err := acquireNativeHost(ctx, parsed.Host)
	if err != nil {
		return err
	}
	defer release()
	if onAcquired != nil {
		onAcquired()
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return errRead
	}
	request.Header.Set("User-Agent", profile.client.UserAgent)
	request.Header.Set("Origin", profile.origin)
	request.Header.Set("Sec-Fetch-Mode", "navigate")
	request.Header.Set("Accept-Encoding", "identity")
	request.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", chunk.start, chunk.end))
	started := time.Now()
	response, err := client.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &nativeRangeFailure{}
	}
	defer response.Body.Close()
	if !validRangeResponse(response, chunk.start, chunk.end, format.ContentLength) {
		return &nativeRangeFailure{
			status:           response.StatusCode,
			delay:            retryAfterDelay(response.Header.Get("Retry-After"), time.Now()),
			expired:          sourceURLExpired(format.URL, time.Now()),
			rangeUnsupported: response.StatusCode == http.StatusOK && (chunk.start > 0 || chunk.end+1 < format.ContentLength),
		}
	}
	reader := newIdleDeadlineReader(response.Body, transferIdleTimeout, func() { _ = response.Body.Close() })
	// The range length is known and bounded. Avoid ReadAll's repeated growth
	// and copies for each concurrent chunk; keep one extra byte to reject an
	// oversized response rather than silently accepting a valid-looking prefix.
	expected := chunk.end - chunk.start + 1
	data := getNativeRangeBuffer(expected + 1)
	var notify func(int64)
	if len(progress) > 0 {
		notify = progress[0]
	}
	n, err := io.ReadFull(nativeByteReader{reader: s.bandwidthReader(ctx, reader), progress: notify}, data)
	if ctx.Err() != nil {
		putNativeRangeBuffer(data)
		return ctx.Err()
	}
	if err != io.ErrUnexpectedEOF || int64(n) != expected {
		putNativeRangeBuffer(data)
		return &nativeRangeFailure{}
	}
	chunk.data, chunk.elapsed = data[:n], time.Since(started)
	return nil
}

func shouldRefreshSlowRange(bytes int64, elapsed time.Duration, bandwidthLimit int64) bool {
	return bandwidthLimit == 0 && elapsed >= 10*time.Second && float64(bytes)/elapsed.Seconds() < 100*1024
}

// nativeStopError marks a failure retrying cannot fix (storage or checkpoint
// persistence) so the retry loop returns it unchanged.
type nativeStopError struct{ err error }

func (e nativeStopError) Error() string { return e.err.Error() }
func (e nativeStopError) Unwrap() error { return e.err }

func isTransientChunkFailure(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var failure *nativeRangeFailure
	if !errors.As(err, &failure) || failure == nil {
		return false
	}
	if failure.rangeUnsupported || failure.expired || failure.delay > 0 {
		return false
	}
	switch failure.status {
	case 0, 500, 502, 503, 504:
		return true
	default:
		return false
	}
}

// runNativeRangePipeline keeps range workers busy
// continuously: a worker that finishes a chunk writes it at its offset and
// immediately claims the next one, so one slow chunk no longer idles the other
// slots and disk syncs never stall the network. Only the contiguous prefix of
// written chunks is synced and checkpointed, preserving resume semantics. It
// returns the durable contiguous offset even when it fails.
func (s *server) runNativeRangePipeline(ctx context.Context, client *http.Client, profile youtubeClientProfile, format func() *youtube.Format, onSlow func(context.Context), observer nativeRangeObserver, file *os.File, start, total int64, checkpoint func(int64) error, retryForbidden bool) (int64, error) {
	ctx, cancel := context.WithCancel(ctx)
	var slowWG sync.WaitGroup
	defer func() {
		// A refresh can only help this pipeline. Stop it before joining it.
		cancel()
		slowWG.Wait()
	}()
	currentFmt := format()
	limited := s.bandwidth != nil && s.bandwidth.Limit() > 0
	chunkSize := nativeRangeChunkSize(currentFmt, total, start, limited)
	workerCount := nativeRangeWorkerCount(currentFmt, total)
	// Some media servers reject large ranges, others serve only a prefix.
	// After refreshing a 403, verify the last chunk before sending more
	// requests. Write it exactly once through the normal checkpoint pipeline.
	endOffset := total
	var tailReady chan struct{}
	if retryForbidden {
		chunkSize = min(chunkSize, 2<<20)
		endOffset = start + ((total-start-1)/chunkSize)*chunkSize
		tailReady = make(chan struct{})
	}
	bytesProgressCb, liveProgressCb := observer.bytesProgress, observer.liveProgress
	var liveBytes atomic.Int64
	liveBytes.Store(start)
	var lastLiveNs atomic.Int64
	emitLive := func(force bool) {
		if liveProgressCb == nil {
			return
		}
		now := time.Now().UnixNano()
		if !force {
			prev := lastLiveNs.Load()
			if now-prev < int64(200*time.Millisecond) || !lastLiveNs.CompareAndSwap(prev, now) {
				return
			}
		} else {
			lastLiveNs.Store(now)
		}
		current := liveBytes.Load()
		if current > total {
			current = total
		}
		if current < start {
			current = start
		}
		liveProgressCb(current)
	}
	type rangeResult struct {
		start, end int64
		elapsed    time.Duration
		err        error
	}
	results := make(chan rangeResult, 4*workerCount)
	var cursor atomic.Int64
	cursor.Store(start)
	var workers sync.WaitGroup
	for worker := range workerCount {
		workers.Add(1)
		go func() {
			defer workers.Done()
			tail := retryForbidden && worker == 0
			if retryForbidden && !tail {
				select {
				case <-tailReady:
				case <-ctx.Done():
					return
				}
			}
			for ctx.Err() == nil {
				first := endOffset
				if !tail {
					first = cursor.Add(chunkSize) - chunkSize
					if first >= endOffset {
						return
					}
				}
				chunk := nativeRangeChunk{start: first, end: min(first+chunkSize, total) - 1}
				var err error
				for chunkAttempt := 0; chunkAttempt <= nativeChunkTransientRetries; chunkAttempt++ {
					if chunkAttempt > 0 {
						backoff := time.Duration(chunkAttempt) * 150 * time.Millisecond
						timer := time.NewTimer(backoff)
						select {
						case <-ctx.Done():
							timer.Stop()
							err = ctx.Err()
						case <-timer.C:
							err = nil
						}
						if err != nil {
							break
						}
					}
					var attemptRead int64
					chunkBytesCb := func(n int64) {
						attemptRead += n
						liveBytes.Add(n)
						emitLive(false)
					}
					err = s.readNativeRangeWithAcquired(ctx, client, profile, format(), &chunk, observer.acquired, chunkBytesCb)
					if err == nil {
						if attemptRead > 0 && bytesProgressCb != nil {
							bytesProgressCb(attemptRead)
						}
					} else if attemptRead > 0 {
						// A failed attempt is not delivered progress; undo its live bytes
						// and report the corrected total before any retry.
						liveBytes.Add(-attemptRead)
						emitLive(true)
					}
					if err == nil || ctx.Err() != nil || !isTransientChunkFailure(err) {
						break
					}
				}
				if err == nil {
					written, writeErr := file.WriteAt(chunk.data, chunk.start)
					putNativeRangeBuffer(chunk.data)
					if writeErr != nil || written != int(chunk.end-chunk.start+1) {
						err = nativeStopError{errStorage}
					}
				}
				results <- rangeResult{start: chunk.start, end: chunk.end + 1, elapsed: chunk.elapsed, err: err}
				if err != nil {
					return
				}
				if tail {
					close(tailReady)
					tail = false
				}
			}
		}()
	}
	go func() { workers.Wait(); close(results) }()

	completed := make(map[int64]int64, 2*workerCount)
	prefix, checkpointed := start, start
	lastFlush := time.Now()
	var firstErr error
	fail := func(err error) {
		if firstErr == nil {
			firstErr = err
		}
		cancel()
	}
	flush := func() error {
		if prefix == checkpointed {
			return nil
		}
		// Sync covers every chunk already written, including those past the
		// prefix; only the prefix is published.
		if err := file.Sync(); err != nil {
			return nativeStopError{errStorage}
		}
		if err := checkpoint(prefix); err != nil {
			return nativeStopError{err}
		}
		checkpointed = prefix
		lastFlush = time.Now()
		return nil
	}
	slowChecked := false
	for result := range results {
		if result.err != nil {
			fail(result.err)
			continue
		}
		previousPrefix := prefix
		completed[result.start] = result.end
		for end, ok := completed[prefix]; ok; end, ok = completed[prefix] {
			delete(completed, prefix)
			prefix = end
		}
		if firstErr != nil {
			continue
		}
		// This is verified, written progress, not a durable resume checkpoint.
		// Startup detection need not wait for a whole checkpoint window.
		if prefix > previousPrefix && observer.progress != nil {
			observer.progress(prefix)
		}
		if prefix > previousPrefix {
			emitLive(prefix >= total)
		}
		if !slowChecked && onSlow != nil && cursor.Load() < endOffset {
			limit := int64(0)
			if s.bandwidth != nil {
				limit = s.bandwidth.Limit()
			}
			if shouldRefreshSlowRange(result.end-result.start, result.elapsed, limit) {
				slowChecked = true
				slowWG.Add(1)
				go func() {
					defer slowWG.Done()
					onSlow(ctx)
				}()
			}
		}
		pendingBytes := prefix - checkpointed
		if prefix >= total ||
			(pendingBytes >= int64(workerCount)*chunkSize &&
				(time.Since(lastFlush) >= nativeCheckpointMinInterval || pendingBytes >= nativeCheckpointMaxIntervalBytes)) {
			if err := flush(); err != nil {
				fail(err)
			}
		}
	}
	// Persist whatever contiguous progress survived so a retry or resume does
	// not refetch it.
	if err := flush(); err != nil && firstErr == nil {
		firstErr = err
	}
	return prefix, firstErr
}

type nativeRangeObserver struct {
	failure       func(error)
	progress      func(int64)
	bytesProgress func(int64)
	liveProgress  func(int64)
	acquired      func()
}

func (s *server) downloadNativeSequential(ctx context.Context, client *http.Client, profile youtubeClientProfile, format *youtube.Format, file *os.File, checkpoint func(int64) error, observer nativeRangeObserver) (int64, error) {
	parsed, err := url.Parse(format.URL)
	if err != nil {
		return 0, errRead
	}
	query := parsed.Query()
	query.Del("range")
	parsed.RawQuery = query.Encode()
	release, err := acquireNativeHost(ctx, parsed.Host)
	if err != nil {
		return 0, err
	}
	defer release()
	if observer.acquired != nil {
		observer.acquired()
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return 0, errRead
	}
	request.Header.Set("User-Agent", profile.client.UserAgent)
	request.Header.Set("Origin", profile.origin)
	request.Header.Set("Sec-Fetch-Mode", "navigate")
	request.Header.Set("Accept-Encoding", "identity")
	response, err := client.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		return 0, &nativeRangeFailure{}
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return 0, &nativeRangeFailure{
			status:  response.StatusCode,
			delay:   retryAfterDelay(response.Header.Get("Retry-After"), time.Now()),
			expired: sourceURLExpired(format.URL, time.Now()),
		}
	}
	if err := file.Truncate(0); err != nil {
		return 0, errStorage
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return 0, errStorage
	}
	if err := checkpoint(0); err != nil {
		return 0, nativeStopError{err}
	}
	reader := nativeByteReader{
		reader:   s.bandwidthReader(ctx, newIdleDeadlineReader(response.Body, transferIdleTimeout, func() { _ = response.Body.Close() })),
		progress: observer.bytesProgress,
	}
	written, err := copyStream(ctx, file, reader, format.ContentLength, format.ContentLength, func(n int64) {
		if observer.progress != nil {
			observer.progress(n)
		}
	})
	if err != nil {
		return written, err
	}
	if err := file.Sync(); err != nil {
		return written, errStorage
	}
	if err := checkpoint(written); err != nil {
		return written, nativeStopError{err}
	}
	return written, nil
}

func (s *server) downloadNativeRangeWindows(ctx context.Context, engine nativeClient, videoID string, selected *youtube.Format, file *os.File, start int64, profileID string, checkpoint func(int64) error, observers ...nativeRangeObserver) (int64, error) {
	offset, err := s.downloadRangeSource(ctx, engine, videoID, selected, file, start, profileID, checkpoint, nil, observers...)
	e, ok := engine.(interface{ mediaLookup() *mediaResolver })
	if !ok || (!errors.Is(err, errStreamAuthorization) && !errors.Is(err, errStreamExpired)) || ctx.Err() != nil {
		return offset, err
	}
	// Keep the selected representation and its verified checkpoint. The
	// resolver supplies only a fresh delivery URL for that same revision.
	resolver := e.mediaLookup()
	if resolver == nil {
		return offset, err
	}
	var previous *mediaResult
	for range 2 {
		result := resolver.get(ctx, videoID, previous)
		if ctx.Err() != nil {
			return offset, ctx.Err()
		}
		source := result.match(selected)
		if source == nil {
			if os.Getenv("YTDL_TRACE_PERFORMANCE") != "" {
				log.Printf("native resolver miss itag=%d candidates=%d", selected.ItagNo, len(result.formats))
			}
			break
		}
		if os.Getenv("YTDL_TRACE_PERFORMANCE") != "" {
			log.Printf("native resolver itag=%d client=%s grant=%t", selected.ItagNo, tvProfile.client.Name, source.grant != nil)
		}
		f := *selected
		f.URL = source.url
		retries := resolver.retryAfter
		for {
			offset, err = s.downloadRangeSource(ctx, nil, videoID, &f, file, offset, profileID, checkpoint, source, observers...)
			delay, remaining := nextPlaybackRetry(err, time.Since(result.received), retries)
			if delay == 0 {
				break
			}
			retries = remaining
			select {
			case <-ctx.Done():
				return offset, ctx.Err()
			case <-time.After(delay):
			}
		}
		if !errors.Is(err, errStreamExpired) {
			break
		}
		previous = result
	}
	return offset, err
}

// Newly issued TV URLs sometimes reject the tail for a few seconds. Both
// tracks retry the same URL on a shared schedule, skipping elapsed slots.
func nextPlaybackRetry(err error, age time.Duration, slots []time.Duration) (time.Duration, []time.Duration) {
	var failure *nativeRangeFailure
	if !errors.As(err, &failure) || failure.status != http.StatusForbidden || failure.expired {
		return 0, nil
	}
	for i, slot := range slots {
		if delay := slot - age; delay > 0 && delay >= failure.delay {
			return delay, slots[i+1:]
		}
	}
	return 0, nil
}

func (s *server) downloadRangeSource(ctx context.Context, engine nativeClient, videoID string, selected *youtube.Format, file *os.File, start int64, profileID string, checkpoint func(int64) error, source *resolvedMedia, observers ...nativeRangeObserver) (int64, error) {
	var observer nativeRangeObserver
	if len(observers) > 0 {
		observer = observers[0]
	}
	if os.Getenv("YTDL_TRACE_PERFORMANCE") != "" {
		began := time.Now()
		var requests, received atomic.Int64
		acquired, progress := observer.acquired, observer.bytesProgress
		failure := observer.failure
		observer.failure = func(err error) {
			var response *nativeRangeFailure
			if errors.As(err, &response) {
				log.Printf("native range failure itag=%d status=%d expired=%t unsupported=%t retry_after=%s received_bytes=%d",
					selected.ItagNo, response.status, response.expired, response.rangeUnsupported, response.delay, received.Load())
			}
			if failure != nil {
				failure(err)
			}
		}
		observer.acquired = func() {
			requests.Add(1)
			if acquired != nil {
				acquired()
			}
		}
		observer.bytesProgress = func(n int64) {
			received.Add(n)
			if progress != nil {
				progress(n)
			}
		}
		defer func(offset int64) {
			elapsed := time.Since(began)
			n := received.Load()
			log.Printf("download metrics mode=native itag=%d start=%d elapsed=%s requests=%d received_bytes=%d MiB_per_sec=%.2f", selected.ItagNo, offset, elapsed.Round(time.Millisecond), requests.Load(), n, float64(n)/(1<<20)/elapsed.Seconds())
		}(start)
	}
	base := s.rangeHTTPClient
	if base == nil {
		base = pooledNativeRangeHTTPClient(0)
	}
	var formatLock sync.RWMutex
	current := selected
	currentFormat := func() *youtube.Format {
		formatLock.RLock()
		defer formatLock.RUnlock()
		return current
	}
	setFormat := func(format *youtube.Format) {
		formatLock.Lock()
		current = format
		formatLock.Unlock()
	}
	attempt := 0
	forceSequential := false
	retryForbidden := source != nil
	for start < selected.ContentLength {
		if err := ctx.Err(); err != nil {
			return start, err
		}
		profile := youtubeClientProfile{id: "android", client: youtube.AndroidClient, origin: "https://youtube.com"}
		if provider, ok := engine.(interface{ RequestProfile() youtubeClientProfile }); ok {
			profile = provider.RequestProfile()
		}
		// Reload after a metadata refresh so rotated grants are usable without
		// changing the track fingerprint or discarding its verified prefix.
		var client *http.Client
		if source != nil {
			profile = tvProfile
			client = source.grant.client(base, profile, selected.ItagNo)
		} else {
			client = s.cfg.mediaAuth.client(base, videoID, profile, selected.ItagNo)
		}
		var next int64
		var err error
		if forceSequential {
			start = 0
			written, seqErr := s.downloadNativeSequential(ctx, client, profile, currentFormat(), file, checkpoint, observer)
			if seqErr == nil {
				return written, nil
			}
			err = seqErr
			if ctx.Err() != nil {
				return 0, ctx.Err()
			}
		} else {
			var onSlow func(context.Context)
			if engine != nil {
				onSlow = func(ctx context.Context) {
					if refreshed, refreshErr := s.refreshMatchingFormat(ctx, engine, videoID, selected, profileID); refreshErr == nil && nativeProfileID(engine) == profileID {
						setFormat(refreshed)
					}
				}
			}
			next, err = s.runNativeRangePipeline(ctx, client, profile, currentFormat, onSlow, observer, file, start, selected.ContentLength, checkpoint, retryForbidden)
			if next > start {
				// Progress was made and checkpointed; retry budget starts over.
				attempt = 0
			}
			start = next
			if err == nil {
				continue
			}
		}
		if observer.failure != nil {
			observer.failure(err)
		}
		if ctx.Err() != nil {
			return start, ctx.Err()
		}
		var stop nativeStopError
		if errors.As(err, &stop) {
			return start, stop.err
		}
		var failure *nativeRangeFailure
		errors.As(err, &failure)
		if failure != nil && failure.rangeUnsupported {
			forceSequential = true
			start = 0
			written, seqErr := s.downloadNativeSequential(ctx, client, profile, currentFormat(), file, checkpoint, observer)
			if seqErr == nil {
				return written, nil
			}
			err = seqErr
			if errors.As(err, &stop) {
				return 0, stop.err
			}
			failure = nil
			errors.As(err, &failure)
			if ctx.Err() != nil {
				return 0, ctx.Err()
			}
		}
		if attempt+1 >= adaptiveRangeAttempts {
			return start, err
		}
		if failure != nil && (failure.status == 401 || failure.status == 403) {
			if attempt > 0 || engine == nil {
				return start, err
			}
			// Keep smaller ranges even if a later URL expires after progress.
			if failure.status == http.StatusForbidden {
				retryForbidden = true
			}
		}
		delay := adaptiveRangeRetryDelay(attempt + 1)
		if failure != nil && failure.delay > delay {
			delay = failure.delay
		}
		// Long Retry-After values are surfaced instead of being shortened.
		if delay > 2*time.Minute {
			return start, err
		}
		attempt++
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return start, ctx.Err()
		case <-timer.C:
		}
		refresh := failure == nil || failure.status == 0 || failure.expired || failure.status == 401 || failure.status == 403 || failure.status == 404 || failure.status == 410
		if refresh && engine != nil {
			refreshed, refreshErr := s.refreshMatchingFormat(ctx, engine, videoID, selected, profileID)
			if refreshErr != nil {
				return start, refreshErr
			}
			setFormat(refreshed)
			if nativeProfileID(engine) != profileID {
				return start, errRead
			}
		}
	}
	return start, nil
}

// Byte arrival proves transport liveness before a complete range can be verified.
// It must never be treated as a durable checkpoint or published media progress.
type nativeByteReader struct {
	reader   io.Reader
	progress func(int64)
}

func (r nativeByteReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	if n > 0 && r.progress != nil {
		r.progress(int64(n))
	}
	return n, err
}
