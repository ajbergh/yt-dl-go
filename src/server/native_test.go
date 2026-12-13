package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kkdai/youtube/v2"
)

func TestNativeClientUsesAndroidProfile(t *testing.T) {
	page, err := os.ReadFile(filepath.Join("testdata", "youtube", "player-response.html"))
	if err != nil {
		t.Fatal(err)
	}
	client := newNativeClient(time.Second)
	client.HTTPClient.Transport = cacheTestTransport(func(request *http.Request) (*http.Response, error) {
		if request.Header.Get("User-Agent") != youtube.AndroidClient.UserAgent {
			t.Error("native request did not use the Android profile")
		}
		return (youtubeFixtureTransport{page: page}).RoundTrip(request)
	})
	if _, err := client.GetVideoContext(context.Background(), testVideo); err != nil {
		t.Fatal(err)
	}
}

func TestExtractorProfileOrderAndLocalCapabilityProbe(t *testing.T) {
	want := []string{"android", "ios", "embedded", "web"}
	if got := extractorProfileOrder(0); !reflect.DeepEqual(profileIDs(got), want) {
		t.Fatalf("profile order = %v, want %v", profileIDs(got), want)
	}
	if got := extractorProfileOrder(2); !reflect.DeepEqual(profileIDs(got), []string{"embedded", "web", "android", "ios"}) {
		t.Fatalf("rotated profile order = %v", profileIDs(got))
	}
	probe := youtubeExtractorHealth()
	if !probe.Ready || probe.Probe != "local-profile-config" || !reflect.DeepEqual(probe.Profiles, want) {
		t.Fatalf("extractor health probe = %+v", probe)
	}
}

func profileIDs(indices []int) []string {
	ids := make([]string, 0, len(indices))
	for _, index := range indices {
		ids = append(ids, supportedYouTubeProfiles[index].id)
	}
	return ids
}

func TestExtractorRetriesTransientFailuresAndPreservesIdentity(t *testing.T) {
	var attempted []string
	video, selected, err := extractAcrossProfiles(context.Background(), supportedYouTubeProfiles, 0, func(profile youtubeClientProfile) (*youtube.Video, error) {
		attempted = append(attempted, profile.id)
		if profile.id == "android" {
			return nil, youtube.ErrUnexpectedStatusCode(503)
		}
		return &youtube.Video{ID: "dQw4w9WgXcQ"}, nil
	}, func(video *youtube.Video) bool { return video != nil && video.ID == "dQw4w9WgXcQ" })
	if err != nil || video == nil || selected != 1 || !reflect.DeepEqual(attempted, []string{"android", "ios"}) {
		t.Fatalf("profile fallback video=%+v selected=%d attempts=%v error=%v", video, selected, attempted, err)
	}
}

func TestExtractorStopsOnAccessAndCancellationErrors(t *testing.T) {
	for _, failure := range []error{youtube.ErrVideoPrivate, youtube.ErrLoginRequired, youtube.ErrUnexpectedStatusCode(403), context.Canceled, context.DeadlineExceeded} {
		attempts := 0
		_, _, err := extractAcrossProfiles(context.Background(), supportedYouTubeProfiles, 0, func(youtubeClientProfile) (*youtube.Video, error) {
			attempts++
			return nil, failure
		}, func(*youtube.Video) bool { return false })
		if !errors.Is(err, failure) || attempts != 1 {
			t.Errorf("failure %v: attempts=%d error=%v, want stop after first profile", failure, attempts, err)
		}
	}
}

func TestExtractorRejectsEmptyProfileSetAndStopsOnPlaylistStatus(t *testing.T) {
	if _, _, err := extractAcrossProfiles(context.Background(), nil, 0, func(youtubeClientProfile) (*youtube.Video, error) {
		t.Fatal("extraction attempted with no configured profiles")
		return nil, nil
	}, func(*youtube.Video) bool { return false }); !errors.Is(err, errNoYouTubeProfiles) {
		t.Fatalf("empty profile error = %v, want %v", err, errNoYouTubeProfiles)
	}

	attempts := 0
	_, _, err := extractAcrossProfiles(context.Background(), supportedYouTubeProfiles, 0, func(youtubeClientProfile) (*youtube.Playlist, error) {
		attempts++
		return nil, youtube.ErrPlaylistStatus{Reason: "playlist unavailable"}
	}, func(*youtube.Playlist) bool { return false })
	var playlistStatus youtube.ErrPlaylistStatus
	if !errors.As(err, &playlistStatus) || attempts != 1 {
		t.Fatalf("playlist status attempts=%d error=%v, want one attempt and original status", attempts, err)
	}
}

func TestExtractorOnlyRetriesTransientHTTPStatuses(t *testing.T) {
	for _, test := range []struct {
		status int
		want   bool
	}{{429, true}, {500, true}, {503, true}, {400, false}, {401, false}, {403, false}, {404, false}} {
		if got := canRetryYouTubeProfile(youtube.ErrUnexpectedStatusCode(test.status)); got != test.want {
			t.Errorf("status %d retry=%t, want %t", test.status, got, test.want)
		}
	}
	if !canRetryYouTubeProfile(errors.New("player response JSON parser changed")) {
		t.Fatal("parser drift should try the next extraction profile")
	}
	if canRetryYouTubeProfile(context.Canceled) || canRetryYouTubeProfile(context.DeadlineExceeded) {
		t.Fatal("cancellation and deadlines must not be retried with another profile")
	}
}

type youtubeFixtureTransport struct {
	page []byte
}

func (transport youtubeFixtureTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	var body []byte
	var status int
	if request.Method == http.MethodGet && (request.URL.Path == "" || request.URL.Path == "/") {
		body, status = []byte(`<!doctype html><script>ytcfg.set({"INNERTUBE_CONTEXT":{"client":{"visitorData":"fixture-visitor"}}});</script>`), http.StatusOK
	} else if request.URL.Path == "/youtubei/v1/player" {
		pattern := regexp.MustCompile(`var ytInitialPlayerResponse\s*=\s*(\{.+?\});`)
		match := pattern.FindSubmatch(transport.page)
		if len(match) < 2 {
			return nil, errors.New("synthetic player response fixture is malformed")
		}
		body, status = match[1], http.StatusOK
	} else if request.URL.Path == "/watch" {
		body, status = transport.page, http.StatusOK
	} else {
		return nil, fmt.Errorf("synthetic YouTube fixture does not cover %s %s", request.Method, request.URL.Path)
	}
	return &http.Response{
		StatusCode: status, Status: http.StatusText(status),
		Header: http.Header{"Content-Type": []string{"application/json"}},
		Body:   io.NopCloser(bytes.NewReader(body)), Request: request,
	}, nil
}

func TestSyntheticPlayerResponseFixtureParsesThroughYouTubeClient(t *testing.T) {
	page, err := os.ReadFile(filepath.Join("testdata", "youtube", "player-response.html"))
	if err != nil {
		t.Fatal(err)
	}
	client := &youtube.Client{HTTPClient: &http.Client{Transport: youtubeFixtureTransport{page: page}}}
	video, err := withYouTubeProfileClient(supportedYouTubeProfiles[0], client, func(client *youtube.Client) (*youtube.Video, error) {
		return client.GetVideoContext(context.Background(), testVideo)
	})
	if err != nil {
		t.Fatalf("parse synthetic player response: %v", err)
	}
	if video.ID != "dQw4w9WgXcQ" || video.Title != "Fixture video" || video.Author != "Fixture channel" || video.Duration != 5*time.Minute || video.PublishDate.Format("2006-01-02") != "2026-09-24" {
		t.Fatalf("parsed player metadata = %+v", video)
	}
	if len(video.Formats) != 1 || video.Formats[0].ItagNo != 18 || video.Formats[0].Height != 360 || video.Formats[0].AudioChannels != 2 {
		t.Fatalf("parsed player formats = %+v", video.Formats)
	}
}

