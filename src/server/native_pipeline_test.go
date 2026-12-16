package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kkdai/youtube/v2"
)

func TestNativeVideoRangeSizing(t *testing.T) {
	const mib = 1 << 20
	video := &youtube.Format{MimeType: "video/mp4"}
	for _, tc := range []struct {
		total, remaining int64
		limited          bool
		want             int64
	}{
		{40 * mib, 40 * mib, false, 5 * mib},
		{72 * mib, 72 * mib, false, 6 * mib},
		{72 * mib, 16 * mib, false, 43 * 64 * 1024},
		{72 * mib, 16 * mib, true, 8 * mib},
		{72 * mib, 123, false, 123},
		{72 * mib, 2 * mib, false, mib},
		{96 * mib, 96 * mib, false, 8 * mib},
	} {
		if got := nativeRangeChunkSize(video, tc.total, tc.total-tc.remaining, tc.limited); got != tc.want {
			t.Errorf("%+v: got %d", tc, got)
		}
	}
}

func TestNativeRangePipelineCancelsSlowRefresh(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "slow")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	synctest.Test(t, func(t *testing.T) {
		const total = 8 << 20
		format := &youtube.Format{URL: "https://slow.example/media", MimeType: "audio/mp4", ContentLength: total}
		client := &http.Client{Transport: cacheTestTransport(func(r *http.Request) (*http.Response, error) {
			var start, end int64
			if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); err != nil {
				return nil, err
			}
			if start == 0 {
				time.Sleep(11 * time.Second)
			} else {
				time.Sleep(12 * time.Second)
			}
			size := end - start + 1
			return &http.Response{
				StatusCode: http.StatusPartialContent, ContentLength: size,
				Header: http.Header{"Content-Range": {fmt.Sprintf("bytes %d-%d/%d", start, end, total)}},
				Body:   io.NopCloser(bytes.NewReader(make([]byte, size))),
			}, nil
		})}
		var canceled atomic.Bool
		refresh := func(ctx context.Context) {
			select {
			case <-ctx.Done():
				canceled.Store(true)
			case <-time.After(time.Minute):
				t.Error("pipeline waited for refresh timeout")
			}
		}
		n, err := (&server{}).runNativeRangePipeline(context.Background(), client, youtubeClientProfile{client: youtube.AndroidClient},
			func() *youtube.Format { return format }, refresh, nativeRangeObserver{}, file, 0, total, func(int64) error { return nil }, false)
		if err != nil || n != total || !canceled.Load() {
			t.Fatalf("bytes=%d err=%v canceled=%v", n, err, canceled.Load())
		}
	})
}

