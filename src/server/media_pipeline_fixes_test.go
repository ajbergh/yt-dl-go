package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/at-wat/ebml-go"
	"github.com/at-wat/ebml-go/webm"
	"github.com/kkdai/youtube/v2"
	mp3 "github.com/tphakala/go-mp3"
)

func TestMP3PreviewCacheReusesWAVAndRejectsInvalidRangesBeforeDecode(t *testing.T) {
	fixture := previewMP3Fixture(t)
	root := t.TempDir()
	sourceDir := t.TempDir()
	sourcePath := filepath.Join(sourceDir, "song.mp3")
	if err := os.WriteFile(sourcePath, fixture, 0600); err != nil {
		t.Fatal(err)
	}
	s := &server{cfg: config{root: root}}
	serve := func(rangeHeader string) *httptest.ResponseRecorder {
		t.Helper()
		source, err := os.Open(sourcePath)
		if err != nil {
			t.Fatal(err)
		}
		defer source.Close()
		request := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/preview", nil)
		if rangeHeader != "" {
			request.Header.Set("Range", rangeHeader)
		}
		response := httptest.NewRecorder()
		s.serveMP3Preview(response, request, source, "song.mp3")
		return response
	}
	first := serve("")
	if first.Code != http.StatusOK || first.Header().Get("Content-Type") != "audio/wav" || !bytes.HasPrefix(first.Body.Bytes(), []byte("RIFF")) {
		t.Fatalf("first preview: %d %s", first.Code, first.Body.String())
	}
	cached, err := filepath.Glob(filepath.Join(root, ".audio-preview-*.wav"))
	if err != nil || len(cached) != 1 {
		t.Fatalf("cached preview files = %v, err=%v", cached, err)
	}
	// Mark the cached WAV at the same size: a second range request must reuse it
	// without decoding again or touching the source.
	info, err := os.Stat(cached[0])
	if err != nil {
		t.Fatal(err)
	}
	marker := bytes.Repeat([]byte("M"), int(info.Size()))
	copy(marker, []byte("TEST"))
	if err := os.WriteFile(cached[0], marker, 0600); err != nil {
		t.Fatal(err)
	}
	ranged := serve("bytes=0-3")
	if ranged.Code != http.StatusPartialContent || ranged.Body.String() != "TEST" {
		t.Fatalf("cached preview range: %d %q", ranged.Code, ranged.Body.String())
	}
	if remaining, _ := filepath.Glob(filepath.Join(root, ".audio-preview-*.wav")); len(remaining) != 1 {
		t.Fatalf("cached preview range decoded again: %v", remaining)
	}
	for _, header := range []string{"bytes=0-3,", "bytes= 0 - 3 ", "bytes=0-3,, "} {
		response := serve(header)
		if response.Code != http.StatusPartialContent || response.Body.String() != "TEST" {
			t.Fatalf("ServeContent-compatible range %q: %d %q", header, response.Code, response.Body.String())
		}
	}
	for _, header := range []string{"bytes=0-1,4-5", "bytes=3-1", "bytes=0-1 extra"} {
		response := serve(header)
		if response.Code != http.StatusRequestedRangeNotSatisfiable {
			t.Fatalf("invalid range %q accepted: %d", header, response.Code)
		}
	}
	outOfBounds := serve("bytes=999999999-")
	if outOfBounds.Code != http.StatusRequestedRangeNotSatisfiable || !strings.HasPrefix(outOfBounds.Header().Get("Content-Range"), "bytes */") {
		t.Fatalf("out-of-bounds range: %d %q", outOfBounds.Code, outOfBounds.Header().Get("Content-Range"))
	}
	// A syntactically invalid range on an uncached source must not start a decode.
	invalidRoot := t.TempDir()
	invalid := &server{cfg: config{root: invalidRoot}}
	invalidSource, err := os.Open(sourcePath)
	if err != nil {
		t.Fatal(err)
	}
	defer invalidSource.Close()
	request := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/preview", nil)
	request.Header.Set("Range", "bytes=0-1,4-5")
	response := httptest.NewRecorder()
	invalid.serveMP3Preview(response, request, invalidSource, "song.mp3")
	if response.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("invalid multiple range = %d", response.Code)
	}
	if files, _ := filepath.Glob(filepath.Join(invalidRoot, ".audio-preview-*")); len(files) != 0 {
		t.Fatalf("invalid range triggered decode: %v", files)
	}
	// Stale spool cleanup.
	stale := filepath.Join(root, ".audio-preview-stale.wav")
	if err := os.WriteFile(stale, []byte("stale"), 0600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	cleanupStaleMP3Previews(root, time.Minute)
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale preview retained: %v", err)
	}
	cleanupStaleMP3Previews(root, 0)
	if remaining, _ := filepath.Glob(filepath.Join(root, ".audio-preview-*.wav")); len(remaining) != 0 {
		t.Fatalf("preview cache cleanup retained files: %v", remaining)
	}
}