func TestSyntheticPlayerResponseFormatDriftCases(t *testing.T) {
	tests := []struct {
		name      string
		response  string
		wantItags []int
		wantErr   string
	}{
		{
			name:      "progressive formats",
			response:  `{"playabilityStatus":{"status":"OK","playableInEmbed":true},"videoDetails":{"videoId":"fixture"},"streamingData":{"formats":[{"itag":18,"url":"https://media.invalid/progressive","bitrate":100}]}}`,
			wantItags: []int{18},
		},
		{
			name:      "adaptive formats",
			response:  `{"playabilityStatus":{"status":"OK","playableInEmbed":true},"videoDetails":{"videoId":"fixture"},"streamingData":{"adaptiveFormats":[{"itag":140,"url":"https://media.invalid/adaptive","bitrate":250}]}}`,
			wantItags: []int{140},
		},
		{
			name:      "combined formats sorted by bitrate",
			response:  `{"playabilityStatus":{"status":"OK","playableInEmbed":true},"videoDetails":{"videoId":"fixture"},"streamingData":{"formats":[{"itag":18,"url":"https://media.invalid/progressive","bitrate":100}],"adaptiveFormats":[{"itag":140,"url":"https://media.invalid/audio","bitrate":300},{"itag":137,"url":"https://media.invalid/video","bitrate":200}]}}`,
			wantItags: []int{140, 137, 18},
		},
		{
			name:      "optional and unknown fields",
			response:  `{"playabilityStatus":{"status":"OK","playableInEmbed":true,"newStatusField":{"enabled":true}},"videoDetails":{"videoId":"fixture","newDetailsField":"ignored"},"streamingData":{"formats":[{"itag":18,"url":"https://media.invalid/progressive","bitrate":100,"newFormatField":[1,2,3]}]},"newTopLevelField":true}`,
			wantItags: []int{18},
		},
		{
			name:     "empty format lists",
			response: `{"playabilityStatus":{"status":"OK","playableInEmbed":true},"videoDetails":{"videoId":"fixture"},"streamingData":{}}`,
			wantErr:  "no formats found",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			video, err := parseSyntheticPlayerResponse(t, test.response)
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("parse error = %v, want substring %q", err, test.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("parse synthetic player response: %v", err)
			}
			gotItags := make([]int, len(video.Formats))
			for i, format := range video.Formats {
				gotItags[i] = format.ItagNo
			}
			if !reflect.DeepEqual(gotItags, test.wantItags) {
				t.Fatalf("format itags = %v, want %v", gotItags, test.wantItags)
			}
		})
	}
}

func parseSyntheticPlayerResponse(t *testing.T, response string) (*youtube.Video, error) {
	t.Helper()
	page := []byte("<!doctype html><script>var ytInitialPlayerResponse = " + response + ";</script>")
	client := &youtube.Client{HTTPClient: &http.Client{Transport: youtubeFixtureTransport{page: page}}}
	return withYouTubeProfileClient(supportedYouTubeProfiles[0], client, func(client *youtube.Client) (*youtube.Video, error) {
		return client.GetVideoContext(context.Background(), testVideo)
	})
}

func TestAdaptiveFallbackRequiresExplicitOptIn(t *testing.T) {
	selection := streamSelection{progressiveFallback: &youtube.Format{ItagNo: 18, Height: 360, AudioChannels: 2}}
	if adaptiveFallbackAllowed(&jobState{}, selection) {
		t.Fatal("360p fallback is enabled by default")
	}
	if !adaptiveFallbackAllowed(&jobState{Job: Job{Allow360pFallback: true}}, selection) {
		t.Fatal("explicit 360p fallback opt-in was ignored")
	}
	if adaptiveFallbackAllowed(&jobState{Job: Job{Allow360pFallback: true}}, streamSelection{}) {
		t.Fatal("fallback was allowed without a verified 360p progressive format")
	}
}

func TestValidRangeResponseRejectsIgnoredRangeOnResume(t *testing.T) {
	if !validRangeResponse(&http.Response{StatusCode: http.StatusOK}, 0, 99, 100) {
		t.Fatal("initial 200 response should be accepted")
	}
	if validRangeResponse(&http.Response{StatusCode: http.StatusOK}, 100, 199, 200) {
		t.Fatal("200 response was accepted for a nonzero resume offset")
	}
	for _, header := range []string{"bytes 100-199/200", "bytes 101-199/200", "bytes 100-198/200", "bytes 100-199/201", "invalid"} {
		response := &http.Response{StatusCode: http.StatusPartialContent, Header: http.Header{"Content-Range": []string{header}}}
		got := validRangeResponse(response, 100, 199, 200)
		want := header == "bytes 100-199/200"
		if got != want {
			t.Fatalf("Content-Range %q accepted=%t, want %t", header, got, want)
		}
	}
}

func TestBrowserWebMCandidatesStayWithinResolutionAndCodecFamily(t *testing.T) {
	var selected, alternate, lowerResolution, otherCodec, combined youtube.Format
	formats := []struct {
		target *youtube.Format
		raw    string
	}{
		{&selected, `{"itag":337,"mimeType":"video/webm; codecs=\"vp09.02.51.12\"","height":2160,"width":3840,"fps":60,"audioChannels":0,"initRange":{"start":"0","end":"1"},"indexRange":{"start":"0","end":"1"}}`},
		{&alternate, `{"itag":315,"mimeType":"video/webm; codecs=\"vp09.00.51.08\"","height":2160,"width":3840,"fps":30,"audioChannels":0,"initRange":{"start":"0","end":"1"},"indexRange":{"start":"0","end":"1"}}`},
		{&lowerResolution, `{"itag":308,"mimeType":"video/webm; codecs=\"vp09.00.41.08\"","height":1440,"width":2560,"fps":60,"audioChannels":0,"initRange":{"start":"0","end":"1"},"indexRange":{"start":"0","end":"1"}}`},
		{&otherCodec, `{"itag":401,"mimeType":"video/webm; codecs=\"av01.0.12M.08\"","height":2160,"width":3840,"fps":60,"audioChannels":0,"initRange":{"start":"0","end":"1"},"indexRange":{"start":"0","end":"1"}}`},
		{&combined, `{"itag":303,"mimeType":"video/webm; codecs=\"vp09.00.51.08, opus\"","height":2160,"width":3840,"fps":60,"audioChannels":2,"initRange":{"start":"0","end":"1"},"indexRange":{"start":"0","end":"1"}}`},
	}
	video := fixtureVideo("dQw4w9WgXcQ")
	for _, item := range formats {
		if err := json.Unmarshal([]byte(item.raw), item.target); err != nil {
			t.Fatal(err)
		}
		video.Formats = append(video.Formats, *item.target)
	}
	selectedFormat := &video.Formats[len(video.Formats)-len(formats)]
	candidates := browserWebMVideoCandidates(video, selectedFormat)
	if len(candidates) != 2 || candidates[0].ItagNo != 337 || candidates[1].ItagNo != 315 {
		var got []int
		for _, candidate := range candidates {
			got = append(got, candidate.ItagNo)
		}
		t.Fatalf("browser candidate itags = %v, want [337 315]", got)
	}
}

