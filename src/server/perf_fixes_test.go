package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/at-wat/ebml-go"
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
	var requests atomic.Int32
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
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
	waitCtx, cancelWait := context.WithTimeout(context.Background(), 300*time.Millisecond)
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
	enc, err := parseHLSMedia("https://cdn.example/list.m3u8", []byte("#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"k\"\n#EXTINF:2,\ns1.m4s\n#EXT-X-ENDLIST\n"))
	if err != nil {
		t.Fatalf("parse encrypted HLS: %v", err)
	}
	if !enc.encrypted {
		t.Fatal("expected AES-128 HLS playlist to be flagged encrypted")
	}

	// 2. Byte-range HLS parsing and download.
	br, err := parseHLSMedia("https://cdn.example/list.m3u8", []byte("#EXTM3U\n#EXT-X-MAP:URI=\"media.mp4\",BYTERANGE=\"4@0\"\n#EXT-X-BYTERANGE:4@4\nmedia.mp4\n#EXT-X-BYTERANGE:4\nmedia.mp4\n#EXT-X-ENDLIST\n"))
	if err != nil {
		t.Fatalf("parse byte-range HLS: %v", err)
	}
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
	windowSize := 2 * nativeRangeConcurrency
	workers := min(nativeVideoLargeRangeConcurrency, 20)
	if windowSize < workers {
		windowSize = workers
	}
	releaseSeg0 := make(chan struct{})
	seg0Started := make(chan struct{})
	fetchNotify := make(chan struct{}, 1)
	overWindow := make(chan struct{}, 1)
	var fetched atomic.Int32
	var released atomic.Bool
	var exceeded atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count := fetched.Add(1)
		if !released.Load() && int(count) > windowSize {
			exceeded.Store(true)
			select {
			case overWindow <- struct{}{}:
			default:
			}
		}
		select {
		case fetchNotify <- struct{}{}:
		default:
		}
		if r.URL.Path == "/seg-0" {
			close(seg0Started)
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
	select {
	case <-seg0Started:
	case <-time.After(5 * time.Second):
		close(releaseSeg0)
		<-done
		t.Fatal("segment 0 was not requested")
	}
	expectedFetches := min(windowSize, len(segs))
	deadline := time.After(5 * time.Second)
	for int(fetched.Load()) < expectedFetches && !exceeded.Load() {
		select {
		case <-fetchNotify:
		case <-overWindow:
		case <-deadline:
			close(releaseSeg0)
			<-done
			t.Fatalf("bounded lookahead window did not fill: fetched=%d, window=%d", fetched.Load(), windowSize)
		}
	}
	if exceeded.Load() {
		close(releaseSeg0)
		<-done
		t.Fatalf("lookahead exceeded bounded window: fetched=%d, max=%d", fetched.Load(), windowSize)
	}
	released.Store(true)
	close(releaseSeg0)
	if err := <-done; err != nil {
		t.Fatalf("downloadManifestSegments failed: %v", err)
	}
	if exceeded.Load() {
		t.Fatalf("lookahead exceeded bounded window before head release")
	}
}