func TestNativeForbiddenRecovery(t *testing.T) {
	const start = 123
	const total = start + 12<<20
	payload := pipelinePayload(total)
	for _, denyTail := range []bool{false, true} {
		t.Run(fmt.Sprintf("denyTail=%t", denyTail), func(t *testing.T) {
			var refreshed, tails, oversized atomic.Int32
			fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var first, last int64
				_, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &first, &last)
				if err != nil || first < start || last >= total || last < first {
					t.Errorf("invalid range %q", r.Header.Get("Range"))
					w.WriteHeader(400)
					return
				}
				if last-first+1 > 2<<20 {
					oversized.Add(1)
					w.WriteHeader(403)
					return
				}
				if r.URL.Path != "/fresh" {
					t.Error("retry used stale URL")
				}
				if refreshed.Add(1) == 1 && last != total-1 {
					t.Error("retry did not start at the tail")
				}
				if last == total-1 {
					tails.Add(1)
					if denyTail {
						w.WriteHeader(403)
						return
					}
				}
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", first, last, total))
				w.WriteHeader(206)
				_, _ = w.Write(payload[first : last+1])
			}))
			defer fixture.Close()
			format := youtube.Format{ItagNo: 137, URL: fixture.URL, MimeType: "video/mp4", ContentLength: total}
			engine := fixtureClient(0)
			engine.videoFn = func(_ context.Context, id string) (*youtube.Video, error) {
				fresh := format
				fresh.URL += "/fresh"
				return &youtube.Video{ID: id, Formats: youtube.FormatList{fresh}}, nil
			}
			file, err := os.CreateTemp(t.TempDir(), "media")
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			if _, err := file.Write(payload[:start]); err != nil {
				t.Fatal(err)
			}
			s := &server{rangeHTTPClient: fixture.Client()}
			checkpoint := int64(start)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			n, err := s.downloadNativeRangeWindows(ctx, engine, "abcdefghijk", &format, file, start, "", func(offset int64) error {
				checkpoint = offset
				return nil
			})
			if oversized.Load() == 0 || tails.Load() != 1 {
				t.Fatalf("large requests=%d tail requests=%d", oversized.Load(), tails.Load())
			}
			if denyTail {
				if !errors.Is(err, errStreamAuthorization) || n != start || checkpoint != start || refreshed.Load() != 1 {
					t.Fatalf("err=%v n=%d checkpoint=%d requests=%d", err, n, checkpoint, refreshed.Load())
				}
				return
			}
			got, readErr := os.ReadFile(file.Name())
			if err != nil || n != total || checkpoint != total || refreshed.Load() != 6 || readErr != nil || !bytes.Equal(got, payload) {
				t.Fatalf("err=%v n=%d checkpoint=%d requests=%d read=%v", err, n, checkpoint, refreshed.Load(), readErr)
			}
		})
	}
}

func pipelinePayload(size int64) []byte {
	payload := make([]byte, size)
	for i := range payload {
		payload[i] = byte(i*31 + i>>8)
	}
	return payload
}

// rangeFixture serves payload with random per-request latency so chunks finish
// out of order. failChunk, when non-nil, decides whether a range start gets a
// 503.
func rangeFixture(payload []byte, failChunk func(start int64) bool) *httptest.Server {
	fixture := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var start, end int64
		if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); err != nil || start < 0 || end >= int64(len(payload)) || end < start {
			http.Error(w, "invalid range", http.StatusBadRequest)
			return
		}
		select {
		case <-time.After(time.Duration(rand.IntN(30)) * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		if failChunk != nil && failChunk(start) {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(payload)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(payload[start : end+1])
	}))
	// A cancelled pipeline may leave a peer that no longer reads the response.
	// Bound the fixture's writes so Server.Close cannot hang during race tests.
	fixture.Config.WriteTimeout = 5 * time.Second
	fixture.Start()
	return fixture
}

