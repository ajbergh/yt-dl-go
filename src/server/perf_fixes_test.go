package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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

func TestVerticalShortsMatchesShortEdgeQualityCeiling(t *testing.T) {
	video := fixtureVideo("dQw4w9WgXcQ")
	video.Formats = youtube.FormatList{
		{ItagNo: 18, MimeType: `video/mp4; codecs="avc1.42001E, mp4a.40.2"`, Width: 360, Height: 640, FPS: 30, AudioChannels: 2, ContentLength: 500},
		{ItagNo: 137, MimeType: `video/mp4; codecs="avc1.640028"`, Width: 1080, Height: 1920, FPS: 30, Bitrate: 4_000_000, ContentLength: 5000, URL: "https://example.invalid/v1080"},
		{ItagNo: 140, MimeType: `audio/mp4; codecs="mp4a.40.2"`, AudioChannels: 2, AudioSampleRate: "44100", Bitrate: 128_000, ContentLength: 1000, URL: "https://example.invalid/a140"},
	}
	sel, err := selectFormatForStrategy(video, "1080", "best")
	if err != nil || sel.video == nil || sel.video.ItagNo != 137 || sel.video.Width != 1080 || sel.video.Height != 1920 {
		t.Fatalf("expected 1080x1920 Short under 1080p ceiling, got sel=%+v err=%v", sel, err)
	}
	sel720, err := selectFormatForStrategy(video, "720", "best")
	if err != nil || sel720.video == nil || sel720.video.ItagNo != 18 {
		t.Fatalf("expected 360x640 Short under 720p ceiling, got sel=%+v err=%v", sel720, err)
	}
}

func TestAV1InMP4AndCrossContainerMKVSelection(t *testing.T) {
	video := fixtureVideo("dQw4w9WgXcQ")
	video.Formats = youtube.FormatList{
		{ItagNo: 401, MimeType: `video/mp4; codecs="av01.0.12M.08"`, Width: 3840, Height: 2160, FPS: 60, Bitrate: 12_000_000, ContentLength: 12000, URL: "https://example.invalid/av1"},
		{ItagNo: 251, MimeType: `audio/webm; codecs="opus"`, AudioChannels: 2, Bitrate: 160_000, ContentLength: 1200, URL: "https://example.invalid/opus"},
	}
	sel, err := selectFormatForStrategy(video, "2160", "av1")
	if err != nil || sel.video == nil || sel.video.ItagNo != 401 || sel.audio == nil || sel.audio.ItagNo != 251 || sel.kind != "video/x-matroska" {
		t.Fatalf("AV1-in-MP4 selection failed: sel=%+v err=%v", sel, err)
	}
	if _, ok := playbackPolicy(sel.video); !ok {
		t.Fatal("playbackPolicy rejected video/mp4 av01")
	}

	// Cross-container WebM VP9 + MP4 AAC (without InitRange/IndexRange, URL present).
	cross := fixtureVideo("dQw4w9WgXcQ")
	cross.Formats = youtube.FormatList{
		{ItagNo: 248, MimeType: `video/webm; codecs="vp09.00.40.08"`, Width: 1920, Height: 1080, FPS: 30, Bitrate: 2_500_000, ContentLength: 4000, URL: "https://example.invalid/vp9"},
		{ItagNo: 140, MimeType: `audio/mp4; codecs="mp4a.40.2"`, AudioChannels: 2, AudioSampleRate: "44100", Bitrate: 128_000, ContentLength: 1000, URL: "https://example.invalid/aac"},
	}
	crossSel, err := selectFormatForStrategy(cross, "best", "best")
	if err != nil || crossSel.video == nil || crossSel.audio == nil || crossSel.kind != "video/x-matroska" {
		t.Fatalf("cross-container MKV selection failed: sel=%+v err=%v", crossSel, err)
	}
}