func TestSingleVideoJobReleasesJobSlotDuringConversion(t *testing.T) {
	s := &server{
		settings:           AppSettings{MaxConcurrentDownloads: 1},
		scheduleChanged:    make(chan struct{}),
		convertSlots:       1,
		activeDownloads:    1,
		activeDownloadJobs: 1,
		activeItems:        1,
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

func TestRound2SequentialFallbackResetsStartAndStaysSequential(t *testing.T) {
	payload := bytes.Repeat([]byte("R2SEQ!"), 300*1024) // ~1.8 MiB (> 1 MiB chunk)
	var rangeReqs, seqReqs atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "" {
			rangeReqs.Add(1)
			// Server ignores Range and replies 200 OK with full payload.
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
			return
		}
		n := seqReqs.Add(1)
		if n == 1 {
			// Fail first sequential attempt transiently so retry loop runs.
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	s := &server{rangeHTTPClient: srv.Client()}
	dir := t.TempDir()
	path := filepath.Join(dir, "seq.bin")
	// Pre-populate a resumed prefix of 1 MiB to verify start resets to 0 on fallback.
	if err := os.WriteFile(path, payload[:1024*1024], 0600); err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(path, os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()

	var checkpoints []int64
	format := &youtube.Format{
		ItagNo: 137, MimeType: `video/mp4; codecs="avc1.640028"`,
		ContentLength: int64(len(payload)), URL: srv.URL + "/video",
	}
	written, err := s.downloadNativeRangeWindows(context.Background(), nil, "dQw4w9WgXcQ", format, file, 1024*1024, "android", func(off int64) error {
		checkpoints = append(checkpoints, off)
		return nil
	})
	if err != nil {
		t.Fatalf("downloadNativeRangeWindows failed: %v", err)
	}
	if written != int64(len(payload)) {
		t.Fatalf("written = %d, want %d", written, len(payload))
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("sequential fallback retry corrupted file bytes")
	}
	if seqReqs.Load() != 2 {
		t.Fatalf("sequential requests = %d, want 2", seqReqs.Load())
	}
	sawReset := false
	for _, cp := range checkpoints {
		if cp == 0 {
			sawReset = true
			break
		}
	}
	if !sawReset {
		t.Fatalf("expected checkpoint reset to 0 on sequential fallback, got %v", checkpoints)
	}
}

func TestRound2MKVNegativeCTOKeepsAVSyncAndOmitsFalseKeyframes(t *testing.T) {
	// Build a 2-sample fragmented MP4 with v1 negative cto (-100ms on sample 1),
	// omitted sample_flags, and omitted trun data_offset_present.
	ftyp := mustISOBox(t, "ftyp", append([]byte("iso5"), 0, 0, 0, 0, 'i', 's', 'o', '5'))
	mdhdPayload := make([]byte, 24)
	binary.BigEndian.PutUint32(mdhdPayload[12:16], 1000) // timescale=1000
	tkhdPayload := make([]byte, 84)
	binary.BigEndian.PutUint32(tkhdPayload[12:16], 1) // track_ID=1
	av1C := mustISOBox(t, "av1C", []byte{0x81, 0x04, 0x0C, 0x00})
	av01Body := make([]byte, 78)
	binary.BigEndian.PutUint16(av01Body[24:26], 640)
	binary.BigEndian.PutUint16(av01Body[26:28], 360)
	av01 := mustISOBox(t, "av01", append(av01Body, av1C...))
	stsdPayload := make([]byte, 8)
	binary.BigEndian.PutUint32(stsdPayload[4:8], 1)
	stsd := mustISOBox(t, "stsd", append(stsdPayload, av01...))
	stbl := mustISOBox(t, "stbl", stsd)
	minf := mustISOBox(t, "minf", stbl)
	mdia := mustISOBox(t, "mdia", append(mustISOBox(t, "mdhd", mdhdPayload), minf...))
	trak := mustISOBox(t, "trak", append(mustISOBox(t, "tkhd", tkhdPayload), mdia...))
	moov := mustISOBox(t, "moov", trak)

	tfhdPayload := make([]byte, 8)
	binary.BigEndian.PutUint32(tfhdPayload[4:8], 1)
	tfdtPayload := make([]byte, 8) // baseMediaDecodeTime=0
	// trun v1: flags = duration(0x100) | size(0x200) | cto(0x800), NO data_offset_present, NO sample_flags.
	frame0 := []byte{0x12, 0x00, 0x0A, 0x01}
	frame1 := []byte{0x12, 0x00, 0x0A, 0x02}
	trunPayload := make([]byte, 8+2*12)
	trunPayload[0] = 1 // version 1 (signed cto)
	binary.BigEndian.PutUint32(trunPayload[0:4], (1<<24)|0x000B00)
	binary.BigEndian.PutUint32(trunPayload[4:8], 2)
	// Sample 0: dur=40, size=4, cto=0 -> pts=0ms
	binary.BigEndian.PutUint32(trunPayload[8:12], 40)
	binary.BigEndian.PutUint32(trunPayload[12:16], uint32(len(frame0)))
	binary.BigEndian.PutUint32(trunPayload[16:20], 0)
	// Sample 1: dur=40, size=4, cto=-100 -> pts=-60ms
	binary.BigEndian.PutUint32(trunPayload[20:24], 40)
	binary.BigEndian.PutUint32(trunPayload[24:28], uint32(len(frame1)))
	negCTO := int32(-100)
	binary.BigEndian.PutUint32(trunPayload[28:32], uint32(negCTO))

	traf := mustISOBox(t, "traf", append(append(mustISOBox(t, "tfhd", tfhdPayload), mustISOBox(t, "tfdt", tfdtPayload)...), mustISOBox(t, "trun", trunPayload)...))
	moof := mustISOBox(t, "moof", traf)
	mdat := mustISOBox(t, "mdat", append(append([]byte(nil), frame0...), frame1...))
	fmp4 := append(append(append(ftyp, moov...), moof...), mdat...)

	dir := t.TempDir()
	videoPath := filepath.Join(dir, "v.mp4")
	audioPath := filepath.Join(dir, "a.webm")
	outPath := filepath.Join(dir, "out.mkv")
	if err := os.WriteFile(videoPath, fmp4, 0600); err != nil {
		t.Fatal(err)
	}
	// Verify parser caught minPTS = -60, omitted sample_flags only marked sample 0 as keyframe,
	// and omitted data_offset_present resolved to mdat payload.
	src, err := openMP4MKVTrackSource(videoPath, webMVideoTrackType)
	if err != nil {
		t.Fatalf("openMP4MKVTrackSource failed: %v", err)
	}
	if src.minPTS != -60 {
		src.close()
		t.Fatalf("minPTS = %d, want -60", src.minPTS)
	}
	if len(src.samples) != 2 || !src.samples[0].keyframe || src.samples[1].keyframe {
		src.close()
		t.Fatalf("unexpected keyframe flags: %+v", src.samples)
	}
	f0, err := src.nextFrame(context.Background())
	if err != nil || !bytes.Equal(f0.data, frame0) {
		src.close()
		t.Fatalf("sample 0 payload mismatch: got %x want %x err=%v", f0.data, frame0, err)
	}
	src.close()

	audioTrack := webm.TrackEntry{
		TrackNumber: 1, TrackUID: 1, TrackType: webMAudioTrackType, CodecID: "A_OPUS",
		CodecPrivate: []byte("OpusHead\x01\x02\x38\x01\x80\xbb\x00\x00\x00\x00\x00"),
		Audio:        &webm.Audio{SamplingFrequency: 48000, Channels: 2},
	}
	writeWebMFixture(t, audioPath, audioTrack, []webMFrame{{data: []byte{0xAA, 0xBB}, keyframe: true, timestamp: 0}})
	if err := muxMKVForDimensions(context.Background(), videoPath, audioPath, outPath, "video/mp4", "audio/webm", 640, 360); err != nil {
		t.Fatalf("muxMKVForDimensions failed: %v", err)
	}
	videoOut, err := openWebMTrackSource(outPath, webMVideoTrackType)
	if err != nil {
		t.Fatalf("openWebMTrackSource video failed: %v", err)
	}
	defer videoOut.close()
	vf, err := nextWebMFrame(context.Background(), videoOut)
	if err != nil {
		t.Fatalf("nextWebMFrame video failed: %v", err)
	}
	audioOut, err := openWebMTrackSource(outPath, webMAudioTrackType)
	if err != nil {
		t.Fatalf("openWebMTrackSource audio failed: %v", err)
	}
	defer audioOut.close()
	af, err := nextWebMFrame(context.Background(), audioOut)
	if err != nil || af.timestamp != vf.timestamp {
		t.Fatalf("audio/video desync after negative cto shift: video_ts=%d audio_ts=%d err=%v", vf.timestamp, af.timestamp, err)
	}
}

func TestRound2FormatSelectionCrossMKVBeats360pAndAV1FPSWins(t *testing.T) {
	// 1080p H.264 + Opus (no AAC) must beat 360p progressive MP4 via MKV.
	crossVsProg := fixtureVideo("dQw4w9WgXcQ")
	crossVsProg.Formats = youtube.FormatList{
		{ItagNo: 18, MimeType: `video/mp4; codecs="avc1.42001E, mp4a.40.2"`, Width: 640, Height: 360, FPS: 30, AudioChannels: 2, Bitrate: 500_000, URL: "https://example.invalid/p360"},
		{ItagNo: 137, MimeType: `video/mp4; codecs="avc1.640028"`, Width: 1920, Height: 1080, FPS: 30, Bitrate: 4_000_000, URL: "https://example.invalid/v1080"},
		{ItagNo: 251, MimeType: `audio/webm; codecs="opus"`, AudioChannels: 2, Bitrate: 160_000, URL: "https://example.invalid/opus"},
	}
	sel, err := selectFormat(crossVsProg, "best")
	if err != nil || sel.video == nil || sel.video.ItagNo != 137 || sel.kind != "video/x-matroska" {
		t.Fatalf("expected 1080p MKV over 360p progressive, got sel=%+v err=%v", sel, err)
	}

	// 4K60 AV1-in-MP4 must beat 4K30 VP9 WebM on FPS.
	av1HFR := fixtureVideo("dQw4w9WgXcQ")
	av1HFR.Formats = youtube.FormatList{
		{ItagNo: 313, MimeType: `video/webm; codecs="vp09.00.51.08"`, Width: 3840, Height: 2160, FPS: 30, Bitrate: 10_000_000, URL: "https://example.invalid/vp9"},
		{ItagNo: 401, MimeType: `video/mp4; codecs="av01.0.12M.08"`, Width: 3840, Height: 2160, FPS: 60, Bitrate: 12_000_000, URL: "https://example.invalid/av1"},
		{ItagNo: 251, MimeType: `audio/webm; codecs="opus"`, AudioChannels: 2, Bitrate: 160_000, URL: "https://example.invalid/opus"},
	}
	selHFR, err := selectFormat(av1HFR, "best")
	if err != nil || selHFR.video == nil || selHFR.video.ItagNo != 401 {
		t.Fatalf("expected 4K60 AV1-in-MP4 over 4K30 VP9, got sel=%+v err=%v", selHFR, err)
	}

	// Expanded codecFamily coverage.
	for codec, want := range map[string]string{
		"vp8": "vp8", "vorbis": "vorbis", "hvc1.1.6.L93.B0": "hevc", "hev1.1.6.L93.B0": "hevc", "ec-3": "eac3", "ac-3": "ac3",
	} {
		if got := codecFamily(codec); got != want {
			t.Fatalf("codecFamily(%q) = %q, want %q", codec, got, want)
		}
	}
}

func TestRound2WebMMetadataInPlaceAndSeekHeadUpdate(t *testing.T) {
	dir := t.TempDir()
	videoPath := filepath.Join(dir, "v.webm")
	audioPath := filepath.Join(dir, "a.webm")
	outPath := filepath.Join(dir, "out.webm")
	videoTrack := webm.TrackEntry{
		TrackNumber: 1, TrackUID: 1, TrackType: webMVideoTrackType, CodecID: "V_VP9",
		Video: &webm.Video{PixelWidth: 640, PixelHeight: 360},
	}
	audioTrack := webm.TrackEntry{
		TrackNumber: 2, TrackUID: 2, TrackType: webMAudioTrackType, CodecID: "A_OPUS",
		CodecPrivate: []byte("OpusHead\x01\x02\x38\x01\x80\xbb\x00\x00\x00\x00\x00"),
		Audio:        &webm.Audio{SamplingFrequency: 48000, Channels: 2},
	}
	writeWebMFixture(t, videoPath, videoTrack, []webMFrame{{data: []byte{0x10, 0x11}, keyframe: true, timestamp: 0}})
	writeWebMFixture(t, audioPath, audioTrack, []webMFrame{{data: []byte{0x20}, keyframe: true, timestamp: 0}})
	if err := muxWebM(context.Background(), videoPath, audioPath, outPath); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	fBefore, err := os.Open(outPath)
	if err != nil {
		t.Fatal(err)
	}
	layoutBefore, err := readWebMLayoutDetail(fBefore, int64(len(before)))
	_ = fBefore.Close()
	if err != nil {
		t.Fatal(err)
	}

	meta := containerTagMetadata{Title: "InPlaceTitle", Artist: "InPlaceArtist"}
	newSize, embedded, err := embedWebMMetadataInPlace(context.Background(), outPath, meta, 10<<20)
	if err != nil || !embedded {
		t.Fatalf("embedWebMMetadataInPlace embedded=%t err=%v", embedded, err)
	}
	if newSize != int64(len(before)) {
		t.Fatalf("in-place size changed: got %d want %d", newSize, len(before))
	}
	after, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	fAfter, err := os.Open(outPath)
	if err != nil {
		t.Fatal(err)
	}
	layoutAfter, err := readWebMLayoutDetail(fAfter, int64(len(after)))
	_ = fAfter.Close()
	if err != nil {
		t.Fatal(err)
	}
	if layoutAfter.clusterStart != layoutBefore.clusterStart {
		t.Fatalf("in-place embed shifted clusterStart from %d to %d", layoutBefore.clusterStart, layoutAfter.clusterStart)
	}
	if !bytes.Contains(after[layoutAfter.cuesEnd:layoutAfter.clusterStart], []byte("InPlaceTitle")) {
		t.Fatal("in-place metadata not found before Cluster")
	}

	// Verify full rewrite path also updates SeekHead cluster pointers when present.
	outFull := filepath.Join(dir, "full.webm")
	if err := os.WriteFile(outFull, before, 0600); err != nil {
		t.Fatal(err)
	}
	encodedMeta, err := makeWebMMetadataBox(meta)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rewriteWebMContainerFile(context.Background(), outFull, meta, 10<<20); err != nil {
		t.Fatal(err)
	}
	fullBytes, err := os.ReadFile(outFull)
	if err != nil {
		t.Fatal(err)
	}
	fFull, err := os.Open(outFull)
	if err != nil {
		t.Fatal(err)
	}
	layoutFull, err := readWebMLayoutDetail(fFull, int64(len(fullBytes)))
	_ = fFull.Close()
	if err != nil {
		t.Fatal(err)
	}
	if layoutFull.seekHeadStart > 0 && layoutFull.seekHeadEnd > layoutFull.seekHeadStart {
		var sh struct {
			SeekHead webMSeekHead `ebml:"SeekHead"`
		}
		if err := ebml.Unmarshal(bytes.NewReader(fullBytes[layoutFull.seekHeadStart:layoutFull.seekHeadEnd]), &sh); err != nil {
			t.Fatalf("unmarshal rewritten SeekHead failed: %v", err)
		}
		for _, entry := range sh.SeekHead.Seek {
			if bytes.Equal(entry.SeekID, ebml.ElementCluster.Bytes()) {
				want := uint64(layoutBefore.clusterStart-layoutBefore.segmentDataStart) + uint64(len(encodedMeta))
				if entry.SeekPosition != want {
					t.Fatalf("SeekHead cluster pos = %d, want %d", entry.SeekPosition, want)
				}
			}
		}
	}
}

func TestRound2ManifestMPEGTSPrintfTemplateAndStreamBase(t *testing.T) {
	// Verify DASH printf template formatting ($Number%05d$, $Bandwidth$, $$).
	if got := expandDASHTemplate("seg-$RepresentationID$-$Number%05d$-$Bandwidth$-$$.m4s", "137", 4500000, 7, 1000); got != "seg-137-00007-4500000-$.m4s" {
		t.Fatalf("expandDASHTemplate = %q", got)
	}

	// Verify MPEG-TS HLS (.ts without #EXT-X-MAP) downloads cleanly and sends User-Agent.
	tsChunk1 := []byte("G\x40\x00\x10mpeg-ts-seg-1")
	tsChunk2 := []byte("G\x40\x00\x10mpeg-ts-seg-2")
	var sawUA atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.Header.Get("User-Agent"), "Mozilla/5.0") {
			sawUA.Store(true)
		}
		switch r.URL.Path {
		case "/live.m3u8":
			_, _ = fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4.0,\nseg1.ts\n#EXTINF:4.0,\nseg2.ts\n#EXT-X-ENDLIST\n")
		case "/seg1.ts":
			_, _ = w.Write(tsChunk1)
		case "/seg2.ts":
			_, _ = w.Write(tsChunk2)
		case "/single.bin":
			w.Header().Set("Content-Length", "1024")
			_, _ = w.Write(bytes.Repeat([]byte("S"), 1024))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	s := &server{rangeHTTPClient: srv.Client()}
	j := &jobState{Job: Job{ID: "job-ts", Quality: "best"}, dir: dir, itemProgress: map[int]*itemProgress{1: {title: "HLS TS"}}}
	video := &youtube.Video{ID: "dQw4w9WgXcQ", Title: "HLS TS", HLSManifestURL: srv.URL + "/live.m3u8"}
	file, err := s.transferManifest(context.Background(), j, video, 1, 1, 10<<20)
	if err != nil {
		t.Fatalf("MPEG-TS HLS transferManifest failed: %v", err)
	}
	if file.MimeType != "video/mp2t" || !strings.HasSuffix(file.Name, ".ts") {
		t.Fatalf("unexpected MPEG-TS file metadata: %+v", file)
	}
	gotTS, err := os.ReadFile(filepath.Join(dir, file.Name))
	if err != nil || !bytes.Equal(gotTS, append(tsChunk1, tsChunk2...)) {
		t.Fatalf("MPEG-TS output mismatch: err=%v len=%d", err, len(gotTS))
	}
	if !sawUA.Load() {
		t.Fatal("manifest requests did not send browser User-Agent")
	}

	// Verify single-URL streaming path writes directly to disk.
	singleOut := filepath.Join(dir, "single.out")
	n, err := s.downloadManifestSegments(context.Background(), []manifestSegment{{url: srv.URL + "/single.bin"}}, singleOut, 10<<20, nil)
	if err != nil || n != 1024 {
		t.Fatalf("single-URL stream failed: n=%d err=%v", n, err)
	}
}

func TestRound2NativeStartupProbeAndPerChunkTransientRetry(t *testing.T) {
	// Unarmed probe must not cancel; Stop before Arm prevents later firing.
	probeCtx, probe := newNativeStartupProbe(context.Background())
	defer probe.Close()
	probe.Stop()
	probe.Arm()
	if probeCtx.Err() != nil {
		t.Fatalf("stopped probe canceled context: %v", probeCtx.Err())
	}

	// Per-chunk transient 503 retry should recover without failing the pipeline.
	payload := bytes.Repeat([]byte("CHUNK!"), 400*1024) // ~2.4 MiB -> multiple 1 MiB video chunks
	var failOnce atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var start, end int64
		if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if start == 0 && failOnce.CompareAndSwap(false, true) {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(payload)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(payload[start : end+1])
	}))
	defer srv.Close()

	s := &server{rangeHTTPClient: srv.Client()}
	path := filepath.Join(t.TempDir(), "retry.bin")
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	format := &youtube.Format{ItagNo: 137, MimeType: `video/mp4; codecs="avc1.640028"`, ContentLength: int64(len(payload)), URL: srv.URL + "/v"}
	profile := youtubeClientProfile{id: "android", client: youtube.AndroidClient, origin: "https://youtube.com"}
	var acquiredCalls atomic.Int32
	got, err := s.runNativeRangePipeline(context.Background(), srv.Client(), profile, func() *youtube.Format { return format }, nil, nativeRangeObserver{acquired: func() { acquiredCalls.Add(1) }}, file, 0, int64(len(payload)), func(int64) error { return nil }, false)
	if err != nil || got != int64(len(payload)) {
		t.Fatalf("runNativeRangePipeline failed to recover transient chunk 503: got=%d err=%v", got, err)
	}
	if acquiredCalls.Load() == 0 {
		t.Fatal("onAcquired callback was not invoked after acquiring host slot")
	}
}

func TestRound2VerticalBrowserQualityAndReleaseDownloadSlot(t *testing.T) {
	short1440 := &youtube.Format{Width: 1440, Height: 2560, MimeType: `video/webm; codecs="vp09.00.40.08"`}
	if got := browserPlaybackQuality(short1440); got != "hd1440" {
		t.Fatalf("browserPlaybackQuality(1440x2560) = %q, want hd1440", got)
	}
	if formatQualityHeight(short1440) >= 2160 {
		t.Fatal("1440x2560 vertical video should not trigger 2160p 1x playback cap")
	}

	s := &server{activeItems: 1, activeDownloadJobs: 1, scheduleChanged: make(chan struct{})}
	j := &jobState{
		Job:          Job{ID: "job-prog", Kind: "video", Status: "downloading"},
		holdsJobSlot: true,
		itemProgress: map[int]*itemProgress{1: {title: "Progressive"}},
	}
	// Release must be idempotent across repeated calls.
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.releaseDownloadSlot(j, 1)
		}()
	}
	wg.Wait()
	if s.activeItems != 0 || s.activeDownloadJobs != 0 || j.holdsJobSlot {
		t.Fatalf("releaseDownloadSlot left items=%d jobs=%d holds=%t", s.activeItems, s.activeDownloadJobs, j.holdsJobSlot)
	}
}