func TestFormatSelection(t *testing.T) {
	video := fixtureVideo("dQw4w9WgXcQ")
	video.Formats = append(video.Formats,
		youtube.Format{ItagNo: 22, MimeType: "video/mp4", Height: 720, Width: 1280, AudioChannels: 2},
		youtube.Format{ItagNo: 37, MimeType: "video/webm", Height: 1080, Width: 1920, AudioChannels: 2},
		youtube.Format{ItagNo: 137, MimeType: "video/mp4", Height: 2160, Width: 3840, AudioChannels: 0},
		youtube.Format{ItagNo: 140, MimeType: "audio/mp4", Height: 0, AudioChannels: 2})
	for quality, height := range map[string]int{"best": 1080, "1080": 1080, "720": 720, "480": 360} {
		selection, err := selectFormat(video, quality)
		if err != nil || selection.video == nil || selection.video.Height != height || selection.video.AudioChannels <= 0 || !strings.HasPrefix(selection.kind, "video/") {
			t.Errorf("quality %s: itag=%d height=%d channels=%d kind=%s audio=%t progressive=%t err=%v", quality, selection.video.ItagNo, selection.video.Height, selection.video.AudioChannels, selection.kind, selection.audio != nil, selection.progressive != nil, err)
		}
	}
	video = fixtureVideo("dQw4w9WgXcQ")
	var adaptiveVideo, adaptiveAudio youtube.Format
	if err := json.Unmarshal([]byte(`{"itag":299,"mimeType":"video/mp4; codecs=\"avc1.64002a\"","height":1080,"width":1920,"fps":60,"bitrate":5000000,"audioChannels":0,"initRange":{"start":"0","end":"1"},"indexRange":{"start":"0","end":"1"}}`), &adaptiveVideo); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(`{"itag":140,"mimeType":"audio/mp4; codecs=\"mp4a.40.2\"","audioChannels":2,"bitrate":128000,"initRange":{"start":"0","end":"1"},"indexRange":{"start":"0","end":"1"}}`), &adaptiveAudio); err != nil {
		t.Fatal(err)
	}
	video.Formats = append(video.Formats, adaptiveVideo, adaptiveAudio)
	selection, err := selectFormat(video, "best")
	if err != nil || selection.audio == nil || selection.video == nil || selection.video.Height != 1080 {
		t.Fatalf("adaptive 1080p pair was not selected: %+v %v", selection, err)
	}
	if selection.progressiveFallback == nil || selection.progressiveFallback.Height > 360 || selection.progressiveFallback.AudioChannels <= 0 {
		t.Fatalf("adaptive selection has no verified 360p-or-lower progressive fallback: %+v", selection.progressiveFallback)
	}

	// High-resolution adaptive WebM uses VP9/AV1 video plus Opus audio while
	// keeping the existing H.264/AAC path available at the 1080p ceiling.
	high := fixtureVideo("dQw4w9WgXcQ")
	var h264, aac, vp9, av1, opus youtube.Format
	for target, raw := range map[*youtube.Format]string{
		&h264: `{"itag":299,"mimeType":"video/mp4; codecs=\"avc1.64002a\"","height":1080,"width":1920,"fps":60,"bitrate":5000000,"contentLength":"6000","audioChannels":0,"initRange":{"start":"0","end":"1"},"indexRange":{"start":"0","end":"1"}}`,
		&aac:  `{"itag":140,"mimeType":"audio/mp4; codecs=\"mp4a.40.2\"","audioChannels":2,"bitrate":128000,"contentLength":"1000","initRange":{"start":"0","end":"1"},"indexRange":{"start":"0","end":"1"}}`,
		&vp9:  `{"itag":308,"mimeType":"video/webm; codecs=\"vp09.00.51.08\"","height":1440,"width":2560,"fps":60,"bitrate":9000000,"contentLength":"9000","audioChannels":0,"initRange":{"start":"0","end":"1"},"indexRange":{"start":"0","end":"1"}}`,
		&av1:  `{"itag":401,"mimeType":"video/webm; codecs=\"av01.0.12M.08\"","height":2160,"width":3840,"fps":60,"bitrate":12000000,"contentLength":"12000","audioChannels":0,"initRange":{"start":"0","end":"1"},"indexRange":{"start":"0","end":"1"}}`,
		&opus: `{"itag":251,"mimeType":"audio/webm; codecs=\"opus\"","audioChannels":2,"bitrate":160000,"contentLength":"1200","initRange":{"start":"0","end":"1"},"indexRange":{"start":"0","end":"1"}}`,
	} {
		if err := json.Unmarshal([]byte(raw), target); err != nil {
			t.Fatal(err)
		}
	}
	high.Formats = append(high.Formats, h264, aac, vp9, av1, opus)

	compatibility, err := selectFormatForStrategy(high, "2160", "compatibility")
	if err != nil || compatibility.video == nil || compatibility.video.Height != 1080 {
		t.Fatalf("compatibility strategy selection = %+v %v", compatibility, err)
	}
	compatKind, compatCodecs, _ := formatType(compatibility.video)
	if compatKind != "video/mp4" || codecFamily(compatCodecs) != "h264" || compatibility.audio == nil {
		t.Fatalf("compatibility strategy emitted non-H.264/AAC MP4: %+v", compatibility)
	}
	if compatibility.audio.ItagNo != 140 {
		t.Fatalf("adaptive MP4 selected AAC itag %d, want highest-quality AAC itag 140", compatibility.audio.ItagNo)
	}
	if compatibility.progressive == nil || compatibility.progressive.ItagNo != 18 {
		t.Fatalf("adaptive MP4 fallback = %+v, want verified progressive H.264/AAC itag 18", compatibility.progressive)
	}

	vp9Preferred, err := selectFormatForStrategy(high, "2160", "vp9")
	if err != nil || vp9Preferred.video == nil || vp9Preferred.video.Height != 1440 || vp9Preferred.preferenceFallback != "" {
		t.Fatalf("VP9 preference selection = %+v %v", vp9Preferred, err)
	}
	_, vp9Codecs, _ := formatType(vp9Preferred.video)
	if codecFamily(vp9Codecs) != "vp9" {
		t.Fatalf("VP9 preference selected codecs %q", vp9Codecs)
	}

	av1Preferred, err := selectFormatForStrategy(high, "2160", "av1")
	if err != nil || av1Preferred.video == nil || av1Preferred.video.Height != 2160 || av1Preferred.preferenceFallback != "" {
		t.Fatalf("AV1 preference selection = %+v %v", av1Preferred, err)
	}
	_, av1Codecs, _ := formatType(av1Preferred.video)
	if codecFamily(av1Codecs) != "av1" {
		t.Fatalf("AV1 preference selected codecs %q", av1Codecs)
	}

	vp9Fallback, err := selectFormatForStrategy(high, "1080", "vp9")
	if err != nil || vp9Fallback.video == nil || vp9Fallback.video.Height != 1080 || vp9Fallback.preferenceFallback != "vp9" {
		t.Fatalf("VP9 preference fallback = %+v %v", vp9Fallback, err)
	}
	if _, err := selectFormatForStrategy(high, "2160", "hevc"); !errors.Is(err, errCombined) {
		t.Fatalf("invalid strategy error = %v", err)
	}

	// Preserve an existing automatic choice, while allowing explicit
	// compatibility to select adaptive MP4 without a progressive fallback.
	noMP4Fallback := fixtureVideo("dQw4w9WgXcQ")
	noMP4Fallback.Formats[0].MimeType = `video/webm; codecs="vp9, opus"`
	noMP4Fallback.Formats = append(noMP4Fallback.Formats, h264, aac)
	automaticWithoutFallback, err := selectFormatForStrategy(noMP4Fallback, "best", "best")
	if err != nil || automaticWithoutFallback.video == nil || automaticWithoutFallback.video.Height != noMP4Fallback.Formats[0].Height {
		t.Fatalf("automatic policy changed without progressive MP4 fallback: %+v %v", automaticWithoutFallback, err)
	}
	compatWithoutFallback, err := selectFormatForStrategy(noMP4Fallback, "best", "compatibility")
	if err != nil || compatWithoutFallback.video == nil || compatWithoutFallback.video.Height != 1080 || compatWithoutFallback.audio == nil {
		t.Fatalf("explicit compatibility strategy did not select adaptive MP4: %+v %v", compatWithoutFallback, err)
	}

	for quality, wantHeight := range map[string]int{"1080": 1080, "1440": 1440, "2160": 2160, "best": 2160} {
		selected, err := selectFormat(high, quality)
		if err != nil || selected.video == nil || selected.video.Height != wantHeight {
			t.Fatalf("high-res quality %s selected %+v: %v", quality, selected, err)
		}
		kind, codecs, _ := formatType(selected.video)
		if wantHeight <= 1080 {
			if kind != "video/mp4" || codecFamily(codecs) != "h264" || selected.audio == nil {
				t.Fatalf("1080 compatibility selection = %+v", selected)
			}
		} else if kind != "video/webm" || selected.audio == nil {
			t.Fatalf("high-res WebM selection = %+v", selected)
		} else if audioKind, audioCodecs, _ := formatType(selected.audio); audioKind != "audio/webm" || codecFamily(audioCodecs) != "opus" {
			t.Fatalf("high-res audio selection = %+v", selected.audio)
		}
	}

	// Prefer VP9 to AV1 when resolution and frame rate tie, even if AV1 has the
	// higher advertised bitrate; this keeps the default high-res path broadly
	// decodable without dropping AV1-only 4K support.
	tie := fixtureVideo("dQw4w9WgXcQ")
	vp9Tie, av1Tie := vp9, av1
	vp9Tie.Height, vp9Tie.Width, vp9Tie.Bitrate = 2160, 3840, 8_000_000
	av1Tie.Height, av1Tie.Width, av1Tie.Bitrate = 2160, 3840, 14_000_000
	tie.Formats = append(tie.Formats, vp9Tie, av1Tie, opus)
	tieSelection, err := selectFormat(tie, "2160")
	if err != nil || tieSelection.video == nil {
		t.Fatalf("equal-resolution WebM selection failed: %+v %v", tieSelection, err)
	}
	_, tieCodecs, _ := formatType(tieSelection.video)
	if codecFamily(tieCodecs) != "vp9" {
		t.Fatalf("equal-resolution high-res selection codec = %q, want VP9", tieCodecs)
	}

	video = fixtureVideo("dQw4w9WgXcQ")
	video.Formats = video.Formats[1:]
	if _, err := selectFormat(video, "best"); !errors.Is(err, errCombined) {
		t.Fatal("unsupported separate tracks were accepted")
	}
	video = fixtureVideo("dQw4w9WgXcQ")
	if err := json.Unmarshal([]byte(`{"initRange":{}}`), &video.Formats[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := selectFormat(video, "best"); !errors.Is(err, errCombined) {
		t.Fatal("segmented/adaptive format was accepted as progressive")
	}
	video = fixtureVideo("dQw4w9WgXcQ")
	video.HLSManifestURL = "https://public.invalid/manifest"
	if _, err := selectFormat(video, "best"); err != nil {
		t.Fatal("a direct combined stream was rejected because other manifest formats exist")
	}
	video.Formats = nil
	if _, err := selectFormat(video, "best"); !errors.Is(err, errManifest) {
		t.Fatal("HLS-only source was accepted")
	}
	video.HLSManifestURL, video.DASHManifestURL = "", "https://public.invalid/manifest"
	if _, err := selectFormat(video, "best"); !errors.Is(err, errManifest) {
		t.Fatal("DASH manifest source was accepted")
	}
}

func TestAdaptiveMP4WithoutProgressiveStream(t *testing.T) {
	var video youtube.Video
	err := json.Unmarshal([]byte(`{"formats":[
		{"itag":299,"mimeType":"video/mp4; codecs=\"avc1.64002a\"","height":1080,"width":1920,"fps":60,"contentLength":"403296934","initRange":{"start":"0","end":"1"},"indexRange":{"start":"2","end":"3"}},
		{"itag":298,"mimeType":"video/mp4; codecs=\"avc1.640020\"","height":720,"width":1280,"fps":60,"contentLength":"194828755","initRange":{"start":"0","end":"1"},"indexRange":{"start":"2","end":"3"}},
		{"itag":134,"mimeType":"video/mp4; codecs=\"avc1.4d401e\"","height":360,"width":640,"fps":30,"contentLength":"32840526","initRange":{"start":"0","end":"1"},"indexRange":{"start":"2","end":"3"}},
		{"itag":140,"mimeType":"audio/mp4; codecs=\"mp4a.40.2\"","audioChannels":2,"contentLength":"13934313","initRange":{"start":"0","end":"1"},"indexRange":{"start":"2","end":"3"}},
		{"itag":251,"mimeType":"audio/webm; codecs=\"opus\"","audioChannels":2,"contentLength":"13647626","initRange":{"start":"0","end":"1"},"indexRange":{"start":"2","end":"3"}}
	]}`), &video)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		quality, strategy string
		itag              int
		fallback          string
	}{
		{"best", "best", 299, ""},
		{"720", "best", 298, ""},
		{"480", "best", 134, ""},
		{"best", "compatibility", 299, ""},
		{"best", "vp9", 299, "vp9"},
		{"best", "av1", 299, "av1"},
	} {
		t.Run(tc.quality+"-"+tc.strategy, func(t *testing.T) {
			selection, err := selectFormatForStrategy(&video, tc.quality, tc.strategy)
			if err != nil {
				t.Fatal(err)
			}
			if selection.video == nil || selection.video.ItagNo != tc.itag || selection.audio == nil || selection.audio.ItagNo != 140 ||
				selection.progressive != nil || selection.progressiveFallback != nil || selection.preferenceFallback != tc.fallback {
				t.Fatalf("unexpected selection: %+v", selection)
			}
			if adaptiveFallbackAllowed(&jobState{Job: Job{Allow360pFallback: true}}, selection) {
				t.Fatal("enabled progressive fallback without a progressive stream")
			}
		})
	}
	video.Formats = append(video.Formats[:3], video.Formats[4:]...)
	if _, err := selectFormatForStrategy(&video, "best", "compatibility"); !errors.Is(err, errCombined) {
		t.Fatalf("compatibility selection without compatible AAC = %v, want %v", err, errCombined)
	}
	crossSel, err := selectFormat(&video, "best")
	if err != nil || crossSel.kind != "video/x-matroska" || crossSel.video == nil || crossSel.video.ItagNo != 299 || crossSel.audio == nil || crossSel.audio.ItagNo != 251 {
		t.Fatalf("cross-container MKV selection without AAC = %+v, err=%v", crossSel, err)
	}
}