func TestMP3PreviewConcurrentRangeRequestsShareOneSpool(t *testing.T) {
	fixture := previewMP3Fixture(t)
	root := t.TempDir()
	sourcePath := filepath.Join(t.TempDir(), "song.mp3")
	if err := os.WriteFile(sourcePath, fixture, 0600); err != nil {
		t.Fatal(err)
	}
	s := &server{cfg: config{root: root}}
	var wg sync.WaitGroup
	responses := make([]*httptest.ResponseRecorder, 2)
	for index := range responses {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			source, err := os.Open(sourcePath)
			if err != nil {
				t.Error(err)
				return
			}
			defer source.Close()
			request := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/preview", nil)
			request.Header.Set("Range", "bytes=0-43")
			response := httptest.NewRecorder()
			s.serveMP3Preview(response, request, source, "song.mp3")
			responses[index] = response
		}(index)
	}
	wg.Wait()
	for index, response := range responses {
		if response == nil || response.Code != http.StatusPartialContent || !bytes.HasPrefix(response.Body.Bytes(), []byte("RIFF")) {
			t.Fatalf("concurrent response %d: %+v", index, response)
		}
	}
	if files, _ := filepath.Glob(filepath.Join(root, ".audio-preview-*.wav")); len(files) != 1 {
		t.Fatalf("concurrent previews created %d spools", len(files))
	}
	cleanupStaleMP3Previews(root, 0)
}

func largePreviewMP3Fixture(t *testing.T, frames int) []byte {
	t.Helper()
	encoder, err := mp3.NewEncoder(mp3.EncoderConfig{SampleRate: 44100, Channels: 2, Bitrate: 192000})
	if err != nil {
		t.Fatal(err)
	}
	var encoded []byte
	channels := [][]float32{make([]float32, mp3.FrameSize), make([]float32, mp3.FrameSize)}
	for frame := 0; frame < frames; frame++ {
		encoded, err = encoder.EncodeFrame(encoded, channels)
		if err != nil {
			t.Fatal(err)
		}
	}
	encoded, err = encoder.EncodeFrame(encoded, nil)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func TestMP3PreviewCanceledFlightRemovedImmediately(t *testing.T) {
	c := &mp3PreviewCacheState{entries: make(map[string]*mp3PreviewEntry), flights: make(map[string]*mp3PreviewFlight)}
	canceled := false
	flight := &mp3PreviewFlight{key: "canceled-key", done: make(chan struct{}), waiters: 1, cancel: func() { canceled = true }}
	c.flights[flight.key] = flight
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := waitMP3PreviewFlight(ctx, c, flight); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled waiter error = %v, want context.Canceled", err)
	}
	if !canceled {
		t.Fatal("canceled flight did not cancel its decode context")
	}
	if c.flights[flight.key] != nil {
		t.Fatal("canceled flight remained joinable by the next preview request")
	}
}

func TestMP3PreviewImmediateReopenAfterCanceledDecode(t *testing.T) {
	root := t.TempDir()
	sourcePath := filepath.Join(t.TempDir(), "long.mp3")
	if err := os.WriteFile(sourcePath, largePreviewMP3Fixture(t, 6000), 0600); err != nil {
		t.Fatal(err)
	}
	identitySource, err := os.Open(sourcePath)
	if err != nil {
		t.Fatal(err)
	}
	key, _, ok := previewSourceIdentity(root, identitySource)
	_ = identitySource.Close()
	if !ok {
		t.Fatal("source identity unavailable")
	}
	s := &server{cfg: config{root: root}}
	firstCtx, cancelFirst := context.WithCancel(context.Background())
	firstDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		source, err := os.Open(sourcePath)
		if err != nil {
			firstDone <- nil
			return
		}
		defer source.Close()
		request := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/preview", nil).WithContext(firstCtx)
		response := httptest.NewRecorder()
		s.serveMP3Preview(response, request, source, "long.mp3")
		firstDone <- response
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		mp3PreviewCache.mu.Lock()
		active := mp3PreviewCache.flights[key] != nil
		mp3PreviewCache.mu.Unlock()
		if active {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("preview decode flight never started")
		}
		time.Sleep(time.Millisecond)
	}
	cancelFirst()
	select {
	case <-firstDone:
	case <-time.After(5 * time.Second):
		t.Fatal("canceled preview request did not return")
	}
	mp3PreviewCache.mu.Lock()
	stillJoinable := mp3PreviewCache.flights[key] != nil
	mp3PreviewCache.mu.Unlock()
	if stillJoinable {
		t.Fatal("canceled flight remained in cache immediately after request close")
	}
	// Reopen immediately; it must decode fresh instead of joining the canceled flight.
	source, err := os.Open(sourcePath)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/preview", nil)
	response := httptest.NewRecorder()
	s.serveMP3Preview(response, request, source, "long.mp3")
	_ = source.Close()
	if response.Code != http.StatusOK || !bytes.HasPrefix(response.Body.Bytes(), []byte("RIFF")) {
		t.Fatalf("immediate reopened preview = %d %q", response.Code, response.Body.String())
	}
	cleanupStaleMP3Previews(root, 0)
}

