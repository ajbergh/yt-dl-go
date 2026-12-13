package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/at-wat/ebml-go/webm"
	"github.com/chromedp/cdproto/network"
	"github.com/kkdai/youtube/v2"
)

func TestCanonicalURLSupportsEmbedVAndFragments(t *testing.T) {
	for _, raw := range []string{
		"https://www.youtube.com/embed/dQw4w9WgXcQ?autoplay=1",
		"https://www.youtube.com/v/dQw4w9WgXcQ",
		"https://www.youtube.com/watch?v=dQw4w9WgXcQ#t=42s",
		"https://youtu.be/dQw4w9WgXcQ#t=10",
	} {
		got, kind, err := canonicalURL(raw)
		if err != nil || got != testVideo || kind != "video" {
			t.Errorf("canonicalURL(%q) = (%q, %q, %v), want (%q, video, nil)", raw, got, kind, err, testVideo)
		}
	}
}

func TestNewServerInitializesRangeHTTPClient(t *testing.T) {
	s := testServer(t, &fakeClient{}, nil)
	if s.rangeHTTPClient == nil {
		t.Fatal("expected newServer to initialize shared rangeHTTPClient")
	}
}

func TestDownloadNativeRangeWindowsFallsBackOn200OKMultiChunk(t *testing.T) {
	payload := bytes.Repeat([]byte("0123456789abcdef"), 64*1024) // 1 MiB (> audio chunk size of 256 KiB)
	var requests int
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		// Intentionally ignore Range header and return full 200 OK body.
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	defer fixture.Close()

	s := &server{rangeHTTPClient: fixture.Client()}
	format := &youtube.Format{
		ItagNo:        140,
		URL:           fixture.URL + "/audio",
		MimeType:      `audio/mp4; codecs="mp4a.40.2"`,
		ContentLength: int64(len(payload)),
	}
	target := filepath.Join(t.TempDir(), "audio.part")
	file, err := os.OpenFile(target, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()

	var checkpointed int64
	written, err := s.downloadNativeRangeWindows(context.Background(), nil, "dQw4w9WgXcQ", format, file, 0, "android", func(offset int64) error {
		checkpointed = offset
		return nil
	})
	if err != nil {
		t.Fatalf("downloadNativeRangeWindows failed on 200 OK server: %v", err)
	}
	if written != int64(len(payload)) || checkpointed != int64(len(payload)) {
		t.Fatalf("written=%d checkpointed=%d, want %d", written, checkpointed, len(payload))
	}
	saved, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(saved, payload) {
		t.Fatal("saved payload does not match server response")
	}
}

func TestAdaptiveWebMUsesNativeFirstInParallelWithoutLaunchingBrowser(t *testing.T) {
	sources := t.TempDir()
	videoPath, audioPath := filepath.Join(sources, "video.webm"), filepath.Join(sources, "audio.webm")
	writeWebMFixture(t, videoPath, webm.TrackEntry{TrackNumber: 1, TrackUID: 1, TrackType: 1, CodecID: "V_VP9", Video: &webm.Video{PixelWidth: 1920, PixelHeight: 1080}}, []webMFrame{{data: []byte{1}, keyframe: true}})
	writeWebMFixture(t, audioPath, webm.TrackEntry{TrackNumber: 1, TrackUID: 2, TrackType: 2, CodecID: "A_OPUS", CodecPrivate: []byte("OpusHead\x01\x02"), Audio: &webm.Audio{SamplingFrequency: 48000, Channels: 2}}, []webMFrame{{data: []byte{2}, keyframe: true}})
	v, _ := os.ReadFile(videoPath)
	a, _ := os.ReadFile(audioPath)

	// Synchronize video & audio requests to prove both start concurrently.
	bothArrived := make(chan struct{})
	var arrived atomic.Int32
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload := v
		if r.URL.Path == "/audio" {
			payload = a
		}
		if arrived.Add(1) == 2 {
			close(bothArrived)
		}
		select {
		case <-bothArrived:
		case <-r.Context().Done():
			return
		}
		var start, end int64
		if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(payload)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(payload[start : end+1])
	}))
	defer fixture.Close()

	var browserCalls atomic.Int32
	s := &server{
		ctx:             context.Background(),
		rangeHTTPClient: fixture.Client(),
		browserFactory: func(context.Context) (browserMediaProvider, error) {
			browserCalls.Add(1)
			return nil, errBrowserUnavailable
		},
	}
	j := &jobState{Job: Job{ID: "native-parallel-webm", Status: "downloading"}, dir: t.TempDir(), itemProgress: map[int]*itemProgress{}}
	selection := streamSelection{
		kind:  "video/webm",
		video: &youtube.Format{ItagNo: 248, URL: fixture.URL + "/video", Width: 1920, Height: 1080, MimeType: `video/webm; codecs="vp9"`, ContentLength: int64(len(v))},
		audio: &youtube.Format{ItagNo: 251, URL: fixture.URL + "/audio", MimeType: `audio/webm; codecs="opus"`, ContentLength: int64(len(a))},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	file, err := s.transferAdaptiveWebM(ctx, j, nil, &youtube.Video{ID: "abcdefghijk"}, selection, 1, 1, 1024*1024)
	if err != nil {
		t.Fatalf("native-first parallel adaptive WebM failed: %v", err)
	}
	if browserCalls.Load() != 0 {
		t.Fatalf("browserFactory called %d times, want 0 when native succeeds", browserCalls.Load())
	}
	if file.Height != 1080 || file.Size <= 0 {
		t.Fatalf("unexpected output file: %+v", file)
	}
}