func TestAdaptiveMP4AudioFallbackUsesActualMuxMetadata(t *testing.T) {
	preferred := &youtube.Format{ItagNo: 140, AudioChannels: 6, ContentLength: 1000}
	progressive := &youtube.Format{ItagNo: 18, AudioChannels: 2, ContentLength: 1200}
	var attempted []int
	used, fallback, err := downloadAdaptiveMP4Audio(preferred, progressive, func(format *youtube.Format) error {
		attempted = append(attempted, format.ItagNo)
		if format.ItagNo == preferred.ItagNo {
			return errRead
		}
		return nil
	})
	if err != nil || !fallback || used != progressive || used.AudioChannels != 2 {
		t.Fatalf("audio fallback format=%+v fallback=%t error=%v; mux metadata must follow the two-channel progressive track", used, fallback, err)
	}
	if !reflect.DeepEqual(attempted, []int{140, 18}) {
		t.Fatalf("audio acquisition attempted itags %v, want adaptive AAC then progressive AAC", attempted)
	}
}

func TestAdaptiveMP4AudioPrefersAACWhenLengthIsKnown(t *testing.T) {
	preferred := &youtube.Format{ItagNo: 140, AudioChannels: 2, ContentLength: 1000}
	progressive := &youtube.Format{ItagNo: 18, AudioChannels: 2, ContentLength: 1200}
	var attempted []int
	used, fallback, err := downloadAdaptiveMP4Audio(preferred, progressive, func(format *youtube.Format) error {
		attempted = append(attempted, format.ItagNo)
		return nil
	})
	if err != nil || fallback || used != preferred {
		t.Fatalf("preferred AAC format=%+v fallback=%t error=%v", used, fallback, err)
	}
	if !reflect.DeepEqual(attempted, []int{140}) {
		t.Fatalf("audio acquisition attempted itags %v, want adaptive AAC only", attempted)
	}
}

func TestAdaptiveMP4AudioRetriesStereoBeforeProgressive(t *testing.T) {
	preferred := &youtube.Format{ItagNo: 258, AudioChannels: 6, ContentLength: 3000}
	stereo := &youtube.Format{ItagNo: 140, AudioChannels: 2, ContentLength: 1000}
	progressive := &youtube.Format{ItagNo: 18, AudioChannels: 2, ContentLength: 2000}
	var attempted []int
	used, fallback, err := downloadAdaptiveMP4Audio(preferred, progressive, func(format *youtube.Format) error {
		attempted = append(attempted, format.ItagNo)
		if format == preferred {
			return errRead
		}
		return nil
	}, stereo)
	if err != nil || !fallback || used != stereo || used.AudioChannels != 2 || !reflect.DeepEqual(attempted, []int{258, 140}) {
		t.Fatalf("stereo fallback used=%+v fallback=%t attempts=%v error=%v", used, fallback, attempted, err)
	}
}

func TestAdaptiveMP4AudioUsesProgressiveWhenAACLengthIsUnknown(t *testing.T) {
	preferred := &youtube.Format{ItagNo: 140, AudioChannels: 2}
	progressive := &youtube.Format{ItagNo: 18, AudioChannels: 2, ContentLength: 1200}
	var attempted []int
	used, fallback, err := downloadAdaptiveMP4Audio(preferred, progressive, func(format *youtube.Format) error {
		attempted = append(attempted, format.ItagNo)
		return nil
	})
	if err != nil || !fallback || used != progressive {
		t.Fatalf("unknown-length AAC fallback format=%+v fallback=%t error=%v", used, fallback, err)
	}
	if !reflect.DeepEqual(attempted, []int{18}) {
		t.Fatalf("audio acquisition attempted itags %v, want progressive AAC only", attempted)
	}
}

func TestAdaptiveMP4AudioDoesNotDowngradeNonReadFailures(t *testing.T) {
	preferred := &youtube.Format{ItagNo: 140, AudioChannels: 2, ContentLength: 1000}
	progressive := &youtube.Format{ItagNo: 18, AudioChannels: 2, ContentLength: 1200}
	calls := 0
	used, fallback, err := downloadAdaptiveMP4Audio(preferred, progressive, func(*youtube.Format) error {
		calls++
		return errStorage
	})
	if !errors.Is(err, errStorage) || used != nil || fallback || calls != 1 {
		t.Fatalf("non-read failure downgraded: format=%+v fallback=%t calls=%d error=%v", used, fallback, calls, err)
	}
}