func testWebMElement(id []byte, payload []byte) []byte {
	size, err := encodeEBMLSize(uint64(len(payload)))
	if err != nil {
		panic(err)
	}
	out := make([]byte, 0, len(id)+len(size)+len(payload))
	out = append(out, id...)
	out = append(out, size...)
	out = append(out, payload...)
	return out
}

func buildMinimalWebMForTest(t *testing.T, segmentWidth int, cuesElement, padding, clusterPayload []byte) []byte {
	t.Helper()
	ebmlHeader := testWebMElement(ebml.ElementEBML.Bytes(), nil)
	cluster := testWebMElement(ebml.ElementCluster.Bytes(), clusterPayload)
	segmentPayload := append([]byte(nil), cuesElement...)
	segmentPayload = append(segmentPayload, padding...)
	segmentPayload = append(segmentPayload, cluster...)
	size, err := encodeEBMLSizeWidth(uint64(len(segmentPayload)), segmentWidth)
	if err != nil {
		t.Fatalf("segment size width %d for %d bytes: %v", segmentWidth, len(segmentPayload), err)
	}
	out := append([]byte(nil), ebmlHeader...)
	out = append(out, ebml.ElementSegment.Bytes()...)
	out = append(out, size...)
	out = append(out, segmentPayload...)
	return out
}

func TestWebMRewritePreservesZeroCueRegion(t *testing.T) {
	original := buildMinimalWebMForTest(t, 1, testWebMElement(ebml.ElementCues.Bytes(), nil), testWebMElement(ebml.ElementVoid.Bytes(), make([]byte, 16)), bytes.Repeat([]byte{0xAB}, 20))
	directory := t.TempDir()
	path := filepath.Join(directory, "zero-cues.webm")
	if err := os.WriteFile(path, original, 0600); err != nil {
		t.Fatal(err)
	}
	metadata := containerTagMetadata{Title: "Zero Cues"}
	encodedMetadata, err := makeWebMMetadataBox(metadata)
	if err != nil || len(encodedMetadata) == 0 {
		t.Fatalf("metadata box: %v", err)
	}
	oldFile, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	oldLayout, err := readWebMLayoutDetail(oldFile, int64(len(original)))
	_ = oldFile.Close()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rewriteWebMContainerFile(context.Background(), path, metadata, int64(len(original)+len(encodedMetadata)+16)); err != nil {
		t.Fatal(err)
	}
	updated, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(updated) != len(original)+len(encodedMetadata) {
		t.Fatalf("zero-cue rewrite size = %d, want %d", len(updated), len(original)+len(encodedMetadata))
	}
	updatedFile, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	layout, err := readWebMLayoutDetail(updatedFile, int64(len(updated)))
	_ = updatedFile.Close()
	if err != nil {
		t.Fatal(err)
	}
	if layout.cuesEnd-layout.cuesStart != oldLayout.cuesEnd-oldLayout.cuesStart {
		t.Fatalf("cues region changed size: %d -> %d", oldLayout.cuesEnd-oldLayout.cuesStart, layout.cuesEnd-layout.cuesStart)
	}
	if layout.clusterStart != oldLayout.clusterStart+int64(len(encodedMetadata)) {
		t.Fatalf("cluster moved to %d, want %d", layout.clusterStart, oldLayout.clusterStart+int64(len(encodedMetadata)))
	}
	if !bytes.Equal(updated[layout.clusterStart:], original[oldLayout.clusterStart:]) {
		t.Fatal("cluster data changed in zero-cue rewrite")
	}
	if layout.segmentSize != oldLayout.segmentSize+uint64(len(encodedMetadata)) {
		t.Fatalf("segment size = %d, want %d", layout.segmentSize, oldLayout.segmentSize+uint64(len(encodedMetadata)))
	}
}

