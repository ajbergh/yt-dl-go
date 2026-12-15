package main

import (
	"context"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kkdai/youtube/v2"
)

const resolverURL = "https://rr1.googlevideo.com/videoplayback?c=TVHTML5&itag=137&mime=video%2Fmp4&clen=5&lmt=123&expire=4102444800&pot="

func testResolverFormat(raw string) youtube.Format { return youtube.Format{URL: raw} }

func TestMediaResolverScope(t *testing.T) {
	f := &youtube.Format{URL: grantURL, ItagNo: 137, MimeType: "video/mp4", ContentLength: 5, LastModified: "123"}
	raw := resolverURL + "dGVzdA"
	result := &mediaResult{id: grantVideo, formats: youtube.FormatList{testResolverFormat(raw)}}
	match := result.match(f)
	if match == nil || match.grant == nil || match.grant.VideoID != grantVideo || strings.Contains(match.url, "pot=") {
		t.Fatal("missing or exposed grant")
	}
	for _, change := range [][2]string{
		{"https:", "http:"}, {"googlevideo.com", "googlevideo.com.example"}, {"clen=5", "clen=4"}, {"lmt=123", "lmt=124"},
		{"itag=137", "itag=140"}, {"video%2F", "audio%2F"}, {"4102444800", "1"}, {"TVHTML5", "UNKNOWN"},
		{"pot=", "itag=137&pot="}, {"pot=", "xtags=other&pot="}, {"pot=", "sabr=1&pot="}, {"pot=", "pot=%20"},
	} {
		result.formats[0] = testResolverFormat(strings.Replace(raw, change[0], change[1], 1))
		if result.match(f) != nil {
			t.Errorf("accepted mismatch %v", change)
		}
	}
	result.formats[0] = testResolverFormat(raw)
	result.formats[0].IsDRC = true
	if result.match(f) != nil {
		t.Fatal("accepted different audio mix")
	}
}

func TestMediaResolverSharesRenewal(t *testing.T) {
	var calls atomic.Int32
	r := &mediaResolver{load: func(context.Context, string) youtube.FormatList {
		calls.Add(1)
		return youtube.FormatList{testResolverFormat(resolverURL + "dGVzdA")}
	}}
	var previous *mediaResult
	for generation := range 2 {
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				result := r.get(t.Context(), grantVideo, previous)
				if result == previous || len(result.formats) != 1 {
					t.Error("bad resolver generation")
				}
			})
		}
		wg.Wait()
		if int(calls.Load()) != generation+1 {
			t.Fatal("duplicate lookup")
		}
		previous = r.current
	}
	r.get(t.Context(), "12345678901", nil)
	if calls.Load() != 3 {
		t.Fatal("shared URL across videos")
	}
}

type resolverFixture struct {
	*fakeClient
	resolver *mediaResolver
}

func (f resolverFixture) mediaLookup() *mediaResolver { return f.resolver }

func TestMediaResolverNativeResume(t *testing.T) {
	f := youtube.Format{URL: grantURL, ItagNo: 137, MimeType: "video/mp4", ContentLength: 5, LastModified: "123"}
	var lookups atomic.Int32
	engine := resolverFixture{fixtureClient(0), &mediaResolver{load: func(context.Context, string) youtube.FormatList {
		lookups.Add(1)
		return youtube.FormatList{testResolverFormat(resolverURL + "bmV3")}
	}}}
	engine.videoFn = func(context.Context, string) (*youtube.Video, error) {
		return &youtube.Video{ID: grantVideo, Formats: youtube.FormatList{f}}, nil
	}
	s := &server{rangeHTTPClient: &http.Client{Transport: cacheTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Range") != "bytes=2-4" {
			t.Error("invalid resumed range")
		}
		if r.URL.Query().Get("c") == "ANDROID" {
			return &http.Response{StatusCode: 403, Body: http.NoBody}, nil
		}
		if r.UserAgent() != tvProfile.client.UserAgent || r.URL.Query().Get("pot") != "bmV3" {
			t.Error("missing matching client and grant")
		}
		return &http.Response{StatusCode: 206, ContentLength: 3, Header: http.Header{"Content-Range": {"bytes 2-4/5"}}, Body: io.NopCloser(strings.NewReader("llo"))}, nil
	})}}
	file, err := os.CreateTemp(t.TempDir(), "track")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err = file.WriteString("he"); err != nil {
		t.Fatal(err)
	}
	var checkpoint int64
	n, err := s.downloadNativeRangeWindows(t.Context(), engine, grantVideo, &f, file, 2, "", func(n int64) error { checkpoint = n; return nil })
	got, readErr := os.ReadFile(file.Name())
	if err != nil || readErr != nil || n != 5 || checkpoint != 5 || string(got) != "hello" || lookups.Load() != 1 || f.URL != grantURL {
		t.Fatalf("resume: %d %d %v %v", n, checkpoint, err, readErr)
	}
}