func TestAdaptiveMP4AudioPreservesReadFailureWhenProgressiveLengthIsUnknown(t *testing.T) {
	preferred := &youtube.Format{ItagNo: 140, ContentLength: 1000}
	progressive := &youtube.Format{ItagNo: 18}
	calls := 0
	_, _, err := downloadAdaptiveMP4Audio(preferred, progressive, func(format *youtube.Format) error {
		calls++
		if format != preferred {
			t.Fatal("attempted unusable unknown-length fallback")
		}
		return errRead
	})
	if !errors.Is(err, errRead) || calls != 1 {
		t.Fatalf("original transport failure was replaced: calls=%d error=%v", calls, err)
	}
}

func TestAdaptiveMP4AudioFailsWithoutFallback(t *testing.T) {
	preferred := &youtube.Format{ItagNo: 140, ContentLength: 1000}
	used, fallback, err := downloadAdaptiveMP4Audio(preferred, nil, func(*youtube.Format) error {
		return errRead
	})
	if !errors.Is(err, errRead) || used != nil || fallback {
		t.Fatalf("read failure without a fallback: format=%+v fallback=%t error=%v", used, fallback, err)
	}
}

func TestAdaptiveMP4BudgetReservesLargerAACOrProgressiveSource(t *testing.T) {
	job := &jobState{Job: Job{MediaType: "video"}}
	selection := streamSelection{
		video:       &youtube.Format{ContentLength: 1000},
		audio:       &youtube.Format{ContentLength: 2000},
		progressive: &youtube.Format{ContentLength: 3000},
	}
	if got := estimatedItemBudget(job, nil, nil, selection); got != 4000+1024*1024 {
		t.Fatalf("adaptive MP4 budget = %d, want video plus the larger progressive audio source and mux headroom", got)
	}
	selection.audio.ContentLength = 5000
	if got := estimatedItemBudget(job, nil, nil, selection); got != 6000+1024*1024 {
		t.Fatalf("adaptive MP4 budget = %d, want video plus the larger AAC source and mux headroom", got)
	}
}

func TestAdaptiveMP4BudgetIncludesLargerStereoFallback(t *testing.T) {
	video := &youtube.Video{Formats: youtube.FormatList{{ItagNo: 140, MimeType: `audio/mp4; codecs="mp4a.40.2"`, AudioChannels: 2, ContentLength: 4000}}}
	selection := streamSelection{video: &youtube.Format{ContentLength: 1000}, audio: &youtube.Format{AudioChannels: 6, ContentLength: 2000}}
	job := &jobState{Job: Job{MediaType: "video"}}
	if got := estimatedItemBudget(job, video, nil, selection); got < 5000+1024*1024 {
		t.Fatalf("budget=%d, cannot acquire larger stereo fallback and mux output", got)
	}
}

type failingReader struct{}

func (failingReader) Read(p []byte) (int, error) {
	return copy(p, "broken"), errors.New("secret signed URL https://private.invalid/?signature=secret")
}

type blockedStream struct {
	closed  chan struct{}
	entered chan struct{}
	once    sync.Once
	ready   sync.Once
	prefix  []byte
}

func (b *blockedStream) Read(p []byte) (int, error) {
	if len(b.prefix) > 0 {
		n := copy(p, b.prefix)
		b.prefix = b.prefix[n:]
		return n, nil
	}
	b.ready.Do(func() { close(b.entered) })
	<-b.closed
	return 0, io.ErrClosedPipe
}

func (b *blockedStream) Close() error {
	b.once.Do(func() { close(b.closed) })
	return nil
}

func TestNativeFailuresAndLengths(t *testing.T) {
	for _, scenario := range []string{"complete", "metadata", "no-combined", "manifest", "read", "short", "long", "disagreement", "unknown", "panic", "enumeration"} {
		t.Run(scenario, func(t *testing.T) {
			fake := fixtureClient(2)
			fake.videoFn = func(_ context.Context, id string) (*youtube.Video, error) {
				v := fixtureVideo(id)
				if scenario == "unknown" {
					v.Formats[0].ContentLength = 0
				}
				if id == "00000000002" {
					switch scenario {
					case "metadata":
						return nil, errors.New("/secret/path signed URL")
					case "no-combined":
						v.Formats[0].AudioChannels = 0
					case "manifest":
						v.DASHManifestURL = "https://public.invalid/manifest"
						v.Formats = nil
					case "panic":
						panic("malformed metadata /secret/path")
					}
				}
				return v, nil
			}
			fake.streamFn = func(_ context.Context, v *youtube.Video, _ *youtube.Format) (io.ReadCloser, int64, error) {
				data, reported := fixtureData, int64(len(fixtureData))
				if scenario == "unknown" {
					reported = 0
				}
				if v.ID == "00000000002" {
					switch scenario {
					case "read":
						return io.NopCloser(failingReader{}), reported, nil
					case "short":
						data = "short"
					case "long":
						data += "extra"
					case "disagreement":
						reported++
					}
				}
				return io.NopCloser(strings.NewReader(data)), reported, nil
			}
			if scenario == "enumeration" {
				fake.listErr = errors.New("continuation failed /secret/path")
			}
			s := testServer(t, fake, nil)
			j := waitTerminal(t, s, createJob(t, s, testPlaylist).ID)
			want := 1
			if scenario == "complete" || scenario == "unknown" || scenario == "enumeration" {
				want = 2
			}
			status := "partial"
			if scenario == "complete" || scenario == "unknown" {
				status = "completed"
			}
			if j.Status != status || j.CompletedCount != want || j.TotalCount == nil || *j.TotalCount != 2 {
				t.Fatalf("unexpected result: %+v", j)
			}
			if want == 1 && (len(j.Failures) != 1 || j.Failures[0].Index != 2 || j.Failures[0].Error == "") {
				t.Fatalf("missing per-item failure: %+v", j.Failures)
			}
			encoded, _ := json.Marshal(j)
			if strings.Contains(string(encoded), "/secret") || strings.Contains(string(encoded), "signature=secret") {
				t.Fatal("raw engine diagnostic escaped")
			}
			if scenario == "unknown" && !strings.Contains(j.Note, unknownLengthNote) {
				t.Fatal("unknown-length verification limitation omitted")
			}
			assertFinalFiles(t, s, j)
			if scenario == "panic" {
				next := waitTerminal(t, s, createJob(t, s, testVideo).ID)
				if next.Status != "completed" {
					t.Fatal("native panic stopped the worker queue")
				}
			}
		})
	}
}

func TestEntireExposedPlaylistAndInvalidEntries(t *testing.T) {
	fake := fixtureClient(151)
	fake.playlist.Videos[1].ID = fake.playlist.Videos[0].ID
	s := testServer(t, fake, func(c *config) { c.timeout = 30 * time.Second })
	j := waitJobFor(t, s, createJob(t, s, testPlaylist).ID, 45*time.Second, func(j Job) bool { return terminal(j.Status) })
	if j.Status != "completed" || len(j.Files) != 151 || j.TotalCount == nil || *j.TotalCount != 151 || !strings.Contains(j.Note, playlistNote) {
		t.Fatalf("playlist was truncated or disclosure omitted: %+v", j)
	}
	if j.Files[0].Name == j.Files[1].Name || !strings.HasPrefix(j.Files[1].Name, "000002-") || !strings.HasSuffix(j.Files[1].Name, "00000000001.mp4") {
		t.Fatal("duplicate video positions were deduplicated or misnamed")
	}
	assertFinalFiles(t, s, j)
	bad := fixtureClient(1)
	bad.playlist.Videos = append([]*youtube.PlaylistEntry{nil, {ID: "../invalid"}}, bad.playlist.Videos...)
	s2 := testServer(t, bad, nil)
	partial := waitTerminal(t, s2, createJob(t, s2, testPlaylist).ID)
	if partial.Status != "partial" || partial.TotalCount == nil || *partial.TotalCount != 3 || partial.CompletedCount != 1 || len(partial.Failures) != 2 || !strings.HasPrefix(partial.Files[0].Name, "000003-") {
		t.Fatalf("invalid entries disappeared: %+v", partial)
	}
	empty := testServer(t, fixtureClient(0), nil)
	if j := waitTerminal(t, empty, createJob(t, empty, testPlaylist).ID); j.Status != "failed" || j.CompletedCount != 0 {
		t.Fatal("empty playlist claimed completed media")
	}
}

