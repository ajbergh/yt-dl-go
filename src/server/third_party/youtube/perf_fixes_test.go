package youtube

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDecryptNParamUpdatesNNotV(t *testing.T) {
	// Minimal JS matching nFunctionNameRegexp and extraFunction that reverses its input.
	cfg := playerConfig(`var x=a.get("n"))&&(b=fn[0](b)||fn;fn=function(a){return a.split("").reverse().join("")};`)
	client := &Client{}
	q := url.Values{"n": []string{"abcd1234"}, "v": []string{"keepme"}}
	got, err := client.decryptNParam(cfg, q)
	if err != nil {
		t.Fatalf("decryptNParam returned error: %v", err)
	}
	if got.Get("n") != "4321dcba" {
		t.Fatalf("expected n to be decoded to 4321dcba, got %q", got.Get("n"))
	}
	if got.Get("v") != "keepme" {
		t.Fatalf("expected v parameter to remain untouched, got %q", got.Get("v"))
	}
}

func TestExtraFunctionHandlesUnterminatedBodyWithoutPanic(t *testing.T) {
	cfg := playerConfig(`fn=function(a){var s="unterminated`)
	if _, err := cfg.extraFunction("fn"); err == nil {
		t.Fatal("expected error for unterminated function body")
	}
	cfgAtZero := playerConfig(`fn=function(a){return "ok"}`)
	body, err := cfgAtZero.extraFunction("fn")
	if err != nil || body != `fn=function(a){return "ok"}` {
		t.Fatalf("expected valid extraction at index 0, got body=%q err=%v", body, err)
	}
}

func TestInnertubeVisitorMatchesRequestContext(t *testing.T) {
	client := &Client{}
	client.SetClientProfile(AndroidClient)
	client.visitorId.value = "fixture-visitor"
	client.visitorId.updated = time.Now()
	client.HTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var body innertubeRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		header := r.Header.Get("X-Goog-Visitor-Id")
		if header != "fixture-visitor" || body.Context.Client.VisitorData != header {
			t.Fatal("visitor does not match the session")
		}
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	})}
	if _, err := client.videoDataByInnertube(context.Background(), "abcdefghijk"); err != nil {
		t.Fatal(err)
	}
}

func TestInnertubeClientNameHeaderMapping(t *testing.T) {
	cases := map[string]string{
		"WEB":                 "1",
		"ANDROID":             "3",
		"IOS":                 "5",
		"ANDROID_VR":          "28",
		"WEB_EMBEDDED_PLAYER": "56",
		"UNKNOWN":             "3",
	}
	for name, want := range cases {
		if got := innertubeClientNameHeader(name); got != want {
			t.Errorf("innertubeClientNameHeader(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestRefreshVisitorIdRespectsContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c := &Client{}
	c.SetClientProfile(AndroidClient)
	if err := c.refreshVisitorId(ctx); err == nil {
		t.Fatal("expected cancelled context error from refreshVisitorId")
	}
}

func TestExtractPlaylistIDSupportsWideLengths(t *testing.T) {
	for _, id := range []string{"WL", "PL12345678901234", strings.Repeat("A", 80)} {
		got, err := extractPlaylistID("https://www.youtube.com/playlist?list=" + id)
		if err != nil || got != id {
			t.Errorf("extractPlaylistID(%q) = %q, %v", id, got, err)
		}
	}
}

func TestParseVideoInfoAllowsManifestOnlyAndDateOnlyPublishDate(t *testing.T) {
	payload := []byte(`{
		"playabilityStatus": {"status": "OK", "playableInEmbed": true},
		"videoDetails": {"videoId": "abcdefghijk", "title": "Manifest Only", "lengthSeconds": "120"},
		"microformat": {"playerMicroformatRenderer": {"publishDate": "2026-09-24"}},
		"streamingData": {
			"hlsManifestUrl": "https://manifest.googlevideo.com/api/manifest/hls_variant/example.m3u8",
			"dashManifestUrl": "https://manifest.googlevideo.com/api/manifest/dash/example.mpd"
		}
	}`)
	v := Video{ID: "abcdefghijk"}
	if err := v.parseVideoInfo(payload); err != nil {
		t.Fatalf("expected manifest-only video to parse cleanly, got %v", err)
	}
	if v.HLSManifestURL == "" || v.DASHManifestURL == "" {
		t.Fatalf("manifest URLs not preserved: hls=%q dash=%q", v.HLSManifestURL, v.DASHManifestURL)
	}
	if v.PublishDate.Format("2006-01-02") != "2026-09-24" {
		t.Fatalf("date-only publishDate = %v, want 2026-09-24", v.PublishDate)
	}
}

func TestEvalJavascriptReturnsErrorOnJSThrowWithoutPanic(t *testing.T) {
	if _, err := evalJavascript(`function(a){ throw new Error("boom"); }`, "abc"); err == nil {
		t.Fatal("expected error from throwing JS n-function")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

func TestGetVisitorIdDeduplicatesConcurrentColdStarts(t *testing.T) {
	sharedVisitorID.mu.Lock()
	origVal, origUpdated := sharedVisitorID.value, sharedVisitorID.updated
	sharedVisitorID.value = ""
	sharedVisitorID.updated = time.Time{}
	sharedVisitorID.mu.Unlock()
	t.Cleanup(func() {
		sharedVisitorID.mu.Lock()
		sharedVisitorID.value, sharedVisitorID.updated = origVal, origUpdated
		sharedVisitorID.mu.Unlock()
	})

	var calls atomic.Int32
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	httpClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls.Add(1)
			select {
			case started <- struct{}{}:
			default:
			}
			<-release
			body := []byte("\nytcfg.set({\"INNERTUBE_CONTEXT\":{\"client\":{\"visitorData\":\"singleflight-visitor\"}}})")
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(bytes.NewReader(body)),
				Header:     make(http.Header),
				Request:    r,
			}, nil
		}),
	}

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c := &Client{HTTPClient: httpClient}
			c.SetClientProfile(AndroidClient)
			val, err := c.getVisitorId(context.Background())
			if err != nil {
				errs <- err
				return
			}
			if val != "singleflight-visitor" {
				errs <- context.DeadlineExceeded
			}
		}()
	}
	<-started
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent getVisitorId failed: %v", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("cold-start visitorId fetches = %d, want 1", got)
	}
}