func TestWebMRewriteHandlesSegmentSizeVINTWidthChange(t *testing.T) {
	padding := testWebMElement(ebml.ElementVoid.Bytes(), make([]byte, 24))
	var cuesElement []byte
	position := uint64(0)
	for iteration := 0; iteration < 5; iteration++ {
		var err error
		cuesElement, err = marshalWebMCues(webm.Cues{CuePoint: []webm.CuePoint{{
			CueTime: 0,
			CueTrackPositions: []webm.CueTrackPosition{{
				CueTrack: 1, CueClusterPosition: position,
			}},
		}}})
		if err != nil {
			t.Fatal(err)
		}
		next := uint64(len(cuesElement) + len(padding))
		if next == position {
			break
		}
		position = next
	}
	clusterPayload := bytes.Repeat([]byte{0x5A}, 16)
	original := buildMinimalWebMForTest(t, 1, cuesElement, padding, clusterPayload)
	directory := t.TempDir()
	path := filepath.Join(directory, "vint-width.webm")
	if err := os.WriteFile(path, original, 0600); err != nil {
		t.Fatal(err)
	}
	metadata := containerTagMetadata{Title: strings.Repeat("VINT width change title ", 16)}
	encodedMetadata, err := makeWebMMetadataBox(metadata)
	if err != nil || len(encodedMetadata) == 0 {
		t.Fatalf("metadata box: %v", err)
	}
	oldFile, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	oldLayout, err := readWebMLayoutDetail(oldFile, int64(len(original)))
	_ = oldFile.Close()
	if err != nil {
		t.Fatal(err)
	}
	oldWidth := int(oldLayout.segmentDataStart - oldLayout.segmentStart - int64(len(ebml.ElementSegment.Bytes())))
	if oldWidth != 1 {
		t.Fatalf("fixture segment VINT width = %d, want 1", oldWidth)
	}
	if oldLayout.segmentSize+uint64(len(encodedMetadata)) <= 126 {
		t.Fatalf("fixture did not cross segment VINT boundary: old=%d shift=%d", oldLayout.segmentSize, len(encodedMetadata))
	}
	if _, err := rewriteWebMContainerFile(context.Background(), path, metadata, int64(len(original)+len(encodedMetadata)+16)); err != nil {
		t.Fatal(err)
	}
	updated, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	updatedFile, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	layout, err := readWebMLayoutDetail(updatedFile, int64(len(updated)))
	_ = updatedFile.Close()
	if err != nil {
		t.Fatal(err)
	}
	newWidth := int(layout.segmentDataStart - layout.segmentStart - int64(len(ebml.ElementSegment.Bytes())))
	if newWidth <= oldWidth {
		t.Fatalf("updated segment VINT width = %d, expected growth past %d", newWidth, oldWidth)
	}
	if layout.segmentSize != oldLayout.segmentSize+uint64(len(encodedMetadata)) {
		t.Fatalf("segment size = %d, want %d", layout.segmentSize, oldLayout.segmentSize+uint64(len(encodedMetadata)))
	}
	if !bytes.Equal(updated[layout.clusterStart:], original[oldLayout.clusterStart:]) {
		t.Fatal("cluster bytes changed across VINT width change")
	}
	var cueEnvelope struct {
		Cues webm.Cues `ebml:"Cues"`
	}
	if err := ebml.Unmarshal(bytes.NewReader(updated[layout.cuesStart:layout.cuesEnd]), &cueEnvelope); err != nil {
		t.Fatal(err)
	}
	if len(cueEnvelope.Cues.CuePoint) != 1 || len(cueEnvelope.Cues.CuePoint[0].CueTrackPositions) != 1 {
		t.Fatalf("unexpected cues: %+v", cueEnvelope.Cues)
	}
	cuePosition := cueEnvelope.Cues.CuePoint[0].CueTrackPositions[0].CueClusterPosition
	if layout.segmentDataStart+int64(cuePosition) != layout.clusterStart {
		t.Fatalf("cue position %d points to %d, want cluster at %d (segment data %d)", cuePosition, layout.segmentDataStart+int64(cuePosition), layout.clusterStart, layout.segmentDataStart)
	}
}

func TestSABRCheckpointSaveZeroRemovesFile(t *testing.T) {
	s := newPersistenceTestServer(t)
	j := &jobState{Job: Job{ID: "sabr-zero-checkpoint", URL: testVideo, Kind: "video", Quality: "best", Status: "downloading", CreatedAt: time.Now().UTC().Format(time.RFC3339Nano)}}
	if err := s.store.saveJob(j); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "track.part")
	if err := os.WriteFile(path, []byte("init"), 0600); err != nil {
		t.Fatal(err)
	}
	format := &youtube.Format{ItagNo: 140, ContentLength: 4}
	checkpoints := &jobSABRCheckpoints{server: s, job: j, videoID: "abcdefghijk", profile: "web", item: 1, parts: map[string]string{path: "audio"}}
	hash := sha256.Sum256([]byte("init"))
	state := sabrCheckpoint{
		VideoID: "abcdefghijk", Itag: 140, Duration: 1000, Bytes: 4,
		Segments: []sabrSavedSegment{{Sequence: -1, Start: 0, End: 4, Hash: hash}},
	}
	if err := checkpoints.Save(path, format, state); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("nonzero checkpoint missing file: %v", err)
	}
	if err := checkpoints.Save(path, format, sabrCheckpoint{Bytes: 0}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("zero-byte checkpoint left file on disk: %v", err)
	}
	if _, err := s.store.loadPart(j.ID, 1, "audio"); err == nil {
		t.Fatal("zero-byte checkpoint left persisted part row")
	}
}

