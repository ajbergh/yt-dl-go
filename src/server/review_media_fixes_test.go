package main

import (
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kkdai/youtube/v2"
)

func TestManifestRemainingRangesRejectsCancelledAndHugeTotals(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "partial")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	s := &server{}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.downloadManifestRemainingRanges(canceled, http.DefaultClient, "http://127.0.0.1:1/segment", "127.0.0.1:1", file, 0, 1<<20, nil); err == nil {
		t.Fatal("cancelled remaining-range download reported success")
	}
	if err := s.downloadManifestRemainingRanges(context.Background(), http.DefaultClient, "http://127.0.0.1:1/segment", "127.0.0.1:1", file, 0, math.MaxInt64, nil); !errors.Is(err, errLimit) {
		t.Fatalf("huge total error = %v, want errLimit", err)
	}
}

func TestManifestPendingGateBoundsAndUnblocks(t *testing.T) {
	gate := newManifestPendingGate()
	if err := gate.reserve(context.Background(), maxManifestPendingBytes, nil); err != nil {
		t.Fatal(err)
	}
	waiter := make(chan error, 1)
	go func() { waiter <- gate.reserve(context.Background(), 1, nil) }()
	select {
	case err := <-waiter:
		t.Fatalf("reserve beyond cap returned %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	if err := gate.reserve(context.Background(), 1<<20, func() bool { return true }); err != nil {
		t.Fatalf("exempt reserve: %v", err)
	}
	gate.release(1 << 20)
	gate.release(maxManifestPendingBytes)
	select {
	case err := <-waiter:
		if err != nil {
			t.Fatalf("reserve after release: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("reserve did not unblock after release")
	}
}

type zeroManifestReader struct{}

func (zeroManifestReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func TestFetchManifestSegmentEnforcesSegmentByteLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.CopyN(w, zeroManifestReader{}, maxManifestSegmentBytes+1)
	}))
	defer srv.Close()
	s := &server{}
	if _, err := s.fetchManifestSegment(context.Background(), srv.Client(), manifestSegment{url: srv.URL}); !errors.Is(err, errRead) {
		t.Fatalf("oversized manifest segment error = %v, want errRead", err)
	}
}

func TestParseHLSByteRangeRejectsOverflow(t *testing.T) {
	for _, spec := range []string{"2@9223372036854775807", "10@9223372036854775805"} {
		if _, _, _, ok := parseHLSByteRange(spec, -1); ok {
			t.Fatalf("overflowing byte range %q accepted", spec)
		}
	}
}

func TestResolveDASHSegmentListAllowsMaxMediaWithInitialization(t *testing.T) {
	urls := make([]dashSegmentURL, maxManifestSegments)
	for index := range urls {
		urls[index] = dashSegmentURL{Media: "seg.m4s"}
	}
	rep := dashRepresentation{SegmentList: &dashSegmentList{
		Initialization: &dashInitialization{SourceURL: "init.m4s"},
		SegmentURLs:    urls,
	}}
	segments, err := resolveDASHTrackSegments("https://cdn.example/manifest.mpd", dashAdaptationSet{}, rep, 10)
	if err != nil {
		t.Fatalf("max media with init rejected: %v", err)
	}
	if len(segments) != maxManifestSegments+1 || !segments[0].init {
		t.Fatalf("segments=%d init=%v, want %d with init", len(segments), segments[0].init, maxManifestSegments+1)
	}
}

func TestSABRCaptureBoundsActiveSegmentBytesAndHeaders(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "sabr-active-limit-*.webm")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	capture := newSABRCapture(file, 137, 10000, int64(maxSABRReadyBytes)*2, nil)
	format := testProtoVarintField(nil, 1, 137)
	initBody := testUMPPart(nil, umpPartFormatInitializationMetadata, testProtoBytesField(nil, 2, format))
	if err := capture.consume(initBody); err != nil {
		t.Fatal(err)
	}
	capture.activeBytes = int64(maxSABRReadyBytes) - 1
	body := testUMPPart(nil, umpPartMediaHeader, testMediaHeader(1, 137, false, 2, 1000, 2, format))
	body = testUMPPart(body, umpPartMedia, append(testUMPVarint(1), []byte("ab")...))
	if err := capture.consume(body); !errors.Is(err, errSABRReadyLimit) {
		t.Fatalf("active byte limit error = %v, want errSABRReadyLimit", err)
	}
	if capture.activeBytes != 0 {
		t.Fatalf("discarded response retained active bytes: %d", capture.activeBytes)
	}

	headerOnly := testUMPPart(nil, umpPartMediaHeader, testMediaHeader(1, 137, false, 2, 1000, 0, format))
	headerOnly = testUMPPart(headerOnly, umpPartMediaHeader, testMediaHeader(2, 137, false, 2, 1000, 0, format))
	headerOnly = testUMPPart(headerOnly, umpPartMediaHeader, testMediaHeader(3, 137, false, 2, 1000, 0, format))
	if err := capture.consume(headerOnly); !errors.Is(err, errSABRReadyLimit) {
		t.Fatalf("selected header limit error = %v, want errSABRReadyLimit", err)
	}
}

