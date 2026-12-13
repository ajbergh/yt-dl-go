package youtube

import (
	"context"
	"net/url"
	"strings"
	"testing"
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