func TestNativeRangePipelineWritesOutOfOrderChunksContiguously(t *testing.T) {
	payload := pipelinePayload(11*adaptiveRangeChunkSize + 4097)
	fixture := rangeFixture(payload, nil)
	defer fixture.Close()
	s := &server{rangeHTTPClient: fixture.Client()}
	file, err := os.Create(filepath.Join(t.TempDir(), "media.part"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	var checkpoints []int64
	format := &youtube.Format{URL: fixture.URL, ContentLength: int64(len(payload))}
	written, err := s.downloadNativeRangeWindows(context.Background(), nil, "sample", format, file, 0, "", func(offset int64) error {
		checkpoints = append(checkpoints, offset)
		return nil
	})
	if err != nil || written != int64(len(payload)) {
		t.Fatalf("written=%d err=%v", written, err)
	}
	for i, offset := range checkpoints {
		if offset <= 0 || (i > 0 && offset <= checkpoints[i-1]) {
			t.Fatalf("checkpoints must strictly increase: %v", checkpoints)
		}
	}
	if len(checkpoints) == 0 || checkpoints[len(checkpoints)-1] != int64(len(payload)) {
		t.Fatalf("final checkpoint must cover the whole file: %v", checkpoints)
	}
	got, err := os.ReadFile(file.Name())
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("file content differs from source (err=%v, len=%d)", err, len(got))
	}
}

func TestNativeRangePipelineRetriesFromDurablePrefix(t *testing.T) {
	payload := pipelinePayload(7*adaptiveRangeChunkSize + 99)
	var failed atomic.Bool
	var mu sync.Mutex
	requested := map[int64]int{}
	fixture := rangeFixture(payload, func(start int64) bool {
		mu.Lock()
		requested[start]++
		mu.Unlock()
		return start == 3*adaptiveRangeChunkSize && failed.CompareAndSwap(false, true)
	})
	defer fixture.Close()
	s := &server{rangeHTTPClient: fixture.Client()}
	file, err := os.Create(filepath.Join(t.TempDir(), "media.part"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	var last int64
	format := &youtube.Format{URL: fixture.URL, ContentLength: int64(len(payload))}
	written, err := s.downloadNativeRangeWindows(context.Background(), nil, "sample", format, file, 0, "", func(offset int64) error {
		if offset <= last {
			t.Errorf("checkpoint went backwards: %d after %d", offset, last)
		}
		last = offset
		return nil
	})
	if err != nil || written != int64(len(payload)) {
		t.Fatalf("written=%d err=%v", written, err)
	}
	got, _ := os.ReadFile(file.Name())
	if !bytes.Equal(got, payload) {
		t.Fatal("recovered file differs from source")
	}
	mu.Lock()
	defer mu.Unlock()
	// Only the failed chunk plus requests still in flight when it failed may
	// be repeated; a retry must not restart the whole transfer.
	total := 0
	for _, count := range requested {
		total += count
	}
	if chunks := 8; total > chunks+1+nativeRangeConcurrency {
		t.Fatalf("retry refetched too much: %d requests for %d chunks: %v", total, chunks, requested)
	}
}

func TestNativeRangePipelineKeepsPrefixWhenRetriesExhausted(t *testing.T) {
	payload := pipelinePayload(6*adaptiveRangeChunkSize + 5)
	fixture := rangeFixture(payload, func(start int64) bool { return start == 2*adaptiveRangeChunkSize })
	defer fixture.Close()
	s := &server{rangeHTTPClient: fixture.Client()}
	file, err := os.Create(filepath.Join(t.TempDir(), "media.part"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	var last int64
	format := &youtube.Format{URL: fixture.URL, ContentLength: int64(len(payload))}
	written, err := s.downloadNativeRangeWindows(context.Background(), nil, "sample", format, file, 0, "", func(offset int64) error {
		last = offset
		return nil
	})
	if !errors.Is(err, errRead) {
		t.Fatalf("expected a read failure, got %v", err)
	}
	// Chunks 0 and 1 may or may not land before chunk 2's failure cancels the
	// pipeline, but the durable prefix must never reach the failed chunk and
	// must equal the last checkpoint.
	if written > 2*adaptiveRangeChunkSize || written%adaptiveRangeChunkSize != 0 || last != written {
		t.Fatalf("durable prefix = %d, last checkpoint = %d, want <= %d", written, last, 2*adaptiveRangeChunkSize)
	}
	got, _ := os.ReadFile(file.Name())
	if len(got) < int(written) || !bytes.Equal(got[:written], payload[:written]) {
		t.Fatal("checkpointed prefix is not intact")
	}
}

func TestNativeRangePipelineStopsOnStorageFailure(t *testing.T) {
	payload := pipelinePayload(3 * adaptiveRangeChunkSize)
	fixture := rangeFixture(payload, nil)
	defer fixture.Close()
	s := &server{rangeHTTPClient: fixture.Client()}
	file, err := os.Create(filepath.Join(t.TempDir(), "media.part"))
	if err != nil {
		t.Fatal(err)
	}
	file.Close() // every WriteAt now fails
	format := &youtube.Format{URL: fixture.URL, ContentLength: int64(len(payload))}
	_, err = s.downloadNativeRangeWindows(context.Background(), nil, "sample", format, file, 0, "", func(int64) error { return nil })
	if !errors.Is(err, errStorage) {
		t.Fatalf("expected storage error, got %v", err)
	}
}