func TestSABRCaptureResetWithCheckpointReopensPart(t *testing.T) {
	s := newPersistenceTestServer(t)
	j := &jobState{Job: Job{ID: "sabr-reset-checkpoint", URL: testVideo, Kind: "video", Quality: "best", Status: "downloading", CreatedAt: time.Now().UTC().Format(time.RFC3339Nano)}}
	if err := s.store.saveJob(j); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "track.webm")
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		t.Fatal(err)
	}
	format := &youtube.Format{ItagNo: 251, ContentLength: 100}
	checkpoints := &jobSABRCheckpoints{server: s, job: j, videoID: "abcdefghijk", profile: "web", item: 1, parts: map[string]string{path: "audio"}}
	capture := newSABRCapture(file, 251, 2000, 1024, nil)
	capture.expectedVideoID = "abcdefghijk"
	capture.saveCheckpoint = func(state sabrCheckpoint) error { return checkpoints.Save(path, format, state) }
	capture.resetCheckpoint = func() error { return checkpoints.Reset(path) }
	shortFormat := testProtoVarintField(nil, 1, 251)
	shortFormat = testProtoVarintField(shortFormat, 2, 999)
	shortInit := testProtoBytesField(nil, 1, []byte("abcdefghijk"))
	shortInit = testProtoBytesField(shortInit, 2, shortFormat)
	shortInit = testProtoVarintField(shortInit, 4, 1)
	short := testUMPPart(nil, umpPartFormatInitializationMetadata, shortInit)
	short = testSelectedSegment(short, 1, 251, true, 0, 0, []byte("short-init"), shortFormat)
	short = testSelectedSegment(short, 2, 251, false, 1, 100, []byte("short"), shortFormat)
	if err := capture.consume(short); err != nil {
		t.Fatal(err)
	}
	if capture.totalWritten != 0 || capture.formatVerified {
		t.Fatalf("short candidate was not reset: bytes=%d verified=%t", capture.totalWritten, capture.formatVerified)
	}
	formatBytes := testProtoVarintField(nil, 1, 251)
	formatInit := testProtoBytesField(nil, 1, []byte("abcdefghijk"))
	formatInit = testProtoBytesField(formatInit, 2, formatBytes)
	formatInit = testProtoVarintField(formatInit, 4, 2)
	body := testUMPPart(nil, umpPartFormatInitializationMetadata, formatInit)
	body = testSelectedSegment(body, 3, 251, true, 0, 0, []byte("init"), formatBytes)
	body = testSelectedSegment(body, 4, 251, false, 1, 1000, []byte("one"), formatBytes)
	body = testSelectedSegment(body, 5, 251, false, 2, 1000, []byte("two"), formatBytes)
	if err := capture.consume(body); err != nil {
		t.Fatal(err)
	}
	if _, err := capture.finish(); err != nil {
		t.Fatal(err)
	}
	_ = file.Close()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "initonetwo" {
		t.Fatalf("replacement output after checkpoint reset = %q", data)
	}
}

func TestSABRCaptureResetWithSaveCheckpointOnlyKeepsLiveFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "track.webm")
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	zeroSaved := false
	capture := newSABRCapture(file, 251, 2000, 1024, nil)
	capture.expectedVideoID = "abcdefghijk"
	capture.saveCheckpoint = func(state sabrCheckpoint) error {
		if state.Bytes == 0 {
			zeroSaved = true
			return os.Remove(path)
		}
		return nil
	}
	shortFormat := testProtoVarintField(nil, 1, 251)
	shortFormat = testProtoVarintField(shortFormat, 2, 999)
	shortInit := testProtoBytesField(nil, 1, []byte("abcdefghijk"))
	shortInit = testProtoBytesField(shortInit, 2, shortFormat)
	shortInit = testProtoVarintField(shortInit, 4, 1)
	short := testUMPPart(nil, umpPartFormatInitializationMetadata, shortInit)
	short = testSelectedSegment(short, 1, 251, true, 0, 0, []byte("short-init"), shortFormat)
	short = testSelectedSegment(short, 2, 251, false, 1, 100, []byte("short"), shortFormat)
	if err := capture.consume(short); err != nil {
		t.Fatal(err)
	}
	if zeroSaved {
		t.Fatal("live-handle reset routed through Save(0)")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("live part file removed during reset: %v", err)
	}
	formatBytes := testProtoVarintField(nil, 1, 251)
	formatInit := testProtoBytesField(nil, 1, []byte("abcdefghijk"))
	formatInit = testProtoBytesField(formatInit, 2, formatBytes)
	formatInit = testProtoVarintField(formatInit, 4, 2)
	body := testUMPPart(nil, umpPartFormatInitializationMetadata, formatInit)
	body = testSelectedSegment(body, 3, 251, true, 0, 0, []byte("init"), formatBytes)
	body = testSelectedSegment(body, 4, 251, false, 1, 1000, []byte("one"), formatBytes)
	body = testSelectedSegment(body, 5, 251, false, 2, 1000, []byte("two"), formatBytes)
	if err := capture.consume(body); err != nil {
		t.Fatal(err)
	}
	if _, err := capture.finish(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "initonetwo" {
		t.Fatalf("replacement output after saveCheckpoint-only reset = %q", data)
	}
}