func TestOriginalM4ABudgetUsesOnlySourceBytes(t *testing.T) {
	format := &youtube.Format{ContentLength: 4096}
	video := &youtube.Video{Duration: 5 * time.Minute}
	m4a := &jobState{Job: Job{MediaType: "audio", AudioFormat: "m4a"}}
	if got := estimatedItemBudget(m4a, video, format, streamSelection{}); got != format.ContentLength {
		t.Fatalf("M4A budget = %d, want source size %d", got, format.ContentLength)
	}
	mp3 := &jobState{Job: Job{MediaType: "audio", AudioFormat: "mp3", AudioBitrate: "192k"}}
	if got := estimatedItemBudget(mp3, video, format, streamSelection{}); got <= format.ContentLength {
		t.Fatalf("MP3 budget = %d, want source plus encoded output", got)
	}

	webMVideo := &youtube.Format{MimeType: `video/webm; codecs="vp09.00.51.08"`, ContentLength: 10_000}
	webMAudio := &youtube.Format{MimeType: `audio/webm; codecs="opus"`, ContentLength: 2_000}
	videoJob := &jobState{Job: Job{MediaType: "video"}}
	selection := streamSelection{video: webMVideo, audio: webMAudio, kind: "video/webm"}
	if got := estimatedItemBudget(videoJob, video, webMVideo, selection); got != 12_000+1024*1024 {
		t.Fatalf("WebM adaptive budget = %d, want source bytes plus mux headroom", got)
	}
}

type retryBrowserProvider struct {
	calls int
	data  []byte
}

func (provider *retryBrowserProvider) CaptureTrack(_ context.Context, _ string, _ *youtube.Format, path string, _ int64, progress func(int64)) (int64, error) {
	provider.calls++
	if provider.calls == 1 {
		return 0, errBrowserUnavailable
	}
	if err := os.WriteFile(path, provider.data, 0600); err != nil {
		return 0, err
	}
	if progress != nil {
		progress(int64(len(provider.data)))
	}
	return int64(len(provider.data)), nil
}

func (*retryBrowserProvider) Close() error { return nil }

type readyLimitBrowserProvider struct{ calls int }

func (provider *readyLimitBrowserProvider) CaptureTrack(_ context.Context, _ string, _ *youtube.Format, path string, _ int64, _ func(int64)) (int64, error) {
	provider.calls++
	if err := os.WriteFile(path, []byte("incomplete browser bytes"), 0600); err != nil {
		return 0, err
	}
	return 0, errSABRReadyLimit
}

func (*readyLimitBrowserProvider) Close() error { return nil }

func TestAdaptiveRangesFallsBackAfterSABRReadyLimit(t *testing.T) {
	payload := []byte("verified range media")
	var requestedRange string
	serverHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestedRange = r.Header.Get("Range")
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(payload)-1, len(payload)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(payload)
	}))
	defer serverHTTP.Close()

	s := newPersistenceTestServer(t)
	job := &jobState{Job: Job{ID: "job-sabr-ready-limit", URL: testVideo, Kind: "video", Quality: "best", Status: "queued", CreatedAt: time.Now().UTC().Format(time.RFC3339Nano)}}
	if err := s.store.saveJob(job); err != nil {
		t.Fatal(err)
	}
	provider := &readyLimitBrowserProvider{}
	video := &youtube.Video{ID: "ready-limit-video"}
	format := &youtube.Format{ItagNo: 137, URL: serverHTTP.URL, MimeType: "video/mp4", ContentLength: int64(len(payload))}
	path := filepath.Join(t.TempDir(), "video.part")
	s.rangeHTTPClient = serverHTTP.Client()
	size, browserUsed, err := s.downloadAdaptiveRanges(context.Background(), job, nil, video, format, path, "video", 1, int64(len(payload)), nil, provider)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if provider.calls != 2 || browserUsed || size != int64(len(payload)) || requestedRange != fmt.Sprintf("bytes=0-%d", len(payload)-1) || !bytes.Equal(got, payload) {
		t.Fatalf("SABR ready-limit fallback calls=%d browser=%t size=%d range=%q data=%q", provider.calls, browserUsed, size, requestedRange, got)
	}
}

func TestAdaptiveRangesRetriesBrowserCapture(t *testing.T) {
	path := filepath.Join(t.TempDir(), "video.part")
	provider := &retryBrowserProvider{data: []byte("verified adaptive media")}
	format := &youtube.Format{ItagNo: 315, ContentLength: int64(len(provider.data))}
	video := &youtube.Video{ID: "JapSnYBq3U8"}
	s := &server{}
	size, browserUsed, err := s.downloadAdaptiveRanges(context.Background(), &jobState{}, nil, video, format, path, "video", 1, 2048, nil, provider)
	if err != nil {
		t.Fatal(err)
	}
	if provider.calls != 2 || !browserUsed || size != int64(len(provider.data)) {
		t.Fatalf("browser retry calls=%d used=%t size=%d", provider.calls, browserUsed, size)
	}
}

type freshLeaseBrowserProvider struct {
	readyLimitBrowserProvider
	next    browserMediaProvider
	reopens int
}

func (p *freshLeaseBrowserProvider) Reopen(context.Context) (browserMediaProvider, error) {
	p.reopens++
	return p.next, nil
}

type trackedRetryBrowserProvider struct {
	retryBrowserProvider
	closed bool
}

func (p *trackedRetryBrowserProvider) Close() error { p.closed = true; return nil }

func TestAdaptiveRangesRetriesWithFreshBrowserLease(t *testing.T) {
	payload := []byte("complete media from replacement tab")
	fresh := &trackedRetryBrowserProvider{retryBrowserProvider: retryBrowserProvider{calls: 1, data: payload}}
	broken := &freshLeaseBrowserProvider{next: fresh}
	path := filepath.Join(t.TempDir(), "video.part")
	format := &youtube.Format{ItagNo: 137, ContentLength: int64(len(payload))}
	s := &server{}
	size, used, err := s.downloadAdaptiveRanges(context.Background(), &jobState{}, nil, &youtube.Video{ID: "test-video"}, format, path, "video", 1, 2048, nil, broken)
	if err != nil || !used || size != int64(len(payload)) {
		t.Fatalf("fresh-tab retry: size=%d browser=%t error=%v", size, used, err)
	}
	if broken.calls != 1 || broken.reopens != 1 || !fresh.closed {
		t.Fatalf("broken tab reused or replacement leaked: oldCalls=%d reopens=%d closed=%t", broken.calls, broken.reopens, fresh.closed)
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("incomplete bytes survived browser retry: %q, error=%v", got, err)
	}
}

