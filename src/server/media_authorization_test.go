package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kkdai/youtube/v2"
)

const grantVideo = "abcdefghijk"
const grantURL = "https://rr1.googlevideo.com/videoplayback?c=ANDROID&itag=137"

func writeTestGrant(t *testing.T, path mediaAuthFile, token string) mediaAuthFile {
	t.Helper()
	if path == "" {
		dir := t.TempDir()
		prepareTestDataDir(t, dir)
		path = mediaAuthFile(filepath.Join(dir, "grants.json"))
	}
	data, err := json.Marshal([]mediaGrant{{grantVideo, "android", time.Now().Add(time.Hour), token}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(string(path), data, 0600); err != nil {
		t.Fatal(err)
	}
	prepareTestPrivateFile(t, string(path))
	return path
}

func TestMediaGrantScope(t *testing.T) {
	const token = "dGVzdC1ncmFudA=="
	path := writeTestGrant(t, "", token)
	if _, err := path.read(); err != nil {
		t.Fatal(err)
	}
	profile := supportedYouTubeProfiles[0]
	var received string
	base := &http.Client{Transport: cacheTestTransport(func(r *http.Request) (*http.Response, error) {
		received = r.URL.Query().Get("pot")
		return &http.Response{StatusCode: 200, Body: http.NoBody, Request: r}, nil
	})}
	for _, tc := range []struct{ id, raw, expected string }{
		{grantVideo, grantURL, token},
		{"12345678901", grantURL, ""},
		{grantVideo, grantURL + "&pot=existing", "existing"},
		{grantVideo, grantURL + "&itag=140", ""},
		{grantVideo, grantURL + "&sabr=1", ""},
		{grantVideo, strings.Replace(grantURL, "137", "140", 1), ""},
		{grantVideo, strings.Replace(grantURL, "ANDROID", "IOS", 1), ""},
		{grantVideo, strings.Replace(grantURL, "https:", "http:", 1), ""},
		{grantVideo, strings.Replace(grantURL, ".com/", ".com.evil.invalid/", 1), ""},
		{grantVideo, strings.Replace(grantURL, ".com/", ".com:8443/", 1), ""},
		{grantVideo, strings.Replace(grantURL, "videoplayback", "other", 1), ""},
	} {
		client := path.client(base, tc.id, profile, 137)
		r, err := http.NewRequest("GET", tc.raw, nil)
		if err != nil {
			t.Fatal(err)
		}
		received = "not-called"
		resp, err := client.Do(r)
		if err != nil || received != tc.expected || r.URL.String() != tc.raw || resp.Request.URL.String() != tc.raw {
			t.Fatalf("media scope or request isolation failed for %s", tc.raw)
		}
		resp.Body.Close()
	}
	if path.client(base, grantVideo, supportedYouTubeProfiles[1], 137) != base {
		t.Fatal("grant used by a different extractor profile")
	}
	client := path.client(base, grantVideo, profile, 137)
	client.Transport.(mediaGrantTransport).grant.ExpiresAt = time.Now().Add(-time.Second)
	resp, err := client.Get(grantURL)
	if err != nil || received != "" {
		t.Fatal("expired grant sent")
	}
	resp.Body.Close()
}

func TestMediaGrantRedirectAndErrorIsolation(t *testing.T) {
	const token = "cHJpdmF0ZQ"
	path := writeTestGrant(t, "", token)
	for _, target := range []string{"https://another.googlevideo.com/videoplayback?c=ANDROID&itag=137", "https://other.invalid/?pot=" + token, ""} {
		calls := 0
		base := &http.Client{Transport: cacheTestTransport(func(r *http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				if r.URL.Query().Get("pot") != token {
					t.Fatal("missing test grant")
				}
				if target == "" {
					return nil, errors.New(r.URL.String())
				}
				return &http.Response{StatusCode: 302, Header: http.Header{"Location": {target}}, Request: r, Body: http.NoBody}, nil
			}
			if strings.Contains(r.URL.String()+r.Referer(), token) {
				t.Fatal("authorization escaped onto redirect")
			}
			return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
		})}
		res, err := path.client(base, grantVideo, supportedYouTubeProfiles[0], 137).Get(grantURL)
		if res != nil {
			res.Body.Close()
		}
		if target == "" || strings.Contains(target, token) {
			if err == nil || strings.Contains(err.Error(), token) || calls != 1 {
				t.Fatal("sensitive error or redirect escaped")
			}
		} else if err != nil || calls != 2 {
			t.Fatal("ordinary redirect failed")
		}
	}
}

func TestMediaGrantNativePair(t *testing.T) {
	const token = "cGFpcg"
	path := writeTestGrant(t, "", token)
	t.Setenv("YTDL_MEDIA_AUTH_FILE", string(path))
	s := newPersistenceTestServer(t)
	job := bulkFixtureJob(t, s, "downloading")
	video, audio := pipelinePayload(5<<20+17), pipelinePayload(2<<20+7)
	v := &youtube.Format{URL: grantURL, ItagNo: 137, MimeType: "video/mp4", ContentLength: int64(len(video))}
	a := &youtube.Format{URL: strings.Replace(grantURL, "137", "140", 1), ItagNo: 140, MimeType: "audio/mp4", ContentLength: int64(len(audio))}
	if s.operationEngine().(*youtubeExtractor).mediaAuth != path {
		t.Fatal("extractor missing authorization configuration")
	}
	engine := fixtureClient(0)
	const prefix = 12345
	var requests atomic.Int32
	s.rangeHTTPClient = &http.Client{Transport: cacheTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Query().Get("pot") != token {
			return &http.Response{StatusCode: 403, Body: http.NoBody}, nil
		}
		requests.Add(1)
		data := video
		if r.URL.Query().Get("itag") == "140" {
			data = audio
		}
		var first, last int
		if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &first, &last); err != nil || first < 0 || last >= len(data) || first > last {
			return nil, errRead
		}
		if r.URL.Query().Get("itag") == "137" && first < prefix {
			t.Error("refetched a checkpointed range")
		}
		return &http.Response{StatusCode: 206, ContentLength: int64(last - first + 1),
			Header: http.Header{"Content-Range": {fmt.Sprintf("bytes %d-%d/%d", first, last, len(data))}},
			Body:   io.NopCloser(bytes.NewReader(data[first : last+1]))}, nil
	})}
	dir := t.TempDir()
	vp, ap := filepath.Join(dir, "video"), filepath.Join(dir, "audio")
	s.audioTransport.record(audioTransportKey(engine, a), errStreamAuthorization, time.Now())
	if ok, err := s.shouldTryNativeAdaptive(job, 1, engine, grantVideo, v, a, vp, ap); err != nil || !ok {
		t.Fatal("anonymous rejection suppressed authorized native request")
	}
	if err := os.WriteFile(vp, video[:prefix], 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.saveDownloadPart(job, grantVideo, 1, "video", vp, "native-range", v, prefix, nativeProfileID(engine)); err != nil {
		t.Fatal(err)
	}
	n, m, ve, ae := s.downloadNativeAdaptivePair(context.Background(), job, engine, &youtube.Video{ID: grantVideo}, v, a, vp, ap, 1, v.ContentLength+a.ContentLength, true, nil)
	if ve != nil || ae != nil || n != v.ContentLength || m != a.ContentLength || requests.Load() < 4 {
		t.Fatalf("native pair failed: %d %d %v %v", n, m, ve, ae)
	}
	for filename, want := range map[string][]byte{vp: video, ap: audio} {
		got, err := os.ReadFile(filename)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatal("native output mismatch")
		}
	}
	if strings.Contains(v.URL+a.URL, token) {
		t.Fatal("format retained grant")
	}
}