func TestSABRProgressCallbackRunsOutsideCaptureLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "track.webm")
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	updates := make(chan int64, 8)
	var capture *sabrCapture
	capture = newSABRCapture(file, 251, 5000, 1024, func(value int64) {
		_, _ = capture.recoveryPositionMs() // Takes capture.mu; would deadlock if progress held it.
		select {
		case updates <- value:
		default:
		}
	})
	format := testProtoVarintField(nil, 1, 251)
	formatInit := testProtoBytesField(nil, 2, format)
	formatInit = testProtoVarintField(formatInit, 4, 3)
	body := testUMPPart(nil, umpPartFormatInitializationMetadata, formatInit)
	body = testSelectedSegment(body, 1, 251, true, 0, 0, []byte("init"), format)
	body = testSelectedSegment(body, 2, 251, false, 1, 1000, []byte("one"), format)
	done := make(chan error, 1)
	go func() { done <- capture.consume(body) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("progress callback deadlocked while capture lock was held")
	}
	last := int64(-1)
	count := 0
	for {
		select {
		case value := <-updates:
			last = value
			count++
		default:
			if count == 0 {
				t.Fatal("progress callback was not invoked")
			}
			if last != capture.totalWritten || last == 0 {
				t.Fatalf("last progress update = %d, total = %d", last, capture.totalWritten)
			}
			return
		}
	}
}

type failingTestReader struct{ err error }

func (r failingTestReader) Read([]byte) (int, error) { return 0, r.err }