func TestNativeHostConcurrencyExceedsFourAndMaxConcurrentDownloadsAllows16(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	releases := make([]func(), 0, 8)
	for range 8 {
		rel, err := acquireNativeHost(ctx, "rr1---sn-test.googlevideo.com")
		if err != nil {
			t.Fatalf("acquireNativeHost blocked below cap: %v", err)
		}
		releases = append(releases, rel)
	}
	for _, rel := range releases {
		rel()
	}

	s := testServer(t, &fakeClient{}, nil)
	if resp := request(s, "PUT", "/api/settings", `{"defaultQuality":"best","maxConcurrentDownloads":12}`, nil); resp.Code != 200 {
		t.Fatalf("expected maxConcurrentDownloads=12 to succeed, got %d: %s", resp.Code, resp.Body.String())
	}
	if resp := request(s, "PUT", "/api/settings", `{"defaultQuality":"best","maxConcurrentDownloads":17}`, nil); resp.Code != 400 {
		t.Fatalf("expected maxConcurrentDownloads=17 to be rejected, got %d", resp.Code)
	}
}

func TestCompletedNetworkBodySkipsSecondCDPReadWhenStreamComplete(t *testing.T) {
	provider := &chromeBrowserProvider{}
	response := provider.registerNetworkResponse("media", 6)
	response.setBuffered([]byte("abcdef"))
	response.finish(nil)
	readCalled := false
	body, err := completedNetworkBody(context.Background(), response, func() (network.GetResponseBodyResult, error) {
		readCalled = true
		return network.GetResponseBodyResult{Body: []byte("abcdef")}, nil
	})
	if err != nil || !bytes.Equal(body, []byte("abcdef")) {
		t.Fatalf("completedNetworkBody = %q, %v", body, err)
	}
	if readCalled {
		t.Fatal("expected completedNetworkBody to reuse already-verified streamed body without second GetResponseBody call")
	}
}

func TestBandwidthLimiterScalesBurstForHighRates(t *testing.T) {
	limiter := newBandwidthLimiter(100 * 1024 * 1024) // 100 MiB/s
	grant, err := limiter.acquire(context.Background(), 512*1024)
	if err != nil {
		t.Fatal(err)
	}
	if grant != 512*1024 {
		t.Fatalf("high-rate grant = %d, want 524288 (should not be capped at 64 KiB)", grant)
	}
}

func TestBrowserPoolLaunchRespectsWaiterCancellationWithoutHoldingLock(t *testing.T) {
	started := make(chan struct{})
	releaseLaunch := make(chan struct{})
	pool := &browserPool{
		ctx:         context.Background(),
		idleTimeout: time.Minute,
		launch: func(parent context.Context) (context.Context, context.CancelFunc, context.CancelFunc, error) {
			close(started)
			<-releaseLaunch
			c, cancel := context.WithCancel(parent)
			return c, cancel, func() {}, nil
		},
		newTab: func(parent context.Context) (context.Context, context.CancelFunc) {
			return context.WithCancel(parent)
		},
	}
	doneFirst := make(chan error, 1)
	go func() {
		p, err := pool.Acquire(context.Background())
		if p != nil {
			_ = p.Close()
		}
		doneFirst <- err
	}()
	<-started
	waitCtx, cancelWait := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancelWait()
	if _, err := pool.Acquire(waitCtx); err == nil {
		t.Fatal("expected second waiter with short timeout to cancel while first launch is running")
	}
	close(releaseLaunch)
	if err := <-doneFirst; err != nil {
		t.Fatalf("first Acquire failed: %v", err)
	}
	_ = pool.Close()
}
