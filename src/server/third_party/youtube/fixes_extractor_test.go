package youtube

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	sjson "github.com/bitly/go-simplejson"
)

func TestDecipherOperationsGuardEmptyAndOutOfRangeInputs(t *testing.T) {
	if got := string(newSpliceFunc(5)([]byte("abc"))); got != "" {
		t.Fatalf("splice beyond input = %q, want empty", got)
	}
	if got := string(newSpliceFunc(-1)([]byte("abc"))); got != "abc" {
		t.Fatalf("negative splice = %q, want unchanged", got)
	}
	if got := newSpliceFunc(1)(nil); len(got) != 0 {
		t.Fatalf("splice on empty input = %q", got)
	}
	if got := newSwapFunc(4)(nil); len(got) != 0 {
		t.Fatalf("swap on empty input = %q", got)
	}
	if got := string(newSwapFunc(3)([]byte("abcd"))); got != "dbca" {
		t.Fatalf("swap = %q, want dbca", got)
	}
}

func TestDecipherURLRejectsIncompleteCipherWithoutPanicOrNetwork(t *testing.T) {
	var calls atomic.Int32
	client := &Client{HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return nil, errors.New("unexpected network request")
	})}}
	client.SetClientProfile(AndroidClient)
	for _, cipher := range []string{
		"",
		"url=https%3A%2F%2Fmedia.example%2Fv",
		"s=abc&sp=sig",
		"url=https%3A%2F%2Fmedia.example%2Fv&sp=sig",
		"url=https%3A%2F%2Fmedia.example%2Fv&s=abc",
		"url=not-a-url&s=abc&sp=sig",
	} {
		if _, err := client.decipherURL(context.Background(), "dQw4w9WgXcQ", cipher); !errors.Is(err, ErrCipherNotFound) {
			t.Errorf("decipherURL(%q) error = %v, want ErrCipherNotFound", cipher, err)
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("incomplete cipher triggered %d network calls", calls.Load())
	}
}

func TestDecipherEmptyTextWithValidOperationsDoesNotPanic(t *testing.T) {
	cfg := playerConfig(`var Mt={splice:function(a,b){a.splice(0,b)},reverse:function(a){a.reverse()},EQ:function(a,b){var c=a[0];a[0]=a[b%a.length];a[b%a.length]=c}};function f(a){a=a.split("");Mt.splice(a,3);Mt.EQ(a,39);Mt.reverse(a,1);return a.join("")}`)
	if _, err := cfg.decrypt(nil); err != nil {
		t.Fatalf("decrypt(empty) returned error: %v", err)
	}
}

func TestExtractVideoIDSupportedAndUnsupportedURLs(t *testing.T) {
	const id = "dQw4w9WgXcQ"
	for _, raw := range []string{
		id,
		"https://www.youtube.com/watch?v=" + id,
		"https://youtube.com/watch?v=" + id + "&t=42s",
		"https://m.youtube.com/watch?v=" + id,
		"https://youtu.be/" + id,
		"https://youtu.be/" + id + "?si=ignored",
		"https://www.youtube.com/embed/" + id + "?autoplay=1",
		"https://www.youtube-nocookie.com/embed/" + id,
		"https://www.youtube.com/shorts/" + id + "/",
		"https://www.youtube.com/live/" + id + "/",
		"https://www.youtube.com/v/" + id,
		"www.youtube.com/watch?v=" + id,
	} {
		got, err := ExtractVideoID(raw)
		if err != nil || got != id {
			t.Errorf("ExtractVideoID(%q) = %q, %v; want %q", raw, got, err, id)
		}
	}

	for _, raw := range []struct {
		value    string
		playlist bool
	}{
		{"https://www.youtube.com/playlist?list=PL0123456789ABC", true},
		{"https://www.youtube.com/watch?list=PL0123456789ABC", true},
		{"https://www.youtube.com/playlist?list=PL0123456789ABC&v=" + id, true},
		{"https://www.youtube.com/embed/videoseries?list=PL0123456789ABC", true},
		{"https://www.youtube-nocookie.com/embed/videoseries?list=PL0123456789ABC", true},
		{"https://youtu.be/playlist?list=PL0123456789ABC", true},
		{"abcdefghijklmnop", false},
		{"short", false},
		{"https://www.youtube.com/channel/dQw4w9WgXcQ", false},
		{"https://example.com/watch?v=" + id, false},
		{"https://www.youtube.com/watch?v=bad", false},
		{"https://www.youtube.com/watch?v=" + id + "&v=" + id, false},
		{"https://www.youtube.com/%77atch?v=" + id, false},
	} {
		_, err := ExtractVideoID(raw.value)
		if err == nil {
			t.Errorf("ExtractVideoID(%q) unexpectedly succeeded", raw.value)
		}
		if raw.playlist && !errors.Is(err, ErrInvalidPlaylist) {
			t.Errorf("ExtractVideoID(%q) error = %v, want ErrInvalidPlaylist", raw.value, err)
		}
	}
}