func TestNativeRangeFailedAttemptBytesNotReported(t *testing.T) {
	payload := bytes.Repeat([]byte("P"), 64*1024)
	var requests atomic.Int32
	client := &http.Client{Transport: cacheTestTransport(func(r *http.Request) (*http.Response, error) {
		header := http.Header{"Content-Range": {fmt.Sprintf("bytes 0-%d/%d", len(payload)-1, len(payload))}}
		if requests.Add(1) == 1 {
			body := io.NopCloser(io.MultiReader(bytes.NewReader(payload[:1024]), failingTestReader{errors.New("connection reset")}))
			return &http.Response{StatusCode: http.StatusPartialContent, ContentLength: int64(len(payload)), Header: header, Body: body}, nil
		}
		return &http.Response{StatusCode: http.StatusPartialContent, ContentLength: int64(len(payload)), Header: header, Body: io.NopCloser(bytes.NewReader(payload))}, nil
	})}
	format := &youtube.Format{URL: "https://media.example/audio", MimeType: "audio/mp4", ContentLength: int64(len(payload))}
	file, err := os.OpenFile(filepath.Join(t.TempDir(), "out.bin"), os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	var bytesReported atomic.Int64
	var byteCalls atomic.Int32
	var lastLive atomic.Int64
	s := &server{}
	got, err := s.runNativeRangePipeline(
		context.Background(), client, youtubeClientProfile{client: youtube.AndroidClient},
		func() *youtube.Format { return format }, nil,
		nativeRangeObserver{
			bytesProgress: func(n int64) {
				bytesReported.Add(n)
				byteCalls.Add(1)
			},
			liveProgress: func(n int64) { lastLive.Store(n) },
		},
		file, 0, int64(len(payload)), func(int64) error { return nil }, false,
	)
	if err != nil || got != int64(len(payload)) {
		t.Fatalf("pipeline = (%d, %v), want %d", got, err, len(payload))
	}
	if bytesReported.Load() != int64(len(payload)) {
		t.Fatalf("bytes progress reported %d, want %d (failed attempt leaked)", bytesReported.Load(), len(payload))
	}
	if byteCalls.Load() != 1 {
		t.Fatalf("bytes progress called %d times, want 1 successful chunk", byteCalls.Load())
	}
	if lastLive.Load() != int64(len(payload)) {
		t.Fatalf("final live progress = %d, want %d", lastLive.Load(), len(payload))
	}
}

func TestCaptionHTTPClientReusesPooledTransport(t *testing.T) {
	first := captionHTTPClient(30 * time.Second)
	second := captionHTTPClient(45 * time.Second)
	if first.Transport != second.Transport {
		t.Fatal("caption clients created separate transports instead of reusing the pooled transport")
	}
	if first.Timeout != 30*time.Second || second.Timeout != 45*time.Second {
		t.Fatalf("caption timeouts = %v, %v", first.Timeout, second.Timeout)
	}
	request := httptest.NewRequest(http.MethodGet, "https://www.youtube.com/api/timedtext?v=x", nil)
	if err := first.CheckRedirect(request, nil); !errors.Is(err, http.ErrUseLastResponse) {
		t.Fatalf("caption redirect policy = %v, want ErrUseLastResponse", err)
	}
}

func TestParseContentRangeRFCCompatibility(t *testing.T) {
	valid := []struct {
		header            string
		start, end, total int64
	}{
		{"bytes 10-19/100", 10, 19, 100},
		{"Bytes 10-19/100", 10, 19, 100},
		{"bytes 10-19/*", 10, 19, -1},
		{"  bytes 10-19/100  ", 10, 19, 100},
		{"bytes\t10-19/100", 10, 19, 100},
		{"bytes 0-0/1", 0, 0, 1},
	}
	for _, test := range valid {
		start, end, total, ok := parseContentRange(test.header)
		if !ok || start != test.start || end != test.end || total != test.total {
			t.Errorf("parseContentRange(%q) = (%d, %d, %d, %t), want (%d, %d, %d, true)", test.header, start, end, total, ok, test.start, test.end, test.total)
		}
	}
	for _, header := range []string{
		"bytes 10-19/19",
		"bytes 10-19/100 garbage",
		"bytes 10-19/100/",
		"bytes 19-10/100",
		"bytes 10-19",
		"bytes 10-19/-1",
		"bytes -1-4/5",
		"BytesX 10-19/100",
		"bytes 10-19/",
		"bytes /100",
		"garbage",
		"",
	} {
		if _, _, _, ok := parseContentRange(header); ok {
			t.Errorf("parseContentRange(%q) accepted invalid header", header)
		}
	}
}

func TestFetchManifestSegmentValidatesContentRange(t *testing.T) {
	segment := manifestSegment{url: "https://cdn.example/segment", rangeStart: 10, rangeEnd: 19, hasRange: true}
	for _, header := range []string{
		"bytes 0-9/100",
		"bytes 10-18/100",
		"bytes 10-19/19",
		"bytes 10-19/100 garbage",
		"garbage",
		"",
	} {
		client := &http.Client{Transport: cacheTestTransport(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusPartialContent, ContentLength: 10,
				Header: http.Header{"Content-Range": {header}}, Body: io.NopCloser(bytes.NewReader(make([]byte, 10))),
			}, nil
		})}
		s := &server{}
		if _, err := s.fetchManifestSegment(context.Background(), client, segment); !errors.Is(err, errRead) {
			t.Fatalf("Content-Range %q accepted: %v", header, err)
		}
	}
	for _, header := range []string{"bytes 10-19/100", "bytes 10-19/*", "Bytes 10-19/100  "} {
		client := &http.Client{Transport: cacheTestTransport(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusPartialContent, ContentLength: 10,
				Header: http.Header{"Content-Range": {header}}, Body: io.NopCloser(strings.NewReader("0123456789")),
			}, nil
		})}
		s := &server{}
		got, err := s.fetchManifestSegment(context.Background(), client, segment)
		if err != nil || string(got) != "0123456789" {
			t.Fatalf("valid ranged segment %q = %q, %v", header, got, err)
		}
	}
}