func TestMediaResolverCanceledWaiter(t *testing.T) {
	r := &mediaResolver{current: &mediaResult{id: grantVideo, ready: make(chan struct{})}}
	ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
	defer cancel()
	if r.get(ctx, grantVideo, nil) != nil || ctx.Err() == nil {
		t.Fatal("canceled lookup returned metadata")
	}
}

func TestMediaResolverDefaultRetrySchedule(t *testing.T) {
	s := newPersistenceTestServer(t)
	r := s.operationEngine().(*youtubeExtractor).mediaLookup()
	if r == nil || r.load == nil || len(r.retryAfter) != 2 {
		t.Fatal("expected only in-process resolution by default")
	}
	denied := &nativeRangeFailure{status: 403}
	delay, remaining := nextPlaybackRetry(denied, time.Second, r.retryAfter)
	if delay != 5*time.Second || len(remaining) != 1 {
		t.Fatal("first retry")
	}
	delay, remaining = nextPlaybackRetry(denied, 7*time.Second, remaining)
	if delay != 4*time.Second || len(remaining) != 0 {
		t.Fatal("second retry")
	}
	for _, failure := range []error{nil, context.Canceled, errStorage, &nativeRangeFailure{status: 401}, &nativeRangeFailure{status: 403, expired: true}, &nativeRangeFailure{status: 403, delay: time.Minute}, &nativeRangeFailure{status: 429}} {
		if delay, _ := nextPlaybackRetry(failure, 0, r.retryAfter); delay != 0 {
			t.Fatalf("unexpected retry for %v", failure)
		}
	}
	if delay, _ := nextPlaybackRetry(denied, 12*time.Second, r.retryAfter); delay != 0 {
		t.Fatal("retried stale URL")
	}
	if delay, _ := nextPlaybackRetry(denied, 8*time.Second, r.retryAfter); delay != 3*time.Second {
		t.Fatal("missed remaining retry slot")
	}
}

func TestMediaResolverBrowserAfterRejection(t *testing.T) {
	const id = "abcdefghijk"
	f := youtube.Format{URL: grantURL, ItagNo: 137, MimeType: "audio/mp4", ContentLength: 5, LastModified: "123", ApproxDurationMs: "300000"}
	f.URL = strings.Replace(f.URL, "137", "140", 1)
	f.ItagNo = 140
	var loads, attempts atomic.Int32
	r := &mediaResolver{retryAfter: []time.Duration{50 * time.Millisecond}, load: func(context.Context, string) youtube.FormatList {
		loads.Add(1)
		return youtube.FormatList{testResolverFormat(strings.NewReplacer("itag=137", "itag=140", "video%2F", "audio%2F").Replace(resolverURL + "dGVzdA"))}
	}}
	engine := resolverFixture{fixtureClient(0), r}
	engine.videoFn = func(context.Context, string) (*youtube.Video, error) {
		return &youtube.Video{ID: id, Formats: youtube.FormatList{f}}, nil
	}
	browser := &audioSourceBrowser{payload: []byte("hello")}
	s := &server{browserFactory: func(context.Context) (browserMediaProvider, error) { return browser, nil }}
	s.rangeHTTPClient = &http.Client{Transport: cacheTestTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Query().Has("pot") {
			attempts.Add(1)
		}
		return &http.Response{StatusCode: 403, Body: http.NoBody}, nil
	})}
	path := t.TempDir() + "/audio"
	_, err := s.downloadSource(t.Context(), &jobState{}, engine, &youtube.Video{ID: id}, &f, path, "mp3-source", 1, 1024, nil)
	got, readErr := os.ReadFile(path)
	if err != nil || readErr != nil || string(got) != "hello" || !browser.closed || loads.Load() != 1 || attempts.Load() != 2 {
		t.Fatalf("browser recovery: %v %v loads=%d requests=%d", err, readErr, loads.Load(), attempts.Load())
	}
}