type refreshResolverClient struct {
	fakeClient
	refreshed *youtube.Video
	resolved  string
	calls     atomic.Int32
}

func (c *refreshResolverClient) GetVideoContext(context.Context, string) (*youtube.Video, error) {
	return c.refreshed, nil
}

func (c *refreshResolverClient) GetStreamURLContext(context.Context, *youtube.Video, *youtube.Format) (string, error) {
	c.calls.Add(1)
	return c.resolved, nil
}

func TestRound3RefreshMatchingFormatUnthrottlesAndResolvesCipher(t *testing.T) {
	s := &server{}
	selected := &youtube.Format{ItagNo: 251, MimeType: `audio/webm; codecs="opus"`, ContentLength: 1024, URL: "https://media.example/a?n=old"}

	// Case 1: refreshed format has raw n= param -> must call GetStreamURLContext to unthrottle.
	engine1 := &refreshResolverClient{
		refreshed: &youtube.Video{
			ID: "dQw4w9WgXcQ",
			Formats: youtube.FormatList{
				{ItagNo: 251, MimeType: `audio/webm; codecs="opus"`, ContentLength: 1024, URL: "https://media.example/a?n=throttled"},
			},
		},
		resolved: "https://media.example/a?n=unthrottled",
	}
	got, err := s.refreshMatchingFormat(context.Background(), engine1, "dQw4w9WgXcQ", selected, "")
	if err != nil || got.URL != "https://media.example/a?n=unthrottled" || engine1.calls.Load() != 1 {
		t.Fatalf("refreshMatchingFormat(n=) = (%+v, %v, calls=%d)", got, err, engine1.calls.Load())
	}

	// Case 2: refreshed format is cipher-only (URL=="", Cipher!="") -> must still match and decipher.
	engine2 := &refreshResolverClient{
		refreshed: &youtube.Video{
			ID: "dQw4w9WgXcQ",
			Formats: youtube.FormatList{
				{ItagNo: 251, MimeType: `audio/webm; codecs="opus"`, ContentLength: 1024, Cipher: "s=abc&sp=sig&url=https%3A%2F%2Fmedia.example%2Fa"},
			},
		},
		resolved: "https://media.example/a?sig=deciphered",
	}
	got2, err := s.refreshMatchingFormat(context.Background(), engine2, "dQw4w9WgXcQ", selected, "")
	if err != nil || got2.URL != "https://media.example/a?sig=deciphered" || engine2.calls.Load() != 1 {
		t.Fatalf("refreshMatchingFormat(cipher) = (%+v, %v, calls=%d)", got2, err, engine2.calls.Load())
	}
}

