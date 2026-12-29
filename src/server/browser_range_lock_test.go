package main

import (
	"context"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/chromedp/cdproto/fetch"
	"github.com/chromedp/cdproto/network"
)

type callbackReadCloser struct {
	close func()
}

func (c callbackReadCloser) Read([]byte) (int, error) { return 0, io.EOF }
func (c callbackReadCloser) Close() error {
	if c.close != nil {
		c.close()
	}
	return nil
}

func TestBrowserRangeLockReleasesOnceWhenOrphanCloseRacesCancellation(t *testing.T) {
	provider := &chromeBrowserProvider{}
	provider.openMu.Lock()
	lock := &browserRangeLock{unlock: provider.openMu.Unlock}
	pending := &browserRangeCapture{
		done:    make(chan browserStreamResult, 1),
		release: lock,
	}
	pending.done <- browserStreamResult{stream: callbackReadCloser{close: lock.Release}}

	// closeOrphanedResult closes the late stream, which releases openMu.
	provider.closeOrphanedResult(pending)
	// OpenRange's deferred release then runs for the same cancelled call. It
	// must not double-unlock or unlock a lock now owned by another caller.
	lock.Release()
	lock.Release()

	if !provider.openMu.TryLock() {
		t.Fatal("openMu was not released after orphan cleanup")
	}
	provider.openMu.Unlock()
}

func TestBrowserRangeLockConcurrentReleaseUnlocksExactlyOnce(t *testing.T) {
	provider := &chromeBrowserProvider{}
	provider.openMu.Lock()
	lock := &browserRangeLock{unlock: provider.openMu.Unlock}

	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			lock.Release()
		}()
	}
	wg.Wait()

	if !provider.openMu.TryLock() {
		t.Fatal("openMu was not released")
	}
	provider.openMu.Unlock()

	// A later caller must be able to own the lock and release it normally.
	provider.openMu.Lock()
	next := &browserRangeLock{unlock: provider.openMu.Unlock}
	next.Release()
	if !provider.openMu.TryLock() {
		t.Fatal("openMu was not released by a subsequent owner")
	}
	provider.openMu.Unlock()
}

func TestHandleFetchEventTreatsRedirectRangeResponseAsTerminal(t *testing.T) {
	const target = "https://rr1---sn.googlevideo.com/videoplayback?itag=137&range=0-99"
	for _, status := range []int64{101, 302, 304, 307} {
		provider := &chromeBrowserProvider{ctx: context.Background()}
		pending := &browserRangeCapture{
			targetURL: target,
			done:      make(chan browserStreamResult, 1),
		}
		provider.pending = pending

		provider.handleFetchEvent(&fetch.EventRequestPaused{
			Request:            &network.Request{URL: target},
			ResponseStatusCode: status,
		})

		select {
		case result := <-pending.done:
			if result.err != errBrowserUnavailable {
				t.Fatalf("status %d: err = %v, want %v", status, result.err, errBrowserUnavailable)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("status %d: redirect response stalled without claiming the pending range", status)
		}
		if !pending.claimed {
			t.Fatalf("status %d: pending range was not claimed", status)
		}
	}
}
