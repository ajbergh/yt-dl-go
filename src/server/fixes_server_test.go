package main

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/chromedp/cdproto/emulation"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/chromedp"
)

func clearProxyEnvironment(t *testing.T) {
	t.Helper()
	for _, key := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"} {
		t.Setenv(key, "")
	}
}

func TestBrowserProxyEnvironmentAndValidation(t *testing.T) {
	clearProxyEnvironment(t)
	if proxy, err := browserProxyServerValue(); err != nil || proxy != "" {
		t.Fatalf("empty environment proxy=%q err=%v", proxy, err)
	}
	if nativeProxy, err := httpsProxyFromEnvironment(); err != nil || nativeProxy != nil {
		t.Fatalf("empty native proxy=%v err=%v", nativeProxy, err)
	}

	// A malformed lower-precedence variable must not break a valid HTTPS_PROXY.
	t.Setenv("HTTPS_PROXY", "http://upper.example:8080")
	t.Setenv("HTTP_PROXY", "malformed")
	t.Setenv("ALL_PROXY", "socks5://proxy.example:1080")
	if proxy, err := browserProxyServerValue(); err != nil || proxy != "http://upper.example:8080" {
		t.Fatalf("HTTPS_PROXY precedence proxy=%q err=%v", proxy, err)
	}
	if nativeProxy, err := httpsProxyFromEnvironment(); err != nil || nativeProxy == nil || nativeProxy.Host != "upper.example:8080" {
		t.Fatalf("native HTTPS_PROXY precedence proxy=%v err=%v", nativeProxy, err)
	}

	// NO_PROXY is intentionally ignored by both native and browser selection.
	t.Setenv("NO_PROXY", "*.youtube.com,googlevideo.com")
	t.Setenv("no_proxy", "*.youtube.com")
	if proxy, err := browserProxyServerValue(); err != nil || proxy != "http://upper.example:8080" {
		t.Fatalf("NO_PROXY changed browser selection: %q %v", proxy, err)
	}
	if nativeProxy, err := httpsProxyFromEnvironment(); err != nil || nativeProxy == nil || nativeProxy.Host != "upper.example:8080" {
		t.Fatalf("NO_PROXY changed native selection: %v %v", nativeProxy, err)
	}

	// HTTP_PROXY-only works consistently for native and browser capture.
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("HTTP_PROXY", "http://fallback.example")
	t.Setenv("ALL_PROXY", "http://all.example:1080")
	if proxy, err := browserProxyServerValue(); err != nil || proxy != "http://fallback.example:80" {
		t.Fatalf("HTTP_PROXY fallback = %q, %v", proxy, err)
	}
	if nativeProxy, err := httpsProxyFromEnvironment(); err != nil || nativeProxy == nil || nativeProxy.Host != "fallback.example:80" {
		t.Fatalf("native HTTP_PROXY fallback = %v, %v", nativeProxy, err)
	}

	// Malformed HTTP_PROXY fails closed in both paths.
	t.Setenv("HTTP_PROXY", "http://[::1")
	if _, err := browserProxyServerValue(); !errors.Is(err, errProxyConfig) {
		t.Fatalf("malformed HTTP_PROXY browser error = %v", err)
	}
	if _, err := httpsProxyFromEnvironment(); !errors.Is(err, errProxyConfig) {
		t.Fatalf("malformed HTTP_PROXY native error = %v", err)
	}

	// Malformed ALL_PROXY also fails closed, and HTTP/HTTPS schemes work.
	t.Setenv("HTTP_PROXY", "")
	t.Setenv("ALL_PROXY", "not a proxy")
	if _, err := browserProxyServerValue(); !errors.Is(err, errProxyConfig) {
		t.Fatalf("malformed ALL_PROXY browser error = %v", err)
	}
	if _, err := httpsProxyFromEnvironment(); !errors.Is(err, errProxyConfig) {
		t.Fatalf("malformed ALL_PROXY native error = %v", err)
	}
	t.Setenv("ALL_PROXY", "http://all.example:1080")
	if proxy, err := browserProxyServerValue(); err != nil || proxy != "http://all.example:1080" {
		t.Fatalf("ALL_PROXY fallback = %q, %v", proxy, err)
	}
	if nativeProxy, err := httpsProxyFromEnvironment(); err != nil || nativeProxy == nil || nativeProxy.Host != "all.example:1080" {
		t.Fatalf("native ALL_PROXY fallback = %v, %v", nativeProxy, err)
	}

	// Unsupported schemes fail closed explicitly.
	t.Setenv("ALL_PROXY", "socks5://proxy.example:1080")
	if _, err := browserProxyServerValue(); !errors.Is(err, errProxyConfig) {
		t.Fatalf("socks5 browser error = %v", err)
	}
	if _, err := httpsProxyFromEnvironment(); !errors.Is(err, errProxyConfig) {
		t.Fatalf("socks5 native error = %v", err)
	}
	t.Setenv("ALL_PROXY", "")

	// Native supports authenticated proxies; browser capture fails cleanly
	// instead of silently stripping credentials.
	t.Setenv("HTTPS_PROXY", "http://user:secret@proxy.example:3128")
	if nativeProxy, err := httpsProxyFromEnvironment(); err != nil || nativeProxy == nil || nativeProxy.User == nil {
		t.Fatalf("native authenticated proxy = %v, %v", nativeProxy, err)
	}
	if _, err := browserProxyServerValue(); !errors.Is(err, errBrowserProxyAuth) {
		t.Fatalf("authenticated browser proxy error = %v, want errBrowserProxyAuth", err)
	}
}