func TestRound3OutputNameTrailingSlashNamingAndSequentialAcquired(t *testing.T) {
	if !outputName.MatchString("000001-dQw4w9WgXcQ.ts") {
		t.Fatal("outputName must accept .ts HLS output")
	}
	for _, raw := range []string{
		"https://youtu.be/dQw4w9WgXcQ/",
		"https://www.youtube.com/shorts/dQw4w9WgXcQ/",
		"https://www.youtube.com/live/dQw4w9WgXcQ/",
	} {
		got, kind, err := canonicalURL(raw)
		if err != nil || got != testVideo || kind != "video" {
			t.Fatalf("canonicalURL(%q) = (%q, %q, %v)", raw, got, kind, err)
		}
	}
	for mime, want := range map[string]string{
		`video/mp4; codecs="hvc1.1.6.L120.90"`: "hevc",
		`video/webm; codecs="vp08"`:            "vp8",
		`audio/mp4; codecs="ec-3"`:             "eac3",
		`audio/mp4; codecs="ac-3"`:             "ac3",
		`audio/webm; codecs="vorbis"`:          "vorbis",
	} {
		if got := namingCodec(mime); got != want {
			t.Errorf("namingCodec(%q) = %q, want %q", mime, got, want)
		}
	}
	short := &youtube.Format{Width: 1080, Height: 1920, FPS: 60, MimeType: `video/mp4; codecs="av01.0.08M.08"`}
	if vals := formatNamingValues(short); vals.Resolution != "1080p" || vals.FPS != "60" || vals.Codec != "av1" {
		t.Fatalf("formatNamingValues(vertical) = %+v", vals)
	}

	// downloadNativeSequential must invoke observer.acquired.
	payload := bytes.Repeat([]byte("S"), 4096)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	defer srv.Close()
	s := &server{rangeHTTPClient: srv.Client()}
	f, err := os.CreateTemp(t.TempDir(), "seq-*.bin")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var acquired atomic.Bool
	n, err := s.downloadNativeSequential(context.Background(), srv.Client(), supportedYouTubeProfiles[0], &youtube.Format{URL: srv.URL, ContentLength: int64(len(payload))}, f, func(int64) error { return nil }, nativeRangeObserver{
		acquired: func() { acquired.Store(true) },
	})
	if err != nil || n != int64(len(payload)) || !acquired.Load() {
		t.Fatalf("downloadNativeSequential n=%d err=%v acquired=%t", n, err, acquired.Load())
	}
}

