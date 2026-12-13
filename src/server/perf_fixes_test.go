package main

import (
	"bytes"
	"context"
	"encoding/binary"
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