func TestBrowserIdentityCacheDeduplicatesAndDoesNotCacheFailures(t *testing.T) {
	cache := newBrowserIdentityCache()
	browser := new(chromedp.Browser)
	var calls atomic.Int32
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	compute := func(context.Context) (emulation.SetUserAgentOverrideParams, error) {
		calls.Add(1)
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		return emulation.SetUserAgentOverrideParams{UserAgent: "normalized"}, nil
	}
	const workers = 8
	results := make(chan emulation.SetUserAgentOverrideParams, workers)
	errs := make(chan error, workers)
	for range workers {
		go func() {
			params, err := cache.get(context.Background(), browser, compute)
			results <- params
			errs <- err
		}()
	}
	<-started
	time.Sleep(20 * time.Millisecond)
	close(release)
	for range workers {
		if err := <-errs; err != nil {
			t.Fatalf("cache get error: %v", err)
		}
		if params := <-results; params.UserAgent != "normalized" {
			t.Fatalf("cached params = %+v", params)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("identity probe calls = %d, want 1", calls.Load())
	}

	failingBrowser := new(chromedp.Browser)
	var failingCalls atomic.Int32
	_, err := cache.get(context.Background(), failingBrowser, func(context.Context) (emulation.SetUserAgentOverrideParams, error) {
		failingCalls.Add(1)
		return emulation.SetUserAgentOverrideParams{}, errors.New("probe failed")
	})
	if err == nil {
		t.Fatal("expected probe failure")
	}
	if _, err := cache.get(context.Background(), failingBrowser, func(context.Context) (emulation.SetUserAgentOverrideParams, error) {
		failingCalls.Add(1)
		return emulation.SetUserAgentOverrideParams{UserAgent: "recovered"}, nil
	}); err != nil {
		t.Fatalf("retry after failure: %v", err)
	}
	if failingCalls.Load() != 2 {
		t.Fatalf("failure caching calls = %d, want 2", failingCalls.Load())
	}
}

func TestBrowserIdentityProbeSurvivesCallerCancellation(t *testing.T) {
	cache := newBrowserIdentityCache()
	browser := new(chromedp.Browser)
	started := make(chan struct{})
	probeContexts := make(chan context.Context, 1)
	release := make(chan struct{})
	var calls atomic.Int32
	compute := func(ctx context.Context) (emulation.SetUserAgentOverrideParams, error) {
		calls.Add(1)
		probeContexts <- ctx
		close(started)
		<-release
		return emulation.SetUserAgentOverrideParams{UserAgent: "shared"}, nil
	}
	firstCtx, cancelFirst := context.WithCancel(context.Background())
	firstDone := make(chan error, 1)
	go func() {
		_, err := cache.get(firstCtx, browser, compute)
		firstDone <- err
	}()
	<-started
	probeCtx := <-probeContexts
	cancelFirst()
	waiterCtx, cancelWaiter := context.WithTimeout(context.Background(), time.Second)
	defer cancelWaiter()
	waiterDone := make(chan struct {
		params emulation.SetUserAgentOverrideParams
		err    error
	}, 1)
	go func() {
		params, err := cache.get(waiterCtx, browser, compute)
		waiterDone <- struct {
			params emulation.SetUserAgentOverrideParams
			err    error
		}{params, err}
	}()
	time.Sleep(20 * time.Millisecond)
	if probeCtx.Err() != nil {
		t.Fatal("shared probe inherited the first caller's cancellation")
	}
	close(release)
	select {
	case result := <-waiterDone:
		if result.err != nil || result.params.UserAgent != "shared" {
			t.Fatalf("waiter got %+v, %v", result.params, result.err)
		}
	case <-time.After(time.Second):
		t.Fatal("waiter did not receive shared identity result")
	}
	select {
	case <-firstDone:
	case <-time.After(time.Second):
		t.Fatal("first caller did not return after probe")
	}
	if calls.Load() != 1 {
		t.Fatalf("probe calls = %d, want 1", calls.Load())
	}
}

func TestBrowserIdentityWaiterRetriesFailedSharedProbe(t *testing.T) {
	cache := newBrowserIdentityCache()
	browser := new(chromedp.Browser)
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	compute := func(ctx context.Context) (emulation.SetUserAgentOverrideParams, error) {
		call := calls.Add(1)
		if call == 1 {
			close(started)
			<-release
			return emulation.SetUserAgentOverrideParams{}, errors.New("first tab failed")
		}
		if ctx.Err() != nil {
			return emulation.SetUserAgentOverrideParams{}, ctx.Err()
		}
		return emulation.SetUserAgentOverrideParams{UserAgent: "recovered"}, nil
	}
	firstDone := make(chan error, 1)
	go func() {
		_, err := cache.get(context.Background(), browser, compute)
		firstDone <- err
	}()
	<-started
	waiterCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	waiterDone := make(chan struct {
		params emulation.SetUserAgentOverrideParams
		err    error
	}, 1)
	go func() {
		params, err := cache.get(waiterCtx, browser, compute)
		waiterDone <- struct {
			params emulation.SetUserAgentOverrideParams
			err    error
		}{params, err}
	}()
	time.Sleep(20 * time.Millisecond)
	close(release)
	if err := <-firstDone; err == nil {
		t.Fatal("first shared probe should have failed")
	}
	select {
	case result := <-waiterDone:
		if result.err != nil || result.params.UserAgent != "recovered" {
			t.Fatalf("waiter retry = %+v, %v", result.params, result.err)
		}
	case <-time.After(time.Second):
		t.Fatal("waiter did not retry failed shared probe")
	}
	if calls.Load() != 2 {
		t.Fatalf("probe attempts = %d, want 2", calls.Load())
	}
}

func TestBrowserPoolMarksFreshLeaseTabClean(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pool := &browserPool{
		ctx: ctx, idleTimeout: time.Hour,
		launch: func(parent context.Context) (context.Context, context.CancelFunc, context.CancelFunc, error) {
			root, stop := context.WithCancel(parent)
			return root, stop, stop, nil
		},
		newTab: func(parent context.Context) (context.Context, context.CancelFunc) {
			return context.WithCancel(parent)
		},
	}
	defer pool.Close()
	provider, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer provider.Close()
	if !provider.(*chromeBrowserProvider).tabClean.Load() {
		t.Fatal("fresh pooled tab was not marked clean")
	}
}

func TestDesktopApplicationArgsIgnoreLauncherArguments(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want []string
	}{
		{nil, nil},
		{[]string{"-psn_0_12345"}, nil},
		{[]string{"/Users/example/Documents/movie.mp4", "-psn_0_1"}, nil},
		{[]string{"--version"}, []string{"--version"}},
		{[]string{"-psn_0_123", "--background", "/tmp/file", "--migrate-legacy-data"}, []string{"--background", "--migrate-legacy-data"}},
		{[]string{"--unknown", "--help"}, []string{"--unknown", "--help"}},
		{[]string{"--unknown"}, []string{"--unknown"}},
	} {
		got := desktopApplicationArgs(tc.args)
		if len(got) != len(tc.want) {
			t.Fatalf("desktopApplicationArgs(%v) = %v, want %v", tc.args, got, tc.want)
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Fatalf("desktopApplicationArgs(%v) = %v, want %v", tc.args, got, tc.want)
			}
		}
	}
}