func TestRound3RangeHTTPClientAndHappyEyeballs(t *testing.T) {
	clearProxyEnvironment(t)
	client := nativeRangeHTTPClient(0)
	tr := client.Transport.(*guardedTransport).base.(*http.Transport)
	if tr.ForceAttemptHTTP2 || tr.MaxConnsPerHost != maxNativeHostRequests || tr.TLSNextProto == nil {
		t.Fatalf("nativeRangeHTTPClient transport misconfigured: h2=%t maxConns=%d nextProto=%v", tr.ForceAttemptHTTP2, tr.MaxConnsPerHost, tr.TLSNextProto)
	}
	interleaved := interleaveIPAddresses([]netip.Addr{
		netip.MustParseAddr("2607:f8b0:4005:80a::200e"),
		netip.MustParseAddr("2607:f8b0:4005:80a::200f"),
		netip.MustParseAddr("142.250.190.14"),
	})
	if len(interleaved) != 3 || !interleaved[0].Is6() || !interleaved[1].Is4() || !interleaved[2].Is6() {
		t.Fatalf("interleaveIPAddresses = %v", interleaved)
	}
	// Stalled IPv6 must fall back to IPv4 via Happy Eyeballs instead of hanging.
	d := guardedDialer{
		lookup: func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{
				netip.MustParseAddr("2607:f8b0:4005:80a::200e"),
				netip.MustParseAddr("142.250.190.14"),
			}, nil
		},
		dial: func(ctx context.Context, _, addr string) (net.Conn, error) {
			if strings.HasPrefix(addr, "[") {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			c1, c2 := net.Pipe()
			_ = c2.Close()
			return c1, nil
		},
	}
	conn, err := d.DialContext(context.Background(), "tcp", "media.example:443")
	if err != nil {
		t.Fatalf("Happy Eyeballs DialContext failed: %v", err)
	}
	_ = conn.Close()
}