func TestSABRDurationMultiplicationOverflowRejected(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "sabr-overflow-*.webm")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	capture := newSABRCapture(file, 137, 1000, 1024, nil)
	capture.formatVerified = true
	capture.sequenceSet = true
	capture.nextSequence = 1
	segment := &sabrSegment{
		header:   sabrMediaHeader{sequence: 2, timeDuration: math.MaxInt64, timeScale: 1000},
		selected: true,
		data:     []byte("x"),
	}
	if err := capture.commitSegment(segment); !errors.Is(err, errSABR) {
		t.Fatalf("overflowing duration error = %v, want errSABR", err)
	}
}

func TestEncodeEBMLSizeWidthBoundaries(t *testing.T) {
	maximum := (uint64(1) << 56) - 2
	encoded, err := encodeEBMLSizeWidth(maximum, 8)
	if err != nil || len(encoded) != 8 {
		t.Fatalf("width 8 maximum: len=%d err=%v", len(encoded), err)
	}
	if _, err := encodeEBMLSizeWidth(maximum+1, 8); !errors.Is(err, errMux) {
		t.Fatalf("oversized width 8 error = %v, want errMux", err)
	}
}

type blockingMuxWriter struct {
	block   chan struct{}
	started chan struct{}
	once    sync.Once
}

func (w *blockingMuxWriter) Write(keyframe bool, timestamp int64, data []byte) (int, error) {
	w.once.Do(func() { close(w.started) })
	<-w.block
	return len(data), nil
}

func (w *blockingMuxWriter) Close() error { return nil }

func TestMuxWritePumpReturnsOnFatalWriteError(t *testing.T) {
	writer := &blockingMuxWriter{block: make(chan struct{}), started: make(chan struct{})}
	fatal := &muxAsyncError{}
	pump := newMuxWritePump(fatal, []muxBlockWriteCloser{writer})
	writeDone := make(chan error, 1)
	go func() {
		writeDone <- pump.write(context.Background(), 0, true, 0, []byte("frame"))
	}()
	select {
	case <-writer.started:
	case <-time.After(time.Second):
		t.Fatal("pump never started upstream write")
	}
	fatal.set(errors.New("disk full"))
	select {
	case err := <-writeDone:
		if err == nil {
			t.Fatal("pump write succeeded after fatal error")
		}
	case <-time.After(time.Second):
		t.Fatal("pump write deadlocked after fatal error")
	}
	close(writer.block)
	closed := make(chan error, 1)
	go func() { closed <- pump.close() }()
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("pump close deadlocked after fatal error")
	}
}

func TestVideoMetadataInvalidationDoesNotAdmitStaleFlight(t *testing.T) {
	cache := &videoMetadataCache{}
	const id = "dQw4w9WgXcQ"
	key := "test:" + id
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	fetch := func() (*youtube.Video, int, error) {
		call := calls.Add(1)
		if call == 1 {
			close(started)
			<-release
			return &youtube.Video{ID: "stale"}, 1, nil
		}
		return &youtube.Video{ID: "fresh"}, 2, nil
	}
	staleDone := make(chan struct{})
	go func() {
		_, _, _ = cache.load(context.Background(), key, fetch)
		close(staleDone)
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("stale fetch never started")
	}
	cache.invalidateVideoID(id)
	fresh, profile, err := cache.load(context.Background(), key, fetch)
	if err != nil || fresh.ID != "fresh" || profile != 2 {
		t.Fatalf("fresh load = %+v profile=%d err=%v", fresh, profile, err)
	}
	close(release)
	select {
	case <-staleDone:
	case <-time.After(time.Second):
		t.Fatal("stale fetch did not finish")
	}
	cached, _, err := cache.load(context.Background(), key, fetch)
	if err != nil || cached.ID != "fresh" || calls.Load() != 2 {
		t.Fatalf("cache repopulated with stale value: %+v calls=%d err=%v", cached, calls.Load(), err)
	}
}

func TestReleaseMP3PreviewUsesOwningCache(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, ".audio-preview-owner.wav")
	if err := os.WriteFile(path, []byte("wav"), 0600); err != nil {
		t.Fatal(err)
	}
	local := &mp3PreviewCacheState{
		entries: make(map[string]*mp3PreviewEntry),
		flights: make(map[string]*mp3PreviewFlight),
	}
	entry := &mp3PreviewEntry{root: root, key: "owner-key", path: path, size: 3, refs: 1, cacheable: false}
	local.entries[entry.key] = entry
	release := releaseMP3Preview(local, entry)
	release()
	if local.entries[entry.key] != nil {
		t.Fatal("entry remained in owning cache")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("uncacheable preview retained: %v", err)
	}
	mp3PreviewCache.mu.Lock()
	_, leaked := mp3PreviewCache.entries[entry.key]
	mp3PreviewCache.mu.Unlock()
	if leaked {
		t.Fatal("release mutated global cache instead of owning cache")
	}
}

func TestMP3PreviewDecodeSlotRespectsCancellation(t *testing.T) {
	ctx := context.Background()
	for i := 0; i < mp3PreviewMaxConcurrentDecodes; i++ {
		if err := acquireMP3PreviewDecodeSlot(ctx); err != nil {
			t.Fatalf("slot %d: %v", i, err)
		}
	}
	defer func() {
		for i := 0; i < mp3PreviewMaxConcurrentDecodes; i++ {
			releaseMP3PreviewDecodeSlot()
		}
	}()
	cancelCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- acquireMP3PreviewDecodeSlot(cancelCtx) }()
	select {
	case err := <-done:
		t.Fatalf("slot acquisition beyond cap returned %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled slot acquisition error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("slot acquisition did not unblock on cancellation")
	}
}