func TestRequestTrackerStopWaitsForActiveHandlers(t *testing.T) {
	tracker := newRequestTracker()
	if !tracker.begin() {
		t.Fatal("tracker refused initial request")
	}
	tracker.stop()
	if tracker.begin() {
		t.Fatal("tracker accepted request after stop")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := tracker.wait(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("wait while handler active = %v", err)
	}
	tracker.end()
	if err := tracker.wait(context.Background()); err != nil {
		t.Fatalf("wait after handler finished = %v", err)
	}
}

func startTrackedHTTPServer(t *testing.T, tracker *requestTracker, handler http.HandlerFunc) (*http.Server, string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !tracker.begin() {
			http.Error(w, "stopping", http.StatusServiceUnavailable)
			return
		}
		defer tracker.end()
		handler(w, r)
	})
	h := &http.Server{Handler: wrapped, ReadHeaderTimeout: time.Second}
	go func() { _ = h.Serve(listener) }()
	return h, "http://" + listener.Addr().String()
}

func TestShutdownHTTPServerWaitsForBlockedHandlerBeforeStorageClose(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	tracker := newRequestTracker()
	h, baseURL := startTrackedHTTPServer(t, tracker, func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		_, _ = io.WriteString(w, "done")
	})
	clientDone := make(chan struct{})
	go func() {
		resp, err := http.Get(baseURL)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
		close(clientDone)
	}()
	<-started
	result := make(chan error, 1)
	shutdownStarted := time.Now()
	go func() { result <- shutdownHTTPServer(h, tracker, nil, 50*time.Millisecond, time.Second) }()
	select {
	case err := <-result:
		t.Fatalf("shutdown returned while handler was still active: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	select {
	case err := <-result:
		if err == nil {
			t.Fatal("forced shutdown did not report the graceful-shutdown timeout")
		}
		if time.Since(shutdownStarted) < 50*time.Millisecond {
			t.Fatal("shutdown did not wait for its graceful timeout")
		}
	case <-time.After(time.Second):
		t.Fatal("shutdown did not finish after handler completed")
	}
	select {
	case <-clientDone:
	case <-time.After(time.Second):
		t.Fatal("handler did not finish after release")
	}
	if err := shutdownHTTPServer(h, tracker, nil, time.Second, time.Second); err != nil {
		t.Fatalf("repeat shutdown error: %v", err)
	}
	if tracker.begin() {
		t.Fatal("tracker accepted request after shutdown")
	}
}