func TestAdaptiveBrowserRetriesTransientAcquisition(t *testing.T) {
	calls := 0
	ready := &retryBrowserProvider{}
	s := &server{browserFactory: func(context.Context) (browserMediaProvider, error) {
		calls++
		if calls == 1 {
			return nil, errBrowserUnavailable
		}
		return ready, nil
	}}
	if provider := s.acquireAdaptiveBrowser(context.Background()); provider != ready || calls != 2 {
		t.Fatalf("browser startup retry returned %T after %d attempts", provider, calls)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if s.acquireAdaptiveBrowser(ctx) != nil || calls != 2 {
		t.Fatal("cancelled acquisition launched another browser")
	}
}

func TestAdaptiveRangesResumeValidatedNativeCheckpoint(t *testing.T) {
	payload := []byte("resumable-native-media")
	var requestedRange string
	serverHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestedRange = r.Header.Get("Range")
		start, end := int64(0), int64(0)
		if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); err != nil {
			t.Errorf("invalid Range header: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.URL.Query().Has("range") {
			t.Errorf("duplicate range query = %q", r.URL.Query().Get("range"))
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(payload)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(payload[start : end+1])
	}))
	defer serverHTTP.Close()

	s := newPersistenceTestServer(t)
	job := &jobState{Job: Job{ID: "job-resume", URL: testVideo, Kind: "video", Quality: "best", Status: "queued", CreatedAt: time.Now().UTC().Format(time.RFC3339Nano)}}
	if err := s.store.saveJob(job); err != nil {
		t.Fatal(err)
	}
	video := &youtube.Video{ID: "resume-video"}
	format := &youtube.Format{ItagNo: 18, URL: serverHTTP.URL, MimeType: "video/mp4", ContentLength: int64(len(payload))}
	path := filepath.Join(t.TempDir(), "video.part")
	const prefix = 8
	if err := os.WriteFile(path, payload[:prefix], 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.saveDownloadPart(job, video.ID, 1, "video", path, "native-range", format, prefix); err != nil {
		t.Fatal(err)
	}
	s.rangeHTTPClient = serverHTTP.Client()
	size, browserUsed, err := s.downloadAdaptiveRanges(context.Background(), job, nil, video, format, path, "video", 1, int64(len(payload)), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if browserUsed || size != int64(len(payload)) || requestedRange != fmt.Sprintf("bytes=%d-%d", prefix, len(payload)-1) {
		t.Fatalf("resume usedBrowser=%t size=%d range=%q", browserUsed, size, requestedRange)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("resumed bytes = %q, want %q", got, payload)
	}
	checkpoint, err := s.store.loadPart(job.ID, 1, "video")
	if err != nil || checkpoint.CompletedBytes != int64(len(payload)) {
		t.Fatalf("completed checkpoint = %+v, error = %v", checkpoint, err)
	}
}

func TestAdaptiveRangesDiscardBrowserPartBeforeNativeResume(t *testing.T) {
	payload := []byte("native-range-complete")
	var requestedRange string
	serverHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestedRange = r.Header.Get("Range")
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(payload)-1, len(payload)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(payload)
	}))
	defer serverHTTP.Close()

	s := newPersistenceTestServer(t)
	job := &jobState{Job: Job{ID: "job-browser-part", URL: testVideo, Kind: "video", Quality: "best", Status: "queued", CreatedAt: time.Now().UTC().Format(time.RFC3339Nano)}}
	if err := s.store.saveJob(job); err != nil {
		t.Fatal(err)
	}
	video := &youtube.Video{ID: "browser-video"}
	format := &youtube.Format{ItagNo: 137, URL: serverHTTP.URL, MimeType: "video/mp4", ContentLength: int64(len(payload))}
	path := filepath.Join(t.TempDir(), "video.part")
	if err := os.WriteFile(path, []byte("browser-sabr-prefix"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.saveDownloadPart(job, video.ID, 1, "video", path, "browser-sabr", format, 0); err != nil {
		t.Fatal(err)
	}
	s.rangeHTTPClient = serverHTTP.Client()
	size, _, err := s.downloadAdaptiveRanges(context.Background(), job, nil, video, format, path, "video", 1, int64(len(payload)), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if size != int64(len(payload)) || requestedRange != fmt.Sprintf("bytes=0-%d", len(payload)-1) || !bytes.Equal(got, payload) {
		t.Fatalf("browser part mixed with native data: size=%d range=%q data=%q", size, requestedRange, got)
	}
}

func TestAdaptiveRangesDiscardCheckpointForDifferentSource(t *testing.T) {
	payload := []byte("current-source-representation")
	var requestedRange string
	serverHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestedRange = r.Header.Get("Range")
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(payload)-1, len(payload)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(payload)
	}))
	defer serverHTTP.Close()

	s := newPersistenceTestServer(t)
	job := &jobState{Job: Job{ID: "job-source-change", URL: testVideo, Kind: "video", Quality: "best", Status: "queued", CreatedAt: time.Now().UTC().Format(time.RFC3339Nano)}}
	if err := s.store.saveJob(job); err != nil {
		t.Fatal(err)
	}
	video := &youtube.Video{ID: "changed-video"}
	format := &youtube.Format{ItagNo: 137, URL: serverHTTP.URL, MimeType: "video/mp4", ContentLength: int64(len(payload))}
	path := filepath.Join(t.TempDir(), "video.part")
	if err := os.WriteFile(path, []byte("stale-prefix"), 0600); err != nil {
		t.Fatal(err)
	}
	checkpoint := downloadPart{Path: path, CompletedBytes: int64(len("stale-prefix")), ExpectedBytes: int64(len(payload)), Itag: format.ItagNo, SourceFingerprint: "different-source", Method: "native-range"}
	if err := s.store.savePart(job.ID, 1, "video", checkpoint); err != nil {
		t.Fatal(err)
	}
	s.rangeHTTPClient = serverHTTP.Client()
	size, _, err := s.downloadAdaptiveRanges(context.Background(), job, nil, video, format, path, "video", 1, int64(len(payload)), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if size != int64(len(payload)) || requestedRange != fmt.Sprintf("bytes=0-%d", len(payload)-1) || !bytes.Equal(got, payload) {
		t.Fatalf("mismatched source was appended: size=%d range=%q data=%q", size, requestedRange, got)
	}
}

func TestUnlimitedPlaylistAndEOF(t *testing.T) {
	s := testServer(t, fixtureClient(2), nil)
	j := waitTerminal(t, s, createJob(t, s, testPlaylist).ID)
	if j.Status != "completed" || j.CompletedCount != 2 || j.Error != "" {
		t.Fatalf("playlist did not complete: %+v", j)
	}
	assertFinalFiles(t, s, j)
	for _, data := range []string{"1234", "12345", ""} {
		var disk bytes.Buffer
		written, err := copyStream(context.Background(), &disk, strings.NewReader(data), 4, 0, func(int64) {})
		if disk.Len() > 4 || written > 4 {
			t.Fatal("copy wrote bytes beyond its hard budget")
		}
		if (len(data) == 4) != (err == nil) {
			t.Fatalf("EOF/limit handling: %q %v", data, err)
		}
	}
	fake := fixtureClient(1)
	fake.videoFn = func(_ context.Context, id string) (*youtube.Video, error) {
		v := fixtureVideo(id)
		v.Formats[0].ContentLength = 0
		return v, nil
	}
	fake.streamFn = func(context.Context, *youtube.Video, *youtube.Format) (io.ReadCloser, int64, error) {
		return io.NopCloser(strings.NewReader(fixtureData)), 0, nil
	}
	s2 := testServer(t, fake, nil)
	failed := waitTerminal(t, s2, createJob(t, s2, testVideo).ID)
	if failed.Status != "completed" || failed.CompletedCount != 1 {
		t.Fatalf("unknown-length download did not complete: %+v", failed)
	}
	assertFinalFiles(t, s2, failed)
}

func TestIdleDeadlineReaderReturnsRetryableReadError(t *testing.T) {
	reader, _ := io.Pipe()
	started := time.Now()
	var output bytes.Buffer
	_, err := copyStream(context.Background(), &output, idleDeadlineReader{
		reader: reader, timeout: 25 * time.Millisecond, onIdle: func() { _ = reader.Close() },
	}, 1024, 0, func(int64) {})
	if !errors.Is(err, errRead) {
		t.Fatalf("stalled stream error = %v, want errRead", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("idle read took %s, want under 1s", elapsed)
	}
}

func TestIdleDeadlineReaderPreservesParentCancellation(t *testing.T) {
	reader, _ := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	stopClose := context.AfterFunc(ctx, func() { _ = reader.CloseWithError(ctx.Err()) })
	defer stopClose()
	defer cancel()
	time.AfterFunc(25*time.Millisecond, cancel)
	_, err := copyStream(ctx, io.Discard, idleDeadlineReader{
		reader: reader, timeout: time.Second, onIdle: func() { _ = reader.Close() },
	}, 1024, 0, func(int64) {})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled read error = %v, want context.Canceled", err)
	}
}

func TestItemTransferTimeoutScalesForLargeAndLongMedia(t *testing.T) {
	if got := itemTransferTimeout(&youtube.Video{}, 1, 0); got != minimumItemTimeout {
		t.Fatalf("minimum item timeout = %s, want %s", got, minimumItemTimeout)
	}
	large := &youtube.Video{Duration: 2 * time.Hour}
	if got := itemTransferTimeout(large, 1<<30, 512*1024); got < 8*time.Hour {
		t.Fatalf("large long-form item timeout = %s, want at least 8h", got)
	}
	throttled := itemTransferTimeout(&youtube.Video{}, 1<<30, 128*1024)
	unlimited := itemTransferTimeout(&youtube.Video{}, 1<<30, 0)
	if throttled <= unlimited {
		t.Fatalf("throttled item timeout = %s, unlimited = %s; want longer allowance", throttled, unlimited)
	}
	if got := itemTransferTimeout(&youtube.Video{}, 1<<62, 1); got != maximumItemTimeout {
		t.Fatalf("bounded item timeout = %s, want %s", got, maximumItemTimeout)
	}
}

func TestAdaptiveRangeRetryDelayIsExponentialAndBounded(t *testing.T) {
	for retry := 1; retry <= 3; retry++ {
		base := 250 * time.Millisecond * time.Duration(1<<(retry-1))
		got := adaptiveRangeRetryDelay(retry)
		if got < base || got >= 2*base {
			t.Fatalf("retry %d delay = %s, want in [%s, %s)", retry, got, base, 2*base)
		}
	}
}

func TestNewJobContextMakesOverallTimeoutOptional(t *testing.T) {
	ctx, cancel := newJobContext(context.Background(), 0)
	defer cancel()
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		t.Fatal("job context has an overall deadline when JOB_TIMEOUT is disabled")
	}

	ctx, cancel = newJobContext(context.Background(), time.Second)
	defer cancel()
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		t.Fatal("job context omitted the configured overall cap")
	}
}