func TestRound2ParseVideoPageBalancedJSONAndUploadDate(t *testing.T) {
	// Description contains `};` which breaks non-greedy regex parsing, and only uploadDate is set.
	html := []byte(`<html><script>var ytInitialPlayerResponse = {"playabilityStatus":{"status":"OK"},"videoDetails":{"videoId":"dQw4w9WgXcQ","title":"Code }; Test","shortDescription":"function() { return 1; }; end"},"microformat":{"playerMicroformatRenderer":{"uploadDate":"2026-06-15"}},"streamingData":{"formats":[{"itag":18,"url":"https://example.invalid/v","mimeType":"video/mp4; codecs=\"avc1.42001E, mp4a.40.2\""}]}};</script></html>`)
	v := Video{ID: "dQw4w9WgXcQ"}
	if err := v.parseVideoPage(html); err != nil {
		t.Fatalf("parseVideoPage failed on description containing }; : %v", err)
	}
	if v.Title != "Code }; Test" {
		t.Fatalf("title = %q, want %q", v.Title, "Code }; Test")
	}
	if v.PublishDate.UTC().Format("2006-01-02") != "2026-06-15" {
		t.Fatalf("PublishDate = %v, want 2026-06-15 from uploadDate", v.PublishDate)
	}
}

func TestRound2RefreshVisitorIDNegativeCooldown(t *testing.T) {
	sharedVisitorID.mu.Lock()
	origVal, origUpdated := sharedVisitorID.value, sharedVisitorID.updated
	sharedVisitorID.value, sharedVisitorID.updated = "", time.Time{}
	sharedVisitorID.mu.Unlock()
	defer func() {
		sharedVisitorID.mu.Lock()
		sharedVisitorID.value, sharedVisitorID.updated = origVal, origUpdated
		sharedVisitorID.mu.Unlock()
	}()

	var calls atomic.Int32
	httpClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			calls.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader("<html>no ytcfg here</html>")),
				Header:     make(http.Header),
			}, nil
		}),
	}
	for range 3 {
		c := &Client{HTTPClient: httpClient}
		c.SetClientProfile(AndroidClient)
		val, err := c.getVisitorId(context.Background())
		if err != nil || val == "" {
			t.Fatalf("getVisitorId returned val=%q err=%v", val, err)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("homepage fetched %d times when ytcfg missing, want 1 (cooldown)", got)
	}
}

func TestRound2DecipherDirectNamedNFuncAndTimeout(t *testing.T) {
	// Direct call `.get("n"))&&(b=decodeN(b)` with `function decodeN(a){...}` declaration.
	cfg := playerConfig(`function decodeN(a){return a+"-unthrottled"} var x=c.get("n"))&&(b=decodeN(b));`)
	got, err := cfg.decodeNsig("tok123")
	if err != nil || got != "tok123-unthrottled" {
		t.Fatalf("decodeNsig = %q err=%v, want tok123-unthrottled", got, err)
	}
	// Cached repeat returns the same result.
	got2, err := cfg.decodeNsig("tok123")
	if err != nil || got2 != "tok123-unthrottled" {
		t.Fatalf("cached decodeNsig = %q err=%v", got2, err)
	}
	// Infinite loop must time out via vm.Interrupt instead of hanging.
	_, err = evalJavascript(`function(a){while(true){}}`, "x")
	if err == nil {
		t.Fatal("expected timeout error for infinite-loop n-function")
	}
}