func TestShutdownHTTPServerCancelsServiceToDrainHandler(t *testing.T) {
	s := testServer(t, &fakeClient{}, nil)
	started := make(chan struct{})
	exited := make(chan struct{})
	tracker := newRequestTracker()
	h, baseURL := startTrackedHTTPServer(t, tracker, func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-s.ctx.Done()
		close(exited)
		_, _ = io.WriteString(w, "stopped")
	})
	clientDone := make(chan struct{})
	go func() {
		resp, err := http.Get(baseURL)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
		close(clientDone)
	}()
	<-started
	shutdownStarted := time.Now()
	if err := shutdownHTTPServer(h, tracker, s.cancelService, time.Second, time.Second); err != nil {
		t.Fatalf("shutdown with service cancellation failed: %v", err)
	}
	if elapsed := time.Since(shutdownStarted); elapsed >= 500*time.Millisecond {
		t.Fatalf("shutdown waited for timeout instead of canceling service context: %s", elapsed)
	}
	select {
	case <-exited:
	default:
		t.Fatal("handler did not exit after service cancellation")
	}
	select {
	case <-clientDone:
	case <-time.After(time.Second):
		t.Fatal("client did not finish after service cancellation")
	}
}

func TestShutdownHTTPServerBoundsAbandonedHandlerDrain(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	tracker := newRequestTracker()
	h, baseURL := startTrackedHTTPServer(t, tracker, func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
	})
	clientDone := make(chan struct{})
	go func() {
		resp, err := http.Get(baseURL)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
		close(clientDone)
	}()
	<-started
	result := make(chan error, 1)
	start := time.Now()
	go func() { result <- shutdownHTTPServer(h, tracker, nil, 20*time.Millisecond, 30*time.Millisecond) }()
	select {
	case err := <-result:
		if err == nil {
			t.Fatal("abandoned handler did not produce shutdown error")
		}
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("shutdown drain was not bounded: %s", elapsed)
		}
	case <-time.After(time.Second):
		t.Fatal("shutdown hung with abandoned handler")
	}
	close(release)
	select {
	case <-clientDone:
	case <-time.After(time.Second):
		t.Fatal("abandoned handler did not finish after release")
	}
}