func TestRound3BandwidthLimiterLockFreeFastPathAndBrowserTabCap(t *testing.T) {
	limiter := newBandwidthLimiter(0)
	if grant, err := limiter.acquire(context.Background(), 65536); err != nil || grant != 65536 {
		t.Fatalf("unlimited acquire = (%d, %v)", grant, err)
	}
	limiter.SetLimit(1024 * 1024)
	if limiter.Limit() != 1024*1024 {
		t.Fatalf("Limit() = %d", limiter.Limit())
	}
	limiter.SetLimit(0)
	if limiter.Limit() != 0 {
		t.Fatalf("reset Limit() = %d", limiter.Limit())
	}

	// Browser pool enforces maxTabs cap and releases cleanly on Close.
	pool := &browserPool{
		ctx:         context.Background(),
		idleTimeout: time.Minute,
		maxTabs:     2,
		launch: func(parent context.Context) (context.Context, context.CancelFunc, context.CancelFunc, error) {
			root, cancel := context.WithCancel(parent)
			return root, cancel, cancel, nil
		},
		newTab: func(parent context.Context) (context.Context, context.CancelFunc) {
			return context.WithCancel(parent)
		},
	}
	defer pool.Close()
	l1, err := pool.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	l2, err := pool.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	shortCtx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	if _, err := pool.Acquire(shortCtx); err == nil {
		t.Fatal("third concurrent Acquire should block when maxTabs=2")
	}
	cancel()
	_ = l1.Close()
	l3, err := pool.Acquire(context.Background())
	if err != nil {
		t.Fatalf("Acquire after Close failed: %v", err)
	}
	_ = l2.Close()
	_ = l3.Close()
}

func TestRound3MKVBFrameInterleavingHDRColrAndFragmentedMP4Metadata(t *testing.T) {
	dir := t.TempDir()
	// Build a video fMP4 with colr (BT.2020/PQ HDR10) + B-frame composition offsets.
	colrPayload := []byte{'n', 'c', 'l', 'x', 0, 9, 0, 16, 0, 9, 0x00}
	colrBox := mustISOBox(t, "colr", colrPayload)
	av1C := mustISOBox(t, "av1C", []byte{0x81, 0x04, 0x0c, 0x00})
	vse := make([]byte, 78)
	binary.BigEndian.PutUint16(vse[24:26], 1920)
	binary.BigEndian.PutUint16(vse[26:28], 1080)
	vse = append(vse, av1C...)
	vse = append(vse, colrBox...)
	stsd := make([]byte, 8)
	binary.BigEndian.PutUint32(stsd[4:8], 1)
	stsd = append(stsd, mustISOBox(t, "av01", vse)...)

	entry, col, err := parseMP4SampleEntryWithColour(stsd, webMVideoTrackType)
	if err != nil || entry.CodecID != "V_AV1" || col == nil {
		t.Fatalf("parseMP4SampleEntryWithColour = (%+v, %+v, %v)", entry, col, err)
	}
	if col.Primaries != 9 || col.TransferCharacteristics != 16 || col.MatrixCoefficients != 9 || col.Range != 1 {
		t.Fatalf("HDR Colour = %+v, want BT.2020/PQ limited", col)
	}

	// Fragmented MP4 metadata embedding (ftyp + moov + sidx + moof + mdat).
	ftyp := mustISOBox(t, "ftyp", append([]byte("iso5"), 0, 0, 0, 0, 'i', 's', 'o', '5'))
	stcoEmpty := make([]byte, 8)
	moov := mustISOBox(t, "moov", mustISOBox(t, "trak", mustISOBox(t, "mdia", mustISOBox(t, "minf", mustISOBox(t, "stbl", mustISOBox(t, "stco", stcoEmpty))))))
	sidx := mustISOBox(t, "sidx", make([]byte, 24))
	// tfhd with default-base-is-moof (0x020000), NO base-data-offset-present (0x000001).
	tfhdBody := []byte{0, 0x02, 0x00, 0x00, 0, 0, 0, 1}
	moof := mustISOBox(t, "moof", mustISOBox(t, "traf", mustISOBox(t, "tfhd", tfhdBody)))
	mdat := mustISOBox(t, "mdat", []byte("fmp4-audio-payload"))
	fmp4 := append(append(append(append(append([]byte(nil), ftyp...), moov...), sidx...), moof...), mdat...)

	fmp4Path := filepath.Join(dir, "audio.m4a")
	if err := os.WriteFile(fmp4Path, fmp4, 0600); err != nil {
		t.Fatal(err)
	}
	size, err := rewriteISOContainerFile(context.Background(), fmp4Path, containerTagMetadata{Title: "FMP4 Track", Artist: "Artist"}, 1<<20)
	if err != nil {
		t.Fatalf("rewriteISOContainerFile(fMP4) failed: %v", err)
	}
	gotBytes, _ := os.ReadFile(fmp4Path)
	if int64(len(gotBytes)) != size || !bytes.Contains(gotBytes, []byte("FMP4 Track")) || !bytes.Contains(gotBytes, []byte("fmp4-audio-payload")) {
		t.Fatalf("fMP4 metadata rewrite corrupted payload or dropped tags")
	}
	// Fragmented MP4 with tfhd base-data-offset-present (0x000001) must still be safely rejected.
	tfhdAbs := make([]byte, 16)
	tfhdAbs[3] = 0x01
	moofAbs := mustISOBox(t, "moof", mustISOBox(t, "traf", mustISOBox(t, "tfhd", tfhdAbs)))
	fmp4Abs := append(append(append(append([]byte(nil), ftyp...), moov...), moofAbs...), mdat...)
	fmp4AbsPath := filepath.Join(dir, "abs.m4a")
	_ = os.WriteFile(fmp4AbsPath, fmp4Abs, 0600)
	if _, err := rewriteISOContainerFile(context.Background(), fmp4AbsPath, containerTagMetadata{Title: "No"}, 1<<20); !errors.Is(err, errMux) {
		t.Fatalf("fMP4 with absolute base_data_offset err = %v, want errMux", err)
	}
}