func TestSJSONGetTextAndWithRunsSupportSimpleTextAndAllRuns(t *testing.T) {
	body := []byte(`{
		"simple": {"simpleText": "Simple title"},
		"runs": {"runs": [{"text": "Part "}, {"text": "two"}]},
		"plain": "Plain"
	}`)
	j, err := sjson.NewJson(body)
	if err != nil {
		t.Fatal(err)
	}
	if got := sjsonGetText(j, "simple"); got != "Simple title" {
		t.Fatalf("sjsonGetText(simpleText) = %q", got)
	}
	if got := sjsonGetText(j, "runs"); got != "Part two" {
		t.Fatalf("sjsonGetText(runs) = %q", got)
	}
	if got := sjsonGetText(j, "plain"); got != "Plain" {
		t.Fatalf("sjsonGetText(plain) = %q", got)
	}
	shortBody := []byte(`{
		"shortRuns": {"runs": [{"text": "A"}, {"text": "B"}]},
		"shortText": {"text": "Hi"},
		"description": null,
		"descriptionText": "Fallback description",
		"title": {"simpleText": "X"}
	}`)
	short, err := sjson.NewJson(shortBody)
	if err != nil {
		t.Fatal(err)
	}
	if got := sjsonGetText(short, "shortRuns"); got != "AB" {
		t.Fatalf("sjsonGetText(shortRuns) = %q, want AB", got)
	}
	if got := sjsonGetText(short, "shortText"); got != "Hi" {
		t.Fatalf("sjsonGetText(shortText) = %q, want Hi", got)
	}
	if got := sjsonGetText(short, "description", "descriptionText"); got != "Fallback description" {
		t.Fatalf("sjsonGetText(description fallback) = %q", got)
	}
	if got := sjsonGetText(short, "title"); got != "X" {
		t.Fatalf("sjsonGetText(short simpleText) = %q, want X", got)
	}
	if got := (withRuns{SimpleText: "Simple title"}).String(); got != "Simple title" {
		t.Fatalf("withRuns simpleText = %q", got)
	}
	wr := withRuns{Runs: []struct {
		Text string `json:"text"`
	}{{Text: "Part "}, {Text: "two"}}}
	if got := wr.String(); got != "Part two" {
		t.Fatalf("withRuns runs = %q, want Part two", got)
	}
}