type idleTrackingRoundTripper struct {
	closed atomic.Int32
}

func (t *idleTrackingRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("not used")
}

func (t *idleTrackingRoundTripper) CloseIdleConnections() { t.closed.Add(1) }

func TestGuardedTransportDelegatesCloseIdleConnections(t *testing.T) {
	base := &idleTrackingRoundTripper{}
	transport := &guardedTransport{base: base}
	var closer interface{ CloseIdleConnections() }
	closer, ok := any(transport).(interface{ CloseIdleConnections() })
	if !ok {
		t.Fatal("guardedTransport does not expose CloseIdleConnections")
	}
	closer.CloseIdleConnections()
	if base.closed.Load() != 1 {
		t.Fatalf("base CloseIdleConnections calls = %d, want 1", base.closed.Load())
	}
	if transport.Unwrap() != base {
		t.Fatal("guardedTransport Unwrap did not return base transport")
	}
}

func TestPrereleaseSemverOrderingAndLeadingZeroValidation(t *testing.T) {
	for _, tc := range []struct {
		left, right string
		want        int
		ok          bool
	}{
		{"1.2.3-rc.2", "1.2.3-rc.10", -1, true},
		{"1.2.3-rc.10", "1.2.3-rc.2", 1, true},
		{"1.2.3-alpha", "1.2.3-alpha.1", -1, true},
		{"1.2.3-alpha.1", "1.2.3-alpha.beta", -1, true},
		{"1.2.3-1", "1.2.3-alpha", -1, true},
		{"1.2.3-beta", "1.2.3-alpha", 1, true},
		{"1.2.3-rc.1", "1.2.3", -1, true},
		{"1.2.3-01", "1.2.3-1", 0, false},
		{"1.2.3-", "1.2.3", 0, false},
		{"1.2.3-a..b", "1.2.3-a", 0, false},
	} {
		got, ok := compareSemanticVersions(tc.left, tc.right)
		if ok != tc.ok || (ok && got != tc.want) {
			t.Errorf("compareSemanticVersions(%q,%q) = %d,%v; want %d,%v", tc.left, tc.right, got, ok, tc.want, tc.ok)
		}
	}
}