func TestManifestFallbackPolicyAndSharedTrackBudget(t *testing.T) {
	for _, err := range []error{context.Canceled, context.DeadlineExceeded, errStorage, errLimit, errLength, errItemReservation} {
		if manifestFallbackAllowed(context.Background(), err) {
			t.Errorf("fallback allowed for %v", err)
		}
	}
	for _, err := range []error{errManifest, errRead, errNoAudio, errCombined, errMux} {
		if !manifestFallbackAllowed(context.Background(), err) {
			t.Errorf("fallback rejected for %v", err)
		}
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if manifestFallbackAllowed(canceled, errManifest) {
		t.Error("fallback allowed after context cancellation")
	}

	var hlsHits atomic.Int32
	payload := bytes.Repeat([]byte("A"), 60)
	fixtureServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/dash.mpd":
			_, _ = w.Write([]byte(`<?xml version="1.0"?><MPD type="static" mediaPresentationDuration="PT1S"><Period>
<AdaptationSet mimeType="video/mp4"><Representation id="v" codecs="avc1.640028" width="640" height="360" bandwidth="1000"><BaseURL>/v.mp4</BaseURL></Representation></AdaptationSet>
<AdaptationSet mimeType="audio/mp4"><Representation id="a" codecs="mp4a.40.2" bandwidth="128000"><BaseURL>/a.mp4</BaseURL></Representation></AdaptationSet>
</Period></MPD>`))
		case "/v.mp4", "/a.mp4":
			_, _ = w.Write(payload)
		case "/master.m3u8":
			hlsHits.Add(1)
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000,RESOLUTION=640x360\nvideo.m3u8\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fixtureServer.Close()
	s := &server{ctx: context.Background(), rangeHTTPClient: fixtureServer.Client()}
	j := &jobState{Job: Job{ID: "dash-shared-budget", Quality: "best", Status: "downloading"}, dir: t.TempDir(), itemProgress: map[int]*itemProgress{}}
	video := &youtube.Video{ID: "dQw4w9WgXcQ", DASHManifestURL: fixtureServer.URL + "/dash.mpd", HLSManifestURL: fixtureServer.URL + "/master.m3u8"}
	// Each track fits the budget alone (60 < 100), but together they exceed it.
	if _, err := s.transferManifest(context.Background(), j, video, 1, 1, 100); !errors.Is(err, errLimit) {
		t.Fatalf("shared DASH track budget error = %v, want errLimit", err)
	}
	if hlsHits.Load() != 0 {
		t.Fatalf("HLS fallback ran after errLimit: %d", hlsHits.Load())
	}
}

func TestManifestSharedBudgetReleasedOnFailure(t *testing.T) {
	firstWritten := make(chan struct{})
	var closeFirst sync.Once
	fixtureServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/seg0":
			_, _ = w.Write([]byte("01234"))
		case "/seg1":
			<-firstWritten
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fixtureServer.Close()
	segments := []manifestSegment{
		{url: fixtureServer.URL + "/seg0", rangeStart: 0, rangeEnd: 4, hasRange: true},
		{url: fixtureServer.URL + "/seg1", rangeStart: 5, rangeEnd: 9, hasRange: true},
	}
	budget := newManifestBudget(100)
	s := &server{rangeHTTPClient: fixtureServer.Client()}
	_, err := s.downloadManifestSegmentsWithBudget(context.Background(), segments, filepath.Join(t.TempDir(), "out.bin"), budget, func(written int64) {
		if written > 0 {
			closeFirst.Do(func() { close(firstWritten) })
		}
	})
	if !errors.Is(err, errRead) {
		t.Fatalf("multi-segment failure error = %v, want errRead", err)
	}
	if remaining := budget.remainingBytes(); remaining != 100 {
		t.Fatalf("shared budget after failure = %d, want 100 (consumed bytes leaked)", remaining)
	}
}

func TestTransferManifestAudioPreservesDASHErrorAfterHLSFallback(t *testing.T) {
	fixtureServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/dash.mpd":
			_, _ = w.Write([]byte("<MPD"))
		case "/master.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fixtureServer.Close()
	s := &server{ctx: context.Background(), rangeHTTPClient: fixtureServer.Client()}
	j := &jobState{Job: Job{ID: "dash-audio-fallback", MediaType: "audio", AudioFormat: "m4a"}, dir: t.TempDir()}
	video := &youtube.Video{ID: "dQw4w9WgXcQ", DASHManifestURL: fixtureServer.URL + "/dash.mpd", HLSManifestURL: fixtureServer.URL + "/master.m3u8"}
	_, err := s.transferManifestAudio(context.Background(), j, video, 1, 1, 1<<20)
	if !errors.Is(err, errManifest) {
		t.Fatalf("fallback masked DASH error: got %v, want errManifest", err)
	}
}

func TestParseHLSReturnScannerErrors(t *testing.T) {
	huge := strings.Repeat("a", 2<<20)
	master := []byte("#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\",URI=\"" + huge + "\"\n")
	if _, _, err := parseHLSMaster("https://cdn.example/master.m3u8", master); !errors.Is(err, errManifest) {
		t.Fatalf("oversized master line error = %v, want errManifest", err)
	}
	media := []byte("#EXTM3U\n" + huge + "\n#EXT-X-ENDLIST\n")
	if _, err := parseHLSMedia("https://cdn.example/media.m3u8", media); !errors.Is(err, errManifest) {
		t.Fatalf("oversized media line error = %v, want errManifest", err)
	}
}

func TestResolveDASHSegmentListEnforcesMaxSegments(t *testing.T) {
	urls := make([]dashSegmentURL, maxManifestSegments+1)
	for index := range urls {
		urls[index] = dashSegmentURL{Media: "seg.m4s"}
	}
	rep := dashRepresentation{SegmentList: &dashSegmentList{SegmentURLs: urls}}
	if _, err := resolveDASHTrackSegments("https://cdn.example/manifest.mpd", dashAdaptationSet{}, rep, 10); !errors.Is(err, errManifest) {
		t.Fatalf("oversized SegmentList error = %v, want errManifest", err)
	}
}