func TestSelectAudioFormatFallbackChain(t *testing.T) {
	heAACOnly := fixtureVideo("dQw4w9WgXcQ")
	heAACOnly.Formats = youtube.FormatList{
		{ItagNo: 139, MimeType: `audio/mp4; codecs="mp4a.40.5"`, AudioChannels: 2, AudioSampleRate: "22050", Bitrate: 48_000, ContentLength: 500},
	}
	f, ext, err := selectAudioFormat(heAACOnly)
	if err != nil || f.ItagNo != 139 || ext != "m4a" {
		t.Fatalf("HE-AAC fallback failed: format=%+v ext=%q err=%v", f, ext, err)
	}

	opusOnly := fixtureVideo("dQw4w9WgXcQ")
	opusOnly.Formats = youtube.FormatList{
		{ItagNo: 251, MimeType: `audio/webm; codecs="opus"`, AudioChannels: 2, Bitrate: 160_000, ContentLength: 800},
	}
	f, ext, err = selectAudioFormat(opusOnly)
	if err != nil || f.ItagNo != 251 || ext != "webm" {
		t.Fatalf("Opus-only fallback failed: format=%+v ext=%q err=%v", f, ext, err)
	}
}

func buildSyntheticAV1FragmentedMP4(t *testing.T, width, height uint16, framePayload []byte) []byte {
	t.Helper()
	ftyp := mustISOBox(t, "ftyp", append([]byte("iso5"), 0, 0, 0, 0, 'i', 's', 'o', '5'))
	mdhdPayload := make([]byte, 24)
	binary.BigEndian.PutUint32(mdhdPayload[12:16], 1000) // timescale=1000
	mdhd := mustISOBox(t, "mdhd", mdhdPayload)

	av1c := mustISOBox(t, "av1C", []byte{0x81, 0x04, 0x0c, 0x00})
	av01Body := make([]byte, 78)
	binary.BigEndian.PutUint16(av01Body[24:26], width)
	binary.BigEndian.PutUint16(av01Body[26:28], height)
	av01Body = append(av01Body, av1c...)
	av01 := mustISOBox(t, "av01", av01Body)
	stsdPayload := make([]byte, 8)
	binary.BigEndian.PutUint32(stsdPayload[4:8], 1)
	stsdPayload = append(stsdPayload, av01...)
	stsd := mustISOBox(t, "stsd", stsdPayload)
	stbl := mustISOBox(t, "stbl", stsd)
	minf := mustISOBox(t, "minf", stbl)
	mdia := mustISOBox(t, "mdia", append(mdhd, minf...))
	trak := mustISOBox(t, "trak", mdia)
	trexPayload := make([]byte, 24)
	binary.BigEndian.PutUint32(trexPayload[4:8], 1)
	binary.BigEndian.PutUint32(trexPayload[12:16], 33)
	mvex := mustISOBox(t, "mvex", mustISOBox(t, "trex", trexPayload))
	moov := mustISOBox(t, "moov", append(trak, mvex...))

	tfhdPayload := make([]byte, 8)
	binary.BigEndian.PutUint32(tfhdPayload[0:4], 0x020000) // default-base-is-moof
	binary.BigEndian.PutUint32(tfhdPayload[4:8], 1)
	tfhd := mustISOBox(t, "tfhd", tfhdPayload)
	tfdtPayload := make([]byte, 8)
	tfdt := mustISOBox(t, "tfdt", tfdtPayload)

	// Build trun twice so data_offset points accurately to mdat payload.
	buildMoof := func(dataOffset uint32) []byte {
		trunPayload := make([]byte, 16)
		binary.BigEndian.PutUint32(trunPayload[0:4], 0x000201) // data-offset + sample-size
		binary.BigEndian.PutUint32(trunPayload[4:8], 1)        // 1 sample
		binary.BigEndian.PutUint32(trunPayload[8:12], dataOffset)
		binary.BigEndian.PutUint32(trunPayload[12:16], uint32(len(framePayload)))
		trun := mustISOBox(t, "trun", trunPayload)
		traf := mustISOBox(t, "traf", append(append(append([]byte(nil), tfhd...), tfdt...), trun...))
		return mustISOBox(t, "moof", traf)
	}
	moof := buildMoof(0)
	moof = buildMoof(uint32(len(moof) + 8))
	mdat := mustISOBox(t, "mdat", framePayload)
	out := append(append(append([]byte(nil), ftyp...), moov...), moof...)
	return append(out, mdat...)
}