func TestParsePlaylistMetadataRendererTitleAndHeaderFallback(t *testing.T) {
	contents := `"contents": {"singleColumnBrowseResultsRenderer": {"tabs": [{"tabRenderer": {"content": {"sectionListRenderer": {"contents": [{"playlistVideoListRenderer": {"contents": [
		{"playlistVideoRenderer": {"videoId": "dQw4w9WgXcQ", "title": {"runs": [{"text": "One"}]}, "shortBylineText": {"runs": [{"text": "Chan"}]}, "lengthSeconds": "60"}}
	]}}]}}}}]}}`
	for _, tc := range []struct {
		name        string
		body        string
		wantTitle   string
		wantDescrip string
	}{
		{
			name:      "metadata renderer",
			body:      `{"metadata": {"playlistMetadataRenderer": {"title": "Metadata Title", "description": "Metadata Desc"}}, ` + contents + `}`,
			wantTitle: "Metadata Title", wantDescrip: "Metadata Desc",
		},
		{
			name:      "metadata simpleText",
			body:      `{"metadata": {"playlistMetadataRenderer": {"title": {"simpleText": "Simple Metadata"}}}, ` + contents + `}`,
			wantTitle: "Simple Metadata",
		},
		{
			name:      "header fallback when metadata lacks title",
			body:      `{"metadata": {"playlistMetadataRenderer": {"description": "Only description"}}, "header": {"playlistHeaderRenderer": {"title": {"runs": [{"text": "Header "}, {"text": "Title"}]}}}, ` + contents + `}`,
			wantTitle: "Header Title", wantDescrip: "Only description",
		},
		{
			name:      "short runs and null description fallback",
			body:      `{"metadata": {"playlistMetadataRenderer": {"title": {"runs": [{"text": "A"}, {"text": "B"}]}, "description": null, "descriptionText": "Fallback Desc"}}, ` + contents + `}`,
			wantTitle: "AB", wantDescrip: "Fallback Desc",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &Client{}
			client.SetClientProfile(AndroidClient)
			p := &Playlist{ID: "PLtest"}
			if err := p.parsePlaylistInfo(context.Background(), client, []byte(tc.body)); err != nil {
				t.Fatalf("parsePlaylistInfo failed: %v", err)
			}
			if p.Title != tc.wantTitle {
				t.Fatalf("title = %q, want %q", p.Title, tc.wantTitle)
			}
			if p.Description != tc.wantDescrip {
				t.Fatalf("description = %q, want %q", p.Description, tc.wantDescrip)
			}
			if len(p.Videos) != 1 || p.Videos[0].Title != "One" {
				t.Fatalf("videos = %+v", p.Videos)
			}
		})
	}
}

func TestDirectFormatWithoutNParameterSkipsPlayerConfigFetch(t *testing.T) {
	var calls atomic.Int32
	client := &Client{HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return nil, errors.New("unexpected player config request")
	})}}
	client.SetClientProfile(AndroidClient)
	video := &Video{ID: "dQw4w9WgXcQ"}
	for _, raw := range []string{
		"https://media.example/videoplayback?itag=18&expire=1",
		"https://media.example/videoplayback?itag=18&n=",
	} {
		got, err := client.GetStreamURLContext(context.Background(), video, &Format{URL: raw})
		if err != nil || got != raw {
			t.Fatalf("GetStreamURLContext(%q) = %q, %v", raw, got, err)
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("direct format without n fetched player config %d times", calls.Load())
	}
}