func TestRound3PlaylistMissingDurationAndRepeatedContinuation(t *testing.T) {
	// Missing/non-numeric lengthSeconds (e.g. premiere or live entry) must not panic.
	body := []byte(`{
		"header": {"playlistHeaderRenderer": {"title": {"runs": [{"text": "Mixed Playlist"}]}}},
		"contents": {"singleColumnBrowseResultsRenderer": {"tabs": [{"tabRenderer": {"content": {"sectionListRenderer": {"contents": [{"playlistVideoListRenderer": {"contents": [
			{"playlistVideoRenderer": {"videoId": "dQw4w9WgXcQ", "title": {"runs": [{"text": "Premiere"}]}, "shortBylineText": {"runs": [{"text": "Chan"}]}, "lengthSeconds": ""}},
			{"continuationItemRenderer": {"continuationEndpoint": {"continuationCommand": {"token": "tok-loop"}}}}
		]}}]}}}}]}}
	}`)
	var calls atomic.Int32
	client := &Client{
		HTTPClient: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodGet {
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader(`<html>ytcfg.set({"INNERTUBE_CONTEXT":{"client":{"visitorData":"vis123"}}})</html>`)),
						Header:     make(http.Header),
					}, nil
				}
				calls.Add(1)
				// Repeat the exact same continuation token to verify cycle breaking.
				contBody := `{"onResponseReceivedActions":[{"appendContinuationItemsAction":{"continuationItems":[
					{"playlistVideoRenderer": {"videoId": "9bZkp7q19f0", "title": {"runs": [{"text": "Second"}]}, "shortBylineText": {"runs": [{"text": "Chan"}]}, "lengthSeconds": "120"}},
					{"continuationItemRenderer": {"continuationEndpoint": {"continuationCommand": {"token": "tok-loop"}}}}
				]}}]}`
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(contBody)),
					Header:     make(http.Header),
				}, nil
			}),
		},
	}
	client.SetClientProfile(AndroidClient)
	p := &Playlist{ID: "PLtest"}
	if err := p.parsePlaylistInfo(context.Background(), client, body); err != nil {
		t.Fatalf("parsePlaylistInfo failed: %v", err)
	}
	if len(p.Videos) != 2 || p.Videos[0].Duration != 0 || p.Videos[1].Duration != 120*time.Second {
		t.Fatalf("unexpected playlist entries: %+v", p.Videos)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("continuation fetched %d times, want 1 (cycle guard)", got)
	}
}

func TestRound3CompiledGojaProgramAndEffectiveClientName(t *testing.T) {
	cfg := playerConfig(`function decodeR3(a){return "ok:"+a} var x=c.get("n"))&&(b=decodeR3(b));`)
	var cache playerCache
	cache.Set("/s/player/r3/base.js", cfg)
	// First call compiles & caches goja.Program; second call with a new token reuses it.
	if got, err := cfg.decodeNsig("alpha"); err != nil || got != "ok:alpha" {
		t.Fatalf("first decodeNsig = %q err=%v", got, err)
	}
	if got, err := cfg.decodeNsig("beta"); err != nil || got != "ok:beta" {
		t.Fatalf("second decodeNsig = %q err=%v", got, err)
	}

	// Verify ErrLoginRequired fallback sets EffectiveClientName to EmbeddedClient.Name.
	var postCount atomic.Int32
	client := &Client{
		HTTPClient: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodGet {
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader(`<html>ytcfg.set({"INNERTUBE_CONTEXT":{"client":{"visitorData":"vis-r3"}}})</html>`)),
						Header:     make(http.Header),
					}, nil
				}
				if postCount.Add(1) == 1 {
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader(`{"playabilityStatus":{"status":"LOGIN_REQUIRED","reason":"Sign in to confirm your age"}}`)),
						Header:     make(http.Header),
					}, nil
				}
				okResp := `{"playabilityStatus":{"status":"OK"},"videoDetails":{"videoId":"dQw4w9WgXcQ","title":"Age Restricted","lengthSeconds":"10"},"microformat":{"playerMicroformatRenderer":{"publishDate":"2026-01-01"}},"streamingData":{"formats":[{"itag":18,"url":"https://example.com/v.mp4","mimeType":"video/mp4; codecs=\"avc1.42001E, mp4a.40.2\"","width":640,"height":360,"audioChannels":2}]}}`
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(okResp)),
					Header:     make(http.Header),
				}, nil
			}),
		},
	}
	client.SetClientProfile(AndroidClient)
	video, err := client.GetVideoContext(context.Background(), "dQw4w9WgXcQ")
	if err != nil {
		t.Fatalf("GetVideoContext failed: %v", err)
	}
	if video.EffectiveClientName != EmbeddedClient.Name {
		t.Fatalf("EffectiveClientName = %q, want %q", video.EffectiveClientName, EmbeddedClient.Name)
	}
}