func TestSemverBuildMetadataValidation(t *testing.T) {
	for _, value := range []string{"1.2.3+a..b", "1.2.3+.a", "1.2.3+a.", "1.2.3+", "1.2.3+build..1"} {
		if _, ok := compareSemanticVersions(value, "1.2.3"); ok {
			t.Errorf("compareSemanticVersions(%q, 1.2.3) accepted invalid build metadata", value)
		}
		if _, ok := parseSemanticVersion(value); ok {
			t.Errorf("parseSemanticVersion(%q) accepted invalid build metadata", value)
		}
	}
	for _, value := range []string{"1.2.3+build.01", "1.2.3-rc.1+sha.abc-123", "v1.2.3+001"} {
		if _, ok := parseSemanticVersion(value); !ok {
			t.Errorf("parseSemanticVersion(%q) rejected valid build metadata", value)
		}
	}
	if got, ok := compareSemanticVersions("1.2.3+build.1", "1.2.3+build.2"); !ok || got != 0 {
		t.Fatalf("build metadata affected precedence: %d, %v", got, ok)
	}
}

func TestGitHubReleaseURLRejectsTraversalAndInconsistentEscapes(t *testing.T) {
	for _, raw := range []string{
		"https://github.com/ajbergh/yt-dl-go/releases/tag/v1.3.0",
		"https://github.com/ajbergh/yt-dl-go/releases/tag/v1.3.0-rc.1",
		"https://github.com/ajbergh/yt-dl-go/releases/tag/v1.3.0%2Drc.1",
	} {
		if !validGitHubReleaseURL(raw) {
			t.Errorf("validGitHubReleaseURL(%q) = false, want true", raw)
		}
	}
	for _, raw := range []string{
		"https://github.com/ajbergh/yt-dl-go/releases/../evil",
		"https://github.com/ajbergh/yt-dl-go/releases/tag/../../evil",
		"https://github.com/ajbergh/yt-dl-go/releases/%2e%2e/evil",
		"https://github.com/ajbergh/yt-dl-go/releases/%2E%2E/evil",
		"https://github.com/ajbergh/yt-dl-go/releases/tag/%2e%2e/evil",
		"https://github.com/ajbergh/yt-dl-go/releases/tag%2f..%2fevil",
		"https://github.com/ajbergh/yt-dl-go/releases/./tag/v1.3.0",
		"https://github.com/ajbergh/yt-dl-go/releases//tag/v1.3.0",
		"https://github.com/ajbergh/yt-dl-go/releases/tag%5c..%5cevil",
		"https://evil.invalid/ajbergh/yt-dl-go/releases/tag/v1.3.0",
	} {
		if validGitHubReleaseURL(raw) {
			t.Errorf("validGitHubReleaseURL(%q) = true, want false", raw)
		}
	}
}

func TestNetworkCaptureIgnoresNonMediaRequests(t *testing.T) {
	provider := &chromeBrowserProvider{}
	provider.handleNetworkCaptureEvent(&network.EventResponseReceived{
		RequestID: "page-request",
		Response:  &network.Response{URL: "https://www.youtube.com/watch?v=dQw4w9WgXcQ", Status: 200},
	})
	provider.handleNetworkCaptureEvent(&network.EventDataReceived{RequestID: "page-request", DataLength: 100, EncodedDataLength: 120})
	provider.handleNetworkCaptureEvent(&network.EventLoadingFinished{RequestID: "page-request", EncodedDataLength: 120})
	if len(provider.networkDone) != 0 || len(provider.networkEarlyData) != 0 {
		t.Fatalf("non-media request retained accounting: done=%d early=%d", len(provider.networkDone), len(provider.networkEarlyData))
	}
	if _, ok := provider.networkNonMedia["page-request"]; ok {
		t.Fatal("completed non-media marker was not released")
	}
}

func TestNetworkCaptureSealedBodyIgnoresLateData(t *testing.T) {
	response := (&chromeBrowserProvider{}).registerNetworkResponse("media", 3)
	response.setBuffered([]byte("abc"))
	response.finish(nil)
	body, ok := response.tryStreamedBody()
	if !ok || string(body) != "abc" {
		t.Fatalf("streamed body = %q, %t", body, ok)
	}
	response.appendData([]byte("late"))
	again, err := response.streamedBody(context.Background())
	if err != nil || string(again) != "abc" {
		t.Fatalf("sealed body = %q, %v", again, err)
	}
}

type countingFS struct {
	fs.FS
	mu     sync.Mutex
	counts map[string]int
}