func TestMediaGrantRotation(t *testing.T) {
	path := writeTestGrant(t, "", "b2xk")
	s := &server{cfg: config{mediaAuth: path}}
	engine := fixtureClient(0)
	f := youtube.Format{URL: grantURL, ItagNo: 137, MimeType: "video/mp4", ContentLength: 5}
	key := s.nativeTransportKey(engine, grantVideo, &f)
	engine.videoFn = func(_ context.Context, id string) (*youtube.Video, error) {
		writeTestGrant(t, path, "bmV3LXRva2Vu")
		return &youtube.Video{ID: id, Formats: youtube.FormatList{f}}, nil
	}
	var calls atomic.Int32
	s.rangeHTTPClient = &http.Client{Transport: cacheTestTransport(func(r *http.Request) (*http.Response, error) {
		token := r.URL.Query().Get("pot")
		if calls.Add(1) == 1 && token == "b2xk" {
			return &http.Response{StatusCode: 403, Body: http.NoBody}, nil
		}
		if token != "bmV3LXRva2Vu" {
			return nil, errRead
		}
		return &http.Response{StatusCode: 206, ContentLength: 5, Header: http.Header{"Content-Range": {"bytes 0-4/5"}}, Body: io.NopCloser(strings.NewReader("hello"))}, nil
	})}
	file, err := os.CreateTemp(t.TempDir(), "track")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	n, err := s.downloadNativeRangeWindows(context.Background(), engine, grantVideo, &f, file, 0, "", func(int64) error { return nil })
	if err != nil || n != 5 || calls.Load() != 2 || key == s.nativeTransportKey(engine, grantVideo, &f) {
		t.Fatalf("rotation failed: bytes=%d requests=%d err=%v", n, calls.Load(), err)
	}
}