func TestItemDeadlineErrorPreservesCancellation(t *testing.T) {
	parent, cancelParent := context.WithCancel(context.Background())
	item, cancelItem := context.WithDeadline(parent, time.Now().Add(-time.Second))
	defer cancelItem()
	if got := itemDeadlineError(parent, item, context.DeadlineExceeded); !errors.Is(got, errItemTimeout) {
		t.Fatalf("item deadline error = %v, want errItemTimeout", got)
	}
	cancelParent()
	if got := itemDeadlineError(parent, item, context.DeadlineExceeded); !errors.Is(got, context.Canceled) {
		t.Fatalf("parent cancellation error = %v, want context.Canceled", got)
	}
}

func TestOptionalJobTimeoutConfig(t *testing.T) {
	for _, key := range []string{"ADDR", "API_TOKEN", "ALLOWED_HOSTS", "ALLOWED_ORIGINS", "MAX_JOBS", "MAX_JOB_BYTES", "JOB_TIMEOUT", "RETENTION", "DOWNLOAD_SLOTS"} {
		t.Setenv(key, "")
	}
	for _, entry := range []struct {
		value   string
		want    time.Duration
		wantErr bool
	}{
		{value: "", want: 0},
		{value: "none", want: 0},
		{value: "0", want: 0},
		{value: "2h", want: 2 * time.Hour},
		{value: "500ms", wantErr: true},
		{value: "-1h", wantErr: true},
		{value: "invalid", wantErr: true},
	} {
		t.Setenv("JOB_TIMEOUT", entry.value)
		config, err := loadConfig()
		if entry.wantErr {
			if err == nil {
				t.Fatalf("JOB_TIMEOUT=%q accepted", entry.value)
			}
		} else if err != nil || config.timeout != entry.want {
			t.Fatalf("JOB_TIMEOUT=%q parsed as %s, error=%v; want %s", entry.value, config.timeout, err, entry.want)
		}
	}
}

func TestDownloadSlotsEnvironmentOverride(t *testing.T) {
	for _, key := range []string{"ADDR", "API_TOKEN", "ALLOWED_HOSTS", "ALLOWED_ORIGINS", "MAX_JOBS", "MAX_JOB_BYTES", "JOB_TIMEOUT", "RETENTION", "DOWNLOAD_SLOTS"} {
		t.Setenv(key, "")
	}
	defaults, err := loadConfig()
	if err != nil || defaults.downloadSlots != 4 || defaults.downloadSlotsEnv {
		t.Fatalf("download slot defaults = %d/%v, err=%v", defaults.downloadSlots, defaults.downloadSlotsEnv, err)
	}
	for _, entry := range []struct {
		value   string
		want    int
		wantErr bool
	}{{"1", 1, false}, {"16", 16, false}, {"0", 0, true}, {"17", 0, true}, {"invalid", 0, true}} {
		t.Setenv("DOWNLOAD_SLOTS", entry.value)
		config, err := loadConfig()
		if entry.wantErr {
			if err == nil {
				t.Fatalf("DOWNLOAD_SLOTS=%q accepted", entry.value)
			}
			continue
		}
		if err != nil || config.downloadSlots != entry.want || !config.downloadSlotsEnv {
			t.Fatalf("DOWNLOAD_SLOTS=%q parsed as %d/%v, error=%v; want %d/environment", entry.value, config.downloadSlots, config.downloadSlotsEnv, err, entry.want)
		}
	}
}

func TestCancellationQueueAndTimeout(t *testing.T) {
	stream := &blockedStream{closed: make(chan struct{}), entered: make(chan struct{}), prefix: []byte("partial")}
	fake := fixtureClient(2)
	var streamCalls int
	fake.streamFn = func(_ context.Context, v *youtube.Video, _ *youtube.Format) (io.ReadCloser, int64, error) {
		streamCalls++
		if streamCalls == 2 {
			return stream, int64(len(fixtureData)), nil
		}
		return io.NopCloser(strings.NewReader(fixtureData)), int64(len(fixtureData)), nil
	}
	s := testServer(t, fake, func(c *config) { c.maxJobs, c.timeout = 2, 0 })
	waitScenarioState := func(id string, accept func(Job) bool) Job {
		return waitJobFor(t, s, id, 90*time.Second, accept)
	}
	if response := request(s, "PUT", "/api/settings", `{"defaultQuality":"best","maxConcurrentDownloads":1}`, nil); response.Code != 200 {
		t.Fatalf("limit concurrent downloads for cancellation fixture: %d %s", response.Code, response.Body.String())
	}
	first := createJob(t, s, testPlaylist)
	select {
	case <-stream.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("fixture stream did not enter blocked read")
	}
	waitScenarioState(first.ID, func(j Job) bool {
		return j.CompletedCount == 1 && j.Progress != nil && *j.Progress > 0 && *j.Progress < 100
	})
	second := createJob(t, s, testPlaylist)
	if second.Status != "queued" || request(s, "POST", "/api/jobs/"+first.ID+"/ticket", `{}`, nil).Code != 409 {
		t.Fatal("queue or terminal-file guard failed")
	}
	body := `{"url":"` + testVideo + `","quality":"best","rightsConfirmed":true}`
	if request(s, "POST", "/api/jobs", body, nil).Code != 429 {
		t.Fatal("job bound not enforced")
	}
	var listed struct{ Jobs []Job }
	_ = json.Unmarshal(request(s, "GET", "/api/jobs", "", nil).Body.Bytes(), &listed)
	if len(listed.Jobs) != 2 || listed.Jobs[0].ID != second.ID {
		t.Fatal("job ordering changed")
	}
	request(s, "POST", "/api/jobs/"+second.ID+"/cancel", "", nil)
	if waitScenarioState(second.ID, func(j Job) bool { return terminal(j.Status) }).Status != "cancelled" {
		t.Fatal("queued cancellation failed")
	}
	request(s, "POST", "/api/jobs/"+first.ID+"/cancel", "", nil)
	j := waitScenarioState(first.ID, func(j Job) bool { return terminal(j.Status) })
	if j.Status != "cancelled" || j.CompletedCount != 1 {
		t.Fatalf("stream cancellation lost finalized output: %+v", j)
	}
	select {
	case <-stream.closed:
	default:
		t.Fatal("context cancellation did not close the native stream")
	}
	assertFinalFiles(t, s, j)
	ticketPath(t, s, first.ID, `{}`)
	stalled := fixtureClient(1)
	stalled.videoFn = func(ctx context.Context, _ string) (*youtube.Video, error) { <-ctx.Done(); return nil, ctx.Err() }
	short := testServer(t, stalled, func(c *config) { c.timeout = 30 * time.Millisecond })
	timed := waitJobFor(t, short, createJob(t, short, testVideo).ID, 45*time.Second, func(j Job) bool { return terminal(j.Status) })
	if timed.Status != "failed" || !strings.Contains(timed.Error, "timeout") {
		t.Fatal("native metadata timeout was not honored")
	}
}

func TestSymlinksAndBindConfiguration(t *testing.T) {
	s := testServer(t, fixtureClient(1), nil)
	target := filepath.Join(s.cfg.root, "target")
	if err := os.WriteFile(target, []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	name := "000001-dQw4w9WgXcQ.mp4"
	if err := os.Symlink(target, filepath.Join(s.cfg.root, name)); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("skipping symlink check on Windows: %v", err)
		} else {
			t.Fatal(err)
		}
	} else {
		if f, err := openFinal(s.cfg.root, name); err == nil {
			_ = f.Close()
			t.Fatal("symlink opened as media")
		}
	}
	for _, key := range []string{"ADDR", "API_TOKEN", "ALLOWED_HOSTS", "ALLOWED_ORIGINS", "MAX_JOBS", "MAX_JOB_BYTES", "JOB_TIMEOUT", "RETENTION", "DOWNLOAD_SLOTS"} {
		t.Setenv(key, "")
	}
	c, err := loadConfig()
	if err != nil || !c.hosts["127.0.0.1:8080"] {
		t.Fatal("loopback defaults changed")
	}
	t.Setenv("ADDR", "0.0.0.0:8080")
	if _, err := loadConfig(); err == nil {
		t.Fatal("public bind accepted without authentication")
	}
	t.Setenv("API_TOKEN", strings.Repeat("a", 32))
	if _, err := loadConfig(); err == nil {
		t.Fatal("public bind accepted without explicit hosts")
	}
	t.Setenv("ALLOWED_HOSTS", "api.example.invalid")
	if _, err := loadConfig(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ALLOWED_ORIGINS", "*")
	if _, err := loadConfig(); err == nil {
		t.Fatal("wildcard browser origin accepted")
	}
}
