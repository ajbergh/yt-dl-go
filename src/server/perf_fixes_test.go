package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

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