func (c *countingFS) Open(name string) (fs.File, error) {
	c.mu.Lock()
	c.counts[name]++
	c.mu.Unlock()
	return c.FS.Open(name)
}

func TestServeStaticFSMissingAssetsAre404AndExactFileOpenedOnce(t *testing.T) {
	base := fstest.MapFS{
		"dist/index.html":    &fstest.MapFile{Data: []byte("built UI")},
		"dist/assets/app.js": &fstest.MapFile{Data: []byte("console.log(1)")},
	}
	counted := &countingFS{FS: base, counts: make(map[string]int)}
	assets := fs.FS(counted)

	for _, path := range []string{"/assets/missing.js", "/assets", "/assets/nested/missing.css"} {
		request := httptest.NewRequest(http.MethodGet, path, nil)
		response := httptest.NewRecorder()
		if !serveStaticFS(response, request, assets) {
			t.Fatalf("serveStaticFS(%q) returned false", path)
		}
		if response.Code != http.StatusNotFound || strings.Contains(response.Body.String(), "built UI") {
			t.Fatalf("missing asset %q = %d %q", path, response.Code, response.Body.String())
		}
	}

	request := httptest.NewRequest(http.MethodGet, "/assets/app.js", nil)
	response := httptest.NewRecorder()
	if !serveStaticFS(response, request, assets) {
		t.Fatal("serveStaticFS asset returned false")
	}
	if response.Code != http.StatusOK || response.Body.String() != "console.log(1)" {
		t.Fatalf("asset response = %d %q", response.Code, response.Body.String())
	}
	if got := counted.counts["dist/assets/app.js"]; got != 1 {
		t.Fatalf("asset opened %d times, want 1", got)
	}

	request = httptest.NewRequest(http.MethodGet, "/library", nil)
	response = httptest.NewRecorder()
	if !serveStaticFS(response, request, assets) {
		t.Fatal("serveStaticFS SPA returned false")
	}
	if response.Code != http.StatusOK || response.Body.String() != "built UI" {
		t.Fatalf("SPA response = %d %q", response.Code, response.Body.String())
	}
	if got := counted.counts["dist/index.html"]; got != 1 {
		t.Fatalf("index opened %d times for fallback, want 1", got)
	}
}

func TestStartAndReapProcessWaitsForStartedProcess(t *testing.T) {
	waitDone := make(chan struct{})
	if err := startAndReapProcess(func() error { return nil }, func() error {
		close(waitDone)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-waitDone:
	case <-time.After(time.Second):
		t.Fatal("launched process was not reaped")
	}
	waitCalled := false
	startErr := errors.New("start failed")
	if err := startAndReapProcess(func() error { return startErr }, func() error {
		waitCalled = true
		return nil
	}); !errors.Is(err, startErr) || waitCalled {
		t.Fatalf("start failure err=%v waitCalled=%t", err, waitCalled)
	}
}

func TestNativePlaceholderAndSharedProfileTransportCleanup(t *testing.T) {
	client := newNativePlaceholderClient()
	if client == nil || client.HTTPClient != nil {
		t.Fatalf("placeholder client allocated an unused HTTP transport: %+v", client)
	}
	clearProxyEnvironment(t)
	_ = pooledNativeHTTPClient(time.Second)
	_ = pooledNativeRangeHTTPClient(time.Second)
	sharedProfileTransports.mu.Lock()
	if sharedProfileTransports.base == nil || sharedProfileTransports.rangeCLI == nil {
		sharedProfileTransports.mu.Unlock()
		t.Fatal("pooled profile transports were not cached")
	}
	sharedProfileTransports.mu.Unlock()
	closeSharedProfileTransports()
	sharedProfileTransports.mu.Lock()
	defer sharedProfileTransports.mu.Unlock()
	if sharedProfileTransports.base != nil || sharedProfileTransports.rangeCLI != nil || sharedProfileTransports.proxyKey != "" {
		t.Fatalf("shared transports were not released: base=%v range=%v key=%q", sharedProfileTransports.base != nil, sharedProfileTransports.rangeCLI != nil, sharedProfileTransports.proxyKey)
	}
}