func TestRound3FiniteSegmentWebMRewriteAndDynamicVoidReserve(t *testing.T) {
	dir := t.TempDir()
	videoPath := filepath.Join(dir, "v.webm")
	audioPath := filepath.Join(dir, "a.webm")
	outPath := filepath.Join(dir, "out.webm")
	videoTrack := webm.TrackEntry{TrackNumber: 1, TrackUID: 1, TrackType: webMVideoTrackType, CodecID: "V_VP9", Video: &webm.Video{PixelWidth: 64, PixelHeight: 36}}
	audioTrack := webm.TrackEntry{TrackNumber: 2, TrackUID: 2, TrackType: webMAudioTrackType, CodecID: "A_OPUS", CodecPrivate: []byte("OpusHead\x01\x02"), Audio: &webm.Audio{SamplingFrequency: 48000, Channels: 2}}
	writeWebMFixture(t, videoPath, videoTrack, []webMFrame{{data: []byte{1, 2}, keyframe: true, timestamp: 0}})
	writeWebMFixture(t, audioPath, audioTrack, []webMFrame{{data: []byte{3, 4}, keyframe: true, timestamp: 0}})

	// Large artwork (~300 KiB > default 256 KiB Cues reserve) should fit in-place
	// when muxWebMForDimensionsWithReserve uses dynamic cues reserve.
	bigArtwork := append([]byte{0xff, 0xd8, 0xff, 0xe0}, bytes.Repeat([]byte{0x42}, 300*1024)...)
	meta := containerTagMetadata{Title: "Big Cover", Artwork: bigArtwork, ArtworkMIME: "image/jpeg"}
	encodedMeta, err := makeWebMMetadataBox(meta)
	if err != nil {
		t.Fatal(err)
	}
	if err := muxWebMForDimensionsWithReserve(context.Background(), videoPath, audioPath, outPath, 64, 36, defaultMKVCuesSize+len(encodedMeta)+16*1024); err != nil {
		t.Fatalf("muxWebMForDimensionsWithReserve failed: %v", err)
	}
	origInfo, _ := os.Stat(outPath)
	newSize, embedded, err := embedWebMMetadataInPlace(context.Background(), outPath, meta, 2<<20)
	if err != nil || !embedded || newSize != origInfo.Size() {
		t.Fatalf("embedWebMMetadataInPlace(300KiB artwork) = (size=%d, embedded=%t, err=%v), orig=%d", newSize, embedded, err, origInfo.Size())
	}

	// Finite Segment size rewrite must increase the Segment VINT size by len(metadata).
	raw, _ := os.ReadFile(outPath)
	ebmlElem, err := readEBMLElementHeader(bytes.NewReader(raw), 0, int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}
	segElem, err := readEBMLElementHeader(bytes.NewReader(raw), ebmlElem.end, int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}
	finiteSegDataLen := uint64(len(raw)) - uint64(segElem.dataStart)
	finiteSizeVINT, err := encodeEBMLSize(finiteSegDataLen)
	if err != nil {
		t.Fatal(err)
	}
	finiteRaw := append([]byte(nil), raw[:ebmlElem.end]...)
	finiteRaw = append(finiteRaw, ebml.ElementSegment.Bytes()...)
	finiteRaw = append(finiteRaw, finiteSizeVINT...)
	finiteRaw = append(finiteRaw, raw[segElem.dataStart:]...)
	finitePath := filepath.Join(dir, "finite.webm")
	_ = os.WriteFile(finitePath, finiteRaw, 0600)

	smallMeta := containerTagMetadata{Title: "FiniteSegTitle"}
	smallMetaBytes, _ := makeWebMMetadataBox(smallMeta)
	if _, err := rewriteWebMContainerFile(context.Background(), finitePath, smallMeta, 4<<20); err != nil {
		t.Fatalf("rewriteWebMContainerFile(finite segment) failed: %v", err)
	}
	updated, _ := os.ReadFile(finitePath)
	ebml2, _ := readEBMLElementHeader(bytes.NewReader(updated), 0, int64(len(updated)))
	seg2, err := readEBMLElementHeader(bytes.NewReader(updated), ebml2.end, int64(len(updated)))
	if err != nil || seg2.unknown {
		t.Fatalf("updated finite segment header invalid: seg=%+v err=%v", seg2, err)
	}
	if uint64(seg2.end-seg2.dataStart) != finiteSegDataLen+uint64(len(smallMetaBytes)) {
		t.Fatalf("finite segment size = %d, want %d", seg2.end-seg2.dataStart, finiteSegDataLen+uint64(len(smallMetaBytes)))
	}
}