func TestMuxMKVFromAV1FragmentedMP4AndOpusWebM(t *testing.T) {
	dir := t.TempDir()
	videoPath := filepath.Join(dir, "video.mp4")
	audioPath := filepath.Join(dir, "audio.webm")
	outPath := filepath.Join(dir, "output.mkv")

	av1Data := buildSyntheticAV1FragmentedMP4(t, 3840, 2160, []byte{0x12, 0x00, 0x0a, 0x0b})
	if err := os.WriteFile(videoPath, av1Data, 0600); err != nil {
		t.Fatal(err)
	}
	writeWebMFixture(t, audioPath, webm.TrackEntry{
		TrackNumber: 1, TrackUID: 2, TrackType: 2, CodecID: "A_OPUS",
		CodecPrivate: []byte("OpusHead\x01\x02"), Audio: &webm.Audio{SamplingFrequency: 48000, Channels: 2},
	}, []webMFrame{{data: []byte{0x01, 0x02}, keyframe: true, timestamp: 0}})

	if err := muxMKVForDimensions(context.Background(), videoPath, audioPath, outPath, "video/mp4", "audio/webm", 3840, 2160); err != nil {
		t.Fatalf("muxMKVForDimensions failed: %v", err)
	}
	docType, err := readMKVDocType(outPath)
	if err != nil || docType != "matroska" {
		t.Fatalf("MKV DocType = %q, err = %v", docType, err)
	}
	vTrack, err := readWebMTrackEntry(outPath, webMVideoTrackType)
	if err != nil || vTrack.CodecID != "V_AV1" || vTrack.Video.PixelWidth != 3840 || vTrack.Video.PixelHeight != 2160 {
		t.Fatalf("unexpected MKV video track: %+v err=%v", vTrack, err)
	}
	aTrack, err := readWebMTrackEntry(outPath, webMAudioTrackType)
	if err != nil || aTrack.CodecID != "A_OPUS" {
		t.Fatalf("unexpected MKV audio track: %+v err=%v", aTrack, err)
	}
}