func TestMediaGrantRejectedFallsBack(t *testing.T) {
	const token = "dGVzdA"
	s := &server{cfg: config{mediaAuth: writeTestGrant(t, "", token)}}
	var attempts atomic.Int32
	s.rangeHTTPClient = &http.Client{Transport: cacheTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Query().Get("pot") != token {
			t.Error("missing grant on audio request")
		}
		attempts.Add(1)
		return &http.Response{StatusCode: http.StatusForbidden, Body: http.NoBody}, nil
	})}
	browser := &audioSourceBrowser{payload: []byte("browser audio")}
	s.browserFactory = func(context.Context) (browserMediaProvider, error) { return browser, nil }
	f := &youtube.Format{ItagNo: 140, URL: strings.Replace(grantURL, "137", "140", 1),
		MimeType: "audio/mp4", ContentLength: int64(len(browser.payload)), ApproxDurationMs: "300000"}
	path := filepath.Join(t.TempDir(), "audio")
	_, err := s.downloadSource(context.Background(), &jobState{}, nil, &youtube.Video{ID: grantVideo}, f, path, "mp3-source", 1, 1024, nil)
	got, readErr := os.ReadFile(path)
	if err != nil || readErr != nil || attempts.Load() != 1 || !browser.closed || !bytes.Equal(got, browser.payload) {
		t.Fatalf("audio fallback failed: requests=%d err=%v read=%v", attempts.Load(), err, readErr)
	}
	if s.audioTransport.prefersBrowser(audioTransportKey(nil, f), time.Now()) {
		t.Fatal("rejected grant suppressed anonymous downloads")
	}
}

func TestMediaGrantInvalidFile(t *testing.T) {
	path := writeTestGrant(t, "", "dGVzdA")
	data, err := os.ReadFile(string(path))
	if err != nil {
		t.Fatal(err)
	}
	entry := string(data[1 : len(data)-1])
	for _, raw := range []string{
		"null", "[] []", "[" + entry + "," + entry + "]",
		strings.Replace(string(data), "android", "unknown", 1),
		strings.Replace(string(data), "dGVzdA", "bad&query", 1),
		strings.Replace(string(data), "gvsToken", "password", 1),
	} {
		if err := os.WriteFile(string(path), []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := path.read(); err != errMediaAuthFile || path.lookup(grantVideo, "android") != nil {
			t.Fatal("invalid config accepted")
		}
	}
	t.Setenv("YTDL_MEDIA_AUTH_FILE", string(path))
	if _, err := newServer(config{}); err != errMediaAuthFile {
		t.Fatalf("unexpected startup error: %v", err)
	}
}

func TestLiveNativeTracks(t *testing.T) {
	raw := os.Getenv("YTDL_LIVE_NATIVE_URL")
	if raw == "" {
		t.Skip("set YTDL_LIVE_NATIVE_URL to test native audio and video")
	}
	raw, kind, err := canonicalURL(raw)
	if err != nil || kind != "video" {
		t.Fatal("expected a YouTube video URL")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	s := newPersistenceTestServer(t)
	e := s.operationEngine()
	v, err := e.GetVideoContext(ctx, raw)
	if err != nil {
		t.Fatal("metadata unavailable")
	}
	sel, err := selectFormat(v, "1080")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []*youtube.Format{sel.audio, sel.video} {
		if f == nil || f.ContentLength <= 0 {
			t.Fatal("expected adaptive tracks of known length")
		}
		t.Run(formatItag(f.ItagNo), func(t *testing.T) {
			resolved := s.resolveRangeFormat(ctx, e, v, f)
			if resolved == nil || resolved.URL == "" {
				t.Fatal("media URL unavailable")
			}
			file, err := os.CreateTemp(t.TempDir(), "track")
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			var offset int64
			n, err := s.downloadNativeRangeWindows(ctx, e, v.ID, resolved, file, 0, nativeProfileID(e), func(n int64) error { offset = n; return nil })
			var failure *nativeRangeFailure
			if errors.As(err, &failure) {
				t.Fatalf("HTTP %d after %d bytes", failure.status, n)
			}
			info, statErr := file.Stat()
			if err != nil || n != f.ContentLength || n != offset || statErr != nil || info.Size() != n {
				t.Fatalf("native download incomplete: bytes=%d expected=%d checkpoint=%d", n, f.ContentLength, offset)
			}
			t.Logf("verified %d bytes", n)
		})
	}
}