func TestRound3ManifestParallelSegmentBaseStrategyFPSAndAudioFallback(t *testing.T) {
	// 1. Single-URL DASH SegmentBase with Range support uses parallel 206 requests.
	payload := bytes.Repeat([]byte("R3-DASH-RANGE-"), 900*1024) // ~12.6 MiB (> 8 MiB probe chunk)
	var rangeReqs atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rng := r.Header.Get("Range"); strings.HasPrefix(rng, "bytes=") {
			rangeReqs.Add(1)
			var start, end int64
			if _, err := fmt.Sscanf(rng, "bytes=%d-%d", &start, &end); err == nil && start >= 0 && start < int64(len(payload)) {
				if end >= int64(len(payload)) {
					end = int64(len(payload)) - 1
				}
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(payload)))
				w.Header().Set("Content-Length", fmt.Sprintf("%d", end-start+1))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(payload[start : end+1])
				return
			}
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	defer srv.Close()
	s := &server{ctx: context.Background(), rangeHTTPClient: srv.Client()}
	out := filepath.Join(t.TempDir(), "segbase.bin")
	n, err := s.downloadManifestStreamFile(context.Background(), srv.Client(), manifestSegment{url: srv.URL + "/video.mp4"}, out, 64<<20, nil)
	if err != nil || n != int64(len(payload)) {
		t.Fatalf("downloadManifestStreamFile = (%d, %v), want %d", n, err, len(payload))
	}
	if rangeReqs.Load() < 2 {
		t.Fatalf("expected >=2 parallel 206 range requests for large SegmentBase, got %d", rangeReqs.Load())
	}
	got, _ := os.ReadFile(out)
	if !bytes.Equal(got, payload) {
		t.Fatal("parallel SegmentBase output bytes mismatch")
	}

	// 2. parseDASHManifestForStrategy respects FPS and VideoStrategy.
	mpd := `<?xml version="1.0"?>
<MPD type="static" mediaPresentationDuration="PT10S">
  <Period>
    <AdaptationSet mimeType="video/mp4">
      <Representation id="h264-30" codecs="avc1.640028" width="1920" height="1080" frameRate="30" bandwidth="5000000"><BaseURL>h264.mp4</BaseURL></Representation>
      <Representation id="av1-60" codecs="av01.0.09M.08" width="1920" height="1080" frameRate="60000/1001" bandwidth="3000000"><BaseURL>av1.mp4</BaseURL></Representation>
    </AdaptationSet>
    <AdaptationSet mimeType="audio/mp4">
      <Representation id="aac" codecs="mp4a.40.2" bandwidth="128000"><BaseURL>aac.m4a</BaseURL></Representation>
    </AdaptationSet>
  </Period>
</MPD>`
	vBest, _, err := parseDASHManifestForStrategy("https://example.com/manifest.mpd", []byte(mpd), 1080, "best")
	if err != nil || codecFamily(vBest.codecs) != "av1" || roundedManifestFPS(vBest.frameRate) != 60 {
		t.Fatalf("DASH best selected %+v err=%v, want 60fps AV1", vBest, err)
	}
	vCompat, aCompat, err := parseDASHManifestForStrategy("https://example.com/manifest.mpd", []byte(mpd), 1080, "compatibility")
	if err != nil || codecFamily(vCompat.codecs) != "h264" || codecFamily(aCompat.codecs) != "aac" {
		t.Fatalf("DASH compatibility selected (%+v, %+v, %v)", vCompat, aCompat, err)
	}

	// 3. transferManifestAudio downloads DASH audio-only track when direct audio formats are absent.
	audioSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/audio.mpd":
			_, _ = w.Write([]byte(`<?xml version="1.0"?><MPD type="static" mediaPresentationDuration="PT5S"><Period><AdaptationSet mimeType="audio/mp4"><Representation id="a1" codecs="mp4a.40.2" bandwidth="128000"><BaseURL>/a1.m4a</BaseURL></Representation></AdaptationSet></Period></MPD>`))
		case "/a1.m4a":
			_, _ = w.Write([]byte("dash-m4a-audio-bytes"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer audioSrv.Close()
	s2 := &server{ctx: context.Background(), rangeHTTPClient: audioSrv.Client()}
	j := &jobState{Job: Job{ID: "dash-audio", MediaType: "audio", AudioFormat: "m4a"}, dir: t.TempDir()}
	video := &youtube.Video{ID: "dQw4w9WgXcQ", Title: "Manifest Audio", DASHManifestURL: audioSrv.URL + "/audio.mpd"}
	file, err := s2.transferManifestAudio(context.Background(), j, video, 1, 1, 1<<20)
	if err != nil || file.MimeType != "audio/mp4" || !strings.HasSuffix(file.Name, ".m4a") || file.Size != int64(len("dash-m4a-audio-bytes")) {
		t.Fatalf("transferManifestAudio = (%+v, %v)", file, err)
	}

	// 4. playbackPolicy isolates MP4 vs WebM and supports HEVC/Vorbis/EAC3/AC3.
	if p, ok := playbackPolicy(&youtube.Format{MimeType: `video/mp4; codecs="av01.0.12M.08"`}); !ok || !strings.Contains(p.unsupportedPattern, `video\/webm`) || p.av1Preference != "8192" {
		t.Fatalf("playbackPolicy(video/mp4 av01) = (%+v, %t)", p, ok)
	}
	for _, mime := range []string{
		`video/mp4; codecs="hvc1.1.6.L120.90"`,
		`audio/webm; codecs="vorbis"`,
		`audio/mp4; codecs="ec-3"`,
		`audio/mp4; codecs="ac-3"`,
	} {
		if _, ok := playbackPolicy(&youtube.Format{MimeType: mime}); !ok {
			t.Errorf("playbackPolicy(%q) returned false, want true", mime)
		}
	}
}

func TestRound3NativeLiveProgressDecoupledFromCheckpoints(t *testing.T) {
	payload := bytes.Repeat([]byte("P"), 2*1024*1024)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var start, end int64
		if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); err == nil {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(payload)))
			w.Header().Set("Content-Length", fmt.Sprintf("%d", end-start+1))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(payload[start : end+1])
			return
		}
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()
	s := &server{rangeHTTPClient: srv.Client()}
	f, err := os.CreateTemp(t.TempDir(), "live-*.bin")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var liveCalls atomic.Int32
	var lastLive atomic.Int64
	fmtObj := &youtube.Format{URL: srv.URL, MimeType: `video/mp4; codecs="avc1.640028"`, ContentLength: int64(len(payload))}
	got, err := s.runNativeRangePipeline(
		context.Background(), srv.Client(), supportedYouTubeProfiles[0],
		func() *youtube.Format { return fmtObj }, nil, nativeRangeObserver{liveProgress: func(n int64) {
			liveCalls.Add(1)
			lastLive.Store(n)
		}}, f, 0, int64(len(payload)), func(int64) error { return nil }, false,
	)
	if err != nil || got != int64(len(payload)) || liveCalls.Load() == 0 || lastLive.Load() != int64(len(payload)) {
		t.Fatalf("liveProgress got=(%d, %v) liveCalls=%d lastLive=%d", got, err, liveCalls.Load(), lastLive.Load())
	}
}