func TestDirectFormatWithNParameterDecodesUsingPlayerConfig(t *testing.T) {
	sharedPlayerPath.mu.Lock()
	oldPath, oldExpiry := sharedPlayerPath.path, sharedPlayerPath.expiredAt
	sharedPlayerPath.path, sharedPlayerPath.expiredAt = "", oldExpiry
	sharedPlayerPath.mu.Unlock()
	t.Cleanup(func() {
		sharedPlayerPath.mu.Lock()
		sharedPlayerPath.path, sharedPlayerPath.expiredAt = oldPath, oldExpiry
		sharedPlayerPath.mu.Unlock()
	})
	var embedCalls, jsCalls atomic.Int32
	client := &Client{HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/embed/dQw4w9WgXcQ":
			embedCalls.Add(1)
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`/s/player/fixt/player_ias.vflset/en_US/base.js`)), Header: make(http.Header)}, nil
		case "/s/player/fixt/player_ias.vflset/en_US/base.js":
			jsCalls.Add(1)
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`var x=a.get("n"))&&(b=decodeN(b));function decodeN(a){return a+"-ok"}`)), Header: make(http.Header)}, nil
		default:
			t.Fatalf("unexpected request %s", r.URL)
			return nil, nil
		}
	})}}
	client.SetClientProfile(AndroidClient)
	got, err := client.GetStreamURLContext(context.Background(), &Video{ID: "dQw4w9WgXcQ"}, &Format{URL: "https://media.example/videoplayback?itag=18&n=token"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "n=token-ok") {
		t.Fatalf("unthrottled URL = %q", got)
	}
	if embedCalls.Load() != 1 || jsCalls.Load() != 1 {
		t.Fatalf("player config calls embed=%d js=%d, want 1 each", embedCalls.Load(), jsCalls.Load())
	}
}

func TestTranscriptBuilderAndEmptyWebCues(t *testing.T) {
	transcript := VideoTranscript{{OffsetText: "0:00", Text: " hello "}, {OffsetText: "0:01", Text: "world"}}
	if got := transcript.String(); got != "0:00 - hello\n0:01 - world\n" {
		t.Fatalf("VideoTranscript.String() = %q", got)
	}
	var web webData
	web.Content.TR.Body.TBR.Cues = []struct {
		Transcript struct {
			FormattedStartOffset struct {
				SimpleText string `json:"simpleText"`
			} `json:"formattedStartOffset"`
			Cues []struct {
				TranscriptCueRenderer struct {
					Cue struct {
						SimpleText string `json:"simpleText"`
					} `json:"cue"`
					StartOffsetMs string `json:"startOffsetMs"`
					DurationMs    string `json:"durationMs"`
				} `json:"transcriptCueRenderer"`
			} `json:"cues"`
		} `json:"transcriptCueGroupRenderer"`
	}{}
	if segments := web.ParseSegments(); len(segments) != 0 {
		t.Fatalf("empty web cues produced %+v", segments)
	}
	_, err := parseTranscript([]byte(`{"actions":[{"updateEngagementPanelAction":{"content":{}}}]}`))
	if err == nil || !strings.Contains(err.Error(), "not implemented") {
		t.Fatalf("web transcript error = %v, want clean not implemented error", err)
	}
}

func TestFormatUnmarshalAcceptsNumericAndStringContentLengthAndLegacyCipher(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		want int64
	}{
		{"string", `{"itag":18,"contentLength":"1234"}`, 1234},
		{"number", `{"itag":18,"contentLength":5678}`, 5678},
		{"empty", `{"itag":18,"contentLength":""}`, 0},
		{"null", `{"itag":18,"contentLength":null}`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var f Format
			if err := json.Unmarshal([]byte(tc.raw), &f); err != nil {
				t.Fatalf("Unmarshal failed: %v", err)
			}
			if f.ContentLength != tc.want {
				t.Fatalf("ContentLength = %d, want %d", f.ContentLength, tc.want)
			}
		})
	}
	var legacy Format
	if err := json.Unmarshal([]byte(`{"itag":18,"cipher":"s=abc&sp=sig&url=https%3A%2F%2Fexample.invalid"}`), &legacy); err != nil {
		t.Fatal(err)
	}
	if legacy.Cipher != "s=abc&sp=sig&url=https%3A%2F%2Fexample.invalid" {
		t.Fatalf("legacy cipher = %q", legacy.Cipher)
	}
	var preferred Format
	if err := json.Unmarshal([]byte(`{"itag":18,"signatureCipher":"new","cipher":"old"}`), &preferred); err != nil {
		t.Fatal(err)
	}
	if preferred.Cipher != "new" {
		t.Fatalf("signatureCipher precedence = %q, want new", preferred.Cipher)
	}
}
