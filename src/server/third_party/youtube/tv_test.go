package youtube

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

type tvRoundTrip func(*http.Request) (*http.Response, error)

func (f tvRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

const testTVPlayer = `(function(){
'use strict';
var config={signatureTimestamp:20800};
function Link(){}
Link.prototype.set=function(k,v){this[k]=v};
Link.prototype.get=function(k){return this[k]};
Link.prototype.finish=function(){this.n=this.n+"-ok"};
function create(a){a=new Link(a,!0);a.set("alr","yes");return a}
startApp();
}).call(this);`

func TestTVFormats(t *testing.T) {
	const id = "abcdefghijk"
	for _, tc := range []struct {
		name, status, id string
		want             error
	}{
		{"public", "OK", id, nil}, {"login", "LOGIN_REQUIRED", id, ErrLoginRequired}, {"different video", "OK", "12345678901", ErrNoFormat},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			client := Client{HTTPClient: &http.Client{Transport: tvRoundTrip(func(req *http.Request) (*http.Response, error) {
				calls++
				var body string
				switch req.URL.Path {
				case "/tv":
					body = `ytcfg.set({"INNERTUBE_CONTEXT":{"client":{"visitorData":"tv-visitor"}}});/s/player/abc/tv-player-ias.vflset/tv-player-ias.js`
				case "/s/player/abc/tv-player-ias.vflset/tv-player-ias.js":
					body = testTVPlayer
				case "/youtubei/v1/player":
					var payload innertubeRequest
					if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
						t.Fatal(err)
					}
					if req.Header.Get("X-Youtube-Client-Name") != "7" || req.Header.Get("X-Goog-Visitor-Id") != "tv-visitor" || payload.Context.Client.VisitorData != "tv-visitor" || payload.Context.Client.ClientName != "TVHTML5" || payload.VideoID != id || payload.PlaybackContext == nil || payload.PlaybackContext.ContentPlaybackContext.SignatureTimestamp != 20800 {
						t.Fatal("wrong playback session")
					}
					body = `{"playabilityStatus":{"status":"` + tc.status + `"},"videoDetails":{"videoId":"` + tc.id + `"},"streamingData":{"adaptiveFormats":[{"itag":140,"url":"https://rr1.googlevideo.com/videoplayback?c=TVHTML5&itag=140&n=one"},{"itag":137,"url":"https://rr1.googlevideo.com/videoplayback?c=TVHTML5&itag=137&n=two"}]}}`
				default:
					t.Fatalf("unexpected request %s", req.URL.Path)
				}
				return &http.Response{StatusCode: 200, Request: req, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}}
			client.SetClientProfile(ClientInfo{Name: "TVHTML5"})
			formats, err := client.TVFormats(t.Context(), id)
			if !errors.Is(err, tc.want) || calls != 3 {
				t.Fatalf("calls=%d err=%v", calls, err)
			}
			if tc.want != nil {
				if len(formats) != 0 {
					t.Fatal("formats on unavailable response")
				}
				return
			}
			if len(formats) != 2 {
				t.Fatalf("formats=%d", len(formats))
			}
			for i, want := range []string{"one-ok", "two-ok"} {
				u, err := url.Parse(formats[i].URL)
				if err != nil || u.Query().Get("n") != want {
					t.Error("did not resolve URL")
				}
			}
		})
	}
}

func TestTVPlayerUnsupportedAndInterrupted(t *testing.T) {
	for _, src := range []string{"invalid syntax ]", "(function(){})()", strings.Replace(testTVPlayer, "alr", "unknown", 1)} {
		if _, err := compileTVPlayer([]byte(src)); err == nil {
			t.Fatal("unexpected player accepted")
		}
	}
	program, err := compileTVPlayer([]byte(strings.Replace(testTVPlayer, "this.n=this.n+", "while(true){};this.n=this.n+", 1)))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err = runTVPlayer(ctx, program, "test"); err == nil || ctx.Err() == nil {
		t.Fatal("canceled player was not interrupted")
	}
}