func TestDASHAndHLSManifestParsingAndTransfer(t *testing.T) {
	dir := t.TempDir()
	videoBytes := buildSyntheticAV1FragmentedMP4(t, 1280, 720, []byte{0x12, 0x00, 0x0a})
	audioPath := filepath.Join(dir, "audio.webm")
	writeWebMFixture(t, audioPath, webm.TrackEntry{
		TrackNumber: 1, TrackUID: 2, TrackType: 2, CodecID: "A_OPUS",
		CodecPrivate: []byte("OpusHead\x01\x02"), Audio: &webm.Audio{SamplingFrequency: 48000, Channels: 2},
	}, []webMFrame{{data: []byte{0x01, 0x02}, keyframe: true, timestamp: 0}})
	audioBytes, err := os.ReadFile(audioPath)
	if err != nil {
		t.Fatal(err)
	}

	var fixtureURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/dash.mpd", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<MPD type="static">
  <Period>
    <AdaptationSet mimeType="video/mp4">
      <Representation id="v720" codecs="av01.0.05M.08" width="1280" height="720" bandwidth="2000000">
        <SegmentList>
          <Initialization sourceURL="%s/v_init"/>
          <SegmentURL media="%s/v_seg1"/>
        </SegmentList>
      </Representation>
    </AdaptationSet>
    <AdaptationSet mimeType="audio/webm">
      <Representation id="a251" codecs="opus" bandwidth="160000">
        <BaseURL>%s/audio.webm</BaseURL>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`, fixtureURL, fixtureURL, fixtureURL)
	})
	mux.HandleFunc("/v_init", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(videoBytes[:len(videoBytes)/2]) })
	mux.HandleFunc("/v_seg1", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(videoBytes[len(videoBytes)/2:]) })
	mux.HandleFunc("/audio.webm", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(audioBytes) })
	mux.HandleFunc("/live.m3u8", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("#EXTM3U\n#EXTINF:2.0,\nseg1.ts\n"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	fixtureURL = srv.URL

	s := &server{ctx: context.Background(), rangeHTTPClient: srv.Client()}
	j := &jobState{Job: Job{ID: "dash-vod", Quality: "best", Status: "downloading"}, dir: t.TempDir(), itemProgress: map[int]*itemProgress{}}
	video := &youtube.Video{ID: "abcdefghijk", Title: "DASH VOD", DASHManifestURL: srv.URL + "/dash.mpd"}
	file, err := s.transferManifest(context.Background(), j, video, 1, 1, 10<<20)
	if err != nil {
		t.Fatalf("transferManifest DASH VOD failed: %v", err)
	}
	if file.MimeType != "video/x-matroska" || !strings.HasSuffix(file.Name, ".mkv") || file.Size <= 0 {
		t.Fatalf("unexpected DASH output: %+v", file)
	}

	// Unbounded live HLS without #EXT-X-ENDLIST must cleanly return errManifest.
	liveVideo := &youtube.Video{ID: "abcdefghijk", HLSManifestURL: srv.URL + "/live.m3u8"}
	if _, err := s.transferManifest(context.Background(), j, liveVideo, 1, 1, 10<<20); err != errManifest {
		t.Fatalf("expected errManifest for live HLS without ENDLIST, got %v", err)
	}
}

type mockURLResolverEngine struct {
	nativeClient
	calls atomic.Int32
	fail  bool
}

func (m *mockURLResolverEngine) GetStreamURLContext(_ context.Context, _ *youtube.Video, format *youtube.Format) (string, error) {
	m.calls.Add(1)
	if m.fail {
		return "", errors.New("base.js unavailable")
	}
	return strings.ReplaceAll(format.URL, "n=raw123", "n=decoded999"), nil
}

func TestResolveRangeFormatUnthrottlesNParamOnceAndFallsBack(t *testing.T) {
	s := &server{}
	eng := &mockURLResolverEngine{}
	video := &youtube.Video{ID: "abcdefghijk"}
	raw := &youtube.Format{ItagNo: 140, URL: "https://rr1.googlevideo.com/videoplayback?itag=140&n=raw123"}

	first := s.resolveRangeFormat(context.Background(), eng, video, raw)
	if !strings.Contains(first.URL, "n=decoded999") {
		t.Fatalf("expected unthrottled n param, got %q", first.URL)
	}
	// Calling resolveRangeFormat again on the already-unthrottled format must not double-decode.
	second := s.resolveRangeFormat(context.Background(), eng, video, first)
	if second.URL != first.URL || eng.calls.Load() != 1 {
		t.Fatalf("expected cached/single unthrottle, url=%q calls=%d", second.URL, eng.calls.Load())
	}

	// Best-effort fallback: failing GetStreamURLContext keeps the original URL.
	failing := &mockURLResolverEngine{fail: true}
	other := &youtube.Format{ItagNo: 140, URL: "https://rr1.googlevideo.com/videoplayback?itag=140&n=other456"}
	fallback := s.resolveRangeFormat(context.Background(), failing, video, other)
	if fallback.URL != other.URL {
		t.Fatalf("expected original URL on unthrottle error, got %q", fallback.URL)
	}
}

func TestSelectFormatNoProgressiveMP4AndScopedAudioTarget(t *testing.T) {
	// Without any progressive format, 1080p adaptive MP4 must beat 720p WebM.
	video := &youtube.Video{
		ID: "abcdefghijk",
		Formats: youtube.FormatList{
			{ItagNo: 137, MimeType: `video/mp4; codecs="avc1.640028"`, Width: 1920, Height: 1080, FPS: 30, Bitrate: 4_000_000, URL: "https://example.invalid/v1080"},
			{ItagNo: 247, MimeType: `video/webm; codecs="vp09.00.31.08"`, Width: 1280, Height: 720, FPS: 30, Bitrate: 2_000_000, URL: "https://example.invalid/v720"},
			{ItagNo: 140, MimeType: `audio/mp4; codecs="mp4a.40.2"`, AudioChannels: 2, Bitrate: 128_000, URL: "https://example.invalid/a140"},
			{ItagNo: 251, MimeType: `audio/webm; codecs="opus"`, AudioChannels: 2, Bitrate: 160_000, URL: "https://example.invalid/a251"},
		},
	}
	sel, err := selectFormat(video, "best")
	if err != nil || sel.video == nil || sel.video.ItagNo != 137 || sel.kind != "video/mp4" {
		t.Fatalf("expected 1080p adaptive MP4 without progressive fallback, got %+v err=%v", sel, err)
	}

	// Opus-only / multichannel-only audio must be rejected for MP3 target but accepted for original audio.
	opusAndSurround := &youtube.Video{
		ID: "abcdefghijk",
		Formats: youtube.FormatList{
			{ItagNo: 258, MimeType: `audio/mp4; codecs="mp4a.40.2"`, AudioChannels: 6, Bitrate: 384_000},
			{ItagNo: 251, MimeType: `audio/webm; codecs="opus"`, AudioChannels: 2, Bitrate: 160_000},
		},
	}
	if _, _, err := selectAudioFormatForTarget(opusAndSurround, "mp3"); !errors.Is(err, errNoAudio) {
		t.Fatalf("expected errNoAudio for MP3 with only 5.1 AAC + Opus, got %v", err)
	}
	if f, ext, err := selectAudioFormatForTarget(opusAndSurround, "m4a"); err != nil || f.ItagNo != 258 || ext != "m4a" {
		t.Fatalf("expected 5.1 AAC for original audio, got format=%+v ext=%q err=%v", f, ext, err)
	}
}

func TestMKVVP9CodecPrivateAndOversizedSTSZRejection(t *testing.T) {
	// vpcC FullBox: version=1, flags=0, profile=2, level=51, bitDepth=10 (0xA0) | chroma=1 (0x02) | fullRange=0.
	vpcc := []byte{1, 0, 0, 0, 2, 51, (10 << 4) | (1 << 1), 0, 0, 0, 0, 0}
	got := buildVP9CodecPrivateFromVPCC(vpcc)
	want := []byte{1, 1, 2, 2, 1, 51, 3, 1, 10, 4, 1, 1}
	if !bytes.Equal(got, want) {
		t.Fatalf("VP9 Matroska CodecPrivate = %v, want %v", got, want)
	}

	// Crafted stsz with default sample size != 0 and count > maxMP4Samples must fail without OOM.
	ftyp := mustISOBox(t, "ftyp", []byte("isom\x00\x00\x02\x00isom"))
	mdhdPayload := make([]byte, 24)
	binary.BigEndian.PutUint32(mdhdPayload[12:16], 1000)
	mdhd := mustISOBox(t, "mdhd", mdhdPayload)
	av1EntryBody := make([]byte, 78)
	binary.BigEndian.PutUint16(av1EntryBody[24:26], 640)
	binary.BigEndian.PutUint16(av1EntryBody[26:28], 360)
	stsdPayload := make([]byte, 8)
	binary.BigEndian.PutUint32(stsdPayload[4:8], 1)
	stsdPayload = append(stsdPayload, mustISOBox(t, "av01", av1EntryBody)...)
	stsd := mustISOBox(t, "stsd", stsdPayload)
	stszPayload := make([]byte, 12)
	binary.BigEndian.PutUint32(stszPayload[4:8], 4)           // non-zero uniform size
	binary.BigEndian.PutUint32(stszPayload[8:12], 0xFFFFFFFF) // malicious 4B count
	stsz := mustISOBox(t, "stsz", stszPayload)
	stbl := mustISOBox(t, "stbl", append(stsd, stsz...))
	minf := mustISOBox(t, "minf", stbl)
	mdia := mustISOBox(t, "mdia", append(mdhd, minf...))
	trak := mustISOBox(t, "trak", mdia)
	moov := mustISOBox(t, "moov", trak)
	badPath := filepath.Join(t.TempDir(), "bad_stsz.mp4")
	if err := os.WriteFile(badPath, append(ftyp, moov...), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := openMP4MKVTrackSource(badPath, webMVideoTrackType); !errors.Is(err, errMux) {
		t.Fatalf("expected errMux for oversized uniform stsz, got %v", err)
	}
}

func TestManifestBoundedLookaheadByteRangeEncryptedAndFixedDASH(t *testing.T) {
	// 1. Encrypted HLS must be marked encrypted.
	enc := parseHLSMedia("https://cdn.example/list.m3u8", []byte("#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"k\"\n#EXTINF:2,\ns1.m4s\n#EXT-X-ENDLIST\n"))
	if !enc.encrypted {
		t.Fatal("expected AES-128 HLS playlist to be flagged encrypted")
	}

	// 2. Byte-range HLS parsing and download.
	br := parseHLSMedia("https://cdn.example/list.m3u8", []byte("#EXTM3U\n#EXT-X-MAP:URI=\"media.mp4\",BYTERANGE=\"4@0\"\n#EXT-X-BYTERANGE:4@4\nmedia.mp4\n#EXT-X-BYTERANGE:4\nmedia.mp4\n#EXT-X-ENDLIST\n"))
	if br.init == nil || !br.init.hasRange || br.init.rangeStart != 0 || br.init.rangeEnd != 3 || len(br.segments) != 2 || br.segments[0].rangeStart != 4 || br.segments[1].rangeStart != 8 || br.segments[1].rangeEnd != 11 {
		t.Fatalf("unexpected byte-range parse: init=%+v segs=%+v", br.init, br.segments)
	}

	// 3. Fixed-duration DASH SegmentTemplate + AudioChannelConfiguration.
	mpd := []byte(`<?xml version="1.0"?>
<MPD type="static" mediaPresentationDuration="PT10S">
  <Period>
    <AdaptationSet mimeType="video/mp4">
      <SegmentTemplate timescale="1000" duration="5000" startNumber="1" initialization="init-$RepresentationID$.m4s" media="seg-$RepresentationID$-$Number$.m4s"/>
      <Representation id="v1" codecs="avc1.640028" width="1920" height="1080" bandwidth="4000000"/>
    </AdaptationSet>
    <AdaptationSet mimeType="audio/mp4">
      <AudioChannelConfiguration value="6"/>
      <SegmentTemplate timescale="1000" duration="5000" startNumber="1" initialization="init-$RepresentationID$.m4s" media="seg-$RepresentationID$-$Number$.m4s"/>
      <Representation id="a1" codecs="mp4a.40.2" bandwidth="384000" audioSamplingRate="48000"/>
    </AdaptationSet>
  </Period>
</MPD>`)
	vTrack, aTrack, err := parseDASHManifest("https://cdn.example/manifest.mpd", mpd, 0)
	if err != nil {
		t.Fatalf("parseDASHManifest fixed-duration failed: %v", err)
	}
	if len(vTrack.segments) != 3 || aTrack.audioChannels != 6 || len(aTrack.segments) != 3 {
		t.Fatalf("unexpected fixed-duration DASH parse: vSegs=%d aSegs=%d ch=%d", len(vTrack.segments), len(aTrack.segments), aTrack.audioChannels)
	}

	// 4. Bounded lookahead window: stalling segment 0 must cap how many later segments are fetched.
	releaseSeg0 := make(chan struct{})
	var fetched atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetched.Add(1)
		if r.URL.Path == "/seg-0" {
			<-releaseSeg0
		}
		_, _ = w.Write([]byte("0123"))
	}))
	defer srv.Close()
	segs := make([]manifestSegment, 20)
	for i := range segs {
		segs[i] = manifestSegment{url: fmt.Sprintf("%s/seg-%d", srv.URL, i)}
	}
	s := &server{ctx: context.Background(), rangeHTTPClient: srv.Client()}
	out := filepath.Join(t.TempDir(), "out.bin")
	done := make(chan error, 1)
	go func() {
		_, dlErr := s.downloadManifestSegments(context.Background(), segs, out, 1<<20, nil)
		done <- dlErr
	}()
	time.Sleep(150 * time.Millisecond)
	if got := fetched.Load(); got > int32(2*nativeRangeConcurrency) {
		close(releaseSeg0)
		<-done
		t.Fatalf("lookahead exceeded bounded window: fetched=%d, max=%d", got, 2*nativeRangeConcurrency)
	}
	close(releaseSeg0)
	if err := <-done; err != nil {
		t.Fatalf("downloadManifestSegments failed: %v", err)
	}
}

func TestSingleVideoJobReleasesJobSlotDuringConversion(t *testing.T) {
	s := &server{
		settings:        AppSettings{MaxConcurrentDownloads: 1},
		scheduleChanged: make(chan struct{}),
		convertSlots:    1,
		activeDownloads: 1,
		activeDownloadJobs: 1,
		activeItems:     1,
	}
	j := &jobState{
		Job:          Job{ID: "vid-1", Kind: "video", Status: "downloading"},
		holdsJobSlot: true,
		itemProgress: map[int]*itemProgress{1: {}},
	}
	if !s.beginConversion(context.Background(), j, 1) {
		t.Fatal("beginConversion returned false")
	}
	defer s.endConversion()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.activeItems != 0 || s.activeDownloadJobs != 0 || j.holdsJobSlot {
		t.Fatalf("expected single-video job slot and item slot released during conversion: items=%d downloadJobs=%d holds=%t", s.activeItems, s.activeDownloadJobs, j.holdsJobSlot)
	}
}

func TestFastStartMP4RewritesEOFMoovBeforeMdat(t *testing.T) {
	ftyp := mustISOBox(t, "ftyp", []byte("isom\x00\x00\x02\x00isom"))
	mdatPayload := []byte("faststart-media-bytes")
	mdat := mustISOBox(t, "mdat", mdatPayload)
	// Build a classic muxer-style layout where moov sits at EOF and stco points to ftyp+8.
	stcoPayload := make([]byte, 12)
	binary.BigEndian.PutUint32(stcoPayload[4:8], 1)
	binary.BigEndian.PutUint32(stcoPayload[8:12], uint32(len(ftyp)+8))
	moov := mustISOBox(t, "moov", mustISOBox(t, "trak", mustISOBox(t, "mdia", mustISOBox(t, "minf", mustISOBox(t, "stbl", mustISOBox(t, "stco", stcoPayload))))))
	input := append(append(append([]byte(nil), ftyp...), mdat...), moov...)

	path := filepath.Join(t.TempDir(), "eof_moov.mp4")
	if err := os.WriteFile(path, input, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := rewriteISOContainerFile(context.Background(), path, containerTagMetadata{Title: "FastStart"}, 1<<20); err != nil {
		t.Fatalf("rewriteISOContainerFile failed: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	first, err := readISOBoxHeader(bytes.NewReader(data), 0, int64(len(data)))
	if err != nil || first.kind != "ftyp" {
		t.Fatalf("box 0 = %s err=%v", first.kind, err)
	}
	second, err := readISOBoxHeader(bytes.NewReader(data), int64(first.size), int64(len(data)))
	if err != nil || second.kind != "moov" {
		t.Fatalf("box 1 = %s err=%v (want fast-start moov)", second.kind, err)
	}
	thirdOffset := int64(first.size + second.size)
	third, err := readISOBoxHeader(bytes.NewReader(data), thirdOffset, int64(len(data)))
	if err != nil || third.kind != "mdat" {
		t.Fatalf("box 2 = %s err=%v", third.kind, err)
	}
	stco, ok := findISOBox(data[int(first.size)+second.headerBytes:int(thirdOffset)], "stco")
	if !ok {
		t.Fatal("missing stco in rewritten moov")
	}
	stcoHeader, _ := decodeISOBoxHeader(stco)
	gotOffset := int64(binary.BigEndian.Uint32(stco[stcoHeader.headerBytes+8 : stcoHeader.headerBytes+12]))
	wantOffset := thirdOffset + int64(third.headerBytes)
	if gotOffset != wantOffset {
		t.Fatalf("fast-start stco offset = %d, want %d", gotOffset, wantOffset)
	}
}
